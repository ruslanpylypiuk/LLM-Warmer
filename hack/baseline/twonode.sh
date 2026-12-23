#!/usr/bin/env bash
# Phase 1's two-node test (PLAN.md, PR6 Verify) on the playground's gpu1 and gpu2, CC0 check (9), and arm p of
# decision 0004. gpu1 holds ModelCache mw-bench/qwen and gpu2 holds nothing. A Deployment of 2 replicas, the engine
# image by digest, then asks for the model: one replica fits only on gpu1, the warm node, and the other only on gpu2.
#   newnode    gpu2 stands for a node Karpenter adds: one patch gives it the label the cache selects and the warming
#              taint of startupTaints at once. Expect: gpu2 keeps the taint until its copy is Ready and loses it in
#              the same reconcile as it gets the ready label, and the second replica waits Pending, then schedules
#              on gpu2. Both GPU nodes and not the server end with the ready label.
#   untainted  gpu2 is tainted first and matched by the cache after. The controller removes the taint at once,
#              because no cache targets the node yet, so the second replica lands on gpu2 while it downloads.
#   p RUN      arm p: newnode with the engine image in the cache's spec.images, and gpu2 without the model and
#              without any image of the engine's repository. Marks: the replica's image-pull phase is 0 s, gpu2
#              loses the taint within 5 s of the later of the fetch's end and the pull's end, and the replica is
#              Ready within 110 s of that.
#   p0 RUN     the control: arm p with the image not listed, so the replica pulls it after the taint goes
#   armp       p 1, p 2 and p0 1, each skipped when done, then report
#   report     arm p's marks and the control's times
# Every mode ends, also on failure, with the cache on gpu1 alone, its images as they were, the Deployment deleted, and
# gpu2 without the test label and the taint. Arm p and p0 need the chart's imageWarm.enabled.
# Usage: MW_CONTEXT=<kubectl context> hack/baseline/twonode.sh <mode>   results: hack/baseline/results/twonode-<mode>[-RUN]/
set -euo pipefail
cd "$(dirname "$0")"
. ./lib.sh
SEL=modelwarm-test/twonode TWONODE_TMPL=${TWONODE_TMPL:-twonode.yaml.tmpl} TAINT=modelwarm.io/warming
RESTORE=""

