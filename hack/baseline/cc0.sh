#!/usr/bin/env bash
# CC0 probe for decision 0003: what vLLM writes under a compile cache root that ModelWarm would capture and hand out.
# Every engine pod uses cc0-pod.yaml.tmpl on gpu1: the model from the ModelWarm webhook (annotation only, as arm j)
# and one cache root at /var/cache/modelwarm, a hostPath of /mnt/nvme/scratch/cc0/trees/<pod> unless a step says
# otherwise. The cc0-tools pod inventories, captures and copies trees on the node (cc0node.py).
# Needs ModelWarm with the ModelCaches mw-bench/qwen (Qwen2.5-7B-Instruct) and mw-bench/qwen3 (Qwen3-8B) Ready on gpu1.
#
# Usage: hack/baseline/cc0.sh <step> ...         results: hack/baseline/results/cc0/<pod>.{json,log,txt}
#   cold NAME CACHE [vLLM args]   (1)(3) start on an empty root; capture at Ready, timed; one request; diff
#   kept NAME CACHE FROM          (2)(3) start on an open-mode copy of capture FROM; diff at Ready and after a request
#   nonroot NAME FROM             (5) the same as kept, non-root in a PSA restricted namespace, tree seeded by root
#   readonly NAME FROM            (7) a read-only copy of FROM, under another model path
#   small NAME SIZE               (8) a cold start on a memory-backed root of SIZE (such as 32Mi)
#   copytime FROM [reps=5]        (6) capture FROM again with no sync, a sync per file, and one syncfs
#   nvidia                        (10) both /proc/driver/nvidia files, read from the agent container on gpu1
# Checks (4) and (9) are cold and kept runs of qwen3 and of `cold NAME qwen --model-impl vllm`, and the two-node
# Deployment in hack/baseline/twonode.sh.
set -euo pipefail
cd "$(dirname "$0")"
NS=mw-bench POOL=${POOL:-gpu1} OUT=results/cc0
MWCTL=../../bin/mwctl
mkdir -p "$OUT"
TOOLS=cc0-tools-$POOL

tools_up() {
  kubectl -n "$NS" get pod "$TOOLS" >/dev/null 2>&1 && return
  sed "s|__POOL__|$POOL|g" cc0-tools.yaml.tmpl | kubectl apply -f - >/dev/null
  kubectl -n "$NS" wait --for=condition=Ready "pod/$TOOLS" --timeout=5m >/dev/null
}
tx() { kubectl -n "$NS" exec -i "$TOOLS" -- "$@"; }
py() { kubectl -n "$NS" exec -i "$TOOLS" -- python3 - "$@" < cc0node.py; }
drop_caches() { tx sh -c 'sync; echo 3 > /proc/sys/vm/drop_caches'; }

