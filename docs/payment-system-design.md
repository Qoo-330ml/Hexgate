# Hexgate 用户支付与订单系统设计方案（XorPay · 支付宝当面付）

> 版本：**v2.2（洁净重构版 · 聚焦会员开通与续费 + 积分抵扣与返利联动）**
> 适用范围：Hexgate 管理面板 + 面向 Emby 用户的公开购买页 `/pay`
> 后端通道：XorPay 支付宝当面付（`pay_type=alipay`），预留微信 `native` / 易支付 / Stripe 扩展位（**面向用户界面隐藏通道品牌与技术术语**）

---

## 0. 重构结论与核心变更（v1.0 → v2.1）

经代码级核查，Hexgate 仓库里遗留的 `EmbyPlaybackOrder`、`WalletTopupOrder`、`ShopProduct`、`ShopOrder` 四个模型**在业务层零引用**（仅出现在 `models.go` 与 `schema_repair.go`）。v1.0 为迁就这四张空壳表做了大量妥协；**v2.1 直接抛弃这四张死表模型，并且去掉无实际消费场景的「积分充值」入口**，聚焦于公开购买页真正需要的会员开通、续费、永久买断与白名单，仅复用 Hexgate 真正活跃运行的核心底座（`EmbyUserAccount`、`EmbyUserGroup`、`emby.Client`、`emby_invites` 建号回滚、`hexlog`、`notification.Sender`）。

### v2.1 解决的核心痛点

| 原方案（迁就旧表）痛点 | v2.1 重构方案 |
| --- | --- |
| 订单被迫拆成 `emby_playback_orders` + `wallet_topup_orders` 两张表，且在无签到/积分商城的公开页塞入「积分充值」 | **合并为单表 `payment_orders` 并砍掉积分充值**，聚焦开号 / 续费 / 永久 / 白名单四类清晰权益（不耦合积分经济体系） |
| `shop_products` 混放积分与现金商品，`enabled` / `pay_enabled` 双开关易配错 | **新建纯现金商品表 `payment_products`**，单一 `enabled` 开关，原生支持左侧边栏分类、`features_json`、媒体库范围与库存预占 |
| 7 个状态揉进单一 `status` 列，遇到「超时后晚到款」「部分退款不回收权益」「已付但发放失败」语义冲突 | **正交双状态机 `pay_status` × `grant_status`**（接口层额外输出派生展示态 `status`），每种组合 100% 无歧义 |
| 限量商品「下单扣 `sold`、过期不释放」，恶意刷 pending 单即可锁死库存 | **库存预占三阶段**：下单 CAS `reserved+1` → 支付成功 `reserved-1, sold+1` → 超时/关闭自动 `reserved-1` |
| 开号订单的密码直接塞在订单主表列或明文写进 `grant_result`，存在落库泄露隐患 | **短生命周期加密载荷 `provisioning_payload_enc`**（AES-256-GCM 密文），建号完成或订单过期后**立即焚毁置空** |
| 多次回调、重试发放、补单日志挤在主表 `notify_raw` / `last_error` 字段里互相覆盖 | **新增 append-only 审计轨迹表 `payment_events`**，每次回调、补单、发放、退款留不可变记录，直接驱动管理端时间线 |
| 支付配置挂在全量 `PUT /api/config` 上；前端页暴露 XorPay / 当面付等底层字样 | **独立 `/api/admin/pay/settings` 接口**；**用户侧 `/pay` 隐藏底层通道名**，采用扁平单层卡片 + 左侧分类边栏 |

---

## 1. 现有资产盘点：复用 vs 清理

### 1.1 真正活跃、直接复用的资产

| 资产 | 位置 | 用法 |
| --- | --- | --- |
| `EmbyUserAccount` | `internal/database/models.go`、`emby_user_account_store.go` | 活跃运行中；支付发放的最终落点（`expires_at` / `never_expires`） |
| `EmbyUserGroup` / `EmbyUserGroupMember` | `internal/database/models.go` | 活跃运行中；套餐绑定权限分组、白名单分组与 302 池重载 |
| `emby_invites.go` 建号流程 | `internal/server/emby_invites.go` | 抽出 `provisionEmbyUser`：`CreateUser` → `SetUserLibraryPolicy` → `UpsertLogin` → `SetExpiry` → 失败 `DeleteUser` 回滚 |
| `emby.Client` | `internal/emby/client.go` | `AuthenticateByName`（老用户下单核身）、`CreateUser`、`SetUserLibraryPolicy`、`DeleteUser` |
| `auth.go` | `internal/server/auth.go` | **保持 `authMiddleware` 管理员硬隔离不动**；按需新增独立 `payUserAuthMiddleware` |
| `hexlog` / `PublishServerEvent` / `notification.Sender` | 全局基础设施 | 支付事件审计、SSE 实时通知、发放失败与晚到款告警 |
| `RepairCurrentSchema` | `internal/database/schema_repair.go` | 自动建新表、补列、补索引 |

### 1.2 明确清理的死表模型（零业务引用）

从 `internal/database/models.go` 与 `internal/database/schema_repair.go` 的 `currentSchemaModels()` 中移除：

