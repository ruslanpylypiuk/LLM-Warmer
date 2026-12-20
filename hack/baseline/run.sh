#!/usr/bin/env bash
# Phase 0 baseline: N vLLM cold starts per arm on the playground GPU node, each traced by mwctl.
#   a = Hugging Face download (cache on a fresh NVMe dir), b = S3 via runai_streamer, c = local NVMe copy,
#   d = local NVMe copy read with runai_streamer (separates the loader from where the weights live),
#   e = local NVMe copy pre-read into the page cache before the pod starts (what a RAM-warming prefetch gives),
#   f = arm b with the torch.compile/inductor/triton cache kept across runs (run once first to fill it),
#   g = arm f without dropping the page cache (image files warm: the floor of the fixed cost),
#   h = arm c plus a separate warmer pod that reads the shards into page cache from pod creation on,
#   i = the ModelWarm CSI volume of ModelCache mw-bench/qwen with warm: OnMount (the agent's reader pod warms it),
#   i0 = arm i with warm: None (expected to match arm c),
#   j = arm i as a user writes it: only the annotation modelwarm.io/cache, the webhook adds the rest.
# Before every run the node's page cache is dropped, so arm c reads from disk, not RAM.
# Arms i, i0 and j need ModelWarm installed and the ModelCache Ready on the GPU node.
# Usage: hack/baseline/run.sh <arm a-h|i|i0|j> [runs=5]       results: hack/baseline/results/<arm>-<run>.json
# A rerun keeps the old results under another name: SAVE_AS=j3 hack/baseline/run.sh j 5 writes results/j3-<run>.json.
set -euo pipefail
cd "$(dirname "$0")"
ARM=$1 RUNS=${2:-5} SAVE_AS=${SAVE_AS:-$1}
need_bucket() { BUCKET=${BUCKET:?set BUCKET to the in-region bucket holding the staged model}; }
export AWS_REGION=us-east-1
GPU_ID=$(terraform -chdir="$HOME/work/ruslan-playground-vms/infra" output -json gpu_node_ids | python3 -c 'import sys,json;print(json.load(sys.stdin)["gpu1"])')
MWCTL=../../bin/mwctl
mkdir -p results
NS=modelwarm-bench HF_OFFLINE=0
VOLUME='{name: models, hostPath: {path: /mnt/nvme/scratch/models, type: DirectoryOrCreate}}'

