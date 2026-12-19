#!/usr/bin/env bash
# Checks the ModelWarm CRDs against the API server of the current kubectl context.
#  - applies charts/modelwarm/crds and waits until they are served;
#  - every valid/*.yaml must pass a server-side dry run;
#  - every invalid/*.yaml must be rejected, and the error must contain the text on its "# expect:" line;
#  - one ModelRevision is created for real: a spec patch must be rejected, a status patch must succeed, then it is deleted;
#  - one ModelCache is created for real: patches to its source's repo, revision and include must be rejected, patches to
#    its token Secret and placement must succeed, then it is deleted.
# The CRDs stay installed. The only objects written are those two. Dry runs use the default namespace and persist nothing.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
crds=$here/../../charts/modelwarm/crds
ns=default
rows=()
fails=0

record() { # result, check, detail
	rows+=("$1|$2|$3")
	[ "$1" = PASS ] || fails=$((fails + 1))
}

first_error_line() { grep -m1 -v '^Warning' <<<"$1"; }

# check_patch check object patch expect: a merge patch of the object must be rejected with an error containing expect,
# or succeed when expect is empty.
check_patch() {
	local check=$1 obj=$2 patch=$3 expect=$4 out
	if out=$(kubectl patch -n "$ns" "$obj" --type=merge -p "$patch" 2>&1); then
		if [ -z "$expect" ]; then record PASS "$check" "accepted"; else record FAIL "$check" "accepted"; fi
	elif [ -z "$expect" ]; then
		record FAIL "$check" "rejected: $(first_error_line "$out")"
	elif [[ $out == *"$expect"* ]]; then
		record PASS "$check" "rejected: $expect"
	else
		record FAIL "$check" "rejected for another reason: $(first_error_line "$out")"
	fi
}

echo "context: $(kubectl config current-context)"
kubectl apply --server-side --field-manager=modelwarm-crdcheck -f "$crds" >/dev/null || exit 1
kubectl wait --for=condition=Established --timeout=60s -f "$crds" >/dev/null || exit 1

for f in "$here"/valid/*.yaml; do
	check=valid/$(basename "$f")
	if out=$(kubectl apply -n "$ns" --dry-run=server --validate=strict -f "$f" 2>&1); then
		record PASS "$check" "accepted"
	else
		record FAIL "$check" "rejected: $(first_error_line "$out")"
	fi
done

for f in "$here"/invalid/*.yaml; do
	check=invalid/$(basename "$f")
	expect=$(sed -n 's/^# expect: //p' "$f")
	if [ -z "$expect" ]; then
		record FAIL "$check" "fixture has no '# expect:' line"
	elif out=$(kubectl apply -n "$ns" --dry-run=server --validate=strict -f "$f" 2>&1); then
		record FAIL "$check" "accepted"
	elif [[ $out == *"$expect"* ]]; then
		record PASS "$check" "rejected: $expect"
	else
		record FAIL "$check" "rejected for another reason: $(first_error_line "$out")"
	fi
done

rev=$here/valid/modelrevision.yaml
mc=$here/valid/modelcache-full.yaml
kubectl delete --ignore-not-found --wait -f "$rev" >/dev/null 2>&1 # left over from an interrupted run
kubectl delete -n "$ns" --ignore-not-found --wait -f "$mc" >/dev/null 2>&1
trap 'kubectl delete --ignore-not-found -f "$rev" >/dev/null 2>&1; kubectl delete -n "$ns" --ignore-not-found -f "$mc" >/dev/null 2>&1' EXIT
if obj=$(kubectl create -f "$rev" -o name 2>&1); then
	record PASS "live: create ModelRevision" "$obj"

	if out=$(kubectl patch "$obj" --type=merge -p '{"spec":{"source":{"huggingFace":{"commit":"1111111111111111111111111111111111111111"}}}}' 2>&1); then
		record FAIL "live: patch spec" "accepted"
	elif [[ $out == *"spec is immutable"* ]]; then
		record PASS "live: patch spec" "rejected: spec is immutable"
	else
		record FAIL "live: patch spec" "rejected for another reason: $(first_error_line "$out")"
	fi

	status='{"status":{"authorizedNamespaces":["team-a"],"mirror":{"uri":"s3://mirror/qwen","verifiedAt":"2026-12-14T00:00:00Z"},"origin":{"credentialsSecret":"mw-cred-x"}}}'
	if out=$(kubectl patch "$obj" --subresource=status --type=merge -p "$status" 2>&1) &&
		got=$(kubectl get "$obj" -o jsonpath='{.status.authorizedNamespaces[0]} {.status.mirror.uri} {.status.origin.credentialsSecret}') &&
		[ "$got" = "team-a s3://mirror/qwen mw-cred-x" ]; then
		record PASS "live: patch status" "stored: $got"
	else
		record FAIL "live: patch status" "$(first_error_line "$out${got:+ got: $got}")"
	fi

	if out=$(kubectl delete "$obj" --wait 2>&1); then
		record PASS "live: delete ModelRevision" "deleted"
	else
		record FAIL "live: delete ModelRevision" "$(first_error_line "$out")"
	fi
else
	record FAIL "live: create ModelRevision" "$(first_error_line "$obj")"
fi

# What a cache resolves to is pinned in its status, so its source cannot change under it. The token can, for rotation.
if obj=$(kubectl create -n "$ns" -f "$mc" -o name 2>&1); then
	record PASS "live: create ModelCache" "$obj"
	check_patch "live: patch repo" "$obj" '{"spec":{"source":{"huggingFace":{"repo":"Qwen/Qwen2.5-0.5B"}}}}' "repo is immutable"
	check_patch "live: patch revision" "$obj" '{"spec":{"source":{"huggingFace":{"revision":"v2"}}}}' "revision is immutable"
	check_patch "live: patch include" "$obj" '{"spec":{"source":{"huggingFace":{"include":["*.safetensors"]}}}}' "include is immutable"
	check_patch "live: remove include" "$obj" '{"spec":{"source":{"huggingFace":{"include":null}}}}' "include is immutable"
	check_patch "live: patch tokenSecretRef" "$obj" '{"spec":{"source":{"huggingFace":{"tokenSecretRef":{"name":"hf-token-2"}}}}}' ""
	check_patch "live: patch placement" "$obj" '{"spec":{"placement":{"nodeSelector":{"pool":"gpu"}}}}' ""
	if out=$(kubectl delete -n "$ns" "$obj" --wait 2>&1); then
		record PASS "live: delete ModelCache" "deleted"
	else
		record FAIL "live: delete ModelCache" "$(first_error_line "$out")"
	fi
else
	record FAIL "live: create ModelCache" "$(first_error_line "$obj")"
fi

printf '\n%-6s %-46s %s\n' RESULT CHECK DETAIL
for r in "${rows[@]}"; do
	IFS='|' read -r result check detail <<<"$r"
	printf '%-6s %-46s %s\n' "$result" "$check" "$detail"
done
printf '\n%d checks, %d failed\n' "${#rows[@]}" "$fails"
[ "$fails" -eq 0 ]
