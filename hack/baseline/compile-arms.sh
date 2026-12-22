#!/usr/bin/env bash
# Arms j, k0 and k of decision 0003 (Measurement) on gpu1, alternated in one session, and the mount time of the compile
# cache volume over 20 pods.
#   j   run.sh's arm j, with the engine image pinned by digest
#   k0  the same pod without its own compile cache variables and hostPath, in a cache with compileCache: Capture, so
#       the webhook gives it the compile cache volume and the readiness gate. Before each run the cache goes to None
#       and back, and the agent deletes the namespace's trees, so the pod starts empty and is captured.
#   k   k0's pod again, right after a k0 run, so it starts from that tree. A run whose result is not hit is void.
# The page cache is dropped before every run, as for run.sh.
# Needs ModelWarm with compileCache.enabled and the ModelCache mw-bench/qwen Ready on gpu1.
# Usage: MW_CONTEXT=<kubectl context> hack/baseline/compile-arms.sh run [rounds=5] | mounts [pods=20] | report
#   run     rounds of j, k0 and k. A finished round is kept, so a run that stopped resumes where it stopped.
#   mounts  pods that mount a compile cache volume one after the other, seeded from arm k's tree, then empty
#   report  each arm against its pass mark in 0003
# Results: hack/baseline/results/{j4,k0,k,kvoid}-<run>.{json,log,warm.log} and results/compile-arms/. J_AS=j4 names
# arm j's results, and a void arm k run is saved as kvoid.
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
POOL=gpu1 J_AS=${J_AS:-j4}
OUT=$RESULTS/compile-arms
mkdir -p "$OUT"

entries() { # the namespace's trees on the node, one name a line
  kubectl get nc "$NODE" -o json | python3 -c 'import json,sys
for e in json.load(sys.stdin)["spec"].get("compileCaches") or []:
    if e["namespace"] == sys.argv[1]: print(e["name"])' "$NS"
}
opted_in() {
  kubectl get nc "$NODE" -o json | python3 -c 'import json,sys
r = [r for r in json.load(sys.stdin)["spec"].get("revisions") or [] if r["name"] == sys.argv[1]]
sys.exit(not r or sys.argv[2] not in (r[0].get("compileNamespaces") or []))' "$REV" "$NS"
}
gone() { # tree names: none is listed or on the node's disk
  local now t
  now=$(entries; tx "$POOL" ls -A "/proc/1/root$STORE/compile" 2>/dev/null || true)
  for t in "$@"; do grep -qxF "$t" <<<"$now" && return 1; done
  return 0
}
# compile_cache None|Capture: sets the cache's compileCache and waits until the node follows. None waits for the
# agent to delete the trees, the product's own removal.
compile_cache() {
  local trees cond
  # shellcheck disable=SC2207 # tree names hold no spaces
  trees=($(entries))
  kubectl -n "$NS" patch mc "$CACHE" --type=merge -p "{\"spec\":{\"compileCache\":\"$1\"}}" >/dev/null
  for _ in $(seq 1 180); do
    if [ "$1" = None ]; then
      ! opted_in && gone ${trees[@]+"${trees[@]}"} && return
    else
      cond=$(kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.status.conditions[?(@.type=="CompileCache")].status}')
      opted_in && [ "$cond" = True ] && return
    fi
    sleep 1
  done
  die "the node did not follow compileCache: $1 in 3 minutes"
}

