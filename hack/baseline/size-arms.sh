#!/usr/bin/env bash
# Size arms on gpu3: Qwen2.5 7B and 32B, or the models SIZE_MODELS lists of 7b, 14b and 32b (such as "7b 14b"), smallest
# first. Each has a ModelCache of its own placed on gpu3 alone, in a namespace of their own (mw-size), so that no arm
# changes mw-bench/qwen or its compile caches. The question is a race: the agent's reader must read the weights before the engine asks for them. Every run records each cold-start phase, when the
# reader was created, started and finished, when the engine read its first shard and finished loading, and the
# revision's resident bytes by mincore just after the first shard and at Ready. These arms have no pass marks.
#   c    the ModelWarm volume with warm: None, so the engine reads the weights from disk
#   j    warm: OnMount
#   k0   as in compile-arms.sh: compileCache Capture with the revision's trees deleted first, warm OnMount
#   k    k0's pod again, started from k0's tree
#   pre  the last model only: arm j with the weights read wholly into RAM before the pod is created
# Every arm runs run.sh's arm j pod with the same flags. The page cache is dropped before every run. A run is void when
# the agent's log does not show the arm's warm (a reader of an earlier attempt still ran, say), arm k0 is not captured
# or arm k does not hit. A void run is kept under -void and runs once more.
# Usage: MW_CONTEXT=<kubectl context> hack/baseline/size-arms.sh <command>
#   prepare     the namespace and both caches, Ready on gpu3, and the engine image pulled there
#   facts       gpu3's CPU, RAM, GPU, driver and disks, and fio on its NVMe and on the disk that holds the images
#   run [r=3]   facts, then rounds: c, j, k0 and k of each model in turn. A finished run is kept, so a stopped session
#               resumes at the run it stopped in, from that run's start
#   pre [n=3]   arm pre, after run
#   report      by model and arm: medians with min and max, the race, and the gains of j over c and of k over j
#   clean       deletes the arms' pods and the tools pod. teardown also deletes both caches and the namespace
# Results: hack/baseline/results/size-arms/{facts,7b,14b,32b}/. Needs ModelWarm with compileCache.enabled. REPO_7B,
# REPO_14B and REPO_32B name other repositories, FIO_MB fio's file per job (2048), FIO_JOBS its job counts ("1 4"), FIO_FREE_PCT the
# share of each disk that fio must leave free (20).
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
NS=${SIZE_NS:-mw-size} POOL=${SIZE_POOL:-gpu3} OUT=$RESULTS/size-arms SAMPLER="" VOID=""
REPO_7B=${REPO_7B:-Qwen/Qwen2.5-7B-Instruct} REPO_32B=${REPO_32B:-Qwen/Qwen2.5-32B-Instruct}
REPO_14B=${REPO_14B:-Qwen/Qwen2.5-14B-Instruct}
read -ra MODELS <<<"${SIZE_MODELS:-7b 32b}"
on_exit() { [ -z "$SAMPLER" ] || kill "$SAMPLER" 2>/dev/null || true; }

repo_of() { case $1 in 7b) echo "$REPO_7B" ;; 14b) echo "$REPO_14B" ;; 32b) echo "$REPO_32B" ;; *) die "no model $1" ;; esac; }
use_model() { # model: CACHE and REV of its cache, which must be Ready on the node
  local phase
  CACHE=size-$1
  REV=$(revision)
  [ -n "$REV" ] || die "$NS/$CACHE has no revision: run prepare"
  phase=$(kubectl get nc "$NODE" -o jsonpath="{.status.revisions[?(@.name==\"$REV\")].phase}")
  [ "$phase" = Ready ] || die "$REV of $NS/$CACHE is '${phase:-absent}' on $POOL, not Ready: run prepare"
}
setup() {
  pin_context
  NODE=$(node_of "$POOL")
  [ -n "$NODE" ] || die "no node has the label playground/pool=$POOL"
  IMAGE=$(engine_image) STORE=$(store_dir)
  grep -q compile-volume-bytes <<<"$(kubectl -n modelwarm-system get ds modelwarm-agent -o jsonpath='{.spec.template.spec.containers[0].args}')" \
    || die "the chart's compileCache.enabled is off"
  [ -n "$(agent_of "$POOL")" ] || die "no ModelWarm agent runs on $POOL"
  echo "node $NODE, image $IMAGE, store $STORE"
}

