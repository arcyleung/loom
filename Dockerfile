# syntax=docker/dockerfile:1.7

FROM golang:1.26-alpine AS build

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

# Codex CLI powers the Notes chat. The npm platform package ships a static musl
# binary, so it runs on Alpine without Node. Pinned by version and checksum.
FROM alpine:3.20 AS codex
ARG CODEX_VERSION=0.172.0
ARG CODEX_SHA512=609aba5b3dcf1575792d9d0e41cdffa3e829337a4b990ffc9fcb8cdb317f9b43bff33103fae48f4fc2e7d4a191aea47c43a7a89fd61d5a586e780ba755367e7a
RUN --mount=type=secret,id=proxy_ca,required=false \
    set -eu; \
    ca=/tmp/loom-ca.pem; \
    cat /etc/ssl/cert.pem > "$ca"; \
    if [ -s /run/secrets/proxy_ca ]; then cat /run/secrets/proxy_ca >> "$ca"; fi; \
    SSL_CERT_FILE="$ca" apk add --no-cache curl; \
    curl -fsSL --cacert "$ca" -o /tmp/codex.tgz "https://registry.npmjs.org/@openai/codex/-/codex-${CODEX_VERSION}-linux-x64.tgz"; \
    echo "${CODEX_SHA512}  /tmp/codex.tgz" | sha512sum -c -; \
    tar -xzf /tmp/codex.tgz -C /tmp; \
    mv /tmp/package/vendor/x86_64-unknown-linux-musl /opt/codex; \
    rm -rf /tmp/codex.tgz /tmp/package "$ca"

FROM alpine:3.20

RUN --mount=type=secret,id=proxy_ca,required=false \
    set -eu; \
    ca=/tmp/loom-ca.pem; \
    cat /etc/ssl/cert.pem > "$ca"; \
    if [ -s /run/secrets/proxy_ca ]; then cat /run/secrets/proxy_ca >> "$ca"; fi; \
    SSL_CERT_FILE="$ca" apk add --no-cache ca-certificates openssh-client; \
    rm -f "$ca"
WORKDIR /app
COPY --from=codex /opt/codex /opt/codex
RUN ln -s /opt/codex/bin/codex /usr/local/bin/codex
COPY --from=build /out/loom /app/loom
COPY hosts.yaml /app/hosts.yaml
COPY --chmod=0755 scripts/docker-entrypoint.sh /app/docker-entrypoint.sh

EXPOSE 4567
ENTRYPOINT ["/app/docker-entrypoint.sh"]
CMD ["--config", "/app/hosts.yaml", "--listen", "0.0.0.0:4567"]
