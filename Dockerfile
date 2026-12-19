# Binaries are cross-compiled on the host (make linux); the image only packages one of them, for the platform built.
FROM gcr.io/distroless/static-debian12:nonroot
ARG BIN
ARG TARGETARCH
COPY bin/linux-${TARGETARCH}/${BIN} /modelwarm
ENTRYPOINT ["/modelwarm"]
