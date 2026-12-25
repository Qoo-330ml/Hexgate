//! User Economy & Portal Service:
//! - Daily check-in with streak bonus
//! - Atomic wallet granules ledger (via `Store::apply_wallet_delta`)
//! - Points shop redemption & coupon claiming

use chrono::Utc;
use hexgate_core::{HexError, Result};
use hexgate_db::{EmbyUserAccountRow, Store};
use serde::{Deserialize, Serialize};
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

        let _ = sqlx::query(
            "INSERT OR IGNORE INTO checkin_records (emby_user_id, checkin_date, reward_granules, streak_days, created_at) VALUES (?, ?, ?, ?, ?)",
        )
        .bind(emby_user_id)
        .bind(&today)
        .bind(reward)
        .bind(next_streak)
        .bind(&now)
        .execute(self.store.pool())
        .await;

        Ok(CheckinResult {
            already_checked_in: false,
            reward_granules: reward,
            streak_days: next_streak,
            balance_after: balance,
        })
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
        self.store
            .apply_wallet_delta(
                emby_user_id,
                -cost_granules,
                "redeem",
                note,
                emby_user_id,
                &idem_key,
            )
            .await
    }

    pub async fn claim_coupon(&self, emby_user_id: &str, code: &str) -> Result<CouponClaimResult> {
        let code = code.trim();
        let row: Option<(i64, i64, i64, i64, bool)> = sqlx::query_as(
            "SELECT id, reward_granules, max_claims, claimed_count, enabled FROM points_coupons WHERE code = ?",
        )
        .bind(code)
        .fetch_optional(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let (coupon_id, reward, max_claims, claimed_count, enabled) =
            row.ok_or_else(|| HexError::NotFound(format!("coupon not found: {code}")))?;
        if !enabled || (max_claims > 0 && claimed_count >= max_claims) {
            return Err(HexError::InvalidInput("coupon exhausted or disabled".into()));
        }

        let now = Utc::now().to_rfc3339();
        let claim = sqlx::query(
            "INSERT OR IGNORE INTO points_coupon_claims (coupon_id, emby_user_id, reward_granules, claimed_at) VALUES (?, ?, ?, ?)",
        )
        .bind(coupon_id)
        .bind(emby_user_id)
        .bind(reward)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        if claim.rows_affected() == 0 {
            return Err(HexError::InvalidInput("coupon already claimed by user".into()));
        }

        sqlx::query("UPDATE points_coupons SET claimed_count = claimed_count + 1 WHERE id = ?")
            .bind(coupon_id)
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
}
