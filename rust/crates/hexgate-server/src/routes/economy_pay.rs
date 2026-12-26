//! User portal economy (/api/my/*), admin points (/api/admin/points/*),
//! public payment (/api/public/pay/*) & admin payment (/api/admin/pay/*).

use std::collections::BTreeMap;

use axum::body::Bytes;
use axum::extract::{Path, Query, RawQuery, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post, put};
use axum::{Json, Router};
use hexgate_services::{
    parse_yuan_to_cents, verify_epay_signature, verify_xorpay_signature, CreateOrderRequest,
    PaymentProductRow, PointsShopItemRow,
};
use serde::Deserialize;
use serde_json::{json, Value};

use crate::auth::{decode_token, extract_bearer_header, issue_user_token, AdminAuth, UserAuth};
use crate::routes::api_err;
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        // Public user portal login & public pay
        .route("/api/public/my/login", post(user_portal_login))
        .route("/api/public/pay/products", get(public_pay_products))
        .route("/api/public/pay/preview-discount", post(public_preview_discount))
        .route("/api/public/pay/orders", post(public_create_order))
        .route("/api/public/pay/orders/{order_id}", get(public_get_order))
        .route(
            "/api/public/pay/orders/{order_id}/refresh",
            post(public_get_order),
        )
        .route(
            "/api/public/pay/notify/{provider}",
            get(public_pay_notify).post(public_pay_notify),
        )
        .route(
            "/api/public/pay/callback/xorpay",
            get(public_xorpay_callback).post(public_xorpay_callback),
        )
        // User Portal (/api/my/*)
        .route("/api/my/me", get(my_me))
        .route("/api/my/checkin", post(my_checkin))
        .route("/api/my/shop", get(my_shop))
        .route("/api/my/shop/redeem", post(my_redeem_legacy))
        .route("/api/my/shop/{id}/redeem", post(my_redeem_by_id))
        .route("/api/my/unban", post(my_unban))
        .route("/api/my/transactions", get(my_transactions))
        .route("/api/my/orders", get(my_orders))
        .route("/api/my/invites", get(my_list_invites).post(my_create_invite))
        .route("/api/my/coupons/claim", post(my_claim_coupon))
        .route("/api/my/coupons/create", post(my_create_coupon))
        .route("/api/my/coupons/mine", get(my_list_coupons))
        // Admin Points (/api/admin/points/*)
        .route(
            "/api/admin/points/items",
            get(admin_list_points_items).post(admin_save_points_item),
        )
        .route(
            "/api/admin/points/items/{id}",
            put(admin_update_points_item).delete(admin_delete_points_item),
        )
        .route("/api/admin/points/items/seed", post(admin_seed_points_items))
        .route("/api/admin/points/airdrop", post(admin_points_airdrop))
        .route(
            "/api/admin/points/redpackets",
            get(admin_list_redpackets).post(admin_create_redpacket),
        )
        .route(
            "/api/admin/points/redpackets/{id}",
            put(admin_toggle_redpacket),
        )
        .route("/api/admin/points/redeems", get(admin_list_redeems))
        .route("/api/admin/points/transactions", get(admin_list_transactions))
        .route("/api/admin/points/stats", get(admin_points_stats))
        .route(
            "/api/admin/points/settings",
            get(admin_get_points_settings).put(admin_put_points_settings),
        )
        .route("/api/admin/points/grace/run", post(admin_run_grace))
        // Admin Pay (/api/admin/pay/*)
        .route(
            "/api/admin/pay/products",
            get(admin_list_pay_products).post(admin_save_pay_product),
        )
        .route(
            "/api/admin/pay/products/{id}",
            put(admin_update_pay_product).delete(admin_delete_pay_product),
        )
        .route("/api/admin/pay/products/seed", post(admin_seed_pay_products))
        .route("/api/admin/pay/orders", get(admin_list_pay_orders))
        .route("/api/admin/pay/orders/{order_id}", get(admin_get_pay_order))
        .route(
            "/api/admin/pay/orders/{order_id}/retry-grant",
            post(admin_grant_pay_order),
        )
        .route(
            "/api/admin/pay/orders/{order_id}/close",
            post(admin_close_pay_order),
        )
        .route(
            "/api/admin/pay/orders/{order_id}/refund",
            post(admin_refund_pay_order),
        )
        .route("/api/admin/pay/stats", get(admin_pay_stats))
        .route("/api/admin/pay/reconcile/report", get(admin_pay_stats))
        .route(
            "/api/admin/pay/reconcile/export",
            get(admin_export_reconcile_csv),
        )
        .route("/api/admin/pay/readiness", get(admin_pay_readiness))
}

