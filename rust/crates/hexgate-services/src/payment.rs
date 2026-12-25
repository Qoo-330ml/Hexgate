//! Payment gateway & order ledger service (EPay / XorPay MD5 signing & idempotent fulfillment).

use std::collections::BTreeMap;

use chrono::Utc;
use hexgate_core::{HexError, Result};
use hexgate_db::Store;
use md5::{Digest as _, Md5};
use serde::{Deserialize, Serialize};
use uuid::Uuid;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CreateOrderRequest {
    pub product_id: i64,
    pub emby_user_id: String,
    pub emby_user_name: String,
    pub amount_cents: i64,
    #[serde(default)]
    pub points_discount_cents: i64,
    #[serde(default = "default_provider")]
    pub provider: String,
}

fn default_provider() -> String {
    "epay".into()
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OrderSummary {
    pub order_no: String,
    pub status: String,
    pub amount_cents: i64,
    pub payable_cents: i64,
    pub provider: String,
}

#[derive(Clone)]
pub struct PaymentService {
    store: Store,
}

impl PaymentService {
    pub fn new(store: Store) -> Self {
        Self { store }
    }

    pub async fn create_order(&self, req: &CreateOrderRequest) -> Result<OrderSummary> {
        if req.amount_cents <= 0 {
            return Err(HexError::InvalidInput("amount_cents must be positive".into()));
        }
        let payable = (req.amount_cents - req.points_discount_cents.max(0)).max(0);
        let order_no = format!("HX{}", Uuid::now_v7().simple());
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            r#"INSERT INTO payment_orders
               (order_no, product_id, emby_user_id, emby_user_name, provider, status,
                amount_cents, points_discount_cents, payable_cents, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?)"#,
        )
        .bind(&order_no)
        .bind(req.product_id)
        .bind(&req.emby_user_id)
        .bind(&req.emby_user_name)
        .bind(&req.provider)
        .bind(req.amount_cents)
        .bind(req.points_discount_cents)
        .bind(payable)
        .bind(&now)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        Ok(OrderSummary {
            order_no,
            status: "pending".into(),
            amount_cents: req.amount_cents,
            payable_cents: payable,
            provider: req.provider.clone(),
        })
    }

    /// Idempotently mark an order paid (returns `true` if transitioned from pending -> paid).
    pub async fn mark_order_paid(&self, order_no: &str, trade_no: &str) -> Result<bool> {
        let now = Utc::now().to_rfc3339();
        let res = sqlx::query(
            r#"UPDATE payment_orders
               SET status = 'paid', provider_trade_no = ?, paid_at = ?, updated_at = ?
               WHERE order_no = ? AND status = 'pending'"#,
        )
        .bind(trade_no)
        .bind(&now)
        .bind(&now)
        .bind(order_no)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected() > 0)
    }
}

/// Standard EPay MD5 signature: sorted non-empty `k=v` pairs joined by `&` + `secret`.
pub fn sign_epay_params(params: &BTreeMap<String, String>, secret: &str) -> String {
    let mut parts = Vec::new();
    for (k, v) in params {
        if k == "sign" || k == "sign_type" || v.trim().is_empty() {
            continue;
        }
        parts.push(format!("{k}={v}"));
    }
    let raw = format!("{}{secret}", parts.join("&"));
    let mut hasher = Md5::new();
    hasher.update(raw.as_bytes());
    hex::encode(hasher.finalize())
}

pub fn verify_epay_signature(
    params: &BTreeMap<String, String>,
    secret: &str,
    provided_sign: &str,
) -> bool {
    let expected = sign_epay_params(params, secret);
    expected.eq_ignore_ascii_case(provided_sign.trim())
}