log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$OUT/timeline.txt"; }
pool_of() { case $1 in "$GPU1") echo gpu1 ;; "$GPU2") echo gpu2 ;; *) echo "$1" ;; esac; }
place() { # the cache's nodeSelector
  kubectl -n "$NS" patch mc "$CACHE" --type=json -p "[{\"op\":\"replace\",\"path\":\"/spec/placement/nodeSelector\",\"value\":$1}]" >/dev/null
}
images() { # the cache's spec.images, as a JSON list or null
  kubectl -n "$NS" patch mc "$CACHE" --type=merge -p "{\"spec\":{\"images\":$1}}" >/dev/null
}
on_exit() {
  [ -n "$RESTORE" ] || return 0
  local rc=0
  kubectl -n "$NS" delete deploy twonode --ignore-not-found --wait=false >/dev/null || rc=1
  place '{"playground/pool":"gpu1"}' || rc=1
  images "$RESTORE" || rc=1
  kubectl label node "$GPU1" "$GPU2" "$SEL-" >/dev/null || rc=1
  kubectl taint node "$GPU2" "$TAINT-" >/dev/null 2>&1 || true
  [ -z "$(kubectl get node "$GPU2" -o jsonpath="{.spec.taints[?(@.key==\"$TAINT\")].key}")" ] || rc=1
  [ "$rc" = 0 ] && echo "restored: $NS/$CACHE on gpu1 alone, its images $RESTORE, no test label or taint" ||
    echo "RESTORE FAILED: put $NS/$CACHE back on playground/pool=gpu1 with images $RESTORE, and remove $SEL and $TAINT from the nodes" >&2
}

setup() {
  pin_context
  GPU1=$(node_of gpu1) GPU2=$(node_of gpu2)
  [ -n "$GPU1" ] && [ -n "$GPU2" ] || die "no node has the label playground/pool=gpu1, or none has gpu2"
  IMAGE=$(engine_image) REV=$(revision) STORE=$(store_dir)
  LABEL=rev.modelwarm.io/$REV
  RESTORE=$(kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.spec.images}')
  RESTORE=${RESTORE:-null}
  tools_up gpu1
  tools_up gpu2
}

# one MODE OUT: a run of newnode, untainted, p or p0 into OUT
one() {
  local mode=$1 last="" phase taint labelled pods now node pod
  OUT=$2
  case $mode in p | p0) rm -rf "$OUT" ;; esac
  mkdir -p "$OUT"
  : > "$OUT/timeline.txt"
  case $mode in
    p | p0) grep -q -- '--image-warm=true' <<<"$(kubectl -n modelwarm-system get deploy modelwarm-controller -o jsonpath='{.spec.template.spec.containers[0].args}')" \
      || die "the chart's imageWarm.enabled is off" ;;
  esac
  kubectl -n "$NS" delete deploy twonode --ignore-not-found --wait=true >/dev/null
  for _ in $(seq 1 300); do
    [ -z "$(kubectl -n "$NS" get pod -l app=modelwarm-twonode -o name)" ] && break
    sleep 1
  done
  [ -z "$(kubectl -n "$NS" get pod -l app=modelwarm-twonode -o name)" ] || die "the pods of an earlier twonode Deployment did not go in 5 minutes"
  # Start state: the cache on gpu1 only, and gpu2 without its copy.
  kubectl label node "$GPU1" "$SEL=true" --overwrite >/dev/null
  place "{\"$SEL\":\"true\"}"
  kubectl taint node "$GPU2" "$TAINT-" >/dev/null 2>&1 || true
  no_model gpu2 "$SEL"
  case $mode in
    p | p0)
      no_image gpu2 "$OUT" | tee -a "$OUT/timeline.txt"
      if [ "$mode" = p ]; then images "[\"$IMAGE\"]"; else images null; fi
      wait_listed
      ;;
  esac
  # gpu1 starts as the baseline runs do: the page cache dropped. Each run gets fresh compile roots on both nodes.
  drop_caches gpu1
  STARTED=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  log "start: gpu2 revisions [$(kubectl get nc "$GPU2" --ignore-not-found -o jsonpath='{.status.revisions[*].name}')], the cache's images $(kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.spec.images}'), engine image $IMAGE"
  if [ "$mode" = untainted ]; then
    kubectl taint node "$GPU2" "$TAINT=true:NoSchedule" --overwrite >/dev/null
    log "gpu2 tainted $TAINT:NoSchedule"
    kubectl label node "$GPU2" "$SEL=true" --overwrite >/dev/null
    log "gpu2 labelled $SEL=true"
  else
    taint=$(kubectl get node "$GPU2" -o json | python3 -c 'import json,sys
t=[x for x in json.load(sys.stdin)["spec"].get("taints",[]) if x["key"]!=sys.argv[1]]
print(json.dumps(t+[{"key":sys.argv[1],"value":"true","effect":"NoSchedule"}]))' "$TAINT")
    kubectl patch node "$GPU2" --type=merge -p "{\"metadata\":{\"labels\":{\"$SEL\":\"true\"}},\"spec\":{\"taints\":$taint}}" >/dev/null
    log "gpu2 labelled $SEL=true and tainted $TAINT:NoSchedule in one patch"
  fi
  sed -e "s|/mnt/nvme/scratch/cc0/twonode|/mnt/nvme/scratch/cc0/twonode-$mode-$(date +%s)|" -e "s|__IMAGE__|$IMAGE|" "$TWONODE_TMPL" \
    | kubectl apply -f - >/dev/null
  log "deployment twonode created, 2 replicas"

  # A view for the reader at 2 s. The marks come from logs, status and Events below.
  for _ in $(seq 1 900); do
    phase=$(kubectl get nc "$GPU2" --ignore-not-found -o jsonpath="{.status.revisions[?(@.name==\"$REV\")].phase}")
    taint=$(kubectl get node "$GPU2" -o jsonpath="{.spec.taints[?(@.key==\"$TAINT\")].effect}")
    labelled=$(kubectl get node -l "$LABEL=ready" -o jsonpath='{.items[*].metadata.labels.playground/pool}')
    pods=$(kubectl -n "$NS" get pod -l app=modelwarm-twonode -o jsonpath='{range .items[*]}{.metadata.name}@{.spec.nodeName}:{.status.phase}/{.status.conditions[?(@.type=="Ready")].status} {end}')
    pods=$(sed "s/@$GPU1:/@gpu1:/g; s/@$GPU2:/@gpu2:/g" <<<"$pods")
    now="gpu2 ${phase:-none}, images $(kubectl get nc "$GPU2" --ignore-not-found -o jsonpath='{range .status.images[*]}{.phase} {end}'), taint ${taint:-none}, ready label on [${labelled}], pods ${pods}"
    [ "$now" != "$last" ] && log "$now" && last=$now
    [ "$(kubectl -n "$NS" get deploy twonode -o jsonpath='{.status.readyReplicas}')" = 2 ] && break
    sleep 2
  done
  [ "$(kubectl -n "$NS" get deploy twonode -o jsonpath='{.status.readyReplicas}')" = 2 ] || die "the two replicas were not Ready after 30 minutes"

  kubectl -n "$NS" get events --field-selector reason=FailedScheduling -o jsonpath='{range .items[*]}{.involvedObject.name}: {.message}{"\n"}{end}' \
    | sed "s/$GPU2/gpu2/g; s/$GPU1/gpu1/g" | sort -u | tee -a "$OUT/timeline.txt"
  kubectl -n modelwarm-system logs -l app.kubernetes.io/name=modelwarm-controller --since-time="$STARTED" --timestamps --tail=-1 \
    > "$OUT/controller.log"
  grep -E 'removed warming taint|set ready labels' "$OUT/controller.log" | sed "s/$GPU2/gpu2/g; s/$GPU1/gpu1/g" | tee -a "$OUT/timeline.txt" || true
  kubectl -n modelwarm-system logs "$(agent_of gpu2)" -c agent --since-time="$STARTED" --timestamps \
    | grep -E 'fetch (started|complete|failed)|pull started|image pulled|image pull failed|pull reader|published|warm (started|skipped|finished|failed)' \
    > "$OUT/gpu2-agent.log" || true
  kubectl get nc "$GPU2" -o json | python3 -c 'import json,sys;s=json.load(sys.stdin)["status"];json.dump({k: s.get(k) for k in ("revisions", "images")}, sys.stdout, indent=1)' \
    > "$OUT/gpu2-nodecache.json"
  kubectl -n "$NODE_NS" get events -o json > "$OUT/node-ns-events.json"
  for pod in $(kubectl -n "$NS" get pod -l app=modelwarm-twonode -o name); do
    node=$(kubectl -n "$NS" get "$pod" -o jsonpath='{.spec.nodeName}')
    node=$(pool_of "$node")
    "$MWCTL" coldstart -n "$NS" -o json "$pod" > "$OUT/$node.json"
    "$MWCTL" coldstart -n "$NS" "$pod" > "$OUT/$node.txt" || true
    kubectl -n "$NS" logs "$pod" --timestamps > "$OUT/$node.log"
    kubectl -n "$NS" get "$pod" -o json | python3 -c 'import json,sys
p = json.load(sys.stdin); c = p["spec"]["containers"][0]
json.dump({"pod": p["metadata"]["name"], "node": p["spec"]["nodeName"], "created": p["metadata"]["creationTimestamp"],
           "image": c["image"], "args": c.get("args"), "conditions": p["status"]["conditions"],
           "container": p["status"]["containerStatuses"][0]["state"]}, sys.stdout, indent=1)' > "$OUT/$node.pod.json"
    kubectl -n "$NS" get events --field-selector "involvedObject.name=${pod#pod/}" \
      -o custom-columns=LAST:.lastTimestamp,REASON:.reason,MESSAGE:.message > "$OUT/$node.events.txt"
    # CC0 (9): the vLLM key factors each replica hashed, or null where the engine wrote none.
    kubectl -n "$NS" exec "${pod#pod/}" -- sh -c 'f=$(ls /var/cache/cc0/vllm/torch_compile_cache/*/rank_0_0/backbone/cache_key_factors.json 2>/dev/null | head -1); if [ -n "$f" ]; then cat "$f"; else echo null; fi' \
      > "$OUT/$node.cache_key_factors.json"
    echo "$node: $(grep -o 'torch_compile_cache/[0-9a-f]*' "$OUT/$node.log" | sort -u | tr '\n' ' ')" | tee -a "$OUT/timeline.txt"
  done
  python3 - "$OUT/gpu1.cache_key_factors.json" "$OUT/gpu2.cache_key_factors.json" <<'PY' | tee -a "$OUT/timeline.txt"
import json, sys
a, b = (json.load(open(p)) for p in sys.argv[1:])
def flat(x, p=""):
    if isinstance(x, dict):
        for k, v in x.items():
            yield from flat(v, p + "/" + str(k))
    elif isinstance(x, list):
        for i, v in enumerate(x):
            yield from flat(v, "%s[%d]" % (p, i))
    else:
        yield p, x
if a is None or b is None:
    sys.exit(print("cache_key_factors.json: a replica wrote none") or 0)
fa, fb = dict(flat(a)), dict(flat(b))
diff = sorted(k for k in fa.keys() | fb.keys() if fa.get(k) != fb.get(k))
print("cache_key_factors.json: %d leaves, %d differ between the replicas on gpu1 and gpu2" % (len(fa), len(diff)))
for k in diff[:20]:
    print("  %s: %r != %r" % (k, fa.get(k), fb.get(k)))
PY
  case $mode in p | p0) echo "$STARTED" > "$OUT/started"; marks "$OUT" | tee "$OUT/marks.txt" ;; esac
  kubectl -n "$NS" delete deploy twonode --wait=false >/dev/null
  touch "$OUT/done"
}