- `EmbyPlaybackOrder`（`emby_playback_orders`）→ 由 `PaymentOrder` 取代
- `WalletTopupOrder`（`wallet_topup_orders`）→ 合并进 `PaymentOrder`
- `ShopProduct`（`shop_products`）→ 由 `PaymentProduct` 取代
- `ShopOrder`（`shop_orders`）→ 移除（未来若做纯积分商城，单独按积分域建模）

> **兼容性说明**：SQLite 中旧环境若已存在上述空表，启动时不会报错也不会被强删数据；新环境不再创建这些冗余表。`WalletTransaction`、`CheckinRecord`、`EconomySetting` 属于未来可能独立建设的积分/签到域，与本次现金支付完全解耦、暂不动它们。

---

## 2. 总体架构

```
                    ┌────────────────────────────── Hexgate 服务端 ──────────────────────────────┐
 浏览器 /pay        │                                                                            │
 （免登录公开页）    │  pay_public.go ──▶ payment.Service ──┬──▶ payment.Store (GORM / CAS)      │
   │                │                                       │      ├─ payment_products           │
   │ ① 下单         │                                       │      ├─ payment_orders             │
   ▼                │                                       │      ├─ payment_events (audit)     │
 POST /orders ──────┤                                       │      └─ payment_refunds            │
                    │                                       ├──▶ payment.GrantService            │
                    │  ④ 回调 notify                        │      ├─ provisionEmbyUser          │
 XorPay ───POST─────┤─ /api/public/pay/callback/xorpay ─────┤      ├─ EmbyUserAccounts (expiry)  │
   ▲                │  (验签→金额→CAS入账→写Event→异步发放)  │      └─ EmbyUserGroup (whitelist)  │
   │ ② 调 /api/pay  │                                       └──▶ payment.Provider (接口)         │
   └────────────────┴─────────── xorpay.go (签名/下单/查询/退款) ─────────────────────────────────┘
                                            ▲
                         ③ 前端轮询 (3s) + 后台定时 Reconciler (60s query2 兜底 + 过期释放库存)
```

---

## 3. 领域模型（4 张纯支付表）

### 3.1 表职责总览

| 表名 | 模型 | 职责 |
| --- | --- | --- |
| `payment_products` | `PaymentProduct` | 现金支付商品目录（分类、价格、权益参数、卖点、库存与预占） |
| `payment_orders` | `PaymentOrder` | **统一现金订单主表**（涵盖开号 / 续费 / 永久 / 白名单） |
| `payment_events` | `PaymentEvent` | 订单不可变审计轨迹（下单 / 回调 / 补单 / 发放重试 / 退款 / 告警） |
| `payment_refunds` | `PaymentRefund` | 现金退款流水（支持部分退款、记录是否回收权益） |

### 3.2 `PaymentProduct`（`payment_products`）

```go
type PaymentProduct struct {
    ID                      string     `gorm:"primaryKey;size:64" json:"id"`
    Name                    string     `gorm:"size:128;not null" json:"name"`
    Description             string     `gorm:"type:text" json:"description"`
    // ProductType 同时驱动前端左侧边栏分类：plan_renew | permanent | plan_new | whitelist
    ProductType             string     `gorm:"index;size:32;not null" json:"product_type"`
    PriceCents              int64      `gorm:"not null" json:"price_cents"`                // 单位：分（服务端唯一可信价）
    Currency                string     `gorm:"size:8;default:CNY" json:"currency"`
    DurationDays            int        `json:"duration_days"`                              // plan_new / plan_renew 必填 > 0
    GroupID                 string     `gorm:"size:64" json:"group_id"`                    // 绑定 Emby 分组（权限模板 / 白名单组）
    LibraryScope            string     `gorm:"size:16;default:all" json:"library_scope"`   // all | selected（对齐 EmbyInvite）
    AllowedLibraryIDsJSON   string     `gorm:"type:text" json:"allowed_library_ids_json"`
    Badge                   string     `gorm:"size:32" json:"badge"`                       // 推荐 / 最超值 / 新客
    FeaturesJSON            string     `gorm:"type:text" json:"features_json"`             // JSON 字符串数组，前端卡片卖点
    Enabled                 bool       `gorm:"index;default:true" json:"enabled"`          // 单一上下架开关
    SortOrder               int        `gorm:"index;default:0" json:"sort_order"`
    Stock                   int        `gorm:"default:0" json:"stock"`                     // 0 = 不限
    Reserved                int        `gorm:"default:0" json:"reserved"`                  // 待支付订单预占数
    Sold                    int        `gorm:"default:0" json:"sold"`                      // 已支付成交数
    PerUserLimit            int        `gorm:"default:0" json:"per_user_limit"`            // 0 = 不限（按 emby_user_id 限购）
    CreatedAt               time.Time  `gorm:"autoCreateTime" json:"created_at"`
    UpdatedAt               time.Time  `gorm:"autoUpdateTime" json:"updated_at"`
    DeletedAt               *time.Time `gorm:"index" json:"deleted_at,omitempty"`
}

func (PaymentProduct) TableName() string { return "payment_products" }
```

