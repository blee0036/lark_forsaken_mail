# ---- Build stage ----
# Pinned toolchain for reproducible builds (Requirement 14.1). go.mod's `go`
# line is only the minimum the dependencies need; the image (like CI) builds
# with the newest patched release.
FROM golang:1.27.5 AS builder
WORKDIR /build

# Cache module downloads: copy manifests first, download, then copy sources.
# This layer is only invalidated when go.mod/go.sum change.
COPY go.mod go.sum ./
RUN go mod download

# Copy the module source. The read-only reference project tg_forsaken_mail_go/
# (which carries its own go.mod), .git, and *.md are excluded via .dockerignore,
# so only this module is present and built.
COPY . .

# Pure-Go build (no cgo): modernc.org/sqlite is CGO-free, so CGO_ENABLED=0
# yields a fully static binary that runs on any minimal base image.
# Output name "bot" must match the runtime COPY and CMD below.
RUN CGO_ENABLED=0 go build -o bot ./cmd/bot

# ---- Runtime stage ----
# Minimal base. CA certificates are required for outbound HTTPS/WSS to Lark
# (Requirements 14.1, 14.4); no inbound TLS/callback is served. su-exec lets the
# entrypoint drop root. The bot runs as the unprivileged user "app"
# (UID/GID 10001), never as root.
FROM alpine:3.25
RUN apk add --no-cache ca-certificates su-exec \
 && addgroup -S -g 10001 app \
 && adduser -S -D -H -u 10001 -G app -s /sbin/nologin app
WORKDIR /app

# The statically linked binary from the build stage.
COPY --from=builder /build/bot .

# Ship the sample config at the exact path the default CMD reads, so the image
# runs out of the box; a bind-mount can override it (Requirement 14.2). A mounted
# config must be readable by UID 10001.
COPY --from=builder /build/config-simple.json /app/config.json

# The entrypoint hands the data directory to "app" and drops root (see the
# script). CRs are stripped in case the build context was checked out on Windows
# with CRLF line endings. setcap lets the unprivileged process bind port 25 even
# where the container does not lower the privileged-port floor (--network host);
# the setcap tool itself is removed again.
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN sed -i 's/\r$//' /usr/local/bin/docker-entrypoint.sh \
 && chmod 0755 /usr/local/bin/docker-entrypoint.sh \
 && apk add --no-cache --virtual .setcap libcap-utils \
 && setcap cap_net_bind_service=+ep /app/bot \
 && apk del .setcap \
 && mkdir -p /data \
 && chown app:app /data

# Data directory: DATA_DIR must match the declared VOLUME so the SQLite DB
# (mail.db + -wal/-shm) persists across restarts (Requirements 14.1, 14.3).
ENV DATA_DIR=/data
VOLUME ["/data"]

# Only inbound port is SMTP/25 (Requirement 14.4).
EXPOSE 25

# Graceful shutdown: main traps SIGTERM for the layered drain sequence.
STOPSIGNAL SIGTERM

# Config path matches the COPY destination above (Requirement 14.2).
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["./bot", "-config", "/app/config.json"]
