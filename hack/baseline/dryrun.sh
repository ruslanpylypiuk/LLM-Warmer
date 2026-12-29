#!/usr/bin/env bash
# Dry run of the GPU scripts on a kind cluster of their own, without a GPU. Three kind workers stand in for gpu1, gpu2
# and gpu3, tiny models for Qwen2.5 7B and 32B, dry-pod.yaml.tmpl and dry-twonode.yaml.tmpl for vLLM's pods, the e2e's
# stand-in engine for the vLLM image in compile-arms.sh and size-arms.sh, and nginx:alpine by digest in iw0.sh and
# twonode.sh, which pull it again from Docker Hub. size-arms.sh runs a round, then a second one that loses its API
# connection midway, as a dropped tunnel does, and resumes, then one killed midway and resumed. The cluster has a
# kubeconfig of its own, and the results go to a temporary directory, never to results/. It deletes the cluster and its
# images at the end unless KEEP=1. The disk floors are off, since a build host's disk is often fuller than a node's.
# Usage: hack/baseline/dryrun.sh [cluster=gpudry] [part...]   parts: compile iw0 size twonode, all by default
#   needs docker, kind, helm, go and network
set -euo pipefail
cd "$(dirname "$0")"
name=${1:-gpudry}
[ $# -gt 0 ] && shift
parts=${*:-compile iw0 size twonode}
work=$(mktemp -d)
export KUBECONFIG=$work/kubeconfig
done_() {
  [ -z "${proxy:-}" ] || kill "$proxy" 2>/dev/null || true
  if [ -n "${KEEP:-}" ]; then
    echo "kept cluster $name, KUBECONFIG=$KUBECONFIG"
  else
    kind delete cluster --name "$name" --kubeconfig "$KUBECONFIG" >/dev/null 2>&1 || true
    docker rmi "modelwarm.test/controller:$name" "modelwarm.test/agent:$name" >/dev/null 2>&1 || true
    rm -f "$KUBECONFIG"
  fi
  echo "results in $work/results"
}
trap done_ EXIT

cat > "$work/kind.yaml" <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
    labels: {playground/pool: gpu1, nvidia.com/gpu.present: "true"}
  - role: worker
    labels: {playground/pool: gpu2, nvidia.com/gpu.present: "true"}
  - role: worker
    labels: {playground/pool: gpu3, nvidia.com/gpu.present: "true"}
YAML
kind create cluster --name "$name" --kubeconfig "$KUBECONFIG" --image kindest/node:v1.35.0 --config "$work/kind.yaml"
for n in $(kind get nodes --name "$name"); do docker exec "$n" mkdir -p /mnt/nvme; done
(cd ../.. && make images build REGISTRY=modelwarm.test VERSION="$name" P=4)
kind load docker-image --name "$name" "modelwarm.test/controller:$name" "modelwarm.test/agent:$name"
../e2e/engine/load.sh "$name"
helm install modelwarm ../../charts/modelwarm --namespace modelwarm-system --create-namespace --wait --timeout 5m \
  --set image.registry=modelwarm.test --set image.tag="$name" --set agent.storeHostPath=/var/lib/modelwarm \
  --set compileCache.enabled=true --set compileCache.volumeBytes=67108864 --set imageWarm.enabled=true \
  --set agent.diskFloorPercent=0 --set placement.diskReservePercent=1
kubectl create namespace mw-bench
kubectl apply -f - <<'YAML'
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: qwen, namespace: mw-bench}
spec:
  source: {huggingFace: {repo: hf-internal-testing/tiny-random-gpt2, include: ["*.json", "*.safetensors"]}}
  placement: {nodeSelector: {playground/pool: gpu1}}
YAML
kubectl -n mw-bench wait mc/qwen --for=condition=Ready --timeout=5m