### 3.3 `PaymentOrder`（`payment_orders`）

```go
type PaymentOrder struct {
    OrderID                  string     `gorm:"primaryKey;size:64" json:"order_id"`
    // 商品快照（下单时刻冻结，后续改商品不影响历史/在途订单）
    ProductID                string     `gorm:"index;size:64;not null" json:"product_id"`
    ProductName              string     `gorm:"size:128;not null" json:"product_name"`
    ProductType              string     `gorm:"index;size:32;not null" json:"product_type"` // plan_new|plan_renew|permanent|whitelist
    EntitlementSnapshotJSON  string     `gorm:"type:text" json:"entitlement_snapshot_json"` // 冻结 duration_days/group_id/library_scope/allowed_library_ids

    // 归属用户（开号订单在建号完成后回填 EmbyUserID）
    EmbyUserID               string     `gorm:"index;size:128" json:"emby_user_id"`
    EmbyUserName             string     `gorm:"size:128" json:"emby_user_name"`

    // 金额、积分抵扣与渠道（全用 int64 分）
    OriginalAmountCents      int64      `gorm:"not null" json:"original_amount_cents"`       // 商品下单时原价（分）
    PointsUsed               int64      `gorm:"default:0" json:"points_used"`                // 本单预扣/实扣积分数量
    PointsDiscountCents      int64      `gorm:"default:0" json:"points_discount_cents"`      // 积分折抵现金金额（分）
    AmountCents              int64      `gorm:"not null" json:"amount_cents"`                // 实际应付支付宝金额 = OriginalAmountCents - PointsDiscountCents（>= 1 分）
    CashbackGranules         int64      `gorm:"default:0" json:"cashback_granules"`          // 支付发放后按实付 AmountCents 返还的消费积分
    PointsHeld               bool       `gorm:"default:false" json:"points_held"`            // 是否有预扣积分待结算/待释放
    RefundedCents            int64      `gorm:"default:0" json:"refunded_cents"`
    Currency                 string     `gorm:"size:8;default:CNY" json:"currency"`
    Provider                 string     `gorm:"index;size:32;not null" json:"provider"`     // xorpay
    PayType                  string     `gorm:"size:32;not null" json:"pay_type"`           // alipay | native
    ProviderOrderID          string     `gorm:"index;size:128" json:"provider_order_id"`    // XorPay aoid
    PayURL                   string     `gorm:"type:text" json:"pay_url,omitempty"`
    QRCode                   string     `gorm:"type:text" json:"qr_code,omitempty"`

    // 正交双状态机
    PayStatus                string     `gorm:"index;size:24;not null" json:"pay_status"`   // unpaid | paid | expired | closed | partial_refunded | refunded
    GrantStatus              string     `gorm:"index;size:24;not null" json:"grant_status"` // none | pending | done | failed | revoked
    GrantAttempts            int        `gorm:"default:0" json:"grant_attempts"`
    GrantResultJSON          string     `gorm:"type:text" json:"grant_result_json"`         // 非敏感结果快照（新到期日/积分余额/用户名等）
    LastError                string     `gorm:"type:text" json:"last_error,omitempty"`      // 最近一次错误摘要（完整历史见 payment_events）

    // 安全与风控字段
    QueryTokenHash           string     `gorm:"uniqueIndex;size:64;not null" json:"-"`      // sha256(query_token)
    ProvisioningPayloadEnc   string     `gorm:"type:text" json:"-"`                         // AES-256-GCM 加密的开号临时载荷（含密码/邮箱），建号成功或过期后立即清空
    ClientIP                 string     `gorm:"index;size:64" json:"client_ip"`
    VerifySource             string     `gorm:"size:16" json:"verify_source"`               // notify | query | admin
    LatePayment              bool       `gorm:"default:false" json:"late_payment"`          // 是否过期后晚到款
    StockReserved            bool       `gorm:"default:false" json:"stock_reserved"`        // 是否占用了商品 reserved 库存

    // 时间戳
    ExpiresAt                time.Time  `gorm:"index;not null" json:"expires_at"`
    PaidAt                   *time.Time `gorm:"index" json:"paid_at,omitempty"`
    GrantedAt                *time.Time `json:"granted_at,omitempty"`
    CreatedAt                time.Time  `gorm:"autoCreateTime;index" json:"created_at"`
    UpdatedAt                time.Time  `gorm:"autoUpdateTime" json:"updated_at"`
}

func (PaymentOrder) TableName() string { return "payment_orders" }
```

### 3.4 `PaymentEvent`（`payment_events`）

```go
type PaymentEvent struct {
    ID          uint      `gorm:"primaryKey" json:"id"`
    OrderID     string    `gorm:"index;size:64;not null" json:"order_id"`
    // EventType: created | provider_created | notify_received | notify_rejected | query_synced |
    //            paid | late_paid | grant_started | grant_succeeded | grant_failed |
    //            expired | closed | refund_created | refund_succeeded | refund_failed | entitlement_revoked
    EventType   string    `gorm:"index;size:32;not null" json:"event_type"`
    Actor       string    `gorm:"size:64" json:"actor"`          // system | user | xorpay | admin:<name>
    Message     string    `gorm:"type:text" json:"message"`
    PayloadJSON string    `gorm:"type:text" json:"payload_json"` // 原始回调/查询响应/错误详情（仅管理端可见）
    CreatedAt   time.Time `gorm:"autoCreateTime;index" json:"created_at"`
}

func (PaymentEvent) TableName() string { return "payment_events" }
```

