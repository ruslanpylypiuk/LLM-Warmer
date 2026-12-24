#!/usr/bin/env bash
# Runs ModelWarm's warming taint against a real Karpenter on kind, with no cloud. Karpenter runs its KWOK cloud
# provider, which creates Node objects with no kubelet behind them, and KWOK makes those nodes Ready and their pods
# Running. No agent runs on such a node, so this script writes each node's NodeCache status in the agent's place, as
# hack/e2e/run.sh does for its new node. Karpenter, the scheduler, the webhook and the controller are the real ones.
#
#   hack/autoscale/run.sh          up, test, then down
#   hack/autoscale/run.sh up       creates kind cluster $CLUSTER (autoscale) and installs KWOK, Karpenter and ModelWarm
#   hack/autoscale/run.sh test     runs the checks on that cluster
#   hack/autoscale/run.sh down     deletes the cluster
#
# Everything it downloads, builds and records goes in $AUTOSCALE_DIR (~/.cache/modelwarm-autoscale), with the
# cluster's kubeconfig, so it never reads or changes another kubectl context. KEEP=1 keeps the cluster at the end.
# LONG=1 also leaves a node whose agent never reports for 16 minutes, past Karpenter's 15-minute registration timeout
# and ModelWarm's 5-minute agent timeout. It needs docker, kind, kubectl, helm, go, git, curl and python3, and reaches
# GitHub and Hugging Face. A whole run took 7.5 minutes, and 3 more the first time, to build Karpenter. LONG=1 adds 18.
set -euo pipefail

cluster=${CLUSTER:-autoscale}
dir=${AUTOSCALE_DIR:-$HOME/.cache/modelwarm-autoscale}
mkdir -p "$dir"
export KUBECONFIG=$dir/kubeconfig
root=$(cd "$(dirname "$0")/../.." && pwd)

karpenter_version=v1.15.3
karpenter_commit=944eb7a0b3e296ace1ed9e97055f15ca4650dffb
karpenter_image=karpenter-kwok.test/controller:$karpenter_version
kwok_version=v0.8.0
kwok_sha256=a4c16e6431e382dcb5c1903139344b7a68652f16a6460337fe17a678a426f405
stage_sha256=2f28d95564ec43056c0873f7a25ac7d2a5bba4c8496c72f8b3ee73fd4f54ee24
node_image=kindest/node:v1.35.0@sha256:4613778f3cfcd10e615029370f5786704559103cf27bef934597ba562b269661
src=$dir/karpenter-$karpenter_version

system=modelwarm-system
ns=mw-autoscale
repo=hf-internal-testing/tiny-random-gpt2
consolidate_after=20

