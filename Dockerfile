# syntax=docker/dockerfile:1.7

FROM golang:1.22-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=proxy_ca,required=false \
    set -eu; \
    ca=/tmp/loom-ca.pem; \
    cat /etc/ssl/cert.pem > "$ca"; \
    if [ -s /run/secrets/proxy_ca ]; then cat /run/secrets/proxy_ca >> "$ca"; fi; \
    SSL_CERT_FILE="$ca" go mod download; \
    rm -f "$ca"
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags='-s -w' -o /out/loom ./cmd/loom

FROM alpine:3.20

RUN --mount=type=secret,id=proxy_ca,required=false \
    set -eu; \
    ca=/tmp/loom-ca.pem; \
    cat /etc/ssl/cert.pem > "$ca"; \
    if [ -s /run/secrets/proxy_ca ]; then cat /run/secrets/proxy_ca >> "$ca"; fi; \
    SSL_CERT_FILE="$ca" apk add --no-cache ca-certificates openssh-client; \
    rm -f "$ca"
WORKDIR /app
COPY --from=build /out/loom /app/loom
COPY hosts.yaml /app/hosts.yaml

EXPOSE 4567
ENTRYPOINT ["/app/loom"]
CMD ["--config", "/app/hosts.yaml", "--listen", "0.0.0.0:4567"]
