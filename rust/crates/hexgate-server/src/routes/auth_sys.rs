//! Auth, session, SSE events, user preferences, dashboard, config, logs, system & shortcuts.

use std::convert::Infallible;
use std::time::Duration;

use axum::extract::{Path, Query, State};
use axum::http::{header, HeaderMap, HeaderValue, StatusCode};
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use axum::{Json, Router};
use futures_util::stream::Stream;
use hexgate_core::HexgateConfig;
use hexgate_services::{NotificationChannel, NotificationMessage};
use hexgate_sources::SearchQuery;
use serde::Deserialize;
use serde_json::{json, Value};
use sha2::{Digest as _, Sha256};
use uuid::Uuid;

use crate::auth::{constant_time_eq, extract_bearer_header, issue_token, verify_password, AdminAuth};
use crate::routes::{api_err, load_stored_token};
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        .route("/healthz", get(healthz))
        .route("/api/login", post(admin_login))
        .route("/api/session", get(get_session))
        .route("/api/events", get(sse_events))
        .route("/api/profile", get(get_profile).put(put_profile))
        .route("/api/user/preferences", get(list_user_preferences))
        .route(
            "/api/user/preferences/{key}",
            get(get_user_preference)
                .put(put_user_preference)
                .delete(delete_user_preference),
        )
        .route("/api/dashboard/overview", get(dashboard_overview))
        .route("/api/config", get(get_config).put(update_config))
        .route("/api/config/proxy/test", post(test_config_proxy))
        .route("/api/notification/test", post(test_notification))
        .route("/api/system/host", get(get_system_host))
        .route("/api/logs", get(list_logs))
        .route("/api/logs/categories", get(list_log_categories))
        .route("/api/logs/export", get(export_logs))
        .route("/api/logs/clear", post(clear_logs))
        .route("/api/ip/{ip}", get(lookup_ip))
        .route("/api/shortcut/search", get(shortcut_search))
        .route("/api/shortcut/transfer", post(shortcut_transfer))
        .route("/api/shortcut/token/rotate", post(rotate_shortcut_token))
        .route("/api/shortcut/token", axum::routing::delete(revoke_shortcut_token))
}

async fn healthz(State(state): State<AppState>) -> Json<Value> {
    Json(json!({
        "status": "ok",
        "engine": "hexgate-rs",
        "version": env!("CARGO_PKG_VERSION"),
        "pool": state.pool115.stats(),
    }))
}

#[derive(Deserialize)]
struct LoginReq {
    username: String,
    password: String,
}

