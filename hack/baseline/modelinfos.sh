#!/usr/bin/env bash
# Times the part of a vLLM start that $VLLM_CACHE_ROOT/modelinfos saves. It needs no GPU and no cluster: it starts
# `vllm serve` until the engine core's first log line, alternating an empty cache root (miss) with a kept one (hit).
#
#   VLLM=venv/bin/vllm MODEL=<dir with config.json and the tokenizer> OUT=<dir> modelinfos.sh [rounds]
#
# vLLM's CPU wheel is enough. The weights are not read (--load-format dummy).
set -euo pipefail
VLLM=${VLLM:?} MODEL=${MODEL:?} OUT=${OUT:?} rounds=${1:-5} PORT=${PORT:-18077}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)

start() { # start <name> <cache root>
  local log=$OUT/$1.log pid
  VLLM_CACHE_ROOT=$2 HF_HUB_OFFLINE=1 VLLM_NO_USAGE_STATS=1 VLLM_CPU_KVCACHE_SPACE=1 setsid "$VLLM" serve "$MODEL" \
    --max-model-len 2048 --load-format dummy --host 127.0.0.1 --port "$PORT" > >(python3 -u -c '
import datetime, sys
for l in sys.stdin:
    print(datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ"), l, end="", flush=True)' >"$log") 2>&1 &
  pid=$!
  for _ in $(seq 1800); do
    grep -q 'Initializing a V1 LLM engine' "$log" 2>/dev/null && break
    kill -0 "$pid" 2>/dev/null || break
    sleep 0.1
  done
  kill -TERM -- "-$pid" 2>/dev/null || true
  sleep 2
  kill -KILL -- "-$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  grep -q 'Initializing a V1 LLM engine' "$log" || { echo "$1: the engine core did not start, see $log" >&2; exit 1; }
}

kept=$OUT/kept
rm -rf "${kept:?}"
start seed "$kept"
for i in $(seq "$rounds"); do
  empty=$(mktemp -d)
  start "miss-$i" "$empty"
  rm -rf "${empty:?}"
  before=$(stat -c '%Y %i' "$kept"/modelinfos/*.json)
  start "hit-$i" "$kept"
  [ "$before" = "$(stat -c '%Y %i' "$kept"/modelinfos/*.json)" ] || echo "hit-$i: vLLM rewrote the file"
done
python3 "$(dirname "$0")/loggaps.py" "$OUT"/miss-*.log "$OUT"/hit-*.log
