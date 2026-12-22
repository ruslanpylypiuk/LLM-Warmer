#!/usr/bin/env bash
# Checks the ModelWarm CRDs against the API server of the current kubectl context.
#  - applies charts/modelwarm/crds and waits until they are served;
#  - every valid/*.yaml must pass a server-side dry run;
#  - every invalid/*.yaml must be rejected, and the error must contain the text on its "# expect:" line;
#  - one ModelRevision is created for real: a spec patch must be rejected, a status patch must succeed, then it is deleted;
#  - one ModelCache is created for real: patches to its source's repo, revision and include must be rejected, patches to
#    its token Secret, placement, compile cache opt-in and images must succeed, then it is deleted;
#  - one NodeCache is created for real: a change to a listed compile cache or capture request must be rejected, status
#    patches must be accepted or rejected by the rules on the agent's answers and image pulls, then it is deleted.
# The CRDs stay installed. The only objects written are those three. Dry runs use the default namespace and persist nothing.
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

# check_patch check object patch expect [subresource]: a merge patch of the object, or of its subresource, must be
# rejected with an error containing expect, or succeed when expect is empty.
check_patch() {
	local check=$1 obj=$2 patch=$3 expect=$4 sub=${5:-} out
	if out=$(kubectl patch -n "$ns" "$obj" ${sub:+--subresource="$sub"} --type=merge -p "$patch" 2>&1); then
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
nc=$here/valid/nodecache.yaml
kubectl delete --ignore-not-found --wait -f "$rev" -f "$nc" >/dev/null 2>&1 # left over from an interrupted run
kubectl delete -n "$ns" --ignore-not-found --wait -f "$mc" >/dev/null 2>&1
trap 'kubectl delete --ignore-not-found -f "$rev" -f "$nc" >/dev/null 2>&1; kubectl delete -n "$ns" --ignore-not-found -f "$mc" >/dev/null 2>&1' EXIT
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
	check_patch "live: opt out of the compile cache" "$obj" '{"spec":{"compileCache":"None"}}' ""
	check_patch "live: change the images" "$obj" '{"spec":{"images":["vllm/vllm-openai:v0.12.0@sha256:bb403c72b1e01fb3f613813447512c98c1646f9fd830599bf59c8522252c3730"]}}' ""
	if out=$(kubectl delete -n "$ns" "$obj" --wait 2>&1); then
		record PASS "live: delete ModelCache" "deleted"
	else
		record FAIL "live: delete ModelCache" "$(first_error_line "$out")"
	fi
else
	record FAIL "live: create ModelCache" "$(first_error_line "$obj")"
fi

# A compile cache entry and a capture request never change once listed: a new capture is a new entry. The agent's
# answers must say what their phase implies. Status is dropped on create, so only a status patch tests its rules.
entry='{"name":"cc-5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e","namespace":"team-a","serviceAccount":"default","revision":"hf-3f9a1c7d2e44b0a1","podKey":"sha256:2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae","manifestDigest":"sha256:fcde2b2edba56bf408601fb721fe9b5c338d10ee429ea04fae5511b68fbf8fb9","files":429,"bytes":14680064,"capturedFrom":{"pod":"qwen-7d9f8b6c5-x2k4p","at":"2026-12-20T10:00:00Z"}}'
request='{"podUID":"0b8a3f2e-6c1d-4e5f-9a7b-8c9d0e1f2a3b","namespace":"team-a","serviceAccount":"default","revision":"hf-3f9a1c7d2e44b0a1","podKey":"sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}'
captured='{"podUID":"0b8a3f2e-6c1d-4e5f-9a7b-8c9d0e1f2a3b","phase":"Done","newFiles":429,"name":"cc-6e1d2f8bac404b32d19f807b6c5e4d3f","manifestDigest":"sha256:7d865e959b2466918c9863afca942d0fb89d7c9ac0c99bafc3749504ded97730","files":429,"bytes":14680064}'
hit='{"podUID":"1c9b4a3f-7d2e-4f60-8b8c-9d0e1f2a3b4c","phase":"Done","seed":"cc-5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e"}'
refused='{"podUID":"2dac5b4a-8e3f-4071-9c9d-0e1f2a3b4c5d","phase":"Refused","message":"the volume holds a symlink"}'
present='{"ref":"docker.io/vllm/vllm-openai@sha256:195f32f8d7ece98877dc81832c1e500dea0b5b2759481f9098ae58ddbe1757a3","phase":"Present","pullSeconds":251}'
pulling='{"ref":"registry.example.com:5000/ml/inference/vllm-openai:v0.11.0-cu128@sha256:cba140bf2d767dbe5194cc3d4bd99bfbbf60062473bcc8e146809f305765b81f","phase":"Pulling"}'
failed='{"ref":"vllm/vllm-openai@sha256:5d28a90f4498a81461efbaf6f628a19d9778390bb5c81a393dd936181cc3d826","phase":"Failed","message":"not Present 15m0s after the reader was created"}'
if obj=$(kubectl create -f "$nc" -o name 2>&1); then
	record PASS "live: create NodeCache" "$obj"
	check_patch "live: change a compile cache entry" "$obj" "{\"spec\":{\"compileCaches\":[${entry/\"files\":429/\"files\":430}]}}" "a compile cache entry is immutable"
	check_patch "live: change a capture request" "$obj" "{\"spec\":{\"captures\":[${request/9f86d0/9f86d1}]}}" "a capture request is immutable"

	status="{\"status\":{\"gpu\":{\"models\":[\"NVIDIA A10G\",\"NVIDIA L4\"],\"driverMajor\":\"570\"},\"compileCaches\":[{\"name\":\"cc-5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e\",\"phase\":\"Ready\",\"bytes\":14680064}],\"captures\":[$captured,$hit,$refused],\"images\":[$present,$pulling,$failed]}}"
	if out=$(kubectl patch "$obj" --subresource=status --type=merge -p "$status" 2>&1) &&
		got=$(kubectl get "$obj" -o jsonpath='{.status.gpu.driverMajor} {.status.compileCaches[0].phase} {.status.captures[0].name} {.status.images[0].pullSeconds}') &&
		[ "$got" = "570 Ready cc-6e1d2f8bac404b32d19f807b6c5e4d3f 251" ]; then
		record PASS "live: patch status" "stored: $got"
	else
		record FAIL "live: patch status" "$(first_error_line "$out${got:+ got: $got}")"
	fi
	check_patch "live: unsorted GPU models" "$obj" '{"status":{"gpu":{"models":["NVIDIA L4","NVIDIA A10G"]}}}' "models must be sorted" status
	check_patch "live: driver major with a leading zero" "$obj" '{"status":{"gpu":{"driverMajor":"0570"}}}' "gpu.driverMajor in body should match" status
	check_patch "live: Missing compile cache with bytes" "$obj" '{"status":{"compileCaches":[{"name":"cc-5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e","phase":"Missing","bytes":1}]}}' "only a Ready compile cache has bytes" status
	check_patch "live: change a capture answer" "$obj" "{\"status\":{\"captures\":[${captured/\"newFiles\":429/\"newFiles\":428},$hit,$refused]}}" "a capture answer is immutable" status
	check_patch "live: Done answer without its tree" "$obj" '{"status":{"captures":[{"podUID":"3ebd6c5b-9f40-4182-ad0e-1f2a3b4c5d6e","phase":"Done","newFiles":3}]}}' "a Done answer for a pod that started empty names its tree" status
	check_patch "live: Refused answer without a message" "$obj" '{"status":{"captures":[{"podUID":"3ebd6c5b-9f40-4182-ad0e-1f2a3b4c5d6e","phase":"Refused"}]}}' "a Refused or Failed answer has a message" status
	check_patch "live: Pulling image with pullSeconds" "$obj" "{\"status\":{\"images\":[${pulling/\"Pulling\"/\"Pulling\",\"pullSeconds\":3}]}}" "only a Present image has pullSeconds" status
	check_patch "live: Failed image without a message" "$obj" "{\"status\":{\"images\":[${failed/,\"message\":*\"/}]}}" "a Failed image has a message" status
	check_patch "live: image pull with a tag only" "$obj" '{"status":{"images":[{"ref":"vllm/vllm-openai:v0.11.0","phase":"Pulling"}]}}' "an image must be pinned by digest" status
	check_patch "live: remove a compile cache entry" "$obj" '{"spec":{"compileCaches":null}}' ""
	if out=$(kubectl delete "$obj" --wait 2>&1); then
		record PASS "live: delete NodeCache" "deleted"
	else
		record FAIL "live: delete NodeCache" "$(first_error_line "$out")"
	fi
else
	record FAIL "live: create NodeCache" "$(first_error_line "$obj")"
fi

printf '\n%-6s %-46s %s\n' RESULT CHECK DETAIL
for r in "${rows[@]}"; do
	IFS='|' read -r result check detail <<<"$r"
	printf '%-6s %-46s %s\n' "$result" "$check" "$detail"
done
printf '\n%d checks, %d failed\n' "${#rows[@]}" "$fails"
[ "$fails" -eq 0 ]
