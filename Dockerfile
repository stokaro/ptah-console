# syntax=docker/dockerfile:1.29@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

# The console's image: the binary already built for the target platform,
# with the web app in it, on distroless as a non-root user. The build context
# holds this file and the console and connector binaries for each platform.
# GoReleaser makes that context for a release, and `make image` for one platform.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETPLATFORM
ARG VERSION=dev
ARG REVISION=unknown
ARG SOURCE=https://github.com/stokaro/ptah-console
LABEL org.opencontainers.image.title="Ptah Console" \
      org.opencontainers.image.description="Web console for Ptah Operator" \
      org.opencontainers.image.version="$VERSION" \
      org.opencontainers.image.revision="$REVISION" \
      org.opencontainers.image.source="$SOURCE" \
      org.opencontainers.image.licenses="MIT"
# The mode is set here rather than taken from the context, which carries the
# umask of whoever built the binary: a binary only its owner may run is one
# the non-root user cannot start.
COPY --chmod=0555 $TARGETPLATFORM/ptah-console /ptah-console
COPY --chmod=0555 $TARGETPLATFORM/ptah-console-connector /ptah-console-connector
USER 65532:65532
ENTRYPOINT ["/ptah-console"]