prepare() {
  local m bytes phase=""
  setup
  mkdir -p "$OUT/facts"
  kubectl apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Namespace
metadata: {name: $NS, labels: {pod-security.kubernetes.io/enforce: privileged}}
YAML
  for m in "${MODELS[@]}"; do
    kubectl apply -f - >/dev/null <<YAML
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: size-$m, namespace: $NS}
spec:
  source: {huggingFace: {repo: $(repo_of $m), include: ["*.json", "*.safetensors", "*.txt"]}}
  placement: {nodeSelector: {playground/pool: $POOL}}
YAML
  done
  # The engine image, pulled while the node fetches, so that no arm pulls it.
  kubectl -n "$NS" delete pod size-pull --ignore-not-found --wait=true >/dev/null
  kubectl apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: size-pull, namespace: $NS, labels: {app: modelwarm-size-pull}}
spec:
  nodeSelector: {playground/pool: $POOL}
  tolerations: [{operator: Exists}]
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - {name: pull, image: $IMAGE, command: [sh, -c, ":"], env: [{name: NVIDIA_VISIBLE_DEVICES, value: void}]}
YAML
  echo "$(date +%H:%M:%S) waiting for the engine image on $POOL, then both caches (up to 90 minutes)"
  for _ in $(seq 1 1800); do
    phase=$(kubectl -n "$NS" get pod size-pull -o jsonpath='{.status.phase}')
    case $phase in Succeeded) break ;; Failed) die "the pull pod failed on $POOL" ;; esac
    sleep 1
  done
  [ "$phase" = Succeeded ] || die "the engine image was not on $POOL after 30 minutes"
  kubectl -n "$NS" get events --field-selector involvedObject.name=size-pull \
    -o custom-columns=LAST:.lastTimestamp,REASON:.reason,MESSAGE:.message | tee "$OUT/facts/pull.txt" | grep -E 'Pull' || true
  kubectl -n "$NS" delete pod size-pull --wait=false >/dev/null
  kubectl -n "$NS" wait "${MODELS[@]/#/mc/size-}" --for=condition=Ready --timeout=60m >/dev/null
  for m in "${MODELS[@]}"; do
    use_model "$m"
    bytes=$(kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.status.totalBytes}')
    echo "$m: $(repo_of "$m") at $(kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.status.commit}'), revision $REV, $bytes bytes, fetched in $(kubectl get nc "$NODE" -o jsonpath="{.status.revisions[?(@.name==\"$REV\")].fetchSeconds}") s"
  done | tee "$OUT/facts/models.txt"
}

# fio_disk NAME DIR: sequential direct reads of 1 MiB, queue depth 32, for each job count in FIO_JOBS, of files in DIR
# on the node, one file of FIO_MB per job. The files must leave FIO_FREE_PCT (20) of the disk free, above the
# kubelet's eviction threshold of 15%, or the disk is skipped with a line that says so.
fio_disk() {
  local d=$OUT/facts dir=/proc/1/root$2/mw-size-fio n max=1 df size free need
  for n in ${FIO_JOBS:-1 4}; do if [ "$n" -gt "$max" ]; then max=$n; fi; done
  df=$(on_node "$POOL" "mkdir -p '$2/mw-size-fio' && df -Pk '$2/mw-size-fio' | awk 'NR == 2 {print \$2, \$4}'")
  read -r size free <<<"$df"
  case "$size/$free" in /* | */ | *[!0-9/]*) die "no size and free space for $2 on $POOL: '$df'" ;; esac
  need=$(( max * ${FIO_MB:-2048} * 1024 + size * ${FIO_FREE_PCT:-20} / 100 ))
  if [ "$free" -lt "$need" ]; then
    echo "fio $1: skipped, $((free / 1024)) MiB free in $2, $((need / 1024)) MiB needed"
    return
  fi
  for n in ${FIO_JOBS:-1 4}; do
    tx "$POOL" fio --name=seq --directory="$dir" --size="${FIO_MB:-2048}M" --rw=read --bs=1M --direct=1 \
      --ioengine=libaio --iodepth=32 --numjobs="$n" --group_reporting --runtime=20 --time_based \
      --output-format=json > "$d/fio-$1-$n.json"
    python3 -c 'import json,sys;r=json.load(open(sys.argv[1]))["jobs"][0]["read"];print("fio %s, %s jobs: %.0f MB/s, %.0f IOPS" % (sys.argv[2], sys.argv[3], r["bw_bytes"]/1e6, r["iops"]))' \
      "$d/fio-$1-$n.json" "$1 ($2)" "$n"
  done
  tx "$POOL" rm -rf "$dir"
}

