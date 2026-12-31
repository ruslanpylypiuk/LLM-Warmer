#!/bin/sh
# Compiles as vLLM would, by writing files into the subtrees the agent captures, unless the pod's volume started
# from a tree that holds them. Then it passes its readiness probe, which tests /tmp/ready. With HOLD set it first waits
# for /tmp/go, so a test can act between the start and the probe.
set -eu
graph=$VLLM_CACHE_ROOT/torch_compile_cache/h/rank_0_0
# As vLLM does, inspects the model's class only when the volume does not hold the answer. A pod that started from a
# tree says so, and run.sh compares the whole log.
info=$VLLM_CACHE_ROOT/modelinfos/m.json
if [ ! -s "$info" ]; then
	mkdir -p "$VLLM_CACHE_ROOT/modelinfos"
	echo '{}' >"$info"
	[ ! -s "$TRITON_CACHE_DIR/K/k.cubin" ] || echo "inspected the model class again"
fi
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
