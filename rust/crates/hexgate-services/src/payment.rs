//! Payment gateway & order ledger service (EPay / XorPay MD5 signing, products,
//! discount preview, orders, idempotent fulfillment, refunds & reconciliation).

use std::collections::BTreeMap;

use chrono::{Duration as ChronoDuration, Utc};
use hexgate_core::{HexError, Result};
use hexgate_db::Store;
use md5::{Digest as _, Md5};
use serde::{Deserialize, Serialize};
use serde_json::json;
use sha2::Sha256;
use sqlx::FromRow;
use uuid::Uuid;

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct PaymentProductRow {
    pub id: String,
    pub name: String,
    pub description: String,
    pub product_type: String,
    pub price_cents: i64,
    pub currency: String,
    pub duration_days: i64,
    pub group_id: String,
    pub library_scope: String,
    pub badge: String,
    pub features_json: String,
    pub enabled: bool,
    pub sort_order: i64,
    pub stock: i64,
    pub reserved: i64,
    pub sold: i64,
    pub per_user_limit: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct PaymentOrderRow {
    pub order_id: String,
    pub product_id: String,
    pub product_name: String,
    pub product_type: String,
    pub emby_user_id: String,
    pub emby_user_name: String,
    pub original_amount_cents: i64,
    pub points_used: i64,
    pub points_discount_cents: i64,
    pub amount_cents: i64,
    pub refunded_cents: i64,
    pub currency: String,
    pub provider: String,
    pub pay_type: String,
    pub provider_order_id: String,
    pub pay_status: String,
    pub grant_status: String,
    pub expires_at: String,
    pub paid_at: Option<String>,
    pub granted_at: Option<String>,
    pub created_at: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct CreateOrderRequest {
    pub product_id: String,
    #[serde(default)]
    pub product_name: String,
    #[serde(default = "default_product_type")]
    pub product_type: String,
    pub emby_user_id: String,
    #[serde(default)]
    pub emby_user_name: String,
    /// Deprecated client hint; ignored in favor of authoritative DB product price.
    #[serde(default)]
    pub amount_cents: i64,
    #[serde(default)]
    pub points_used: i64,
    /// Deprecated client hint; ignored in favor of server-computed discount.
    #[serde(default)]
    pub points_discount_cents: i64,
    #[serde(default = "default_provider")]
    pub provider: String,
    #[serde(default = "default_pay_type")]
    pub pay_type: String,
}

fn default_provider() -> String {
    "epay".into()
}
fn default_pay_type() -> String {
    "alipay".into()
}
fn default_product_type() -> String {
    "renew".into()
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OrderSummary {
    pub order_id: String,
    pub order_no: String,
    pub pay_status: String,
    pub grant_status: String,
    pub original_amount_cents: i64,
    pub points_used: i64,
    pub points_discount_cents: i64,
    pub payable_cents: i64,
    pub provider: String,
    pub query_token: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DiscountPreview {
    pub product_id: String,
    pub original_amount_cents: i64,
    pub points_used: i64,
    pub points_discount_cents: i64,
    pub payable_cents: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PaymentStats {
    pub total_orders: i64,
    pub paid_orders: i64,
    pub total_revenue_cents: i64,
    pub total_refunded_cents: i64,
    pub pending_grant_orders: i64,
}

#[derive(Clone)]
pub struct PaymentService {
    store: Store,
}

impl PaymentService {
    pub fn new(store: Store) -> Self {
        Self { store }
    }

    // -------------------------------------------------------------------------
    // Products CRUD & Seed
    // -------------------------------------------------------------------------

    pub async fn list_products(&self, include_disabled: bool) -> Result<Vec<PaymentProductRow>> {
        let sql = if include_disabled {
            "SELECT id, name, description, product_type, price_cents, currency, duration_days, group_id, library_scope, badge, features_json, enabled, sort_order, stock, reserved, sold, per_user_limit FROM payment_products WHERE deleted_at IS NULL ORDER BY sort_order ASC, id ASC"
        } else {
            "SELECT id, name, description, product_type, price_cents, currency, duration_days, group_id, library_scope, badge, features_json, enabled, sort_order, stock, reserved, sold, per_user_limit FROM payment_products WHERE deleted_at IS NULL AND enabled = 1 ORDER BY sort_order ASC, id ASC"
        };
        sqlx::query_as(sql)
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn save_product(&self, p: &PaymentProductRow) -> Result<String> {
        let id = if p.id.trim().is_empty() {
            format!("prod_{}", &Uuid::now_v7().simple().to_string()[..10])
        } else {
            p.id.clone()
        };
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            r#"INSERT INTO payment_products
               (id, name, description, product_type, price_cents, currency, duration_days,
                group_id, library_scope, badge, features_json, enabled, sort_order, stock,
                reserved, sold, per_user_limit, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(id) DO UPDATE SET
                 name = excluded.name,
                 description = excluded.description,
                 product_type = excluded.product_type,
                 price_cents = excluded.price_cents,
                 duration_days = excluded.duration_days,
                 group_id = excluded.group_id,
                 library_scope = excluded.library_scope,
                 badge = excluded.badge,
                 features_json = excluded.features_json,
                 enabled = excluded.enabled,
                 sort_order = excluded.sort_order,
                 stock = excluded.stock,
                 per_user_limit = excluded.per_user_limit,
                 updated_at = excluded.updated_at"#,
        )
        .bind(&id)
        .bind(&p.name)
        .bind(&p.description)
        .bind(&p.product_type)
        .bind(p.price_cents)
        .bind(if p.currency.is_empty() { "CNY" } else { &p.currency })
        .bind(p.duration_days)
        .bind(&p.group_id)
        .bind(if p.library_scope.is_empty() { "all" } else { &p.library_scope })
        .bind(&p.badge)
        .bind(if p.features_json.is_empty() { "[]" } else { &p.features_json })
        .bind(p.enabled)
        .bind(p.sort_order)
        .bind(p.stock)
        .bind(p.reserved)
        .bind(p.sold)
        .bind(p.per_user_limit)
        .bind(&now)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(id)
    }

    pub async fn delete_product(&self, id: &str) -> Result<u64> {
        let now = Utc::now().to_rfc3339();
        let res = sqlx::query("UPDATE payment_products SET deleted_at = ?, updated_at = ? WHERE id = ?")
            .bind(&now)
            .bind(&now)
            .bind(id)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }

    pub async fn seed_default_products(&self) -> Result<usize> {
        let defaults = [
            ("prod_month", "月度观影会员", "30天全库4K直连播放", "renew", 1500, 30, "热门"),
            ("prod_quarter", "季度观影会员", "90天全库4K直连播放", "renew", 4000, 90, "超值"),
            ("prod_year", "年度观影会员", "365天全库4K直连播放", "renew", 12800, 365, "推荐"),
        ];
        for (idx, (id, name, desc, kind, price, days, badge)) in defaults.iter().enumerate() {
            self.save_product(&PaymentProductRow {
                id: (*id).into(),
                name: (*name).into(),
                description: (*desc).into(),
                product_type: (*kind).into(),
                price_cents: *price,
                currency: "CNY".into(),
                duration_days: *days,
                group_id: String::new(),
                library_scope: "all".into(),
                badge: (*badge).into(),
                features_json: "[\"115 302 直连\",\"4K 原盘流畅播\"]".into(),
                enabled: true,
                sort_order: idx as i64,
                stock: 0,
                reserved: 0,
                sold: 0,
                per_user_limit: 0,
            })
            .await?;
        }
        Ok(defaults.len())
    }

    pub async fn preview_discount(
        &self,
        product_id: &str,
        points_to_use: i64,
        fallback_points_per_yuan: i64,
    ) -> Result<DiscountPreview> {
        let row: Option<(i64,)> = sqlx::query_as(
            "SELECT price_cents FROM payment_products WHERE id = ? AND deleted_at IS NULL",
        )
        .bind(product_id)
        .fetch_optional(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        let (orig_cents,) =
            row.ok_or_else(|| HexError::NotFound(format!("product not found: {product_id}")))?;
        let configured_rate: Option<i64> = sqlx::query_scalar::<_, String>(
            "SELECT value FROM economy_settings WHERE key = 'points_per_yuan'",
        )
        .fetch_optional(self.store.pool())
        .await
        .ok()
        .flatten()
        .and_then(|v| v.trim().parse::<i64>().ok());
        let rate = i128::from(
            configured_rate
                .unwrap_or(fallback_points_per_yuan)
                .max(1),
        );
        let max_discount_cents = i128::from((orig_cents / 2).max(0));
        let requested_cents = (i128::from(points_to_use.max(0)) * 100) / rate;
        let discount_cents = requested_cents.min(max_discount_cents);
        let actual_points = ((discount_cents * rate + 99) / 100)
            .min(i128::from(i64::MAX)) as i64;
        let discount_cents_i64 = discount_cents as i64;
        Ok(DiscountPreview {
            product_id: product_id.to_owned(),
            original_amount_cents: orig_cents,
            points_used: actual_points,
            points_discount_cents: discount_cents_i64,
            payable_cents: (orig_cents - discount_cents_i64).max(1),
        })
    }

    // -------------------------------------------------------------------------
    // Orders, Fulfillment, Refunds & Reconciliation
    // -------------------------------------------------------------------------

    /// Authoritatively create a payment order:
    /// - Looks up product price/type/stock/limits strictly from `payment_products` (ignores client prices).
    /// - Atomically enforces stock reservation and per-user purchase limits.
    /// - Computes points discount server-side and atomically holds user granules when `points_used > 0`.
    /// - Generates a random `query_token` and stores only its SHA-256 hash.
    pub async fn create_order(&self, req: &CreateOrderRequest) -> Result<OrderSummary> {
        let product_id = req.product_id.trim();
        let emby_user_id = req.emby_user_id.trim();
        if product_id.is_empty() {
            return Err(HexError::InvalidInput("product_id is required".into()));
        }
        if emby_user_id.is_empty() {
            return Err(HexError::InvalidInput("emby_user_id is required".into()));
        }
        let emby_user_name = if req.emby_user_name.trim().is_empty() {
            emby_user_id
        } else {
            req.emby_user_name.trim()
        };

        let now = Utc::now();
        let now_iso = now.to_rfc3339();
        let expires_at = (now + ChronoDuration::minutes(30)).to_rfc3339();

        let mut tx = self.store.begin_immediate().await?;

        let product: PaymentProductRow = sqlx::query_as(
            "SELECT id, name, description, product_type, price_cents, currency, duration_days, group_id, library_scope, badge, features_json, enabled, sort_order, stock, reserved, sold, per_user_limit FROM payment_products WHERE id = ? AND deleted_at IS NULL AND enabled = 1",
        )
        .bind(product_id)
        .fetch_optional(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?
        .ok_or_else(|| HexError::NotFound(format!("product not found or disabled: {product_id}")))?;

        if product.price_cents <= 0 {
            return Err(HexError::InvalidInput(
                "product has invalid non-positive price".into(),
            ));
        }

        if product.per_user_limit > 0 {
            let (existing_count,): (i64,) = sqlx::query_as(
                "SELECT COUNT(*) FROM payment_orders WHERE emby_user_id = ? AND product_id = ? AND pay_status IN ('unpaid', 'paid')",
            )
            .bind(emby_user_id)
            .bind(&product.id)
            .fetch_one(&mut *tx)
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
            if existing_count >= product.per_user_limit {
                return Err(HexError::InvalidInput(
                    "per-user purchase limit reached for this product".into(),
                ));
            }
        }

        let stock_reserved = if product.stock > 0 {
            let res = sqlx::query(
                "UPDATE payment_products SET reserved = reserved + 1, updated_at = ? WHERE id = ? AND deleted_at IS NULL AND enabled = 1 AND (sold + reserved) < stock",
            )
            .bind(&now_iso)
            .bind(&product.id)
            .execute(&mut *tx)
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
            if res.rows_affected() == 0 {
                return Err(HexError::InvalidInput("product out of stock".into()));
            }
            1_i64
        } else {
            0_i64
        };

        let order_id = format!("HX{}", Uuid::now_v7().simple());
        let query_token = format!("{}{}", Uuid::now_v7().simple(), Uuid::now_v7().simple());
        let query_token_hash = hex::encode(Sha256::digest(query_token.as_bytes()));

        // Server-side points discount computation & atomic balance hold
        let mut actual_points = 0_i64;
        let mut discount_cents = 0_i64;
        let mut points_held = 0_i64;
        if req.points_used > 0 {
            let rate: i64 = sqlx::query_scalar::<_, String>(
                "SELECT value FROM economy_settings WHERE key = 'points_per_yuan'",
            )
            .fetch_optional(&mut *tx)
            .await
            .ok()
            .flatten()
            .and_then(|v| v.trim().parse::<i64>().ok())
            .unwrap_or(100)
            .max(1);

            let rate_i128 = i128::from(rate);
            let max_discount_cents = i128::from((product.price_cents / 2).max(0));
            let requested_cents = (i128::from(req.points_used.max(0)) * 100) / rate_i128;
            let discount_i128 = requested_cents.min(max_discount_cents);
            discount_cents = discount_i128 as i64;
            actual_points = ((discount_i128 * rate_i128 + 99) / 100)
                .min(i128::from(i64::MAX)) as i64;

            if actual_points > 0 {
                let deducted = sqlx::query(
                    "UPDATE emby_user_accounts SET granules = granules - ?, updated_at = ? WHERE emby_user_id = ? AND granules >= ?",
                )
                .bind(actual_points)
                .bind(&now_iso)
                .bind(emby_user_id)
                .bind(actual_points)
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
                if deducted.rows_affected() == 0 {
                    return Err(HexError::InvalidInput(
                        "insufficient granules for requested points discount".into(),
                    ));
                }
                let (balance_after,): (i64,) = sqlx::query_as(
                    "SELECT granules FROM emby_user_accounts WHERE emby_user_id = ?",
                )
                .bind(emby_user_id)
                .fetch_one(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;

                let tx_id = format!("tx_{}", Uuid::now_v7().simple());
                sqlx::query(
                    r#"INSERT INTO wallet_transactions
                       (id, emby_user_id, emby_user_name, amount_granules, balance_after, type,
                        related_type, related_id, related_order_id, idempotency_key, note, operator, created_at)
                       VALUES (?, ?, ?, ?, ?, 'order_hold', 'payment_order', ?, ?, ?, ?, ?, ?)"#,
                )
                .bind(&tx_id)
                .bind(emby_user_id)
                .bind(emby_user_name)
                .bind(-actual_points)
                .bind(balance_after)
                .bind(&order_id)
                .bind(&order_id)
                .bind(format!("order-hold:{order_id}"))
                .bind(format!("订单 {order_id} 积分抵扣冻结"))
                .bind(emby_user_id)
                .bind(&now_iso)
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
                points_held = 1;
            }
        }

        let payable = (product.price_cents - discount_cents).max(1);
        let entitlement_snapshot = json!({
            "product_type": product.product_type,
            "duration_days": product.duration_days,
            "group_id": product.group_id,
            "library_scope": product.library_scope,
        })
        .to_string();

        let provider = if req.provider.trim().is_empty() {
            "epay"
        } else {
            req.provider.trim()
        };
        let pay_type = if req.pay_type.trim().is_empty() {
            "alipay"
        } else {
            req.pay_type.trim()
        };

        sqlx::query(
            r#"INSERT INTO payment_orders
               (order_id, product_id, product_name, product_type, entitlement_snapshot_json,
                emby_user_id, emby_user_name, original_amount_cents, points_used,
                points_discount_cents, amount_cents, points_held, currency, provider, pay_type,
                pay_status, grant_status, query_token_hash, stock_reserved, expires_at,
                created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'unpaid', 'none', ?, ?, ?, ?, ?)"#,
        )
        .bind(&order_id)
        .bind(&product.id)
        .bind(&product.name)
        .bind(&product.product_type)
        .bind(&entitlement_snapshot)
        .bind(emby_user_id)
        .bind(emby_user_name)
        .bind(product.price_cents)
        .bind(actual_points)
        .bind(discount_cents)
        .bind(payable)
        .bind(points_held)
        .bind(if product.currency.is_empty() { "CNY" } else { &product.currency })
        .bind(provider)
        .bind(pay_type)
        .bind(&query_token_hash)
        .bind(stock_reserved)
        .bind(&expires_at)
        .bind(&now_iso)
        .bind(&now_iso)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        tx.commit()
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;

        Ok(OrderSummary {
            order_no: order_id.clone(),
            order_id,
            pay_status: "unpaid".into(),
            grant_status: "none".into(),
            original_amount_cents: product.price_cents,
            points_used: actual_points,
            points_discount_cents: discount_cents,
            payable_cents: payable,
            provider: provider.to_owned(),
            query_token,
        })
    }

    /// Constant-time verification of a public order lookup token against stored `query_token_hash`.
    pub async fn verify_query_token(&self, order_id: &str, token: &str) -> Result<bool> {
        let token = token.trim();
        if token.is_empty() {
            return Ok(false);
        }
        let stored: Option<(String,)> =
            sqlx::query_as("SELECT query_token_hash FROM payment_orders WHERE order_id = ?")
                .bind(order_id)
                .fetch_optional(self.store.pool())
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
        let Some((expected_hash,)) = stored else {
            return Ok(false);
        };
        let actual_hash = hex::encode(Sha256::digest(token.as_bytes()));
        Ok(constant_time_eq(expected_hash.as_bytes(), actual_hash.as_bytes()))
    }

    pub async fn get_order(&self, order_id: &str) -> Result<Option<PaymentOrderRow>> {
        sqlx::query_as(
            r#"SELECT order_id, product_id, product_name, product_type, emby_user_id, emby_user_name,
                      original_amount_cents, points_used, points_discount_cents, amount_cents,
                      refunded_cents, currency, provider, pay_type, provider_order_id, pay_status,
                      grant_status, expires_at, paid_at, granted_at, created_at
               FROM payment_orders WHERE order_id = ?"#,
        )
        .bind(order_id)
        .fetch_optional(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn list_orders(
        &self,
        emby_user_id: Option<&str>,
        limit: i64,
    ) -> Result<Vec<PaymentOrderRow>> {
        if let Some(uid) = emby_user_id {
            sqlx::query_as(
                r#"SELECT order_id, product_id, product_name, product_type, emby_user_id, emby_user_name,
                          original_amount_cents, points_used, points_discount_cents, amount_cents,
                          refunded_cents, currency, provider, pay_type, provider_order_id, pay_status,
                          grant_status, expires_at, paid_at, granted_at, created_at
                   FROM payment_orders WHERE emby_user_id = ? ORDER BY created_at DESC LIMIT ?"#,
            )
            .bind(uid)
            .bind(limit.clamp(1, 500))
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
        } else {
            sqlx::query_as(
                r#"SELECT order_id, product_id, product_name, product_type, emby_user_id, emby_user_name,
                          original_amount_cents, points_used, points_discount_cents, amount_cents,
                          refunded_cents, currency, provider, pay_type, provider_order_id, pay_status,
                          grant_status, expires_at, paid_at, granted_at, created_at
                   FROM payment_orders ORDER BY created_at DESC LIMIT ?"#,
            )
            .bind(limit.clamp(1, 500))
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
        }
    }

    /// Idempotently mark an order paid (returns `true` if transitioned from unpaid -> paid).
    pub async fn mark_order_paid(&self, order_id: &str, provider_order_id: &str) -> Result<bool> {
        self.mark_order_paid_checked(order_id, provider_order_id, None)
            .await
    }

    /// Idempotently mark an order paid while validating that `paid_cents` (when supplied by
    /// the gateway callback) covers the authoritative `amount_cents` on the order.
    pub async fn mark_order_paid_checked(
        &self,
        order_id: &str,
        provider_order_id: &str,
        paid_cents: Option<i64>,
    ) -> Result<bool> {
        let now = Utc::now().to_rfc3339();
        let mut tx = self.store.begin_immediate().await?;

        let meta: Option<(String, i64, i64)> = sqlx::query_as(
            "SELECT product_id, stock_reserved, amount_cents FROM payment_orders WHERE order_id = ? AND pay_status = 'unpaid'",
        )
        .bind(order_id)
        .fetch_optional(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let Some((product_id, stock_reserved, expected_cents)) = meta else {
            return Ok(false);
        };

        if let Some(actual_cents) = paid_cents
            && actual_cents < expected_cents
        {
            return Err(HexError::InvalidInput(format!(
                "underpayment rejected for order {order_id}: paid {actual_cents} cents < expected {expected_cents} cents"
            )));
        }

        let res = sqlx::query(
            r#"UPDATE payment_orders
               SET pay_status = 'paid', provider_order_id = ?, paid_at = ?, stock_reserved = 0, updated_at = ?
               WHERE order_id = ? AND pay_status = 'unpaid'"#,
        )
        .bind(provider_order_id)
        .bind(&now)
        .bind(&now)
        .bind(order_id)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        if res.rows_affected() == 0 {
            return Ok(false);
        }

        if stock_reserved > 0 {
            let _ = sqlx::query(
                "UPDATE payment_products SET reserved = MAX(reserved - 1, 0), sold = sold + 1, updated_at = ? WHERE id = ?",
            )
            .bind(&now)
            .bind(&product_id)
            .execute(&mut *tx)
            .await;
        } else {
            let _ = sqlx::query(
                "UPDATE payment_products SET sold = sold + 1, updated_at = ? WHERE id = ?",
            )
            .bind(&now)
            .bind(&product_id)
            .execute(&mut *tx)
            .await;
        }

        tx.commit()
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(true)
    }

    /// Idempotently fulfill a paid order inside a single transaction:
    /// - Extends `emby_user_accounts.expires_at` by `duration_days` and ensures account is enabled.
    /// - Assigns `group_id` membership if configured on the product.
    /// - Credits wallet granules for `points`/`granules` packs.
    pub async fn grant_order(&self, order_id: &str) -> Result<bool> {
        let now = Utc::now();
        let now_iso = now.to_rfc3339();
        let mut tx = self.store.begin_immediate().await?;

        let claimed = sqlx::query(
            r#"UPDATE payment_orders
               SET grant_status = 'done', grant_attempts = grant_attempts + 1, granted_at = ?, updated_at = ?
               WHERE order_id = ? AND pay_status = 'paid' AND grant_status NOT IN ('granted', 'done')"#,
        )
        .bind(&now_iso)
        .bind(&now_iso)
        .bind(order_id)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        if claimed.rows_affected() == 0 {
            return Ok(false);
        }

        let order_info: (String, String, String, String, String) = sqlx::query_as(
            "SELECT product_id, product_type, emby_user_id, emby_user_name, entitlement_snapshot_json FROM payment_orders WHERE order_id = ?",
        )
        .bind(order_id)
        .fetch_one(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let (product_id, product_type, emby_user_id, emby_user_name, snapshot_json) = order_info;
        let snapshot: serde_json::Value =
            serde_json::from_str(&snapshot_json).unwrap_or_else(|_| json!({}));

        let prod_fallback: Option<(i64, String)> = sqlx::query_as(
            "SELECT duration_days, group_id FROM payment_products WHERE id = ?",
        )
        .bind(&product_id)
        .fetch_optional(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let duration_days = snapshot["duration_days"]
            .as_i64()
            .filter(|&d| d > 0)
            .or_else(|| prod_fallback.as_ref().map(|p| p.0))
            .unwrap_or(0);
        let group_id = snapshot["group_id"]
            .as_str()
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .or_else(|| prod_fallback.as_ref().map(|p| p.1.clone()))
            .unwrap_or_default();

        let mut grant_result = json!({
            "product_type": product_type,
            "duration_days": duration_days,
            "group_id": group_id,
        });

        if !emby_user_id.trim().is_empty() {
            sqlx::query(
                r#"INSERT OR IGNORE INTO emby_user_accounts
                   (emby_user_id, emby_user_name, display_name, created_at, updated_at)
                   VALUES (?, ?, ?, ?, ?)"#,
            )
            .bind(&emby_user_id)
            .bind(&emby_user_name)
            .bind(&emby_user_name)
            .bind(&now_iso)
            .bind(&now_iso)
            .execute(&mut *tx)
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;

            let kind_lc = product_type.trim().to_ascii_lowercase();
            if kind_lc == "points" || kind_lc == "granules" {
                let credit = duration_days.max(1);
                sqlx::query(
                    "UPDATE emby_user_accounts SET granules = granules + ?, updated_at = ? WHERE emby_user_id = ?",
                )
                .bind(credit)
                .bind(&now_iso)
                .bind(&emby_user_id)
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;

                let (bal,): (i64,) = sqlx::query_as(
                    "SELECT granules FROM emby_user_accounts WHERE emby_user_id = ?",
                )
                .bind(&emby_user_id)
                .fetch_one(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;

                let tx_id = format!("tx_{}", Uuid::now_v7().simple());
                sqlx::query(
                    r#"INSERT INTO wallet_transactions
                       (id, emby_user_id, emby_user_name, amount_granules, balance_after, type,
                        related_type, related_id, related_order_id, idempotency_key, note, operator, created_at)
                       VALUES (?, ?, ?, ?, ?, 'purchase', 'payment_order', ?, ?, ?, ?, 'system', ?)"#,
                )
                .bind(&tx_id)
                .bind(&emby_user_id)
                .bind(&emby_user_name)
                .bind(credit)
                .bind(bal)
                .bind(order_id)
                .bind(order_id)
                .bind(format!("order-grant:{order_id}"))
                .bind(format!("支付订单 {order_id} 发放积分"))
                .bind(&now_iso)
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
                grant_result["credited_granules"] = json!(credit);
                grant_result["balance_after"] = json!(bal);
            } else if kind_lc == "permanent" || kind_lc == "whitelist" {
                sqlx::query(
                    "UPDATE emby_user_accounts SET enabled = 1, never_expires = 1, updated_at = ? WHERE emby_user_id = ?",
                )
                .bind(&now_iso)
                .bind(&emby_user_id)
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
                grant_result["never_expires"] = json!(true);
            } else if duration_days > 0 {
                let current_exp: Option<String> = sqlx::query_scalar(
                    "SELECT expires_at FROM emby_user_accounts WHERE emby_user_id = ?",
                )
                .bind(&emby_user_id)
                .fetch_optional(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?
                .flatten();

                let base = current_exp
                    .as_deref()
                    .and_then(hexgate_db::parse_compat_timestamp)
                    .filter(|dt| *dt > now)
                    .unwrap_or(now);
                let new_exp = (base + ChronoDuration::days(duration_days)).to_rfc3339();

                sqlx::query(
                    "UPDATE emby_user_accounts SET enabled = 1, expires_at = ?, updated_at = ? WHERE emby_user_id = ?",
                )
                .bind(&new_exp)
                .bind(&now_iso)
                .bind(&emby_user_id)
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
                grant_result["expires_at"] = json!(new_exp);
            }

            if !group_id.trim().is_empty() {
                sqlx::query(
                    "INSERT OR IGNORE INTO emby_user_group_members (group_id, user_id, created_at) VALUES (?, ?, ?)",
                )
                .bind(&group_id)
                .bind(&emby_user_id)
                .bind(&now_iso)
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
            }
        }

        sqlx::query(
            "UPDATE payment_orders SET grant_result_json = ?, updated_at = ? WHERE order_id = ?",
        )
        .bind(grant_result.to_string())
        .bind(&now_iso)
        .bind(order_id)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        tx.commit()
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(true)
    }

    pub async fn close_order(&self, order_id: &str) -> Result<bool> {
        let now = Utc::now().to_rfc3339();
        let mut tx = self.store.begin_immediate().await?;

        let meta: Option<(String, String, String, i64, i64, i64)> = sqlx::query_as(
            "SELECT product_id, emby_user_id, emby_user_name, stock_reserved, points_held, points_used FROM payment_orders WHERE order_id = ? AND pay_status = 'unpaid'",
        )
        .bind(order_id)
        .fetch_optional(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let Some((product_id, emby_user_id, emby_user_name, stock_reserved, points_held, points_used)) =
            meta
        else {
            return Ok(false);
        };

        let res = sqlx::query(
            "UPDATE payment_orders SET pay_status = 'closed', stock_reserved = 0, points_held = 0, updated_at = ? WHERE order_id = ? AND pay_status = 'unpaid'",
        )
        .bind(&now)
        .bind(order_id)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        if res.rows_affected() == 0 {
            return Ok(false);
        }

        if stock_reserved > 0 {
            let _ = sqlx::query(
                "UPDATE payment_products SET reserved = MAX(reserved - 1, 0), updated_at = ? WHERE id = ?",
            )
            .bind(&now)
            .bind(&product_id)
            .execute(&mut *tx)
            .await;
        }

        if points_held > 0 && points_used > 0 && !emby_user_id.trim().is_empty() {
            sqlx::query(
                "UPDATE emby_user_accounts SET granules = granules + ?, updated_at = ? WHERE emby_user_id = ?",
            )
            .bind(points_used)
            .bind(&now)
            .bind(&emby_user_id)
            .execute(&mut *tx)
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;

            if let Ok((bal,)) = sqlx::query_as::<_, (i64,)>(
                "SELECT granules FROM emby_user_accounts WHERE emby_user_id = ?",
            )
            .bind(&emby_user_id)
            .fetch_one(&mut *tx)
            .await
            {
                let tx_id = format!("tx_{}", Uuid::now_v7().simple());
                let _ = sqlx::query(
                    r#"INSERT INTO wallet_transactions
                       (id, emby_user_id, emby_user_name, amount_granules, balance_after, type,
                        related_type, related_id, related_order_id, idempotency_key, note, operator, created_at)
                       VALUES (?, ?, ?, ?, ?, 'order_refund_hold', 'payment_order', ?, ?, ?, ?, 'system', ?)"#,
                )
                .bind(&tx_id)
                .bind(&emby_user_id)
                .bind(&emby_user_name)
                .bind(points_used)
                .bind(bal)
                .bind(order_id)
                .bind(order_id)
                .bind(format!("order-unhold:{order_id}"))
                .bind(format!("关闭订单 {order_id} 退还冻结积分"))
                .bind(&now)
                .execute(&mut *tx)
                .await;
            }
        }

        tx.commit()
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(true)
    }

    /// Close all unpaid orders whose `expires_at` timestamp is due, releasing reserved stock and
    /// refunding held points atomically via `close_order`.
    pub async fn expire_unpaid_orders(&self, limit: i64) -> Result<usize> {
        let now = Utc::now();
        let candidates: Vec<(String, String)> = sqlx::query_as(
            "SELECT order_id, expires_at FROM payment_orders WHERE pay_status = 'unpaid' AND expires_at IS NOT NULL AND expires_at != '' ORDER BY created_at ASC LIMIT ?",
        )
        .bind(limit.clamp(1, 500))
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let mut expired = 0usize;
        for (order_id, expires_at) in candidates {
            if hexgate_db::is_timestamp_due(&expires_at, now)
                && self.close_order(&order_id).await.unwrap_or(false)
            {
                expired += 1;
            }
        }
        Ok(expired)
    }

    pub async fn refund_order(
        &self,
        order_id: &str,
        reason: &str,
        operator: &str,
    ) -> Result<String> {
        let now = Utc::now().to_rfc3339();
        let mut tx = self.store.begin_immediate().await?;

        let order: Option<(String, String, i64)> = sqlx::query_as(
            "SELECT provider, provider_order_id, amount_cents FROM payment_orders WHERE order_id = ? AND pay_status = 'paid'",
        )
        .bind(order_id)
        .fetch_optional(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        let Some((provider, provider_order_id, amount_cents)) = order else {
            return Err(HexError::InvalidInput("only paid orders can be refunded".into()));
        };

        // Atomic CAS prevents concurrent duplicate refunds
        let cas = sqlx::query(
            "UPDATE payment_orders SET pay_status = 'refunded', refunded_cents = amount_cents, updated_at = ? WHERE order_id = ? AND pay_status = 'paid'",
        )
        .bind(&now)
        .bind(order_id)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        if cas.rows_affected() == 0 {
            return Err(HexError::InvalidInput("order already refunded or not paid".into()));
        }

        let refund_id = format!("ref_{}", Uuid::now_v7().simple());
        sqlx::query(
            r#"INSERT INTO payment_refunds
               (id, order_id, provider, provider_order_id, amount_cents, status, reason, operator, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, 'success', ?, ?, ?, ?)"#,
        )
        .bind(&refund_id)
        .bind(order_id)
        .bind(&provider)
        .bind(&provider_order_id)
        .bind(amount_cents)
        .bind(reason)
        .bind(operator)
        .bind(&now)
        .bind(&now)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        tx.commit()
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(refund_id)
    }

    pub async fn stats(&self) -> Result<PaymentStats> {
        let (total_orders,): (i64,) = sqlx::query_as("SELECT COUNT(*) FROM payment_orders")
            .fetch_one(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        let (paid_orders, total_revenue_cents): (i64, i64) = sqlx::query_as(
            "SELECT COUNT(*), COALESCE(SUM(amount_cents), 0) FROM payment_orders WHERE pay_status = 'paid'",
        )
        .fetch_one(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        let (total_refunded_cents,): (i64,) =
            sqlx::query_as("SELECT COALESCE(SUM(refunded_cents), 0) FROM payment_orders")
                .fetch_one(self.store.pool())
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
        let (pending_grant_orders,): (i64,) = sqlx::query_as(
            "SELECT COUNT(*) FROM payment_orders WHERE pay_status = 'paid' AND grant_status NOT IN ('granted', 'done')",
        )
        .fetch_one(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(PaymentStats {
            total_orders,
            paid_orders,
            total_revenue_cents,
            total_refunded_cents,
            pending_grant_orders,
        })
    }

    pub async fn export_reconcile_csv(&self) -> Result<String> {
        let orders = self.list_orders(None, 500).await?;
        let mut csv = String::from(
            "order_id,product_id,emby_user_id,provider,amount_cents,pay_status,grant_status,created_at\n",
        );
        for o in orders {
            csv.push_str(&format!(
                "{},{},{},{},{},{},{},{}\n",
                o.order_id,
                o.product_id,
                o.emby_user_id,
                o.provider,
                o.amount_cents,
                o.pay_status,
                o.grant_status,
                o.created_at
            ));
        }
        Ok(csv)
    }
}

fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff = 0u8;
    for (&x, &y) in a.iter().zip(b.iter()) {
        diff |= x ^ y;
    }
    diff == 0
}

/// Parse a decimal yuan amount string (e.g. `"15.00"`, `"0.01"`, `"15"`) into exact integer cents.
pub fn parse_yuan_to_cents(raw: &str) -> Result<i64> {
    let s = raw.trim();
    if s.is_empty() || s.starts_with('-') {
        return Err(HexError::InvalidInput(format!("invalid payment amount: {raw}")));
    }
    let s = s.strip_prefix('+').unwrap_or(s);
    let mut parts = s.split('.');
    let whole_str = parts.next().unwrap_or("");
    let frac_str = parts.next();
    if parts.next().is_some()
        || whole_str.is_empty()
        || !whole_str.chars().all(|c| c.is_ascii_digit())
    {
        return Err(HexError::InvalidInput(format!("invalid payment amount: {raw}")));
    }
    let whole: i64 = whole_str
        .parse()
        .map_err(|_| HexError::InvalidInput(format!("payment amount overflow: {raw}")))?;
    let frac_cents: i64 = match frac_str {
        None | Some("") => 0,
        Some(f) if f.chars().all(|c| c.is_ascii_digit()) => {
            if f.len() == 1 {
                f.parse::<i64>().unwrap_or(0) * 10
            } else if f.len() == 2 {
                f.parse::<i64>().unwrap_or(0)
            } else if f[2..].chars().all(|c| c == '0') {
                f[..2].parse::<i64>().unwrap_or(0)
            } else {
                return Err(HexError::InvalidInput(format!(
                    "payment amount has sub-cent precision: {raw}"
                )));
            }
        }
        Some(_) => {
            return Err(HexError::InvalidInput(format!("invalid payment amount: {raw}")));
        }
    };
    whole
        .checked_mul(100)
        .and_then(|v| v.checked_add(frac_cents))
        .ok_or_else(|| HexError::InvalidInput(format!("payment amount overflow: {raw}")))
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
    let expected = sign_epay_params(params, secret).to_ascii_lowercase();
    let provided = provided_sign.trim().to_ascii_lowercase();
    constant_time_eq(expected.as_bytes(), provided.as_bytes())
}

/// Standard XorPay callback MD5 signature: `md5(aoid + order_id + pay_price + pay_time + app_secret)`.
pub fn sign_xorpay_callback(
    aoid: &str,
    order_id: &str,
    pay_price: &str,
    pay_time: &str,
    app_secret: &str,
) -> String {
    let raw = format!("{aoid}{order_id}{pay_price}{pay_time}{app_secret}");
    let mut hasher = Md5::new();
    hasher.update(raw.as_bytes());
    hex::encode(hasher.finalize())
}

pub fn verify_xorpay_signature(
    aoid: &str,
    order_id: &str,
    pay_price: &str,
    pay_time: &str,
    app_secret: &str,
    provided_sign: &str,
) -> bool {
    let expected =
        sign_xorpay_callback(aoid, order_id, pay_price, pay_time, app_secret).to_ascii_lowercase();
    let provided = provided_sign.trim().to_ascii_lowercase();
    constant_time_eq(expected.as_bytes(), provided.as_bytes())
}
