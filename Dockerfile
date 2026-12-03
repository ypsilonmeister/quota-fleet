# syntax=docker/dockerfile:1

ARG GO_VERSION=1.27.4

FROM golang:${GO_VERSION}-alpine AS builder

ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

# Match .goreleaser.yaml build flags (CGO_ENABLED=0, -trimpath, -ldflags).
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/quota-fleet ./cmd/quota-fleet

FROM alpine:3.21

LABEL org.opencontainers.image.source="https://github.com/ypsilonmeister/quota-fleet" \
      org.opencontainers.image.description="quota-fleet scheduler and HTTP API/UI server" \
      org.opencontainers.image.licenses="MIT"

# openssh-client is required by SSHAdapter (runtime.adapter: ssh) to reach worker hosts.
# ca-certificates and tzdata are required for HTTPS outbound calls (webhooks, Web Push, optional evaluator) and timestamps.
RUN apk add --no-cache ca-certificates openssh-client tzdata \
    && addgroup -g 1000 -S fleet \
    && adduser -u 1000 -S -G fleet -h /home/fleet -s /bin/sh fleet \
    && mkdir -p /etc/quota-fleet /var/lib/quota-fleet/state /var/lib/quota-fleet/usage /home/fleet/.ssh \
    && chmod 700 /home/fleet/.ssh \
    && chown -R fleet:fleet /etc/quota-fleet /var/lib/quota-fleet /home/fleet

COPY --from=builder /out/quota-fleet /usr/local/bin/quota-fleet

# Default config path inside the container; mount fleet.yaml into /etc/quota-fleet.
ENV QUOTA_FLEET_CONFIG=/etc/quota-fleet/fleet.yaml

USER fleet
WORKDIR /var/lib/quota-fleet

EXPOSE 8737

# Persistent volumes for config (fleet.yaml), state (state/fleet.db, deliveries, VAPID keys),
# and usage snapshots (usage.json, mounted as a directory to support atomic replace).
VOLUME ["/etc/quota-fleet", "/var/lib/quota-fleet/state", "/var/lib/quota-fleet/usage"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q --spider http://127.0.0.1:8737/ui/ || exit 1

ENTRYPOINT ["/usr/local/bin/quota-fleet"]
# Listen on all interfaces inside the container; restrict host exposure via compose ports (127.0.0.1:8737:8737).
CMD ["serve", "--listen", "0.0.0.0:8737"]
