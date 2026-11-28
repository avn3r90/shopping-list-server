# syntax=docker/dockerfile:1

# Szybki obraz produkcyjny na alpine:latest z gotowych statycznych binarek (bez kompilacji na RPi Zero 2)
FROM alpine:latest

RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 shoplist \
    && mkdir -p /data \
    && chown -R shoplist:shoplist /data

COPY shoplist-server-linux-* /tmp/bin/
RUN arch="$(uname -m)" && \
    case "$arch" in \
        x86_64|amd64) cp /tmp/bin/shoplist-server-linux-amd64 /usr/local/bin/server ;; \
        aarch64|arm64) cp /tmp/bin/shoplist-server-linux-arm64 /usr/local/bin/server ;; \
        armv7l|armv7|arm|armv6l) cp /tmp/bin/shoplist-server-linux-armv7 /usr/local/bin/server ;; \
        *) echo "Unsupported architecture: $arch" >&2 && exit 1 ;; \
    esac && \
    chmod +x /usr/local/bin/server && \
    rm -rf /tmp/bin

USER shoplist
WORKDIR /app

ENV LISTEN_ADDR=:8080 \
    DB_PATH=/data/shoplist.db \
    FCM_DEBOUNCE_WINDOW=7s

VOLUME ["/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/api/v1/health || exit 1

ENTRYPOINT ["/usr/local/bin/server"]
CMD ["serve"]
