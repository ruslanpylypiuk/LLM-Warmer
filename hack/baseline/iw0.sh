#!/usr/bin/env bash
# IW0 probe for decision 0004: the ten checks of its row in "PRs in landing order", on the playground's GPU nodes.
# Each check writes its raw output under hack/baseline/results/iw0/<check>/, and a file done there when it ends well.
# A done check is skipped unless FORCE=1, so a session resumes check by check. Run 9 first: it can end the design.
#   9   the engine image as an image volume: that it starts, its mount options, that a read through it is resident for
#       a container of the image and the reverse, mincore as UID 0 and 65532, files root does not own, the walk time
#   1   where containerd keeps the image and on which device, that device's rate with fio, the unpacked size and files
#   2   the start set after a drop and one arm j start, by top directory, the host's NVIDIA libraries, and the profile
#   3   the floor: arm j twice with no drop between; runtime-import, MemAvailable and residentBytes at Ready
#   4   arm m by hand: the weights read first, then the engine pod and a reader of check 2's profile created together
#   5   arm m0 by hand: arm m without the weights read first
#  10   the profile's size on disk
#   6   gpu2: after a fresh pull through an image volume, the start set's resident share, at once and after 10 minutes
#   7   gpu2: with no model and no image, the fetch and a pull started together, each against its time alone
#   8   gpu2: the kubelet's image pull settings, and its log and containerd's during a repeat of twonode.sh untainted
# Checks 6 to 8 remove the engine image from gpu2 and place the cache there for a while, and put the placement back.
# Usage: MW_CONTEXT=<kubectl context> hack/baseline/iw0.sh <check>... | gpu1 | gpu2 | all | clean
#   gpu1 is 9 1 2 3 4 5 10, gpu2 is 6 7 8, all is both. RUNS sets the runs of 4 and 5 (1), WAIT check 6's wait (600 s),
#   J_REF the arm j that 4 and 5 are compared with (j4, else j3), FIO_SIZE check 1's test file (2G).
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
D=$RESULTS/iw0 NODE_NS=${NODE_NS:-modelwarm-system-node} SEL=modelwarm-test/iw0

helper_cm() {
  kubectl -n "$NS" create configmap iw0-helper --from-file=imagepages.py --dry-run=client -o yaml | kubectl apply -f - >/dev/null
}
image_yaml() { # name, pool, nonroot's command as a YAML list
  sed -e "s|__NAME__|$1|" -e "s|__POOL__|$2|" -e "s|__NAMESPACE__|$NS|" -e "s|__TOOLS_IMAGE__|$TOOLS_IMAGE|" \
    -e "s|__COMMAND__|$3|" -e "s|__IMAGE__|$IMAGE|" -e "s|__SCRATCH__|$SCRATCH|" image-pod.yaml.tmpl
}
probe_up() { # pool: the probe pod, the image volume and two idle containers that read it, on that pool's node
  helper_cm
  kubectl -n "$NS" get pod "iw0-image-$1" >/dev/null 2>&1 || image_yaml "iw0-image-$1" "$1" '[sleep, infinity]' | kubectl apply -f - >/dev/null
  kubectl -n "$NS" wait --for=condition=Ready "pod/iw0-image-$1" --timeout=20m >/dev/null
}
px() { local pool=$1 c=$2; shift 2; kubectl -n "$NS" exec "iw0-image-$pool" -c "$c" -- "$@"; }
pyx() { local pool=$1 c=$2; shift 2; px "$pool" "$c" python3 /helper/imagepages.py "$@"; }
push_profile() { # pool: check 2's profile into that node's profile directory
  [ -s "$D/2/profile" ] || die "no profile: run check 2 first"
  tx "$1" sh -c "mkdir -p /proc/1/root$SCRATCH/iw0 && cat > /proc/1/root$SCRATCH/iw0/profile" < "$D/2/profile"
}
cpid() { # pool, pod, container: a host PID of the container
  local id
  id=$(kubectl -n "$NS" get pod "$2" -o jsonpath="{.status.containerStatuses[?(@.name==\"$3\")].containerID}")
  tx "$1" sh -c "grep -l '${id#*://}' /proc/[0-9]*/cgroup 2>/dev/null | head -1 | cut -d/ -f3"
}
events() { # pod: its events, oldest first
  local uid
  uid=$(kubectl -n "$NS" get pod "$1" -o jsonpath='{.metadata.uid}')
  kubectl -n "$NS" get events --field-selector "involvedObject.uid=$uid" --sort-by=.metadata.creationTimestamp \
    -o custom-columns=TIME:.metadata.creationTimestamp,REASON:.reason,MESSAGE:.message
}
redact() { python3 -c 'import re,sys
for l in sys.stdin:
    l = re.sub(r"\bi-[0-9a-f]{8,17}\b", "i-REDACTED", l)
    l = re.sub(r"\b[0-9]{12}\.dkr\.ecr\.[a-z0-9.-]+", "ECR-REDACTED", l)
    sys.stdout.write(re.sub(r"\barn:aws[a-z-]*:[^\s\"]*", "ARN-REDACTED", l))'
}
engine_up() { # check, run, [pool]: arm j's pod, from a dropped page cache unless NODROP is set, traced at Ready
  local pod=baseline-iw0-$1-$2 pool=${3:-gpu1} started
  kubectl -n "$NS" delete pod "$pod" --ignore-not-found --wait=true >/dev/null
  clean_scratch "$pool"
  [ -n "${NODROP:-}" ] || drop_caches "$pool"
  started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  render "iw0-$1" "$2" j "${3:-}" | kubectl apply -f - >/dev/null
  echo "$(date +%H:%M:%S) $pod created"
  wait_ready "$pod"
  trace "$pool" "$pod" "$D/$CHECK/$pod" "$started"
}

