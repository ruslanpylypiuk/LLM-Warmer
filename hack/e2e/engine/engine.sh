#!/bin/sh
# Compiles as vLLM would, by writing files into the two subtrees the agent captures, unless the pod's volume started
# from a tree that holds them. Then it passes its readiness probe, which tests /tmp/ready. With HOLD set it first waits
# for /tmp/go, so a test can act between the start and the probe.
set -eu
graph=$VLLM_CACHE_ROOT/torch_compile_cache/h/rank_0_0
if [ -s "$TRITON_CACHE_DIR/K/k.cubin" ]; then
	echo "started from a tree"
else
	mkdir -p "$graph" "$TRITON_CACHE_DIR/K"
	echo graph >"$graph/g.py"
	echo kernel >"$TRITON_CACHE_DIR/K/k.cubin"
	echo "compiled"
fi
if [ -n "${HOLD:-}" ]; then
	until [ -e /tmp/go ]; do sleep 1; done
fi
touch /tmp/ready
exec sleep 3600