### 3.5 `PaymentRefund`（`payment_refunds`）

```go
type PaymentRefund struct {
    ID                string    `gorm:"primaryKey;size:64" json:"id"`
    OrderID           string    `gorm:"index;size:64;not null" json:"order_id"`
    Provider          string    `gorm:"size:32;not null" json:"provider"`
    ProviderOrderID   string    `gorm:"index;size:128" json:"provider_order_id"` // aoid
    AmountCents       int64     `gorm:"not null" json:"amount_cents"`
    Status            string    `gorm:"index;size:24;not null" json:"status"`    // pending | success | failed
    RevokeEntitlement bool      `gorm:"default:true" json:"revoke_entitlement"`
    RevokeResultJSON  string    `gorm:"type:text" json:"revoke_result_json"`
    Reason            string    `gorm:"type:text" json:"reason"`
    Operator          string    `gorm:"size:128" json:"operator"`
    ProviderRaw       string    `gorm:"type:text" json:"provider_raw"`
    CreatedAt         time.Time `gorm:"autoCreateTime;index" json:"created_at"`
    UpdatedAt         time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

func (PaymentRefund) TableName() string { return "payment_refunds" }
```

### 3.6 订单号与令牌规则

- `order_id`：`HG` + `yyMMddHHmmss` + 6 位随机大写字母数字，如 `HG2612221530017K3Q9Z`（20 字符，满足 XorPay `order_id` 唯一性约束）。
- `query_token`：32 字节 `crypto/rand` → base64url（43 字符），库内仅存 `sha256`（唯一索引），仅下单响应返回一次。
- **开号临时载荷加密（`provisioning_payload_enc`）**：
  - 密钥派生：`HKDF-SHA256(jwtSecret / HEXGATE_ENCRYPT_KEY, "hexgate-payment-provisioning-v1")`。
  - 下单时把 `{username, password, email}` 经 AES-256-GCM 加密写入 `provisioning_payload_enc`。
  - 建号完成（`GrantStatus=done`）或订单超时关闭（`PayStatus=expired/closed`）时，事务内将 `provisioning_payload_enc = ""` 彻底清空；`GrantResultJSON` 绝不保存明文密码。

### 3.7 正交状态机与派生展示态

```
支付维度 pay_status:
  unpaid ──(回调/query2)──▶ paid ──(部分退款)──▶ partial_refunded ──(退满)──▶ refunded
    │                         ▲                     │
    └──(到期/取消)──▶ expired ┘ (晚到款: late_payment=true + 告警)
                       / closed

发放维度 grant_status:
  none ──(CAS 抢锁)──▶ pending ──(成功)──▶ done ──(退款回收)──▶ revoked
                          │
                          └──(失败)──▶ failed ──(重试/补偿 CAS)──▶ pending
```

**对外派生展示态 `display_status`（供前端 `/pay` 直接渲染）**：

| `pay_status` | `grant_status` | `display_status` |
| --- | --- | --- |
| `unpaid` | `none` | `pending`（等待支付） |
| `paid` | `none` / `pending` | `paid`（已支付·发放中） |
| `paid` | `done` | `fulfilled`（已完成） |
| `paid` | `failed` | `failed`（已支付·发放失败） |
| `expired` | `none` | `expired`（已过期） |
| `closed` | `none` | `closed`（已关闭） |
| `partial_refunded` / `refunded` | 任意 | `refunded`（已退款） |

**核心不变式**：
1. 所有迁移走带条件 `WHERE` 的数据库 CAS（`RowsAffected == 1`）。
2. `paid` 只能由 `unpaid` 或 `expired` 迁入；已 `paid` / `partial_refunded` / `refunded` 再次收到回调 → 幂等记录事件并立即返回 `200 ok`。
3. 发放只允许 `pay_status == paid && grant_status IN (none, failed)` 时通过 CAS `grant_status → pending` 进入。
4. 退款累计 `refunded_cents + req.AmountCents <= amount_cents`。
5. 库存预占 `stock_reserved == true` 时：支付成功事务转实扣（`reserved-1, sold+1, stock_reserved=false`）；过期/关闭事务释放（`reserved-1, stock_reserved=false`），永不重复扣减或负数。
6. 积分抵扣预扣 `points_held == true` 时：下单事务原子预扣 `points_used`（防多单并发一分多花），抵扣上限严格受 `max_points_discount_pct` 约束且保证实付 `amount_cents >= 1` 分；过期/关闭事务自动退还预扣积分（`unhold:{order_id}`，`points_held=false`）；支付发放成功后按**实付 `amount_cents`** 触发消费返积分与好友首单 10% 返利；管理员退款同步退还实扣积分并扣回该单发放的返利积分。

---

## 4. 套餐分类、库存与定价