setup() {
  pin_context
  NODE=$(node_of "$POOL") REV=$(revision) IMAGE=$(engine_image) STORE=$(store_dir)
  grep -q compile-volume-bytes <<<"$(kubectl -n modelwarm-system get ds modelwarm-agent -o jsonpath='{.spec.template.spec.containers[0].args}')" \
    || die "the chart's compileCache.enabled is off"
  tools_up "$POOL"
  kubectl -n "$NS" patch mc "$CACHE" --type=merge -p '{"spec":{"warm":"OnMount"}}' >/dev/null
  for _ in $(seq 1 30); do
    [ "$(kubectl get nc "$NODE" -o jsonpath="{.spec.revisions[?(@.name==\"$REV\")].warm}")" = OnMount ] && break
    sleep 1
  done
  echo "revision $REV, image $IMAGE, node $NODE"
}

result_of() { # pod: the compile cache result the controller recorded, or none
  kubectl -n "$NS" get pod "$1" -o jsonpath='{.status.conditions[?(@.type=="modelwarm.io/compile-cache")].reason}' \
    | tr '[:upper:]' '[:lower:]' | grep . || echo none
}

run_arm() { # arm, run
  local arm=$1 run=$2 pod=baseline-$1-$2 save=$1 variant=k started result
  [ "$arm" = j ] && save=$J_AS variant=j
  kubectl -n "$NS" delete pod -l app=modelwarm-baseline --wait=true >/dev/null 2>&1 || true
  case $arm in
    k0) compile_cache None; compile_cache Capture ;;
    k) [ -n "$(entries)" ] || echo "no tree of $NS is listed on $POOL, so $pod cannot hit" >&2 ;;
  esac
  clean_scratch "$POOL"
  drop_caches "$POOL"
  started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  render "$arm" "$run" "$variant" | kubectl apply -f - >/dev/null
  echo "$(date +%H:%M:%S) $pod created"
  wait_ready "$pod"
  for _ in $(seq 1 120); do
    [ -n "$(kubectl -n "$NS" get pod "$pod" -o jsonpath='{.metadata.annotations.modelwarm\.io/coldstart}')" ] && break
    sleep 1
  done
  result=$(result_of "$pod")
  [ "$arm" = k ] && [ "$result" != hit ] && save=kvoid
  trace "$POOL" "$pod" "$RESULTS/$save-$run" "$started"
  kubectl -n "$NS" get pod "$pod" -o json | python3 -c 'import json,sys
p = json.load(sys.stdin)
vol = [v["csi"]["volumeAttributes"] for v in p["spec"]["volumes"] if v.get("csi") and v["csi"].get("readOnly") is False]
json.dump({"arm": sys.argv[1], "pod": p["metadata"]["name"], "image": p["spec"]["containers"][0]["image"],
           "created": p["metadata"]["creationTimestamp"], "conditions": p["status"]["conditions"],
           "readinessGates": p["spec"].get("readinessGates", []), "compileVolume": vol[0] if vol else None,
           "coldstart": json.loads(p["metadata"].get("annotations", {}).get("modelwarm.io/coldstart", "null"))},
          sys.stdout, indent=1)' "$save" > "$OUT/$save-$run.pod.json"
  echo "  $save-$run: compile cache $result"
}

# Refuses to mix this session's results with another's of the same name, such as the dry run's.
own() {
  local f
  for f in "$RESULTS/$1"-[0-9]*.json; do
    [ -e "$f" ] || continue
    [ -e "$OUT/$(basename "${f%.json}").pod.json" ] || die "$f is not from this script: set J_AS, or move it"
  done
}

run() {
  local rounds=${1:-5} r a
  for a in "$J_AS" k0 k kvoid; do own "$a"; done
  setup
  compile_cache Capture
  for r in $(seq 1 "$rounds"); do
    if [ -e "$OUT/$J_AS-$r.pod.json" ] && [ -e "$OUT/k0-$r.pod.json" ] && { [ -e "$OUT/k-$r.pod.json" ] || [ -e "$OUT/kvoid-$r.pod.json" ]; }; then
      echo "round $r is done"
      continue
    fi
    rm -f "$OUT"/*-"$r".pod.json "$RESULTS/$J_AS-$r".* "$RESULTS/k0-$r".* "$RESULTS/k-$r".* "$RESULTS/kvoid-$r".*
    run_arm j "$r"
    run_arm k0 "$r"
    run_arm k "$r"
  done
  kubectl -n "$NS" delete pod -l app=modelwarm-baseline --wait=false >/dev/null 2>&1 || true
  report
}

mount_pod() { # name, key: a pod whose only volume is a compile cache volume of the revision with that key
  cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1, namespace: $NS, labels: {app: modelwarm-mount}}
spec:
  nodeSelector: {playground/pool: $POOL}
  tolerations: [{operator: Exists}]
  terminationGracePeriodSeconds: 1
  securityContext: {runAsNonRoot: true, runAsUser: 1000, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: c
      image: ${MOUNT_POD_IMAGE:-busybox:1.37}
      command: [sleep, "3600"]
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      volumeMounts: [{name: cc, mountPath: /cache}]
  volumes:
    - {name: cc, csi: {driver: modelwarm.io, readOnly: false, volumeAttributes: {revision: $REV, compileKey: "$2"}}}
YAML
}

# The volumes of these pods carry their key by hand, so the agent copies arm k's tree into the seeded ones as it does
# for arm k, and the controller never captures them.
mounts() {
  local n=${1:-20} key started variant k i
  setup
  key=$(kubectl get nc "$NODE" -o json | python3 -c 'import json,sys
e = [e for e in json.load(sys.stdin)["spec"].get("compileCaches") or [] if e["namespace"] == sys.argv[1]]
print(e[0]["podKey"] if e else "")' "$NS")
  [ -n "$key" ] || die "no tree of $NS on $POOL: run the arms first"
  kubectl -n "$NS" delete pod -l app=modelwarm-mount --wait=true >/dev/null
  started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  for variant in seeded empty; do
    k=$key
    [ "$variant" = empty ] && k="sha256:$(printf '%064d' 0)"
    for i in $(seq 1 "$n"); do
      mount_pod "mw-mount-$variant-$i" "$k" | kubectl apply -f - >/dev/null
      kubectl -n "$NS" wait --for=condition=Ready "pod/mw-mount-$variant-$i" --timeout=2m >/dev/null
    done
  done
  for i in $(kubectl -n "$NS" get pod -l app=modelwarm-mount -o name); do
    echo "${i#pod/} $(kubectl -n "$NS" exec "${i#pod/}" -- sh -c 'find /cache -type f 2>/dev/null | wc -l')"
  done > "$OUT/mounts.files"
  sleep 2
  kubectl -n modelwarm-system logs "$(agent_of "$POOL")" -c agent --since-time="$started" --timestamps \
    | grep -E 'mw-mount-' > "$OUT/mounts.log" || true
  kubectl -n "$NS" delete pod -l app=modelwarm-mount --wait=false >/dev/null
  report
}

report() {
  python3 - "$OUT" "$J_AS" <<'PY'
import glob, json, math, os, re, statistics, sys
from datetime import datetime
out, j = sys.argv[1], sys.argv[2]
when = lambda s: datetime.strptime(s, "%Y-%m-%dT%H:%M:%SZ")
runs = {}
for path in sorted(glob.glob(os.path.join(out, "*.pod.json"))):
    p = json.load(open(path))
    c = {x["type"]: when(x["lastTransitionTime"]) for x in p["conditions"]}
    t0 = when(p["created"])
    result = next((x["reason"].lower() for x in p["conditions"] if x["type"] == "modelwarm.io/compile-cache"), "none")
    runs.setdefault(p["arm"], []).append({"pod": p["pod"], "cr": (c["ContainersReady"] - t0).total_seconds(),
        "ready": (c["Ready"] - t0).total_seconds(), "gate": (c["Ready"] - c["ContainersReady"]).total_seconds(),
        "result": result, "reported": (p["coldstart"] or {}).get("compileCache", {}).get("result", "none")})
med = lambda rs, k: statistics.median(r[k] for r in rs)
span = lambda rs, k: "%.0f (%.0f-%.0f)" % (med(rs, k), min(r[k] for r in rs), max(r[k] for r in rs))
print("| arm | runs | created to ContainersReady, s | created to Ready, s | Ready after ContainersReady, max s | results |")
print("|---|---|---|---|---|---|")
for arm in (j, "k0", "k", "kvoid"):
    rs = runs.get(arm)
    if rs:
        print("| %s | %d | %s | %s | %.0f | %s |" % (arm, len(rs), span(rs, "cr"), span(rs, "ready"),
              max(r["gate"] for r in rs), ", ".join("%s %s/%s" % (r["pod"], r["result"], r["reported"]) for r in rs)))
mark = lambda ok, text: print("%s  %s" % ("PASS" if ok else "FAIL", text))
print()
if runs.get(j) and runs.get("k0"):
    jr, k0 = med(runs[j], "ready"), runs["k0"]
    mark(med(k0, "cr") <= jr + 1, "k0: ContainersReady %.0f s, within 1 s of arm %s's Ready, %.0f s (medians)" % (med(k0, "cr"), j, jr))
    mark(max(r["gate"] for r in k0) <= 2, "k0: Ready at most 2 s after ContainersReady in every run, worst %.0f s" % max(r["gate"] for r in k0))
    mark(all(r["result"] == "captured" for r in k0), "k0: every run captured")
if runs.get(j) and runs.get("k"):
    jr, k = med(runs[j], "ready"), runs["k"]
    mark(med(k, "ready") <= 91, "k: Ready %.0f s, 91 s or less (median of %d valid runs, %d void)" % (med(k, "ready"), len(k), len(runs.get("kvoid", []))))
    mark(jr - med(k, "ready") >= 13, "k: %.0f s better than arm %s, 13 s or more (medians)" % (jr - med(k, "ready"), j))
    mark(max(r["gate"] for r in k) <= 1, "k: Ready at most 1 s after ContainersReady in every run, worst %.0f s" % max(r["gate"] for r in k))
seconds = lambda line: float(re.search(r"seconds=([0-9.e+-]+)", line).group(1))
for arm in ("k0", "k"):
    xs = [seconds(l) for f in glob.glob(os.path.join(out, "..", arm + "-*.warm.log")) for l in open(f)
          if " published " in l and "modelwarm-compile-cache/mount" in l]
    if xs:
        print("info  arm %s: the compile cache volume mounted in %.3f s (median of %d), %.3f s at most" % (arm, statistics.median(xs), len(xs), max(xs)))
if os.path.exists(os.path.join(out, "mounts.log")):
    secs = {}
    for line in open(os.path.join(out, "mounts.log")):
        m = re.search(r"pod=\S+/mw-mount-(seeded|empty)-\d+", line)
        if m and " published " in line and "kubernetes.io~csi/cc/mount" in line:
            secs.setdefault(m.group(1), []).append(seconds(line))
    files = dict(l.split() for l in open(os.path.join(out, "mounts.files")))
    for v, xs in sorted(secs.items()):
        xs.sort()
        p99 = xs[math.ceil(0.99 * len(xs)) - 1]
        full = sum(1 for p, n in files.items() if "-%s-" % v in p and int(n) > 0)
        mark(p99 <= 1, "mount p99 of %d %s volumes %.3f s, 1 s or less (nearest rank; median %.3f s, max %.3f s; %d of them hold files)" % (
            len(xs), v, p99, statistics.median(xs), xs[-1], full))
PY
}

case ${1:-} in
  run) shift; run "$@" ;;
  mounts) shift; mounts "$@" ;;
  report) report ;;
  *) sed -n '2,16p' "$0"; exit 2 ;;
esac
