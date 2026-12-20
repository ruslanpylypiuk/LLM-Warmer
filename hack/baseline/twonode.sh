#!/usr/bin/env bash
# Phase 1's two-node test (PLAN.md, PR6 Verify) on the playground's two GPU nodes, and CC0 check (9).
# gpu1 holds ModelCache mw-bench/qwen and gpu2 holds nothing. A Deployment of 2 replicas then asks for the model:
# one replica fits only on gpu1, the warm node, and the other only on gpu2, the cold one.
#   newnode    gpu2 stands for a node Karpenter adds: one patch gives it the label the cache selects and the warming
#              taint of startupTaints at once. Expect: gpu2 keeps the taint until its copy is Ready and loses it in
#              the same reconcile as it gets the ready label, and the second replica waits Pending, then schedules
#              on gpu2. Both GPU nodes and not the server end with the ready label.
#   untainted  gpu2 is tainted first and matched by the cache after. The controller removes the taint at once,
#              because no cache targets the node yet, so the second replica lands on gpu2 while it downloads.
# Run it with the cc0-tools pod on gpu1 (hack/baseline/cc0.sh starts it). It leaves the cache placed on gpu1 only.
# Usage: hack/baseline/twonode.sh newnode|untainted      results: hack/baseline/results/twonode-<mode>/
set -euo pipefail
cd "$(dirname "$0")"
MODE=${1:?newnode or untainted}
NS=mw-bench OUT=results/twonode-$MODE MWCTL=../../bin/mwctl SEL=modelwarm-test/twonode
mkdir -p "$OUT"
GPU1=$(kubectl get node -l playground/pool=gpu1 -o jsonpath='{.items[0].metadata.name}')
GPU2=$(kubectl get node -l playground/pool=gpu2 -o jsonpath='{.items[0].metadata.name}')
REV=$(kubectl -n "$NS" get mc qwen -o jsonpath='{.status.resolvedRevision}')
LABEL=rev.modelwarm.io/$REV
log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$OUT/timeline.txt"; }
: > "$OUT/timeline.txt"

place() { # place the cache on the nodes with a label
  kubectl -n "$NS" patch mc qwen --type=json -p "[{\"op\":\"replace\",\"path\":\"/spec/placement/nodeSelector\",\"value\":$1}]" >/dev/null
}
kubectl -n "$NS" delete deploy twonode --ignore-not-found --wait=true >/dev/null
kubectl -n "$NS" wait --for=delete pod -l app=modelwarm-twonode --timeout=5m >/dev/null 2>&1 || true
# Start state: the cache on gpu1 only, and gpu2 without its copy.
kubectl label node "$GPU1" "$SEL=true" --overwrite >/dev/null
place "{\"$SEL\":\"true\"}"
kubectl label node "$GPU2" "$SEL-" >/dev/null 2>&1 || true
kubectl taint node "$GPU2" modelwarm.io/warming- >/dev/null 2>&1 || true
for _ in $(seq 1 120); do
  [ -z "$(kubectl get nc "$GPU2" -o jsonpath='{.spec.revisions[*].name}{.status.revisions[*].name}')" ] && break
  sleep 2
done
# gpu1 starts as the baseline runs do: the page cache dropped. Each mode gets fresh compile roots on both nodes.
kubectl -n "$NS" exec cc0-tools-gpu1 -- sh -c 'sync; echo 3 > /proc/sys/vm/drop_caches'
STARTED=$(date -u +%Y-%m-%dT%H:%M:%SZ)
log "start: gpu2 revisions [$(kubectl get nc "$GPU2" -o jsonpath='{.status.revisions[*].name}')], vLLM image on gpu2: $(kubectl get node "$GPU2" -o jsonpath='{.status.images[*].names}' | grep -c vllm-openai || true)"

