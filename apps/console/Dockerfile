# ==============================================================================
# AgentFinOps Console Frontend Dockerfile (Vue 3 + Vite + Element Plus)
# Multi-stage build with Nginx for static file hosting and reverse proxying
#
# Hardened after the 2026-12-09 incident: the runtime image keeps nginx but has
# no shell, busybox (sh/wget/nc/...), curl, openssl CLI or apk.
# Debugging: attach a throwaway toolbox, e.g.
#   docker run --rm -it --pid container:agentfinops-console \
#     --network container:agentfinops-console alpine sh
# ==============================================================================

# Stage 1: Build static assets
FROM node:22-alpine AS builder

WORKDIR /app

# Cache package dependencies
ARG NPM_REGISTRY=https://registry.npmmirror.com
ENV NPM_CONFIG_REGISTRY=$NPM_REGISTRY

COPY package.json package-lock.json* ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --prefer-offline --no-audit

# Copy source code and build production bundle
COPY . .
RUN npm run build

# Stage 2: Loopback-only healthcheck binary (replaces wget)
FROM golang:1.27-alpine AS healthcheck
WORKDIR /src
COPY healthcheck/main.go .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /healthcheck main.go

# Stage 3: Production Nginx runtime
# nginx 1.25 is end-of-life; 1.30 is the current stable branch.
FROM nginx:1.30-alpine AS runtime

# Remove default nginx welcome page
RUN rm -rf /usr/share/nginx/html/*

# Copy built assets from builder stage
COPY --from=builder /app/dist /usr/share/nginx/html

# Copy custom Nginx configuration
COPY nginx.conf /etc/nginx/conf.d/default.conf

COPY --from=healthcheck /healthcheck /usr/local/bin/healthcheck

# Drop the shell-script entrypoint (and its /docker-entrypoint.d hooks: the
# IPv6 listen tweak, envsubst templates, worker auto-tune - none are used by
# nginx.conf above), download tools and the package manager.
RUN rm -rf /docker-entrypoint.sh /docker-entrypoint.d \
    && (apk del --no-cache curl >/dev/null 2>&1 || true) \
    && rm -f /usr/bin/curl /usr/bin/openssl /usr/bin/ssl_client /usr/bin/scanelf \
    && rm -rf /sbin/apk /etc/apk /lib/apk /usr/share/apk /var/cache/apk

# Remove busybox and every applet symlink (sh, wget, nc, vi, ...).
# Commands are called via the full /bin/busybox path because the applet links
# disappear while the loop runs. MUST stay the last RUN instruction.
RUN ["/bin/busybox", "sh", "-c", "for f in /bin/* /sbin/* /usr/bin/* /usr/sbin/*; do case \"$(/bin/busybox readlink \"$f\")\" in */busybox) /bin/busybox rm -f \"$f\";; esac; done; /bin/busybox rm -f /bin/busybox"]

EXPOSE 80

HEALTHCHECK --interval=15s --timeout=3s --retries=3 \
    CMD ["/usr/local/bin/healthcheck", "80", "/"]

ENTRYPOINT []
CMD ["nginx", "-g", "daemon off;"]
