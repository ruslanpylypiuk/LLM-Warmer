#!/usr/bin/env bash
# Follows one tiny model from a ModelCache to pods that mount it, on the cluster of the current kubectl context, which
# has the chart installed. Creates the namespaces mw-e2e and mw-e2e-other and deletes them at the end.
# Scales the controller to 0 for a moment to check what an outage does, so do not run it on a cluster others rely on.
set -euo pipefail

system=${SYSTEM_NAMESPACE:-modelwarm-system}
selector_key=${SELECTOR_KEY:-nvidia.com/gpu.present}
image=${POD_IMAGE:-busybox:1.37}
repo=hf-internal-testing/tiny-random-gpt2
ns=mw-e2e
replicas=$(kubectl -n "$system" get deploy modelwarm-controller -o jsonpath='{.spec.replicas}')

step() { printf '\n== %s\n' "$*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

cleanup() {
	code=$?
	if [ "$code" -ne 0 ]; then
		kubectl -n "$ns" get modelcache,deploy,rs,pod -o wide || true
		kubectl get nodecache -o yaml || true
		kubectl -n "$ns" get events --sort-by=.lastTimestamp | tail -20 || true
		kubectl -n "$system" logs -l app.kubernetes.io/name=modelwarm-controller --tail=50 || true
	fi
	kubectl -n "$system" scale deploy modelwarm-controller --replicas="$replicas" >/dev/null || true
	kubectl delete ns "$ns" "$ns-other" --ignore-not-found --wait=false >/dev/null || true
	exit "$code"
}
trap cleanup EXIT

pod() { # name, extra metadata, extra spec
	local meta=${2:+, $2}
	cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1$meta}
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 1000, seccompProfile: {type: RuntimeDefault}}
  ${3:-}
  containers:
    - name: c
      image: $image
      command: [sleep, "3600"]
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
YAML
}

eventually() { # command: waits up to 30 s for it to succeed
	for _ in $(seq 30); do "$@" >/dev/null 2>&1 && break; sleep 1; done
	"$@" || fail "$*"
}

# Every engine pod has a breakdown that runs from its creation to Ready and adds up, to the second of Kubernetes timestamps.
reported() { # pods
	kubectl -n "$ns" get pod -l app=engine -o json | python3 -c '
import json, sys
from datetime import datetime
when = lambda s: datetime.strptime(s, "%Y-%m-%dT%H:%M:%SZ")
pods = json.load(sys.stdin)["items"]
assert len(pods) == int(sys.argv[1]), f"{len(pods)} pods"
for p in pods:
    start = json.loads(p["metadata"]["annotations"]["modelwarm.io/coldstart"])
    ready = next(c["lastTransitionTime"] for c in p["status"]["conditions"] if c["type"] == "Ready")
    want = (when(ready) - when(p["metadata"]["creationTimestamp"])).total_seconds()
    print(p["metadata"]["name"], start)
    assert start["totalSeconds"] == want, f"want {want} s"
    assert abs(sum(start["phaseSeconds"].values()) - want) <= 1, "the phases do not add up"' "$1"
}

metric() { # workload, series, test operator, value: compares the series' sum over the workload's pods
	local pods pod got all=
	pods=$(kubectl -n "$system" get pod -l "app.kubernetes.io/name=$1" --field-selector=status.phase=Running -o name) || return 1
	[ -n "$pods" ] || return 1
	for pod in $pods; do
		all+=$(kubectl get --raw "/api/v1/namespaces/$system/pods/${pod#pod/}:8080/proxy/metrics")$'\n' || return 1
	done
	got=$(awk -v s="$2" '$1 == s {n += $2} END {printf "%.0f", n}' <<<"$all")
	echo "$1 $2 = $got"
	test "$got" "$3" "$4"
}

denied() { # what, namespace, expected text; the pod comes on stdin
	local out
	if out=$(kubectl -n "$2" create --dry-run=server -f - 2>&1); then fail "$1 was admitted"; fi
	[[ $out == *"$3"* ]] || fail "$1 was refused for another reason: $out"
	echo "refused, $1: ${out##*denied the request: }"
}

step "a ModelCache becomes Ready"
for n in "$ns" "$ns-other"; do
	kubectl create ns "$n"
	kubectl label ns "$n" pod-security.kubernetes.io/enforce=restricted >/dev/null
done
kubectl -n "$ns" apply -f - <<YAML
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: tiny}
spec:
  source: {huggingFace: {repo: $repo, include: ["*.json", "*.safetensors"]}}
  placement: {nodeSelector: {$selector_key: "true"}}
YAML
kubectl -n "$ns" wait modelcache/tiny --for=condition=Ready --timeout=180s
rev=$(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.resolvedRevision}')

