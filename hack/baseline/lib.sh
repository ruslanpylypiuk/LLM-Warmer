# Sourced from hack/baseline by compile-arms.sh, iw0.sh, size-arms.sh and twonode.sh: the context pin, the privileged
# tools pod that reaches a GPU node with kubectl alone, arm j's pod with the engine image pinned by digest, and the
# node states the arms start from. A function whose output is a state prints it, and fails when a call fails, so a
# failed kubectl or crictl never reads as a state.
# shellcheck shell=bash disable=SC2153 # NODE, POOL, REV and STORE are the caller's
NS=mw-bench CACHE=qwen MWCTL=../../bin/mwctl NODE_NS=${NODE_NS:-modelwarm-system-node}
RESULTS=${RESULTS:-results} POD_TMPL=${POD_TMPL:-pod.yaml.tmpl} SCRATCH=${SCRATCH:-/mnt/nvme/scratch}
TOOLS_IMAGE=${TOOLS_IMAGE:-python:3.12-slim}

die() { echo "$*" >&2; exit 1; }
on_exit() { :; }

# A cluster behind a port-forward drops a connection now and then. A kubectl that never reached the API server is
# tried again, for a minute; any other failure is returned as it is. A manifest on stdin is kept for the next try.
# KUBECTL is the binary's path: on bash 3.2 (macOS), under set -e, a failed `command kubectl` can end the shell despite ||.
KUBECTL=$(type -P kubectl) || die "no kubectl on the PATH"
kubectl() {
  local tmp rc=0 i stdin=""
  tmp=$(mktemp -d)
  case " $* " in *" -f - "*) stdin=$tmp/in; cat > "$stdin" ;; esac
  for i in $(seq 1 12); do
    rc=0
    if [ -n "$stdin" ]; then
      "$KUBECTL" "$@" < "$stdin" 2> "$tmp/err" || rc=$?
    else
      "$KUBECTL" "$@" 2> "$tmp/err" || rc=$?
    fi
    if [ "$rc" -eq 0 ] || [ "$i" -eq 12 ] ||
      ! grep -qE 'Unable to connect to the server|TLS handshake timeout|The connection to the server .* was refused' "$tmp/err"; then
      break
    fi
    echo "kubectl retry $i: $(head -1 "$tmp/err")" >&2
    sleep 5
  done
  cat "$tmp/err" >&2
  rm -f "$tmp/in" "$tmp/err"
  rmdir "$tmp"
  return "$rc"
}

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
  annotations: {modelwarm.io/cache: '"$CACHE"'}' "$POD_TMPL" | sed -e "s|__ARM__|$1|g" -e "s|__RUN__|$2|g" \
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

# The compile cache of the revision REV of cache CACHE on node NODE of pool POOL, for arms k0 and k.
entries() { # the trees of NS and REV that the node lists, one name a line
  local nc
  nc=$(kubectl get nc "$NODE" -o json) || return
  python3 -c 'import json,sys
for e in json.load(sys.stdin)["spec"].get("compileCaches") or []:
    if e["namespace"] == sys.argv[1] and e["revision"] == sys.argv[2]: print(e["name"])' "$NS" "$REV" <<<"$nc"
}
opted_in() { # yes or no: the node lists NS in the revision's compileNamespaces
  local nc
  nc=$(kubectl get nc "$NODE" -o json) || return
  python3 -c 'import json,sys
r = [r for r in json.load(sys.stdin)["spec"].get("revisions") or [] if r["name"] == sys.argv[1]]
print("yes" if r and sys.argv[2] in (r[0].get("compileNamespaces") or []) else "no")' "$REV" "$NS" <<<"$nc"
}
gone() { # tree names: yes when none is listed or on the node's disk, else no
  local listed disk t
  listed=$(entries) || return
  disk=$(tx "$POOL" sh -c "ls -A '/proc/1/root$STORE/compile' 2>/dev/null; echo END") || return
  case $disk in *END) ;; *) return 1 ;; esac
  for t in "$@"; do
    if grep -qxF "$t" <<<"$listed
$disk"; then echo no; return; fi
  done
  echo yes
}
# compile_cache None|Capture: sets the cache's compileCache and waits until the node follows. None waits for the
# agent to delete the trees, the product's own removal.
compile_cache() {
  local trees cond in g
  trees=$(entries)
  kubectl -n "$NS" patch mc "$CACHE" --type=merge -p "{\"spec\":{\"compileCache\":\"$1\"}}" >/dev/null
  for _ in $(seq 1 180); do
    in=$(opted_in)
    if [ "$1" = None ]; then
      # shellcheck disable=SC2086 # tree names hold no spaces
      g=$(gone $trees)
      [ "$in" = no ] && [ "$g" = yes ] && return
    else
      cond=$(kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.status.conditions[?(@.type=="CompileCache")].status}')
      [ "$in" = yes ] && [ "$cond" = True ] && return
    fi
    sleep 1
  done
  die "$POOL did not follow compileCache: $1 of $NS/$CACHE in 3 minutes"
}
result_of() { # pod: the compile cache result the controller recorded, or none
  local r
  r=$(kubectl -n "$NS" get pod "$1" -o jsonpath='{.status.conditions[?(@.type=="modelwarm.io/compile-cache")].reason}') || return
  r=$(tr '[:upper:]' '[:lower:]' <<<"$r")
  echo "${r:-none}"
}
# warm_policy None|OnMount: sets the cache's warm and waits until the node's NodeCache follows.
warm_policy() {
  local w
  kubectl -n "$NS" patch mc "$CACHE" --type=merge -p "{\"spec\":{\"warm\":\"$1\"}}" >/dev/null
  for _ in $(seq 1 60); do
    w=$(kubectl get nc "$NODE" -o jsonpath="{.spec.revisions[?(@.name==\"$REV\")].warm}")
    [ "$w" = "$1" ] && return
    sleep 1
  done
  die "$POOL did not follow warm: $1 of $NS/$CACHE in a minute"
}

