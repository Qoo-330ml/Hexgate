# 颠影（MADREEL）门户自动登录与 Turnstile 求解

`sources/dian115` 的登录/解锁走颠影门户网页协议（`/api/portal/*`），流程如下：

1. `GET /api/portal/auth/browser-challenge` 获取一次性 proof；
2. 本地生成 ECDSA P-256 密钥对，`POST /api/portal/auth/browser-session` 建立浏览器证明会话（`__Host-portal_browser` Cookie）；
3. 每个接口请求带 `X-Portal-Browser-Proof / Ts / Nonce / Sig` 签名头；
4. `POST /api/portal/auth/login` 使用邮箱 + 密码登录，返回 `__Host-portal_token` Cookie；
5. 解锁 `POST /api/portal/unlock` 返回 115 分享链接 / 离线链接与提取码。

## Turnstile 自动求解（v0.2.0 新增）

站点策略 `GET /api/portal/auth/policy` 返回 `turnstile_enabled` 与 `turnstile_site_key`。
当 `turnstile_enabled=true` 时，登录与解锁请求需要额外携带一次性字段 `turnstile_token`：

- 登录接口：action = `portal_login`
- 解锁接口：action = `portal_unlock`
- 求解页面地址统一使用 `{base_url}/login`

插件通过**外部 Turnstile 求解网关**铸造 token（协议与 MoviePilot 插件使用的外部求解服务兼容）：

### 配置项（高级设置）

| Key | 说明 |
|---|---|
| `turnstile_solver_url` | 求解网关地址，例如 `http://127.0.0.1:8191`；留空则站点开启 Turnstile 时需要粘贴 Cookie 兜底 |
| `turnstile_solver_key` | 网关鉴权令牌：同步 `/solve` 走 `X-API-Key` 请求头，任务 `/createTask` 走 `clientKey`；无鉴权可留空 |
| `turnstile_timeout_sec` | 单次求解超时（15–120 秒，默认 60） |
| `token` | `portal_token` Cookie（可选，Turnstile 兜底；填写后优先使用 Cookie，不触发求解） |

### 求解网关协议

插件先尝试同步形态，失败后自动回退任务形态：

**同步形态（`POST /solve`）**

```json
{"url":"https://m.dian115.com/login","sitekey":"<site_key>","action":"portal_login","timeout":60}
```

响应需包含 `token`（兼容 `solution.token`、`gRecaptchaResponse`、`data.token`）。

**任务形态（YesCaptcha / CapSolver 风格）**

- `POST /createTask`：`{"clientKey":"<key>","task":{"type":"TurnstileTaskProxyless","websiteURL":"...","websiteKey":"...","action":"portal_login"}}`
- 轮询 `POST /getTaskResult`：`{"clientKey":"<key>","taskId":"..."}`，直到 `status=ready`，从 `solution.token` 或 `solution.gRecaptchaResponse` 取 token（每 3 秒轮询一次）。

> 注意：FlareSolverr / Byparr 只处理页面级质询，不支持铸造 Turnstile token，需使用 Turnstile 求解网关（自建求解服务或 YesCaptcha / CapSolver 等）。

## 失败重试与兜底

- Turnstile token 是一次性的；若接口返回 `turnstile_failed` / `turnstile_required`，插件会清空策略缓存、重新求解 token 并重试一次登录/解锁。
- 求解等待可能较久，请求签名时间戳会在拿到 token 之后再生成，避免请求时间漂移。
- 无法求解或求解失败时返回认证错误，并提示可改用浏览器登录后粘贴 `portal_token` Cookie。

## Action

| Action | 说明 |
|---|---|
| `relogin` | 清空本地登录态并使用邮箱密码重新登录（开启 Turnstile 时自动调用求解网关） |
| `test_turnstile` | 按当前策略调用求解网关生成一次 `portal_login` token（不登录、不消耗积分），用于验证求解配置 |
| `account_info` / `checkin` | 查询账号积分 / 签到（不涉及 Turnstile） |

## 测试

```bash
GOWORK=off go test -C sources/dian115 -count=1 ./...
GOWORK=off go test -C sources/dian115 -race -count=1 ./...
```

新增 `turnstile_test.go` 覆盖：同步 `/solve`、任务 `/createTask` + `/getTaskResult`、任务失败、登录携带 `turnstile_token`、`turnstile_failed` 重试一次、解锁携带 `turnstile_token`、非法求解地址校验、Manifest 字段/Action 校验。
