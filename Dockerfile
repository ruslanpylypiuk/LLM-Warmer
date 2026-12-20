# Binaries are cross-compiled on the host (make linux); the image only packages one of them, for the platform built.
# BIN, controller or agent, also names the stage the image starts from. Base images are pinned by digest, and
# Dependabot (.github/dependabot.yml) moves the digests.
ARG BIN

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS controller

# The agent makes each pod's compile cache volume with mke2fs (decision 0003), which bookworm-slim holds. Nothing runs
# while the image builds, so a release builds arm64 without emulation. The slim image has no CA certificates, and the
# agent fetches over HTTPS, so it takes the controller stage's.
FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c AS agent
COPY --from=controller /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532

FROM ${BIN}
ARG BIN
ARG TARGETARCH
COPY bin/linux-${TARGETARCH}/${BIN} /modelwarm
ENTRYPOINT ["/modelwarm"]