facts() {
  local d=$OUT/facts root has
  [ ! -e "$d/done" ] || { echo "facts are done"; return; }
  mkdir -p "$d"
  tools_up "$POOL"
  # containerd's root: the one k3s keeps, else the default.
  root=/var/lib/rancher/k3s/agent/containerd
  has=$(tx "$POOL" sh -c "[ -d '/proc/1/root$root' ] && echo yes || echo no")
  [ "$has" = yes ] || root=/var/lib/containerd
  {
    kubectl version -o json | python3 -c 'import json,sys;print("server", json.load(sys.stdin)["serverVersion"]["gitVersion"])'
    kubectl get node "$NODE" -o json | python3 -c 'import json,sys
n = json.load(sys.stdin)
for k in ("kubeletVersion", "containerRuntimeVersion", "kernelVersion", "osImage"): print(k, n["status"]["nodeInfo"][k])
print("capacity", json.dumps(n["status"]["capacity"], sort_keys=True))
for k, v in sorted(n["metadata"]["labels"].items()):
    if k == "node.kubernetes.io/instance-type" or k.startswith("nvidia.com/"): print("label", k, v)'
    echo "NodeCache gpu $(kubectl get nc "$NODE" -o jsonpath='{.status.gpu}'), io $(kubectl get nc "$NODE" -o jsonpath='{.status.io}')"
    echo "== CPU and RAM"
    on_node "$POOL" "lscpu; grep -E '^(MemTotal|MemAvailable|SwapTotal):' /proc/meminfo"
    echo "== GPU"
    on_node "$POOL" "nvidia-smi --query-gpu=name,memory.total,driver_version,pcie.link.gen.max,pcie.link.width.max --format=csv 2>&1 || echo 'no nvidia-smi on the host'"
    echo "== disks: the store and scratch at /mnt/nvme, the images at $root"
    on_node "$POOL" "lsblk -o NAME,TYPE,SIZE,ROTA,MODEL,MOUNTPOINTS; findmnt -T /mnt/nvme; findmnt -T '$root'; df -h /mnt/nvme '$root'"
  } 2>&1 | redact | tee "$d/node.txt"
  tx "$POOL" sh -c 'command -v fio >/dev/null || { apt-get update -qq && apt-get install -y -qq fio; } >/dev/null 2>&1'
  { fio_disk nvme /mnt/nvme; fio_disk images "$(dirname "$root")"; } | tee "$d/fio.txt"
  touch "$d/done"
}