wait_no_reader() { # pool: until no warm reader runs on the node, such as one an interrupted run left
  local node left
  node=$(node_of "$1")
  for _ in $(seq 1 600); do
    left=$(kubectl -n "$NODE_NS" get pod --field-selector "spec.nodeName=$node" -o name)
    left=$(grep '/mw-warm-' <<<"$left" || true)
    [ -z "$left" ] && return
    sleep 1
  done
  die "a warm reader still runs on $1 after 10 minutes: $left"
}

# no_model POOL [LABEL]: the node loses LABEL, then the revision REV: out of its NodeCache and off its disk.
no_model() {
  local node nc disk
  node=$(node_of "$1")
  [ -z "${2:-}" ] || kubectl label node "$node" "$2-" >/dev/null
  for _ in $(seq 1 180); do
    nc=$(kubectl get nc "$node" --ignore-not-found \
      -o jsonpath="{.spec.revisions[?(@.name==\"$REV\")].name}{.status.revisions[?(@.name==\"$REV\")].name}")
    disk=$(tx "$1" sh -c "if [ -e '/proc/1/root$STORE/revisions/$REV' ]; then echo present; else echo absent; fi")
    [ -z "$nc" ] && [ "$disk" = absent ] && return
    sleep 2
  done
  die "$1 still holds $REV"
}

# no_image POOL DIR: the node loses every image of IMAGE's repository once no pod there names one, and keeps every
# other image. The image lists before and after go to DIR. crictl images ignores a repository argument on the
# playground, so the repository is matched here. crictl rmi removes every name of an image, so an image that also has
# a name of another repository is refused.
no_image() {
  local node users before ids after i
  node=$(node_of "$1")
  for _ in $(seq 1 120); do
    users=$(kubectl get pod -A --field-selector "spec.nodeName=$node" -o json | python3 -c "$IMAGES_PY" users "$IMAGE")
    [ -z "$users" ] && break
    sleep 1
  done
  [ -z "$users" ] || die "pods on $1 name an image of the repository of $IMAGE: $users"
  before=$(on_node "$1" "crictl images -o json")
  printf '%s\n' "$before" > "$2/images-before.json"
  ids=$(python3 -c "$IMAGES_PY" ids "$IMAGE" < "$2/images-before.json")
  # crictl's default 2 s timeout ends the call before containerd has removed a 10 GB image on EBS
  for i in $ids; do on_node "$1" "crictl --timeout 10m rmi $i" >/dev/null; done
  after=$(on_node "$1" "crictl images -o json")
  printf '%s\n' "$after" > "$2/images-after.json"
  python3 -c "$IMAGES_PY" check "$IMAGE" "$2/images-before.json" < "$2/images-after.json"
}
IMAGES_PY='import json, sys
def repo(ref):
    name = ref.split("@", 1)[0]
    head, _, last = name.rpartition("/")
    name = (head + "/" if head else "") + last.split(":", 1)[0]
    first = name.split("/", 1)[0]
    if "/" not in name:
        name = "docker.io/library/" + name
    elif not ("." in first or ":" in first or first == "localhost"):
        name = "docker.io/" + name
    if name.count("/") == 1 and name.startswith("docker.io/"):
        name = "docker.io/library/" + name.split("/", 1)[1]
    return name
cmd, want = sys.argv[1], repo(sys.argv[2])
if cmd == "users":
    for p in json.load(sys.stdin)["items"]:
        s = p["spec"]
        refs = [c.get("image", "") for k in ("containers", "initContainers", "ephemeralContainers") for c in s.get(k) or []]
        refs += [v["image"].get("reference", "") for v in s.get("volumes") or [] if v.get("image")]
        if any(r and repo(r) == want for r in refs):
            print(p["metadata"]["namespace"] + "/" + p["metadata"]["name"])
    sys.exit()
names = lambda i: (i.get("repoTags") or []) + (i.get("repoDigests") or [])
ours = lambda i: any(repo(n) == want for n in names(i))
now = json.load(sys.stdin)["images"]
if cmd == "ids":
    for i in now:
        if ours(i):
            other = [n for n in names(i) if repo(n) != want]
            if other:
                sys.exit("image %s is also named %s: remove it by hand" % (i["id"], " ".join(other)))
            print(i["id"])
    sys.exit()
before = json.load(open(sys.argv[3]))["images"]
left = [n for i in now if ours(i) for n in names(i)]
if left:
    sys.exit("still on the node: " + " ".join(left))
ids = {i["id"] for i in now}
lost = [" ".join(names(i)) or i["id"] for i in before if not ours(i) and i["id"] not in ids]
if lost:
    sys.exit("other images went too: " + "; ".join(lost))
print("removed %d image(s) of %s; the other %d image(s) remain" % (sum(1 for i in before if ours(i)), want, len(before) - sum(1 for i in before if ours(i))))'

redact() { python3 -c 'import re,sys
for l in sys.stdin:
    l = re.sub(r"\bi-[0-9a-f]{8,17}\b", "i-REDACTED", l)
    l = re.sub(r"\b[0-9]{12}\.dkr\.ecr\.[a-z0-9.-]+", "ECR-REDACTED", l)
    sys.stdout.write(re.sub(r"\barn:aws[a-z-]*:[^\s\"]*", "ARN-REDACTED", l))'
}
