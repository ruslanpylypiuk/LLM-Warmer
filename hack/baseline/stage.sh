#!/bin/bash
# Runs ON the GPU node (via SSM). Stages Qwen2.5-7B-Instruct on local NVMe (arm c) and in S3 (arm b).
# Idempotent: NVMe is wiped on every stop, so rerun after each start. hf and s3 sync skip existing files.
set -euo pipefail
MODEL=Qwen/Qwen2.5-7B-Instruct
REVISION=${REVISION:-main}
DEST=/mnt/nvme/scratch/models/Qwen2.5-7B-Instruct
BUCKET=${BUCKET:?set BUCKET}

python3 -m venv /opt/hfcli 2>/dev/null || true
/opt/hfcli/bin/pip install -q "huggingface_hub[cli]"
# hf download skips files already present, so rerunning is cheap. Repeat --include per pattern:
# extra positional patterns are read as file names.
/opt/hfcli/bin/hf download "$MODEL" --revision "$REVISION" \
  --include "*.safetensors" --include "*.json" --include "tokenizer*" --include "*.txt" --local-dir "$DEST"
want=$(python3 -c 'import json,sys;print(len(set(json.load(open(sys.argv[1]))["weight_map"].values())))' "$DEST/model.safetensors.index.json")
have=$(ls "$DEST"/*.safetensors | wc -l)
[ "$want" = "$have" ] || { echo "expected $want safetensors shards, found $have" >&2; exit 1; }
aws s3 sync --only-show-errors --exclude ".cache/*" "$DEST" "s3://$BUCKET/Qwen2.5-7B-Instruct/"
du -sh "$DEST"
aws s3 ls --summarize --recursive "s3://$BUCKET/Qwen2.5-7B-Instruct/" | tail -2
