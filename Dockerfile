FROM node:20-alpine AS frontend-builder
WORKDIR /frontend
COPY frontend/package.json frontend/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci
COPY frontend/ ./
RUN npm run build

# go.mod 要求 go >= 1.26.0 且 toolchain go1.26.11；GOTOOLCHAIN=local 不会自动下载工具链，
# 因此基础镜像的 Go 版本必须 >= 1.26.11（golang:1.26-bookworm 跟随 1.26 最新补丁）
FROM golang:1.26-bookworm AS go-builder
ENV GOTOOLCHAIN=local
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    git \
    libsqlite3-dev \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY pkg/ ./pkg/
COPY plugins/ ./plugins/
ARG TARGETOS=linux
ARG TARGETARCH

# caddy 和 server 使用普通编译
# 说明: caddy 是开源框架无需混淆；server 高度依赖 GORM（反射读结构体字段名
# 和 struct tag 生成 SQL），garble 会混淆字段名/标签导致数据库迁移失败
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" \
    -tags "nobadger,nomysql,nopgx,nocgo" \
    -o /out/caddy ./cmd/caddy/

RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -ldflags="-s -w" \
    -o /out/server ./cmd/server/

FROM debian:bookworm-slim

WORKDIR /app

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    tzdata \
    libsqlite3-0 \
    && rm -rf /var/lib/apt/lists/*

ENV TZ=Asia/Shanghai

COPY --from=go-builder /out/caddy /usr/local/bin/caddy
COPY --from=go-builder /out/server /usr/local/bin/hexgate-server

COPY data/config.example.yaml /app/config.example.yaml

COPY --from=frontend-builder /frontend/dist /app/frontend/dist

RUN mkdir -p /data /strm /data/log /media

COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh

EXPOSE 2083 2084 2019

VOLUME ["/data", "/strm", "/media"]

ENTRYPOINT ["/entrypoint.sh"]
CMD ["caddy", "run", "--config", "/data/Caddyfile", "--adapter", "caddyfile"]
