# syntax=docker/dockerfile:1

# kbo image: one static binary (the manager, the storage gateway, the
# agents and the storage tool) on a distroless nonroot base. The build
# stage runs on the build host ($BUILDPLATFORM) and cross-compiles for
# $TARGETOS/$TARGETARCH, so a multi-arch build needs no emulation:
#
#   docker buildx build --platform linux/amd64,linux/arm64 \
#     --build-arg VERSION=0.1.0 --build-arg COMMIT="$(git rev-parse --short HEAD)" \
#     --build-arg DATE="$(git log -1 --format=%cI)" -t ghcr.io/shavell/kbo:0.1.0 .
#
# `make image` does the same for the local platform.

# 1. Build. Base images are pinned by the digest of their multi-arch index
# (tag kept for readability); Dependabot's docker ecosystem bumps tag and
# digest together, so every build of a commit uses the same bytes.
# CGO stays off: SQLite is the pure-Go modernc driver.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w \
        -X github.com/Shavell/kbo/internal/version.Version=$VERSION \
        -X github.com/Shavell/kbo/internal/version.Commit=$COMMIT \
        -X github.com/Shavell/kbo/internal/version.Date=$DATE" \
      -o /out/kbo ./cmd/kbo

# 2. Runtime: static binary only; no shell, no package manager.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
LABEL org.opencontainers.image.title="kbo - Kubernetes Backup Operator" \
      org.opencontainers.image.description="Kubernetes backup suite: datastore snapshots, cleaned manifests and volume data to S3-compatible storage, NFS or a volume" \
      org.opencontainers.image.source="https://github.com/Shavell/kbo" \
      org.opencontainers.image.url="https://github.com/Shavell/kbo" \
      org.opencontainers.image.documentation="https://github.com/Shavell/kbo/tree/main/docs" \
      org.opencontainers.image.licenses="GPL-3.0-only" \
      org.opencontainers.image.version="$VERSION" \
      org.opencontainers.image.revision="$COMMIT" \
      org.opencontainers.image.created="$DATE"
COPY --from=build /out/kbo /kbo
# GPL-3.0 §4: the image carries the license text.
COPY LICENSE /LICENSE
USER 65532:65532
ENTRYPOINT ["/kbo"]