### 4.1 商品类型与前端左侧边栏对应

| `product_type` | 左侧边栏标题 | 下单身份要求 | 发放动作 |
| --- | --- | --- | --- |
| `plan_renew` | 会员续费 | 现场核验 Emby 账密 | `expires_at = max(now, 原到期) + duration_days` |
| `permanent` | 永久买断 | 现场核验 Emby 账密 | `SetExpiry(nil, true)` |
| `plan_new` | 新用户开号 | **全程免登录**（填写期望账密） | `provisionEmbyUser` 自动建号 + 设权限模板 + 设到期 |
| `whitelist` | 白名单 | 现场核验 Emby 账密 | 永久 + 加入 `group_id` 分组 + `notifyRedir302PoolReload()` |

### 4.2 定价与 XorPay 手续费硬约束

- 渠道官方手续费 **0.38%**（支付宝即时到账 / 微信 T+1 到银行卡）
- XorPay 平台手续费：体验版 1.2% / 基础版 1.0% / 标准版 0.8% / 高级版 0.6%（从 XorPay 预充余额扣，余额不足返回 `fee_error`）
- 平台套餐月费：0 / 10 / 30 / 60 元；支付宝单笔限额 **1000.00 元**、单日 **50000 元**；30 天无交易权限会被回收
- 硬约束：
  - 商品保存时校验 `price_cents >= 1` 且支付宝通道上限 `<= 100000`（超限告警并阻止上架到支付宝）
  - 金额全程使用 `int64` 分；`centsToYuan` 采用整数除法拼串，杜绝浮点误差
  - 服务端只认 `PaymentProduct.PriceCents`，忽略任何客户端价格字段

### 4.3 预置商品模板（可选一键初始化）

| ID | 名称 | `product_type` | 价格 | 权益 |
| --- | --- | --- | --- | --- |
| `month_30` | 月度会员 | `plan_renew` | ¥15.00 | 30 天 |
| `quarter_90` | 季度会员 | `plan_renew` | ¥40.00 | 90 天 |
| `year_365` | 年度会员 | `plan_renew` | ¥138.00 | 365 天 |
| `perm_1` | 永久会员 | `permanent` | ¥398.00 | 永久 |
| `new_month_30` | 新用户开号 · 月度 | `plan_new` | ¥15.00 | 自动开号 + 30 天 |

---

## 5. XorPay 接入（`internal/payment`）

### 5.1 通道接口抽象（`internal/payment/provider.go`）

```go
type Provider interface {
    Name() string
    CreateOrder(ctx context.Context, req CreatePayRequest) (*CreatePayResponse, error)
    QueryOrder(ctx context.Context, orderID string) (*QueryPayResponse, error)
    VerifyNotify(form url.Values) (*NotifyPayload, error)
    Refund(ctx context.Context, aoid string, amountCents int64) (*RefundResponse, error)
}
```

后续接微信 `native`、易支付或 Stripe 时，只需新增一个 `Provider` 实现和对应回调解析器，订单状态机、发放服务、库存、前端完全不动。

### 5.2 配置结构（`gcfg.PaymentConfig`，落 `data/config.yaml`）

```yaml
payment:
  enabled: false
  provider: xorpay
  support_contact: ""              # 展示在 /pay 页脚（XorPay 风控要求有客服联系方式）
  xorpay:
    aid: ""
    app_secret: ""                 # GET 时脱敏为 app_secret_set: true；更新时留空不改
    pay_type: "alipay"             # alipay | native
    api_base: "https://xorpay.com"
    notify_base_url: ""            # 为空回退系统公网地址；不可达将收不到回调
    default_expire_seconds: 1800   # 推荐 30 分钟（XorPay 允许 300 ~ 7200，避免库存长占）
    query_interval_seconds: 60     # 定时 query2 兜底间隔
  order_pending_limit: 3           # 单用户/单 IP 同时 unpaid 订单上限
  rate_limit_per_ip_per_min: 10    # 下单限流
  min_amount_cents: 100
  max_amount_cents: 100000
  refund_enabled: true
```

> 相对 v1.0 的调整：`default_expire_seconds` 默认建议改为 `1800`（30 分钟，可配至 7200），减少限量商品的 `reserved` 占用时间；同时新增 `support_contact` 供 `/pay` 公开页展示。

### 5.3 XorPay 签名与接口协议

> 签名规则均为**纯 value 拼接**（不含 key 名、不含 `+`、小写 hex MD5）：

1. **下单** `POST {api_base}/api/pay/{aid}`（`application/x-www-form-urlencoded`）
   - 参数：`name`, `pay_type`, `price`（元，2位小数）, `order_id`, `notify_url`, `[order_uid]`, `[more]`, `[expire]`, `sign`
   - `sign = md5(name + pay_type + price + order_id + notify_url + app_secret)`
   - 响应：`{status: "ok", aoid, info: {qr}, expire_in}`；移动端拉起支付宝：`alipays://platformapi/startapp?appId=20000067&url={urlEncode(info.qr)}`
   - 异常码映射：`fee_error`（XorPay 余额不足，立即告警管理员）、`order_exist`、`sign_error`、`app_off`
