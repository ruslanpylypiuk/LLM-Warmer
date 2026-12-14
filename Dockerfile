# Binaries are cross-compiled on the host (make linux); the image only packages one of them.
FROM gcr.io/distroless/static-debian12:nonroot
ARG BIN
COPY bin/linux-amd64/${BIN} /modelwarm
ENTRYPOINT ["/modelwarm"]
