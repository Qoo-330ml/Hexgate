# Hexgate Go → Rust (`hexgate-rs`) 原地平滑迁移指南

本文档面向已部署 Go 原版 Hexgate（`caddy` + `hexgate-server` + 外置插件）的用户，说明如何在**保留既有 `/data`、`/strm`、`/media` 数据卷与端口习惯**的前提下，原地无缝切换至 Rust 单二进制版本 `hexgate-rs`。

---

## 1. 架构变化速览

| 维度 | Go 原版 | Rust 版 (`hexgate-rs`) |
| --- | --- | --- |
| 运行进程 | `tini` → `entrypoint.sh` → `caddy` + `hexgate-server` + 最多 14 个外置插件子进程 | `tini` → `hexgate-rs` **单进程单二进制**（11-crate 工作区静态集成） |
| 302 播放与 Emby 代理 | 依赖 Caddy + `redir302` 插件，需动态生成 `/data/Caddyfile` | **原生 Axum 0.8** 内置 302 引擎与播放入口（**零 Caddy**、无需 `Caddyfile`） |
| 转码 / 云端 HLS | 可选外部工具 | 直接走 115 云端 HLS 接口 `/api/v1/hls/{pick_code}`（**零 FFmpeg**） |
| 网盘驱动 / 源 / 下载器 | 独立二进制插件（`hexgate-driver-*` 等） | 全部编译进单二进制，配置与状态目录保持兼容 |
| 优雅停机 | Shell 转发信号至双进程 | `exec` / `gosu` 直起，`SIGTERM` 直达 `hexgate-rs`，自动排空连接、刷盘日志队列并关闭 SQLite WAL |

---

## 2. 目录与数据卷兼容性

Rust 容器完全沿用 Go 原版的三大挂载点，无需重新生成 `.strm` 文件：

```text
./data  -> /data     # 配置文件、SQLite 数据库、JWT 密钥、头像、日志与插件状态
./strm  -> /strm     # 既有 .strm 媒体库目录（原样复用）
./media -> /media    # 本地媒体目录（原样复用）
```

### 2.1 `/data/config.yaml` 兼容性
- Rust `HexgateConfig` 1:1 兼容 Go 版核心配置结构，并通过 `#[serde(flatten)]` **无损保留**未知字段与历史字段，保存配置不会丢失旧参数。
- 管理员密码同时兼容 Go 历史明文配置与 Argon2 PHC 哈希（`$argon2...`）。
- `/data/.jwt_secret` 路径与格式与 Go 完全一致，重启切换后未过期登录会话可无缝沿用。
- 旧的 `/data/Caddyfile` 在 Rust 下不再读取，留在 `/data` 中完全无害，建议保留以便随时回滚。

### 2.2 `/data/hexgate.db` 自动无损迁移
`hexgate-rs` 启动时调用 `Database::open` 以 SQLite **WAL 模式**打开 `/data/hexgate.db` 并自动执行幂等迁移：
1. 创建缺失的新表与 `schema_migrations` 基线记录。
2. 执行 `migrate_legacy_go_schema`：自动完成 Go GORM 旧列名重命名、补齐新增列、清洗历史 `NULL` 值、兼容 RFC3339 / `mattn/go-sqlite3` / `modernc` 多种时间戳格式。
3. 补齐 140+ 索引并执行检索文本与播放统计的幂等回填。

### 2.3 附属子目录说明
- `/data/avatars`：默认用户头像目录（`HEXGATE_AVATARS_DIR`）。若 Go 原版曾有自定义头像位于 `/data/uploads/avatars`，可将其移动至 `/data/avatars`，或直接设置 `HEXGATE_AVATARS_DIR=/data/uploads/avatars`。
- `/data/plugins/state`：云盘驱动刷新令牌等运行状态目录（`HEXGATE_PLUGIN_STATE_DIR`），与 Go 默认路径一致。
- `/data/logs`：日志目录（`HEXGATE_LOG_DIR`）。Rust 结构化日志默认输出至标准输出（`docker logs`），并异步批量写入 SQLite `system_logs` / `api_request_logs`。

### 2.4 迁移前备份建议（强烈推荐）

迁移前请**先停止 Go 容器**以确保 SQLite WAL 日志完整落盘，再执行整目录冷备份：

```bash
# 1. 停止正在运行的 Go 版容器
docker compose down

# 2. 冷备份整个 data 目录（含 config.yaml、hexgate.db*、.jwt_secret 等）
cp -a ./data "./data.go-backup.$(date +%Y%m%d-%H%M%S)"
```

> **提示**：切勿在 Go 容器运行中仅拷贝单个 `hexgate.db` 文件而忽略 `hexgate.db-wal` / `hexgate.db-shm`，否则可能丢失尚未 checkpoint 的近期数据。

