#!/usr/bin/env bash
# Phase 0 baseline: N vLLM cold starts per arm on the playground GPU node, each traced by mwctl.
#   a = Hugging Face download (cache on a fresh NVMe dir), b = S3 via runai_streamer, c = local NVMe copy,
#   d = local NVMe copy read with runai_streamer (separates the loader from where the weights live),
#   e = local NVMe copy pre-read into the page cache before the pod starts (what a RAM-warming prefetch gives),
#   f = arm b with the torch.compile/inductor/triton cache kept across runs (run once first to fill it),
#   g = arm f without dropping the page cache (image files warm: the floor of the fixed cost),
#   h = arm c plus a separate warmer pod that reads the shards into page cache from pod creation on.
# Before every run the node's page cache is dropped, so arm c reads from disk, not RAM.
# Usage: hack/baseline/run.sh <arm a-h> [runs=5]       results: hack/baseline/results/<arm>-<run>.json
set -euo pipefail
cd "$(dirname "$0")"
ARM=$1 RUNS=${2:-5}
BUCKET=${BUCKET:?set BUCKET to the in-region bucket holding the staged model}
export AWS_REGION=us-east-1
GPU_ID=$(terraform -chdir="$HOME/work/ruslan-playground-vms/infra" output -json gpu_node_ids | python3 -c 'import sys,json;print(json.load(sys.stdin)["gpu1"])')
MWCTL=../../bin/mwctl
mkdir -p results
kubectl get ns modelwarm-bench >/dev/null 2>&1 || kubectl create ns modelwarm-bench >/dev/null

case $ARM in
  a) MODEL_ARG=Qwen/Qwen2.5-7B-Instruct; EXTRA= ;;
  b) MODEL_ARG=s3://$BUCKET/Qwen2.5-7B-Instruct; EXTRA='- --load-format=runai_streamer' ;;
  c) MODEL_ARG=/models/Qwen2.5-7B-Instruct; EXTRA= ;;
  d) MODEL_ARG=/models/Qwen2.5-7B-Instruct; EXTRA='- --load-format=runai_streamer' ;;
  e) MODEL_ARG=/models/Qwen2.5-7B-Instruct; EXTRA= ;;
  f|g) MODEL_ARG=s3://$BUCKET/Qwen2.5-7B-Instruct; EXTRA='- --load-format=runai_streamer' ;;
  h) MODEL_ARG=/models/Qwen2.5-7B-Instruct; EXTRA= ;;
  *) echo "arm must be one of a-h" >&2; exit 2 ;;
esac

on_node() { # run a shell snippet on the GPU node and wait for it
  local cmd id
  id=$(aws ssm send-command --instance-ids "$GPU_ID" --document-name AWS-RunShellScript \
    --parameters "$(python3 -c 'import json,sys;print(json.dumps({"commands":[sys.argv[1]]}))' "$1")" --query Command.CommandId --output text)
  aws ssm wait command-executed --command-id "$id" --instance-id "$GPU_ID" 2>/dev/null || true
  aws ssm get-command-invocation --command-id "$id" --instance-id "$GPU_ID" --query StandardOutputContent --output text
}

for RUN in $(seq 1 "$RUNS"); do
  POD=baseline-$ARM-$RUN
  kubectl -n modelwarm-bench delete pod -l app=modelwarm-baseline --wait=true >/dev/null 2>&1 || true
  kubectl -n modelwarm-bench delete pod -l app=modelwarm-warmer --wait=true >/dev/null 2>&1 || true
  if [ "$ARM" = g ]; then
    on_node "rm -rf /mnt/nvme/scratch/hf-* /mnt/nvme/scratch/compile-run-*"
  else
    on_node "rm -rf /mnt/nvme/scratch/hf-* /mnt/nvme/scratch/compile-run-*; sync; echo 3 > /proc/sys/vm/drop_caches; free -g | awk '/Mem/ {print \"page cache dropped, buff/cache GiB:\", \$6}'"
  fi
  [ "$ARM" = e ] && on_node "cat /mnt/nvme/scratch/models/Qwen2.5-7B-Instruct/*.safetensors > /dev/null; free -g | awk '/Mem/ {print \"page cache warmed, buff/cache GiB:\", \$6}'"
  case $ARM in f|g) COMPILE_DIR=compile-shared ;; *) COMPILE_DIR=compile-run-$ARM-$RUN ;; esac
  sed -e "s|__ARM__|$ARM|g" -e "s|__RUN__|$RUN|g" -e "s|__MODEL_ARG__|$MODEL_ARG|" -e "s|__EXTRA_ARGS__|$EXTRA|" \
    -e "s|__COMPILE_DIR__|$COMPILE_DIR|" pod.yaml.tmpl | kubectl apply -f - >/dev/null
  [ "$ARM" = h ] && sed "s|__RUN__|$RUN|g" warmer.yaml.tmpl | kubectl apply -f - >/dev/null
  echo "$(date +%H:%M:%S) $POD created"
  if ! kubectl -n modelwarm-bench wait --for=condition=Ready "pod/$POD" --timeout=25m >/dev/null; then
    echo "$POD did not become Ready" >&2
    kubectl -n modelwarm-bench logs "$POD" --tail=30 >&2 || true
    exit 1
  fi
  "$MWCTL" coldstart -n modelwarm-bench -o json "pod/$POD" > "results/$ARM-$RUN.json"
  kubectl -n modelwarm-bench logs "$POD" --timestamps > "results/$ARM-$RUN.log"
  python3 -c 'import json,sys;t=json.load(open(sys.argv[1]));print(sys.argv[2], "total %.1fs" % (t["total"]/1e9), " ".join("%s=%.1f" % (p["phase"], p["duration"]/1e9) for p in t["phases"] if p["duration"]))' "results/$ARM-$RUN.json" "$POD"
done
kubectl -n modelwarm-bench delete pod -l "app in (modelwarm-baseline,modelwarm-warmer)" --wait=false >/dev/null 2>&1 || true
