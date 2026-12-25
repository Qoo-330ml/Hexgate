//! User Economy & Portal Service:
//! - Daily check-in with streak bonus
//! - Atomic wallet granules ledger (via `Store::apply_wallet_delta`)
//! - Points shop CRUD, seeding & redemption
//! - Red-packet coupons, self-unban, admin airdrop, settings & grace pass

use std::collections::BTreeMap;

use chrono::Utc;
use hexgate_core::{HexError, Result};
use hexgate_db::{EmbyUserAccountRow, Store};
use serde::{Deserialize, Serialize};
use sqlx::FromRow;
use uuid::Uuid;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CheckinResult {
    pub already_checked_in: bool,
    pub reward_granules: i64,
    pub streak_days: i64,
    pub balance_after: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CouponClaimResult {
    pub code: String,
    pub reward_granules: i64,
    pub balance_after: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct PointsShopItemRow {
    pub id: String,
    pub name: String,
    pub description: String,
    pub item_type: String,
    pub cost_granules: i64,
    pub duration_days: i64,
    pub ip_delta: i64,
    pub group_id: String,
    pub valid_days: i64,
    pub stock: i64,
    pub sold: i64,
    pub per_user_limit: i64,
    pub badge: String,
    pub features_json: String,
    pub enabled: bool,
    pub sort_order: i64,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct PointsRedeemOrderRow {
    pub id: String,
    pub emby_user_id: String,
    pub emby_user_name: String,
    pub item_id: String,
    pub item_name: String,
    pub item_type: String,
    pub cost_granules: i64,
    pub status: String,
    pub result_summary: String,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct PointsCouponRow {
    pub id: String,
    pub code: String,
    pub title: String,
    pub creator_type: String,
    pub creator_emby_user_id: String,
    pub creator_name: String,
    pub split_mode: String,
    pub total_granules: i64,
    pub remaining_granules: i64,
    pub per_claim_granules: i64,
    pub max_claims: i64,
    pub claimed_count: i64,
    pub expires_at: Option<String>,
    pub enabled: bool,
    pub note: String,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct WalletTransactionRow {
    pub id: String,
    pub emby_user_id: String,
    pub emby_user_name: String,
    pub amount_granules: i64,
    pub balance_after: i64,
    #[sqlx(rename = "type")]
    pub tx_type: String,
    pub note: String,
    pub operator: String,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct EconomyStats {
    pub total_users: i64,
    pub total_granules_circulating: i64,
    pub total_checkins: i64,
    pub total_redeems: i64,
    pub active_coupons: i64,
}

#[derive(Clone)]
pub struct EconomyService {
    store: Store,
}

impl EconomyService {
    pub fn new(store: Store) -> Self {
        Self { store }
    }

    pub async fn ensure_user_account(
        &self,
        emby_user_id: &str,
        emby_user_name: &str,
    ) -> Result<EmbyUserAccountRow> {
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            r#"INSERT OR IGNORE INTO emby_user_accounts
               (emby_user_id, emby_user_name, display_name, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?)"#,
        )
        .bind(emby_user_id)
        .bind(emby_user_name)
        .bind(emby_user_name)
        .bind(&now)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        sqlx::query_as("SELECT * FROM emby_user_accounts WHERE emby_user_id = ?")
            .bind(emby_user_id)
            .fetch_one(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
    }

    /// Perform idempotent daily check-in with streak multiplier (base 10 granules, +5 per streak up to +30).
    pub async fn daily_checkin(&self, emby_user_id: &str) -> Result<CheckinResult> {
        let today = Utc::now().format("%Y-%m-%d").to_string();
        let yesterday = (Utc::now() - chrono::Duration::days(1))
            .format("%Y-%m-%d")
            .to_string();

        let user: EmbyUserAccountRow =
            sqlx::query_as("SELECT * FROM emby_user_accounts WHERE emby_user_id = ?")
                .bind(emby_user_id)
                .fetch_optional(self.store.pool())
                .await
                .map_err(|e| HexError::Other(e.to_string()))?
                .ok_or_else(|| HexError::NotFound(format!("user not found: {emby_user_id}")))?;

        if user.last_checkin_date == today {
            return Ok(CheckinResult {
                already_checked_in: true,
                reward_granules: 0,
                streak_days: user.checkin_streak,
                balance_after: user.granules,
            });
        }

        let next_streak = if user.last_checkin_date == yesterday {
            user.checkin_streak + 1
        } else {
            1
        };
        let bonus = ((next_streak - 1) * 5).min(30);
        let reward = 10 + bonus;
        let idem_key = format!("checkin:{emby_user_id}:{today}");

        let balance = self
            .store
            .apply_wallet_delta(
                emby_user_id,
                reward,
                "checkin",
                &format!("每日签到（连续第 {next_streak} 天）"),
                "system",
                &idem_key,
            )
            .await?;

        let now = Utc::now().to_rfc3339();
        sqlx::query(
            "UPDATE emby_user_accounts SET checkin_streak = ?, last_checkin_date = ?, updated_at = ? WHERE emby_user_id = ?",
        )
        .bind(next_streak)
        .bind(&today)
        .bind(&now)
        .bind(emby_user_id)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        sqlx::query(
            "INSERT OR IGNORE INTO checkin_records (emby_user_id, emby_user_name, checkin_date, reward_granules, streak, created_at) VALUES (?, ?, ?, ?, ?, ?)",
        )
        .bind(emby_user_id)
        .bind(&user.emby_user_name)
        .bind(&today)
        .bind(reward)
        .bind(next_streak)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        Ok(CheckinResult {
            already_checked_in: false,
            reward_granules: reward,
            streak_days: next_streak,
            balance_after: balance,
        })
    }

    // -------------------------------------------------------------------------
    // Points Shop CRUD & Redemption
    // -------------------------------------------------------------------------

    pub async fn list_shop_items(&self, include_disabled: bool) -> Result<Vec<PointsShopItemRow>> {
        let sql = if include_disabled {
            "SELECT id, name, description, item_type, cost_granules, duration_days, ip_delta, group_id, valid_days, stock, sold, per_user_limit, badge, features_json, enabled, sort_order, created_at, updated_at FROM points_shop_items WHERE deleted_at IS NULL ORDER BY sort_order ASC, id ASC"
        } else {
            "SELECT id, name, description, item_type, cost_granules, duration_days, ip_delta, group_id, valid_days, stock, sold, per_user_limit, badge, features_json, enabled, sort_order, created_at, updated_at FROM points_shop_items WHERE deleted_at IS NULL AND enabled = 1 ORDER BY sort_order ASC, id ASC"
        };
        sqlx::query_as(sql)
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn save_shop_item(&self, item: &PointsShopItemRow) -> Result<String> {
        let id = if item.id.trim().is_empty() {
            format!("item_{}", &Uuid::now_v7().simple().to_string()[..10])
        } else {
            item.id.clone()
        };
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            r#"INSERT INTO points_shop_items
               (id, name, description, item_type, cost_granules, duration_days, ip_delta, group_id,
                valid_days, stock, sold, per_user_limit, badge, features_json, enabled, sort_order,
                created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(id) DO UPDATE SET
                 name = excluded.name,
                 description = excluded.description,
                 item_type = excluded.item_type,
                 cost_granules = excluded.cost_granules,
                 duration_days = excluded.duration_days,
                 ip_delta = excluded.ip_delta,
                 group_id = excluded.group_id,
                 valid_days = excluded.valid_days,
                 stock = excluded.stock,
                 per_user_limit = excluded.per_user_limit,
                 badge = excluded.badge,
                 features_json = excluded.features_json,
                 enabled = excluded.enabled,
                 sort_order = excluded.sort_order,
                 updated_at = excluded.updated_at"#,
        )
        .bind(&id)
        .bind(&item.name)
        .bind(&item.description)
        .bind(&item.item_type)
        .bind(item.cost_granules)
        .bind(item.duration_days)
        .bind(item.ip_delta)
        .bind(&item.group_id)
        .bind(item.valid_days)
        .bind(item.stock)
        .bind(item.sold)
        .bind(item.per_user_limit)
        .bind(&item.badge)
        .bind(&item.features_json)
        .bind(item.enabled)
        .bind(item.sort_order)
        .bind(&now)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(id)
    }

    pub async fn delete_shop_item(&self, id: &str) -> Result<u64> {
        let now = Utc::now().to_rfc3339();
        let res = sqlx::query("UPDATE points_shop_items SET deleted_at = ?, updated_at = ? WHERE id = ?")
            .bind(&now)
            .bind(&now)
            .bind(id)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }

    pub async fn seed_default_shop_items(&self) -> Result<usize> {
        let defaults = [
            ("shop_renew_7d", "7天续期卡", "延长观影有效期 7 天", "renew", 100, 7, 0),
            ("shop_renew_30d", "30天月卡", "延长观影有效期 30 天", "renew", 350, 30, 0),
            ("shop_ip_boost", "并发IP+1卡", "临时提升 1 个并发播放 IP 额度", "ip_boost", 150, 30, 1),
            ("shop_invite_1", "好友邀请码", "兑换 1 枚好友注册邀请码", "invite", 500, 0, 0),
        ];
        let mut count = 0usize;
        for (idx, (id, name, desc, kind, cost, days, ip_delta)) in defaults.iter().enumerate() {
            self.save_shop_item(&PointsShopItemRow {
                id: (*id).into(),
                name: (*name).into(),
                description: (*desc).into(),
                item_type: (*kind).into(),
                cost_granules: *cost,
                duration_days: *days,
                ip_delta: *ip_delta,
                group_id: String::new(),
                valid_days: *days,
                stock: 0,
                sold: 0,
                per_user_limit: 0,
                badge: String::new(),
                features_json: "[]".into(),
                enabled: true,
                sort_order: idx as i64,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await?;
            count += 1;
        }
        Ok(count)
    }

    pub async fn redeem_shop_item(
        &self,
        emby_user_id: &str,
        item_code: &str,
        cost_granules: i64,
        note: &str,
    ) -> Result<i64> {
        if cost_granules <= 0 {
            return Err(HexError::InvalidInput("cost_granules must be positive".into()));
        }
        let idem_key = format!("redeem:{emby_user_id}:{item_code}:{}", Uuid::now_v7());
        let balance = self
            .store
            .apply_wallet_delta(
                emby_user_id,
                -cost_granules,
                "redeem",
                note,
                emby_user_id,
                &idem_key,
            )
            .await?;
        let now = Utc::now().to_rfc3339();
        let order_id = format!("rdm_{}", Uuid::now_v7().simple());
        let _ = sqlx::query(
            r#"INSERT INTO points_redeem_orders
               (id, emby_user_id, emby_user_name, item_id, item_name, item_type, cost_granules,
                status, result_summary, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, 'custom', ?, 'done', ?, ?, ?)"#,
        )
        .bind(&order_id)
        .bind(emby_user_id)
        .bind(emby_user_id)
        .bind(item_code)
        .bind(if note.is_empty() { item_code } else { note })
        .bind(cost_granules)
        .bind("redeemed")
        .bind(&now)
        .bind(&now)
        .execute(self.store.pool())
        .await;
        Ok(balance)
    }

    pub async fn redeem_shop_item_by_id(
        &self,
        emby_user_id: &str,
        item_id: &str,
    ) -> Result<(PointsRedeemOrderRow, i64)> {
        let item: PointsShopItemRow = sqlx::query_as(
            "SELECT id, name, description, item_type, cost_granules, duration_days, ip_delta, group_id, valid_days, stock, sold, per_user_limit, badge, features_json, enabled, sort_order, created_at, updated_at FROM points_shop_items WHERE id = ? AND deleted_at IS NULL AND enabled = 1",
        )
        .bind(item_id)
        .fetch_optional(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?
        .ok_or_else(|| HexError::NotFound(format!("shop item not found: {item_id}")))?;

        if item.stock > 0 && item.sold >= item.stock {
            return Err(HexError::InvalidInput("shop item out of stock".into()));
        }

        let idem_key = format!("redeem:{emby_user_id}:{item_id}:{}", Uuid::now_v7());
        let balance = self
            .store
            .apply_wallet_delta(
                emby_user_id,
                -item.cost_granules,
                "redeem",
                &format!("兑换商品 {}", item.name),
                emby_user_id,
                &idem_key,
            )
            .await?;

        let now = Utc::now().to_rfc3339();
        let order_id = format!("rdm_{}", Uuid::now_v7().simple());
        sqlx::query("UPDATE points_shop_items SET sold = sold + 1, updated_at = ? WHERE id = ?")
            .bind(&now)
            .bind(&item.id)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;

        sqlx::query(
            r#"INSERT INTO points_redeem_orders
               (id, emby_user_id, emby_user_name, item_id, item_name, item_type, cost_granules,
                status, result_summary, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, 'done', ?, ?, ?)"#,
        )
        .bind(&order_id)
        .bind(emby_user_id)
        .bind(emby_user_id)
        .bind(&item.id)
        .bind(&item.name)
        .bind(&item.item_type)
        .bind(item.cost_granules)
        .bind(format!("redeemed {}", item.name))
        .bind(&now)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let order = PointsRedeemOrderRow {
            id: order_id,
            emby_user_id: emby_user_id.to_owned(),
            emby_user_name: emby_user_id.to_owned(),
            item_id: item.id,
            item_name: item.name,
            item_type: item.item_type,
            cost_granules: item.cost_granules,
            status: "done".into(),
            result_summary: "redeemed".into(),
            created_at: now,
        };
        Ok((order, balance))
    }

    pub async fn self_unban(&self, emby_user_id: &str, cost_granules: i64) -> Result<i64> {
        let cost = cost_granules.max(0);
        let balance = if cost > 0 {
            self.store
                .apply_wallet_delta(
                    emby_user_id,
                    -cost,
                    "unban",
                    "自助解封扣除积分",
                    emby_user_id,
                    &format!("unban:{emby_user_id}:{}", Uuid::now_v7()),
                )
                .await?
        } else {
            self.ensure_user_account(emby_user_id, emby_user_id)
                .await?
                .granules
        };
        let now = Utc::now().to_rfc3339();
        let _ = sqlx::query(
            "UPDATE emby_user_accounts SET enabled = 1, updated_at = ? WHERE emby_user_id = ?",
        )
        .bind(&now)
        .bind(emby_user_id)
        .execute(self.store.pool())
        .await;
        let _ = sqlx::query(
            "UPDATE emby_user_ban_states SET active = 0, cleared_at = ?, updated_at = ? WHERE emby_user_id = ?",
        )
        .bind(&now)
        .bind(&now)
        .bind(emby_user_id)
        .execute(self.store.pool())
        .await;
        Ok(balance)
    }

    // -------------------------------------------------------------------------
    // Red-Packet Coupons (Create / List / Claim / Toggle)
    // -------------------------------------------------------------------------

    #[allow(clippy::too_many_arguments)]
    pub async fn create_coupon(
        &self,
        code: &str,
        title: &str,
        creator_type: &str,
        creator_user_id: &str,
        per_claim_granules: i64,
        max_claims: i64,
        note: &str,
    ) -> Result<PointsCouponRow> {
        if per_claim_granules <= 0 || max_claims <= 0 {
            return Err(HexError::InvalidInput(
                "per_claim_granules and max_claims must be positive".into(),
            ));
        }
        let code = if code.trim().is_empty() {
            format!("RP{}", &Uuid::now_v7().simple().to_string()[..8].to_ascii_uppercase())
        } else {
            code.trim().to_owned()
        };
        let total = per_claim_granules * max_claims;
        if creator_type == "user" && !creator_user_id.is_empty() {
            self.store
                .apply_wallet_delta(
                    creator_user_id,
                    -total,
                    "redpacket_create",
                    &format!("发红包 {code}"),
                    creator_user_id,
                    &format!("rp-create:{code}"),
                )
                .await?;
        }

        let id = format!("cpn_{}", &Uuid::now_v7().simple().to_string()[..12]);
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            r#"INSERT INTO points_coupons
               (id, code, title, creator_type, creator_emby_user_id, creator_name, split_mode,
                total_granules, remaining_granules, per_claim_granules, max_claims, claimed_count,
                enabled, note, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, 'fixed', ?, ?, ?, ?, 0, 1, ?, ?, ?)"#,
        )
        .bind(&id)
        .bind(&code)
        .bind(if title.trim().is_empty() { &code } else { title })
        .bind(creator_type)
        .bind(creator_user_id)
        .bind(creator_user_id)
        .bind(total)
        .bind(total)
        .bind(per_claim_granules)
        .bind(max_claims)
        .bind(note)
        .bind(&now)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        sqlx::query_as(
            "SELECT id, code, title, creator_type, creator_emby_user_id, creator_name, split_mode, total_granules, remaining_granules, per_claim_granules, max_claims, claimed_count, expires_at, enabled, note, created_at FROM points_coupons WHERE id = ?",
        )
        .bind(&id)
        .fetch_one(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn list_coupons(&self, creator_filter: Option<&str>) -> Result<Vec<PointsCouponRow>> {
        if let Some(creator) = creator_filter {
            sqlx::query_as(
                "SELECT id, code, title, creator_type, creator_emby_user_id, creator_name, split_mode, total_granules, remaining_granules, per_claim_granules, max_claims, claimed_count, expires_at, enabled, note, created_at FROM points_coupons WHERE creator_emby_user_id = ? ORDER BY created_at DESC",
            )
            .bind(creator)
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
        } else {
            sqlx::query_as(
                "SELECT id, code, title, creator_type, creator_emby_user_id, creator_name, split_mode, total_granules, remaining_granules, per_claim_granules, max_claims, claimed_count, expires_at, enabled, note, created_at FROM points_coupons ORDER BY created_at DESC LIMIT 200",
            )
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
        }
    }

    pub async fn set_coupon_enabled(&self, id: &str, enabled: bool) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        sqlx::query("UPDATE points_coupons SET enabled = ?, updated_at = ? WHERE id = ?")
            .bind(enabled)
            .bind(&now)
            .bind(id)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(())
    }

    pub async fn claim_coupon(&self, emby_user_id: &str, code: &str) -> Result<CouponClaimResult> {
        let code = code.trim();
        let row: Option<(String, i64, i64, i64, i64, bool)> = sqlx::query_as(
            "SELECT id, per_claim_granules, remaining_granules, max_claims, claimed_count, enabled FROM points_coupons WHERE code = ?",
        )
        .bind(code)
        .fetch_optional(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let (coupon_id, per_claim, remaining, max_claims, claimed_count, enabled) =
            row.ok_or_else(|| HexError::NotFound(format!("coupon not found: {code}")))?;
        let reward = per_claim.min(remaining);
        if !enabled || reward <= 0 || (max_claims > 0 && claimed_count >= max_claims) {
            return Err(HexError::InvalidInput("coupon exhausted or disabled".into()));
        }

        let now = Utc::now().to_rfc3339();
        let claim = sqlx::query(
            "INSERT OR IGNORE INTO points_coupon_claims (coupon_id, emby_user_id, emby_user_name, amount_granules, created_at) VALUES (?, ?, ?, ?, ?)",
        )
        .bind(&coupon_id)
        .bind(emby_user_id)
        .bind(emby_user_id)
        .bind(reward)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        if claim.rows_affected() == 0 {
            return Err(HexError::InvalidInput("coupon already claimed by user".into()));
        }

        sqlx::query(
            "UPDATE points_coupons SET claimed_count = claimed_count + 1, remaining_granules = MAX(remaining_granules - ?, 0), updated_at = ? WHERE id = ?",
        )
        .bind(reward)
        .bind(&now)
        .bind(&coupon_id)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let balance = self
            .store
            .apply_wallet_delta(
                emby_user_id,
                reward,
                "coupon",
                &format!("口令红包 {code}"),
                "system",
                &format!("coupon:{coupon_id}:{emby_user_id}"),
            )
            .await?;

        Ok(CouponClaimResult {
            code: code.to_owned(),
            reward_granules: reward,
            balance_after: balance,
        })
    }

    // -------------------------------------------------------------------------
    // Transactions, Admin Airdrop, Settings & Stats
    // -------------------------------------------------------------------------

    pub async fn list_transactions(
        &self,
        emby_user_id: Option<&str>,
        limit: i64,
    ) -> Result<Vec<WalletTransactionRow>> {
        if let Some(uid) = emby_user_id {
            sqlx::query_as(
                "SELECT id, emby_user_id, emby_user_name, amount_granules, balance_after, type, note, operator, created_at FROM wallet_transactions WHERE emby_user_id = ? ORDER BY created_at DESC LIMIT ?",
            )
            .bind(uid)
            .bind(limit.clamp(1, 500))
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
        } else {
            sqlx::query_as(
                "SELECT id, emby_user_id, emby_user_name, amount_granules, balance_after, type, note, operator, created_at FROM wallet_transactions ORDER BY created_at DESC LIMIT ?",
            )
            .bind(limit.clamp(1, 500))
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
        }
    }

    pub async fn list_redeem_orders(&self, limit: i64) -> Result<Vec<PointsRedeemOrderRow>> {
        sqlx::query_as(
            "SELECT id, emby_user_id, emby_user_name, item_id, item_name, item_type, cost_granules, status, result_summary, created_at FROM points_redeem_orders ORDER BY created_at DESC LIMIT ?",
        )
        .bind(limit.clamp(1, 500))
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn admin_airdrop(
        &self,
        user_ids: &[String],
        amount_granules: i64,
        note: &str,
        operator: &str,
    ) -> Result<usize> {
        if amount_granules == 0 {
            return Err(HexError::InvalidInput("amount_granules cannot be zero".into()));
        }
        let batch_id = Uuid::now_v7();
        let mut applied = 0usize;
        for uid in user_ids {
            if self
                .store
                .apply_wallet_delta(
                    uid,
                    amount_granules,
                    "airdrop",
                    note,
                    operator,
                    &format!("airdrop:{batch_id}:{uid}"),
                )
                .await
                .is_ok()
            {
                applied += 1;
            }
        }
        Ok(applied)
    }

    pub async fn stats(&self) -> Result<EconomyStats> {
        let (total_users, total_granules): (i64, i64) = sqlx::query_as(
            "SELECT COUNT(*), COALESCE(SUM(granules), 0) FROM emby_user_accounts",
        )
        .fetch_one(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        let (total_checkins,): (i64,) = sqlx::query_as("SELECT COUNT(*) FROM checkin_records")
            .fetch_one(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        let (total_redeems,): (i64,) = sqlx::query_as("SELECT COUNT(*) FROM points_redeem_orders")
            .fetch_one(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        let (active_coupons,): (i64,) =
            sqlx::query_as("SELECT COUNT(*) FROM points_coupons WHERE enabled = 1")
                .fetch_one(self.store.pool())
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(EconomyStats {
            total_users,
            total_granules_circulating: total_granules,
            total_checkins,
            total_redeems,
            active_coupons,
        })
    }

    pub async fn get_settings(&self) -> Result<BTreeMap<String, String>> {
        let rows: Vec<(String, String)> =
            sqlx::query_as("SELECT key, value FROM economy_settings ORDER BY key ASC")
                .fetch_all(self.store.pool())
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(rows.into_iter().collect())
    }

    pub async fn put_settings(&self, settings: &BTreeMap<String, String>) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        for (k, v) in settings {
            sqlx::query(
                r#"INSERT INTO economy_settings (key, value, updated_at) VALUES (?, ?, ?)
                   ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at"#,
            )
            .bind(k)
            .bind(v)
            .bind(&now)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        }
        Ok(())
    }

    /// Grace pass: check expired accounts and deduct daily grace granules if available.
    pub async fn run_grace_pass(&self, daily_grace_cost: i64) -> Result<usize> {
        let now_iso = Utc::now().to_rfc3339();
        let expired: Vec<(String, i64)> = sqlx::query_as(
            "SELECT emby_user_id, granules FROM emby_user_accounts WHERE enabled = 1 AND never_expires = 0 AND expires_at IS NOT NULL AND expires_at < ?",
        )
        .bind(&now_iso)
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let cost = daily_grace_cost.max(1);
        let today = Utc::now().format("%Y-%m-%d").to_string();
        let mut processed = 0usize;
        for (uid, balance) in expired {
            if balance >= cost {
                if self
                    .store
                    .apply_wallet_delta(
                        &uid,
                        -cost,
                        "grace",
                        "到期宽限期每日扣减",
                        "system",
                        &format!("grace:{uid}:{today}"),
                    )
                    .await
                    .is_ok()
                {
                    let _ = sqlx::query(
                        "UPDATE emby_user_accounts SET grace_deducted_days = grace_deducted_days + 1, updated_at = ? WHERE emby_user_id = ?",
                    )
                    .bind(&now_iso)
                    .bind(&uid)
                    .execute(self.store.pool())
                    .await;
                    processed += 1;
                }
            }
        }
        Ok(processed)
    }
}
