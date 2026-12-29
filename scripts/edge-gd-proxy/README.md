# Hexgate Google Drive 边缘 302 反代节点 (`edge-gd-proxy`)

当你在 Hexgate 中添加 **Google Drive** 存储源并选择 **「方案 2：302 边缘反代（`edge_302`）」** 时，Hexgate 会把播放器的请求 **HTTP 302 重定向** 到这里部署的边缘节点；边缘节点校验签名/解密票据后，再携带 `Authorization: Bearer <token>` 向 Google Drive 流式拉取视频并透传 `Range` 分片给播放器（Infuse / VidHub / Emby / Jellyfin / MPV 等）。

这样做的好处是：**Hexgate 本机完全不跑视频流量**，只负责目录索引、STRM 与签发 302。

---

## 两种部署方式任选其一

| 部署形态 | 适用场景 | 优点 | 入口文件 |
|---|---|---|---|
| **Cloudflare Worker** | 轻中度观影、不想维护服务器 | 免费额度即开即用、自带全球 CDN HTTPS 域名 | [`worker.js`](./worker.js) |
| **独立轻量反代服务（Node / Docker）** | 高码率 4K Remux、大带宽海外 VPS | 零外部依赖、无 Worker 每日请求次数限制、支持 Service Account | [`server.mjs`](./server.mjs) / [`Dockerfile`](./Dockerfile) |

两者共享**完全一致**的加密/签名协议，随时可在 Hexgate 表单里无缝切换 `edge_proxy_url`。

---

## 两种鉴权协议对比

| 协议 (`edge_token_mode`) | 边缘节点需要配置的环境变量 | 特点 |
|---|---|---|
| **`sealed_ticket`（默认推荐）** | 仅需 `EDGE_SECRET` | Hexgate 用 `AES-256-GCM` 把 `{fid, tok, exp, name, abuse}` 加密进 URL `/p/{ticket}/{filename}`，边缘节点完全无状态、不保存任何谷歌长期凭证 |
| **`signed_id`** | `EDGE_SECRET` + Google 凭证（OAuth2 或 SA） | URL 更短（`/f/{fileId}/{filename}?exp=...&sig=...`），Hexgate 用 `HMAC-SHA256` 签名，边缘节点自行刷新 Google Token |

---

## 方式 A：部署到 Cloudflare Worker（3 分钟）

1. 生成一个强随机密钥（记下它，稍后填进 Hexgate 的 `edge_proxy_secret`）：
   ```bash
   openssl rand -hex 32
   ```
2. 复制配置并部署：
   ```bash
   cd scripts/edge-gd-proxy
   cp wrangler.toml.example wrangler.toml
   npx wrangler secret put EDGE_SECRET
   # 如使用 signed_id 模式，再依次执行：
   # npx wrangler secret put GD_CLIENT_ID
   # npx wrangler secret put GD_CLIENT_SECRET
   # npx wrangler secret put GD_REFRESH_TOKEN
   npx wrangler deploy
   ```
3. 建议在 Cloudflare Dashboard 中给 Worker 绑定一个自定义域名（如 `https://gd-edge.yourdomain.com`），避免国内直连 `workers.dev` 不稳定。
4. 浏览器访问 `https://gd-edge.yourdomain.com/healthz`，看到 `"ok": true, "configured": true` 即就绪。

---

## 方式 B：独立 VPS / Docker 一键部署（高带宽 4K 推荐）

### Docker Compose
```bash
cd scripts/edge-gd-proxy
# 编辑 docker-compose.yml 中的 EDGE_SECRET
docker compose up -d --build
```

### 或直接 Node.js 20+ 运行（零 `npm install`）
```bash
EDGE_SECRET="你的强随机密钥" PORT=8787 node scripts/edge-gd-proxy/server.mjs
```

前面套一层 Caddy / Nginx 提供 HTTPS（务必关闭代理缓冲 `proxy_buffering off;` 以保证首帧秒开与 Seek 流畅）：
```nginx
location / {
    proxy_pass http://127.0.0.1:8787;
    proxy_http_version 1.1;
    proxy_buffering off;
    proxy_request_buffering off;
    proxy_set_header Host $host;
}
```

---

## 在 Hexgate 中填写参数

在 Hexgate 网页端进入 **账号与存储池 → 添加网盘 → Google Drive**：
1. **认证方式**：按需选择 `OAuth2`（个人盘）或 `Service Account`（团队盘 / 多 SA 轮换）。
2. **播放交付方案**：选择 **「方案 2：302 边缘反代」**。
3. **边缘反代节点地址**：填入 `https://gd-edge.yourdomain.com`（不带末尾斜杠）。
4. **边缘签名密钥（EDGE_SECRET）**：填入与边缘节点完全一致的密钥。
5. **边缘鉴权协议**：默认 `sealed_ticket` 即可；如需更短 URL 且已在边缘配置了 Google 凭证，则选 `signed_id`。
6. 点击 **「立即测试连接」** 并保存。
