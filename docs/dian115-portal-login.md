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

## 多账号与解锁负载均衡（v0.3.0 新增）

一个颠影实例可以配置多个账号，用于分散解锁请求、规避单账号每分钟解锁频控与风控冷却。

### 配置方式

- 上方「登录邮箱 / 登录密码 / portal_token Cookie」仍为主账号；
- 「多账号列表」每行一个账号，用 `|` 分隔：
  - `邮箱|密码`
  - `邮箱|密码|portal_token`（第 3 列优先作为 Cookie 兜底）
  - `邮箱||Cookie`（密码留空，仅用 Cookie）
  - `#` 开头为注释行；主账号若在列表中重复出现会自动去重；
  - 每行账号拥有独立的 `dian115Client`：独立登录态（按邮箱在状态文件中分别保存 portal_token）、独立请求节奏/解锁频控/风控冷却、独立积分缓存与保底判断。

### 负载均衡策略

- **搜索/详情（只读）**：优先主账号（保持详情缓存命中），若主账号不可用（风控冷却/登录失败）则自动回退到其他健康账号；`FetchSourcePayload` 的解锁链路单独选择账号。
- **解锁（消耗积分）**：从可用账号中筛选：
  1. 具备认证信息（Cookie 或邮箱密码）；
  2. 未处于风控冷却；
  3. 未达到每分钟解锁频控上限；
  4. 自动积分解锁时满足单账号积分保底（`min_points_reserve`）与本次积分消耗（积分已知时生效）；
  5. 然后按「当日已解锁次数（含并发预留）最少 → 最久未被选择 → 已知积分更高 → 轮询顺序」排序选择，选择后推进轮询索引。实际选中的账号会写入解锁缓存的 `account` 字段，并按账号累计当日解锁次数（状态文件持久化，重启后继续生效）。
- 解锁请求发出后若失败不会自动切到其他账号重试，避免不确定结果导致重复扣分。
- 全局仍保留「每日自动解锁积分预算 `daily_point_budget`」按实例当日总消耗统计，以及单资源积分上限 `max_unlock_cost_per_item`。

### 多账号 Action 行为

| Action | 多账号行为 |
|---|---|
| `checkin` / `signin` | 默认依次为所有账号签到；`skip_if_done_today` 按账号分别记录当日状态，已签的账号跳过；返回 `already_signed`/`skipped_local`/`points_delta`/`points_balance`（合计）/`consecutive_signin`（最大），并在 `Data.accounts` 中给出每个账号明细；可用参数 `account`（邮箱/标签/序号）只操作单个账号 |
| `account_info` | 依次查询所有账号，返回总积分、账号数量与 `Data.accounts` 明细（积分、VIP、连续签到、今日解锁次数、错误信息等）；单账号响应字段保持兼容 |
| `relogin` | 默认依次重新登录所有账号并刷新各自缓存的 portal_token；可用 `account` 参数指定单个账号 |
| `test_turnstile` | 使用主账号策略与共享 Turnstile 求解服务配置测试 token 生成 |

### 状态文件新增字段

- `auth_tokens`：`邮箱 -> portal_token`（多账号分别保存，兼容旧单账号 `auth_token`）；
- `account_checkins`：`账号 -> {date, result}`（多账号签到跳过依据）；
- `account_daily_unlocks`：`账号 -> 日期 -> 当日解锁次数`（负载均衡依据）；
- `unlocked` 记录新增 `account` 字段标记由哪个账号解锁。

测试见 `sources/dian115/accounts_test.go`，覆盖多账号解析与去重、解锁轮询负载均衡、积分保底/风控冷却过滤、多账号签到与单账号定向、账号信息与重登、只读搜索回退、状态存储按账号隔离与持久化。


## 每日解锁限制、大包专区与片单（v0.4.0 新增）

### 1. 每日解锁限制与真实额度同步

- 实时同步颠影门户接口 `GET /api/portal/me/entitlements`（本地缓存 60 秒，按北京时间 `Asia/Shanghai` 00:00 自动跨日清零），获取每个账号的**普通每日解锁额度**与**大包每日解锁额度**（负值 `< 0` 表示不限次）。
- 免费解锁（0 积分）首次解锁同样计入每日次数；已解锁 / 资源发布者本人（`already` / `owner`）不重复计次。
- 新增配置项 `daily_unlock_reserve`（单账号每日预留解锁次数）：仅在自动订阅解锁时生效，为网页端或 Telegram 手动使用保留额度；手动解锁不受预留限制。
- 多账号选号时自动过滤当日普通额度或大包额度已耗尽的账号，并在服务端明确返回 `unlock_daily_limit`、`big_package_daily_limit`、`points_insufficient`、`unlock_cooldown` 等确定未扣分错误时自动标记并安全切号；遇到 HTTP 5xx 等不确定错误时严禁跨账号重试，避免重复扣分。
- 新增动作 `entitlements`（支持 `force: true` 强刷），并在 `account_info` 与实例诊断中汇总各账号和号池的普通/大包剩余额度。

### 2. 大包专区（Big Packages）

- 对接 `GET /api/portal/resources?kind=big_package` 与 `GET /api/portal/resource-detail?key=...`（使用与门户一致的 `1|resource|other|<id>|0` XOR 编码生成资源 key）。
- 新增实例动作 `list_big_packages`、`big_package_detail`、`unlock_share`，支持关键词、积分区间、体积区间、发布时间、解锁状态、排序与分页。
- **与自动订阅严格隔离**：大包资源被标记为 `is_big_package`，自动订阅流程会主动拒绝自动解锁大包；在前端「专区」弹窗内手动解锁大包时，强制弹出二次确认（展示消耗积分、大包剩余额度与可选账号），且转存 115 时不附带单部影视 `media_hint`，避免多部合集或音乐专辑被误触发单部影视整理。

### 3. 公开片单（Collections）

- 对接 `GET /api/portal/collections`、`GET /api/portal/collections/{id}` 与 `GET /api/portal/collections/{id}/items`。
- 新增实例动作 `list_collections`、`collection_detail`（自动聚合去重后的 `media_summary` 影视清单与全部片单资源明细）。
- 前端「订阅管理 → 通用资源源 → 颠影卡片 → 专区」弹窗提供完整交互：
  - 顶部实时额度条 + 多账号明细展开 +「刷新额度」+ 115 转存目标选择；
  - 「大包专区」Tab：筛选、看详情、二次确认解锁并一键转存或复制链接；
  - 「公开片单」Tab：筛选、看片单详情、对照现有订阅去重勾选**批量导入订阅**，以及逐条资源手动解锁转存。

专项测试见 `sources/dian115/entitlements_catalog_test.go`。
