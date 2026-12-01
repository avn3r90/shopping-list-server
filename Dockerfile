# syntax=docker/dockerfile:1

# Szybki obraz produkcyjny na przypiętej wersji Alpine z gotowych statycznych binarek
FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 shoplist \
    && mkdir -p /data \
    && chown -R shoplist:shoplist /data

COPY --chmod=0555 shoplist-server-linux-armv7 /usr/local/bin/server

USER 10001:10001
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
