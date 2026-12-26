//! HexPool collaborative rapid-assist, PT custom adapters & browser extension sync, OpenAPI & MCP.

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use hexgate_core::config::PtCookieSyncConfig;
use hexgate_db::{CustomPtAdapterRow, HexPoolPublishedFileRow};
use hexgate_services::{
    fetch_cookiecloud, format_cookie_header, match_domain_cookies, ChallengeRequest,
};
use hmac::{Hmac, Mac};
use serde::Deserialize;
use serde_json::{json, Value};
use sha2::Sha256;
use uuid::Uuid;

use crate::auth::{constant_time_eq, extract_bearer_header, AdminAuth};
use crate::routes::{api_err, load_stored_token};
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        // HexPool public challenge & admin routes
        .route("/api/hexpool/callback/challenge", post(hexpool_challenge))
        .route("/api/hexpool/stats", get(hexpool_stats))
        .route("/api/hexpool/status", get(hexpool_stats))
        .route(
            "/api/hexpool/published",
            get(hexpool_published),
        )
        .route(
            "/api/hexpool/published/{id}",
            put(hexpool_toggle_published).delete(hexpool_delete_published),
        )
        .route("/api/hexpool/publish", post(hexpool_publish))
        .route("/api/hexpool/publish/sync", post(hexpool_publish))
        .route("/api/hexpool/browse", get(hexpool_browse))
        .route("/api/hexpool/logs", get(hexpool_logs))
        // PT Custom Adapters, Browser Extension & Cookie Sync
        .route("/api/pt/extension/ping", get(pt_ext_ping))
        .route("/api/pt/extension/sites", get(pt_ext_sites))
        .route("/api/pt/extension/cookies", post(pt_ext_push_cookies))
        .route("/api/pt/sites/catalog", get(pt_site_catalog))
        .route(
            "/api/pt/custom-adapters",
            get(list_custom_pt_adapters).post(import_custom_pt_adapter),
        )
        .route(
            "/api/pt/custom-adapters/{id}/enabled",
            put(set_custom_pt_adapter_enabled),
        )
        .route(
            "/api/pt/custom-adapters/{id}/rollback",
            post(rollback_custom_pt_adapter),
        )
        .route(
            "/api/pt/custom-adapters/{id}/export",
            get(export_custom_pt_adapter),
        )
        .route(
            "/api/pt/custom-adapters/{id}",
            delete(delete_custom_pt_adapter),
        )
        .route(
            "/api/pt/cookie-sync/config",
            get(get_pt_cookie_sync_config).put(put_pt_cookie_sync_config),
        )
        .route("/api/pt/cookie-sync/run", post(run_pt_cookie_sync))
        .route(
            "/api/pt/cookie-sync/extension-token/rotate",
            post(rotate_pt_ext_token),
        )
        .route(
            "/api/pt/cookie-sync/extension-token",
            delete(revoke_pt_ext_token),
        )
        .route("/api/pt/keepalive/status", get(pt_keepalive_status))
        // OpenAPI 3.1 & MCP JSON-RPC
        .route("/api/openapi.json", get(openapi_spec))
        .route("/api/mcp", post(mcp_rpc))
}

