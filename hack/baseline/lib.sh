# Sourced from hack/baseline by compile-arms.sh and iw0.sh: the context pin, the privileged tools pod that reaches a
# GPU node with kubectl alone, and arm j's pod with the engine image pinned by digest.
# shellcheck shell=bash
NS=mw-bench CACHE=qwen MWCTL=../../bin/mwctl
RESULTS=${RESULTS:-results} POD_TMPL=${POD_TMPL:-pod.yaml.tmpl} SCRATCH=${SCRATCH:-/mnt/nvme/scratch}
TOOLS_IMAGE=${TOOLS_IMAGE:-python:3.12-slim}

die() { echo "$*" >&2; exit 1; }
on_exit() { :; }

# The caller names the cluster in MW_CONTEXT. A run starts only if that is the current context, and every later
# kubectl and mwctl reads a copy of the kubeconfig that holds that context alone, so a context switch midway changes
# nothing.
pin_context() {
  local current
  [ -n "${MW_CONTEXT:-}" ] || die "set MW_CONTEXT to the kubectl context of the cluster to run on"
  current=$(kubectl config current-context 2>/dev/null || true)
  [ "$current" = "$MW_CONTEXT" ] || die "the current kubectl context is '$current', not MW_CONTEXT '$MW_CONTEXT'"
  PINNED=$(mktemp)
  trap 'on_exit || true; rm -f "$PINNED"' EXIT
  kubectl config view --minify --flatten > "$PINNED"
  export KUBECONFIG=$PINNED
  [ -x "$MWCTL" ] || die "no $MWCTL: run make build"
}

node_of() { kubectl get node -l "playground/pool=$1" -o jsonpath='{.items[0].metadata.name}'; }
agent_of() {
  kubectl -n modelwarm-system get pod -l app.kubernetes.io/name=modelwarm-agent \
    --field-selector "spec.nodeName=$(node_of "$1")" -o jsonpath='{.items[0].metadata.name}'
}
revision() { kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.status.resolvedRevision}'; }
store_dir() {
  kubectl -n modelwarm-system get ds modelwarm-agent -o json | python3 -c 'import json,sys
a=json.load(sys.stdin)["spec"]["template"]["spec"]["containers"][0]["args"]
print(next(x.split("=",1)[1] for x in a if x.startswith("--store-host-dir=")))'
}

# The engine image by digest: ENGINE_IMAGE, or the digest gpu1 holds for the baseline's tag.
engine_image() {
  if [ -n "${ENGINE_IMAGE:-}" ]; then
    case $ENGINE_IMAGE in *@sha256:*) echo "$ENGINE_IMAGE"; return ;; esac
    die "ENGINE_IMAGE must name a digest, as image@sha256:<64 hex>"
  fi
  kubectl get node "$(node_of gpu1)" -o json | python3 -c 'import json,sys
for i in json.load(sys.stdin)["status"]["images"]:
    names = i.get("names") or []
    pinned = [n for n in names if "/vllm/vllm-openai@sha256:" in n]
    if pinned and any(n.endswith("/vllm/vllm-openai:v0.35.0") for n in names):
        print(pinned[0])
        sys.exit()
sys.exit("gpu1 holds no vllm/vllm-openai:v0.35.0 with a digest: set ENGINE_IMAGE")'
}