---

## 3. 环境变量对照表

| 环境变量 | Go 原版 | Rust 版 (`hexgate-rs`) | 默认值 | 说明 |
| --- | --- | --- | --- | --- |
| `CONFIG_PATH` | 支持（主配置路径） | **支持**（入口脚本自动桥接至 `HEXGATE_CONFIG`） | `/data/config.yaml` | 与 Go 1:1 对齐；亦兼容旧 `HEXGATE_CONFIG`、`CADDY_CONFIG` |
| `HEXGATE_DATA_DIR` | 无 | **支持** | `$(dirname "$CONFIG_PATH")`（`/data`） | 数据根目录 |
| `HEXGATE_DB` | 固定为配置同目录 `hexgate.db` | **支持** | `${HEXGATE_DATA_DIR}/hexgate.db` | SQLite 数据库路径 |
| `SERVER_PORT` | 管理服务监听端口 | **支持**（用于健康检查与默认端口） | `2084` | `hexgate-rs` 读取 `config.yaml` 的 `server.listen_addr`（默认 `0.0.0.0:2084`）；如修改监听端口，需同步保持两者一致 |
| `HEXGATE_PLAYBACK_ADDR` | 无（由 Caddy 监听 `:2083`） | **支持**（覆盖 `server.playback_listen_addr`） | `0.0.0.0:2083` | 原生 Axum 第二监听地址；显式设为空字符串 `""`（且配置未指定）可关闭副端口 |
| `HEXGATE_WEB_DIST` | 固定 `/app/frontend/dist` | **支持** | `/app/frontend/dist` | 前端 SPA 静态资源目录 |
| `HEXGATE_AVATARS_DIR` | 固定路径 | **支持** | `/data/avatars` | 用户头像目录 |
| `HEXGATE_PLUGIN_STATE_DIR` | 固定 `/data/plugins/state` | **支持** | `/data/plugins/state` | 多云盘驱动状态持久化目录 |
| `HEXGATE_LOG_DIR` | `CADDY_LOG_DIR`（`/data/log`） | **支持** | `/data/logs` | 容器内日志目录（自动创建并修复权限） |
| `HEXGATE_LOG_LEVEL` | 日志级别 | **兼容桥接**至 `RUST_LOG` | `info` | 若未设置 `RUST_LOG`，入口脚本自动将其转为 `RUST_LOG` |
| `RUST_LOG` | 无 | **原生支持** | `info` | 支持细粒度过滤，如 `info,hexgate_server=debug` |
| `HEXGATE_LOG_FILE` / `HEXGATE_LOG_FORMAT` / `HEXGATE_LOG_MAX_*` | Zap 文件日志滚动参数 | **已弃用** | — | Rust 日志走 stdout（`docker logs`）+ SQLite 批量表 |
| `JWT_SECRET` | 支持（优先级最高） | **完全一致** | 自动读取/生成 `/data/.jwt_secret` | 优先环境变量 → `server.jwt_secret` → `/data/.jwt_secret`（`0600`） |
| `TZ` | 支持 | **支持** | `Asia/Shanghai` | 容器时区（入口脚本自动同步 `/etc/localtime`） |
| `PUID` / `PGID` | 无 | **新增支持** | `0` / `0` | 非 root 降权运行（通过 `gosu`），自动修复 `/data` 属主（不递归修改 `/media`） |
| `CADDY_FILE` / `AUTO_GEN_CADDYFILE` / `HEXGATE_PLUGIN_DIR` | Caddy 与外置插件路径 | **已移除** | — | 零 Caddy、零外置插件，保留在 Compose 中会被忽略且无副作用 |

---

## 4. 端口说明

| 端口 | 角色 | 说明 |
| --- | --- | --- |
| **`2083`** | **纯播放 + Emby 302 入口** | 由 `HEXGATE_PLAYBACK_ADDR=0.0.0.0:2083` 启动的原生 Axum 监听端口。完全兼容 Go/Caddy 时期既有 `.strm` 中的 `:2083` 链接（`/d/pickcode/{pick_code}`、`/d/{storage}/{path}`、`/strm/api/302`、`/api/v1/resolve`、`/api/v1/hls/{pick_code}`）。 |
| **`2084`** | **管理台 + 用户门户 + SPA + API** | 由 `server.listen_addr=0.0.0.0:2084` 监听。提供 Web 管理控制台（默认账号 `admin` / `admin123`）、Emby 用户门户（`/api/my/*`）、全部 REST API、SSE 事件流与健康检查接口 `GET /healthz`。 |
| `2019` | ~~Caddy Admin 端口~~ | **已移除**，无需再映射或放行。 |
| `2077-2082`（可选） | 多 Emby 附加实例端口 | 如在多 Emby 场景下需映射额外端口，可按需在 `docker-compose.yml` 的 `ports:` 中追加。 |

