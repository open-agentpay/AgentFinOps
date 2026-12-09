# ==============================================================================
# AgentFinOps Marketplace Web Dockerfile (Next.js 15 App Router + React 19)
# Multi-stage build with Next.js Standalone output for minimal production image
# ==============================================================================

# Stage 1: Install dependencies
FROM node:22-alpine AS deps
RUN apk add --no-cache libc6-compat
WORKDIR /app

# Cache package dependencies
ARG NPM_REGISTRY=https://registry.npmmirror.com
ENV NPM_CONFIG_REGISTRY=$NPM_REGISTRY

COPY package.json package-lock.json* ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --prefer-offline --no-audit

# Stage 2: Build Next.js application
FROM node:22-alpine AS builder
WORKDIR /app

COPY --from=deps /app/node_modules ./node_modules
COPY . .

# Ensure public directory exists
RUN mkdir -p /app/public

ENV NEXT_TELEMETRY_DISABLED=1
ENV NODE_ENV=production

ARG NEXT_PUBLIC_SITE_URL=https://aipmedia.cn
ARG NEXT_PUBLIC_GATEWAY_URL=https://gate.aipmedia.cn
ARG NEXT_PUBLIC_CONSOLE_URL=https://console.aipmedia.cn
ARG NEXT_PUBLIC_DOCS_URL=/docs/

ENV NEXT_PUBLIC_SITE_URL=$NEXT_PUBLIC_SITE_URL
ENV NEXT_PUBLIC_GATEWAY_URL=$NEXT_PUBLIC_GATEWAY_URL
ENV NEXT_PUBLIC_CONSOLE_URL=$NEXT_PUBLIC_CONSOLE_URL
ENV NEXT_PUBLIC_DOCS_URL=$NEXT_PUBLIC_DOCS_URL

RUN npm run build

# Stage 3: Production runner
# Hardened after the 2026-12-09 React2Shell incident: the final image contains
# only the node binary and the app. No shell, busybox (wget/nc/sh), apk, npm or
# yarn, so an RCE in the app has no tools to download or run a second stage.
# Debugging: `docker exec` into a shell no longer works; attach a throwaway
# toolbox instead, e.g.
#   docker run --rm -it --pid container:agentfinops-marketplace \
#     --network container:agentfinops-marketplace alpine sh
FROM node:22-alpine AS runner
WORKDIR /app

ENV NODE_ENV=production
ENV NEXT_TELEMETRY_DISABLED=1
ENV PORT=3000
ENV HOSTNAME="0.0.0.0"

# Create non-root user for security
RUN addgroup --system --gid 1001 nodejs && \
    adduser --system --uid 1001 nextjs

# Copy standalone build output and static assets.
# Owned by root on purpose: the runtime user can read but not modify the code.
COPY --from=builder /app/public ./public
COPY --from=builder /app/.next/standalone ./
COPY --from=builder /app/.next/static ./.next/static
COPY healthcheck.cjs ./healthcheck.cjs

# Only writable path the app needs (also mounted as tmpfs in compose).
# Then remove package managers and the official image's shell entrypoint.
RUN mkdir -p /app/.next/cache && chown nextjs:nodejs /app/.next/cache && \
    rm -rf /usr/local/lib/node_modules /opt/yarn-* \
           /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack \
           /usr/local/bin/yarn /usr/local/bin/yarnpkg \
           /usr/local/bin/docker-entrypoint.sh \
           /sbin/apk /etc/apk /lib/apk /usr/share/apk /var/cache/apk && \
    rm -f /usr/bin/ssl_client /usr/bin/scanelf

# Remove busybox and every applet symlink (sh, wget, nc, vi, ...).
# Exec form + node, because after this step there is no shell left.
# MUST stay the last RUN instruction.
RUN ["node", "-e", "const fs=require('fs');for(const d of ['/bin','/sbin','/usr/bin','/usr/sbin']){for(const f of fs.readdirSync(d)){const p=d+'/'+f;try{if(fs.lstatSync(p).isSymbolicLink()&&fs.readlinkSync(p).endsWith('busybox'))fs.unlinkSync(p)}catch(e){}}}fs.unlinkSync('/bin/busybox');"]

USER nextjs

EXPOSE 3000

HEALTHCHECK --interval=15s --timeout=3s --retries=3 \
    CMD ["node", "/app/healthcheck.cjs"]

# The base image's ENTRYPOINT is a shell script; it no longer exists.
ENTRYPOINT []
CMD ["node", "server.js"]
