//! Complete Hexgate REST API & SSE Router (feature-complete parity with Go `internal/server/router.go`).

use std::collections::BTreeMap;
use std::convert::Infallible;
use std::sync::Arc;
use std::time::Duration;

use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post};
use axum::{Json, Router};
use futures_util::stream::Stream;
use hexgate_core::HexgateConfig;
use hexgate_db::{HexPoolPublishedFileRow, MediaItemRow, MediaSegmentRow};
use hexgate_organizer::{parse_media_filename, OrganizerEngine};
use hexgate_p115::{Pan115Client, QRCodeSession};
use hexgate_services::{
    verify_epay_signature, ActivePlaybackSession, ChallengeRequest, CreateOrderRequest,
    SegmentLookupQuery,
};
use hexgate_sources::SearchQuery;
use hexgate_subscription::{CandidateInput, QualityPreference};
use serde::Deserialize;
use serde_json::{json, Value};
use tower_http::cors::{Any, CorsLayer};
use tower_http::trace::TraceLayer;

use crate::auth::{issue_token, verify_password, AdminAuth, UserAuth};
use crate::redirect302;
use crate::state::AppState;

pub fn build_router(state: AppState) -> Router {
    let cors = CorsLayer::new()
        .allow_origin(Any)
        .allow_methods(Any)
        .allow_headers(Any);

    Router::new()
        // Health & Native 302 Redirect Engine (replaces Caddy)
        .route("/healthz", get(healthz))
        .route("/d/pickcode/{pick_code}", get(redirect302::redirect_by_pickcode))
        .route(
            "/d/pickcode/{pick_code}/{*name}",
            get(redirect302::redirect_by_pickcode_with_name),
        )
        .route(
            "/d/{storage}/{*path}",
            get(redirect302::redirect_by_storage_path),
        )
        .route(
            "/api/v1/resolve",
            get(redirect302::resolve_json_get).post(redirect302::resolve_json_post),
        )
        .route("/api/v1/hls/{pick_code}", get(redirect302::resolve_cloud_hls))
        // Public auth & callbacks
        .route("/api/login", post(admin_login))
        .route("/api/public/my/login", post(user_portal_login))
        .route("/api/hexpool/callback/challenge", post(hexpool_challenge))
        .route("/api/emby/event", post(emby_webhook_event))
        .route("/api/public/pay/orders", post(public_create_order))
        .route("/api/public/pay/notify/{provider}", post(public_pay_notify))
        .route("/api/shortcut/transfer", post(shortcut_transfer))
        // User Portal (/api/my/*)
        .route("/api/my/me", get(my_me))
        .route("/api/my/checkin", post(my_checkin))
        .route("/api/my/shop/redeem", post(my_redeem))
        .route("/api/my/coupons/claim", post(my_claim_coupon))
        // Admin session, SSE, Dashboard & Config
        .route("/api/session", get(get_session))
        .route("/api/events", get(sse_events))
        .route("/api/dashboard/overview", get(dashboard_overview))
        .route("/api/config", get(get_config).put(update_config))
        // 115 QR Login, Accounts, Folders & 302 Cache Control
        .route("/api/115/qrcode/start", post(qr_start))
        .route("/api/115/qrcode/poll", post(qr_poll))
        .route("/api/115/cookie/account/info", get(p115_account_info))
        .route("/api/115/folders", get(p115_folders))
        .route("/api/accounts", get(list_accounts))
        .route(
            "/api/playback/direct-cache",
            get(direct_cache_stats).delete(direct_cache_clear),
        )
        // STRM Tasks & Incremental Life Events
        .route("/api/tasks", get(list_strm_tasks))
        .route("/api/tasks/{index}/run", post(run_strm_task))
        .route("/api/strm/records", get(list_strm_records))
        .route("/api/strm/life-events/sync", post(sync_life_events))
        // Upload Queue & Records
        .route("/api/upload/records", get(list_upload_records))
        .route("/api/upload/tasks/{index}/run", post(run_upload_task))
        // Organizer (Parse / Run / Records)
        .route("/api/organizer/parse", post(organizer_parse))
        .route("/api/organizer/records", get(list_organizer_records))
        .route("/api/organizer/run", post(run_organizer))
        // Subscriptions, Gaps, Dispatch, Sources & Downloaders
        .route(
            "/api/subscriptions",
            get(list_subscriptions).post(create_subscription),
        )
        .route("/api/subscriptions/{id}/gaps", get(subscription_gaps))
        .route(
            "/api/subscriptions/{id}/dispatch",
            post(subscription_dispatch),
        )
        .route("/api/discover/search", post(discover_search))
        .route("/api/sources", get(list_sources))
        .route("/api/downloaders", get(list_downloaders))
        // Storages, File Manager & Pending Deletions
        .route("/api/storages", get(list_storages))
        .route("/api/files/list", get(files_list))
        .route("/api/files/mkdir", post(files_mkdir))
        .route("/api/files/rename", post(files_rename))
        .route("/api/files/move", post(files_move))
        .route("/api/files/copy", post(files_copy))
        .route("/api/files/delete", post(files_delete))
        .route("/api/files/share-transfer", post(files_share_transfer))
        .route("/api/files/offline", post(files_offline))
        .route("/api/files/space", get(files_space))
        .route("/api/deletions/pending", get(list_pending_deletions))
        .route("/api/deletions/pending/purge", post(purge_pending_deletions))
        // HexPool Management
        .route("/api/hexpool/stats", get(hexpool_stats))
        .route("/api/hexpool/published", get(hexpool_published))
        .route("/api/hexpool/publish", post(hexpool_publish))
        // Emby / Lux Playback Monitor & Media Segments
        .route("/api/emby/monitor/status", get(emby_monitor_status))
        .route("/api/emby/risk-events", get(emby_risk_events))
        .route(
            "/api/emby/segments",
            get(emby_segments_get).post(emby_segments_save),
        )
        // Logs, IP Lookup & OpenAPI
        .route("/api/logs", get(list_logs))
        .route("/api/ip/{ip}", get(lookup_ip))
        .route("/api/openapi.json", get(openapi_spec))
        .route("/api/delete-storage/{name}", delete(delete_storage))
        .layer(cors)
        .layer(TraceLayer::new_for_http())
        .with_state(state)
}