check9() {
  local d=$D/9 a b pid two
  tools_up gpu1
  {
    kubectl version -o json | python3 -c 'import json,sys;print("server", json.load(sys.stdin)["serverVersion"]["gitVersion"])'
    kubectl get node "$(node_of gpu1)" -o json | python3 -c 'import json,sys
n = json.load(sys.stdin)["status"]["nodeInfo"]
for k in ("kubeletVersion", "containerRuntimeVersion", "kernelVersion", "osImage"): print(k, n[k])'
  } | tee "$d/versions.txt"
  kubectl -n "$NS" delete pod iw0-image-gpu1 iw0-engine-gpu1 --ignore-not-found --wait=true >/dev/null
  probe_up gpu1 || { events iw0-image-gpu1 >&2; die "the image volume pod did not start"; }
  events iw0-image-gpu1 > "$d/events.txt"
  px gpu1 root cat /proc/self/mountinfo | awk '$5 == "/image"' | tee "$d/mount.txt"
  kubectl apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: iw0-engine-gpu1, namespace: $NS, labels: {app: modelwarm-iw0}}
spec:
  nodeSelector: {playground/pool: gpu1}
  tolerations: [{operator: Exists}]
  terminationGracePeriodSeconds: 1
  containers:
    - name: engine
      image: $IMAGE
      command: [sleep, "86400"]
      env: [{name: NVIDIA_VISIBLE_DEVICES, value: void}]
