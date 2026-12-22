# Hexgate 积分经济与用户中心（`/my`）设计方案

> 版本：v2.0（按精简防刷规则定稿；与 [payment-system-design.md](./payment-system-design.md) v2.2 独立存储、按事件与抵扣接口联动）
> 入口：普通用户中心 `/my`（Emby 账密登录，独立 `role=user` 会话）
> 原则：**砍掉挂机刷分渠道，只保留 4 个干净的积分来源与 5 个高价值的消耗/保号/打折闭环**；所有参数由管理端配置。

---

## 0. 核心定位：如何与现金支付 `/pay` 协同闭环

| 维度 | 现金支付 `/pay` | 用户中心与积分 `/my` |
| --- | --- | --- |
| 访问方式 | **免登录**直达（老用户核身后可勾选积分抵扣） | Emby 账密登录（独立短时 JWT，不碰管理员权限） |
| 核心定位 | 主力收银台（开号 / 续费 / 永久） | 每日留存、到期积分保号、封号自助解封、扩容特权、返利与红包 |
| 资金与积分联动 | ① 付款时可用积分抵扣（上限百分比）；② 付款成功后按**现金实付**返积分；③ 好友首单返邀请人实付 10% 等值积分 | 积分换天数、到期每日扣分保号（上限 30 天）、积分解封、账号扩容 |
| 数据表隔离 | `payment_products` / `payment_orders` / `payment_events` / `payment_refunds` | `wallet_transactions` / `checkin_records` / `points_shop_items` / `points_redeem_orders` / `points_coupons` |

> **关键防线**：
> 1. **不做「看剧/观影挂机赚积分」**：避免挂机刷分导致积分通胀贬值。
> 2. **现金抵扣与返利严格分离**：用积分抵扣掉的部分**不再重复计算消费返积分**，且单笔现金订单积分抵扣设置最高百分比上限（默认 20%~30% 可配）。

---

## 1. 积分获取方式（Earn — 仅保留 4 个干净可控渠道）

### 1.1 每日签到 + 连续签到奖励
- **日常签到**：用户在 `/my` 每日点击签到，发放基础积分（如固定 `5` 分或随机 `5 ~ 10` 分，按站点时区自然日唯一去重）。
- **连签阶梯奖励**：连续签到 7 天额外 `+20`、14 天 `+45`、30 天 `+100`；断签后连签天数归零。
- **可选付费加权**：处于有效会员期（非保号扣分期）或永久会员可配置 `1.2x` 签到倍率。

### 1.2 消费返积分（与 `/pay` 支付成功联动）
- 当 `payment_orders` 支付成功并完成权益发放时，按**现金实付金额 `amount_cents`**（不含积分抵扣部分）自动返还积分：
  - 示例汇率：`10 积分 = ¥1.00`，若配置 `cashback_rate_pct = 5`（即返 5% 等值积分），实付 ¥100 返 `50` 积分（公式：`floor(amount_cents * cashback_rate_pct * points_per_yuan / 10000)`）。
- **退款联动**：全额/部分退款时，按对应 `related_id = order_id` 扣回已发放的消费返积分（余额不足扣至 0 并记录欠额，不阻断退款）。

### 1.3 好友首次现金付费返实付 10% 等值积分（依托 `EmbyInvite.InviterEmbyUserID`）
- 老用户在 `/my` 分享个人邀请码（或生成新邀请码），好友通过邀请码注册并建立绑定关系 `inviter_emby_user_id`。
- 当该好友在 `/pay` **首次完成现金付费**且发放成功时，系统按好友该笔订单的**现金实付金额 `amount_cents` 的 10% 等值积分**自动发放给邀请人：
  - 示例：按 `10 积分 = ¥1.00`，好友首次实付 ¥138 年卡 → 邀请人获得 `138` 积分（等值 ¥13.80）。
- **防刷护栏**：
  - 仅限被邀人**首次**现金成交订单触发一次（`idempotency_key = invite_first_pay:{invitee_uid}`）；
  - 自邀自买拦截（同账号 / 同 Emby 绑定邮箱禁止）；
  - 若好友首单发生退款，同步扣回邀请人该笔返利积分。

