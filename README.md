# HexPool — Hexgate 私密互助网关

HexPool 是 [Hexgate](https://github.com/Qoo-330ml/Hexgate) 的轻量级独立私密互助网关服务（零 Cookie、零 PickCode、不触碰 115 CDN 链接），负责节点审批、一次性邀请码、共享资源索引、WebSocket 反向隧道与 Range SHA1 算签挑战中转。

> 本分支 (`hexpool`) 仅包含 HexPool 私密网关独立代码与构建配置，与 Hexgate 主程序 (`main` 分支) 完全解耦。

## 特性

- **审批制与一次性邀请码**：支持节点申请审批或邀请码注册，凭证单次领取。
- **零敏感信息中转**：仅索引共享安全元数据与 SHA1，绝不存储或传输 115 Cookie、PickCode 或真实 IP。
- **互助贡献门槛**：默认要求请求节点至少已上传 1 条共享资源才发放算签协助（未上传或已清空资源的节点将返回 HTTP 403 `UPLOAD_REQUIRED`，可通过 `--min-upload-resources` / `HEXPOOL_MIN_UPLOAD_RESOURCES` 调整或设为 `0` 关闭）。
- **节点在线监测与最近在线**：内置每 30 分钟主动 WS `ping/pong` 探活（可通过 `--node-check-interval` / `HEXPOOL_NODE_CHECK_INTERVAL` 调整），自动清理失联连接并在 `/admin` 控制台展示各节点「最近在线」时间与手动「立即检测在线」。
- **内置管理控制台与海报墙**：根路径 `/` 返回 404 隐藏入口，管理员通过 `/admin` 登录管理节点、邀请码、算签审计，并以 2:3 海报墙或文件表浏览资源库（支持电影多版本、剧集按季/集归整与持有节点明细）。
- **SHA1 媒体信息共享缓存（`/hexpool/v1/ffprobe/*`）**：按 40 位 SHA1 提供脱敏 FFprobe 媒体信息查询、批量查询与共识择优写入（内置内存布隆过滤器、白名单清洗、质量评分与防投毒共识锁），与共享资源索引及算签门槛完全解耦。

## 快速开始

### Docker Compose

```bash
mkdir -p data
docker compose up -d
```

镜像：`ghcr.io/qoo-330ml/hexpool:latest`

### 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `HEXPOOL_ADDR` | `:8484` | HTTP/WebSocket 监听地址 |
| `HEXPOOL_DB` | `/data/hexpool.db` | SQLite 数据库路径（纯 Go 驱动，无需 CGO） |
| `HEXPOOL_ADMIN_USER` | `admin` | 管理控制台初始用户名 |
| `HEXPOOL_ADMIN_PASS` | 自动生成 | 管理控制台初始密码（首次启动留空则随机生成并打印日志） |
| `HEXPOOL_RESET_ADMIN_PASS` | `false` | 设为 `true` 时使用 `HEXPOOL_ADMIN_PASS` 重置管理员密码 |
| `HEXPOOL_ADMIN_TOKEN` | 自动生成 | 可选 API 管理 Token（`X-Admin-Token` / `Bearer`） |
| `HEXPOOL_NODE_CHECK_INTERVAL` | `30m` | 定时主动检测在线节点的周期（如 `30m`、`10m`） |
| `HEXPOOL_MIN_UPLOAD_RESOURCES` | `1` | 节点发起算签协助请求前至少需持有的已上传资源数（默认 `1`，设为 `0` 关闭限制） |
| `HEXPOOL_TMDB_API_KEY` | 空（可选） | TMDB v3 API Key 或 v4 Read Access Token，用于网关海报墙拉取海报与简介（也可在 `/admin` 后台直接配置） |
| `HEXPOOL_TMDB_API_BASE` | `https://api.themoviedb.org/3` | 可选：TMDB API 反代地址 |
| `HEXPOOL_TMDB_IMAGE_BASE` | `https://image.tmdb.org/t/p/w342` | 可选：TMDB 海报图片反代地址 |
| `HEXPOOL_TMDB_PROXY` | 空（可选） | 可选：访问 TMDB 的 HTTP/SOCKS5 代理地址 |
| `HEXPOOL_FFPROBE_PUBLIC_STATS` | `false` | 设为 `true` 时允许免鉴权访问 `GET /hexpool/v1/ffprobe/stats` |
| `HEXPOOL_FFPROBE_ALLOW_PENDING_READ` | `false` | 设为 `true` 时允许 `pending` 状态节点只读查询 `/hexpool/v1/ffprobe/lookup` 与 `batch-lookup` |

### 本地构建与测试

```bash
GOWORK=off go test -race -count=1 ./...
GOWORK=off CGO_ENABLED=0 go build -ldflags="-s -w" -o hexpool ./cmd/hexpool
```
