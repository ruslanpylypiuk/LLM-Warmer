# The e2e's stand-in for vLLM: "vllm" in its name makes the webhook take it for the engine, and engine.sh writes compile
# cache files before its readiness probe passes. hack/e2e/engine/load.sh builds it and loads it into kind by digest.
FROM busybox:1.37@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
COPY engine.sh /engine.sh
USER 65532:65532
ENTRYPOINT ["/engine.sh"]