2. **异步回调** `POST /api/public/pay/callback/xorpay`（`application/x-www-form-urlencoded`）
   - 字段：`aoid`, `order_id`, `pay_price`, `pay_time`, `[more]`, `[detail]`, `sign`
   - `sign = md5(aoid + order_id + pay_price + pay_time + app_secret)`（使用 `subtle.ConstantTimeCompare`）
   - 返回非 200 时 XorPay 会按 1/2/4/16/64/300 分钟重试 6 次；因此回调只做 **验签 → 金额比对 → CAS 入账 → 写事件 → 异步触发发放**，**立刻返回 `200 ok`**
3. **主动查询兜底** `GET {api_base}/api/query2/{aid}?order_id={order_id}&sign={md5(order_id+app_secret)}`
   - 状态：`not_exist` | `new` | `payed` | `fee_error` | `success` | `expire`
   - `payed` / `success` 时走与回调完全相同的 `MarkPaidCAS` + 发放路径（标 `verify_source=query`）
4. **退款** `POST {api_base}/api/refund/{aoid}`（`application/x-www-form-urlencoded`）
   - 字段：`price`（元，2位小数）, `sign = md5(price + app_secret)`（单笔订单最多 50 次）

---

## 6. 端到端业务流程

### 6.1 免登录公开访问原则

- `/pay` 与 `/pay/order/:orderId` 是**完全公开路由**，不要求登录即可打开浏览分类与套餐。
- **新用户开号（`plan_new`）**：全程免登录，选套餐 → 填期望用户名/密码/可选邮箱 → 预检用户名未占用 → 下单 → 扫码 → 自动建号 → 凭 `query_token` 查看结果。
- **老用户续费 / 永久 / 白名单**：浏览免登录，点到第 2 步才现场填 Emby 账密做一次 `AuthenticateByName` 核身（验证完即丢弃、不落库）。

### 6.2 下单前预检（避免白收钱）

在调用 XorPay 创建支付单之前，服务端必须先完成全部前置校验：
1. IP 限流 + 单 IP/单用户 `unpaid` 订单数量检查（超限 429）。
2. 商品存在、未删除、`enabled == true`、金额在 `[min_amount_cents, max_amount_cents]`。
3. **业务预检**：
   - `plan_new`：校检用户名正则（2–40 位），查 Emby 确认用户名**尚未存在**且不存在同用户名在途 `unpaid` 订单。
   - `plan_renew` / `permanent` / `whitelist`：IP 防爆破限流后调用 `emby.AuthenticateByName`，获取真实 `emby_user_id`；若 `plan_renew` 且用户已 `never_expires == true`，直接拒绝下单（避免重复付费）。
   - `PerUserLimit > 0`：检查该用户已付订单数是否超限。
4. 若 `Stock > 0`：CAS 预占库存 `reserved = reserved + 1 WHERE id = ? AND (sold + reserved) < stock`（若后续调 XorPay 失败，立即回滚 `reserved - 1`）。

### 6.3 发放服务 `GrantService.Fulfill(ctx, orderID)`

```
1. CAS 抢锁：UPDATE payment_orders
             SET grant_status='pending', grant_attempts=grant_attempts+1
             WHERE order_id=? AND pay_status='paid' AND grant_status IN ('none','failed')
             （RowsAffected == 0 则幂等退出）
2. 写 payment_events (grant_started)
3. 按 product_type + entitlement_snapshot_json 执行副作用：
   - plan_new : 解密 provisioning_payload_enc → provisionEmbyUser（建号→设库策略→入分组→UpsertLogin→SetExpiry，任一步失败自动 DeleteUser 回滚）
   - plan_renew: 读 EmbyUserAccount（无则 UpsertLogin）→ base=max(now, expires_at) → SetExpiry(base+days, false)（若账号因过期被禁用则尝试重新启用）
   - permanent : SetExpiry(nil, true)
   - whitelist : SetExpiry(nil, true) + AddMember(group_id) + notifyRedir302PoolReload()
4. 成功：事务内更新 grant_status='done', grant_result_json=..., granted_at=now,
         provisioning_payload_enc=''（立即焚毁密文）, 写 payment_events(grant_succeeded)
   失败：更新 grant_status='failed', last_error=..., 写 payment_events(grant_failed),
         推送管理员告警（notification.Sender）
```

### 6.4 定时兜底与库存回收 `Reconciler`

后台每 `query_interval_seconds`（默认 60s）运行一次：
1. **超时收口**：扫描 `pay_status='unpaid' AND expires_at < now`：
   - 先调 `query2` 做最后一次确认（防刚好支付成功但回调延迟）；
   - 若确认未付：事务内 CAS `pay_status='expired'` + 清空 `provisioning_payload_enc` + 若 `stock_reserved` 则 `reserved - 1` + 写 `payment_events(expired)`。
2. **丢回调补单**：扫描 `pay_status='unpaid' AND created_at < now-60s AND expires_at >= now` 的在途单，批量 `query2` 校准，已付则自动入账并发放。
3. **失败自动补偿**：扫描 `pay_status='paid' AND grant_status='failed' AND grant_attempts < 5` 的订单，按退避间隔（1m / 5m / 15m / 60m）自动重试发放；满 5 次仍失败则停止自动重试并告警人工处理。