fn api_err(status: StatusCode, msg: impl Into<String>) -> Response {
    (status, Json(json!({ "error": msg.into() }))).into_response()
}

// =============================================================================
// Health & Authentication
// =============================================================================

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
    match issue_token(&state.jwt_secret, &req.username, "admin", 72) {
        Ok(token) => Json(json!({ "token": token, "username": req.username, "role": "admin" }))
            .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    }
}

#[derive(Deserialize)]
struct UserPortalLoginReq {
    emby_user_id: String,
    emby_user_name: String,
}

async fn user_portal_login(
    State(state): State<AppState>,
    Json(req): Json<UserPortalLoginReq>,
) -> Response {
    if req.emby_user_id.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "emby_user_id required");
    }
    if let Err(e) = state
        .services
        .economy
        .ensure_user_account(&req.emby_user_id, &req.emby_user_name)
        .await
    {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }
    match issue_token(&state.jwt_secret, &req.emby_user_id, "user", 72) {
        Ok(token) => Json(json!({ "token": token, "emby_user_id": req.emby_user_id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    }
}

async fn get_session(AdminAuth(claims): AdminAuth) -> Json<Value> {
    Json(json!({ "authenticated": true, "username": claims.sub, "role": claims.role }))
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
                    let payload = serde_json::to_string(&ev).unwrap_or_default();
                    let event = Event::default().event(ev.topic).data(payload);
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

// =============================================================================
// Dashboard & Config
// =============================================================================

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

async fn get_config(_auth: AdminAuth, State(state): State<AppState>) -> Json<HexgateConfig> {
    Json(state.config.read().clone())
}

async fn update_config(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(next): Json<HexgateConfig>,
) -> Response {
    match state.save_config(next) {
        Ok(()) => Json(json!({ "saved": true, "pool": state.pool115.stats() })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// 115 QR / Account / Folders / Cache
// =============================================================================

#[derive(Deserialize)]
struct QrStartReq {
    #[serde(default = "default_app")]
    app: String,
}
fn default_app() -> String {
    "web".into()
}

async fn qr_start(_auth: AdminAuth, State(state): State<AppState>, Json(_req): Json<QrStartReq>) -> Response {
    let proxy = {
        let p = state.config.read().system.proxy.clone();
        (!p.trim().is_empty()).then_some(p)
    };
    match Pan115Client::new(proxy.as_deref()) {
        Ok(client) => match client.qrcode_start().await {
            Ok(session) => Json(session).into_response(),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        },
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct QrPollReq {
    session: QRCodeSession,
    #[serde(default = "default_app")]
    app: String,
}

async fn qr_poll(_auth: AdminAuth, State(state): State<AppState>, Json(req): Json<QrPollReq>) -> Response {
    let proxy = {
        let p = state.config.read().system.proxy.clone();
        (!p.trim().is_empty()).then_some(p)
    };
    match Pan115Client::new(proxy.as_deref()) {
        Ok(client) => match client.qrcode_status(&req.session).await {
            Ok(status) => {
                if status.status == 2 {
                    match client.qrcode_login_with_app(&req.session, &req.app).await {
                        Ok(cred) => Json(json!({
                            "status": status,
                            "cookie": cred.to_cookie_header(),
                            "uid": cred.uid,
                        }))
                        .into_response(),
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    }
                } else {
                    Json(json!({ "status": status })).into_response()
                }
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        },
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn p115_account_info(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let driver = match state.primary_115_or_err() {
        Ok(d) => d,
        Err(e) => return api_err(StatusCode::NOT_FOUND, e.to_string()),
    };
    match driver.client().get_user().await {
        Ok(info) => Json(info).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct FolderQuery {
    #[serde(default = "default_root_cid")]
    cid: String,
}
fn default_root_cid() -> String {
    "0".into()
}

async fn p115_folders(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<FolderQuery>,
) -> Response {
    let driver = match state.primary_115_or_err() {
        Ok(d) => d,
        Err(e) => return api_err(StatusCode::NOT_FOUND, e.to_string()),
    };
    match driver.client().list_page(&q.cid, 0, 200, true, None).await {
        Ok((items, total)) => Json(json!({ "items": items, "total": total })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn list_accounts(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let cfg = state.config.read();
    Json(json!({
        "main_cookies": cfg.cookies.main_cookies.iter().map(|a| json!({
            "name": a.name, "enabled": a.enabled, "quota_key": a.quota_key(), "daily_budget": a.daily_budget
        })).collect::<Vec<_>>(),
        "guest_cookies": cfg.cookies.guest_cookies.iter().map(|a| json!({
            "name": a.name, "enabled": a.enabled, "quota_key": a.quota_key(), "daily_budget": a.daily_budget
        })).collect::<Vec<_>>(),
        "pool": state.pool115.stats(),
    }))
}

async fn direct_cache_stats(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!(state.pool115.stats()))
}

async fn direct_cache_clear(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    state.pool115.invalidate_all();
    Json(json!({ "cleared": true }))
}

// =============================================================================
// STRM & Incremental Life Events
// =============================================================================

async fn list_strm_tasks(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!({ "tasks": state.config.read().strm.tasks }))
}

async fn run_strm_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(index): Path<usize>,
) -> Response {
    let (task, strm_cfg, lux_cfg, emby_cfg) = {
        let cfg = state.config.read();
        let Some(task) = cfg.strm.tasks.get(index).cloned() else {
            return api_err(StatusCode::NOT_FOUND, format!("strm task #{index} not found"));
        };
        (task, cfg.strm.clone(), cfg.lux.clone(), cfg.emby.clone())
    };

    let storage_key = if task.storage_name.is_empty() {
        "115"
    } else {
        &task.storage_name
    };
    let Some(driver) = state.drivers.get(storage_key) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("storage driver not found: {storage_key}"),
        );
    };

    match state.strm.run_task(driver, &strm_cfg, &task, 1).await {
        Ok(report) => {
            if lux_cfg.enabled {
                let _ = state.notifier.notify_lux(&lux_cfg, None).await;
            }
            if !emby_cfg.url.is_empty() && !emby_cfg.api_key.is_empty() {
                let _ = state.notifier.notify_emby(&emby_cfg).await;
            }
            Json(report).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_strm_records(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_strm_task_records(100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn sync_life_events(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let driver = match state.primary_115_or_err() {
        Ok(d) => d,
        Err(e) => return api_err(StatusCode::NOT_FOUND, e.to_string()),
    };
    let (strm_cfg, tasks) = {
        let cfg = state.config.read();
        (cfg.strm.clone(), cfg.strm.tasks.clone())
    };
    match state
        .incremental
        .poll_and_sync("primary", 1, driver, &strm_cfg, &tasks)
        .await
    {
        Ok(rep) => Json(rep).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

// =============================================================================
// Upload
// =============================================================================

async fn list_upload_records(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_upload_records(100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn run_upload_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(index): Path<usize>,
) -> Response {
    let task = {
        let cfg = state.config.read();
        let Some(t) = cfg.upload.tasks.get(index).cloned() else {
            return api_err(StatusCode::NOT_FOUND, format!("upload task #{index} not found"));
        };
        t
    };
    let driver = if task.account_name.is_empty() {
        state.drivers.default_115()
    } else {
        state
            .drivers
            .get(&task.account_name)
            .or_else(|| state.drivers.default_115())
    };
    let Some(driver) = driver else {
        return api_err(StatusCode::NOT_FOUND, "no upload storage driver configured");
    };
    match state.upload.run_task(driver, &task, 0).await {
        Ok(summary) => Json(summary).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Organizer
// =============================================================================

#[derive(Deserialize)]
struct ParseReq {
    filename: String,
}

async fn organizer_parse(_auth: AdminAuth, Json(req): Json<ParseReq>) -> Json<Value> {
    Json(json!(parse_media_filename(&req.filename)))
}

async fn list_organizer_records(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_organizer_records(100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RunOrganizerReq {
    #[serde(default = "default_storage_115")]
    storage: String,
    source_dir: String,
    #[serde(default)]
    dry_run: bool,
}
fn default_storage_115() -> String {
    "115".into()
}

async fn run_organizer(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RunOrganizerReq>,
) -> Response {
    let Some(driver) = state.drivers.get(&req.storage) else {
        return api_err(StatusCode::NOT_FOUND, format!("storage not found: {}", req.storage));
    };
    let org_cfg = state.config.read().organizer.clone();
    let engine = OrganizerEngine::new(state.store.clone(), state.events.clone(), org_cfg);
    match engine
        .organize_directory(driver, "manual", &req.source_dir, req.dry_run)
        .await
    {
        Ok(rep) => Json(rep).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Subscriptions, Discover, Sources & Downloaders
// =============================================================================

async fn list_subscriptions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_subscriptions().await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct CreateSubReq {
    media: MediaItemRow,
    #[serde(default = "default_storage_115")]
    target_storage_id: String,
    #[serde(default)]
    seasons_episodes: Vec<(i64, i64)>,
}

async fn create_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateSubReq>,
) -> Response {
    match state
        .subscription
        .subscribe_media(&req.media, &req.seasons_episodes, &req.target_storage_id)
        .await
    {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn subscription_gaps(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.compute_gaps(id).await {
        Ok(gaps) => Json(gaps).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DispatchReq {
    #[serde(default)]
    tmdb_id: i64,
    candidates: Vec<CandidateInput>,
    #[serde(default)]
    pref: QualityPreference,
}

async fn subscription_dispatch(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<DispatchReq>,
) -> Response {
    match state
        .subscription
        .plan_dispatch(id, req.tmdb_id, &req.candidates, &req.pref)
        .await
    {
        Ok(rep) => Json(rep).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn discover_search(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(query): Json<SearchQuery>,
) -> Json<Value> {
    let mut results = Vec::new();
    let sources: Vec<Arc<dyn hexgate_sources::ResourceSource>> =
        state.sources.iter().map(|e| e.value().clone()).collect();
    for src in sources {
        if let Ok(items) = src.search(&query).await {
            results.extend(items);
        }
    }
    Json(json!({ "count": results.len(), "items": results }))
}

async fn list_sources(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let items: Vec<Value> = state
        .sources
        .iter()
        .map(|e| json!({ "id": e.key(), "kind": e.value().kind() }))
        .collect();
    Json(json!({ "sources": items }))
}

async fn list_downloaders(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let items: Vec<Value> = state
        .downloaders
        .iter()
        .map(|e| json!({ "id": e.key(), "kind": e.value().kind() }))
        .collect();
    Json(json!({ "downloaders": items }))
}

// =============================================================================
// Storages, Unified File Manager & Pending Deletions
// =============================================================================

async fn list_storages(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!({ "storages": state.drivers.list() }))
}

async fn delete_storage(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(name): Path<String>,
) -> Json<Value> {
    state.drivers.unregister(&name);
    Json(json!({ "deleted": name }))
}

#[derive(Deserialize)]
struct StoragePathQuery {
    #[serde(default)]
    storage: String,
    #[serde(default = "default_root_path")]
    path: String,
}
fn default_root_path() -> String {
    "/".into()
}

async fn files_list(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    match state.services.filemanager.list(&q.storage, &q.path).await {
        Ok(files) => Json(json!({ "files": files })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct MkdirReq {
    #[serde(default)]
    storage: String,
    path: String,
}

async fn files_mkdir(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MkdirReq>,
) -> Response {
    match state.services.filemanager.mkdir(&req.storage, &req.path).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RenameReq {
    #[serde(default)]
    storage: String,
    file_id: String,
    new_name: String,
}

async fn files_rename(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RenameReq>,
) -> Response {
    match state
        .services
        .filemanager
        .rename(&req.storage, &req.file_id, &req.new_name)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct MoveCopyReq {
    #[serde(default)]
    storage: String,
    file_ids: Vec<String>,
    target_dir_id: String,
}

async fn files_move(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    match state
        .services
        .filemanager
        .move_files(&req.storage, &req.file_ids, &req.target_dir_id)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_copy(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    match state
        .services
        .filemanager
        .copy_files(&req.storage, &req.file_ids, &req.target_dir_id)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DeleteFilesReq {
    #[serde(default)]
    storage: String,
    file_ids: Vec<String>,
    #[serde(default)]
    immediate: bool,
    #[serde(default)]
    reason: String,
}

async fn files_delete(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<DeleteFilesReq>,
) -> Response {
    if req.immediate {
        match state
            .services
            .filemanager
            .delete_immediate(&req.storage, &req.file_ids)
            .await
        {
            Ok(()) => Json(json!({ "deleted": req.file_ids.len() })).into_response(),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    } else {
        let mut ids = Vec::new();
        for fid in &req.file_ids {
            if let Ok(id) = state
                .services
                .filemanager
                .schedule_deletion(&req.storage, fid, "", "", 0, &req.reason, 24)
                .await
            {
                ids.push(id);
            }
        }
        Json(json!({ "queued": ids })).into_response()
    }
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
}

async fn files_share_transfer(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<ShareTransferReq>,
) -> Response {
    match state
        .services
        .filemanager
        .share_transfer(&req.storage, &req.share_code, &req.receive_code, &req.target_dir)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn shortcut_transfer(State(state): State<AppState>, Json(req): Json<ShareTransferReq>) -> Response {
    match state
        .services
        .filemanager
        .share_transfer(&req.storage, &req.share_code, &req.receive_code, &req.target_dir)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct OfflineReq {
    #[serde(default)]
    storage: String,
    url: String,
    #[serde(default)]
    target_dir_id: String,
}

async fn files_offline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<OfflineReq>,
) -> Response {
    match state
        .services
        .filemanager
        .add_offline(&req.storage, &req.url, &req.target_dir_id)
        .await
    {
        Ok(hash) => Json(json!({ "info_hash": hash })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_space(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    match state.services.filemanager.space_info(&q.storage).await {
        Ok(info) => Json(info).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn list_pending_deletions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_due_pending_deletions(200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn purge_pending_deletions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.filemanager.purge_due_deletions(200).await {
        Ok(purged) => Json(json!({ "purged": purged })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// HexPool, Emby Monitor, Segments, Economy, Payment & Logs
// =============================================================================

async fn hexpool_challenge(
    State(state): State<AppState>,
    Json(req): Json<ChallengeRequest>,
) -> Response {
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

async fn emby_webhook_event(
    State(state): State<AppState>,
    Json(session): Json<ActivePlaybackSession>,
) -> Response {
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

#[derive(Deserialize)]
struct RedeemReq {
    item_code: String,
    cost_granules: i64,
    #[serde(default)]
    note: String,
}

async fn my_redeem(
    UserAuth(claims): UserAuth,
    State(state): State<AppState>,
    Json(req): Json<RedeemReq>,
) -> Response {
    match state
        .services
        .economy
        .redeem_shop_item(&claims.sub, &req.item_code, req.cost_granules, &req.note)
        .await
    {
        Ok(balance) => Json(json!({ "balance_after": balance })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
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

async fn public_create_order(
    State(state): State<AppState>,
    Json(req): Json<CreateOrderRequest>,
) -> Response {
    match state.services.payment.create_order(&req).await {
        Ok(order) => Json(order).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn public_pay_notify(
    State(state): State<AppState>,
    Path(_provider): Path<String>,
    Json(params): Json<BTreeMap<String, String>>,
) -> Response {
    let secret = state.config.read().system.webhook_api_key.clone();
    if !secret.is_empty() {
        let sign = params.get("sign").cloned().unwrap_or_default();
        if !verify_epay_signature(&params, &secret, &sign) {
            return api_err(StatusCode::UNAUTHORIZED, "invalid payment signature");
        }
    }
    let order_no = params.get("out_trade_no").cloned().unwrap_or_default();
    let trade_no = params.get("trade_no").cloned().unwrap_or_default();
    match state.services.payment.mark_order_paid(&order_no, &trade_no).await {
        Ok(updated) => Json(json!({ "ok": true, "transitioned": updated })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_logs(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_system_logs(200).await {
        Ok(rows) => Json(rows).into_response(),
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

async fn openapi_spec() -> Json<Value> {
    Json(json!({
        "openapi": "3.1.0",
        "info": {
            "title": "Hexgate Rust API",
            "version": env!("CARGO_PKG_VERSION"),
            "description": "Zero-Caddy, Zero-FFmpeg Rust rewrite of Hexgate for Lux fusion"
        },
        "paths": {
            "/healthz": {},
            "/d/pickcode/{pick_code}/{name}": {},
            "/d/{storage}/{path}": {},
            "/api/v1/resolve": {},
            "/api/v1/hls/{pick_code}": {},
            "/api/login": {},
            "/api/dashboard/overview": {},
            "/api/config": {},
            "/api/tasks/{index}/run": {},
            "/api/strm/life-events/sync": {},
            "/api/upload/tasks/{index}/run": {},
            "/api/organizer/run": {},
            "/api/subscriptions": {},
            "/api/files/list": {},
            "/api/hexpool/callback/challenge": {}
        }
    }))
}
