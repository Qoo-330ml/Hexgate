FROM golang:1.26-alpine AS builder
ENV GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN GOWORK=off go mod download
COPY pkg/hexpoolproto ./pkg/hexpoolproto
COPY internal/hexpoolserver ./internal/hexpoolserver
COPY cmd/hexpool ./cmd/hexpool
ARG TARGETOS=linux
ARG TARGETARCH
RUN GOWORK=off CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" -o /out/hexpool ./cmd/hexpool

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /out/hexpool /usr/local/bin/hexpool
VOLUME ["/data"]
ENV TZ=Asia/Shanghai \
    HEXPOOL_ADDR=":8484" \
    HEXPOOL_DB="/data/hexpool.db" \
    HEXPOOL_NODE_CHECK_INTERVAL="30m"
EXPOSE 8484
ENTRYPOINT ["/usr/local/bin/hexpool"]