健康检查端点：

```bash
curl -fsS http://127.0.0.1:2084/healthz
# 正常返回示例：{"engine":"hexgate-rs","pool":...,"status":"ok","version":"0.1.0"}
```

---

## 5. Docker Compose 部署与原地切换示例

### 5.1 本地构建镜像（推荐开发 / 源码验证）

```bash
# 使用项目自带 Makefile 构建 Docker 镜像
make docker-rust
# 或指定自定义镜像标签
make docker-rust RUST_DOCKER_IMAGE=hexgate-rs:local
```

### 5.2 `docker-compose.yml` 示例

```yaml
services:
  hexgate:
    # 方式 A：使用本地 Dockerfile.rust 构建
    build:
      context: .
      dockerfile: Dockerfile.rust
    image: hexgate-rs:latest
    # 方式 B：如使用预构建镜像，注释上方 build 并直接填写镜像地址
    # image: ghcr.io/qoo-330ml/hexgate:rust
    container_name: hexgate
    restart: unless-stopped
    environment:
      - TZ=Asia/Shanghai
      # 如需以宿主机普通用户运行（NAS / Unraid / 群晖推荐），按需取消注释：
      # - PUID=1000
      # - PGID=1000
      - CONFIG_PATH=/data/config.yaml
      - SERVER_PORT=2084
      - HEXGATE_PLAYBACK_ADDR=0.0.0.0:2083
      - HEXGATE_WEB_DIST=/app/frontend/dist
      - HEXGATE_LOG_DIR=/data/logs
      - RUST_LOG=info
      # 可选：自定义固定 JWT 密钥（不设置则自动沿用 /data/.jwt_secret）
      # - JWT_SECRET=your-secret-at-least-32-chars
    ports:
      - "2083:2083" # 原生 Axum 302 播放与 Emby 入口（兼容既有 STRM）
      - "2084:2084" # Web 管理台 + 用户门户 + REST API
      # 可选：附加多 Emby 端口按需开启
      # - "2077:2077"
    volumes:
      - ./data:/data
      - ./strm:/strm
      - ./media:/media
    healthcheck:
      test: ["CMD", "curl", "-fsS", "http://127.0.0.1:2084/healthz"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 15s
```

### 5.3 原地切换步骤与验收清单

```bash
# 1. 停旧容器并冷备份 data/（参见第 2.4 节）
docker compose down
cp -a ./data "./data.go-backup.$(date +%Y%m%d-%H%M%S)"

# 2. 更新 docker-compose.yml 为上述 Rust 配置后构建并启动
docker compose up -d --build

# 3. 查看启动横幅与日志，确认无报错
docker logs -f --tail 100 hexgate

# 4. 验证健康检查与 2083/2084 端口监听
curl -fsS http://127.0.0.1:2084/healthz
curl -fsS http://127.0.0.1:2083/healthz
```

验收要点：
- [ ] `docker logs hexgate` 打印 `Native Axum 302/Emby Proxy, Zero Caddy, Zero FFmpeg` 横幅，无数据库迁移或配置加载报错。
- [ ] 访问 `http://<主机IP>:2084` 可正常打开管理台并登录，115 账号池、STRM 任务与历史数据完整保留。
- [ ] 在 Emby / 播放器中测试一部既有 `.strm` 影片，验证 `:2083` 302 直连秒开播放正常。

---

## 6. 回滚指引（切回 Go 原版）

如需回退至 Go 原版，推荐**配合迁移前的冷备份**进行整洁回滚（因为 Rust 启动会对 SQLite 执行 `migrate_legacy_go_schema` 列规范化与索引变更）：

```bash
# 1. 停止 Rust 容器
docker compose down

# 2. 留存当前 Rust 运行期数据（便于排查），并还原 Go 备份目录
mv ./data "./data.rust-archive.$(date +%Y%m%d-%H%M%S)"
cp -a ./data.go-backup.YYYYMMDD-HHMMSS ./data

# 3. 将 docker-compose.yml 的 image 恢复为 Go 原版（如 ghcr.io/qoo-330ml/hexgate:latest）
#    并移除 build 段，然后重新启动
docker compose up -d

# 4. 观察 Go 容器重新生成/加载 Caddyfile 并拉起服务
docker logs -f --tail 100 hexgate
```

> 若仅需紧急回滚且未做冷备份，Go 版启动时会自动尝试重新生成 `/data/Caddyfile` 并兼容大部分基础表；但为避免 SQLite 变更列或新索引带来边界差异，**强烈建议始终保留迁移前冷备份直至 Rust 稳定运行 1 周以上**。
