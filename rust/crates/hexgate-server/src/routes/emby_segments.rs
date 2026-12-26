//! Emby/Lux monitor, risk events, users/expiry/groups, invites & media segments (intro/credits).

use std::collections::HashSet;
use std::time::Duration;

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use hexgate_db::MediaSegmentRow;
use hexgate_services::{
    ActivePlaybackSession, NotificationMessage, RiskAlert, SeasonIntroMarkRow, SegmentLookupQuery,
};
use serde::Deserialize;
use serde_json::{json, Value};
use tracing::warn;

use crate::auth::AdminAuth;
use crate::routes::{api_err, verify_webhook_or_admin};
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        // Public Emby webhook & invites
        .route("/api/emby/event", post(emby_webhook_event))
        .route("/api/public/emby-invites/{token}", get(inspect_public_invite))
        .route(
            "/api/public/emby-invites/{token}/register",
            post(register_public_invite),
        )
        // Monitor, Risk, Playback Sessions & Client Candidates
        .route("/api/emby/monitor/status", get(emby_monitor_status))
        .route("/api/emby/risk-events", get(emby_risk_events))
        .route("/api/emby/playback-sessions", get(emby_playback_sessions))
        .route("/api/emby/client-candidates", get(emby_client_candidates))
        .route(
            "/api/emby/client-candidates/{id}/ignore",
            post(ignore_client_candidate),
        )
        .route("/api/emby/invites", get(list_invites).post(create_invite))
        .route("/api/emby/invites/{code}", delete(delete_invite))
        // Emby Users & Groups
        .route("/api/users/emby", get(list_emby_users))
        .route("/api/users/emby/batch-expiry", post(batch_add_expiry))
        .route("/api/users/emby/batch-clear-expiry", post(batch_clear_expiry))
        .route(
            "/api/users/emby/batch-never-expire",
            post(batch_set_never_expire),
        )
        .route(
            "/api/users/emby/groups",
            get(list_user_groups).post(create_user_group),
        )
        .route(
            "/api/users/emby/groups/{group_id}",
            delete(delete_user_group),
        )
        .route(
            "/api/users/emby/groups/{group_id}/members",
            post(add_group_member),
        )
        .route(
            "/api/users/emby/groups/{group_id}/members/{user_id}",
            delete(remove_group_member),
        )
        .route(
            "/api/users/emby/groups/{group_id}/disabled",
            put(set_group_disabled),
        )
        .route("/api/users/emby/{user_id}", delete(delete_emby_user))
        .route(
            "/api/users/emby/{user_id}/disabled",
            put(set_emby_user_disabled),
        )
        .route(
            "/api/users/emby/{user_id}/expiry",
            put(set_emby_user_expiry),
        )
        .route(
            "/api/users/emby/{user_id}/ip-threshold",
            put(set_emby_user_ip_threshold),
        )
        // Media Segments & Season Intro Marks
        .route(
            "/api/emby/segments",
            get(emby_segments_get).post(emby_segments_save),
        )
        .route("/api/emby/segments/status", get(emby_segments_status))
        .route("/api/emby/segments/items", get(emby_segments_items))
        .route("/api/emby/segments/recheck", post(emby_segments_recheck))
        .route(
            "/api/emby/segments/circuit/{source}/reset",
            post(emby_segments_circuit_reset),
        )
        .route(
            "/api/emby/segments/marks",
            get(list_season_marks).post(upsert_season_mark),
        )
        .route(
            "/api/emby/segments/marks/{id}",
            delete(delete_season_mark),
        )
}

#[derive(Deserialize, Default)]
struct WebhookKeyQuery {
    #[serde(default, alias = "key", alias = "token")]
    api_key: String,
}

fn emby_http_client() -> reqwest::Client {
    reqwest::Client::builder()
        .timeout(Duration::from_secs(10))
        .build()
        .unwrap_or_default()
}