resident() { # the node's time, the revision's resident bytes by mincore, the node's time again
  tx "$POOL" sh -c 'date -u +%Y-%m-%dT%H:%M:%S.%NZ; python3 - scan "$1" | sed -n 3p; date -u +%Y-%m-%dT%H:%M:%S.%NZ' \
    sh "/proc/1/root$STORE/revisions/$REV" < imagepages.py
}
# sample_at_shard POD FILE, in the background: resident once the engine's log shows its first shard. kubectl fails
# here until the container starts, and the sample counts only once the line is there. It ends with the script ($$).
sample_at_shard() {
  local log
  for _ in $(seq 1 3000); do
    kill -0 "$$" 2>/dev/null || return 0
    log=$(command kubectl -n "$NS" logs "$1" 2>/dev/null || true)
    if grep -q 'checkpoint shards:' <<<"$log"; then
      resident > "$2"
      return
    fi
    sleep 1
  done
}

run_one() { # model arm round
  local m=$1 a=$2 r=$3 p=$OUT/$1/$2-$3 pod=baseline-$1-$2-$3 variant=j started reader compiled
  mkdir -p "$OUT/$m"
  case $a in k0 | k) variant=k ;; esac
  kubectl -n "$NS" delete pod -l app=modelwarm-baseline --wait=true >/dev/null
  wait_no_reader "$POOL"
  rm -f "$p".*
  case $a in c) warm_policy None ;; *) warm_policy OnMount ;; esac
  case $a in
    k0) compile_cache None; compile_cache Capture ;;
    k) [ -n "$(entries)" ] || echo "no tree of $NS/$CACHE is listed on $POOL, so $pod cannot hit" >&2 ;;
  esac
  clean_scratch "$POOL"
  drop_caches "$POOL"
  if [ "$a" = pre ]; then
    tx "$POOL" bash -c 'TIMEFORMAT="the revision read into the page cache in %R s"; time find "$1" -type f -exec cat {} + > /dev/null' \
      bash "/proc/1/root$STORE/revisions/$REV" 2>&1 | tee "$p.pre.txt"
    resident >> "$p.pre.txt"
  fi
  started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  render "$m-$a" "$r" "$variant" "$POOL" | kubectl apply -f - >/dev/null
  echo "$(date +%H:%M:%S) $pod created"
  sample_at_shard "$pod" "$p.shard.txt" &
  SAMPLER=$!
  wait_ready "$pod"
  { resident; echo "MemAvailable $(mem_available "$POOL")"; } > "$p.ready.txt"
  for _ in $(seq 1 60); do kill -0 "$SAMPLER" 2>/dev/null || break; sleep 1; done
  kill "$SAMPLER" 2>/dev/null || true
  wait "$SAMPLER" 2>/dev/null || true
  SAMPLER=""
  for _ in $(seq 1 120); do
    [ -n "$(kubectl -n "$NS" get pod "$pod" -o jsonpath='{.metadata.annotations.modelwarm\.io/coldstart}')" ] && break
    sleep 1
  done
  trace "$POOL" "$pod" "$p" "$started"
  reader=$(sed -nE "s/.*warm started .*pod=$NS\/$pod .*readerPod=([^ ]+).*/\1/p" "$p.warm.log" | head -1)
  if [ -n "$reader" ]; then
    kubectl -n "$NODE_NS" get events --field-selector "involvedObject.name=$reader" -o json > "$p.reader.json"
  else
    echo '{"items": []}' > "$p.reader.json"
  fi
  kubectl -n "$NS" get pod "$pod" -o json | python3 -c 'import json,sys
