# rd450x-console — KVM web app container.
#
# Multi-stage: cross-compile the static binary on the build platform,
# stage a static busybox on the target platform, then assemble a
# scratch image containing only the binary, busybox (as /bin/sh), and
# the entrypoint script. Builds for linux/amd64 and linux/arm64 with
# buildx. See docs/docker.md for usage and the environment-variable
# reference.

FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath \
        -ldflags="-s -w" -o /out/rd450x-console ./cmd/rd450x-console

# Runtime rootfs, staged on the target platform so busybox matches it:
# scratch has no shell to create the /bin/sh symlink in the final stage.
FROM alpine:3.21 AS rootfs
RUN apk add --no-cache busybox-static \
 && mkdir -p /rootfs/bin \
 && cp /bin/busybox.static /rootfs/bin/busybox \
 && ln -s busybox /rootfs/bin/sh

FROM scratch
COPY --from=build /out/rd450x-console /rd450x-console
COPY --from=rootfs /rootfs/ /
COPY --chmod=755 docker/entrypoint.sh /entrypoint.sh

# Where this image's source lives. Defaults to the fork's repository;
# the GHCR workflow overrides it with the publishing repository (the
# same value when publishing from the fork) so the package links to
# that repo.
ARG IMAGE_SOURCE=https://github.com/darchons/megarac-spx-console
LABEL org.opencontainers.image.title="rd450x-console" \
      org.opencontainers.image.description="Standalone KVM-over-IP web console for AMI MegaRAC BMCs (embedded noVNC), with single-port tunnel and IVTP power control support" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.source=$IMAGE_SOURCE

# Sensible container defaults; both are ordinary environment variables
# as far as the entrypoint is concerned and can be overridden per-run.
ENV KVM_LISTEN=0.0.0.0:6080 \
    KVM_NO_BROWSER=1

EXPOSE 6080
USER 65534:65534
ENTRYPOINT ["/bin/sh", "/entrypoint.sh"]