step() { printf '\n== %s\n' "$*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
note() { echo "  $*"; }

within() { # seconds, command: waits that long for it to succeed
	local n=$1
	shift
	for _ in $(seq "$n"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done
	"$@" || fail "$*"
}

holds() { # seconds, command: fails if the command stops succeeding within that time
	local n=$1
	shift
	for _ in $(seq "$n"); do "$@" >/dev/null 2>&1 || fail "$* stopped holding"; sleep 1; done
}

own_cluster() {
	[ "$(kubectl config current-context 2>/dev/null)" = "kind-$cluster" ] || fail "$KUBECONFIG is not the kubeconfig of kind cluster $cluster"
}

fetch() { # url, sha256, file
	[ -f "$3" ] || curl -sSfL -o "$3" "$1"
	echo "$2  $3" | sha256sum -c --quiet - || fail "$3 does not match its pinned sha256"
}

up() {
	# One kind node: kindnet on every other one routes each KWOK node's pod range through the KWOK controller's pod IP,
	# which only the node that runs that pod reaches, and panics.
	if ! kind get clusters 2>/dev/null | grep -x "$cluster" >/dev/null; then
		kind create cluster --name "$cluster" --image "$node_image" --kubeconfig "$KUBECONFIG"
	fi
	own_cluster

	step "ModelWarm's controller image"
	# No agent runs on a KWOK node, so the agent image is not loaded.
	make -C "$root" images P="${P:-4}" REGISTRY=modelwarm.test VERSION=autoscale IMAGES=controller
	kind load docker-image --name "$cluster" modelwarm.test/controller:autoscale

	step "Karpenter $karpenter_version with its KWOK provider, built from source"
	[ -d "$src" ] || git clone --quiet --depth 1 --branch "$karpenter_version" https://github.com/kubernetes-sigs/karpenter.git "$src"
	[ "$(git -C "$src" rev-parse HEAD)" = "$karpenter_commit" ] || fail "$src is not Karpenter $karpenter_version at $karpenter_commit"
	local bin=$dir/build-$karpenter_commit
	if [ ! -x "$bin/karpenter" ]; then
		mkdir -p "$bin"
		(cd "$src" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o "$bin/karpenter" ./kwok)
	fi
	printf 'FROM scratch\nCOPY karpenter /karpenter\nENTRYPOINT ["/karpenter"]\n' | docker build -q -t "$karpenter_image" -f - "$bin"
	kind load docker-image --name "$cluster" "$karpenter_image"

	step "KWOK $kwok_version"
	mkdir -p "$dir/kwok-$kwok_version"
	fetch "https://github.com/kubernetes-sigs/kwok/releases/download/$kwok_version/kwok.yaml" "$kwok_sha256" "$dir/kwok-$kwok_version/kwok.yaml"
	fetch "https://github.com/kubernetes-sigs/kwok/releases/download/$kwok_version/stage-fast.yaml" "$stage_sha256" "$dir/kwok-$kwok_version/stage-fast.yaml"
	kubectl apply --server-side -f "$dir/kwok-$kwok_version/kwok.yaml" >/dev/null
	kubectl wait crd stages.kwok.x-k8s.io --for=condition=Established --timeout=60s >/dev/null
	kubectl apply --server-side -f "$dir/kwok-$kwok_version/stage-fast.yaml" >/dev/null
	# The stages Karpenter's own KWOK install adds.
	kubectl apply --server-side -f "$src/hack/kwok/stages" >/dev/null
	kubectl -n kube-system rollout status deploy/kwok-controller --timeout=3m

	step "Karpenter"
	kubectl apply --server-side -f "$src/kwok/charts/crds" >/dev/null
	helm upgrade --install karpenter "$src/kwok/charts" --namespace kube-system --skip-crds --wait --timeout 3m \
		--set controller.image.repository="${karpenter_image%:*}" --set controller.image.tag="$karpenter_version" \
		--set logLevel=debug --set replicas=1 \
		--set settings.featureGates.staticCapacity=false --set settings.featureGates.capacityBuffer=false
	kubectl -n kube-system rollout status deploy/karpenter --timeout=3m

	step "ModelWarm"
	helm upgrade --install modelwarm "$root/charts/modelwarm" --namespace "$system" --create-namespace --wait --timeout 3m \
		--set image.registry=modelwarm.test --set image.tag=autoscale --set agent.storeHostPath=/var/lib/modelwarm

	step "a KWOKNodeClass and two NodePools: gpu, with the warming startup taint, and general, which weighs more"
	# Both pools taint their nodes, so that nothing but the test's pods lands on a node that has no kubelet: in
	# particular no controller replica, which would then only seem to run. gpu has the label the caches select on, as a
	# GPU NodePool would.
	kubectl apply -f - <<YAML
apiVersion: karpenter.kwok.sh/v1alpha1
kind: KWOKNodeClass
metadata: {name: default}
---
apiVersion: karpenter.sh/v1
kind: NodePool
metadata: {name: gpu}
spec:
  weight: 10
  template:
    metadata:
      labels: {nvidia.com/gpu.present: "true"}
    spec:
      nodeClassRef: {group: karpenter.kwok.sh, kind: KWOKNodeClass, name: default}
      requirements:
        - {key: node.kubernetes.io/instance-type, operator: In, values: [c-4x-amd64-linux]}
        - {key: karpenter.sh/capacity-type, operator: In, values: [on-demand]}
      taints:
        - {key: nvidia.com/gpu, effect: NoSchedule}
      startupTaints:
        - {key: modelwarm.io/warming, effect: NoSchedule}
      expireAfter: 720h
  disruption:
    consolidationPolicy: WhenEmpty
    consolidateAfter: ${consolidate_after}s
    budgets: [{nodes: "100%"}]
  limits: {cpu: "40"}
---
apiVersion: karpenter.sh/v1
kind: NodePool
metadata: {name: general}
spec:
  weight: 100
  template:
    spec:
      nodeClassRef: {group: karpenter.kwok.sh, kind: KWOKNodeClass, name: default}
      requirements:
        - {key: node.kubernetes.io/instance-type, operator: In, values: [c-4x-amd64-linux]}
        - {key: karpenter.sh/capacity-type, operator: In, values: [on-demand]}
      taints:
        - {key: modelwarm.test/general, effect: NoSchedule}
      expireAfter: 720h
  disruption:
    consolidationPolicy: WhenEmpty
    consolidateAfter: ${consolidate_after}s
    budgets: [{nodes: "100%"}]
  limits: {cpu: "40"}
YAML
	kubectl wait nodepool gpu general --for=condition=Ready --timeout=60s
}

down() {
	kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG"
}

# One pod per node: each asks for 3 of the 4 CPUs of the only instance type the pools allow. Each needs a node of some
# NodePool, so none lands on a kind node, and leaves the choice of pool to Karpenter.
pod() { # name, then cache, or nothing for a pod with no model, then extra kubectl flags
	local meta="{name: $1}"
	[ -z "${2:-}" ] || meta="{name: $1, annotations: {modelwarm.io/cache: $2}}"
	kubectl -n "$ns" apply "${@:3}" -f - <<YAML
apiVersion: v1
kind: Pod
metadata: $meta
spec:
  tolerations:
    - {key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}
    - {key: modelwarm.test/general, operator: Exists, effect: NoSchedule}
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms: [{matchExpressions: [{key: karpenter.sh/nodepool, operator: Exists}]}]
  containers:
    - name: c
      image: busybox:1.37
      command: [sleep, "3600"]
      resources: {requests: {cpu: "3"}}
YAML
}

claims() { # pool: its NodeClaims, by name
	kubectl get nodeclaim -l "karpenter.sh/nodepool=$1" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'
}
claim_count_is() { [ "$(claims "$1" | grep -c .)" = "$2" ]; } # pool, count
new_claim() { # pool, the claims it had before: prints the one claim it has now and did not have then
	local c found=
	for c in $(claims "$1"); do
		[[ " $2 " == *" $c "* ]] && continue
		[ -z "$found" ] || return 1
		found=$c
	done
	[ -n "$found" ] && echo "$found"
}
node_of() { kubectl get nodeclaim "$1" -o jsonpath='{.status.nodeName}'; } # claim
has_node() { [ -n "$(node_of "$1")" ] && kubectl get node "$(node_of "$1")" >/dev/null; } # claim
initialized() { kubectl get nodeclaim "$1" -o jsonpath='{.status.conditions[?(@.type=="Initialized")].status}/{.status.conditions[?(@.type=="Initialized")].reason}'; } # claim
initialized_is() { [ "$(initialized "$1")" = "$2" ]; } # claim, status/reason
tainted() { kubectl get node "$1" -o jsonpath='{.spec.taints[*].key}' | tr ' ' '\n' | grep -x modelwarm.io/warming >/dev/null; } # node
untainted() { ! tainted "$1"; }
gone() { ! kubectl get "$1" "$2" >/dev/null 2>&1; } # kind, name
pending() { [ -z "$(kubectl -n "$ns" get pod "$1" -o jsonpath='{.spec.nodeName}')" ]; } # pod
bound_to() { [ "$(kubectl -n "$ns" get pod "$1" -o jsonpath='{.spec.nodeName}')" = "$2" ]; } # pod, node
lists() { [[ " $(kubectl get nodecache "$1" -o jsonpath='{.spec.revisions[*].name}' 2>/dev/null) " == *" $2 "* ]]; } # node, revision
created() { date -d "$(kubectl get "$@" -o jsonpath='{.metadata.creationTimestamp}')" +%s; } # kind and name, or -n ns kind name
elapsed() { echo "$(($(date +%s) - $1)) s"; } # since

report() { # node, phase, then free bytes (90 GiB): writes the node's NodeCache status as its agent would, on a disk of
	# 100 GiB, with each revision of its spec in that phase
	local status
	status=$(python3 -c '
import json, sys
from datetime import datetime, timezone
nc, revs, phase, free = json.loads(sys.argv[1]), json.loads(sys.argv[2]), sys.argv[3], int(sys.argv[4])
size = {r["metadata"]["name"]: sum(f["size"] for f in r["spec"]["files"]) for r in revs["items"]}
now = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
rows = []
for r in nc["spec"].get("revisions", []):
    row = {"name": r["name"], "phase": phase}
    if phase == "Ready":
        row.update(bytes=size[r["name"]], verifiedAt=now)
    if phase == "Failed":
        row["message"] = "written by hack/autoscale in place of a failed fetch"
    rows.append(row)
print(json.dumps({"status": {"capacityBytes": 100 << 30, "freeBytes": free, "revisions": rows}}))' \
		"$(kubectl get nodecache "$1" -o json)" "$(kubectl get modelrevision -o json)" "$2" "${3:-$((90 << 30))}") &&
		kubectl patch nodecache "$1" --subresource=status --type=merge -p "$status" >/dev/null
}

cache() { # name, repo, then extra spec
	kubectl -n "$ns" apply -f - >/dev/null <<YAML
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: $1}
spec:
  source: {huggingFace: {repo: $2, include: [config.json]}}
  placement: {nodeSelector: {nvidia.com/gpu.present: "true"}}
  ${3:-}
YAML
}

test_run() {
	own_cluster
	# Not local: the EXIT trap reads them after this function returns.
	start=$(date +%s)
	run=$dir/run-$(date -u +%Y%m%dT%H%M%SZ)
	mkdir -p "$run"
	echo "evidence goes to $run"
	cleanup() {
		code=$?
		if [ "$code" -ne 0 ]; then
			kubectl get nodeclaim,node -o wide || true
			kubectl -n "$ns" get pod,modelcache -o wide || true
			kubectl get nodecache -o yaml | tail -60 || true
			kubectl -n "$system" logs -l app.kubernetes.io/name=modelwarm-controller --tail=40 || true
		fi
		[ -z "${watcher:-}" ] || { kill "$watcher"; wait "$watcher"; } 2>/dev/null || true
		kubectl -n kube-system logs deploy/karpenter >"$run/karpenter.log" 2>&1 || true
		kubectl -n "$system" logs -l app.kubernetes.io/name=modelwarm-controller --tail=-1 --prefix >"$run/controller.log" 2>&1 || true
		kubectl -n "$system" scale deploy modelwarm-controller --replicas=2 >/dev/null 2>&1 || true
		kubectl delete ns "$ns" --ignore-not-found --wait=false >/dev/null 2>&1 || true
		echo "evidence in $run"
		exit "$code"
	}
	trap cleanup EXIT

	step "the cluster starts with no node from Karpenter"
	kubectl delete ns "$ns" --ignore-not-found --wait=true >/dev/null
	# A node an earlier run left warming would never go by itself.
	kubectl delete nodeclaim --all --wait=true >/dev/null
	within 120 claim_count_is gpu 0
	within 120 claim_count_is general 0
	kubectl create ns "$ns" >/dev/null
	python3 "$root/hack/autoscale/timeline.py" watch "$run/timeline.jsonl" "$ns" &
	watcher=$!

	step "a ModelCache that no node matches resolves, and says NoNodes"
	cache tiny "$repo" "rollout: {maxConcurrentNodes: 1}"
	resolved() { [ -n "$(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.resolvedRevision}')" ]; }
	within 90 resolved
	rev=$(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.resolvedRevision}')
	reason_is() { [ "$(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}')" = "$1" ]; }
	silent_is() { [ "$(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.nodes.silent}')" = "$1" ]; }
	within 30 reason_is NoNodes
	note "tiny resolved to $rev"

	step "a pod of a cache that has not resolved is refused, so Karpenter has no pod to make a node for"
	cache missing "hf-internal-testing/modelwarm-autoscale-no-such-repo"
	if out=$(pod refused missing 2>&1); then fail "the webhook admitted a pod of an unresolved cache"; fi
	[[ "$out" == *"has no resolved revision"* ]] || fail "refused for another reason: $out"
	note "refused: ${out#*denied the request: }"
	kubectl -n "$ns" delete modelcache missing --wait=false >/dev/null

	step "the webhook's nodeSelector picks NodePool gpu, though general weighs more, and the preferred ready label does not hold Karpenter up"
	pod plain >/dev/null
	pod p1 tiny >/dev/null
	within 60 claim_count_is gpu 1
	within 60 claim_count_is general 1
	c1=$(claims gpu)
	cg=$(claims general)
	note "p1 (with the annotation) got NodeClaim $c1 of gpu $(($(created nodeclaim "$c1") - $(created -n "$ns" pod p1))) s after it was created"
	note "plain (no annotation, same spec) got NodeClaim $cg of general $(($(created nodeclaim "$cg") - $(created -n "$ns" pod plain))) s after it was created"
	kubectl -n "$ns" get pod p1 -o jsonpath='  p1 nodeSelector {.spec.nodeSelector}, preferred {.spec.affinity.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].preference.matchExpressions[0].key}{"\n"}'
	relaxed=$(kubectl -n kube-system logs deploy/karpenter | grep 'relaxing soft constraints' | grep "\"Pod\":{\"name\":\"p1\",\"namespace\":\"$ns\"}" | head -1 || true)
	[ -n "$relaxed" ] || fail "Karpenter logged no relaxation of p1's preferred ready label"
	note "Karpenter: $(python3 -c 'import json,sys; l=json.loads(sys.argv[1]); print(l.get("message"), "|", l.get("reason"))' "$relaxed")"
	kubectl -n "$ns" wait pod plain --for=condition=Ready --timeout=60s >/dev/null
	kubectl -n "$ns" delete pod plain --wait=false >/dev/null

	step "p1 stays Pending while its node warms, and Karpenter makes no other node for it"
	within 60 has_node "$c1"
	n1=$(node_of "$c1")
	within 30 tainted "$n1"
	within 30 lists "$n1" "$rev"
	note "$n1 joined with the warming taint, and placement listed $rev in its NodeCache"
	agent=$(kubectl -n "$system" get pod -l app.kubernetes.io/name=modelwarm-agent --field-selector "spec.nodeName=$n1" -o jsonpath='{.items[0].metadata.name}')
	[ -n "$agent" ] || fail "no agent pod on $n1"
	kubectl -n "$system" wait pod "$agent" --for=condition=Ready --timeout=60s >/dev/null
	[ -z "$(kubectl get nodecache "$n1" -o jsonpath='{.status}')" ] || fail "the NodeCache of $n1 has a status nobody wrote"
	note "KWOK says agent pod $agent is Ready on $n1, and the NodeCache has no status: placement reads only the status"
	report "$n1" Fetching
	holds 30 pending p1
	tainted "$n1" || fail "$n1 lost its taint while its revision was Fetching"
	claim_count_is gpu 1 || fail "Karpenter made another gpu node while p1 waited: $(claims gpu)"
	initialized_is "$c1" Unknown/StartupTaintsExist || fail "$c1 is Initialized $(initialized "$c1")"
	note "for 30 s: p1 Pending, $n1 tainted, one gpu NodeClaim, $c1 Initialized $(initialized "$c1")"
	note "Karpenter: $(kubectl -n "$ns" get events --field-selector involvedObject.name=p1,reason=Nominated -o jsonpath='{.items[-1:].message} ({.items[-1:].count} times)')"

	step "with no controller running the taint stays, even once the node is Ready, and goes when the controller is back"
	kubectl -n "$system" scale deploy modelwarm-controller --replicas=0 >/dev/null
	no_controller() { [ -z "$(kubectl -n "$system" get pod -l app.kubernetes.io/name=modelwarm-controller -o name)" ]; }
	within 60 no_controller
	report "$n1" Ready
	holds 20 tainted "$n1"
	pending p1 || fail "p1 was bound with no controller running"
	note "for 20 s with the controller at 0 replicas and $rev Ready on $n1: still tainted, p1 Pending"
	kubectl -n "$system" scale deploy modelwarm-controller --replicas=2 >/dev/null
	back=$(date +%s)
	within 120 untainted "$n1"
	note "the taint went $(elapsed "$back") after the controller was scaled back up"
	within 30 bound_to p1 "$n1"
	within 30 initialized_is "$c1" True/Initialized
	note "p1 was bound to $n1, and $c1 is Initialized"
	# The leader removes the taint before the webhook Service has a ready endpoint, so wait for the webhook too.
	within 120 pod admitted tiny --dry-run=server

	step "a node whose fetch fails keeps its taint, and Karpenter neither replaces it nor deletes it"
	before=$(claims gpu)
	pod p2 tiny >/dev/null
	within 60 new_claim gpu "$before"
	c2=$(new_claim gpu "$before")
	within 60 has_node "$c2"
	n2=$(node_of "$c2")
	if [ -n "${LONG:-}" ]; then
		within 60 lists "$n2" "$rev"
		note "LONG: no status is written for $n2 for 16 minutes"
		holds 960 tainted "$n2"
		pending p2 || fail "p2 was bound to an unwarmed node"
		claim_count_is gpu 2 || fail "Karpenter made or removed gpu nodes: $(claims gpu)"
		initialized_is "$c2" Unknown/StartupTaintsExist || fail "$c2 is Initialized $(initialized "$c2")"
		note "after 16 minutes with no agent report: $n2 tainted, p2 Pending, $c2 not deleted"
		# Placement stopped counting the silent node 5 minutes after it made its NodeCache, and counts it in silent.
		reason_is Ready || fail "tiny says $(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}')"
		silent_is 1 || fail "tiny counts $(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.nodes.silent}') silent nodes, want 1, $n2"
		[[ $(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}') == *"1 matching node is not counted"* ]] ||
			fail "tiny's Ready message does not name the silent node"
		note "and tiny says Ready, $(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}'), with silent 1, while p2 waits for $n2"
	fi
	within 60 lists "$n2" "$rev"
	report "$n2" Failed
	within 30 silent_is ""
	holds 60 tainted "$n2"
	pending p2 || fail "p2 was bound to a node whose fetch failed"
	claim_count_is gpu 2 || fail "Karpenter made or removed gpu nodes: $(claims gpu)"
	[ -z "$(kubectl get nodeclaim "$c2" -o jsonpath='{.metadata.deletionTimestamp}')" ] || fail "Karpenter is deleting $c2"
	note "for 60 s with $rev Failed on $n2: tainted, p2 Pending, $c2 $(initialized "$c2"), no other gpu NodeClaim"

	step "an empty node that still warms is not consolidated"
	kubectl -n "$ns" delete pod p2 --wait=true >/dev/null
	holds $((consolidate_after * 3)) has_node "$c2"
	note "$n2 has been empty for $((consolidate_after * 3)) s, three times consolidateAfter, and Karpenter keeps it"

	step "once it is warm, the empty node is consolidated, and its NodeCache goes with it"
	report "$n2" Ready
	warm=$(date +%s)
	within 30 untainted "$n2"
	within 30 initialized_is "$c2" True/Initialized
	within 180 gone node "$n2"
	note "$n2 was deleted $(elapsed "$warm") after it was reported Ready"
	within 60 gone nodecache "$n2"
	note "its NodeCache is gone"

	step "pitfall: a new node with no room for the cache loses its taint, and the pod lands there without the model"
	before=$(claims gpu)
	pod p3 tiny >/dev/null
	within 60 new_claim gpu "$before"
	c3=$(new_claim gpu "$before")
	within 60 has_node "$c3"
	n3=$(node_of "$c3")
	within 60 lists "$n3" "$rev"
	# 1 KiB free on 100 GiB: the revision does not fit above the 20% reserve.
	report "$n3" Pending 1024
	within 30 untainted "$n3"
	within 30 bound_to p3 "$n3"
	lists "$n3" "$rev" && fail "$n3 still lists $rev"
	no_room() { [ "$(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.nodes.noRoom}')" = 1 ]; }
	within 30 no_room
	note "$n3 dropped $rev, lost its taint, and p3 was bound there: tiny says $(kubectl -n "$ns" get modelcache tiny -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}')"
	kubectl -n "$ns" delete pod p3 --wait=false >/dev/null
	# Before the next step, or its pods could land on this empty node.
	within 180 gone node "$n3"

	step "two pods that need two new nodes: both nodes warm, one after the other with maxConcurrentNodes 1"
	before=$(claims gpu)
	pod p4 tiny >/dev/null
	pod p5 tiny >/dev/null
	two_new() { [ "$(comm -13 <(echo "$before" | sort) <(claims gpu | sort) | grep -c .)" = 2 ]; }
	within 60 two_new
	mapfile -t pair < <(comm -13 <(echo "$before" | sort) <(claims gpu | sort))
	within 60 has_node "${pair[0]}"
	within 60 has_node "${pair[1]}"
	na=$(node_of "${pair[0]}")
	nb=$(node_of "${pair[1]}")
	one_listed() { [ "$( (lists "$na" "$rev" && echo x; lists "$nb" "$rev" && echo x) | grep -c x)" = 1 ]; }
	within 60 one_listed
	if lists "$na" "$rev"; then first=$na second=$nb; else first=$nb second=$na; fi
	holds 15 one_listed
	tainted "$second" || fail "$second, outside the wave, lost its taint"
	pending p4 && pending p5 || fail "a pod was bound before any new node was warm"
	note "the wave gave $rev to $first; $second waits with its taint and nothing in its spec"
	report "$first" Ready
	within 30 untainted "$first"
	within 30 lists "$second" "$rev"
	tainted "$second" || fail "$second lost its taint before it was Ready"
	note "$first is warm, and the wave moved on to $second"
	report "$second" Ready
	within 30 untainted "$second"
	bound() { [ -n "$(kubectl -n "$ns" get pod p4 -o jsonpath='{.spec.nodeName}')" ] && [ -n "$(kubectl -n "$ns" get pod p5 -o jsonpath='{.spec.nodeName}')" ]; }
	within 30 bound
	note "p4 on $(kubectl -n "$ns" get pod p4 -o jsonpath='{.spec.nodeName}'), p5 on $(kubectl -n "$ns" get pod p5 -o jsonpath='{.spec.nodeName}')"
	extra=$(comm -13 <(echo "$before" | sort) <(claims gpu | sort) | grep -c . || true)
	[ "$extra" = 2 ] || fail "Karpenter made $extra gpu nodes for p4 and p5"

	step "a warm node that served a pod is consolidated once the pod goes, and its NodeCache goes with it"
	kubectl -n "$ns" delete pod p1 --wait=false >/dev/null
	gone_at=$(date +%s)
	within 180 gone node "$n1"
	within 60 gone nodecache "$n1"
	note "$n1 and its NodeCache were deleted $(elapsed "$gone_at") after p1 was"

	step "no gpu node was ever seen with neither Karpenter's unregistered taint nor the warming taint before ModelWarm removed it, and no pod was bound to a node before that"
	{ kill "$watcher"; wait "$watcher"; } 2>/dev/null || true
	watcher=
	python3 "$root/hack/autoscale/timeline.py" show "$run/timeline.jsonl" >"$run/timeline.txt"
	python3 "$root/hack/autoscale/timeline.py" check "$run/timeline.jsonl"

	echo
	echo "PASS in $(elapsed "$start")"
}

case "${1:-all}" in
up) up ;;
test) test_run ;;
down) down ;;
all)
	t0=$(date +%s)
	up
	if [ -z "${KEEP:-}" ]; then trap down EXIT; fi
	(test_run)
	echo "up and test took $(elapsed "$t0")"
	;;
*) fail "usage: $0 [up|test|down]" ;;
esac
