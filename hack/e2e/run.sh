#!/usr/bin/env bash
# Follows one tiny model from a ModelCache to pods that mount it, on the cluster of the current kubectl context, which
# has the chart installed. Creates the namespaces mw-e2e and mw-e2e-other and the NodeCache mw-e2e-not-a-node, and
# deletes them at the end.
# Scales the controller to 0 for a moment to check what an outage does, drops the page cache of a node running the
# agent to check a warm, and, with the chart's compileCache.enabled, restarts that agent, stops it for half a minute,
# and writes compile cache requests into its NodeCache by hand, so do not run it on a cluster others rely on. The
# compile cache steps run a stand-in engine, which hack/e2e/engine/load.sh loads into kind.
set -euo pipefail

system=${SYSTEM_NAMESPACE:-modelwarm-system}
node_ns=${NODE_NAMESPACE:-$system-node}
selector_key=${SELECTOR_KEY:-nvidia.com/gpu.present}
image=${POD_IMAGE:-busybox:1.37}
repo=hf-internal-testing/tiny-random-gpt2
ns=mw-e2e
fake_node=mw-e2e-not-a-node
replicas=$(kubectl -n "$system" get deploy modelwarm-controller -o jsonpath='{.spec.replicas}')
tmp=$(mktemp -d)

step() { printf '\n== %s\n' "$*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

cleanup() {
	code=$?
	if [ "$code" -ne 0 ]; then
		kubectl -n "$ns" get modelcache,deploy,rs,pod -o wide || true
		kubectl get nodecache -o yaml || true
		kubectl -n "$ns" get events --sort-by=.lastTimestamp | tail -20 || true
		kubectl -n "$system" logs -l app.kubernetes.io/name=modelwarm-controller --tail=50 || true
		kubectl -n "$system" logs -l app.kubernetes.io/name=modelwarm-agent -c agent --tail=50 || true
		kubectl -n "$node_ns" get pod -o wide || true
	fi
	rm -rf "$tmp"
	kubectl -n "$system" delete pod mw-e2e-drop-caches mw-e2e-node --ignore-not-found --wait=false >/dev/null || true
	kubectl -n "$system" scale deploy modelwarm-controller --replicas="$replicas" >/dev/null || true
	kubectl delete ns "$ns" "$ns-other" --ignore-not-found --wait=false >/dev/null || true
	kubectl delete nodecache "$fake_node" --ignore-not-found --wait=false >/dev/null || true
	if [ -n "${agent_stopped:-}" ]; then start_agent || true; fi
	# The controller drops its own requests and entries once the namespaces are gone, but not the ones written by hand.
	if [ -n "${gpu:-}" ]; then
		kubectl patch nodecache "$gpu" --type=merge -p '{"spec":{"captures":null}}' >/dev/null 2>&1 || true
	fi
	exit "$code"
}
trap cleanup EXIT

start_agent() { # runs the agent on its nodes again, after the step that stops it
	kubectl -n "$system" patch ds modelwarm-agent --type=json \
		-p '[{"op": "remove", "path": "/spec/template/spec/nodeSelector/mw-e2e-stopped"}]' >/dev/null
	agent_stopped=
}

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

denied() { # what, namespace, expected text, and the kubectl to send it with, kubectl by default; the pod comes on stdin
	local out
	if out=$("${4:-kubectl}" -n "$2" create --dry-run=server -f - 2>&1); then fail "$1 was admitted"; fi
	[[ $out == *"$3"* ]] || fail "$1 was refused for another reason: $out"
	out=${out##*denied the request: }
	echo "refused, $1: ${out##*denied request: }"
}

may() { # namespace, verb, resource: whether the agent's service account may, yes or no
	kubectl auth can-i --as="system:serviceaccount:$system:modelwarm-agent" -n "$1" "$2" "$3" || true
}

as_agent() { kubectl --kubeconfig="$tmp/agent" "$@"; }

status_patch() { # NodeCache: writes its status with the agent's token, and stores nothing. kubectl patch would read
	# nodecaches/status first, which the agent may not; the agent's own patch reads nothing. A status update is the
	# same UPDATE to admission.
	local obj
	obj=$(as_agent get nodecache "$1" -o json) || return
	as_agent replace --subresource=status --dry-run=server -f - <<<"$obj"
}

reader() { # node, extra pod spec, container securityContext, hostPath: a pod shaped like the agent's warm readers
	local sc=${3:-'{allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}'}
	cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: mw-e2e-reader}
spec:
  nodeName: $1
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext: {runAsNonRoot: true, runAsUser: 65532, seccompProfile: {type: RuntimeDefault}}
  ${2:-}
  containers:
    - name: warm
      image: $agent_image
      args: [warm, --dir=/model]
      volumeMounts: [{name: model, mountPath: /model, readOnly: true}]
      securityContext: $sc
  volumes: [{name: model, hostPath: {path: ${4:-$store/revisions/$rev}, type: Directory}}]
YAML
}

started() { # namespace, pod name: how many times the kubelet started a container of a pod of that name there
	kubectl -n "$1" get events --field-selector "reason=Started,involvedObject.name=$2" -o name | wc -l
}

no_readers() { [ -z "$(kubectl -n "$node_ns" get pod -o name)" ]; }

writer() { # name, extra spec: a restricted pod on the GPU node with a compile cache volume of the model at /cache
	cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1}
spec:
  nodeSelector: {$selector_key: "true"}
  tolerations: [{operator: Exists}]
  terminationGracePeriodSeconds: 1
  securityContext: {runAsNonRoot: true, runAsUser: 1000, seccompProfile: {type: RuntimeDefault}}
  ${2:-}
  containers:
    - name: c
      image: $image
      command: [sleep, "3600"]
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      volumeMounts: [{name: cc, mountPath: /cache}]
  volumes:
    - {name: cc, csi: {driver: modelwarm.io, readOnly: false, volumeAttributes: {revision: $rev, compileKey: "sha256:$(printf '%064d' 0)"}}}
YAML
}