/// Toggle an Emby user's `IsDisabled` flag safely by fetching the full `Policy` object first
/// so Emby never wipes `EnableAllFolders`, `EnabledFolders`, or `IsAdministrator`.
pub(crate) async fn emby_set_user_disabled(
    emby_url: &str,
    api_key: &str,
    user_id: &str,
    disabled: bool,
) -> Result<(), String> {
    let base = emby_url.trim().trim_end_matches('/');
    let key = api_key.trim();
    if base.is_empty() || key.is_empty() {
        return Ok(());
    }
    let http = emby_http_client();
    let user_url = format!("{base}/Users/{}", urlencoding::encode(user_id));
    let get_resp = http
        .get(&user_url)
        .header("X-Emby-Token", key)
        .send()
        .await
        .map_err(|e| format!("emby GET user failed: {e}"))?;
    if !get_resp.status().is_success() {
        return Err(format!("emby GET user HTTP {}", get_resp.status()));
    }
    let user_json: Value = get_resp
        .json()
        .await
        .map_err(|e| format!("emby user JSON parse failed: {e}"))?;
    let mut policy = user_json
        .get("Policy")
        .cloned()
        .filter(|v| v.is_object())
        .ok_or_else(|| "emby user payload missing Policy object".to_owned())?;
    if let Some(obj) = policy.as_object_mut() {
        obj.insert("IsDisabled".into(), json!(disabled));
    }

    let policy_url = format!("{base}/Users/{}/Policy", urlencoding::encode(user_id));
    let post_resp = http
        .post(&policy_url)
        .header("X-Emby-Token", key)
        .json(&policy)
        .send()
        .await
        .map_err(|e| format!("emby POST policy failed: {e}"))?;
    if !post_resp.status().is_success() {
        return Err(format!("emby POST policy HTTP {}", post_resp.status()));
    }
    Ok(())
}

/// Stop an active Emby playback session (`POST /Sessions/{id}/Playing/Stop`).
pub(crate) async fn emby_kick_session(
    emby_url: &str,
    api_key: &str,
    session_id: &str,
) -> Result<(), String> {
    let base = emby_url.trim().trim_end_matches('/');
    let key = api_key.trim();
    if base.is_empty() || key.is_empty() || session_id.trim().is_empty() {
        return Ok(());
    }
    let http = emby_http_client();
    let url = format!(
        "{base}/Sessions/{}/Playing/Stop",
        urlencoding::encode(session_id)
    );
    let resp = http
        .post(&url)
        .header("X-Emby-Token", key)
        .send()
        .await
        .map_err(|e| format!("emby kick session failed: {e}"))?;
    if !resp.status().is_success() {
        return Err(format!("emby kick session HTTP {}", resp.status()));
    }
    Ok(())
}

async fn emby_create_user(
    emby_url: &str,
    api_key: &str,
    username: &str,
) -> Result<String, String> {
    let base = emby_url.trim().trim_end_matches('/');
    let key = api_key.trim();
    let http = emby_http_client();
    let resp = http
        .post(format!("{base}/Users/New"))
        .header("X-Emby-Token", key)
        .json(&json!({ "Name": username }))
        .send()
        .await
        .map_err(|e| format!("emby create user failed: {e}"))?;
    if !resp.status().is_success() {
        return Err(format!("emby create user HTTP {}", resp.status()));
    }
    let body: Value = resp
        .json()
        .await
        .map_err(|e| format!("emby create user JSON error: {e}"))?;
    body.get("Id")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .ok_or_else(|| "emby create user response missing Id".to_owned())
}

async fn emby_delete_user(emby_url: &str, api_key: &str, user_id: &str) -> Result<(), String> {
    let base = emby_url.trim().trim_end_matches('/');
    let key = api_key.trim();
    if base.is_empty() || key.is_empty() {
        return Ok(());
    }
    let http = emby_http_client();
    let resp = http
        .delete(format!("{base}/Users/{}", urlencoding::encode(user_id)))
        .header("X-Emby-Token", key)
        .send()
        .await
        .map_err(|e| format!("emby delete user failed: {e}"))?;
    if resp.status().as_u16() == 404 || resp.status().is_success() {
        return Ok(());
    }
    Err(format!("emby delete user HTTP {}", resp.status()))
}

async fn effective_ip_threshold(state: &AppState, user_id: &str) -> usize {
    if let Ok(Some(acc)) = state.services.monitor.get_user_by_id(user_id).await
        && acc.ip_threshold > 0
    {
        return acc.ip_threshold as usize;
    }
    state
        .config
        .read()
        .emby_monitor
        .max_concurrent_ips
        .max(1)
}

