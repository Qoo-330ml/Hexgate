# Hexgate — 115 网盘 Emby 播放管理平台

Hexgate 是一个自托管的 **115 网盘 → Emby 播放管理平台**：将 115 网盘影片通过 STRM + 302 直连接入 Emby / Jellyfin，提供管理员专属控制台，涵盖号池管理、识别整理、文件管理、上传监控、Emby 用户管理与播放监控。

## 能力一览

| 能力 | 说明 |
| --- | --- |
| 115 Cookie / 开放平台双驱动 | 双驱动调度，IP 粘性负载均衡，同播复制与访客号池 |
| 302 直连播放 | Caddy + redir302，媒体直连 115 CDN |
| Strm 任务 | 定时 / 手动 / 增量生成，孤儿清理 |
| 识别整理 | TMDB 匹配、本地/云端重命名、分享转存 |
| 文件能力 | 文件管理、秒传、跨账号复制、上传与文件监控 |
| Emby 运维 | 管理员登录、用户有效期与分组、播放监控、风控与影子库同步 |
| 系统与通知 | 多通道消息通知、企业微信交互、系统日志 |

## 快速开始

### Docker（推荐）

镜像：`ghcr.io/qoo-330ml/hexgate:latest`，容器名 `hexgate`。

```bash
mkdir -p data strm media
docker compose up -d
```

- `2083`：Caddy 视频流端口（Emby 媒体源指向此端口）
- `2084`：Web 管理面板（默认账号 `admin` / `admin123`）
- `2019`：Caddy 管理端口

首次启动时容器会自动从内置模板生成 `data/config.yaml` 与 `data/Caddyfile`，
随后在管理面板完成 115 账号与 Emby 配置即可。

自行构建镜像：

```bash
docker build -t ghcr.io/qoo-330ml/hexgate:latest .
```

### 本地构建

需要 Go 1.26+ 与 Node.js 20+。

```bash
make build          # 前端 + 服务端 + Caddy
make start          # 启动
```

单独构建：

```bash
cd frontend && npm install && npm run build && cd ..
go build -o server ./cmd/server
go build -o caddy  ./cmd/caddy
```

服务端读取 `data/config.yaml`（不存在时可用 `data/config.example.yaml` 复制），
首次启动后也可直接通过管理面板完成配置。

## 目录结构

```
cmd/
  server/    管理服务器（Web API + 后台任务）
  caddy/     Caddy 入口（含 redir302 插件，内嵌 Go 模块）
internal/
  gcfg/          配置加载与默认值
  database/      SQLite（GORM）与迁移
  driver115/     115 Cookie 驱动与 SDK
  driver115open/ 115 开放平台 OAuth 驱动
  dualdriver/    双驱动调度
  upload/        上传与文件监控
  organizer/     识别整理
  strm/          STRM 生成
  emby/          Emby 客户端
  embymonitor/   播放监控
  server/        HTTP 路由与业务处理
pkg/
  strmpath/      STRM 路径解析
frontend/        React 管理面板
plugins/         Caddy redir302 播放重定向插件
data/            配置、数据库、日志（运行时生成）
```

## 说明

- 配置文件位于 `data/config.yaml`，由管理面板维护；默认值见 `data/config.example.yaml`。
- 数据库为 `data/hexgate.db`（SQLite），启动时自动迁移。
- **115 低请求 / 批量接口参考**：[docs/115-api-reference.md](docs/115-api-reference.md)（涉及 115 网盘请求开发时优先从此文档选取接口，并遵循请求数最小化原则）。