opted_in() { # whether the GPU node's NodeCache lets the test namespace mount compile cache volumes of the model
	kubectl get nodecache "$gpu" -o json | python3 -c '
import json, sys
r = next(r for r in json.load(sys.stdin)["spec"]["revisions"] if r["name"] == sys.argv[1])
sys.exit(sys.argv[2] not in r.get("compileNamespaces", []))' "$rev" "$ns"
}

opted_out() { ! opted_in; }

node_state() { # the GPU node's compile cache scratch dirs, the loop devices bound to a volume file, then its trees
	kubectl -n "$system" delete pod mw-e2e-node --ignore-not-found >/dev/null
	kubectl -n "$system" apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: mw-e2e-node}
spec:
  nodeName: $gpu
  restartPolicy: Never
  tolerations: [{operator: Exists}]
  containers:
    - name: c
      image: $image
      command: [sh, -c, 'ls -A /scratch; cat /sys/block/loop*/loop/backing_file 2>/dev/null | grep volume.img || true; ls -A /compile']
      volumeMounts: [{name: scratch, mountPath: /scratch, readOnly: true}, {name: compile, mountPath: /compile, readOnly: true}]
  volumes:
    - {name: scratch, hostPath: {path: $store/scratch, type: Directory}}
    - {name: compile, hostPath: {path: $store/compile, type: Directory}}
YAML
	kubectl -n "$system" wait pod/mw-e2e-node --for=jsonpath='{.status.phase}'=Succeeded --timeout=60s >/dev/null || return
	kubectl -n "$system" logs mw-e2e-node
}

node_clean() { local out; out=$(node_state) && echo "$out" && [ -z "$out" ]; }

compile_key="sha256:$(printf '%064d' 0)" # the key writer pods' volumes carry

request() { # pod, service account: asks the GPU node's agent to capture the pod's volume, as the controller would, in
	# place of any other request, and prints the pod's uid
	local uid
	uid=$(kubectl -n "$ns" get pod "$1" -o jsonpath='{.metadata.uid}')
	kubectl patch nodecache "$gpu" --type=merge -p "{\"spec\":{\"captures\":[{\"podUID\":\"$uid\",\"namespace\":\"$ns\",
		\"serviceAccount\":\"${2:-default}\",\"revision\":\"$rev\",\"podKey\":\"$compile_key\"}]}}" >/dev/null
	echo "$uid"
}

answer() { # pod uid: the agent's answer to the pod's capture request, as JSON
	kubectl get nodecache "$gpu" -o json | python3 -c '
import json, sys
a = [a for a in json.load(sys.stdin).get("status", {}).get("captures", []) if a["podUID"] == sys.argv[1]]
assert a, "no answer"
print(json.dumps(a[0]))' "$1"
}

unanswered() { ! answer "$1" >/dev/null 2>&1; }

answered() { # pod uid, then a Python test of the answer a: waits for the answer and checks it
	local a
	eventually answer "$1" >/dev/null
	a=$(answer "$1")
	python3 -c 'import json, sys; a = json.loads(sys.argv[1]); assert '"$2"', a' "$a" || fail "the answer to $1 is $a"
	echo "$a"
}