# tools_up POOL: a privileged pod in the host's PID namespace on that pool's node. It drops the page cache, reads the
# node's files through /proc/1/root and runs the node's own commands through nsenter.
tools_up() {
  local pod=gpu-tools-$1
  if ! kubectl -n "$NS" get pod "$pod" >/dev/null 2>&1; then
    sed -e "s|__POOL__|$1|g" -e "s|__NAMESPACE__|$NS|" -e "s|__TOOLS_IMAGE__|$TOOLS_IMAGE|" gpu-tools.yaml.tmpl \
      | kubectl apply -f - >/dev/null
  fi
  kubectl -n "$NS" wait --for=condition=Ready "pod/$pod" --timeout=5m >/dev/null
}
tx() { local pool=$1; shift; kubectl -n "$NS" exec -i "gpu-tools-$pool" -- "$@"; }
on_node() { tx "$1" nsenter -t 1 -m -u -i -n -p -- sh -c "$2"; }
drop_caches() { tx "$1" sh -c 'sync; echo 3 > /proc/sys/vm/drop_caches'; }
# shellcheck disable=SC2016 # awk's fields
mem_available() { tx "$1" awk '/^MemAvailable:/ {printf "%.2f GiB\n", $2 / 1048576}' /proc/meminfo; }
# node_helper POOL ARGS: imagepages.py in the tools pod, as root with every capability, so mincore never lies to it.
node_helper() { local pool=$1; shift; tx "$pool" python3 - "$@" < imagepages.py; }
clean_scratch() { tx "$1" sh -c "rm -rf /proc/1/root$SCRATCH/hf-* /proc/1/root$SCRATCH/compile-run-*"; }

# render ARM RUN VARIANT [POOL]: arm j's pod as run.sh writes it, the image by digest. Variant k, the pod of arms k0
# and k, also drops the pod's own compile cache variables and hostPath, so the webhook adds its volume, and keeps one hf
# directory for every run, since the pod key hashes the volumes. POOL pins the pod to that pool's node.
render() {
  local args=(-e '/__MODELS_VOLUME__/d' -e '/name: models, mountPath/d' -e '/HF_HUB_OFFLINE/d'
    -e "s|^      image: .*|      image: $IMAGE|")
  if [ -n "${4:-}" ]; then args+=(-e "s|playground/pool: gpu1|playground/pool: $4|"); else args+=(-e '/nodeSelector:/d'); fi
  [ "$3" = k ] && args+=(-e '/name: TORCHINDUCTOR_CACHE_DIR,/d' -e '/name: TRITON_CACHE_DIR,/d' -e '/name: VLLM_CACHE_ROOT,/d'
    -e '/name: compile, mountPath/d' -e '/- name: compile$/d' -e '/__COMPILE_DIR__/d' -e '/Fresh per run/d'
    -e 's|hf-__ARM__-__RUN__|hf-k|')
  # shellcheck disable=SC2016 # the kubelet expands it
  sed "${args[@]}" -e '/^  labels:/a\
  annotations: {modelwarm.io/cache: qwen}' "$POD_TMPL" | sed -e "s|__ARM__|$1|g" -e "s|__RUN__|$2|g" \
    -e "s|__NAMESPACE__|$NS|" -e 's|__MODEL_ARG__|$(MODELWARM_MODEL_PATH)|' -e 's|__EXTRA_ARGS__||' \
    -e "s|__COMPILE_DIR__|compile-run-$1-$2|"
}

wait_ready() { # pod: waits up to 25 minutes for Ready, and fails as soon as the pod does
  local state=""
  for _ in $(seq 1 1500); do
    state=$(kubectl -n "$NS" get pod "$1" -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Ready")].status}')
    case $state in */True) return ;; Failed/* | Succeeded/*) break ;; esac
    sleep 1
  done
  kubectl -n "$NS" logs "$1" --tail=30 >&2 || true
  die "$1 did not become Ready: $state"
}

# trace POOL POD PREFIX SINCE: the pod's cold-start trace and log, and the agent's mount, warm and compile cache lines
# since SINCE, saved as PREFIX.json, .log and .warm.log.
trace() {
  "$MWCTL" coldstart -n "$NS" -o json "pod/$2" > "$3.json"
  kubectl -n "$NS" logs "$2" --timestamps > "$3.log"
  kubectl -n modelwarm-system logs "$(agent_of "$1")" -c agent --since-time="$4" --timestamps \
    | grep -E 'published|publish refused|warm (started|skipped|finished|failed)|compile cache' > "$3.warm.log" || true
  python3 -c 'import json,sys;t=json.load(open(sys.argv[1]));print(sys.argv[2], "total %.1fs" % (t["total"]/1e9), " ".join("%s=%.1f" % (p["phase"], p["duration"]/1e9) for p in t["phases"] if p["duration"]))' "$3.json" "$2"
}