---

## 7. API 设计

### 7.1 公开接口（`/api/public/pay`，免登录）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/public/pay/products` | 返回 `{pay_enabled, support_contact, categories, data}`（仅 `enabled && 未删除`，直接驱动前端左侧边栏） |
| POST | `/api/public/pay/orders` | 创建订单（含前置校验与库存预占），返回 `order_id / query_token / qr / alipays_deeplink / expire_at` |
| GET | `/api/public/pay/orders/:order_id?token=` | 查询状态（含 `pay_status`、`grant_status`、`status` 派生展示态、`grant_result`） |
| POST | `/api/public/pay/orders/:order_id/refresh?token=` | 主动触发 `query2` 校准（单单限流 1 次 / 10s） |
| POST | `/api/public/pay/callback/xorpay` | XorPay 表单回调入口 |

### 7.2 可选用户态接口（`/api/pay`，独立 `payUserAuthMiddleware`，M5 可选）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/api/public/pay/auth` | `{username, password}` → 验 Emby 账密 → 短时 JWT（`role=user`, `emby_user_id`, 15 分钟） |
| GET | `/api/pay/me/orders` | 我的订单列表 |
| GET | `/api/pay/me/summary` | 我的到期时间 + 积分余额 |

### 7.3 管理端接口（`/api/admin/pay`，全部 `adminOnly`）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET / POST / PUT / DELETE | `/api/admin/pay/products[/:id]` | 商品增删改查（软删、排序、库存） |
| POST | `/api/admin/pay/products/seed` | 一键初始化默认示例套餐（仅空库或手动触发） |
| GET | `/api/admin/pay/orders` | 统一单表分页筛选（`product_type / pay_status / grant_status / q / from / to / page`） |
| GET | `/api/admin/pay/orders/:order_id` | 订单详情（含 `events` 完整时间线、`refunds`、`entitlement_snapshot`） |
| POST | `/api/admin/pay/orders/:order_id/resync` | 调 `query2` 手动校准 |
| POST | `/api/admin/pay/orders/:order_id/retry-grant` | 重试发放（`grant_status=failed`） |
| POST | `/api/admin/pay/orders/:order_id/close` | 手动关闭未支付订单并释放预占库存 |
| POST | `/api/admin/pay/orders/:order_id/refund` | `{amount_cents, reason, revoke_entitlement}` 发起退款（全额/部分） |
| GET | `/api/admin/pay/stats?days=7` | GMV、实收、退款额、转化漏斗、分类/商品销量 |
| GET / PUT | `/api/admin/pay/settings` | 专属支付配置读写（`app_secret` 脱敏与留空保留） |
| POST | `/api/admin/pay/settings/test` | 通道联通性与 `notify_base_url` 可达性自检 |

---

## 8. 安全与风控矩阵

| 风险 | 防护措施 |
| --- | --- |
| 客户端篡改价格 | 只传 `product_id`，价格与权益快照一律服务端读取 |
| 伪造回调 | `VerifyNotify` + `subtle.ConstantTimeCompare`；拒绝空 `sign`；限制 body ≤ 64KB；验签失败写 `payment_events(notify_rejected)` 返回 400 |
| 回调金额篡改 | `yuanToCents(pay_price) == order.AmountCents`，不等则拒绝入账、告警并保留原始报文到 `payment_events` |
| 并发重放 / 重复发放 | `pay_status` CAS + `grant_status` CAS 双保险；充值写积分与流水同事务 |
| 刷单锁死限量库存 | IP 限流 + 单 IP/用户 pending 上限 + 30 分钟默认过期自动 `reserved - 1` 释放 |
| 订单枚举 | 20 位含随机尾号 + 强随机 `query_token`（库内仅存 sha256），错误/缺失统一返回 404 |
| Emby 密码爆破 | 核身前 IP 限流（10 次 / 5 分钟 + 失败退避），续费密码绝不落库、不进日志 |
| 开号密码落库风险 | AES-256-GCM 密文存入 `provisioning_payload_enc`，建号完成或订单过期立即清空 |
| 后台越权 | `/api/admin/pay/*` 严格 `adminOnly`；`app_secret` 永不明文下发 |

---

## 9. 前端页面规划

