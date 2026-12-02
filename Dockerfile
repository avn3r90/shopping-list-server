FROM golang:1.27-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server

FROM alpine:latest

RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 shoplist \
    && mkdir -p /data \
    && chown -R shoplist:shoplist /data

COPY --from=builder /out/server /usr/local/bin/server
RUN chmod 0555 /usr/local/bin/server

USER 10001:10001
WORKDIR /app

ENV LISTEN_ADDR=:11987 \
    DB_PATH=/data/shoplist.db \
    FCM_DEBOUNCE_WINDOW=7s

VOLUME ["/data"]
EXPOSE 11987

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -qO- http://127.0.0.1:11987/api/v1/health || exit 1

ENTRYPOINT ["/usr/local/bin/server"]
CMD ["serve"]