async fn hexpool_challenge(
    State(state): State<AppState>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let secret = state.config.read().system.webhook_api_key.trim().to_owned();
    if secret.is_empty() {
        return api_err(
            StatusCode::SERVICE_UNAVAILABLE,
            "hexpool callback secret (system.webhook_api_key) is not configured",
        );
    }

    let ts_raw = headers
        .get("x-hexpool-timestamp")
        .or_else(|| headers.get("x-timestamp"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .unwrap_or_default();
    let Ok(ts) = ts_raw.parse::<i64>() else {
        return api_err(
            StatusCode::UNAUTHORIZED,
            "missing or invalid X-HexPool-Timestamp",
        );
    };
    let now = chrono::Utc::now().timestamp();
    if (now - ts).abs() > 300 {
        return api_err(StatusCode::UNAUTHORIZED, "expired hexpool challenge timestamp");
    }

    let sig_raw = headers
        .get("x-hexpool-signature")
        .or_else(|| headers.get("x-signature"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .unwrap_or_default();
    let sig_hex = sig_raw.strip_prefix("sha256=").unwrap_or(sig_raw).to_ascii_lowercase();
    if sig_hex.is_empty() {
        return api_err(StatusCode::UNAUTHORIZED, "missing X-HexPool-Signature");
    }

    let Ok(mut mac) = Hmac::<Sha256>::new_from_slice(secret.as_bytes()) else {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, "invalid hmac key");
    };
    mac.update(ts_raw.as_bytes());
    mac.update(b"\n");
    mac.update(&body);
    let expected = hex::encode(mac.finalize().into_bytes());
    if !constant_time_eq(sig_hex.as_bytes(), expected.as_bytes()) {
        return api_err(StatusCode::UNAUTHORIZED, "invalid hexpool HMAC signature");
    }

    let req: ChallengeRequest = match serde_json::from_slice(&body) {
        Ok(r) => r,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid challenge JSON: {e}")),
    };
    match state.services.hexpool.answer_challenge(&req).await {
        Ok(resp) => Json(resp).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn hexpool_stats(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.hexpool.stats().await {
        Ok(st) => Json(st).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn hexpool_published(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.hexpool.list_published(200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn hexpool_publish(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(items): Json<Vec<HexPoolPublishedFileRow>>,
) -> Response {
    match state.services.hexpool.publish_files(&items).await {
        Ok(n) => Json(json!({ "published": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct ToggleReq {
    enabled: bool,
}

async fn hexpool_toggle_published(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<ToggleReq>,
) -> Response {
    match state
        .services
        .hexpool
        .set_published_enabled(id, req.enabled)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn hexpool_delete_published(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.services.hexpool.delete_published(id).await {
        Ok(n) => Json(json!({ "deleted": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct BrowseQuery {
    #[serde(default)]
    q: String,
}

async fn hexpool_browse(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<BrowseQuery>,
) -> Response {
    match state.services.hexpool.browse_published(&q.q, 100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn hexpool_logs(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.hexpool.list_transfer_logs(200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// PT Sites, Custom Adapters & Browser Extension
// =============================================================================

async fn verify_pt_extension_token(state: &AppState, headers: &HeaderMap) -> Result<(), Response> {
    let expected = match load_stored_token(state, "pt_extension", "token").await? {
        Some(tok) => tok,
        None => {
            return Err(api_err(
                StatusCode::SERVICE_UNAVAILABLE,
                "PT browser extension token is not configured",
            ));
        }
    };
    let presented = headers
        .get("x-sync-token")
        .or_else(|| headers.get("x-extension-token"))
        .or_else(|| headers.get("x-api-key"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .or_else(|| extract_bearer_header(headers));
    match presented {
        Some(t) if constant_time_eq(t.as_bytes(), expected.as_bytes()) => Ok(()),
        _ => Err(api_err(StatusCode::UNAUTHORIZED, "invalid PT extension token")),
    }
}

async fn pt_ext_ping(State(state): State<AppState>, headers: HeaderMap) -> Response {
    if let Err(resp) = verify_pt_extension_token(&state, &headers).await {
        return resp;
    }
    Json(json!({ "ok": true, "engine": "hexgate-rs" })).into_response()
}

async fn pt_ext_sites(State(state): State<AppState>, headers: HeaderMap) -> Response {
    if let Err(resp) = verify_pt_extension_token(&state, &headers).await {
        return resp;
    }
    match state.store.list_custom_pt_adapters().await {
        Ok(rows) => Json(json!({ "sites": rows })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn pt_ext_push_cookies(
    State(state): State<AppState>,
    headers: HeaderMap,
    Json(payload): Json<Value>,
) -> Response {
    if let Err(resp) = verify_pt_extension_token(&state, &headers).await {
        return resp;
    }
    match state
        .store
        .put_user_preference("pt_extension", "latest_cookies", &payload.to_string())
        .await
    {
        Ok(()) => Json(json!({ "synced": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn pt_site_catalog(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let custom = state.store.list_custom_pt_adapters().await.unwrap_or_default();
    Json(json!({
        "builtin_engines": ["nexusphp", "mteam_api", "torznab", "gazelle"],
        "custom_adapters": custom,
    }))
    .into_response()
}

async fn list_custom_pt_adapters(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_custom_pt_adapters().await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn import_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(row): Json<CustomPtAdapterRow>,
) -> Response {
    if row.id.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "adapter id required");
    }
    match state.store.upsert_custom_pt_adapter(&row).await {
        Ok(()) => Json(json!({ "saved": true, "id": row.id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn set_custom_pt_adapter_enabled(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<ToggleReq>,
) -> Response {
    match state
        .store
        .set_custom_pt_adapter_enabled(&id, req.enabled)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn rollback_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.store.rollback_custom_pt_adapter(&id).await {
        Ok(ok) => Json(json!({ "rolled_back": ok })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn export_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.store.list_custom_pt_adapters().await {
        Ok(rows) => match rows.into_iter().find(|r| r.id == id) {
            Some(r) => Json(r).into_response(),
            None => api_err(StatusCode::NOT_FOUND, "adapter not found"),
        },
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.store.delete_custom_pt_adapter(&id).await {
        Ok(n) => Json(json!({ "deleted": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_pt_cookie_sync_config(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let masked = state.config.read().masked_for_api().pt_cookie_sync;
    Json(json!({ "data": masked }))
}

async fn put_pt_cookie_sync_config(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(raw): Json<Value>,
) -> Response {
    let payload = match raw.get("data") {
        Some(inner) if inner.is_object() => inner.clone(),
        _ => raw,
    };
    let cfg_patch: PtCookieSyncConfig = match serde_json::from_value(payload) {
        Ok(c) => c,
        Err(e) => {
            return api_err(
                StatusCode::BAD_REQUEST,
                format!("invalid pt_cookie_sync config: {e}"),
            );
        }
    };
    let existing = state.config.read().clone();
    let mut next = existing.clone();
    next.pt_cookie_sync = cfg_patch;
    next.merge_secrets_from(&existing);
    let masked = next.masked_for_api().pt_cookie_sync;
    match state.save_config(next) {
        Ok(()) => Json(json!({ "saved": true, "data": masked })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn run_pt_cookie_sync(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let (sync_cfg, proxy) = {
        let cfg = state.config.read();
        (cfg.pt_cookie_sync.clone(), cfg.system.proxy.clone())
    };
    let payload = match fetch_cookiecloud(
        &sync_cfg.cookiecloud_url,
        &sync_cfg.cookiecloud_uuid,
        &sync_cfg.cookiecloud_password,
        (!proxy.trim().is_empty()).then_some(proxy.as_str()),
    )
    .await
    {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    };

    let mut updated_instances = Vec::new();
    let mut next = state.config.read().clone();
    for inst in &mut next.plugins.instances {
        let kind = inst.plugin_type.trim().to_ascii_lowercase();
        if !matches!(kind.as_str(), "pt" | "torznab") || inst.base_url.trim().is_empty() {
            continue;
        }
        let matched = match_domain_cookies(&payload, &inst.base_url);
        let header = format_cookie_header(&matched);
        if !header.is_empty() {
            inst.extra
                .insert("cookie".into(), serde_yaml_ng::Value::String(header));
            updated_instances.push(inst.id.clone());
        }
    }
    if !updated_instances.is_empty()
        && let Err(e) = state.save_config(next)
    {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }

    let domain_count = payload.cookie_data.len();
    let summary = json!({
        "synced": true,
        "domains": domain_count,
        "update_time": payload.update_time,
        "updated_instances": updated_instances,
    });
    let _ = state
        .store
        .put_user_preference("pt_cookie_sync", "last_run", &summary.to_string())
        .await;
    Json(summary).into_response()
}

async fn rotate_pt_ext_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let tok = format!("hxpt_{}", Uuid::new_v4().simple());
    match state
        .store
        .put_user_preference("pt_extension", "token", &json!({ "token": tok }).to_string())
        .await
    {
        Ok(()) => Json(json!({ "token": tok })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn revoke_pt_ext_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state
        .store
        .delete_user_preference("pt_extension", "token")
        .await
    {
        Ok(_) => Json(json!({ "revoked": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn pt_keepalive_status(_auth: AdminAuth) -> Json<Value> {
    Json(json!({ "enabled": true, "sites": [] }))
}

// =============================================================================
// OpenAPI 3.1 & MCP Endpoint
// =============================================================================

async fn openapi_spec() -> Json<Value> {
    Json(json!({
        "openapi": "3.1.0",
        "info": {
            "title": "Hexgate Rust API",
            "version": env!("CARGO_PKG_VERSION"),
            "description": "Zero-Caddy, Zero-FFmpeg 1:1 Rust rewrite of Hexgate for Lux fusion"
        },
        "paths": {
            "/healthz": {},
            "/d/pickcode/{pick_code}/{name}": {},
            "/d/{storage}/{path}": {},
            "/api/v1/resolve": {},
            "/api/v1/hls/{pick_code}": {},
            "/api/login": {},
            "/api/session": {},
            "/api/events": {},
            "/api/dashboard/overview": {},
            "/api/config": {},
            "/api/tasks/{task_type}/{index}/run": {},
            "/api/strm/life-events/poll": {},
            "/api/upload/records/{id}/retry": {},
            "/api/organizer/plans/preview": {},
            "/api/media-pipelines": {},
            "/api/link/inspect": {},
            "/api/subscriptions": {},
            "/api/subscription-rules": {},
            "/api/files/{source}/list": {},
            "/api/deletions/pending": {},
            "/api/emby/monitor/status": {},
            "/api/emby/segments/marks": {},
            "/api/admin/points/items": {},
            "/api/admin/pay/orders": {},
            "/api/hexpool/callback/challenge": {},
            "/api/pt/custom-adapters": {},
            "/api/mcp": {}
        }
    }))
}

#[derive(Deserialize)]
struct McpRpcReq {
    #[serde(default = "default_jsonrpc")]
    jsonrpc: String,
    id: Option<Value>,
    method: String,
    #[serde(default)]
    params: Value,
}
fn default_jsonrpc() -> String {
    "2.0".into()
}

async fn mcp_rpc(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<McpRpcReq>,
) -> Json<Value> {
    let result = match req.method.as_str() {
        "initialize" => json!({
            "protocolVersion": "2024-11-05",
            "serverInfo": { "name": "hexgate-rs", "version": env!("CARGO_PKG_VERSION") },
            "capabilities": { "tools": {} }
        }),
        "tools/list" => json!({
            "tools": [
                { "name": "hexgate_overview", "description": "Get Hexgate 115 pool, driver and subscription status" },
                { "name": "hexgate_inspect_links", "description": "Inspect 115 share/magnet/ed2k links" }
            ]
        }),
        "tools/call" => {
            let name = req.params.get("name").and_then(|v| v.as_str()).unwrap_or("");
            if name == "hexgate_inspect_links" {
                let text = req
                    .params
                    .get("arguments")
                    .and_then(|a| a.get("text"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("");
                json!({ "content": [{ "type": "text", "text": serde_json::to_string(&hexgate_subscription::inspect_resource_links(text)).unwrap_or_default() }] })
            } else {
                json!({ "content": [{ "type": "text", "text": serde_json::to_string(&state.pool115.stats()).unwrap_or_default() }] })
            }
        }
        _ => json!({ "ok": true, "method": req.method }),
    };
    Json(json!({ "jsonrpc": req.jsonrpc, "id": req.id, "result": result }))
}