p = json.load(sys.stdin); c = p["spec"]["containers"][0]
json.dump({"pod": p["metadata"]["name"], "node": p["spec"]["nodeName"], "created": p["metadata"]["creationTimestamp"],
           "image": c["image"], "command": c.get("command"), "args": c.get("args"), "resources": c.get("resources"),
           "env": {e["name"]: e.get("value") for e in c.get("env") or []},
           "volumes": sorted(v["name"] for v in p["spec"]["volumes"]), "conditions": p["status"]["conditions"],
           "restarts": p["status"]["containerStatuses"][0]["restartCount"],
           "coldstart": json.loads(p["metadata"].get("annotations", {}).get("modelwarm.io/coldstart", "null"))},
          sys.stdout, indent=1)' > "$p.pod.json"
  compiled=$(result_of "$pod")
  python3 - "$p" "$m" "$a" "$r" "$NS/$pod" "$compiled" "$started" <<'PY' > "$p.run.json.tmp"
import json, os, re, sys
from datetime import datetime, timedelta
p, model, arm, rnd, pod, compiled, started = sys.argv[1:]
def at(s):
    base, _, frac = s.replace("+00:00", "").rstrip("Z").partition(".")
    return datetime.strptime(base, "%Y-%m-%dT%H:%M:%S") + timedelta(microseconds=int((frac + "000000")[:6]))
pj = json.load(open(p + ".pod.json"))
t0 = at(pj["created"])
since = lambda s: round((at(s) - t0).total_seconds(), 3) if s else None
cond = {c["type"]: c["lastTransitionTime"] for c in pj["conditions"]}
trace = json.load(open(p + ".json"))
phases = {}
for x in trace["phases"]:
    phases[x["phase"]] = round(phases.get(x["phase"], 0) + x["duration"] / 1e9, 3)
lines = lambda path: [l.rstrip("\r\n") for l in open(path, newline="\n")]  # tqdm writes \r
first = lambda ls, text: next((l.split()[0] for l in ls if text in l), None)
log, warm = lines(p + ".log"), lines(p + ".warm.log")
mine = [l for l in warm if "pod=" + pod + " " in l + " "]
start = next((l for l in mine if " warm started " in l), None)
skip = next((l for l in mine if " warm skipped " in l), None)
reader = re.search(r"readerPod=(\S+)", start).group(1) if start else None
fin = next((l for l in warm if reader and " warm finished " in l and "readerPod=" + reader in l), None)
failed = next((l for l in warm if reader and " warm failed " in l and "readerPod=" + reader in l), None)
kv = lambda l, k: (re.search(k + r'=("[^"]*"|\S+)', l).group(1).strip('"') if l and re.search(k + "=", l) else None)
when = lambda e: e.get("lastTimestamp") or e.get("eventTime") or e["metadata"]["creationTimestamp"]
ev = [e for e in json.load(open(p + ".reader.json"))["items"] if at(when(e)) >= at(started)]
reader_started = next((when(e) for e in ev if e["reason"] == "Started"), None)
def sample(path):
    if not os.path.exists(path):
        return None
    ls = [l for l in lines(path) if l]
    m = re.search(r"resident: (\d+) files, ([0-9.]+) (GiB|MiB) \(([0-9.]+)% of the bytes\)", " ".join(ls))
    times = [l for l in ls if re.match(r"\d{4}-\d\d-\d\dT", l)]
    if not m:
        return {"error": " ".join(ls)[-300:]}
    return {"from_s": since(times[0]) if times else None, "to_s": since(times[1]) if len(times) > 1 else None,
            "gib": round(float(m.group(2)) / (1024 if m.group(3) == "MiB" else 1), 3), "pct": float(m.group(4))}
shard, loaded = first(log, "Loading safetensors checkpoint shards:"), first(log, "Loading weights took")
void = None
if any(" warm skipped " in l and "a reader runs" in l for l in mine):
    void = "a reader of an earlier attempt ran"
elif arm == "c" and not (skip and "warm is None" in skip):
    void = "arm c without the agent's 'warm skipped reason=warm is None'"
elif arm in ("j", "k0", "k") and not start:
    void = "no reader started: " + (skip or "no warm line")
elif arm == "k0" and compiled != "captured":
    void = "k0 not captured: " + compiled
