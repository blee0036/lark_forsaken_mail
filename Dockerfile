# ---- Build stage ----
# Pinned toolchain for reproducible builds (Requirement 14.1).
FROM golang:1.25.0 AS builder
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
# (Requirements 14.1, 14.4); no inbound TLS/callback is served.
FROM alpine:3.20
RUN apk add --no-cache ca-certificates
WORKDIR /app

# The statically linked binary from the build stage.
COPY --from=builder /build/bot .

# Ship the sample config at the exact path the default CMD reads, so the image
# runs out of the box; a bind-mount can override it (Requirement 14.2).
COPY --from=builder /build/config-simple.json /app/config.json

# Data directory: DATA_DIR must match the declared VOLUME so the SQLite DB
# (mail.db + -wal/-shm) persists across restarts (Requirements 14.1, 14.3).
ENV DATA_DIR=/data
VOLUME ["/data"]

# Only inbound port is SMTP/25 (Requirement 14.4).
EXPOSE 25

# Graceful shutdown: main traps SIGTERM for the layered drain sequence.
STOPSIGNAL SIGTERM

# Config path matches the COPY destination above (Requirement 14.2).
CMD ["./bot", "-config", "/app/config.json"]
