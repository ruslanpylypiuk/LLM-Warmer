#!/usr/bin/env bash
# Dry run of compile-arms.sh and iw0.sh on a kind cluster of their own, without a GPU. Two kind workers stand in for
# gpu1 and gpu2, a tiny model for Qwen2.5 in the ModelCache mw-bench/qwen, dry-pod.yaml.tmpl for vLLM's pod, the e2e's
# stand-in engine for the vLLM image in compile-arms.sh, and nginx:alpine by digest in iw0.sh, which checks 6 to 8
# pull again from Docker Hub. The cluster has a kubeconfig of its own, and the results go to a temporary directory,
# never to results/. It deletes the cluster at the end unless KEEP=1.
# Usage: hack/baseline/dryrun.sh [cluster=gpudry]          needs docker, kind, helm, go and network
set -euo pipefail
cd "$(dirname "$0")"
name=${1:-gpudry}
work=$(mktemp -d)
export KUBECONFIG=$work/kubeconfig
done_() {
  if [ -n "${KEEP:-}" ]; then
    echo "kept cluster $name, KUBECONFIG=$KUBECONFIG"
  else
    kind delete cluster --name "$name" --kubeconfig "$KUBECONFIG" >/dev/null 2>&1 || true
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
YAML
kind create cluster --name "$name" --kubeconfig "$KUBECONFIG" --image kindest/node:v1.35.0 --config "$work/kind.yaml"
(cd ../.. && make images build REGISTRY=modelwarm.test VERSION="$name" P=4)
kind load docker-image --name "$name" "modelwarm.test/controller:$name" "modelwarm.test/agent:$name"
../e2e/engine/load.sh "$name"
helm install modelwarm ../../charts/modelwarm --namespace modelwarm-system --create-namespace --wait --timeout 5m \
  --set image.registry=modelwarm.test --set image.tag="$name" --set agent.storeHostPath=/var/lib/modelwarm \
  --set compileCache.enabled=true --set compileCache.volumeBytes=67108864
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
ENGINE_IMAGE=$standin ./compile-arms.sh run 2
ENGINE_IMAGE=$standin ./compile-arms.sh mounts 3
ENGINE_IMAGE=$nginx WAIT=5 FIO_SIZE=64M J_REF=j4 ./iw0.sh all
./iw0.sh clean