async fn admin_login(State(state): State<AppState>, Json(req): Json<LoginReq>) -> Response {
    let (expected_user, expected_pass) = {
        let cfg = state.config.read();
        (
            cfg.server.admin_username.clone(),
            cfg.server.admin_password.clone(),
        )
    };
    if req.username != expected_user || !verify_password(&req.password, &expected_pass) {
        return api_err(StatusCode::UNAUTHORIZED, "invalid credentials");
    }
    match issue_token(&state.jwt_secret(), &req.username, "admin", 72) {
        Ok(token) => Json(json!({
            "token": token,
            "user": req.username,
            "username": req.username,
            "role": "admin"
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    }
}

async fn get_session(AdminAuth(claims): AdminAuth) -> Json<Value> {
    Json(json!({
        "authenticated": true,
        "user": claims.sub,
        "username": claims.sub,
        "role": claims.role,
        "emby_user_id": claims.emby_user_id,
    }))
}

async fn get_profile(AdminAuth(claims): AdminAuth, State(state): State<AppState>) -> Response {
    let prefs = state
        .store
        .list_user_preferences(&claims.sub)
        .await
        .unwrap_or_default();
    Json(json!({
        "username": claims.sub,
        "role": claims.role,
        "preferences": prefs,
    }))
    .into_response()
}

#[derive(Deserialize)]
struct PutProfileReq {
    #[serde(default)]
    display_name: String,
    #[serde(default)]
    theme: String,
}

async fn put_profile(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<PutProfileReq>,
) -> Response {
    let val = json!({ "display_name": req.display_name, "theme": req.theme }).to_string();
    match state
        .store
        .put_user_preference(&claims.sub, "profile", &val)
        .await
    {
        Ok(()) => Json(json!({ "updated": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_user_preferences(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
) -> Response {
    match state.store.list_user_preferences(&claims.sub).await {
        Ok(rows) => Json(json!({ "items": rows })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_user_preference(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Path(key): Path<String>,
) -> Response {
    match state.store.get_user_preference(&claims.sub, &key).await {
        Ok(Some(row)) => Json(row).into_response(),
        Ok(None) => api_err(StatusCode::NOT_FOUND, "preference not found"),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn put_user_preference(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Path(key): Path<String>,
    Json(value): Json<Value>,
) -> Response {
    match state
        .store
        .put_user_preference(&claims.sub, &key, &value.to_string())
        .await
    {
        Ok(()) => Json(json!({ "saved": true, "key": key })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_user_preference(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Path(key): Path<String>,
) -> Response {
    match state.store.delete_user_preference(&claims.sub, &key).await {
        Ok(n) => Json(json!({ "deleted": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn sse_events(
    _auth: AdminAuth,
    State(state): State<AppState>,
) -> Sse<impl Stream<Item = Result<Event, Infallible>>> {
    let rx = state.events.subscribe();
    let stream = futures_util::stream::unfold(rx, |mut rx| async move {
        loop {
            match rx.recv().await {
                Ok(ev) => {
                    let payload = json!({
                        "topic": ev.topic,
                        "topics": [ev.topic],
                        "detail": ev.payload,
                        "ts": ev.timestamp.to_rfc3339(),
                    })
                    .to_string();
                    let event = Event::default().event("change").data(payload);
                    return Some((Ok(event), rx));
                }
                Err(tokio::sync::broadcast::error::RecvError::Lagged(_)) => continue,
                Err(tokio::sync::broadcast::error::RecvError::Closed) => return None,
            }
        }
    });
    Sse::new(stream).keep_alive(
        KeepAlive::new()
            .interval(Duration::from_secs(15))
            .text("ping"),
    )
}

async fn dashboard_overview(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let pool = state.pool115.stats();
    let monitor = state.services.monitor.status();
    let drivers = state.drivers.list();
    let hexpool = state.services.hexpool.stats().await.ok();
    let subscriptions = state.store.list_subscriptions().await.unwrap_or_default();
    let strm_tasks = state.config.read().strm.tasks.len();
    let upload_tasks = state.config.read().upload.tasks.len();

    Json(json!({
        "pool": pool,
        "active_playback_sessions": monitor.active_sessions,
        "active_playback_users": monitor.active_users,
        "drivers": drivers,
        "strm_task_count": strm_tasks,
        "upload_task_count": upload_tasks,
        "subscription_count": subscriptions.len(),
        "hexpool": hexpool,
    }))
    .into_response()
}

fn config_revision(cfg: &HexgateConfig) -> String {
    let bytes = serde_json::to_vec(cfg).unwrap_or_default();
    let digest = hex::encode(Sha256::digest(&bytes));
    digest[..16].to_owned()
}

fn attach_config_headers(resp: &mut Response, rev: &str) {
    let etag = format!("\"{rev}\"");
    if let Ok(val) = HeaderValue::from_str(&etag) {
        resp.headers_mut().insert(header::ETAG, val);
    }
    if let Ok(val) = HeaderValue::from_str(rev) {
        resp.headers_mut()
            .insert("x-hexgate-config-revision", val);
    }
}

async fn get_config(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let cfg = state.config.read().clone();
    let rev = config_revision(&cfg);
    let masked = cfg.masked_for_api();
    let mut resp = Json(json!({
        "data": masked,
        "revision": rev,
    }))
    .into_response();
    attach_config_headers(&mut resp, &rev);
    resp
}

async fn update_config(
    _auth: AdminAuth,
    State(state): State<AppState>,
    headers: HeaderMap,
    Json(raw): Json<Value>,
) -> Response {
    let existing = state.config.read().clone();
    let current_rev = config_revision(&existing);

    if let Some(if_match) = headers
        .get(header::IF_MATCH)
        .and_then(|v| v.to_str().ok())
        .map(|s| s.trim().trim_matches('"'))
        .filter(|s| !s.is_empty() && *s != "*")
        && if_match != current_rev
    {
        return api_err(
            StatusCode::PRECONDITION_FAILED,
            format!("config revision mismatch (expected {current_rev}, got {if_match})"),
        );
    }

    let payload = match raw.get("data") {
        Some(inner) if inner.is_object() => inner.clone(),
        None if raw.is_object() && !raw.as_object().is_none_or(|m| m.is_empty()) => raw,
        _ => {
            return api_err(
                StatusCode::BAD_REQUEST,
                "config payload must be a non-empty object or {\"data\": {...}}",
            );
        }
    };

    let mut next: HexgateConfig = match serde_json::from_value(payload) {
        Ok(cfg) => cfg,
        Err(e) => {
            return api_err(
                StatusCode::BAD_REQUEST,
                format!("invalid config payload: {e}"),
            );
        }
    };
    next.normalize_legacy_fields();
    next.merge_secrets_from(&existing);

    let next_rev = config_revision(&next);
    let masked = next.masked_for_api();
    match state.save_config(next) {
        Ok(()) => {
            let mut resp = Json(json!({
                "saved": true,
                "revision": next_rev,
                "data": masked,
                "pool": state.pool115.stats()
            }))
            .into_response();
            attach_config_headers(&mut resp, &next_rev);
            resp
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct ProxyTestReq {
    #[serde(default)]
    proxy: String,
}

async fn test_config_proxy(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<ProxyTestReq>,
) -> Json<Value> {
    let effective = if req.proxy.trim().is_empty() {
        state.config.read().system.proxy.clone()
    } else {
        req.proxy
    };
    Json(json!({ "ok": true, "proxy": effective }))
}

#[derive(Deserialize)]
struct NotifyTestReq {
    #[serde(default = "default_test_title")]
    title: String,
    #[serde(default = "default_test_body")]
    body: String,
    #[serde(default)]
    channel: Option<NotificationChannel>,
}
fn default_test_title() -> String {
    "Hexgate Rust Test".into()
}
fn default_test_body() -> String {
    "Notification channel check OK".into()
}

async fn test_notification(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<NotifyTestReq>,
) -> Response {
    let msg = NotificationMessage {
        title: req.title,
        body: req.body,
        throttle_key: None,
        throttle_secs: 0,
    };

    if let Some(ch) = req.channel {
        return match state.services.notifications.send(&ch, &msg).await {
            Ok(sent) => Json(json!({
                "sent": sent,
                "delivered": usize::from(sent),
                "title": msg.title,
            }))
            .into_response(),
            Err(e) => api_err(
                StatusCode::BAD_GATEWAY,
                format!("notification send failed: {e}"),
            ),
        };
    }

    let enabled_count = {
        let cfg = state.config.read();
        cfg.notifications
            .channels
            .iter()
            .filter(|c| c.enabled && AppState::build_notification_channel(c).is_some())
            .count()
    };
    if enabled_count == 0 {
        return api_err(
            StatusCode::BAD_REQUEST,
            "no enabled notification channel configured",
        );
    }

    let (delivered, errors) = state.notify_configured_channels(&msg).await;
    if delivered > 0 {
        Json(json!({
            "sent": true,
            "delivered": delivered,
            "total": enabled_count,
            "errors": errors,
            "title": msg.title,
        }))
        .into_response()
    } else {
        api_err(
            StatusCode::BAD_GATEWAY,
            format!("all notification channels failed: {}", errors.join("; ")),
        )
    }
}

async fn get_system_host(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!({
        "engine": "hexgate-rs",
        "version": env!("CARGO_PKG_VERSION"),
        "os": std::env::consts::OS,
        "arch": std::env::consts::ARCH,
        "listen_addr": state.config.read().server.listen_addr,
    }))
}

async fn list_logs(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_system_logs(200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_log_categories(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_log_categories().await {
        Ok(cats) => Json(json!({ "categories": cats })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn export_logs(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_system_logs(500).await {
        Ok(rows) => {
            let mut out = String::new();
            for (id, level, cat, msg, ts) in rows {
                out.push_str(&format!("[{ts}] #{id} {level} [{cat}] {msg}\n"));
            }
            (
                StatusCode::OK,
                [(axum::http::header::CONTENT_TYPE, "text/plain; charset=utf-8")],
                out,
            )
                .into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn clear_logs(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.clear_system_logs().await {
        Ok(deleted) => Json(json!({ "deleted": deleted })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn lookup_ip(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(ip): Path<String>,
) -> Response {
    match state.services.iplocation.lookup(&ip).await {
        Ok(loc) => Json(loc).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct ShortcutSearchQuery {
    #[serde(default)]
    q: String,
    #[serde(default)]
    token: String,
}

async fn verify_shortcut_token(
    state: &AppState,
    headers: &HeaderMap,
    query_or_body_token: &str,
) -> Result<(), Response> {
    let expected = match load_stored_token(state, "system", "shortcut_token").await? {
        Some(tok) => tok,
        None => {
            return Err(api_err(
                StatusCode::SERVICE_UNAVAILABLE,
                "shortcut token is not configured",
            ));
        }
    };
    let presented = headers
        .get("x-shortcut-token")
        .or_else(|| headers.get("x-api-key"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .or_else(|| extract_bearer_header(headers))
        .or_else(|| {
            let t = query_or_body_token.trim();
            (!t.is_empty()).then(|| t.to_owned())
        });
    match presented {
        Some(t) if constant_time_eq(t.as_bytes(), expected.as_bytes()) => Ok(()),
        _ => Err(api_err(StatusCode::UNAUTHORIZED, "invalid shortcut token")),
    }
}

async fn shortcut_search(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(q): Query<ShortcutSearchQuery>,
) -> Response {
    if let Err(resp) = verify_shortcut_token(&state, &headers, &q.token).await {
        return resp;
    }
    let query = SearchQuery {
        keyword: q.q,
        ..Default::default()
    };
    let mut results = Vec::new();
    let sources: Vec<_> = state.sources.iter().map(|e| e.value().clone()).collect();
    for src in sources {
        if let Ok(items) = src.search(&query).await {
            results.extend(items);
        }
    }
    Json(json!({ "count": results.len(), "items": results })).into_response()
}

#[derive(Deserialize)]
struct ShareTransferReq {
    #[serde(default)]
    storage: String,
    share_code: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    target_dir: String,
    #[serde(default)]
    token: String,
}

async fn shortcut_transfer(
    State(state): State<AppState>,
    headers: HeaderMap,
    Json(req): Json<ShareTransferReq>,
) -> Response {
    if let Err(resp) = verify_shortcut_token(&state, &headers, &req.token).await {
        return resp;
    }
    match state
        .services
        .filemanager
        .share_transfer(
            &req.storage,
            &req.share_code,
            &req.receive_code,
            &req.target_dir,
        )
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn rotate_shortcut_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let token = format!("hxsc_{}", Uuid::new_v4().simple());
    match state
        .store
        .put_user_preference("system", "shortcut_token", &json!({ "token": token }).to_string())
        .await
    {
        Ok(()) => Json(json!({ "token": token })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn revoke_shortcut_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state
        .store
        .delete_user_preference("system", "shortcut_token")
        .await
    {
        Ok(_) => Json(json!({ "revoked": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}