### 1.4 运营空投 / 红包
- **管理端空投**：支持对单个用户、指定用户组或全服发放节日/补偿积分（写明运营备注，进入流水）。
- **口令红包**：
  - 管理员可生成限量活动口令码（如 `HEX2026`，限量 N 份、每人限领 1 次、固定或随机金额）；
  - 可选开启用户发口令红包（从自有余额扣除面额 + `5%` 手续费打包成口令，防小号零成本倒卖）。

---

## 2. 积分消耗与核心玩法（Burn — 5 大机制闭环）

### 2.1 积分换天数（直接续期）
- 在 `/my` 积分商城用积分直接兑换 Emby 有效期天数（如 `100 分换 7 天`、`380 分换 30 天`），立即顺延 `EmbyUserAccount.ExpiresAt = max(now, ExpiresAt) + N 天`。
- 若账号当前处于「到期扣分保号期」，兑换天数后立即退出保号期并清零 `grace_deducted_days = 0`。

### 2.2 账号到期后每日自动扣积分保号（最多扣 30 天，扣完封号）
这是区别于普通站点「到期一刀切」的核心留存机制：

```
会员有效 (expires_at > now)
    │  自然到期
    ▼
进入积分保号期（每日定时任务执行一次）
    ├─ 条件检查 A：grace_deducted_days < max_grace_days (默认 30)
    └─ 条件检查 B：granules >= daily_grace_cost (默认 15 积分/天)
         │
         ├─ A、B 均满足 ──▶ 原子扣减 daily_grace_cost 积分
         │                   grace_deducted_days += 1
         │                   写流水 (type=grace_deduct, idempotency_key=grace:{uid}:{date})
         │                   维持 Emby 正常播放，第 25 天起推送续费提醒
         │
         └─ A 或 B 任一不满足（积分不够扣 / 已扣满 30 天）
                             │
                             ▼
                     自动触发封号（停用 Emby 账号）
                     - Emby UpdateUserPolicy(IsDisabled = true)
                     - 写入 EmbyUserBanState (ban_reason = "expired_grace_exhausted")
                     - 发送通知：提示用户前往 /my 积分解封或 /pay 现金续费
```

- **核心约束**：
  1. 每日扣分点数 `daily_grace_cost` 与上限天数 `max_grace_days`（默认 **30 天**）均可由管理端配置。
  2. 永久会员 / 白名单用户组**永不进入**到期扣分逻辑。
  3. 每天每账号严格按 `grace:{uid}:{YYYY-MM-DD}` 幂等，定时任务重跑不会重复扣分。
  4. 只要用户在保号期内通过 `/pay` 现金续费或商城「积分换天数」使 `expires_at > now`，立即重置 `grace_deducted_days = 0`。

### 2.3 积分解封账号
- **适用范围**：仅限因「到期扣完积分 / 扣满 30 天」被自动封号的账号（`ban_reason == "expired_grace_exhausted"`）。**管理员手动违规封禁（如恶意分享、盗号、多端倒卖）禁止通过积分解封**。
- **解封机制**：
  - 被封用户仍可登录 `/my`（仅封 Emby 播放权限，不封 `/my` 自助中心）；
  - 消耗 `unban_cost` 积分（如默认 `150` 积分，可配置）一键解封；
  - 事务内原子执行：扣减积分 → 清零 `grace_deducted_days = 0` → 清除 `EmbyUserBanState` → 调用 Emby `UpdateUserPolicy(IsDisabled = false)` → **附赠 `unban_buffer_days`（默认 3 天）或将 `expires_at` 设为 `now + 3 天`**，防止刚解封次日定时任务又因过期再次扣分/封号；
  - 若用户在封号状态下直接去 `/pay` 完成现金续费，支付发放成功后同样自动触发解封并清零 `grace_deducted_days = 0`。

### 2.4 账号扩容特权
| 特权项 | 底层落点 | 说明 |
| --- | --- | --- |
| **并发设备 / IP 限额扩容（临时/永久）** | `EmbyUserAccount.IPThreshold` | 例如默认 2 台设备，兑换「30 天 +1 并发设备（120 分）」或「永久 +1 并发设备（500 分）」 |
| **高码率 / 4K 专属库扩容** | `EmbyUserGroupMember` + 定时过期移出 | 兑换 7 天 / 30 天高阶媒体库分组权限，到期后台自动移出 |
| **邀请名额扩容（生成邀请码）** | `EmbyInvite`（已有 `CostGranules`） | 老用户消耗积分（如 200 分）生成个人邀请码，邀请好友还能拿好友首单 10% 返利 |

