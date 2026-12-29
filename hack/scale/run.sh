#!/usr/bin/env bash
# Runs ModelWarm's controller at PLAN.md's scale envelope on kind, with no cloud and no GPU. KWOK keeps Node objects
# Ready with no kubelet behind them, the harness (hack/scale, `scale run`) plays every node's agent and the user, and a
# fake Hugging Face endpoint in the cluster (`scale hub`) answers the controller's resolver, so the controller is the
# chart's, with its default limits, and the Hub is never called. The API server writes an audit log of the controller's
# requests, which the report counts.
#
#   hack/scale/run.sh            for each node count in $NODES (100 300 1000): up, test, down
#   hack/scale/run.sh up         creates kind cluster $CLUSTER (scale) and installs KWOK, the fake Hub and ModelWarm
#   hack/scale/run.sh test N     runs the phases with N nodes on that cluster, then writes the report
#   hack/scale/run.sh report DIR writes the report of a run again
#   hack/scale/run.sh down       deletes the cluster
#
# Everything it downloads, builds and records goes in $SCALE_DIR (~/.cache/modelwarm-scale), with the cluster's
# kubeconfig, so it never reads or changes another kubectl context. KEEP=1 keeps the cluster at the end. SCALE_FLAGS
# passes flags to `scale run`, such as --phases or --steady, and HELM_FLAGS to the chart's install, such as
# --set controller.resources.limits.memory=1Gi. It needs docker, kind, kubectl, helm, go, curl and python3, and
# reaches GitHub and registry.k8s.io the first time.
set -euo pipefail

cluster=${CLUSTER:-scale}
dir=${SCALE_DIR:-$HOME/.cache/modelwarm-scale}
mkdir -p "$dir"
export KUBECONFIG=$dir/kubeconfig
root=$(cd "$(dirname "$0")/../.." && pwd)
node=$cluster-control-plane

kwok_version=v0.8.0
kwok_sha256=a4c16e6431e382dcb5c1903139344b7a68652f16a6460337fe17a678a426f405
stage_sha256=2f28d95564ec43056c0873f7a25ac7d2a5bba4c8496c72f8b3ee73fd4f54ee24
node_image=kindest/node:v1.35.0@sha256:4613778f3cfcd10e615029370f5786704559103cf27bef934597ba562b269661
system=modelwarm-system
controller_sa=system:serviceaccount:$system:modelwarm-controller

step() { printf '\n== %s\n' "$*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

own_cluster() {
	[ "$(kubectl config current-context 2>/dev/null)" = "kind-$cluster" ] || fail "$KUBECONFIG is not the kubeconfig of kind cluster $cluster"
}

fetch() { # url, sha256, file
	[ -f "$3" ] || curl -sSfL -o "$3" "$1"
	echo "$2  $3" | sha256sum -c --quiet - || fail "$3 does not match its pinned sha256"
}

up() {
	step "kind cluster $cluster, one node, with an audit log of the controller's requests"
	mkdir -p "$dir/audit-policy"
	cat >"$dir/audit-policy/policy.yaml" <<YAML
apiVersion: audit.k8s.io/v1
kind: Policy
omitStages: [RequestReceived]
rules:
  - level: Metadata
    users: ["$controller_sa"]
  - level: None
YAML
	if ! kind get clusters 2>/dev/null | grep -x "$cluster" >/dev/null; then
		kind create cluster --name "$cluster" --image "$node_image" --kubeconfig "$KUBECONFIG" --config - <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - {hostPath: $dir/audit-policy, containerPath: /etc/kubernetes/audit-policy, readOnly: true}
    kubeadmConfigPatches:
      - |
        kind: ClusterConfiguration
        apiServer:
          extraArgs:
            audit-policy-file: /etc/kubernetes/audit-policy/policy.yaml
            audit-log-path: /var/log/kubernetes/audit/audit.log
            audit-log-maxsize: "4000"
          extraVolumes:
            - {name: audit-policy, hostPath: /etc/kubernetes/audit-policy, mountPath: /etc/kubernetes/audit-policy, readOnly: true, pathType: Directory}
            - {name: audit-log, hostPath: /var/log/kubernetes/audit, mountPath: /var/log/kubernetes/audit, readOnly: false, pathType: DirectoryOrCreate}
YAML
	fi
	own_cluster
	# KWOK nodes have no network: the DaemonSets kind runs everywhere stay on the kind node.
	for ds in kindnet kube-proxy; do
		kubectl -n kube-system patch ds "$ds" --type=json -p '[{"op":"add","path":"/spec/template/spec/affinity","value":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"type","operator":"NotIn","values":["kwok"]}]}]}}}}]' >/dev/null
	done

	step "KWOK $kwok_version"
	mkdir -p "$dir/kwok-$kwok_version"
	fetch "https://github.com/kubernetes-sigs/kwok/releases/download/$kwok_version/kwok.yaml" "$kwok_sha256" "$dir/kwok-$kwok_version/kwok.yaml"
	fetch "https://github.com/kubernetes-sigs/kwok/releases/download/$kwok_version/stage-fast.yaml" "$stage_sha256" "$dir/kwok-$kwok_version/stage-fast.yaml"
	kubectl apply --server-side -f "$dir/kwok-$kwok_version/kwok.yaml" >/dev/null
	kubectl wait crd stages.kwok.x-k8s.io --for=condition=Established --timeout=60s >/dev/null
	kubectl apply --server-side -f "$dir/kwok-$kwok_version/stage-fast.yaml" >/dev/null
	kubectl -n kube-system rollout status deploy/kwok-controller --timeout=3m

	step "ModelWarm's controller image, and the harness, which is also the fake Hub's image"
	# No agent runs: the harness plays it.
	make -C "$root" images P="${P:-4}" REGISTRY=modelwarm.test VERSION=scale IMAGES=controller
	kind load docker-image --name "$cluster" modelwarm.test/controller:scale
	harness
	printf 'FROM scratch\nCOPY scale /scale\nUSER 65532\nENTRYPOINT ["/scale"]\n' | docker build -q -t modelwarm.test/scale:scale -f - "$dir/bin" >/dev/null
	kind load docker-image --name "$cluster" modelwarm.test/scale:scale

	step "the fake Hub, and the agents' service account, with the chart's agent ClusterRole"
	kubectl apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Namespace
metadata: {name: scale-hub}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: hub, namespace: scale-hub}
spec:
  selector: {matchLabels: {app: hub}}
  template:
    metadata: {labels: {app: hub}}
    spec:
      containers:
        - name: hub
          image: modelwarm.test/scale:scale
          imagePullPolicy: Never
          args: [hub, --addr=:8080]
          ports: [{containerPort: 8080}]
          readinessProbe: {httpGet: {path: /calls, port: 8080}}
---
apiVersion: v1
kind: Service
metadata: {name: hub, namespace: scale-hub}
spec:
  selector: {app: hub}
  ports: [{port: 8080, targetPort: 8080}]
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: scale-agents, namespace: scale-hub}
---
apiVersion: v1
kind: Namespace
metadata: {name: scale}
YAML
	kubectl -n scale-hub rollout status deploy/hub --timeout=2m

	step "ModelWarm, as the chart ships it, resolving against the fake Hub"
	local helm_flags
	read -ra helm_flags <<<"${HELM_FLAGS:-}"
	printf '%s\n' "${HELM_FLAGS:-}" >"$dir/helm-flags"
	helm upgrade --install modelwarm "$root/charts/modelwarm" --namespace "$system" --create-namespace --wait --timeout 3m \
		--set image.registry=modelwarm.test --set image.tag=scale --set agent.storeHostPath=/var/lib/modelwarm \
		--set huggingFace.endpoint=http://hub.scale-hub.svc:8080 "${helm_flags[@]}"
	kubectl create clusterrolebinding scale-agents --clusterrole=modelwarm-agent --serviceaccount=scale-hub:scale-agents \
		--dry-run=client -o yaml | kubectl apply -f - >/dev/null
	kubectl -n scale-hub create token scale-agents --duration=24h >"$dir/agent-token"
}