step "one annotation gives a Deployment the model, from 1 to 3 replicas"
kubectl -n "$ns" apply -f - <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: engine}
spec:
  replicas: 1
  selector: {matchLabels: {app: engine}}
  template:
    metadata:
      labels: {app: engine}
      annotations: {modelwarm.io/cache: tiny}
    spec:
      terminationGracePeriodSeconds: 1
      securityContext: {runAsNonRoot: true, runAsUser: 1000, seccompProfile: {type: RuntimeDefault}}
      tolerations: [{operator: Exists}]
      containers:
        - name: engine
          image: $image
          # The kubelet expands the variable the webhook sets.
          command: [sh, -c, 'test -s "\$0/config.json" && exec sleep 3600', \$(MODELWARM_MODEL_PATH)]
          securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
YAML
kubectl -n "$ns" rollout status deploy/engine --timeout=120s
kubectl -n "$ns" scale deploy/engine --replicas=3
kubectl -n "$ns" rollout status deploy/engine --timeout=120s
[ "$(kubectl -n "$ns" get pod -l "modelwarm.io/revision=$rev" -o name | wc -l)" -eq 3 ] || fail "not every pod carries the revision label"

read -r file want < <(kubectl get modelrevision "$rev" -o json |
	python3 -c 'import json,sys; f=next(f for f in json.load(sys.stdin)["spec"]["files"] if f["digest"].startswith("sha256:")); print(f["path"], f["digest"][7:])')
for p in $(kubectl -n "$ns" get pod -l app=engine -o name); do
	node=$(kubectl -n "$ns" get "$p" -o jsonpath='{.spec.nodeName}')
	kubectl get node "$node" -o json | grep -q "\"rev.modelwarm.io/$rev\": \"ready\"" || fail "$p runs on $node, which does not have the model"
	got=$(kubectl -n "$ns" exec "$p" -- sha256sum "/models/tiny/$file" | cut -d' ' -f1)
	[ "$got" = "$want" ] || fail "$p reads $file with sha256 $got, want $want"
	if out=$(kubectl -n "$ns" exec "$p" -- touch /models/tiny/x 2>&1); then fail "$p can write to the model"; fi
	[[ $out == *"Read-only file system"* ]] || fail "writing in $p failed for another reason: $out"
	echo "$p on $node: $file matches its sha256, read-only"
done

step "pods that may not have a model are refused"
pod p 'annotations: {modelwarm.io/cache: nope}' | denied "unknown cache" "$ns" 'has no ModelCache "nope"'
pod p 'annotations: {modelwarm.io/cache: tiny}' | denied "another namespace's cache" "$ns-other" 'has no ModelCache "tiny"'
volume="volumes: [{name: m, csi: {driver: modelwarm.io, readOnly: true, volumeAttributes: {revision: $rev}}}]"
pod p '' "$volume" | denied "another namespace's revision, by hand" "$ns-other" "may not use model revision"
pod p '' "$volume" | kubectl -n "$ns" create --dry-run=server -f - # its own namespace may

step "every pod tells how long it took to start, and the metrics agree"
eventually reported 3
of_tiny="cache=\"tiny\",namespace=\"$ns\""
read -r nodes bytes < <(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.nodes.ready} {.status.totalBytes}{"\n"}')
eventually metric modelwarm-controller "modelwarm_coldstart_seconds_count{$of_tiny}" -eq 3
eventually metric modelwarm-controller "modelwarm_coldstart_phase_seconds_count{$of_tiny,phase=\"pod-setup\"}" -eq 3
eventually metric modelwarm-controller "modelwarm_cache_nodes{$of_tiny,phase=\"Ready\"}" -eq $((nodes * replicas)) # every replica reports it
eventually metric modelwarm-controller 'modelwarm_webhook_requests_total{result="denied"}' -ge 3
eventually metric modelwarm-agent "modelwarm_mounts{rev=\"$rev\"}" -eq 3
eventually metric modelwarm-agent modelwarm_fetch_bytes_total -ge "$bytes"
eventually metric modelwarm-agent modelwarm_store_free_bytes -gt 0

step "with no controller running, only pods that use a model are refused"
kubectl -n "$system" scale deploy modelwarm-controller --replicas=0
kubectl -n "$system" wait pod -l app.kubernetes.io/name=modelwarm-controller --for=delete --timeout=90s
pod p 'annotations: {modelwarm.io/cache: tiny}' | denied "annotated pod" "$ns" "failed calling webhook"
pod p | kubectl -n "$ns" create --dry-run=server -f -

step "and they are admitted again when it is back"
kubectl -n "$system" scale deploy modelwarm-controller --replicas="$replicas"
kubectl -n "$system" rollout status deploy/modelwarm-controller --timeout=120s
for _ in $(seq 30); do
	pod p 'annotations: {modelwarm.io/cache: tiny}' | kubectl -n "$ns" create --dry-run=server -f - && ok=1 && break
	sleep 1
done
[ -n "${ok:-}" ] || fail "annotated pods are still refused"

step "a new controller reports only new pods"
kubectl -n "$ns" scale deploy/engine --replicas=4
kubectl -n "$ns" rollout status deploy/engine --timeout=120s
eventually reported 4
eventually metric modelwarm-controller "modelwarm_coldstart_seconds_count{$of_tiny}" -eq 1
echo
echo "PASS"
