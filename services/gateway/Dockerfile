# ==============================================================================
# AgentFinOps Gateway Go Service Dockerfile
# Multi-stage build for minimal image size and maximum security
# ==============================================================================

# Stage 1: Build binary
# Go 1.21 is long out of support; 1.27 builds the `go 1.21` module unchanged.
FROM golang:1.27-alpine AS builder

WORKDIR /build

# Install build dependencies
RUN apk add --no-cache git ca-certificates tzdata

# Cache go modules or use vendor
ENV GONOSUMDB=github.com/open-agentpay/*

# Copy entire source code (including vendor if present)
COPY . .

# If vendor directory exists, use vendored dependencies; otherwise download modules (stripping local replace if needed)
RUN if [ -d "vendor" ]; then \
        echo "Using vendored dependencies..."; \
    else \
        sed -i '/replace github.com\/open-agentpay\/agent-core-sdk\/gateway =>/d' go.mod && \
        go mod download; \
    fi

# Build static executable
ARG VERSION=0.3.0
ARG COMMIT=docker
ARG BUILD_DATE
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags "-s -w \
      -X 'github.com/open-agentpay/agent-core-sdk/gateway/server.Version=${VERSION}' \
      -X 'github.com/open-agentpay/agent-core-sdk/gateway/server.GitCommit=${COMMIT}' \
      -X 'github.com/open-agentpay/agent-core-sdk/gateway/server.BuildDate=${BUILD_DATE}'" \
    -o /build/bin/gateway ./cmd/gateway

# Loopback-only healthcheck (the runtime image has no wget / shell)
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" \
    -o /build/bin/healthcheck ./cmd/healthcheck

# Minimal root filesystem for the scratch runtime image
RUN mkdir -p /rootfs/etc/ssl/certs /rootfs/usr/share /rootfs/etc/agentfinops /rootfs/tmp /rootfs/app \
    && chmod 1777 /rootfs/tmp \
    && cp /etc/ssl/certs/ca-certificates.crt /rootfs/etc/ssl/certs/ \
    && cp -r /usr/share/zoneinfo /rootfs/usr/share/zoneinfo \
    && echo 'agentfinops:x:65532:65532:agentfinops:/nonexistent:/sbin/nologin' > /rootfs/etc/passwd \
    && echo 'agentfinops:x:65532:' > /rootfs/etc/group \
    && cp /build/bin/gateway /build/bin/healthcheck /rootfs/app/ \
    && cp /build/configs/gateway.example.yaml /rootfs/etc/agentfinops/gateway.yaml

# Stage 2: Runtime image
# FROM scratch: the image contains only the static gateway binary, the
# healthcheck, CA certificates, tzdata and the default config. No shell,
# busybox, wget, apk or libc - an RCE in the gateway has no tools to download
# or run a second stage. All files are owned by root and read-only for the
# runtime user (uid 65532).
# Debugging: attach a throwaway toolbox, e.g.
#   docker run --rm -it --pid container:agentfinops-gateway \
#     --network container:agentfinops-gateway alpine sh
FROM scratch AS runtime

COPY --from=builder /rootfs/ /

WORKDIR /app
USER 65532:65532

EXPOSE 8000

HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
    CMD ["/app/healthcheck", "8000", "/healthz"]

ENTRYPOINT ["/app/gateway"]
CMD ["-config", "/etc/agentfinops/gateway.yaml"]
