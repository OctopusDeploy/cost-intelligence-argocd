# Build stage. The bundle is the same on every platform, so it is built once, on the build
# machine's own platform, rather than under emulation for each target.
FROM --platform=$BUILDPLATFORM node:22-alpine AS builder

WORKDIR /build

# Copy package files
COPY package*.json ./

# Install dependencies
RUN npm ci

# Copy source
COPY . .

# Build plugin
RUN npm run build

# Simple HTTP server for serving static files. It is plain JavaScript, so it is also installed on
# the build platform and copied into the runtime image.
FROM --platform=$BUILDPLATFORM node:22-alpine AS server

RUN npm install -g --prefix /opt/http-server http-server@14.1.1

# Runtime stage - serve plugin from static server
FROM node:22-alpine

# Pick up the base image's security fixes that its tag has not been rebuilt with yet, and drop
# npm, corepack and yarn: the runtime only runs node and http-server, and their bundled packages
# (tar, cross-spawn, picomatch, brace-expansion, ...) are what scanners flag.
RUN apk upgrade --no-cache zlib libcrypto3 libssl3 busybox busybox-binsh ssl_client \
    && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack \
       /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack \
       /opt/yarn-* /usr/local/bin/yarn /usr/local/bin/yarnpkg

WORKDIR /app

COPY --from=server /opt/http-server /opt/http-server
ENV PATH="/opt/http-server/bin:${PATH}"

# Copy built plugin from builder
COPY --from=builder /build/dist ./dist

# The node user's numeric id, so Kubernetes can verify runAsNonRoot.
USER 1000

EXPOSE 3000

# Serve the built plugin. Only argocd-server's init container fetches it, by its path, so no
# directory listing and no CORS headers.
CMD ["http-server", "dist", "-p", "3000", "-d", "false"]