YAML
  kubectl -n "$NS" wait --for=condition=Ready pod/iw0-engine-gpu1 --timeout=10m >/dev/null
  pyx gpu1 root scan /image | tee "$d/walk.txt" | sed -n 1,3p
  # Two files root owns, of 4 to 64 MiB, found from the container's side of the same image, under /usr, which UID 65532
  # can read (/root is mode 700).
  two=()
  while IFS= read -r a; do two+=("$a"); done < <(kubectl -n "$NS" exec iw0-engine-gpu1 -- \
    find /usr -xdev -type f -user 0 -perm -004 -size +8192 -size -131072 2>/dev/null | head -2 | sed 's|^/||')
  [ "${#two[@]}" -eq 2 ] || die "the image has no two files of 4 to 64 MiB that root owns"
  a=${two[0]} b=${two[1]}
  pid=$(cpid gpu1 iw0-engine-gpu1 engine)
  {
    echo "== (a) 4 MiB read through the volume as UID 65532, then mincore for the container of the image: $a"
    drop_caches gpu1
    echo "the container, before: $(node_helper gpu1 pages "/proc/$pid/root" "$a")"
    px gpu1 nonroot dd if="/image/$a" of=/dev/null bs=1M count=4 2>&1 | tail -1
    echo "the container, after: $(node_helper gpu1 pages "/proc/$pid/root" "$a")"
    echo "the volume as UID 0: $(pyx gpu1 root pages /image "$a")"
    echo "the volume as UID 65532: $(pyx gpu1 nonroot pages /image "$a")"
    echo "== (b) 4 MiB read by the container of the image, then mincore through the volume: $b"
    drop_caches gpu1
    echo "the volume as UID 0, before: $(pyx gpu1 root pages /image "$b")"
    kubectl -n "$NS" exec iw0-engine-gpu1 -- dd if="/$b" of=/dev/null bs=1M count=4 2>&1 | tail -1
    echo "the volume as UID 0, after: $(pyx gpu1 root pages /image "$b")"
    echo "the volume as UID 65532, after: $(pyx gpu1 nonroot pages /image "$b")"
    echo "the container, after: $(node_helper gpu1 pages "/proc/$pid/root" "$b")"
  } | tee "$d/pages.txt"
  if grep -q noexec "$d/mount.txt"; then echo "the volume is mounted noexec"; else echo "the volume is not mounted noexec"; fi
  kubectl -n "$NS" delete pod iw0-engine-gpu1 --wait=false >/dev/null
}

check1() {
  local d=$D/1 root snaps fio
  tools_up gpu1
  probe_up gpu1
  px gpu1 root cat /proc/self/mountinfo | awk '$5 == "/image"' > "$d/mount.txt"
  # containerd's root: the one k3s keeps, else the one in its arguments, else its default. The GPU image runs a second
  # containerd for docker, so the arguments alone do not say which one the kubelet uses.
  on_node gpu1 "ps -eo args | grep -E '[c]ontainerd' | grep -v shim | cut -c1-400" > "$d/containerd.txt"
  root=/var/lib/rancher/k3s/agent/containerd
  tx gpu1 test -d "/proc/1/root$root" || root=$(sed -nE 's/.*--root[= ]([^ ]+).*/\1/p' "$d/containerd.txt" | head -1)
  snaps=${root:-/var/lib/containerd}/io.containerd.snapshotter.v1.overlayfs/snapshots
  # The layer directories: the overlay's lowerdir, which containerd may write relative to the snapshots directory, or
  # the root of a bind mount of a single layer.
  python3 -c 'import sys
f = open(sys.argv[1]).read().split()
opts = f[f.index("-") + 3].split(",")
low = [o[len("lowerdir="):] for o in opts if o.startswith("lowerdir=")]
for p in (low[0].split(":") if low else [f[3]]):
    print(p if p.startswith("/") else sys.argv[2] + "/" + p)' "$d/mount.txt" "$snaps" > "$d/layers.txt"
  {
    echo "== containerd root ${root:-/var/lib/containerd}; the image's $(wc -l < "$d/layers.txt") layers, the first $(head -1 "$d/layers.txt")"
    on_node gpu1 "findmnt -T '$snaps'; df -B1 '$snaps'; lsblk -o NAME,TYPE,SIZE,ROTA,MODEL,MOUNTPOINTS; true"
    echo "== the layers on disk: $(on_node gpu1 "du -sbc $(tr '\n' ' ' < "$d/layers.txt") | tail -1")"
  } 2>&1 | tee "$d/device.txt"
  pyx gpu1 root scan /image > "$d/walk.txt"
  sed -n 1,2p "$d/walk.txt"
  # fio reads a test file beside containerd's root, on the same filesystem.
  fio=/proc/1/root$(dirname "${root:-/var/lib/containerd}")/mw-iw0.fio
  tx gpu1 sh -c 'command -v fio >/dev/null || { apt-get update -qq && apt-get install -y -qq fio; } >/dev/null 2>&1'
  tx gpu1 fio --name=seq --filename="$fio" --size="${FIO_SIZE:-2G}" --rw=read --bs=1M --direct=1 --ioengine=libaio \
    --iodepth=32 --runtime=20 --time_based --output-format=json > "$d/fio-seq.json"
  tx gpu1 fio --name=rand --filename="$fio" --size="${FIO_SIZE:-2G}" --rw=randread --bs=4k --direct=1 --ioengine=libaio \
    --iodepth=32 --runtime=20 --time_based --output-format=json > "$d/fio-rand.json"
  tx gpu1 rm -f "$fio"
  for f in seq rand; do
    python3 -c 'import json,sys;r=json.load(open(sys.argv[1]))["jobs"][0]["read"];print("fio %s: %.0f MB/s, %.0f IOPS" % (sys.argv[2], r["bw_bytes"]/1e6, r["iops"]))' "$d/fio-$f.json" "$f"
  done | tee "$d/fio.txt"
}

