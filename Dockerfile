# The manager binary is cross-compiled on the host (make image-build) and only
# packaged here. Building inside the image would need the sibling VM API
# checkout in the build context until its modules are published.
FROM gcr.io/distroless/static:nonroot
ARG TARGETARCH
COPY bin/manager-linux-${TARGETARCH} /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