### 2.5 现金付款时积分抵扣打折（与 `/pay` 联动，设上限百分比）
- **使用场景**：老用户在 `/pay` 购买续费 / 永久买断套餐，验证 Emby 身份后（或从已登录的 `/my` 跳转带入会话），页面展示当前可用积分，可勾选「使用积分抵扣」。
- **定价与上限规则**：
  - 换算比例可配：`points_per_yuan`（默认 `10 积分 = ¥1.00`，即 1 积分 = 10 分）；
  - **单笔最高抵扣比例**：`max_points_discount_pct`（默认 `20%` 或 `30%`，服务端硬上限 ≤ 50%）；
  - 实际可抵扣上限：`max_discount_cents = min(floor(original_amount_cents * max_points_discount_pct / 100), original_amount_cents - 1)`（保证支付宝实付 ≥ ¥0.01）；
  - `actual_points_used = min(requested_points, user_granules, floor(max_discount_cents * points_per_yuan / 100))`；
  - `points_discount_cents = floor(actual_points_used * 100 / points_per_yuan)`；
  - `amount_cents（应付现金）= original_amount_cents - points_discount_cents`。
- **预扣（Hold）与回退（Unhold）生命周期**：
  1. **下单瞬间**：数据库事务内原子预扣 `actual_points_used`（`wallet_transactions.type = "order_points_hold"`，`idempotency_key = "hold:{order_id}"`），确保同一用户的积分无法在多个待支付订单里被「一分多花」。
  2. **订单过期 / 用户取消 / 管理员关闭**：自动全额退还预扣积分（`type = "order_points_refund"`，`idempotency_key = "unhold:{order_id}"`）。
  3. **支付成功发放**：预扣积分正式消耗，同时仅针对**现金实付 `amount_cents`** 发放消费返积分与好友首单 10% 返利。
  4. **管理员退款**：除退还现金外，同步退还该笔订单实扣的 `points_used`，并扣回该单发放的消费返积分与邀请返利。

---

## 3. 防作弊与经济平衡护栏

1. **统一原子记账与幂等键**：
   - 所有积分增减统一经过 `EconomyService.AdjustGranules(ctx, AdjustRequest)`：
     ```sql
     UPDATE emby_user_accounts
     SET granules = granules + ?
     WHERE emby_user_id = ? AND granules + ? >= 0
     ```
   - `wallet_transactions.idempotency_key` 建唯一索引：
     - 签到：`checkin:{uid}:{YYYY-MM-DD}`
     - 到期日扣：`grace:{uid}:{YYYY-MM-DD}`
     - 消费返分：`cashback:{order_id}`
     - 好友首单返利：`invite_first_pay:{invitee_uid}`
     - 下单预扣 / 退还：`hold:{order_id}` / `unhold:{order_id}`
     - 积分解封：`unban:{uid}:{ban_id}`
2. **封号解封隔离**：`EmbyUserBanState` 区分 `ban_reason`（`expired_grace_exhausted` vs `admin_manual` / `abuse`），杜绝违规账号花钱/花分绕过封禁。
3. **抵扣与返利隔离**：积分抵扣额不计入消费返积分与好友首单返利基数，从根源消除「打折套返利」循环。
4. **通胀监控（管理端）**：统计近 7/30 日总发行量、总消耗量（拆解：换天数 / 到期代扣 / 解封 / 扩容 / 现金抵扣）、全服人均余额与处于保号期/封号态账号数。

---

## 4. 数据模型变更清单

| 表名 | 状态 | 核心字段 / 变更 |
| --- | --- | --- |
| `emby_user_accounts` | 复用 + 补列 | 已有 `granules`、`checkin_streak`、`last_checkin_date`、`ip_threshold`、`expires_at`；新增 **`grace_deducted_days`（int，默认 0）**、**`grace_started_at`（*time.Time）** |
| `emby_user_ban_states` | 复用 + 核对 | 明确 `ban_reason` 枚举：`expired_grace_exhausted`（可积分解封） / `admin_manual` / `ip_abuse`（不可积分解封） |
| `wallet_transactions` | 复用 + 补列 | 新增 `idempotency_key`（`uniqueIndex`）、`related_order_id`（索引，便于退款联动追溯） |
| `checkin_records` | 复用已有 | `(emby_user_id, checkin_date)` 联合唯一索引 |
| `points_shop_items` | **新增** | 积分兑换目录（`item_type`: `renew_days` / `ip_boost_temp` / `ip_boost_perm` / `group_trial` / `invite_code` / `unban_pack`） |
| `points_redeem_orders` | **新增** | 积分兑换记录与临时扩容到期自动回退任务 |
| `points_coupons` | **新增** | 运营空投口令码 & 用户群口令红包 |
| `economy_settings` | 复用已有 | 存储签到梯度、返积分比例、好友首单 10%、`daily_grace_cost`、`max_grace_days(30)`、`unban_cost`、`unban_buffer_days`、`points_per_yuan`、`max_points_discount_pct` |