- **公开购买页 `/pay`**（免登录，已出交互原型 [pay-page-prototype.html](file:///Volumes/Toshiba/mywork/Hexgate/docs/prototypes/pay-page-prototype.html)）：
  - **视觉规范**：扁平单层结构，**禁止大卡片套小卡片**；套餐页左侧分类导航与右侧套餐卡直接铺在页面底色上，扫码页采用左右平级双卡。
  - **文案克制**：面向用户界面**不暴露底层支付服务商与技术术语**（不出现 XorPay、支付宝当面付、aoid、回调等文案），仅在扫码区提示使用支付宝扫码，页脚只留客服联系方式。
  - 第 1 步采用**左侧分类边栏（会员续费 / 永久买断 / 新用户开号）+ 右侧当前分类套餐卡**，窄屏自动折叠为顶部横向标签栏。
  - 第 2 步按商品类型动态展示「新用户开号表单」或「老用户 Emby 核身表单」；老用户核身通过后支持可选勾选**积分抵扣打折**（展示可用积分、最高抵扣百分比上限、折后实付与预计返还积分）。
  - 第 3 步展示二维码、倒计时、折后实付金额（及预扣积分提示）、移动端拉起支付宝按钮、3s 轮询状态。
  - 第 4 步按订单类型渲染权益结果页（含发放失败提示、超时重下单与预扣积分自动退还提示、本次消费返积分到账明细）。
- **订单状态页 `/pay/order/:orderId?token=...`**：支持收藏/分享链接继续查单与展示处理进度时间线。
- **管理端支付模块**（挂在 `EmbyHub` 页签或独立 `/pay-admin`）：
  - 套餐管理（按分类分组、编辑卖点与权限模板、库存/预占/销量展示）
  - 统一订单列表 & 详情抽屉（完整 `payment_events` 时间线、一键 resync / 重试发放 / 退款）
  - 营收统计看板 & 专属支付设置页（这里面向管理员展示 XorPay 配置、费率/余额提示与通道测试按钮）

---

## 10. 实施里程碑与验收标准

| 阶段 | 交付内容 | 验收标准 |
| --- | --- | --- |
| **M1 通道与金额层** | `internal/payment/provider.go`、`xorpay.go`、`amount.go`、`crypto.go`（AES-GCM 载荷加解密） | 单测覆盖 MD5 固定向量、元↔分边界、AES-GCM 往返；0.01 元真单调通 XorPay |
| **M2 模型清理与数据层** | 移除 4 张死表模型；新增 4 张 `Payment*` 模型 + `schema_repair.go` 注册；`order_store.go`（全 CAS + 库存预占释放） | 并发单测：双协程同时 `MarkPaidCAS` / `ReserveStock` / `ReleaseExpired` 严格原子，无超卖无负库存 |
| **M3 发放服务与核身** | `emby_invites.go` 抽出 `provisionEmbyUser`；`grant.go` 实现 5 类商品发放 + 开号回滚 + 密文焚毁 | Mock Emby 单测：续费（含已过期用户）、永久、白名单、充值幂等、建号失败回滚、密文清空全通过 |
| **M4 公开与管理 API** | `pay_public.go`（含回调）、`pay_admin.go`（含 `/settings` 专属读写）、限流与预检 | httptest：改价无效、验签失败 400、金额不符 400、重复回调 200 不重复发放、token 错误 404、管理端 CRUD 与统计 |
| **M5 兜底对账与退款** | `pay_reconcile.go`（60s `query2` 补单 + 过期释放库存 + 失败退避重试）+ 退款与权益回收 | 单测：晚到款标 `late_payment`、过期自动释 `reserved`、部分/全额退款及到期/积分回退 |
| **M6 前端交付** | `/pay`（按侧边栏原型落 React）、`/pay/order/:orderId`、管理端支付页签 | PC 扫码 + 手机跳转 + 管理端配置/订单时间线/退款全链路手测通过 |
| **M7 联调与上线** | 灰度开关 `payment.enabled`、公网回调自检、小额 3 笔真单验收（成功 / 超时 / 重复回调） | 全链路 `payment_events` + `hexlog` 可追溯 |

---

## 11. 预计新增与修改文件清单

| 类型 | 路径 | 说明 |
| --- | --- | --- |
| 修改（清理 + 新增） | `internal/database/models.go` | 移除 4 张零引用死表模型；新增 `PaymentProduct`、`PaymentOrder`、`PaymentEvent`、`PaymentRefund` |
| 修改 | `internal/database/schema_repair.go` | 同步替换 `currentSchemaModels()` 注册列表 |
| 新增 | `internal/payment/provider.go`、`xorpay.go`、`amount.go`、`crypto.go` | 支付通道抽象、XorPay 客户端、分↔元、临时载荷加解密 |
| 新增 | `internal/payment/store.go`、`service.go`、`grant.go`、`reconciler.go` | 单表 CAS 存储、库存预占、下单编排、5 类发放、定时兜底 |
| 修改 | `internal/gcfg/config.go`、`data/config.example.yaml` | 新增 `PaymentConfig` 与示例配置 |
| 修改 | `internal/server/emby_invites.go` | 抽出可复用的 `provisionEmbyUser` |
| 新增 | `internal/server/pay_public.go`、`pay_admin.go` | 公开购买/回调 API + 管理端商品/订单/退款/设置 API |
| 修改 | `internal/server/router.go`、`auth.go` | 注册路由，按需新增独立 `payUserAuthMiddleware` |
| 新增 | `frontend/src/pages/Pay.tsx`、`PayOrder.tsx`、`frontend/src/features/pay/*` | 公开购买页（侧边栏分类版）+ 管理端支付页签 |
| 修改 | `frontend/src/App.tsx`、`frontend/src/pages/EmbyHub.tsx` | 挂载免登录 `/pay` 路由与管理端入口 |