tree_ready() { # tree name: whether the GPU node's status says the tree is Ready
	kubectl get nodecache "$gpu" -o json | python3 -c '
import json, sys
t = [t for t in json.load(sys.stdin).get("status", {}).get("compileCaches", []) if t["name"] == sys.argv[1]]
sys.exit(not t or t[0]["phase"] != "Ready")' "$1"
}

on_node() { local out; out=$(node_state) && [[ $out == *"$1"* ]]; }

off_node() { local out; out=$(node_state) && [[ $out != *"$1"* ]]; }

engine() { # name, extra metadata, extra container fields, extra spec: a pod of the cache tiny that runs the stand-in
	# engine, by default by digest, so that it can be captured
	cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1, annotations: {modelwarm.io/cache: tiny}${2:+, $2}}
spec:
  tolerations: [{operator: Exists}]
  terminationGracePeriodSeconds: 1
  securityContext: {runAsNonRoot: true, runAsUser: 1000, seccompProfile: {type: RuntimeDefault}}
  ${4:-}
  containers:
    - name: engine
      image: ${engine_ref:-$engine_image}
      readinessProbe: {exec: {command: [test, -e, /tmp/ready]}, periodSeconds: 1}
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      ${3:-}
YAML
}

result() { # pod, then namespace: the pod's compile cache result, the reason and message of its condition
	kubectl -n "${2:-$ns}" get pod "$1" -o json | python3 -c '
import json, sys
c = [c for c in json.load(sys.stdin)["status"].get("conditions", []) if c["type"] == "modelwarm.io/compile-cache" and c["status"] == "True"]
assert c, "no result"
print(c[0]["reason"] + ": " + c[0].get("message", ""))'
}

result_is() { local got; got=$(result "$1" "${3:-$ns}") && [[ $got == "$2: "* ]]; } # pod, reason, then namespace

gate_seconds() { # pod: seconds from ContainersReady to the gate's condition, less than 0 if it came first, once the
	# gate came no later than Ready
	kubectl -n "$ns" get pod "$1" -o json | python3 -c '
import json, sys
from datetime import datetime
when = lambda s: datetime.strptime(s, "%Y-%m-%dT%H:%M:%SZ")
c = {c["type"]: when(c["lastTransitionTime"]) for c in json.load(sys.stdin)["status"]["conditions"]}
gate, ready, containers = c["modelwarm.io/compile-cache"], c["Ready"], c["ContainersReady"]
assert gate <= ready, f"gate {gate}, Ready {ready}"
print(int((gate - containers).total_seconds()))'
}

entries() { # the GPU node's entries, one a line: namespace, service account, the pod it was captured from, tree
	kubectl get nodecache "$gpu" -o json | python3 -c '
import json, sys
for e in json.load(sys.stdin)["spec"].get("compileCaches", []):
    print(e["namespace"], e["serviceAccount"], e["capturedFrom"]["pod"], e["name"])'
}

tree_of() { entries | awk -v n="$1" -v p="$2" '$1 == n && $3 == p {print $4}'; } # namespace, pod

none_of() { ! entries | awk -v n="$1" '$1 == n {found = 1} END {exit !found}'; } # namespace: it has no entry

no_requests() { [ -z "$(kubectl get nodecache "$gpu" -o jsonpath='{.spec.captures[*].podUID}')" ]; }

