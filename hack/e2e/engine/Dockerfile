# The e2e's stand-in for vLLM: "vllm" in its name makes the webhook take it for the engine, and engine.sh writes compile
# cache files before its readiness probe passes. hack/e2e/engine/load.sh builds it and loads it into kind by digest.
FROM busybox:1.38@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5
COPY engine.sh /engine.sh
USER 65532:65532
ENTRYPOINT ["/engine.sh"]