wait_listed() { # until gpu1's NodeCache lists the images the cache lists, and gpu1 has each Present
  local want have
  want=$(kubectl -n "$NS" get mc "$CACHE" -o jsonpath='{.spec.images[*]}')
  for _ in $(seq 1 300); do
    have=$(kubectl get nc "$GPU1" -o jsonpath='{range .status.images[?(@.phase=="Present")]}{.ref} {end}')
    [ "$(kubectl get nc "$GPU1" -o jsonpath='{.spec.images[*].ref}')" = "$want" ] && { [ -z "$want" ] || [ "${have% }" = "$want" ]; } && return
    sleep 1
  done
  die "gpu1 did not list the images [$want] as Present in 5 minutes"
}

# marks DIR: arm p's marks, or the control's times, from the agent's and the controller's log lines, which carry the
# runtime's nanoseconds, and from pod conditions and kubelet Events, which carry whole seconds.
marks() {
  python3 - "$1" "$GPU2" "$IMAGE" <<'PY'
import glob, json, os, re, sys
from datetime import datetime, timedelta
d, node2, image = sys.argv[1:]
p = os.path.basename(d).startswith("twonode-p-")
def at(s):
    base, _, frac = s.replace("+00:00", "").rstrip("Z").partition(".")
    return datetime.strptime(base, "%Y-%m-%dT%H:%M:%S") + timedelta(microseconds=int((frac + "000000")[:6]))
started = at(open(os.path.join(d, "started")).read().strip())
agent = open(os.path.join(d, "gpu2-agent.log")).read().splitlines()
ctl = open(os.path.join(d, "controller.log")).read().splitlines()
ts = lambda l: at(l.split()[0]) if l else None
first = lambda ls, *texts: next((l for l in ls if all(t in l for t in texts)), None)
fetch_end = ts(first(agent, "fetch complete"))
pulled_line = first(agent, "image pulled")
reader = re.search(r"readerPod=(\S+)", first(agent, "pull started") or "")
reader = reader.group(1) if reader else None
ev = json.load(open(os.path.join(d, "node-ns-events.json")))["items"]
when = lambda e: at(e.get("lastTimestamp") or e.get("eventTime") or e["metadata"]["creationTimestamp"])
kubelet_pulled = [e for e in ev if reader and e["involvedObject"]["name"] == reader and e["reason"] == "Pulled" and when(e) >= started]
taint_gone = ts(first([l for l in ctl if ts(l) >= started], "removed warming taint", node2))
pod = json.load(open(os.path.join(d, "gpu2.pod.json")))
cond = {c["type"]: at(c["lastTransitionTime"]) for c in pod["conditions"]}
trace = json.load(open(os.path.join(d, "gpu2.json")))
pull = [x for x in trace["phases"] if x["phase"] == "image-pull"]
created = at(pod["created"])
s = lambda t: "%.3f s" % (t - started).total_seconds() if t else "none"
print("after the start (%s), in seconds: fetch end %s (agent log), pull end %s (agent log, image pulled), kubelet Pulled %s (1 s)%s, taint removed %s (controller log), replica created %s, scheduled %s, Ready %s (1 s)" % (
    started.isoformat(), s(fetch_end), s(ts(pulled_line)), s(when(kubelet_pulled[0]) if kubelet_pulled else None),
    " %r" % kubelet_pulled[0]["message"][-80:] if kubelet_pulled else "", s(taint_gone), s(created),
    s(cond.get("PodScheduled")), s(cond.get("Ready"))))
print("the gpu2 replica: total %.0f s, image-pull %.1f s (%s), node %s" % (trace["total"] / 1e9, sum(x["duration"] for x in pull) / 1e9,
      pull[0]["source"] if pull else "no image-pull phase", pod["node"] == node2 and "gpu2" or pod["node"]))
# The pull's end: the kubelet's Pulled Event when there is one, which is earlier than the agent's line, else that line.
pull_end = when(kubelet_pulled[0]) if kubelet_pulled else ts(pulled_line)
if not p:
    if fetch_end and taint_gone:
        print("the control: the taint went %.1f s after the fetch's end, the replica was Ready %.0f s after it" % (
            (taint_gone - fetch_end).total_seconds(), (cond["Ready"] - fetch_end).total_seconds()))
    sys.exit()
mark = lambda ok, text: print("%s  %s" % ("PASS" if ok else "FAIL", text))
mark(pull and sum(x["duration"] for x in pull) == 0, "the replica's image-pull phase is 0 s: %s" % (
     "%.1f s, %s" % (sum(x["duration"] for x in pull) / 1e9, pull[0]["source"]) if pull else "no image-pull phase"))
if not (fetch_end and pull_end and taint_gone):
    mark(False, "the fetch's end %s, the pull's end %s and the taint's removal %s are all found" % (fetch_end, pull_end, taint_gone))
    sys.exit()
later = max(fetch_end, pull_end)
gap = (taint_gone - later).total_seconds()
mark(0 <= gap <= 5, "gpu2 lost the taint %.3f s after the later of the fetch's end and the pull's end (the %s), 0 to 5 s" % (
     gap, "pull's end, by the kubelet's Pulled Event" if later == pull_end and kubelet_pulled else "pull's end, by the agent" if later == pull_end else "fetch's end"))
ready = (cond["Ready"] - later).total_seconds()
mark(ready <= 110, "the replica was Ready %.0f s after it, 110 s or less (Ready to the second)" % ready)
PY
}

report() {
  local d
  for d in "$RESULTS"/twonode-p-* "$RESULTS"/twonode-p0-*; do
    [ -e "$d/done" ] || continue
    echo "== $(basename "$d")"
    cat "$d/marks.txt"
  done
}

MODE=${1:-}
case $MODE in
  newnode | untainted) setup; one "$MODE" "$RESULTS/twonode-$MODE" ;;
  p | p0) setup; one "$MODE" "$RESULTS/twonode-$MODE-${2:?a run number}" ;;
  armp)
    setup
    for run in p-1 p-2 p0-1; do
      if [ -e "$RESULTS/twonode-$run/done" ]; then echo "$run is done"; else one "${run%-*}" "$RESULTS/twonode-$run"; fi
    done
    report
    ;;
  report) pin_context; report ;;
  *) sed -n '2,20p' "$0"; exit 2 ;;
esac
