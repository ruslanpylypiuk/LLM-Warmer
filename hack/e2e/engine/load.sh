#!/usr/bin/env bash
# Builds the stand-in engine image and loads it into a kind cluster, the first argument, e2e by default, under its tag
# and by digest. A pod can be captured only if its engine image holds a digest. kind load imports an image under its
# tag alone, and the kubelet finds a digest reference only under that exact name, so the name by digest is added with
# ctr on each node. hack/e2e/run.sh finds it in the node's status.
set -euo pipefail

cluster=${1:-e2e}
image=modelwarm.test/vllm-standin:e2e
here=$(cd "$(dirname "$0")" && pwd)

docker build --platform linux/amd64 -t "$image" "$here"
kind load docker-image --name "$cluster" "$image"
for node in $(kind get nodes --name "$cluster"); do
	digest=$(docker exec "$node" ctr -n k8s.io images ls "name==$image" | awk 'NR == 2 {print $3}')
	[[ $digest == sha256:* ]] || { echo "no digest for $image on $node" >&2; exit 1; }
	docker exec "$node" ctr -n k8s.io images tag --force "$image" "${image%:*}@$digest" >/dev/null
	echo "$node: ${image%:*}@$digest"
done