/// Enforce configured Emby monitor risk action (`alert` | `kick` | `ban`) and send alert notifications.
pub(crate) async fn enforce_risk_action_and_notify(
    state: &AppState,
    session: &ActivePlaybackSession,
    alert: &RiskAlert,
) {
    let (emby_url, api_key, action) = {
        let cfg = state.config.read();
        (
            cfg.emby.url.clone(),
            cfg.emby.api_key.clone(),
            cfg.emby_monitor.action.trim().to_ascii_lowercase(),
        )
    };
    let emby_configured = !emby_url.trim().is_empty() && !api_key.trim().is_empty();

    if emby_configured {
        match action.as_str() {
            "kick" => {
                if let Err(e) = emby_kick_session(&emby_url, &api_key, &session.session_id).await {
                    warn!(session_id = %session.session_id, error = %e, "failed to kick Emby session on risk alert");
                }
            }
            "ban" => {
                if let Err(e) =
                    emby_set_user_disabled(&emby_url, &api_key, &alert.user_id, true).await
                {
                    warn!(user_id = %alert.user_id, error = %e, "failed to ban Emby user on risk alert");
                } else {
                    let _ = state
                        .services
                        .monitor
                        .set_user_disabled(&alert.user_id, true)
                        .await;
                }
            }
            _ => {}
        }
    }

    let msg = NotificationMessage {
        title: format!("Emby 风控告警：{} ({})", alert.user_name, alert.risk_type),
        body: format!("{}（策略：{}）", alert.detail, action),
        throttle_key: Some(format!("emby_risk:{}:{}", alert.user_id, alert.risk_type)),
        throttle_secs: 300,
    };
    let _ = state.notify_configured_channels(&msg).await;
}

/// Poll Emby `/Sessions` once, recording active playback sessions and pruning stopped ones.
pub(crate) async fn poll_emby_sessions_once(state: &AppState) -> usize {
    let (enabled, emby_url, api_key) = {
        let cfg = state.config.read();
        (
            cfg.emby_monitor.enabled,
            cfg.emby.url.clone(),
            cfg.emby.api_key.clone(),
        )
    };
    let base = emby_url.trim().trim_end_matches('/');
    let key = api_key.trim();
    if !enabled || base.is_empty() || key.is_empty() {
        return 0;
    }

    let http = emby_http_client();
    let resp = match http
        .get(format!("{base}/Sessions"))
        .header("X-Emby-Token", key)
        .send()
        .await
    {
        Ok(r) if r.status().is_success() => r,
        Ok(r) => {
            warn!(status = %r.status(), "Emby /Sessions poll returned non-2xx");
            return 0;
        }
        Err(e) => {
            warn!(error = %e, "Emby /Sessions poll failed");
            return 0;
        }
    };
    let sessions: Vec<Value> = match resp.json().await {
        Ok(v) => v,
        Err(e) => {
            warn!(error = %e, "Emby /Sessions JSON decode failed");
            return 0;
        }
    };

    let mut seen_ids = HashSet::new();
    let mut active_count = 0usize;
    for raw in sessions {
        let Some(item) = raw.get("NowPlayingItem").filter(|v| v.is_object()) else {
            continue;
        };
        let session_id = raw
            .get("Id")
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        let user_id = raw
            .get("UserId")
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        if session_id.is_empty() || user_id.is_empty() {
            continue;
        }
        seen_ids.insert(session_id.clone());
        let sess = ActivePlaybackSession {
            session_id,
            user_id: user_id.clone(),
            user_name: raw
                .get("UserName")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_owned(),
            item_id: item
                .get("Id")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_owned(),
            item_name: item
                .get("Name")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_owned(),
            client_ip: raw
                .get("RemoteEndPoint")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_owned(),
            device_name: raw
                .get("DeviceName")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_owned(),
            client_name: raw
                .get("Client")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_owned(),
            started_at: String::new(),
            last_seen_at: String::new(),
            last_seen_instant: None,
        };
        let threshold = effective_ip_threshold(state, &user_id).await;
        if let Ok(Some(alert)) = state
            .services
            .monitor
            .record_playback(sess.clone(), threshold)
            .await
        {
            enforce_risk_action_and_notify(state, &sess, &alert).await;
        }
        active_count += 1;
    }

    for prev_id in state.services.monitor.active_session_ids() {
        if !seen_ids.contains(&prev_id) {
            state.services.monitor.stop_session(&prev_id);
        }
    }
    active_count
}

enum ParsedEmbyWebhook {
    Stop { session_id: String },
    Play(Box<ActivePlaybackSession>),
}

