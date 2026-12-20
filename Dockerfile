# Binaries are cross-compiled on the host (make linux); the image only packages one of them, for the platform built.
# BIN, controller or agent, also names the stage the image starts from.
ARG BIN

FROM gcr.io/distroless/static-debian12:nonroot AS controller

# The agent makes each pod's compile cache volume with mke2fs (decision 0003), which bookworm-slim holds. Nothing runs
# while the image builds, so a release builds arm64 without emulation. The slim image has no CA certificates, and the
# agent fetches over HTTPS, so it takes distroless's.
FROM debian:bookworm-slim AS agent
COPY --from=gcr.io/distroless/static-debian12:nonroot /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532

FROM ${BIN}
ARG BIN
ARG TARGETARCH
COPY bin/linux-${TARGETARCH}/${BIN} /modelwarm
ENTRYPOINT ["/modelwarm"]