elif arm == "k" and compiled != "hit":
    void = "k did not hit: " + compiled
elif pj["restarts"]:
    void = "the engine restarted"
out = {"model": model, "arm": arm, "round": int(rnd), "pod": pod, "void": void, "created": pj["created"],
       "ready_s": since(cond.get("Ready")), "containers_ready_s": since(cond.get("ContainersReady")),
       "total_s": trace["total"] / 1e9, "phases": phases, "compile_cache": compiled,
       "published_s": since(first(mine, " published ")), "warm": (start or skip or "").split(" INFO ", 1)[-1][:300],
       "reader_created_s": since(start.split()[0]) if start else None, "reader_started_s": since(reader_started),
       "reader_end_s": since(fin.split()[0]) if fin else None, "reader_read_s": float(kv(fin, "readSeconds")) if fin else None,
       "reader_failed": failed, "first_shard_s": since(shard), "loaded_s": since(loaded),
       "resident_at_shard": sample(p + ".shard.txt"), "resident_at_ready": sample(p + ".ready.txt"),
       "pre": sample(p + ".pre.txt") if arm == "pre" else None, "args": pj["args"], "resources": pj["resources"]}
out["reader_end_minus_first_shard_s"] = (round(out["reader_end_s"] - out["first_shard_s"], 3)
                                         if out["reader_end_s"] is not None and out["first_shard_s"] is not None else None)
json.dump(out, sys.stdout, indent=1)
PY
  mv "$p.run.json.tmp" "$p.run.json"
  VOID=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["void"] or "")' "$p.run.json")
  [ -z "$VOID" ] || echo "  $m $a-$r is void: $VOID"
}
arm() { # model arm round: skips a finished run. A void run is kept under -void and runs once more.
  local p=$OUT/$1/$2-$3 f
  [ ! -e "$p.run.json" ] || { echo "$1 $2-$3 is done"; return; }
  run_one "$@"
  [ -n "$VOID" ] || return 0
  for f in "$p".*; do mv "$f" "$p-void.${f#"$p".}"; done
  run_one "$@"
  [ -z "$VOID" ] || echo "  $1 $2-$3 is void twice and is kept as done"
}