fn parse_emby_webhook_payload(val: &Value) -> Result<ParsedEmbyWebhook, String> {
    // 1. Native Emby Webhook JSON (`Event`, `User`, `Item`, `Session`)
    let event_name = val
        .get("Event")
        .or_else(|| val.get("event"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_ascii_lowercase();
    let has_native_shape = !event_name.is_empty()
        || val.get("User").is_some()
        || val.get("Session").is_some()
        || val.get("Item").is_some();

    if has_native_shape {
        let user_id = val
            .pointer("/User/Id")
            .or_else(|| val.get("user_id"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        let user_name = val
            .pointer("/User/Name")
            .or_else(|| val.get("user_name"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        let item_id = val
            .pointer("/Item/Id")
            .or_else(|| val.get("item_id"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        let item_name = val
            .pointer("/Item/Name")
            .or_else(|| val.get("item_name"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        let client_ip = val
            .pointer("/Session/RemoteEndPoint")
            .or_else(|| val.get("client_ip"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        let client_name = val
            .pointer("/Session/Client")
            .or_else(|| val.get("client_name"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        let device_name = val
            .pointer("/Session/DeviceName")
            .or_else(|| val.get("device_name"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .trim()
            .to_owned();
        let session_id = val
            .pointer("/Session/Id")
            .or_else(|| val.pointer("/PlaybackInfo/PlaySessionId"))
            .or_else(|| val.get("session_id"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or_else(|| format!("{user_id}:{device_name}:{client_ip}"));

        if event_name.contains("stop") || event_name.contains("end") {
            return Ok(ParsedEmbyWebhook::Stop { session_id });
        }
        if user_id.is_empty() && session_id.trim_matches(':').is_empty() {
            return Err("native Emby webhook missing User.Id and Session.Id".into());
        }
        return Ok(ParsedEmbyWebhook::Play(Box::new(ActivePlaybackSession {
            session_id,
            user_id,
            user_name,
            item_id,
            item_name,
            client_ip,
            device_name,
            client_name,
            started_at: String::new(),
            last_seen_at: String::new(),
            last_seen_instant: None,
        })));
    }

    // 2. Flat ActivePlaybackSession JSON (backward compatibility)
    serde_json::from_value::<ActivePlaybackSession>(val.clone())
        .map(|s| ParsedEmbyWebhook::Play(Box::new(s)))
        .map_err(|e| format!("invalid session payload: {e}"))
}

async fn emby_webhook_event(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(q): Query<WebhookKeyQuery>,
    body: Bytes,
) -> Response {
    if let Err(resp) = verify_webhook_or_admin(&state, &headers, Some(&q.api_key)) {
        return resp;
    }
    let val: Value = match serde_json::from_slice(&body) {
        Ok(v) => v,
        Err(e) => {
            return api_err(
                StatusCode::UNPROCESSABLE_ENTITY,
                format!("invalid JSON body: {e}"),
            );
        }
    };
    let parsed = match parse_emby_webhook_payload(&val) {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::UNPROCESSABLE_ENTITY, e),
    };
    match parsed {
        ParsedEmbyWebhook::Stop { session_id } => {
            let stopped = state.services.monitor.stop_session(&session_id);
            Json(json!({ "stopped": stopped, "session_id": session_id })).into_response()
        }
        ParsedEmbyWebhook::Play(session) => {
            let session = *session;
            let threshold = effective_ip_threshold(&state, &session.user_id).await;
            match state
                .services
                .monitor
                .record_playback(session.clone(), threshold)
                .await
            {
                Ok(alert) => {
                    if let Some(ref a) = alert {
                        enforce_risk_action_and_notify(&state, &session, a).await;
                    }
                    Json(json!({ "recorded": true, "risk_alert": alert })).into_response()
                }
                Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
            }
        }
    }
}

async fn emby_monitor_status(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!(state.services.monitor.status()))
}

async fn emby_risk_events(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.monitor.recent_risk_events(100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn emby_playback_sessions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.monitor.list_playback_sessions(100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn emby_client_candidates(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.monitor.list_client_candidates().await {
        Ok(rows) => Json(json!({ "candidates": rows })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct IgnoreCandidateReq {
    #[serde(default)]
    client: String,
    #[serde(default)]
    device: String,
}

async fn ignore_client_candidate(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<IgnoreCandidateReq>,
) -> Response {
    match state
        .services
        .monitor
        .ignore_client_candidate(&id, &req.client, &req.device)
        .await
    {
        Ok(()) => Json(json!({ "ignored": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_emby_users(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.monitor.list_users().await {
        Ok(users) => Json(users).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DisabledReq {
    disabled: bool,
}

async fn set_emby_user_disabled(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(user_id): Path<String>,
    Json(req): Json<DisabledReq>,
) -> Response {
    let (emby_url, api_key) = {
        let cfg = state.config.read();
        (cfg.emby.url.clone(), cfg.emby.api_key.clone())
    };
    if !emby_url.trim().is_empty()
        && !api_key.trim().is_empty()
        && let Err(e) = emby_set_user_disabled(&emby_url, &api_key, &user_id, req.disabled).await
    {
        return api_err(StatusCode::BAD_GATEWAY, e);
    }
    match state
        .services
        .monitor
        .set_user_disabled(&user_id, req.disabled)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_emby_user(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(user_id): Path<String>,
) -> Response {
    let (emby_url, api_key) = {
        let cfg = state.config.read();
        (cfg.emby.url.clone(), cfg.emby.api_key.clone())
    };
    if !emby_url.trim().is_empty()
        && !api_key.trim().is_empty()
        && let Err(e) = emby_delete_user(&emby_url, &api_key, &user_id).await
    {
        return api_err(StatusCode::BAD_GATEWAY, e);
    }
    match state.services.monitor.delete_user_local(&user_id).await {
        Ok(deleted) => Json(json!({ "deleted": deleted })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct ExpiryReq {
    expires_at: Option<String>,
    #[serde(default)]
    never_expires: bool,
}

async fn set_emby_user_expiry(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(user_id): Path<String>,
    Json(req): Json<ExpiryReq>,
) -> Response {
    match state
        .services
        .monitor
        .set_user_expiry(&user_id, req.expires_at.as_deref(), req.never_expires)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct IpThresholdReq {
    threshold: i64,
}

async fn set_emby_user_ip_threshold(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(user_id): Path<String>,
    Json(req): Json<IpThresholdReq>,
) -> Response {
    match state
        .services
        .monitor
        .set_user_ip_threshold(&user_id, req.threshold)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct BatchExpiryReq {
    user_ids: Vec<String>,
    #[serde(default = "default_30")]
    days: i64,
}
fn default_30() -> i64 {
    30
}

async fn batch_add_expiry(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<BatchExpiryReq>,
) -> Response {
    match state
        .services
        .monitor
        .batch_add_expiry(&req.user_ids, req.days)
        .await
    {
        Ok(updated) => Json(json!({ "updated": updated })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct BatchUsersReq {
    user_ids: Vec<String>,
    #[serde(default)]
    never_expires: bool,
}

async fn batch_clear_expiry(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<BatchUsersReq>,
) -> Response {
    match state
        .services
        .monitor
        .batch_clear_expiry(&req.user_ids)
        .await
    {
        Ok(updated) => Json(json!({ "updated": updated })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn batch_set_never_expire(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<BatchUsersReq>,
) -> Response {
    match state
        .services
        .monitor
        .batch_set_never_expire(&req.user_ids, req.never_expires)
        .await
    {
        Ok(updated) => Json(json!({ "updated": updated })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_user_groups(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.monitor.list_groups().await {
        Ok(groups) => Json(groups).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct CreateGroupReq {
    name: String,
}

async fn create_user_group(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateGroupReq>,
) -> Response {
    match state.services.monitor.create_group(&req.name).await {
        Ok(g) => Json(g).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn delete_user_group(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(group_id): Path<String>,
) -> Response {
    match state.services.monitor.delete_group(&group_id).await {
        Ok(n) => Json(json!({ "deleted": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct AddMemberReq {
    user_id: String,
}

async fn add_group_member(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(group_id): Path<String>,
    Json(req): Json<AddMemberReq>,
) -> Response {
    match state
        .services
        .monitor
        .add_group_member(&group_id, &req.user_id)
        .await
    {
        Ok(()) => Json(json!({ "added": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn remove_group_member(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((group_id, user_id)): Path<(String, String)>,
) -> Response {
    match state
        .services
        .monitor
        .remove_group_member(&group_id, &user_id)
        .await
    {
        Ok(n) => Json(json!({ "removed": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn set_group_disabled(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(group_id): Path<String>,
    Json(req): Json<DisabledReq>,
) -> Response {
    match state
        .services
        .monitor
        .set_group_disabled(&group_id, req.disabled)
        .await
    {
        Ok(n) => Json(json!({ "updated": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Emby Invites (Admin + Public)
// =============================================================================

async fn list_invites(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.monitor.list_invites(None).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct CreateInviteReq {
    #[serde(default = "default_one")]
    max_uses: i64,
    #[serde(default = "default_24")]
    valid_hours: i64,
    #[serde(default = "default_30")]
    account_valid_days: i64,
    #[serde(default)]
    group_id: String,
    #[serde(default)]
    note: String,
}
fn default_one() -> i64 {
    1
}
fn default_24() -> i64 {
    24
}

async fn create_invite(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateInviteReq>,
) -> Response {
    match state
        .services
        .monitor
        .create_invite(
            req.max_uses,
            req.valid_hours,
            req.account_valid_days,
            &req.group_id,
            "",
            &claims.sub,
            &req.note,
        )
        .await
    {
        Ok(inv) => Json(inv).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn delete_invite(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(code): Path<String>,
) -> Response {
    match state.services.monitor.delete_invite(&code).await {
        Ok(n) => Json(json!({ "deleted": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn inspect_public_invite(
    State(state): State<AppState>,
    Path(token): Path<String>,
) -> Response {
    match state.services.monitor.inspect_invite(&token).await {
        Ok(Some(inv)) => Json(inv).into_response(),
        Ok(None) => api_err(StatusCode::NOT_FOUND, "invite not found"),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RegisterInviteReq {
    username: String,
}

async fn register_public_invite(
    State(state): State<AppState>,
    Path(token): Path<String>,
    Json(req): Json<RegisterInviteReq>,
) -> Response {
    let username = req.username.trim();
    if username.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "username required");
    }
    // Pre-check invite before hitting remote Emby API
    match state.services.monitor.inspect_invite(&token).await {
        Ok(Some(inv)) if inv.is_active && inv.used_count < inv.max_uses => {}
        Ok(Some(_)) => return api_err(StatusCode::BAD_REQUEST, "invite expired or exhausted"),
        Ok(None) => return api_err(StatusCode::NOT_FOUND, "invite not found"),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }

    let (emby_url, api_key) = {
        let cfg = state.config.read();
        (cfg.emby.url.clone(), cfg.emby.api_key.clone())
    };
    let created_remote_id = if !emby_url.trim().is_empty() && !api_key.trim().is_empty() {
        match emby_create_user(&emby_url, &api_key, username).await {
            Ok(id) => Some(id),
            Err(e) => return api_err(StatusCode::BAD_GATEWAY, e),
        }
    } else {
        None
    };

    match state
        .services
        .monitor
        .register_with_invite_and_id(&token, username, created_remote_id.as_deref())
        .await
    {
        Ok(user) => Json(user).into_response(),
        Err(e) => {
            if let Some(ref rid) = created_remote_id {
                let _ = emby_delete_user(&emby_url, &api_key, rid).await;
            }
            api_err(StatusCode::BAD_REQUEST, e.to_string())
        }
    }
}

// =============================================================================
// Media Segments & Season Intro Marks
// =============================================================================

async fn emby_segments_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<SegmentLookupQuery>,
) -> Response {
    match state.services.segments.get_or_fetch(&q).await {
        Ok(segs) => Json(segs).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn emby_segments_save(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(row): Json<MediaSegmentRow>,
) -> Response {
    match state.services.segments.save_manual_segment(&row).await {
        Ok(()) => Json(json!({ "saved": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn emby_segments_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.segments.status().await {
        Ok(st) => Json(st).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn emby_segments_items(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.segments.list_segments(200).await {
        Ok(items) => Json(items).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RecheckReq {
    item_id: String,
}

async fn emby_segments_recheck(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RecheckReq>,
) -> Response {
    match state.services.segments.clear_item_segments(&req.item_id).await {
        Ok(cleared) => Json(json!({ "cleared": cleared })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn emby_segments_circuit_reset(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
) -> Json<Value> {
    state.services.segments.reset_circuit(&source);
    Json(json!({ "reset": source }))
}

async fn list_season_marks(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.segments.list_season_intro_marks().await {
        Ok(marks) => Json(marks).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn upsert_season_mark(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(mark): Json<SeasonIntroMarkRow>,
) -> Response {
    match state.services.segments.upsert_season_intro_mark(&mark).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn delete_season_mark(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.services.segments.delete_season_intro_mark(id).await {
        Ok(deleted) => Json(json!({ "deleted": deleted })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}