---

## 5. 页面结构与管理端配置

### 5.1 用户中心 `/my`（原型 [my-portal-prototype.html](./prototypes/my-portal-prototype.html)）
- **概览**：Emby 账号状态（支持清晰区分「正常有效 / 到期扣分保号中 X/30 天 / 已封号」）、到期倒计时或保号扣分进度条、被封号时的一键「积分解封」横幅、每日签到 + 7 天连签进度条、积分获取规则卡片。
- **积分商城**：按「全部 / 积分换天数 / 账号扩容特权 / 封号解封」筛选，支持实时兑换并写流水。
- **我的邀请**：个人邀请码生成（200 分）与列表，明确展示「好友首次现金付费返实付 10% 等值积分」与历史返利记录。
- **空投 / 红包**：输入活动或好友口令领取积分 + 发口令红包（含 5% 手续费）。
- **积分明细**：按「全部 / 仅收入 / 仅支出」筛选，覆盖签到、消费返分、好友返利、到期保号日扣、解封、扩容、现金抵扣预扣/退还。
- **我的订单**：展示历史现金订单（含原价、积分抵扣额、实付、返还积分），一键跳转 `/pay` 续费。

### 5.2 管理端积分商城与运营后台（原型 [pay-admin-prototype.html](./prototypes/pay-admin-prototype.html)）
在管理端侧边栏「积分运营」分组下提供完整后台配置能力，对应独立管理 API：

| 页面 / 能力 | 管理 API | 说明 |
| --- | --- | --- |
| **积分商城管理** | `GET/POST/PUT/DELETE /api/admin/points/items` | 管理 `points_shop_items` 全部积分套餐：类型（`renew_days` / `ip_boost_temp` / `ip_boost_perm` / `group_trial` / `unban_pack` / `invite_code`）、消耗积分、天数/扩容值/目标 Emby 分组、库存与单人限购、上下架开关 |
| **运营空投发放** | `POST /api/admin/points/airdrop` | 支持指定 Emby 用户名单发或全服有效用户批量空投，附备注并写入 `wallet_transactions` |
| **活动口令红包** | `GET/POST/PUT /api/admin/points/redpackets` | 创建/启停限量活动口令码（单份积分、总份数、已领统计、过期时间） |
| **兑换与回收记录** | `GET /api/admin/points/redeems` | 查看近期商城兑换、积分解封、空投流水以及临时扩容（IP+1 / 4K 分组）到期自动回收状态 |
| **规则与保号参数** | `GET/PUT /api/admin/points/settings` | 配置现金下单积分抵扣上限 %、汇率、消费返分 %、好友首单 10%、到期保号日扣点数与 30 天上限、解封所需积分 |

---

## 6. 分期落地建议

| 阶段 | 范围 | 依赖 |
| --- | --- | --- |
| **Phase 1（支付主链路）** | 清理 4 张死表 + `payment_*` 4 表（预留积分抵扣字段）+ XorPay + 免登录 `/pay` + 管理端支付台 | 无，可立即开工 |
| **Phase 2A（签到 + 保号封号解封 + 商城）** | 普通用户 `/my` 登录态 + 每日签到/连签 + 积分换天数 + 到期日扣保号定时任务（30 天上限自动封号）+ 积分解封 + 账号扩容 | 依赖 Phase 1 |
| **Phase 2B（现金抵扣 + 返利 + 红包空投）** | `/pay` 下单积分抵扣（Hold/Unhold）+ 消费返积分 + 好友首次现金付费 10% 返利 + 运营空投/口令红包 + 管理端经济统计 | 依赖 Phase 2A |