#[derive(Deserialize)]
struct UserPortalLoginReq {
    #[serde(default, alias = "emby_user_name")]
    username: String,
    #[serde(default)]
    password: String,
}

#[derive(Deserialize)]
struct EmbyAuthResp {
    #[serde(rename = "User")]
    user: Option<EmbyAuthUser>,
}

#[derive(Deserialize)]
struct EmbyAuthUser {
    #[serde(rename = "Id")]
    id: String,
    #[serde(rename = "Name")]
    name: String,
}

async fn user_portal_login(
    State(state): State<AppState>,
    Json(req): Json<UserPortalLoginReq>,
) -> Response {
    let username = req.username.trim();
    let password = req.password.as_str();
    if username.is_empty() || password.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "username and password are required");
    }

    let (emby_url, emby_api_key) = {
        let cfg = state.config.read();
        (cfg.emby.url.trim().to_owned(), cfg.emby.api_key.trim().to_owned())
    };
    if emby_url.is_empty() {
        return api_err(
            StatusCode::SERVICE_UNAVAILABLE,
            "emby server is not configured for user portal login",
        );
    }

    let auth_url = format!(
        "{}/emby/Users/AuthenticateByName",
        emby_url.trim_end_matches('/')
    );
    let client = reqwest::Client::builder()
        .timeout(std::time::Duration::from_secs(10))
        .build()
        .unwrap_or_default();
    let mut http_req = client
        .post(&auth_url)
        .header(
            "X-Emby-Authorization",
            r#"MediaBrowser Client="Hexgate", Device="Web", DeviceId="hexgate-portal", Version="1.0""#,
        )
        .json(&json!({ "Username": username, "Pw": password }));
    if !emby_api_key.is_empty() {
        http_req = http_req.header("X-Emby-Token", emby_api_key);
    }

    let resp = match http_req.send().await {
        Ok(r) => r,
        Err(e) => {
            return api_err(
                StatusCode::BAD_GATEWAY,
                format!("emby authentication request failed: {e}"),
            );
        }
    };

    if resp.status() == StatusCode::UNAUTHORIZED || resp.status() == StatusCode::FORBIDDEN {
        return api_err(StatusCode::UNAUTHORIZED, "invalid emby username or password");
    }
    if !resp.status().is_success() {
        return api_err(
            StatusCode::UNAUTHORIZED,
            format!("emby authentication rejected ({})", resp.status()),
        );
    }

    let parsed: EmbyAuthResp = match resp.json().await {
        Ok(p) => p,
        Err(e) => {
            return api_err(
                StatusCode::BAD_GATEWAY,
                format!("invalid emby auth response: {e}"),
            );
        }
    };
    let Some(emby_user) = parsed.user.filter(|u| !u.id.trim().is_empty()) else {
        return api_err(StatusCode::UNAUTHORIZED, "emby user identity missing");
    };

    if let Err(e) = state
        .services
        .economy
        .ensure_user_account(&emby_user.id, &emby_user.name)
        .await
    {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }
    match issue_user_token(&state.jwt_secret(), &emby_user.id, &emby_user.name, 72) {
        Ok(token) => Json(json!({
            "token": token,
            "emby_user_id": emby_user.id,
            "emby_user_name": emby_user.name,
            "user": emby_user.name,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    }
}

async fn my_me(UserAuth(claims): UserAuth, State(state): State<AppState>) -> Response {
    match state
        .services
        .economy
        .ensure_user_account(&claims.sub, &claims.sub)
        .await
    {
        Ok(acc) => Json(acc).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn my_checkin(UserAuth(claims): UserAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.daily_checkin(&claims.sub).await {
        Ok(res) => Json(res).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn my_shop(_auth: UserAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.list_shop_items(false).await {
        Ok(items) => Json(items).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RedeemReq {
    #[serde(alias = "item_id")]
    item_code: String,
}

async fn my_redeem_legacy(
    UserAuth(claims): UserAuth,
    State(state): State<AppState>,
    Json(req): Json<RedeemReq>,
) -> Response {
    match state
        .services
        .economy
        .redeem_shop_item(&claims.sub, &req.item_code)
        .await
    {
        Ok(balance) => Json(json!({ "balance_after": balance })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn my_redeem_by_id(
    UserAuth(claims): UserAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state
        .services
        .economy
        .redeem_shop_item_by_id(&claims.sub, &id)
        .await
    {
        Ok((order, balance)) => {
            Json(json!({ "order": order, "balance_after": balance })).into_response()
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn my_unban(UserAuth(claims): UserAuth, State(state): State<AppState>) -> Response {
    let fee_granules: i64 = state
        .services
        .economy
        .get_settings()
        .await
        .ok()
        .and_then(|m| m.get("unban_fee_granules").and_then(|s| s.parse::<i64>().ok()))
        .filter(|&v| v > 0)
        .unwrap_or(50);

    let balance = match state
        .services
        .economy
        .self_unban(&claims.sub, fee_granules)
        .await
    {
        Ok(b) => b,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };

    // When Emby is configured, read full user Policy first, flip ONLY IsDisabled=false, and POST
    // back using X-Emby-Token header so existing permissions/folders are never wiped.
    // On upstream failure, atomically revert the unban and refund granules.
    let (emby_url, emby_api_key) = {
        let cfg = state.config.read();
        (
            cfg.emby.url.trim().to_owned(),
            cfg.emby.api_key.trim().to_owned(),
        )
    };
    let mut emby_synced = false;
    if !emby_url.is_empty() && !emby_api_key.is_empty() {
        let base = emby_url.trim_end_matches('/');
        let uid = urlencoding::encode(&claims.sub);
        let client = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(10))
            .build()
            .unwrap_or_default();

        let sync_res: Result<(), String> = async {
            let user_resp = client
                .get(format!("{base}/emby/Users/{uid}"))
                .header("X-Emby-Token", &emby_api_key)
                .send()
                .await
                .map_err(|e| format!("emby get user failed: {e}"))?;
            if !user_resp.status().is_success() {
                return Err(format!("emby get user status {}", user_resp.status()));
            }
            let user_json: Value = user_resp
                .json()
                .await
                .map_err(|e| format!("emby user JSON decode failed: {e}"))?;
            let mut policy = user_json
                .get("Policy")
                .and_then(|v| v.as_object())
                .cloned()
                .ok_or_else(|| "emby user response missing Policy object".to_owned())?;
            policy.insert("IsDisabled".into(), Value::Bool(false));

            let post_resp = client
                .post(format!("{base}/emby/Users/{uid}/Policy"))
                .header("X-Emby-Token", &emby_api_key)
                .json(&Value::Object(policy))
                .send()
                .await
                .map_err(|e| format!("emby update policy failed: {e}"))?;
            if !post_resp.status().is_success() {
                return Err(format!("emby update policy status {}", post_resp.status()));
            }
            Ok(())
        }
        .await;

        match sync_res {
            Ok(()) => emby_synced = true,
            Err(err_msg) => {
                let _ = state
                    .services
                    .economy
                    .revert_self_unban(&claims.sub, fee_granules)
                    .await;
                return api_err(
                    StatusCode::BAD_GATEWAY,
                    format!("emby unban sync failed (points refunded): {err_msg}"),
                );
            }
        }
    }

    Json(json!({
        "unbanned": true,
        "balance_after": balance,
        "emby_synced": emby_synced,
    }))
    .into_response()
}

async fn my_transactions(UserAuth(claims): UserAuth, State(state): State<AppState>) -> Response {
    match state
        .services
        .economy
        .list_transactions(Some(&claims.sub), 100)
        .await
    {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn my_orders(UserAuth(claims): UserAuth, State(state): State<AppState>) -> Response {
    match state
        .services
        .payment
        .list_orders(Some(&claims.sub), 100)
        .await
    {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn my_list_invites(UserAuth(claims): UserAuth, State(state): State<AppState>) -> Response {
    match state.services.monitor.list_invites(Some(&claims.sub)).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn my_create_invite(UserAuth(claims): UserAuth, State(state): State<AppState>) -> Response {
    let (charged, _balance) = match state
        .services
        .economy
        .charge_for_user_invite(&claims.sub, 200)
        .await
    {
        Ok(res) => res,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };

    match state
        .services
        .monitor
        .create_invite(1, 72, 30, "", &claims.sub, &claims.sub, "user invite")
        .await
    {
        Ok(inv) => Json(inv).into_response(),
        Err(e) => {
            if charged > 0 {
                let _ = state
                    .services
                    .economy
                    .admin_airdrop(
                        std::slice::from_ref(&claims.sub),
                        charged,
                        "invite create failed refund",
                        "system",
                    )
                    .await;
            }
            api_err(StatusCode::BAD_REQUEST, e.to_string())
        }
    }
}

#[derive(Deserialize)]
struct ClaimCouponReq {
    code: String,
}

async fn my_claim_coupon(
    UserAuth(claims): UserAuth,
    State(state): State<AppState>,
    Json(req): Json<ClaimCouponReq>,
) -> Response {
    match state
        .services
        .economy
        .claim_coupon(&claims.sub, &req.code)
        .await
    {
        Ok(res) => Json(res).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

#[derive(Deserialize)]
struct CreateCouponReq {
    #[serde(default)]
    code: String,
    #[serde(default)]
    title: String,
    per_claim_granules: i64,
    max_claims: i64,
    #[serde(default)]
    split_mode: String,
    #[serde(default)]
    expires_in_hours: Option<i64>,
    #[serde(default)]
    note: String,
}

async fn my_create_coupon(
    UserAuth(claims): UserAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateCouponReq>,
) -> Response {
    match state
        .services
        .economy
        .create_coupon_with_options(
            &req.code,
            &req.title,
            "user",
            &claims.sub,
            req.per_claim_granules,
            req.max_claims,
            &req.split_mode,
            req.expires_in_hours,
            &req.note,
        )
        .await
    {
        Ok(cpn) => Json(cpn).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn my_list_coupons(UserAuth(claims): UserAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.list_coupons(Some(&claims.sub)).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Admin Points
// =============================================================================

async fn admin_list_points_items(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.list_shop_items(true).await {
        Ok(items) => Json(items).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_save_points_item(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(item): Json<PointsShopItemRow>,
) -> Response {
    match state.services.economy.save_shop_item(&item).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn admin_update_points_item(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(mut item): Json<PointsShopItemRow>,
) -> Response {
    item.id = id;
    match state.services.economy.save_shop_item(&item).await {
        Ok(saved_id) => Json(json!({ "id": saved_id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn admin_delete_points_item(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.services.economy.delete_shop_item(&id).await {
        Ok(n) => Json(json!({ "deleted": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_seed_points_items(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.seed_default_shop_items().await {
        Ok(n) => Json(json!({ "seeded": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct AirdropReq {
    user_ids: Vec<String>,
    amount_granules: i64,
    #[serde(default)]
    note: String,
}

async fn admin_points_airdrop(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<AirdropReq>,
) -> Response {
    match state
        .services
        .economy
        .admin_airdrop(&req.user_ids, req.amount_granules, &req.note, &claims.sub)
        .await
    {
        Ok(n) => Json(json!({ "applied": n })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn admin_list_redpackets(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.list_coupons(None).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_create_redpacket(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateCouponReq>,
) -> Response {
    match state
        .services
        .economy
        .create_coupon_with_options(
            &req.code,
            &req.title,
            "admin",
            &claims.sub,
            req.per_claim_granules,
            req.max_claims,
            &req.split_mode,
            req.expires_in_hours,
            &req.note,
        )
        .await
    {
        Ok(cpn) => Json(cpn).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

#[derive(Deserialize)]
struct ToggleReq {
    enabled: bool,
}

async fn admin_toggle_redpacket(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<ToggleReq>,
) -> Response {
    match state
        .services
        .economy
        .set_coupon_enabled(&id, req.enabled)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_list_redeems(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.list_redeem_orders(200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_list_transactions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.list_transactions(None, 200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_points_stats(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.stats().await {
        Ok(st) => Json(st).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_get_points_settings(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.get_settings().await {
        Ok(map) => Json(map).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_put_points_settings(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(map): Json<BTreeMap<String, String>>,
) -> Response {
    match state.services.economy.put_settings(&map).await {
        Ok(()) => Json(json!({ "saved": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_run_grace(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.economy.run_grace_pass(10).await {
        Ok(processed) => Json(json!({ "processed": processed })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Public & Admin Payment
// =============================================================================

async fn public_pay_products(State(state): State<AppState>) -> Response {
    match state.services.payment.list_products(false).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct PreviewDiscountReq {
    product_id: String,
    points_to_use: i64,
    #[serde(default)]
    #[allow(dead_code)]
    points_per_yuan: Option<i64>,
}

async fn public_preview_discount(
    State(state): State<AppState>,
    Json(req): Json<PreviewDiscountReq>,
) -> Response {
    // Always use authoritative server exchange rate (DB setting or default 100); never trust
    // client-supplied points_per_yuan.
    match state
        .services
        .payment
        .preview_discount(&req.product_id, req.points_to_use, 100)
        .await
    {
        Ok(prev) => Json(prev).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn public_create_order(
    State(state): State<AppState>,
    headers: HeaderMap,
    Json(mut req): Json<CreateOrderRequest>,
) -> Response {
    let user_claims = extract_bearer_header(&headers)
        .and_then(|tok| decode_token(&state.jwt_secret(), &tok).ok())
        .filter(|c| c.role == "user" && !c.emby_user_id.trim().is_empty());

    match user_claims {
        Some(claims) => {
            // Bind identity strictly to the authenticated JWT so callers cannot forge another
            // user's emby_user_id or spend another user's granules.
            req.emby_user_id = claims.emby_user_id;
            req.emby_user_name = claims.user;
        }
        None => {
            if req.points_used > 0 || !req.emby_user_id.trim().is_empty() {
                return api_err(
                    StatusCode::UNAUTHORIZED,
                    "user portal authentication required to bind emby_user_id or spend points",
                );
            }
        }
    }

    match state.services.payment.create_order(&req).await {
        Ok(order) => Json(order).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct OrderTokenQuery {
    #[serde(default, alias = "token")]
    query_token: String,
}

async fn public_get_order(
    State(state): State<AppState>,
    Path(order_id): Path<String>,
    Query(q): Query<OrderTokenQuery>,
    headers: HeaderMap,
) -> Response {
    let token = if !q.query_token.trim().is_empty() {
        q.query_token.trim().to_owned()
    } else {
        headers
            .get("x-order-token")
            .and_then(|v| v.to_str().ok())
            .map(str::trim)
            .unwrap_or_default()
            .to_owned()
    };

    match state
        .services
        .payment
        .verify_query_token(&order_id, &token)
        .await
    {
        Ok(true) => {}
        Ok(false) => return api_err(StatusCode::FORBIDDEN, "invalid or missing query_token"),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }

    match state.services.payment.get_order(&order_id).await {
        Ok(Some(order)) => Json(order).into_response(),
        Ok(None) => api_err(StatusCode::NOT_FOUND, "order not found"),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

fn parse_urlencoded_into(raw: &str, out: &mut BTreeMap<String, String>) {
    for pair in raw.split('&') {
        if pair.is_empty() {
            continue;
        }
        let (k, v) = match pair.split_once('=') {
            Some((k, v)) => (k, v),
            None => (pair, ""),
        };
        let key = urlencoding::decode(&k.replace('+', " "))
            .map(|c| c.into_owned())
            .unwrap_or_else(|_| k.to_owned());
        let val = urlencoding::decode(&v.replace('+', " "))
            .map(|c| c.into_owned())
            .unwrap_or_else(|_| v.to_owned());
        if !key.is_empty() {
            out.insert(key, val);
        }
    }
}

/// Extract payment callback parameters from query string, form-urlencoded body, or JSON body.
/// Returns `(params, is_json_request)`.
fn extract_callback_params(
    headers: &HeaderMap,
    raw_query: Option<&str>,
    body: &[u8],
) -> (BTreeMap<String, String>, bool) {
    let mut params = BTreeMap::new();
    if let Some(q) = raw_query {
        parse_urlencoded_into(q, &mut params);
    }
    let content_type = headers
        .get(axum::http::header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_ascii_lowercase();
    let trimmed = std::str::from_utf8(body).unwrap_or("").trim();
    let looks_json = content_type.contains("application/json") || trimmed.starts_with('{');
    if !trimmed.is_empty() {
        if looks_json {
            if let Ok(Value::Object(map)) = serde_json::from_str::<Value>(trimmed) {
                for (k, v) in map {
                    let s = match v {
                        Value::String(s) => s,
                        Value::Number(n) => n.to_string(),
                        Value::Bool(b) => b.to_string(),
                        Value::Null => String::new(),
                        other => other.to_string(),
                    };
                    params.insert(k, s);
                }
            }
        } else {
            parse_urlencoded_into(trimmed, &mut params);
        }
    }
    (params, looks_json)
}

async fn public_pay_notify(
    State(state): State<AppState>,
    Path(_provider): Path<String>,
    headers: HeaderMap,
    RawQuery(raw_query): RawQuery,
    body: Bytes,
) -> Response {
    let secret = state
        .config
        .read()
        .system
        .effective_payment_secret()
        .to_owned();
    if secret.is_empty() {
        return api_err(
            StatusCode::SERVICE_UNAVAILABLE,
            "payment webhook secret is not configured",
        );
    }
    let (params, is_json) = extract_callback_params(&headers, raw_query.as_deref(), &body);
    let sign = params.get("sign").cloned().unwrap_or_default();
    if sign.trim().is_empty() || !verify_epay_signature(&params, &secret, &sign) {
        return api_err(StatusCode::UNAUTHORIZED, "invalid payment signature");
    }
    if let Some(status) = params.get("trade_status").map(|s| s.trim())
        && !status.is_empty()
        && status != "TRADE_SUCCESS"
    {
        return if is_json {
            Json(json!({ "ok": true, "transitioned": false, "granted": false, "ignored_status": status }))
                .into_response()
        } else {
            (StatusCode::OK, "success").into_response()
        };
    }
    let order_no = params.get("out_trade_no").cloned().unwrap_or_default();
    let trade_no = params.get("trade_no").cloned().unwrap_or_default();
    if order_no.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "out_trade_no is required");
    }
    let paid_cents = match params.get("money").map(|s| s.trim()).filter(|s| !s.is_empty()) {
        Some(raw_money) => match parse_yuan_to_cents(raw_money) {
            Ok(cents) => Some(cents),
            Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
        },
        None => None,
    };
    match state
        .services
        .payment
        .mark_order_paid_checked(&order_no, &trade_no, paid_cents)
        .await
    {
        Ok(updated) => {
            let granted = if updated {
                state
                    .services
                    .payment
                    .grant_order(&order_no)
                    .await
                    .unwrap_or(false)
            } else {
                false
            };
            if is_json {
                Json(json!({ "ok": true, "transitioned": updated, "granted": granted }))
                    .into_response()
            } else {
                (StatusCode::OK, "success").into_response()
            }
        }
        Err(hexgate_core::HexError::InvalidInput(msg)) => api_err(StatusCode::BAD_REQUEST, msg),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn public_xorpay_callback(
    State(state): State<AppState>,
    headers: HeaderMap,
    RawQuery(raw_query): RawQuery,
    body: Bytes,
) -> Response {
    let secret = state
        .config
        .read()
        .system
        .effective_payment_secret()
        .to_owned();
    if secret.is_empty() {
        return api_err(
            StatusCode::SERVICE_UNAVAILABLE,
            "payment webhook secret is not configured",
        );
    }
    let (params, is_json) = extract_callback_params(&headers, raw_query.as_deref(), &body);
    let aoid = params.get("aoid").cloned().unwrap_or_default();
    let order_id = params.get("order_id").cloned().unwrap_or_default();
    let pay_price = params.get("pay_price").cloned().unwrap_or_default();
    let pay_time = params.get("pay_time").cloned().unwrap_or_default();
    let sign = params.get("sign").cloned().unwrap_or_default();

    if sign.trim().is_empty()
        || !verify_xorpay_signature(&aoid, &order_id, &pay_price, &pay_time, &secret, &sign)
    {
        return api_err(StatusCode::UNAUTHORIZED, "invalid xorpay signature");
    }
    if order_id.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "order_id is required");
    }
    let paid_cents = match parse_yuan_to_cents(&pay_price) {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };
    match state
        .services
        .payment
        .mark_order_paid_checked(&order_id, &aoid, Some(paid_cents))
        .await
    {
        Ok(updated) => {
            let granted = if updated {
                state
                    .services
                    .payment
                    .grant_order(&order_id)
                    .await
                    .unwrap_or(false)
            } else {
                false
            };
            if is_json {
                Json(json!({ "ok": true, "transitioned": updated, "granted": granted }))
                    .into_response()
            } else {
                (StatusCode::OK, "success").into_response()
            }
        }
        Err(hexgate_core::HexError::InvalidInput(msg)) => api_err(StatusCode::BAD_REQUEST, msg),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_list_pay_products(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.payment.list_products(true).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_save_pay_product(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(p): Json<PaymentProductRow>,
) -> Response {
    match state.services.payment.save_product(&p).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn admin_update_pay_product(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(mut p): Json<PaymentProductRow>,
) -> Response {
    p.id = id;
    match state.services.payment.save_product(&p).await {
        Ok(saved) => Json(json!({ "id": saved })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn admin_delete_pay_product(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.services.payment.delete_product(&id).await {
        Ok(n) => Json(json!({ "deleted": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_seed_pay_products(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.payment.seed_default_products().await {
        Ok(n) => Json(json!({ "seeded": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_list_pay_orders(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.payment.list_orders(None, 200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_get_pay_order(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(order_id): Path<String>,
) -> Response {
    match state.services.payment.get_order(&order_id).await {
        Ok(Some(order)) => Json(order).into_response(),
        Ok(None) => api_err(StatusCode::NOT_FOUND, "order not found"),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_grant_pay_order(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(order_id): Path<String>,
) -> Response {
    match state.services.payment.grant_order(&order_id).await {
        Ok(granted) => Json(json!({ "granted": granted })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_close_pay_order(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(order_id): Path<String>,
) -> Response {
    match state.services.payment.close_order(&order_id).await {
        Ok(closed) => Json(json!({ "closed": closed })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RefundReq {
    #[serde(default)]
    reason: String,
}

async fn admin_refund_pay_order(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Path(order_id): Path<String>,
    Json(req): Json<RefundReq>,
) -> Response {
    match state
        .services
        .payment
        .refund_order(&order_id, &req.reason, &claims.sub)
        .await
    {
        Ok(refund_id) => Json(json!({ "refund_id": refund_id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn admin_pay_stats(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.payment.stats().await {
        Ok(st) => Json(st).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_export_reconcile_csv(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.payment.export_reconcile_csv().await {
        Ok(csv) => (
            StatusCode::OK,
            [(axum::http::header::CONTENT_TYPE, "text/csv; charset=utf-8")],
            csv,
        )
            .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn admin_pay_readiness(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let has_secret = !state
        .config
        .read()
        .system
        .effective_payment_secret()
        .is_empty();
    Json(json!({ "ready": has_secret, "webhook_secret_configured": has_secret }))
}
