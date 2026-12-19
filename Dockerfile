# Runtime image for the sorana daemon. It packages the Linux binaries that
# scripts/dist.sh stages in build/ and runs no build steps itself, so every
# platform builds without emulation, one platform at a time:
#
#   scripts/dist.sh
#   docker build --platform linux/arm64 -t sorana .
#
# distroless/cc provides the glibc that the purego-loaded ONNX Runtime needs.
# ONNX Runtime and models are not baked in; they are fetched at run time
# into a cache volume.
FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd

ARG TARGETOS
ARG TARGETARCH

COPY build/${TARGETOS}_${TARGETARCH}/sorana /usr/local/bin/sorana
COPY build/${TARGETOS}_${TARGETARCH}/LICENSE build/${TARGETOS}_${TARGETARCH}/THIRD_PARTY_LICENSES /usr/share/doc/sorana/

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/sorana"]
CMD ["serve"]