if [ "$MODE" = newnode ]; then
  taints=$(kubectl get node "$GPU2" -o json | python3 -c 'import json,sys
t=[x for x in json.load(sys.stdin)["spec"].get("taints",[]) if x["key"]!="modelwarm.io/warming"]
print(json.dumps(t+[{"key":"modelwarm.io/warming","value":"true","effect":"NoSchedule"}]))')
  kubectl patch node "$GPU2" --type=merge -p "{\"metadata\":{\"labels\":{\"$SEL\":\"true\"}},\"spec\":{\"taints\":$taints}}" >/dev/null
  log "gpu2 labelled $SEL=true and tainted modelwarm.io/warming:NoSchedule in one patch"
else
  kubectl taint node "$GPU2" modelwarm.io/warming=true:NoSchedule --overwrite >/dev/null
  log "gpu2 tainted modelwarm.io/warming:NoSchedule"
  kubectl label node "$GPU2" "$SEL=true" --overwrite >/dev/null
  log "gpu2 labelled $SEL=true"
fi
sed "s|/mnt/nvme/scratch/cc0/twonode|/mnt/nvme/scratch/cc0/twonode-$MODE-$(date +%s)|" twonode.yaml.tmpl | kubectl apply -f - >/dev/null
log "deployment twonode created, 2 replicas"

last=""
for _ in $(seq 1 900); do
  phase=$(kubectl get nc "$GPU2" -o jsonpath='{.status.revisions[0].phase}')
  taint=$(kubectl get node "$GPU2" -o jsonpath='{.spec.taints[?(@.key=="modelwarm.io/warming")].effect}')
  labelled=$(kubectl get node -l "$LABEL=ready" -o jsonpath='{.items[*].metadata.labels.playground/pool}')
  pods=$(kubectl -n "$NS" get pod -l app=modelwarm-twonode -o jsonpath='{range .items[*]}{.metadata.name}@{.spec.nodeName}:{.status.phase}/{.status.conditions[?(@.type=="Ready")].status} {end}' | sed "s/@$GPU1/@gpu1/g; s/@$GPU2/@gpu2/g")
  now="gpu2 ${phase:-none}, taint ${taint:-none}, ready label on [${labelled}], pods ${pods}"
  [ "$now" != "$last" ] && log "$now" && last=$now
  [ "$(kubectl -n "$NS" get deploy twonode -o jsonpath='{.status.readyReplicas}')" = 2 ] && break
  sleep 2
done

kubectl -n "$NS" get events --field-selector reason=FailedScheduling -o jsonpath='{range .items[*]}{.involvedObject.name}: {.message}{"\n"}{end}' \
  | sed "s/$GPU1/gpu1/g; s/$GPU2/gpu2/g" | sort -u | tee -a "$OUT/timeline.txt"
kubectl -n modelwarm-system logs deploy/modelwarm-controller --since-time="$STARTED" 2>/dev/null | grep -E 'removed warming taint' | sed "s/$GPU2/gpu2/g" | tee -a "$OUT/timeline.txt" || true
for pod in $(kubectl -n "$NS" get pod -l app=modelwarm-twonode -o name); do
  node=$(kubectl -n "$NS" get "$pod" -o jsonpath='{.spec.nodeName}' | sed "s/$GPU1/gpu1/; s/$GPU2/gpu2/")
  "$MWCTL" coldstart -n "$NS" -o json "$pod" > "$OUT/$node.json"
  "$MWCTL" coldstart -n "$NS" "$pod" > "$OUT/$node.txt" || true
  kubectl -n "$NS" logs "$pod" --timestamps > "$OUT/$node.log"
  # CC0 (9): the vLLM key factors each replica hashed.
  kubectl -n "$NS" exec "$pod" -- sh -c 'cat /var/cache/modelwarm/vllm/torch_compile_cache/*/rank_0_0/backbone/cache_key_factors.json' > "$OUT/$node.cache_key_factors.json"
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
fa, fb = dict(flat(a)), dict(flat(b))
diff = sorted(k for k in fa.keys() | fb.keys() if fa.get(k) != fb.get(k))
print("cache_key_factors.json: %d leaves, %d differ between the replicas on gpu1 and gpu2" % (len(fa), len(diff)))
for k in diff[:20]:
    print("  %s: %r != %r" % (k, fa.get(k), fb.get(k)))
PY

# Leave the cache on gpu1 alone, as the benchmark expects, and the nodes as they were.
kubectl -n "$NS" delete deploy twonode --wait=false >/dev/null
place '{"playground/pool":"gpu1"}'
kubectl label node "$GPU1" "$SEL-" >/dev/null
kubectl label node "$GPU2" "$SEL-" >/dev/null
kubectl get node -o custom-columns=NODE:.metadata.labels.playground/pool,TAINTS:.spec.taints[*].key | tee -a "$OUT/timeline.txt"