reported_as() { # pod, result: its cold-start annotation reports that compile cache result
	kubectl -n "$ns" get pod "$1" -o json | python3 -c '
import json, sys
a = json.load(sys.stdin)["metadata"]["annotations"]["modelwarm.io/coldstart"]
assert json.loads(a)["compileCache"]["result"] == sys.argv[1], a' "$2"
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

step "the agent may create pods and read Secrets only in the node namespace, which holds nothing else"
for v in create delete; do
	[[ $(may "$system" "$v" pods) == no* ]] || fail "the agent may $v pods in $system"
	[[ $(may "$node_ns" "$v" pods) == yes ]] || fail "the agent may not $v its readers in $node_ns"
done
[[ $(may "$system" get secrets) == no* ]] || fail "the agent may read Secrets in $system"
[[ $(may "$node_ns" get secrets) == yes ]] || fail "the agent may not read the token copies in $node_ns"
[[ $(may "$node_ns" list secrets) == no* ]] || fail "the agent may list Secrets in $node_ns"
[ "$(kubectl -n "$node_ns" get serviceaccount -o name)" = serviceaccount/default ] || fail "$node_ns holds another service account"
# The model is public, so there is no token to copy.
[ -z "$(kubectl -n "$node_ns" get secret -o name)" ] || fail "$node_ns holds a Secret"
echo "the agent may create pods and get Secrets in $node_ns, and neither in $system"
# Its Events are about its NodeCache, which has no namespace, so they go to default.
[[ $(may default create events.events.k8s.io) == yes ]] || fail "the agent may not create Events in default"
for n in "$system" "$node_ns" "$ns"; do
	[[ $(may "$n" create events.events.k8s.io) == no* ]] || fail "the agent may create Events in $n"
done
echo "the agent may create Events in default only"

step "a pod the agent's token creates there must be a reader on the agent's own node"
gpu=$(kubectl get node -l "$selector_key=true" -o jsonpath='{.items[0].metadata.name}')
other=$(kubectl get node -l "!$selector_key" -o jsonpath='{.items[0].metadata.name}')
agent_pod=$(kubectl -n "$system" get pod -l app.kubernetes.io/name=modelwarm-agent --field-selector "spec.nodeName=$gpu" -o jsonpath='{.items[0].metadata.name}')
read -r agent_image store < <(kubectl -n "$system" get ds modelwarm-agent -o json | python3 -c '
import json, sys
c = json.load(sys.stdin)["spec"]["template"]["spec"]["containers"][0]
print(c["image"], next(a.split("=", 1)[1] for a in c["args"] if a.startswith("--store-host-dir=")))')
# A token bound to the agent's pod, as the kubelet gives the agent, so the API server knows which node it comes from.
kubectl config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >"$tmp/ca.crt"
as_agent config set-cluster e2e --server="$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')" \
	--certificate-authority="$tmp/ca.crt" --embed-certs >/dev/null
as_agent config set-credentials agent >/dev/null \
	--token="$(kubectl -n "$system" create token modelwarm-agent --bound-object-kind=Pod --bound-object-name="$agent_pod" --duration=10m)"
as_agent config set-context agent --cluster=e2e --user=agent >/dev/null
as_agent config use-context agent >/dev/null
reader "$gpu" | as_agent -n "$node_ns" create --dry-run=server -f - # a reader on its own node may run
reader "$gpu" | denied "a pod in $system" "$system" 'cannot create resource "pods"' as_agent
reader "$other" | denied "a reader on $other" "$node_ns" "only on its own node" as_agent
reader "$gpu" "hostPID: true" | denied "a reader in the node's PID namespace" "$node_ns" "node's namespaces" as_agent
reader "$gpu" "" "{privileged: true}" | denied "a privileged reader" "$node_ns" "may not gain privileges" as_agent
reader "$gpu" "" "" / | denied "a reader of the node's root" "$node_ns" "only hostPaths of revisions" as_agent
# The agent deletes its own finished readers, which the warm-on-mount step below shows. A pod on another node it may not.
reader "$other" | kubectl -n "$node_ns" create -f - >/dev/null
if out=$(as_agent -n "$node_ns" delete pod mw-e2e-reader --dry-run=server 2>&1); then fail "the agent's token deleted a pod on $other"; fi
[[ $out == *"only pods on its own node"* ]] || fail "the delete of a pod on $other was refused for another reason: $out"
echo "refused, deleting a pod on $other: ${out##*denied request: }"
kubectl -n "$node_ns" delete pod mw-e2e-reader >/dev/null

step "the agent's token may write only its own node's NodeCache, and only its status"
# The agent runs on one node here, so another node's NodeCache is one made for a node that does not exist.
kubectl create -f - >/dev/null <<YAML
apiVersion: modelwarm.io/v1alpha1
kind: NodeCache
metadata: {name: $fake_node}
YAML
status_patch "$gpu" >/dev/null # its own node's may
if out=$(status_patch "$fake_node" 2>&1); then fail "the agent's token wrote the status of $fake_node"; fi
[[ $out == *"only its own node's NodeCache status"* ]] || fail "the status patch of $fake_node was refused for another reason: $out"
echo "refused, the status of another node's NodeCache: ${out##*denied request: }"
for v in create update patch delete; do
	[[ $(may default "$v" nodecaches.modelwarm.io) == no* ]] || fail "the agent may $v NodeCaches"
done
echo "the agent may write NodeCache status, and nothing else of a NodeCache"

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

step "a mount of a revision out of the page cache starts a reader in the node namespace, which the agent reports and deletes"
reader_pod=mw-warm-$rev-$(printf %s "$gpu" | sha256sum | cut -c1-8)
before=$(started "$node_ns" "$reader_pod")
kubectl -n "$system" apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: mw-e2e-drop-caches}
spec:
  nodeName: $gpu
  restartPolicy: Never
  tolerations: [{operator: Exists}]
  containers:
    - name: c
      image: $image
      command: [sh, -c, 'sync && echo 1 >/proc/sys/vm/drop_caches']
      securityContext: {privileged: true}
YAML
if ! kubectl -n "$system" wait pod/mw-e2e-drop-caches --for=jsonpath='{.status.phase}'=Succeeded --timeout=90s; then
	kubectl -n "$system" logs mw-e2e-drop-caches || true
	fail "could not drop the page cache of $gpu"
fi
kubectl -n "$system" delete pod mw-e2e-drop-caches >/dev/null
pod warm 'annotations: {modelwarm.io/cache: tiny}' 'terminationGracePeriodSeconds: 1' | kubectl -n "$ns" apply -f -
kubectl -n "$ns" wait pod/warm --for=condition=Ready --timeout=120s
for _ in $(seq 90); do [ "$(started "$node_ns" "$reader_pod")" -gt "$before" ] && break; sleep 1; done
[ "$(started "$node_ns" "$reader_pod")" -gt "$before" ] || fail "no reader $reader_pod started in $node_ns"
[ "$(started "$system" "$reader_pod")" -eq 0 ] || fail "a reader ran in $system"
eventually no_readers
for _ in $(seq 30); do
	warmed=$(kubectl -n default get events --field-selector "reason=Warmed,involvedObject.name=$gpu" -o jsonpath='{.items[*].message}')
	[[ $warmed == *"of revision $rev into the page cache"* ]] && break
	sleep 1
done
[[ $warmed == *"of revision $rev into the page cache"* ]] || fail "the NodeCache has no Warmed event for $rev: $warmed"
echo "$reader_pod ran in $node_ns, and the agent reported and deleted it"
# Its cold start is reported now, so the next steps count only the pods they start.
kubectl -n "$ns" delete pod warm >/dev/null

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

cap=$(kubectl -n "$system" get ds modelwarm-agent -o json | python3 -c '
import json, sys
args = json.load(sys.stdin)["spec"]["template"]["spec"]["containers"][0]["args"]
print(next((a.split("=", 1)[1] for a in args if a.startswith("--compile-volume-bytes=")), ""))')
if [ -z "$cap" ]; then
	echo
	echo "PASS, without the compile cache steps: the chart's compileCache.enabled is off"
	exit 0
fi

step "a namespace that opts in gets a private, capped volume in each pod"
kubectl -n "$ns" patch modelcache tiny --type=merge -p '{"spec":{"compileCache":"Capture"}}' >/dev/null
eventually opted_in
# The webhook admits the volume once the cache says CompileCache=True, which placement writes after the NodeCache.
kubectl -n "$ns" wait modelcache tiny --for=condition=CompileCache --timeout=30s >/dev/null
for p in cc-1 cc-2; do writer "$p" | kubectl -n "$ns" apply -f -; done
kubectl -n "$ns" wait pod/cc-1 pod/cc-2 --for=condition=Ready --timeout=120s
[ "$(kubectl -n "$ns" exec cc-1 -- sh -c 'echo hello >/cache/f && cat /cache/f')" = hello ] || fail "cc-1 cannot write its volume"
kubectl -n "$ns" exec cc-2 -- test ! -e /cache/f || fail "cc-2 sees the file cc-1 wrote"
# The flags are checked where the driver sets them, on the node: the runtime's bind into the container does not keep
# nosuid and nodev, which restricted pods do not need, since they cannot gain privileges.
target="/var/lib/kubelet/pods/$(kubectl -n "$ns" get pod cc-1 -o jsonpath='{.metadata.uid}')/volumes/kubernetes.io~csi/cc/mount"
opts=$(kubectl -n "$system" exec "$agent_pod" -c agent -- awk -v t="$target" '$2 == t {print $4}' /proc/self/mounts)
[[ ,$opts, == *,rw,* && ,$opts, == *,nosuid,* && ,$opts, == *,nodev,* ]] || fail "the volume is mounted '$opts' on $gpu, want rw, nosuid and nodev"
echo "cc-1 writes its volume as uid 1000, and cc-2 does not see the file; mounted $opts"
mib=$((cap / 1048576))
if out=$(kubectl -n "$ns" exec cc-1 -- dd if=/dev/zero of=/cache/fill bs=1M count="$mib" 2>&1); then fail "cc-1 wrote $mib MiB to a volume of $cap bytes"; fi
[[ $out == *"No space left on device"* ]] || fail "writing past the cap failed for another reason: $out"
kubectl -n "$ns" exec cc-1 -- rm /cache/fill
echo "a write of $mib MiB to a volume of $cap bytes fails: No space left on device"

step "the volumes outlive an agent restart"
old=$(kubectl -n "$system" get pod -l app.kubernetes.io/name=modelwarm-agent --field-selector "spec.nodeName=$gpu" -o jsonpath='{.items[0].metadata.name}')
kubectl -n "$system" delete pod "$old" >/dev/null
new_agent() {
	agent_pod=$(kubectl -n "$system" get pod -l app.kubernetes.io/name=modelwarm-agent --field-selector "spec.nodeName=$gpu" -o jsonpath='{.items[0].metadata.name}')
	[ -n "$agent_pod" ] && [ "$agent_pod" != "$old" ]
}
eventually new_agent
kubectl -n "$system" wait pod "$agent_pod" --for=condition=Ready --timeout=120s
# The plugin serves once it has removed the scratch of the volumes no pod mounts.
serving() { kubectl -n "$system" logs "$agent_pod" -c agent | grep -q "CSI node plugin serving"; }
eventually serving
[ "$(kubectl -n "$ns" exec cc-1 -- sh -c 'echo again >>/cache/f && cat /cache/f')" = $'hello\nagain' ] || fail "cc-1 lost its volume when the agent restarted"
state=$(node_state) || fail "could not read the scratch of $gpu"
for u in $(kubectl -n "$ns" get pod cc-1 cc-2 -o jsonpath='{.items[*].metadata.uid}'); do
	[[ $state == *"$u"* ]] || fail "the restarted agent removed the scratch of pod $u: $state"
done
echo "cc-1 still writes its volume after $old was replaced by $agent_pod, and the scratch of both pods is kept"

step "the agent refuses a request of another scope, and a volume with a symlink"
# Requests written by hand: the controller asks only for pods with the gate, and leaves these alone.
uid=$(request cc-2 other)
answered "$uid" 'a["phase"] == "Refused" and "service account" in a["message"]'
# A request never changes, so the next one waits until this one and its answer are gone.
kubectl patch nodecache "$gpu" --type=merge -p '{"spec":{"captures":null}}' >/dev/null
eventually unanswered "$uid"
kubectl -n "$ns" exec cc-2 -- sh -c 'mkdir -p /cache/triton/K && echo k >/cache/triton/K/k.cubin && ln -s /etc/passwd /cache/triton/K/passwd'
uid=$(request cc-2)
answered "$uid" 'a["phase"] == "Refused" and "symlink" in a["message"]'
kubectl patch nodecache "$gpu" --type=merge -p '{"spec":{"captures":null}}' >/dev/null
eventually unanswered "$uid"

step "a pod that can be captured gets the gate, and is Ready only once its volume is captured"
read -r engine_image engine_tag < <(kubectl get node "$gpu" -o json | python3 -c '
import json, sys
names = [n for i in json.load(sys.stdin)["status"]["images"] for n in i.get("names") or []]
pick = lambda s: next((n for n in names if s in n), "-")
print(pick("/vllm-standin@sha256:"), pick("/vllm-standin:"))')
[ "$engine_image" != - ] && [ "$engine_tag" != - ] || fail "$gpu has no stand-in engine by digest and by tag: run hack/e2e/engine/load.sh"
kubectl -n "$ns" create serviceaccount other >/dev/null
engine e-1 | kubectl -n "$ns" apply -f -
kubectl -n "$ns" wait pod/e-1 --for=condition=Ready --timeout=120s
[ "$(kubectl -n "$ns" get pod e-1 -o jsonpath='{.spec.readinessGates[*].conditionType}')" = modelwarm.io/compile-cache ] || fail "e-1 has no gate"
result_is e-1 Captured || fail "e-1: $(result e-1), want Captured"
waited=$(gate_seconds e-1) || fail "e-1 was Ready before its volume was captured"
[ "$waited" -ge 0 ] || fail "e-1's gate opened $((-waited)) s before ContainersReady"
[ "$(kubectl -n "$ns" logs e-1)" = compiled ] || fail "e-1 did not start empty"
tree=$(tree_of "$ns" e-1)
[ -n "$tree" ] || fail "no entry lists e-1's tree: $(entries)"
eventually tree_ready "$tree"
eventually on_node "$tree"
eventually no_requests
echo "e-1 started empty, its gate opened $waited s after ContainersReady, and Ready came after: $(result e-1)"

step "a pod of the same key starts from the tree, without a file written after the capture: a hit"
kubectl -n "$ns" exec e-1 -- sh -c 'echo late >"$TRITON_CACHE_DIR/K/late.cubin"'
engine e-2 | kubectl -n "$ns" apply -f -
kubectl -n "$ns" wait pod/e-2 --for=condition=Ready --timeout=120s
result_is e-2 Hit || fail "e-2: $(result e-2), want Hit"
[ "$(kubectl -n "$ns" logs e-2)" = "started from a tree" ] || fail "e-2 did not start from $tree"
[ "$(kubectl -n "$ns" exec e-2 -- sh -c 'cat "$TRITON_CACHE_DIR/K/k.cubin"')" = kernel ] || fail "e-2 lacks the kernel e-1 wrote"
kubectl -n "$ns" exec e-2 -- sh -c 'test ! -e "$TRITON_CACHE_DIR/K/late.cubin"' || fail "e-2 got the file e-1 wrote after its capture"
kubectl -n "$ns" exec e-2 -- sh -c 'echo more >>"$TRITON_CACHE_DIR/K/k.cubin"' || fail "e-2 cannot write the files it started with"
eventually reported_as e-2 hit
echo "e-2 started from $tree without late.cubin, and its cold-start annotation says hit: $(result e-2)"

step "a pod of another service account, or of another namespace, starts empty"
engine e-sa '' '' 'serviceAccountName: other' | kubectl -n "$ns" apply -f -
kubectl -n "$ns-other" apply -f - <<YAML
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: tiny}
spec:
  source: {huggingFace: {repo: $repo, include: ["*.json", "*.safetensors"]}}
  placement: {nodeSelector: {$selector_key: "true"}}
  compileCache: Capture
YAML
kubectl -n "$ns-other" wait modelcache tiny --for=condition=CompileCache --timeout=120s >/dev/null
engine e-other | kubectl -n "$ns-other" apply -f -
kubectl -n "$ns" wait pod/e-sa --for=condition=Ready --timeout=120s
kubectl -n "$ns-other" wait pod/e-other --for=condition=Ready --timeout=120s
result_is e-sa Captured || fail "e-sa: $(result e-sa), want Captured"
result_is e-other Captured "$ns-other" || fail "e-other: $(result e-other "$ns-other"), want Captured"
[ "$(kubectl -n "$ns" logs e-sa)" = compiled ] || fail "e-sa, of service account other, started from a tree"
[ "$(kubectl -n "$ns-other" logs e-other)" = compiled ] || fail "e-other, of $ns-other, started from a tree"
tree_sa=$(tree_of "$ns" e-sa)
tree_other=$(tree_of "$ns-other" e-other)
[ -n "$tree_sa" ] && [ -n "$tree_other" ] && [ "$tree_sa" != "$tree" ] && [ "$tree_other" != "$tree" ] || fail "entries: $(entries)"
echo "e-sa and e-other started empty, and each has a tree of its own: $tree_sa, $tree_other"

step "a pod with a hand-written key is refused at once, and not captured"
# The webhook does not write this pod. Its revision label lets the controller see it, and its gate is hand-written.
kubectl -n "$ns" apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: e-forged, labels: {modelwarm.io/revision: $rev}}
spec:
  nodeSelector: {$selector_key: "true"}
  tolerations: [{operator: Exists}]
  terminationGracePeriodSeconds: 1
  securityContext: {runAsNonRoot: true, runAsUser: 1000, seccompProfile: {type: RuntimeDefault}}
  readinessGates: [{conditionType: modelwarm.io/compile-cache}]
  containers:
    - name: engine
      image: $engine_image
      env: [{name: VLLM_CACHE_ROOT, value: /var/cache/modelwarm/vllm}, {name: TRITON_CACHE_DIR, value: /var/cache/modelwarm/triton}]
      readinessProbe: {exec: {command: [test, -e, /tmp/ready]}, periodSeconds: 1}
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      volumeMounts: [{name: cc, mountPath: /var/cache/modelwarm}]
  volumes:
    - {name: cc, csi: {driver: modelwarm.io, readOnly: false, volumeAttributes: {revision: $rev, compileKey: "$compile_key"}}}
YAML
kubectl -n "$ns" wait pod/e-forged --for=condition=Ready --timeout=120s
[[ $(result e-forged) == "Refused: PodKeyMismatch"* ]] || fail "e-forged: $(result e-forged), want Refused: PodKeyMismatch"
waited=$(gate_seconds e-forged)
[ "$waited" -le 5 ] || fail "e-forged's gate opened $waited s after ContainersReady, want at once"
[ -z "$(tree_of "$ns" e-forged)" ] || fail "e-forged's volume was listed: $(entries)"
echo "e-forged's gate opened $waited s from ContainersReady: $(result e-forged)"

step "a pod whose image is a tag gets the volume and no gate, and is skipped"
engine_ref=$engine_tag engine e-tag | kubectl -n "$ns" apply -f -
kubectl -n "$ns" wait pod/e-tag --for=condition=Ready --timeout=120s
[ -z "$(kubectl -n "$ns" get pod e-tag -o jsonpath='{.spec.readinessGates}')" ] || fail "e-tag has a readiness gate"
kubectl -n "$ns" exec e-tag -- sh -c 'test -s "$TRITON_CACHE_DIR/K/k.cubin"' || fail "e-tag has no compile cache volume"
eventually result_is e-tag Skipped
[[ $(result e-tag) == "Skipped: ImageNotPinned"* ]] || fail "e-tag: $(result e-tag), want Skipped: ImageNotPinned"
eventually reported_as e-tag skipped
echo "e-tag: $(result e-tag)"

step "with the agent stopped, a gate opens after the timeout"
# The engine waits for /tmp/go, so its volume is mounted before the agent stops, and its probe passes after.
engine e-hold '' 'env: [{name: HOLD, value: "1"}]' | kubectl -n "$ns" apply -f -
kubectl -n "$ns" wait pod/e-hold --for=jsonpath='{.status.containerStatuses[0].started}'=true --timeout=120s
old=$agent_pod
agent_stopped=1
kubectl -n "$system" patch ds modelwarm-agent -p '{"spec":{"template":{"spec":{"nodeSelector":{"mw-e2e-stopped":"true"}}}}}' >/dev/null
kubectl -n "$system" wait pod "$old" --for=delete --timeout=90s
kubectl -n "$ns" exec e-hold -- touch /tmp/go
kubectl -n "$ns" wait pod/e-hold --for=condition=Ready --timeout=90s
result_is e-hold Timeout || fail "e-hold: $(result e-hold), want Timeout"
waited=$(gate_seconds e-hold)
[ "$waited" -ge 29 ] && [ "$waited" -le 35 ] || fail "e-hold's gate opened $waited s after ContainersReady, want about 30"
echo "with no agent on $gpu, e-hold's gate opened $waited s after ContainersReady: $(result e-hold)"
start_agent
for _ in $(seq 90); do new_agent && break; sleep 1; done
new_agent || fail "the agent did not come back on $gpu"
kubectl -n "$system" wait pod "$agent_pod" --for=condition=Ready --timeout=120s
eventually serving
eventually no_requests

step "every start is counted by what became of its volume"
of_tiny_compile="cache=\"tiny\",namespace=\"$ns\""
for r in captured:2 hit:1 skipped:1 timeout:1 miss:0 stale:0; do
	eventually metric modelwarm-controller "modelwarm_compile_cache_starts_total{$of_tiny_compile,result=\"${r%:*}\"}" -eq "${r#*:}"
done
# e-forged names no cache, so it is in no series.
eventually metric modelwarm-controller "modelwarm_compile_cache_starts_total{$of_tiny_compile,result=\"refused\"}" -eq 0

step "turning the opt-in off removes the namespace's trees, and a pod admitted before cannot mount its volume"
writer cc-late "schedulingGates: [{name: modelwarm.io/e2e}]" | kubectl -n "$ns" apply -f -
kubectl -n "$ns" patch modelcache tiny --type=merge -p '{"spec":{"compileCache":"None"}}' >/dev/null
eventually opted_out
eventually none_of "$ns"
eventually off_node "$tree"
eventually off_node "$tree_sa"
on_node "$tree_other" || fail "the opt-out of $ns removed $ns-other's tree $tree_other"
echo "$tree and $tree_sa left $gpu, and $tree_other of $ns-other stays"
kubectl -n "$ns" patch pod cc-late --type=json -p '[{"op": "remove", "path": "/spec/schedulingGates"}]' >/dev/null
for _ in $(seq 60); do
	refused=$(kubectl -n "$ns" get events --field-selector "reason=FailedMount,involvedObject.name=cc-late" -o jsonpath='{.items[*].message}')
	[[ $refused == *"has not opted in to the compile cache"* ]] && break
	sleep 1
done
[[ $refused == *"has not opted in to the compile cache"* ]] || fail "cc-late was not refused its volume: $refused"
echo "refused: ${refused##*desc = }"

step "nothing is left on the node once the pods are gone"
kubectl -n "$ns" delete pod cc-1 cc-2 cc-late e-1 e-2 e-sa e-forged e-tag e-hold >/dev/null
kubectl -n "$ns-other" delete modelcache tiny >/dev/null
kubectl -n "$ns-other" delete pod e-other >/dev/null
eventually node_clean
echo "no scratch dir, no loop device bound to a volume file, and no tree on $gpu"
echo
echo "PASS"