standin=$(kubectl get node -l playground/pool=gpu1 -o json | python3 -c 'import json,sys
print(next(n for i in json.load(sys.stdin)["items"][0]["status"]["images"] for n in i.get("names") or [] if "/vllm-standin@sha256:" in n))')
docker pull -q nginx:alpine >/dev/null
nginx=$(docker inspect --format '{{index .RepoDigests 0}}' nginx:alpine)
export MW_CONTEXT=kind-$name RESULTS=$work/results POD_TMPL=dry-pod.yaml.tmpl

# tunnel_up: a TCP relay to the API server, and a kubeconfig whose one context reaches the server through it, so that
# killing the relay drops every connection as a dropped tunnel does.
tunnel_up() {
  local server port
  server=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')
  port=${server##*:}
  python3 -c 'import asyncio, sys
async def pipe(r, w):
    try:
        while data := await r.read(65536):
            w.write(data)
            await w.drain()
    finally:
        w.close()
async def handle(r, w):
    ur, uw = await asyncio.open_connection("127.0.0.1", int(sys.argv[1]))
    await asyncio.gather(pipe(r, uw), pipe(ur, w), return_exceptions=True)
async def main():
    s = await asyncio.start_server(handle, "127.0.0.1", int(sys.argv[2]))
    await s.serve_forever()
asyncio.run(main())' "$port" "$((port + 1))" &
  proxy=$!
  sleep 1
  kubectl config view --minify --flatten | sed "s|$server|${server%:*}:$((port + 1))|" > "$work/tunnel"
}
# interrupt LOG LINE SIGNAL: once LOG shows LINE, waits 3 s and ends the run: the relay dies for drop, else the
# script gets SIGNAL.
interrupt() {
  for _ in $(seq 1 600); do grep -qF "$2" "$1" 2>/dev/null && break; sleep 1; done
  grep -qF "$2" "$1" || { echo "the run never reached '$2'" >&2; exit 1; }
  sleep 3
  if [ "$3" = drop ]; then kill "$proxy"; proxy=""; else kill "-$3" "$run"; fi
}

for part in $parts; do
  case $part in
    compile)
      ENGINE_IMAGE=$standin ./compile-arms.sh run 2
      ENGINE_IMAGE=$standin ./compile-arms.sh mounts 3
      ;;
    iw0)
      ENGINE_IMAGE=$nginx WAIT=5 FIO_SIZE=64M J_REF=j4 ./iw0.sh all
      ./iw0.sh clean
      ;;
    size)
      export ENGINE_IMAGE=$standin REPO_7B=hf-internal-testing/tiny-random-gpt2 FIO_MB=64 FIO_FREE_PCT=0
      export REPO_14B=hf-internal-testing/tiny-random-LlamaForCausalLM REPO_32B=hf-internal-testing/tiny-random-LlamaForCausalLM
      models=${SIZE_MODELS:-7b 32b} big=${SIZE_MODELS:-32b}
      big=${big##* }
      [ "${models%% *}" = 7b ] && [ "$big" != 7b ] || { echo "the dry run needs 7b first and a larger model" >&2; exit 2; }
      ./size-arms.sh prepare
      ./size-arms.sh run 1
      echo "== round 2, with the API connection dropped during arm j of 7B"
      tunnel_up
      KUBECONFIG=$work/tunnel ./size-arms.sh run 2 > "$work/drop.log" 2>&1 &
      run=$!
      interrupt "$work/drop.log" "baseline-7b-j-2 created" drop
      if wait "$run"; then echo "size-arms.sh did not fail when its connection dropped" >&2; exit 1; fi
      tail -3 "$work/drop.log"
      tunnel_up
      echo "== round 2 again through the tunnel, killed during arm k0 of $big"
      KUBECONFIG=$work/tunnel ./size-arms.sh run 2 > "$work/kill.log" 2>&1 &
      run=$!
      interrupt "$work/kill.log" "baseline-$big-k0-2 created" 9
      wait "$run" || true
      cat "$work/kill.log"
      echo "== round 2 resumed"
      ./size-arms.sh run 2
      ./size-arms.sh pre 1
      ./size-arms.sh clean
      unset ENGINE_IMAGE
      ;;
    twonode)
      export ENGINE_IMAGE=$nginx TWONODE_TMPL=dry-twonode.yaml.tmpl
      ./twonode.sh newnode
      ./twonode.sh untainted
      ./twonode.sh armp
      unset ENGINE_IMAGE TWONODE_TMPL
      ;;
    *) echo "no part $part" >&2; exit 2 ;;
  esac
done