# render NAME: cc0-pod.yaml.tmpl with the variables below, each defaulting to the plain design.
render() {
  local t none='{}'
  t=$(cat cc0-pod.yaml.tmpl)
  t=${t//__NAME__/$1}
  t=${t//__NAMESPACE__/${PNS:-$NS}}
  t=${t//__CACHE__/$CACHE}
  t=${t//__MOUNT_PATH__/${MOUNT_PATH:-/models/$CACHE}}
  t=${t//__POD_SECURITY__/${POD_SECURITY:-$none}}
  t=${t//__INIT__/${INIT:-[]}}
  t=${t//__EXTRA_ARGS__/${EXTRA_ARGS:-}}
  t=${t//__EXTRA_ENV__/${EXTRA_ENV:-}}
  t=${t//__CONTAINER_SECURITY__/${CONTAINER_SECURITY:-$none}}
  t=${t//__READ_ONLY__/${READ_ONLY:-false}}
  local hostpath="{name: compile, hostPath: {path: /mnt/nvme/scratch/cc0/trees/$1, type: DirectoryOrCreate}}"
  t=${t//__COMPILE_VOLUME__/${VOLUME:-$hostpath}}
  printf '%s\n' "$t"
}

# start NAME: create the pod, wait for Ready (or for it to fail when EXPECT=fail), save its trace and log.
start() {
  local name=$1 phase=""
  kubectl -n "${PNS:-$NS}" delete pod "$name" --ignore-not-found --wait=true >/dev/null
  drop_caches
  render "$name" | kubectl apply -f - >/dev/null
  echo "$(date -u +%H:%M:%S) $name created"
  for _ in $(seq 1 600); do
    phase=$(kubectl -n "${PNS:-$NS}" get pod "$name" -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Ready")].status}')
    case $phase in */True|Failed/*|Succeeded/*) break ;; esac
    sleep 1
  done
  kubectl -n "${PNS:-$NS}" logs "$name" -c vllm --timestamps > "$OUT/$name.log" 2>&1 || true
  echo "$(date -u +%H:%M:%S) $name $phase"
  if [ "$phase" = Running/True ]; then
    "$MWCTL" coldstart -n "${PNS:-$NS}" -o json "pod/$name" > "$OUT/$name.json"
    python3 -c 'import json,sys;t=json.load(open(sys.argv[1]));print("total %.1fs" % (t["total"]/1e9), " ".join("%s=%.1f" % (p["phase"], p["duration"]/1e9) for p in t["phases"] if p["duration"]))' "$OUT/$name.json"
  fi
  grep -E 'Using cache directory|Dynamo bytecode|Compiling a graph|Directly load|load.*AOT|aot|torch.compile takes|init engine|Graph capturing|Traceback|Error|No space' "$OUT/$name.log" | cut -c1-300 | sed 's/^/  log: /' | head -40 || true
  [ "$phase" = Running/True ]
}

# outside NAME: regular files the engine wrote in its own image filesystem, outside every volume, by directory.
outside() {
  local since
  since=$(kubectl -n "${PNS:-$NS}" get pod "$1" -o jsonpath='{.status.containerStatuses[0].state.running.startedAt}')
  echo "files written outside the volumes since $since (bytes, path):"
  kubectl -n "${PNS:-$NS}" exec "$1" -c vllm -- sh -c "find / -xdev -type f -newermt '$since' -printf '%s %p\\n' 2>/dev/null | grep -v ' /proc/' | sort -k2 | sed -n 1,40p"
  kubectl -n "${PNS:-$NS}" exec "$1" -c vllm -- sh -c 'env -u TRITON_CACHE_DIR python3 -c "import triton;from triton import knobs;print(\"triton\",triton.__version__,\"cache dir without TRITON_CACHE_DIR:\",knobs.cache.dir)"' 2>&1 | tail -1
}

request() {
  kubectl -n "${PNS:-$NS}" exec "$1" -c vllm -- python3 -c 'import json,urllib.request as u
r=u.urlopen(u.Request("http://127.0.0.1:8000/v1/completions",data=json.dumps({"model":"m","prompt":"The capital of France is","max_tokens":16,"temperature":0}).encode(),headers={"Content-Type":"application/json"}),timeout=300)
print("request answered:", repr(json.load(r)["choices"][0]["text"]))'
}

cold() {
  local name=$1
  CACHE=$2
  shift 2
  EXTRA_ARGS=$(for a in "$@"; do printf -- '- %s\n        ' "$a"; done)
  tools_up
  {
    # A pod that is already Ready is reused, so a step that failed after the start can be rerun.
    if [ "$(kubectl -n "$NS" get pod "$name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" != True ]; then
      tx rm -rf "/cc0/trees/$name"
      start "$name"
    fi
    echo "== (1) tree at Ready"; py manifest "/cc0/trees/$name" "/cc0/manifests/$name.ready.json"
    echo "== capture at Ready, a sync per file, as designed"; py capture "/cc0/trees/$name" "/cc0/captures/$name" file
    py manifest "/cc0/captures/$name" "/cc0/manifests/$name.capture.json" | sed -n 1p
    outside "$name"
    echo "== (3) one request"; request "$name"
    py manifest "/cc0/trees/$name" "/cc0/manifests/$name.request.json" >/dev/null
    py diff "/cc0/manifests/$name.ready.json" "/cc0/manifests/$name.request.json"
  } 2>&1 | tee "$OUT/$name.txt"
  kubectl -n "$NS" delete pod "$name" --wait=false >/dev/null
}

kept() {
  local name=$1 from=$3
  CACHE=$2
  tools_up
  {
    py copy "/cc0/captures/$from" "/cc0/trees/$name" none
    py manifest "/cc0/trees/$name" "/cc0/manifests/$name.before.json" | sed -n 1p
    start "$name"
    echo "== (2) what the start on the kept tree wrote"
    py manifest "/cc0/trees/$name" "/cc0/manifests/$name.ready.json" >/dev/null
    py diff "/cc0/manifests/$name.before.json" "/cc0/manifests/$name.ready.json"
    outside "$name"
    echo "== (3) one request"; request "$name"
    py manifest "/cc0/trees/$name" "/cc0/manifests/$name.request.json" >/dev/null
    py diff "/cc0/manifests/$name.ready.json" "/cc0/manifests/$name.request.json"
  } 2>&1 | tee "$OUT/$name.txt"
  kubectl -n "$NS" delete pod "$name" --wait=false >/dev/null
}

# (5) PSA restricted forbids hostPath, so the root is an emptyDir that the tools pod seeds as root while an init
# container waits, the way the agent would fill the pod's volume before the engine starts.
nonroot() {
  local name=$1 from=$2
  local rns=cc0-restricted
  tools_up
  kubectl get ns "$rns" >/dev/null 2>&1 || {
    kubectl create ns "$rns" >/dev/null
    kubectl label ns "$rns" pod-security.kubernetes.io/enforce=restricted >/dev/null
  }
  kubectl -n "$NS" get mc qwen -o json | python3 -c 'import json,sys
m=json.load(sys.stdin);print(json.dumps({"apiVersion":m["apiVersion"],"kind":"ModelCache","metadata":{"name":"qwen","namespace":sys.argv[1]},"spec":m["spec"]}))' "$rns" | kubectl apply -f - >/dev/null
  for _ in $(seq 1 60); do
    kubectl get nc -o json | grep -q "\"$rns\"" && break
    sleep 2
  done
  local sec='{runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000, seccompProfile: {type: RuntimeDefault}}'
  local csec='{allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}'
  {
    PNS=$rns CACHE=qwen POD_SECURITY=$sec CONTAINER_SECURITY=$csec \
      EXTRA_ENV='- {name: HOME, value: /tmp}' VOLUME='{name: compile, emptyDir: {}}' \
      INIT="[{name: wait-seed, image: 'busybox:1.37', command: [sh, -c, 'until [ -e /c/.seeded ]; do sleep 1; done; ls -ln /c /c/vllm/torch_compile_cache | head'], securityContext: $csec, volumeMounts: [{name: compile, mountPath: /c}]}]" \
      start_seeded "$name" "$from"
  } 2>&1 | tee "$OUT/$name.txt"
  kubectl -n "$rns" delete pod "$name" --wait=false >/dev/null
}

start_seeded() {
  local name=$1 from=$2 uid dir
  (
    for _ in $(seq 1 120); do
      uid=$(kubectl -n "$PNS" get pod "$name" -o jsonpath='{.metadata.uid}' 2>/dev/null || true)
      [ -n "$uid" ] && tx test -d "/pods/$uid/volumes/kubernetes.io~empty-dir/compile" 2>/dev/null && break
      sleep 1
    done
    dir=/pods/$uid/volumes/kubernetes.io~empty-dir/compile
    py seed "/cc0/captures/$from" "$dir"
    py manifest "$dir" "/cc0/manifests/$name.before.json" | sed -n 1p
    tx ls -ln "$dir" "$dir/vllm/torch_compile_cache"
  ) &
  local seeder=$!
  start "$name" || true
  wait "$seeder"
  uid=$(kubectl -n "$PNS" get pod "$name" -o jsonpath='{.metadata.uid}')
  dir=/pods/$uid/volumes/kubernetes.io~empty-dir/compile
  echo "== (5) what the non-root start on the root-owned tree wrote"
  py manifest "$dir" "/cc0/manifests/$name.ready.json" >/dev/null
  py diff "/cc0/manifests/$name.before.json" "/cc0/manifests/$name.ready.json"
  kubectl -n "$PNS" exec "$name" -c vllm -- id
}

readonly_root() {
  local name=$1 from=$2
  tools_up
  {
    py copy "/cc0/captures/$from" "/cc0/trees/$name" none
    CACHE=qwen MOUNT_PATH=/models/other READ_ONLY=true start "$name" || echo "== (7) the start failed, as expected from the source"
    tail -25 "$OUT/$name.log" | cut -c1-300
  } 2>&1 | tee "$OUT/$name.txt"
  kubectl -n "$NS" delete pod "$name" --wait=false >/dev/null
}

small() {
  local name=$1 size=$2
  tools_up
  {
    CACHE=qwen VOLUME="{name: compile, emptyDir: {medium: Memory, sizeLimit: $size}}" start "$name" || echo "== (8) the start failed"
    kubectl -n "$NS" get pod "$name" -o jsonpath='{.status.phase} {.status.containerStatuses[0].state}{"\n"}'
    kubectl -n "$NS" exec "$name" -c vllm -- df -h /var/cache/modelwarm 2>/dev/null || true
    tail -40 "$OUT/$name.log" | cut -c1-300
  } 2>&1 | tee "$OUT/$name.txt"
  kubectl -n "$NS" delete pod "$name" --wait=false >/dev/null
}

# (6) The source is the pod's root, still in page cache as it is at capture. Modes alternate, reps times each.
copytime() {
  local from=$1 reps=${2:-5}
  tools_up
  {
    for _ in $(seq 1 "$reps"); do
      for mode in none file syncfs; do
        tx sync
        py capture "/cc0/trees/$from" "/cc0/copies/$from-$mode" "$mode"
      done
    done
    echo "cold page cache, a sync per file:"; drop_caches; py capture "/cc0/trees/$from" "/cc0/copies/$from-cold" file
    tx rm -rf /cc0/copies
  } 2>&1 | tee "$OUT/copytime-$from.txt"
}

# (10) The agent image has no shell, so an ephemeral container in the agent pod reads the files through the agent
# process's root, which is the agent container's own view of /proc.
nvidia() {
  local pod
  pod=$(kubectl -n modelwarm-system get pod -l app.kubernetes.io/name=modelwarm-agent --field-selector "spec.nodeName=$(kubectl get node -l playground/pool="$POOL" -o name | cut -d/ -f2)" -o name)
  # shellcheck disable=SC2016 # the ephemeral container's shell expands it
  kubectl -n modelwarm-system debug "$pod" --image=busybox:1.37 --target=agent --profile=sysadmin --quiet --attach=true -c "cc0-nvidia-$(date +%s)" -- sh -c '
    r=/proc/$(pidof modelwarm || echo 1)/root
    for f in $r/proc/driver/nvidia/version $r/proc/driver/nvidia/gpus/*/information; do echo "== ${f#$r}"; cat "$f"; done
    echo "== env NVIDIA_VISIBLE_DEVICES of the agent: $(tr "\0" "\n" < /proc/$(pidof modelwarm || echo 1)/environ | grep NVIDIA || echo unset)"' \
    2>&1 | tee "$OUT/nvidia-proc.txt"
}

case ${1:-} in
  cold) shift; cold "$@" ;;
  kept) shift; kept "$@" ;;
  nonroot) shift; nonroot "$@" ;;
  readonly) shift; readonly_root "$@" ;;
  small) shift; small "$@" ;;
  copytime) shift; copytime "$@" ;;
  nvidia) nvidia ;;
  *) sed -n '2,20p' "$0"; exit 2 ;;
esac
