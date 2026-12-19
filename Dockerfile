# syntax=docker/dockerfile:1
#
# TelegramDrive container image. Built only in CI (.github/workflows/docker.yml)
# and published to GHCR; deployment hosts pull it (see deploy/README.md).
#
# Build args:
#   VERSION  version string baked into the binary (main.version)
#   GO_TAGS  extra Go build tags (e.g. if web UI embedding is gated by a tag)
#
# Web UI: when web/package.json exists, the `web` stage builds the SPA and its
# output is placed at web/dist in the Go source tree before `go build`, so a
# `//go:embed` directive in the web package picks it up. Without web/ the stage
# produces an empty web/dist and the Go build is unaffected.
#
# Both build stages run on the build machine's platform ($BUILDPLATFORM) and
# Go cross-compiles for $TARGETPLATFORM, so multi-arch images need no QEMU.

ARG GO_VERSION=1.27.4
ARG NODE_VERSION=22

# --- web UI (optional) --------------------------------------------------------
FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-alpine AS web
WORKDIR /src/web
# Wildcard sources may match nothing (BuildKit), which keeps this stage valid
# in checkouts without web/.
COPY web*/package.json web*/package-lock.json* ./
RUN if [ -f package.json ]; then npm ci --no-audit --no-fund; fi
COPY web* ./
RUN if [ -f package.json ]; then npm run build; fi && mkdir -p dist

# --- Go binary ----------------------------------------------------------------
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party/sevenzip/go.mod ./third_party/sevenzip/
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
ARG VERSION=dev
ARG GO_TAGS=""
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -tags "${GO_TAGS}" \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/telegramdrive ./cmd/telegramdrive \
 && mkdir -p /out/data

# --- runtime ------------------------------------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/telegramdrive /telegramdrive
COPY --from=build --chown=65532:65532 /out/data /data
WORKDIR /data
ENV TELEGRAMDRIVE_HTTP_ADDRESS=0.0.0.0:8080 \
    TELEGRAMDRIVE_DATA_DIR=/data
USER 65532:65532
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD ["/telegramdrive", "healthcheck"]
ENTRYPOINT ["/telegramdrive"]
CMD ["serve"]
