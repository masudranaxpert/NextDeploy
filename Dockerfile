# Multi-stage build for NextDeploy Panel
FROM golang:1.24-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
WORKDIR /src

# Download dependencies
COPY go.mod go.sum ./
RUN go mod download

# Copy source code and embedded web assets
COPY . .

# Compile static Go binary natively with target architecture (bypasses slow QEMU emulation)
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /panel .

# The AI assistant (omp engine, ~250 MB) is not part of the image. It is an optional plugin:
# Settings → AI assistant or `nd ai enable` downloads the pinned release into
# /data/plugins/omp (see internal/agent/plugin.go). libstdc++ stays for its native modules.

# Runtime container
FROM docker:27-cli
RUN apk add --no-cache rclone ca-certificates util-linux bash libstdc++ openssh-client python3 curl jq git
COPY --from=build /panel /usr/local/bin/panel

ENV DATA_DIR=/data
ENV WORKSPACES_ROOT=/data/workspaces
ENV DOCKER_API_VERSION=1.44
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/panel"]
