FROM golang:1.22-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags='-s -w' -o /out/loom ./cmd/loom

FROM alpine:3.20

RUN apk add --no-cache ca-certificates openssh-client
WORKDIR /app
COPY --from=build /out/loom /app/loom
COPY hosts.yaml /app/hosts.yaml

EXPOSE 4567
ENTRYPOINT ["/app/loom"]
CMD ["--config", "/app/hosts.yaml", "--listen", "0.0.0.0:4567"]
