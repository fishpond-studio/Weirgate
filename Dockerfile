# Weirgate — multi-stage build:
#   1. web-builder: compile the React panel (Vite)
#   2. builder:     embed the panel into the Go binary (migrations are already
#                   embedded via migrations/embed.go — nothing extra to ship)
#   3. runtime:     distroless static, nonroot
#
# Both build stages run on the native platform (--platform=$BUILDPLATFORM) and
# cross-compile via TARGETOS/TARGETARCH, so `docker buildx build
# --platform linux/amd64` on an arm64 Mac stays fast (no QEMU for npm/tsc/go).

FROM --platform=$BUILDPLATFORM node:20-alpine AS web-builder
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine AS builder
# Pinned to the CI patch level (govulncheck stdlib fixes); go.mod requires >= 1.26.10.
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /build
# protocol/ is a separate module wired in through a replace directive; its
# go.mod must exist before `go mod download` resolves the build list.
COPY go.mod go.sum ./
COPY protocol/go.mod protocol/go.sum ./protocol/
RUN go mod download
COPY . .
# Replace the placeholder assets (only .gitkeep in git) with the real panel build.
COPY --from=web-builder /web/dist/ ./internal/webdist/assets/
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/weirgate ./cmd/weirgate
# Default data dir for usage fallback files, owned by distroless nonroot (65532).
# Only effective when nothing is mounted over it: under the compose bind mount
# (deploy/docker-compose.yml) the HOST directory's ownership wins and must be
# chown'd to 65532 once — see the deployment section of README.md.
RUN mkdir -p /var/lib/weirgate && chown 65532:65532 /var/lib/weirgate

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/weirgate /weirgate
COPY --from=builder --chown=nonroot:nonroot /var/lib/weirgate /var/lib/weirgate
USER nonroot:nonroot
EXPOSE 8080
# Container healthcheck (distroless has no shell/curl): /weirgate -health-check
ENTRYPOINT ["/weirgate"]