check2() {
  local d=$D/2 pod=baseline-iw0-2-1 pid paths
  tools_up gpu1
  probe_up gpu1
  engine_up 2 1
  echo "MemAvailable at Ready: $(mem_available gpu1)" | tee "$d/memavailable.txt"
  pyx gpu1 root scan /image /profile/profile > "$d/startset.txt"
  px gpu1 root cat /profile/profile > "$d/profile"
  sed -n 1,3p "$d/startset.txt"
  pid=$(cpid gpu1 "$pod" vllm)
  tx gpu1 cat "/proc/$pid/mountinfo" > "$d/engine-mountinfo.txt"
  paths=$(awk '$5 ~ /nvidia|libcuda|libnv/ {print substr($5, 2)}' "$d/engine-mountinfo.txt" | sort -u | tr '\n' ' ')
  {
    echo "== the host's NVIDIA files the runtime mounted into $pod"
    # shellcheck disable=SC2086 # one path a word
    [ -z "$paths" ] || node_helper gpu1 pages "/proc/$pid/root" $paths
  } > "$d/nvidia.txt"
  awk '/pages resident/ {r += $1; t += $3} END {printf "the host NVIDIA files: %.1f MiB of %.1f MiB resident\n", r * 4096 / 2^20, t * 4096 / 2^20}' "$d/nvidia.txt" | tee -a "$d/nvidia.txt"
  kubectl -n "$NS" delete pod "$pod" --wait=false >/dev/null
}