run() {
  local rounds=${1:-3} r m a
  setup
  facts
  for r in $(seq 1 "$rounds"); do
    for m in "${MODELS[@]}"; do
      use_model "$m"
      for a in c j k0 k; do arm "$m" "$a" "$r"; done
    done
  done
  kubectl -n "$NS" delete pod -l app=modelwarm-baseline --wait=false >/dev/null
  report
}
pre() {
  local n=${1:-3} r m=${MODELS[${#MODELS[@]}-1]}
  setup
  tools_up "$POOL"
  use_model "$m"
  for r in $(seq 1 "$n"); do arm "$m" pre "$r"; done
  kubectl -n "$NS" delete pod -l app=modelwarm-baseline --wait=false >/dev/null
  report
}

report() {
  python3 - "$OUT" <<'PY'
import glob, json, os, statistics, sys
out = sys.argv[1]
for f in ("facts/models.txt", "facts/fio.txt"):
    if os.path.exists(os.path.join(out, f)):
        print("".join(open(os.path.join(out, f))))
runs = [json.load(open(f)) for f in sorted(glob.glob(os.path.join(out, "*", "*.run.json")))]
def span(rs, get):
    xs = [x for x in map(get, rs) if x is not None]
    return "%.1f (%.1f-%.1f)" % (statistics.median(xs), min(xs), max(xs)) if xs else "-"
med = lambda rs, get: statistics.median([x for x in map(get, rs) if x is not None] or [float("nan")])
gib = lambda k, f: lambda r: (r.get(k) or {}).get(f)
cols = [("Ready", lambda r: r["ready_s"]), ("trace total", lambda r: r["total_s"]),
        ("reader created", lambda r: r["reader_created_s"]), ("reader started", lambda r: r["reader_started_s"]),
        ("reader end", lambda r: r["reader_end_s"]), ("reader read", lambda r: r["reader_read_s"]),
        ("first shard", lambda r: r["first_shard_s"]), ("loaded", lambda r: r["loaded_s"]),
        ("reader end - first shard", lambda r: r["reader_end_minus_first_shard_s"]),
        ("resident at shard, GiB", gib("resident_at_shard", "gib")), ("resident at shard, %", gib("resident_at_shard", "pct")),
        ("sampled at", gib("resident_at_shard", "from_s")), ("resident at Ready, %", gib("resident_at_ready", "pct"))]
print("Seconds after the pod's creation (1 s resolution), median (min-max). Log lines carry the runtime's ns.")
for model in ("7b", "14b", "32b"):
    mr = [r for r in runs if r["model"] == model]
    if not mr:
        continue
    by = {a: [r for r in mr if r["arm"] == a and not r["void"]] for a in ("c", "j", "k0", "k", "pre")}
    print("\n## %s\n" % model)
    print("| arm | runs | " + " | ".join(c for c, _ in cols) + " |")
    print("|---|---|" + "---|" * len(cols))
    for a, rs in by.items():
        if rs:
            print("| %s | %d | " % (a, len(rs)) + " | ".join(span(rs, g) for _, g in cols) + " |")
    names = []
    for r in mr:
        names += [k for k in r["phases"] if k not in names]
    print("\n| arm | " + " | ".join(names) + " |")
    print("|---|" + "---|" * len(names))
    for a, rs in by.items():
        if rs:
            print("| %s | " % a + " | ".join(span(rs, lambda r, k=k: r["phases"].get(k)) for k in names) + " |")
    ready = lambda a: med(by[a], lambda r: r["ready_s"])
    if by["c"] and by["j"]:
        print("\ngain of j over c: %.1f s (median Ready)" % (ready("c") - ready("j")))
    if by["j"] and by["k"]:
        print("gain of k over j: %.1f s (median Ready)" % (ready("j") - ready("k")))
    if by["j"] and by["pre"]:
        print("gain of pre over j: %.1f s (median Ready)" % (ready("j") - ready("pre")))
    for r in mr:
        if r["void"]:
            print("void: %s %s-%d: %s" % (model, r["arm"], r["round"], r["void"]))
    print("\n| run | void | Ready | first shard | reader end | reader end - first shard | resident at shard | at Ready | warm |")
    print("|---|---|---|---|---|---|---|---|---|")
    for r in mr:
        rs, rr = r["resident_at_shard"] or {}, r["resident_at_ready"] or {}
        print("| %s-%d | %s | %s | %s | %s | %s | %s %% at %s s | %s %% | %s |" % (r["arm"], r["round"], r["void"] or "", r["ready_s"],
              r["first_shard_s"], r["reader_end_s"], r["reader_end_minus_first_shard_s"], rs.get("pct"), rs.get("from_s"),
              rr.get("pct"), r["warm"][:80]))
    flags = {json.dumps([r["args"], r["resources"]], sort_keys=True) for r in mr}
    print("flags: " + ("equal in every run: " if len(flags) == 1 else "DIFFER between runs: ") + "; ".join(sorted(flags)))
PY
}

clean() {
  kubectl -n "$NS" delete pod -l 'app in (modelwarm-baseline, modelwarm-gpu-tools, modelwarm-size-pull)' --wait=false >/dev/null
}

case ${1:-} in
  prepare) prepare ;;
  facts) setup; facts ;;
  run) shift; run "$@" ;;
  pre) shift; pre "$@" ;;
  report) report ;;
  clean) pin_context; clean ;;
  teardown) pin_context; clean; kubectl delete namespace "$NS" --ignore-not-found --wait=true >/dev/null ;;
  *) sed -n '2,25p' "$0"; exit 2 ;;
esac