case $ARM in
  a) MODEL_ARG=Qwen/Qwen2.5-7B-Instruct; EXTRA= ;;
  b) need_bucket; MODEL_ARG=s3://$BUCKET/Qwen2.5-7B-Instruct; EXTRA='- --load-format=runai_streamer' ;;
  c) MODEL_ARG=/models/Qwen2.5-7B-Instruct; EXTRA= ;;
  d) MODEL_ARG=/models/Qwen2.5-7B-Instruct; EXTRA='- --load-format=runai_streamer' ;;
  e) MODEL_ARG=/models/Qwen2.5-7B-Instruct; EXTRA= ;;
  f|g) need_bucket; MODEL_ARG=s3://$BUCKET/Qwen2.5-7B-Instruct; EXTRA='- --load-format=runai_streamer' ;;
  h) MODEL_ARG=/models/Qwen2.5-7B-Instruct; EXTRA= ;;
  i|i0|j)
    NS=mw-bench HF_OFFLINE=1 MODEL_ARG=/models EXTRA=
    POLICY=OnMount; [ "$ARM" = i0 ] && POLICY=None
    REV=$(kubectl -n "$NS" get mc qwen -o jsonpath='{.status.resolvedRevision}')
    VOLUME="{name: models, csi: {driver: modelwarm.io, readOnly: true, volumeAttributes: {revision: $REV}}}"
    kubectl -n "$NS" patch mc qwen --type=merge -p "{\"spec\":{\"warm\":\"$POLICY\"}}" >/dev/null
    # Placement copies the policy into the node's NodeCache, which is what the agent reads.
    for _ in $(seq 1 30); do
      [ "$(kubectl get nc -o jsonpath="{.items[*].spec.revisions[?(@.name==\"$REV\")].warm}")" = "$POLICY" ] && break
      sleep 1
    done
    # shellcheck disable=SC2016 # the kubelet expands it
    [ "$ARM" = j ] && MODEL_ARG='$(MODELWARM_MODEL_PATH)'
    echo "revision $REV, warm $POLICY" ;;
  *) echo "arm must be one of a-h, i, i0, j" >&2; exit 2 ;;
esac
kubectl get ns "$NS" >/dev/null 2>&1 || kubectl create ns "$NS" >/dev/null

on_node() { # run a shell snippet on the GPU node and wait for it
  local cmd id
  id=$(aws ssm send-command --instance-ids "$GPU_ID" --document-name AWS-RunShellScript \
    --parameters "$(python3 -c 'import json,sys;print(json.dumps({"commands":[sys.argv[1]]}))' "$1")" --query Command.CommandId --output text)
  aws ssm wait command-executed --command-id "$id" --instance-id "$GPU_ID" 2>/dev/null || true
  aws ssm get-command-invocation --command-id "$id" --instance-id "$GPU_ID" --query StandardOutputContent --output text
}

pod_yaml() { # arm j drops what the webhook adds: the volume, its mount, the offline variable and the node selector
  if [ "$ARM" = j ]; then
    sed -e '/__MODELS_VOLUME__/d' -e '/name: models, mountPath/d' -e '/HF_HUB_OFFLINE/d' -e '/nodeSelector:/d' \
      -e '/^  labels:/a\
  annotations: {modelwarm.io/cache: qwen}' pod.yaml.tmpl
  else
    cat pod.yaml.tmpl
  fi
}

for RUN in $(seq 1 "$RUNS"); do
  POD=baseline-$ARM-$RUN
  kubectl -n "$NS" delete pod -l app=modelwarm-baseline --wait=true >/dev/null 2>&1 || true
  kubectl -n modelwarm-bench delete pod -l app=modelwarm-warmer --wait=true >/dev/null 2>&1 || true
  if [ "$ARM" = g ]; then
    on_node "rm -rf /mnt/nvme/scratch/hf-* /mnt/nvme/scratch/compile-run-*"
  else
    on_node "rm -rf /mnt/nvme/scratch/hf-* /mnt/nvme/scratch/compile-run-*; sync; echo 3 > /proc/sys/vm/drop_caches; free -g | awk '/Mem/ {print \"page cache dropped, buff/cache GiB:\", \$6}'"
  fi
  [ "$ARM" = e ] && on_node "cat /mnt/nvme/scratch/models/Qwen2.5-7B-Instruct/*.safetensors > /dev/null; free -g | awk '/Mem/ {print \"page cache warmed, buff/cache GiB:\", \$6}'"
  case $ARM in f|g) COMPILE_DIR=compile-shared ;; *) COMPILE_DIR=compile-run-$ARM-$RUN ;; esac
  STARTED=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  pod_yaml | sed -e "s|__ARM__|$ARM|g" -e "s|__RUN__|$RUN|g" -e "s|__NAMESPACE__|$NS|" -e "s|__MODEL_ARG__|$MODEL_ARG|" \
    -e "s|__EXTRA_ARGS__|$EXTRA|" -e "s|__HF_OFFLINE__|$HF_OFFLINE|" -e "s|__COMPILE_DIR__|$COMPILE_DIR|" \
    -e "s|__MODELS_VOLUME__|$VOLUME|" | kubectl apply -f - >/dev/null
  [ "$ARM" = h ] && sed "s|__RUN__|$RUN|g" warmer.yaml.tmpl | kubectl apply -f - >/dev/null
  echo "$(date +%H:%M:%S) $POD created"
  if ! kubectl -n "$NS" wait --for=condition=Ready "pod/$POD" --timeout=25m >/dev/null; then
    echo "$POD did not become Ready" >&2
    kubectl -n "$NS" logs "$POD" --tail=30 >&2 || true
    exit 1
  fi
  "$MWCTL" coldstart -n "$NS" -o json "pod/$POD" > "results/$SAVE_AS-$RUN.json"
  kubectl -n "$NS" logs "$POD" --timestamps > "results/$SAVE_AS-$RUN.log"
  # The agent's warm decisions for this pod and the reader's timing: when it started, and how long it read.
  case $ARM in i|i0|j) kubectl -n modelwarm-system logs ds/modelwarm-agent -c agent --since-time="$STARTED" --timestamps \
    | grep -E 'warm (started|skipped|finished|failed)|published' > "results/$SAVE_AS-$RUN.warm.log" || true ;; esac
  python3 -c 'import json,sys;t=json.load(open(sys.argv[1]));print(sys.argv[2], "total %.1fs" % (t["total"]/1e9), " ".join("%s=%.1f" % (p["phase"], p["duration"]/1e9) for p in t["phases"] if p["duration"]))' "results/$SAVE_AS-$RUN.json" "$POD"
done
kubectl -n "$NS" delete pod -l "app in (modelwarm-baseline,modelwarm-warmer)" --wait=false >/dev/null 2>&1 || true
