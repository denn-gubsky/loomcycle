# loomcycle — distroless multi-stage build.
#
# Layout matches `make build-all`:
#   1. Build the React SPA so internal/webui/dist/ is populated for
#      //go:embed (without this, the embedded UI is just .gitkeep).
#   2. Build the pure-Go binary (CGO_ENABLED=0 — single static binary,
#      same as the goreleaser archives).
#   3. Copy the binary into distroless/static:nonroot. ~6 MB total
#      image (~2 MB base + ~4 MB binary). No shell, no package
#      manager, no init system — minimal attack surface.
#
# Build:
#   docker build -t loomcycle:dev .
#
# Run with the config auto-discovery from v0.11.1:
#   docker run --rm -v ~/.config/loomcycle:/home/nonroot/.config/loomcycle \
#     -p 8787:8787 \
#     -e LOOMCYCLE_LISTEN_ADDR=0.0.0.0:8787 \
#     -e LOOMCYCLE_AUTH_TOKEN=... \
#     -e ANTHROPIC_API_KEY=... \
#     loomcycle:dev
#
# LOOMCYCLE_AUTH_TOKEN is required here: with no auth configured the server
# refuses to listen on 0.0.0.0 (open mode), unless LOOMCYCLE_ALLOW_OPEN_MODE=1.
#
# First-run flow (write the default config into the mount):
#   docker run --rm -v ~/.config/loomcycle:/home/nonroot/.config/loomcycle \
#     loomcycle:dev init --no-interactive
#
# This file is the source of truth for both `docker build` from a
# checkout AND goreleaser's `dockers:` stage in .goreleaser.yaml —
# goreleaser uses a different (binary-prebuilt) flow per the comment
# in that file, but both produce identical runtime images.

# ---- Stage 1: build the web UI ----------------------------------------------
# The same installs as `make build-ui`: web/ compiles @loomcycle/library,
# explorer, memory-view, def-fields, universe, code-editor and i18n from SOURCE (Vite and tsconfig aliases
# into ../packages/*), so each of those needs its own node_modules before the
# web build, or it cannot resolve their react, js-yaml and client imports. The
# lockfiles go in first so the npm ci layer is cached until one changes.
FROM node:26-alpine@sha256:c6ad9e9c1d80f6eb607c26b4b0a132ff7a2344fad1c78ea3baa2a7d4c8de6d94 AS web-builder
WORKDIR /src
COPY packages/library/package.json packages/library/package-lock.json packages/library/
COPY packages/explorer/package.json packages/explorer/package-lock.json packages/explorer/
COPY packages/memory-view/package.json packages/memory-view/package-lock.json packages/memory-view/
COPY packages/def-fields/package.json packages/def-fields/package-lock.json packages/def-fields/
COPY packages/universe/package.json packages/universe/package-lock.json packages/universe/
COPY packages/code-editor/package.json packages/code-editor/package-lock.json packages/code-editor/
COPY packages/i18n/package.json packages/i18n/package-lock.json packages/i18n/
COPY web/package.json web/package-lock.json web/
RUN set -e; for d in packages/library packages/explorer packages/memory-view packages/def-fields packages/universe packages/code-editor packages/i18n web; do \
      (cd "$d" && npm ci --silent); \
    done
COPY packages/library/ packages/library/
COPY packages/explorer/ packages/explorer/
COPY packages/memory-view/ packages/memory-view/
COPY packages/def-fields/ packages/def-fields/
COPY packages/universe/ packages/universe/
COPY packages/code-editor/ packages/code-editor/
COPY packages/i18n/ packages/i18n/
COPY web/ web/
# Vite writes to ../internal/webui/dist, i.e. /src/internal/webui/dist.
RUN cd web && npm run build

# ---- Stage 2: build the Go binary -------------------------------------------
FROM golang:1.26-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS go-builder
WORKDIR /src
# No `COPY go.mod go.sum` + `go mod download` layer: the root go.mod replaces
# in-tree modules with their directories (./internal/errkind, ...), and Go
# reads each one's go.mod before it downloads anything, so that layer would
# need every nested go.mod copied in by name. The cache mounts on the build
# below keep the module and build caches across builds instead, with no list.
# Bring in the freshly-built web/dist via the symlink the embed walks.
COPY . .
COPY --from=web-builder /src/internal/webui/dist/ ./internal/webui/dist/
# Pull the build-version stamp from a VCS-stamped build (same flags as
# goreleaser when building from a tag).
ARG BUILD_VERSION=docker
ARG BUILD_COMMIT=docker
ARG BUILD_TIME=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags "-s -w \
      -X main.buildVersion=${BUILD_VERSION} \
      -X main.buildCommit=${BUILD_COMMIT} \
      -X main.buildTime=${BUILD_TIME}" \
    -o /out/loomcycle ./cmd/loomcycle

# ---- Stage 3: runtime image -------------------------------------------------
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
WORKDIR /
COPY --from=go-builder /out/loomcycle /usr/local/bin/loomcycle
COPY LICENSE NOTICE /usr/share/doc/loomcycle/
# Distroless runs as user "nonroot" (uid 65532) by default — operator
# mounts should match that uid for write access to the config dir. A config
# that `import claude-code` / `mcp-registry` wrote on the host is 0600 (it can
# hold an MCP server's literal token): chmod it 0644 or run with --user set to
# the host uid (docs/DOCKER_HUB_OVERVIEW.md, "Volume mounts").
USER nonroot
# Data dir: the binary's default is ./data under the working directory, which
# is not the documented data mount (and under / is not creatable by uid 65532).
# The WORKDIR line creates the directory owned by the USER above (BuildKit;
# distroless has no shell for a mkdir), so a named volume mounted on it starts
# out writable: a path the image lacks is mounted root-owned.
ENV LOOMCYCLE_DATA_DIR=/home/nonroot/.local/share/loomcycle
WORKDIR /home/nonroot/.local/share/loomcycle
WORKDIR /
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/loomcycle"]