check3() {
  local d=$D/3 run pod
  tools_up gpu1
  for run in 1 2; do
    pod=baseline-iw0-3-$run
    # The second start keeps the page cache of the first, as arm g did.
    NODROP=$([ "$run" = 2 ] && echo 1 || true) engine_up 3 "$run"
    {
      echo "MemAvailable at Ready: $(mem_available gpu1)"
      echo "residentBytes in the NodeCache, which the agent refreshes every 30 s: $(kubectl get nc "$(node_of gpu1)" -o jsonpath="{.status.revisions[?(@.name==\"$REV\")].residentBytes}")"
      echo "the revision's files by mincore: $(node_helper gpu1 scan "/proc/1/root$STORE/revisions/$REV" | sed -n 3p)"
    } | tee "$d/$pod.ready.txt"
    kubectl -n "$NS" delete pod "$pod" --wait=true >/dev/null
  done
  python3 -c 'import json,sys
for p in sys.argv[1:]:
    t = json.load(open(p))
    print("%s: total %.0f s, runtime-import %.1f s" % (p.split("/")[-1], t["total"]/1e9, sum(x["duration"] for x in t["phases"] if x["phase"] == "runtime-import")/1e9))' "$d"/baseline-iw0-3-*.json | tee "$d/floor.txt"
}

# arm_m m|m0: arm m with the weights read into the page cache first, or arm m0 without. The engine pod and a reader of
# check 2's profile, which mounts the image as the design's read job does, are created in the same second.
arm_m() {
  local arm=$1 d=$D/$CHECK run pod reader started
  tools_up gpu1
  helper_cm
  push_profile gpu1
  for run in $(seq 1 "${RUNS:-1}"); do
    pod=baseline-iw0-$arm-$run reader=iw0-read-$arm-$run
    kubectl -n "$NS" delete pod "$pod" "$reader" --ignore-not-found --wait=true >/dev/null
    clean_scratch gpu1
    drop_caches gpu1
    if [ "$arm" = m ]; then
      tx gpu1 bash -c "time find /proc/1/root$STORE/revisions/$REV -type f -exec cat {} + > /dev/null" 2>&1 \
        | grep real | sed 's/^/the weights read into the page cache: /' | tee "$d/$pod.weights.txt"
    fi
    echo "MemAvailable before the start: $(mem_available gpu1)" | tee -a "$d/$pod.weights.txt"
    started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    render "iw0-$arm" "$run" j | kubectl apply -f - >/dev/null
    image_yaml "$reader" gpu1 '[python3, /helper/imagepages.py, read, /image, /profile/profile]' | kubectl apply -f - >/dev/null
    echo "$(date +%H:%M:%S) $pod and $reader created"
    wait_ready "$pod"
    trace gpu1 "$pod" "$d/$pod" "$started"
    for _ in $(seq 1 600); do
      [ -n "$(kubectl -n "$NS" get pod "$reader" -o jsonpath='{.status.containerStatuses[?(@.name=="nonroot")].state.terminated}')" ] && break
      sleep 1
    done
    kubectl -n "$NS" logs "$reader" -c nonroot > "$d/$reader.log"
    kubectl -n "$NS" get pod "$reader" -o json > "$d/$reader.json"
    python3 - "$d/$pod.json" "$d/$pod.log" "$d/$reader.json" "$d/$reader.log" "$d/$pod.warm.log" <<'PY' | tee "$d/$pod.timeline.txt"
import json, re, sys
from datetime import datetime, timedelta
trace, log, reader, rlog, warm = sys.argv[1:]
def at(s):
    base, _, frac = s.replace("+00:00", "").rstrip("Z").partition(".")
    return datetime.strptime(base, "%Y-%m-%dT%H:%M:%S") + timedelta(microseconds=int((frac + "000000")[:6]))
created = at(json.load(open(reader))["metadata"]["creationTimestamp"])
since = lambda s: "%.1f s" % (at(s) - created).total_seconds()
first = lambda path, text: next((l.split()[0] for l in open(path, newline="\n") if text in l), None)  # tqdm writes \r
m = re.search(r"from (\S+) to (\S+);", open(rlog).read())
print("the image reader read from %s to %s after the pods were created" % (since(m.group(1)), since(m.group(2))) if m else "the image reader did not finish: " + open(rlog).read()[-300:])
shard = first(log, "Loading safetensors checkpoint shards:   0%")
print("the engine read its first shard %s after" % since(shard) if shard else "no shard line in the engine's log")
fin = first(warm, "warm finished")
skip = first(warm, "warm skipped")
print("the weights reader finished %s after" % since(fin) if fin else
      "the agent skipped the weights reader %s after, the weights being resident" % since(skip) if skip else
      "no weights reader finished")
print("total %.0f s" % (json.load(open(trace))["total"] / 1e9))
PY
    kubectl -n "$NS" delete pod "$pod" "$reader" --wait=false >/dev/null
  done
  python3 - "$arm" "$RESULTS" "${J_REF:-j4}" "$d" <<'PY' | tee "$d/mark.txt"
import glob, json, os, statistics, sys
arm, results, ref, d = sys.argv[1:]
tot = lambda ps: [json.load(open(p))["total"] / 1e9 for p in ps]
j = tot(glob.glob(os.path.join(results, ref + "-[0-9]*.json"))) or tot(glob.glob(os.path.join(results, "j3-[0-9]*.json")))
m = tot(glob.glob(os.path.join(d, "baseline-iw0-%s-*.json" % arm)))
if not j or not m:
    sys.exit("no arm j results to compare with" if not j else "no arm %s run" % arm)
jm, mm = statistics.median(j), statistics.median(m)
if arm == "m":
    ok = mm <= 85 and jm - mm >= 20
    print("%s  arm m: median %.0f s of %d runs, 85 s or less and at least 20 s better than arm j's %.0f s" % ("PASS" if ok else "FAIL", mm, len(m), jm))
else:
    ok = jm - mm >= 10
    print("%s  arm m0: median %.0f s of %d runs, at least 10 s better than arm j's %.0f s" % ("PASS" if ok else "FAIL", mm, len(m), jm))
PY
}
check4() { arm_m m; }
check5() { arm_m m0; }

check10() {
  local d=$D/10 p=$D/2/profile
  tools_up gpu1
  push_profile gpu1
  {
    echo "profile: $(wc -l < "$p") lines, $(wc -c < "$p") bytes, $(gzip -9c < "$p" | wc -c) bytes gzipped"
    echo "on gpu1, bytes of disk blocks and apparent bytes: $(tx gpu1 sh -c "du -B1 /proc/1/root$SCRATCH/iw0/profile; du -B1 --apparent-size /proc/1/root$SCRATCH/iw0/profile" | cut -f1 | tr '\n' ' ')"
  } | tee "$d/size.txt"
}

# The rest needs gpu2. place puts the cache on both nodes through a label, as twonode.sh does, and on_exit puts the
# placement and labels back.
place() {
  [ -n "${PLACED:-}" ] || PLACED=$(kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.spec.placement.nodeSelector}')
  kubectl label node "$(node_of gpu1)" "$(node_of gpu2)" "$SEL=true" --overwrite >/dev/null
  kubectl -n "$NS" patch mc "$CACHE" --type=json \
    -p "[{\"op\":\"replace\",\"path\":\"/spec/placement/nodeSelector\",\"value\":{\"$SEL\":\"true\"}}]" >/dev/null
}
on_exit() {
  [ -n "${PLACED:-}" ] || return 0
  kubectl -n "$NS" patch mc "$CACHE" --type=json -p "[{\"op\":\"replace\",\"path\":\"/spec/placement/nodeSelector\",\"value\":$PLACED}]" >/dev/null
  kubectl label node "$(node_of gpu1)" "$(node_of gpu2)" "$SEL-" >/dev/null 2>&1 || true
}
no_model() { # gpu2 loses the revision: out of its NodeCache and off its disk
  local nc
  kubectl label node "$NODE2" "$SEL-" >/dev/null 2>&1 || true
  for _ in $(seq 1 180); do
    nc=$(kubectl get nc "$NODE2" -o jsonpath="{.spec.revisions[?(@.name==\"$REV\")].name}{.status.revisions[?(@.name==\"$REV\")].name}" 2>/dev/null || true)
    [ -z "$nc" ] && ! tx gpu2 test -e "/proc/1/root$STORE/revisions/$REV" 2>/dev/null && return
    sleep 2
  done
  die "gpu2 still holds $REV"
}
no_image() { # gpu2 loses the engine image, once no pod there names it
  local users
  kubectl -n "$NS" delete pod iw0-image-gpu2 --ignore-not-found --wait=true >/dev/null
  users=$(kubectl get pod -A --field-selector "spec.nodeName=$NODE2" -o json | python3 -c 'import json,sys
for p in json.load(sys.stdin)["items"]:
    if sys.argv[1] in json.dumps(p["spec"]): print(p["metadata"]["namespace"] + "/" + p["metadata"]["name"])' "$IMAGE")
  [ -z "$users" ] || die "pods on gpu2 name $IMAGE: $users"
  on_node gpu2 "crictl info >/dev/null" || die "crictl does not answer on gpu2"
  # By ID, every image of the repository: a node may hold the image under its tag alone, and removing the digest
  # reference then leaves it in place. crictl images ignores a repository argument here, so awk picks the repository.
  on_node gpu2 "crictl rmi '$IMAGE' >/dev/null 2>&1; for i in \$(crictl images --no-trunc | awk '\$1 == \"${IMAGE%@*}\" {print \$3}'); do crictl rmi \$i >/dev/null 2>&1; done; ! crictl inspecti '$IMAGE' >/dev/null 2>&1 && ! crictl images | awk '{print \$1}' | grep -qxF '${IMAGE%@*}'" || die "$IMAGE is still on gpu2"
}
# watch_gpu2 fetch|pull|both: waits for gpu2's copy of the revision, for the probe pod's pull, or for both, and prints
# each change with the seconds since the call.
watch_gpu2() {
  local t0 last="" now fetch pull
  t0=$(date +%s)
  while :; do
    fetch=$(kubectl get nc "$NODE2" -o jsonpath="{.status.revisions[?(@.name==\"$REV\")].phase}" 2>/dev/null || true)
    pull=$(kubectl -n "$NS" get pod iw0-image-gpu2 -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
    now="revision ${fetch:-none}, image pod ${pull:-none}"
    [ "$now" = "$last" ] || echo "$(($(date +%s) - t0)) s: $now"
    last=$now
    case $1 in
      fetch) [ "$fetch" = Ready ] && break ;;
      pull) [ "$pull" = Running/True ] && break ;;
      both) [ "$fetch" = Ready ] && [ "$pull" = Running/True ] && break ;;
    esac
    [ $(($(date +%s) - t0)) -lt 1800 ] || die "gpu2 did not finish in 30 minutes"
    sleep 1
  done
  if [ "$1" != pull ]; then
    echo "fetchSeconds $(kubectl get nc "$NODE2" -o jsonpath="{.status.revisions[?(@.name==\"$REV\")].fetchSeconds}")"
  fi
  if [ "$1" != fetch ]; then events iw0-image-gpu2 | grep -E 'Pull|Started' || true; fi
}
gpu2_up() {
  NODE2=$(node_of gpu2)
  [ -n "$NODE2" ] || die "no node has the label playground/pool=gpu2"
  tools_up gpu2
}

check6() {
  local d=$D/6 wait=${WAIT:-600}
  gpu2_up
  no_image
  push_profile gpu2
  drop_caches gpu2
  probe_up gpu2
  events iw0-image-gpu2 | tee "$d/events.txt" | grep -E 'Pull' || true
  pyx gpu2 root share /image /profile/profile | tee "$d/share-0s.txt"
  sleep "$wait"
  pyx gpu2 root share /image /profile/profile | tee "$d/share-${wait}s.txt"
}

check7() {
  local d=$D/7
  gpu2_up
  no_model
  no_image
  echo "== the pull alone"
  helper_cm
  image_yaml iw0-image-gpu2 gpu2 '[sleep, infinity]' | kubectl apply -f - >/dev/null
  watch_gpu2 pull | tee "$d/pull-alone.txt"
  echo "== the fetch alone"
  place
  watch_gpu2 fetch | tee "$d/fetch-alone.txt"
  no_model
  no_image
  echo "== both, started together"
  place
  image_yaml iw0-image-gpu2 gpu2 '[sleep, infinity]' | kubectl apply -f - >/dev/null
  watch_gpu2 both | tee "$d/together.txt"
  no_model
}

check8() {
  local d=$D/8 pod=baseline-iw0-8-1 since off started last="" now log=/var/lib/rancher/k3s/agent/containerd/containerd.log
  gpu2_up
  kubectl get --raw "/api/v1/nodes/$NODE2/proxy/configz" | python3 -c 'import json,sys
c = json.load(sys.stdin)["kubeletconfig"]
for k in ("serializeImagePulls", "maxParallelImagePulls", "imagePullCredentialsVerificationPolicy", "registryPullQPS",
          "registryBurst", "imageGCHighThresholdPercent", "imageGCLowThresholdPercent", "imageMinimumGCAge",
          "imageMaximumGCAge", "nodeStatusMaxImages", "featureGates"):
    print(k, json.dumps(c.get(k)))' | tee "$d/kubelet-config.txt"
  no_model
  no_image
  since=$(on_node gpu2 'date +%s')
  off=$(on_node gpu2 "stat -c %s $log 2>/dev/null || echo 0")
  started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  # As in twonode.sh untainted: the engine pod lands on gpu2 while gpu2 fetches, without the image.
  place
  render iw0-8 1 j gpu2 | kubectl apply -f - >/dev/null
  echo "$(date +%H:%M:%S) $pod created on gpu2, which fetches the model and has no engine image"
  for _ in $(seq 1 1500); do
    now=$(kubectl -n "$NS" get pod "$pod" -o jsonpath='{.status.phase}/{.status.conditions[?(@.type=="Ready")].status} {.status.containerStatuses[0].state}')
    now="$now; revision $(kubectl get nc "$NODE2" -o jsonpath="{.status.revisions[?(@.name==\"$REV\")].phase}" 2>/dev/null || true); readers $(kubectl -n "$NODE_NS" get pod --field-selector "spec.nodeName=$NODE2" -o jsonpath='{range .items[*]}{.metadata.name}:{.status.phase}:{.status.containerStatuses[0].state} {end}')"
    [ "$now" = "$last" ] || echo "$(date -u +%H:%M:%S) $now"
    last=$now
    case $now in Running/True*) break ;; esac
    sleep 1
  done | tee "$d/timeline.txt"
  wait_ready "$pod"
  trace gpu2 "$pod" "$d/$pod" "$started"
  events "$pod" > "$d/events.txt"
  kubectl -n "$NODE_NS" get events --sort-by=.metadata.creationTimestamp \
    -o custom-columns=TIME:.metadata.creationTimestamp,OBJECT:.involvedObject.name,REASON:.reason,MESSAGE:.message >> "$d/events.txt"
  on_node gpu2 "journalctl --since @$since -o short-iso-precise --no-pager -u k3s-agent -u k3s -u kubelet -u containerd" | redact > "$d/journal.log"
  on_node gpu2 "[ ! -f $log ] || tail -c +$((off + 1)) $log" | redact > "$d/containerd.log"
  wc -l "$d/journal.log" "$d/containerd.log"
  kubectl -n "$NS" delete pod "$pod" --wait=true >/dev/null
  no_model
}

run_check() {
  CHECK=$1
  declare -F "check$1" >/dev/null || die "no check $1"
  if [ -e "$D/$1/done" ] && [ -z "${FORCE:-}" ]; then echo "check $1 is done"; return; fi
  rm -rf "${D:?}/$1"
  mkdir -p "$D/$1"
  echo "== IW0 check $1"
  "check$1"
  touch "$D/$1/done"
}

clean() {
  kubectl -n "$NS" delete pod -l 'app in (modelwarm-iw0, modelwarm-gpu-tools)' --wait=false >/dev/null
  for p in $(kubectl -n "$NS" get pod -o name | grep '/baseline-iw0-' || true); do
    kubectl -n "$NS" delete "$p" --wait=false >/dev/null
  done
  kubectl -n "$NS" delete configmap iw0-helper --ignore-not-found >/dev/null
}

[ $# -gt 0 ] || { sed -n '2,19p' "$0"; exit 2; }
pin_context
[ "$1" = clean ] && { clean; exit; }
IMAGE=$(engine_image) REV=$(revision) STORE=$(store_dir)
echo "image $IMAGE, revision $REV"
for c in "$@"; do
  case $c in
    gpu1) for n in 9 1 2 3 4 5 10; do run_check "$n"; done ;;
    gpu2) for n in 6 7 8; do run_check "$n"; done ;;
    all) for n in 9 1 2 3 4 5 10 6 7 8; do run_check "$n"; done ;;
    *) run_check "$c" ;;
  esac
done
