//! Emby/Lux monitor, risk events, users/expiry/groups, invites & media segments (intro/credits).

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use hexgate_db::MediaSegmentRow;
use hexgate_services::{ActivePlaybackSession, SeasonIntroMarkRow, SegmentLookupQuery};
use serde::Deserialize;
use serde_json::{json, Value};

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

async fn emby_webhook_event(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(q): Query<WebhookKeyQuery>,
    body: Bytes,
) -> Response {
    if let Err(resp) = verify_webhook_or_admin(&state, &headers, Some(&q.api_key)) {
        return resp;
    }
    let session: ActivePlaybackSession = match serde_json::from_slice(&body) {
        Ok(s) => s,
        Err(e) => return api_err(StatusCode::UNPROCESSABLE_ENTITY, format!("invalid session payload: {e}")),
    };
    match state.services.monitor.record_playback(session, 3).await {
        Ok(alert) => Json(json!({ "recorded": true, "risk_alert": alert })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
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
    match state
        .services
        .monitor
        .register_with_invite(&token, &req.username)
        .await
    {
        Ok(user) => Json(user).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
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