harness() {
	mkdir -p "$dir/bin"
	(cd "$root" && CGO_ENABLED=0 GOOS=linux go build -p "${P:-4}" -trimpath -o "$dir/bin/scale" ./hack/scale)
}

down() {
	kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG"
}

collect() { # run dir: what only the cluster holds, once the harness is done
	local run=$1
	docker exec "$node" cat /var/log/kubernetes/audit/audit.log >"$run/audit.log" || true
	kubectl -n "$system" get pods -o yaml >"$run/controller-pods.yaml" || true
	for p in $(kubectl -n "$system" get pods -l app.kubernetes.io/name=modelwarm-controller -o name); do
		kubectl -n "$system" logs "$p" >"$run/controller-${p#pod/}.log" 2>&1 || true
		kubectl -n "$system" logs "$p" --previous >"$run/controller-${p#pod/}-previous.log" 2>/dev/null || true
	done
	kubectl get --raw /metrics >"$run/apiserver-metrics-end.txt" || true
}

test_run() { # nodes
	own_cluster
	local n=$1 run
	run=$dir/run-$n-$(date -u +%Y%m%dT%H%M%SZ)
	mkdir -p "$run"
	echo "evidence goes to $run"
	# The host may be shared: its busiest processes show what else ran.
	{ uptime; nproc; free -m; df -h /; docker info --format 'cgroup v{{.CgroupVersion}}'; ps -eo pcpu,rss,comm --sort=-pcpu | head -12; } >"$run/machine.txt" 2>&1 || true
	harness
	cp "$dir/helm-flags" "$run/" 2>/dev/null || true
	local code=0 flags
	read -ra flags <<<"${SCALE_FLAGS:-}"
	"$dir/bin/scale" run --nodes "$n" --out "$run" --agent-token-file "$dir/agent-token" --kind-node "$node" "${flags[@]}" 2>&1 | tee "$run/harness.log" || code=$?
	collect "$run"
	python3 -I "$root/hack/scale/report.py" "$run" "$controller_sa" | tee "$run/report.md"
	echo "evidence in $run"
	return "$code"
}

case "${1:-all}" in
up) up ;;
test) test_run "${2:?nodes}" ;;
report) python3 -I "$root/hack/scale/report.py" "${2:?run dir}" "$controller_sa" ;;
down) down ;;
all)
	t0=$(date +%s)
	for n in ${NODES:-100 300 1000}; do
		up
		if [ -z "${KEEP:-}" ]; then trap down EXIT; fi
		test_run "$n"
		[ -n "${KEEP:-}" ] || { down; trap - EXIT; }
	done
	echo "took $(($(date +%s) - t0)) s"
	;;
*) fail "usage: $0 [up|test N|report DIR|down]" ;;
esac
