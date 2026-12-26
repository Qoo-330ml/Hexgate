//! Native 302 redirect engine, 115 Cookie & OpenAPI routes, STRM tasks/life-events, and Upload queue.

use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post};
use axum::{Json, Router};
use hexgate_p115::{Open115Client, Pan115Client, QRCodeSession};
use serde::Deserialize;
use serde_json::{json, Value};

use crate::auth::AdminAuth;
use crate::redirect302;
use crate::routes::api_err;
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        // Native 302 Redirect Engine (replaces Caddy)
        .route("/d/pickcode/{pick_code}", get(redirect302::redirect_by_pickcode))
        .route(
            "/d/pickcode/{pick_code}/{*name}",
            get(redirect302::redirect_by_pickcode_with_name),
        )
        .route(
            "/d/{storage}/{*path}",
            get(redirect302::redirect_by_storage_path),
        )
        .route("/strm/api/302", get(redirect302::redirect_legacy_strm_302))
        .route(
            "/api/v1/resolve",
            get(redirect302::resolve_json_get).post(redirect302::resolve_json_post),
        )
        .route("/api/v1/hls/{pick_code}", get(redirect302::resolve_cloud_hls))
        // 115 Cookie QR, Account Info, Folders, OpenAPI & Direct Cache
        .route("/api/115/qrcode/start", post(qr_start))
        .route("/api/115/qrcode/poll", post(qr_poll))
        .route("/api/115/qrcode/token", get(qr_token_get))
        .route("/api/115/qrcode/status", get(qr_status_get))
        .route("/api/115/qrcode/result", post(qr_poll))
        .route(
            "/api/115/cookie/account/info",
            get(p115_account_info).post(p115_account_info),
        )
        .route("/api/115/signin", post(p115_signin))
        .route("/api/115/folders", get(p115_folders))
        .route("/api/115/binding-generations", get(p115_binding_generations))
        .route("/api/115/open/qrcode/token", get(open115_qr_token))
        .route("/api/115/open/qrcode/status", post(open115_qr_status))
        .route("/api/115/open/qrcode/result", post(open115_qr_result))
        .route("/api/115/open/account/info", post(open115_account_info))
        .route("/api/115/open/authorize_url", get(open115_authorize_url))
        .route("/api/accounts", get(list_accounts))
        .route(
            "/api/playback/direct-cache",
            get(direct_cache_stats).delete(direct_cache_clear),
        )
        .route("/api/playback/direct-cache/{*key}", delete(direct_cache_clear))
        // Unified Tasks (STRM / Upload / Organize) + legacy /api/tasks/{index}/run
        .route("/api/tasks", get(list_strm_tasks))
        .route("/api/tasks/{task_type}", get(list_tasks_by_type))
        .route("/api/tasks/{task_type}/status", get(get_task_status))
        .route("/api/tasks/{task_type}/check", get(check_task_ready))
        .route("/api/tasks/{task_type}/progress", get(get_task_progress))
        .route("/api/tasks/{task_type}/run", post(run_strm_task_or_type))
        .route("/api/tasks/{task_type}/cancel", post(cancel_task_by_type))
        .route("/api/tasks/{task_type}/{index}/run", post(run_indexed_task))
        .route("/api/tasks/{task_type}/{index}/cancel", post(cancel_indexed_task))
        .route("/api/tasks/{task_type}/{index}", delete(delete_indexed_task))
        // STRM Records & Incremental Life Events
        .route("/api/strm/records", get(list_strm_records))
        .route("/api/strm/life-events/sync", post(sync_life_events))
        .route("/api/strm/life-events/poll", post(sync_life_events))
        .route("/api/strm/life-events/status", get(life_events_status))
        .route("/api/strm/life-events/reset", post(life_events_reset))
        // Upload Queue, Records & Retry
        .route(
            "/api/upload/records",
            get(list_upload_records).delete(clear_upload_records),
        )
        .route("/api/upload/records/{id}/retry", post(retry_upload_record))
        .route("/api/upload/tasks/{index}/run", post(run_upload_task))
}

#[derive(Deserialize)]
struct QrStartReq {
    #[serde(default = "default_app")]
    app: String,
}
fn default_app() -> String {
    "web".into()
}

async fn qr_start(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<QrStartReq>,
) -> Response {
    let proxy = {
        let p = state.config.read().system.proxy.clone();
        (!p.trim().is_empty()).then_some(p)
    };
    match Pan115Client::new(proxy.as_deref()) {
        Ok(client) => match client.qrcode_start().await {
            Ok(session) => Json(json!({ "session": session, "app": req.app })).into_response(),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        },
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn qr_token_get(_auth: AdminAuth, State(state): State<AppState>) -> Response {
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
struct QrStatusQuery {
    uid: String,
    time: i64,
    sign: String,
}

async fn qr_status_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<QrStatusQuery>,
) -> Response {
    let proxy = {
        let p = state.config.read().system.proxy.clone();
        (!p.trim().is_empty()).then_some(p)
    };
    let session = QRCodeSession {
        uid: q.uid,
        time: q.time,
        sign: q.sign,
        qrcode: String::new(),
    };
    match Pan115Client::new(proxy.as_deref()) {
        Ok(client) => match client.qrcode_status(&session).await {
            Ok(status) => Json(status).into_response(),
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

async fn qr_poll(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<QrPollReq>,
) -> Response {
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

async fn p115_signin(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let driver = match state.primary_115_or_err() {
        Ok(d) => d,
        Err(e) => return api_err(StatusCode::NOT_FOUND, e.to_string()),
    };
    match driver.client().points_sign_in().await {
        Ok(result) => Json(json!({ "signed_in": true, "result": result })).into_response(),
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

async fn p115_binding_generations(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!({ "pool": state.pool115.stats() }))
}

#[derive(Deserialize)]
struct OpenQrQuery {
    #[serde(default)]
    client_id: String,
}

async fn open115_qr_token(_auth: AdminAuth, Query(q): Query<OpenQrQuery>) -> Response {
    let client = match Open115Client::new("", "") {
        Ok(c) => c.with_client_id(&q.client_id),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    match client.auth_device_code().await {
        Ok(dev) => Json(json!({ "device": dev })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct OpenQrStatusReq {
    uid: String,
    time: i64,
    sign: String,
}

async fn open115_qr_status(_auth: AdminAuth, Json(req): Json<OpenQrStatusReq>) -> Response {
    let client = match Open115Client::new("", "") {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    match client.qrcode_status(&req.uid, req.time, &req.sign).await {
        Ok(st) => Json(st).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct OpenQrResultReq {
    uid: String,
    code_verifier: String,
}

async fn open115_qr_result(_auth: AdminAuth, Json(req): Json<OpenQrResultReq>) -> Response {
    let client = match Open115Client::new("", "") {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    match client
        .device_code_to_token(&req.uid, &req.code_verifier)
        .await
    {
        Ok(tok) => Json(tok).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct OpenAccountInfoReq {
    access_token: String,
    #[serde(default)]
    refresh_token: String,
}

async fn open115_account_info(
    _auth: AdminAuth,
    Json(req): Json<OpenAccountInfoReq>,
) -> Response {
    let client = match Open115Client::new(&req.access_token, &req.refresh_token) {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    match client.user_info().await {
        Ok(v) => Json(v).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct AuthorizeUrlQuery {
    client_id: String,
    redirect_uri: String,
    #[serde(default)]
    state: String,
}

async fn open115_authorize_url(
    _auth: AdminAuth,
    Query(q): Query<AuthorizeUrlQuery>,
) -> Response {
    let client = match Open115Client::new("", "") {
        Ok(c) => c.with_client_id(&q.client_id),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    let url = client.authorize_url(&q.redirect_uri, &q.state);
    Json(json!({ "url": url })).into_response()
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
// Tasks (STRM & Upload)
// =============================================================================

async fn list_strm_tasks(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!({ "tasks": state.config.read().strm.tasks }))
}

async fn list_tasks_by_type(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(task_type): Path<String>,
) -> Response {
    let cfg = state.config.read();
    match task_type.as_str() {
        "strm" => Json(json!({ "type": "strm", "tasks": cfg.strm.tasks })).into_response(),
        "upload" => Json(json!({ "type": "upload", "tasks": cfg.upload.tasks })).into_response(),
        "organizer" | "organize" => Json(json!({
            "type": "organizer",
            "tasks": [{
                "name": "default",
                "movie_target_dir": cfg.organizer.movie_target_dir,
                "tv_target_dir": cfg.organizer.tv_target_dir,
                "anime_target_dir": cfg.organizer.anime_target_dir,
            }]
        }))
        .into_response(),
        _ => api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        ),
    }
}

async fn get_task_status(_auth: AdminAuth, Path(task_type): Path<String>) -> Json<Value> {
    Json(json!({ "type": task_type, "running": false }))
}

async fn check_task_ready(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(task_type): Path<String>,
) -> Json<Value> {
    let ready = state.drivers.default_115().is_some();
    Json(json!({ "type": task_type, "ready": ready }))
}

async fn get_task_progress(_auth: AdminAuth, Path(task_type): Path<String>) -> Json<Value> {
    Json(json!({ "type": task_type, "progress": 0, "total": 0 }))
}

async fn cancel_task_by_type(_auth: AdminAuth, Path(task_type): Path<String>) -> Json<Value> {
    Json(json!({ "type": task_type, "cancelled": true }))
}

async fn cancel_indexed_task(
    _auth: AdminAuth,
    Path((task_type, index)): Path<(String, usize)>,
) -> Json<Value> {
    Json(json!({ "type": task_type, "index": index, "cancelled": true }))
}

async fn delete_indexed_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((task_type, index)): Path<(String, usize)>,
) -> Response {
    let mut next = state.config.read().clone();
    match task_type.as_str() {
        "strm" if index < next.strm.tasks.len() => {
            next.strm.tasks.remove(index);
        }
        "upload" if index < next.upload.tasks.len() => {
            next.upload.tasks.remove(index);
        }
        _ => return api_err(StatusCode::NOT_FOUND, "task not found"),
    }
    match state.save_config(next) {
        Ok(()) => Json(json!({ "deleted": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn run_strm_task_or_type(
    auth: AdminAuth,
    state: State<AppState>,
    Path(task_type): Path<String>,
) -> Response {
    if let Ok(idx) = task_type.parse::<usize>() {
        return run_strm_task_inner(state, idx).await;
    }
    run_indexed_task(auth, state, Path((task_type, 0))).await
}

async fn run_indexed_task(
    _auth: AdminAuth,
    state: State<AppState>,
    Path((task_type, index)): Path<(String, usize)>,
) -> Response {
    match task_type.as_str() {
        "strm" => run_strm_task_inner(state, index).await,
        "upload" => run_upload_task_inner(state, index).await,
        "organizer" | "organize" => api_err(
            StatusCode::BAD_REQUEST,
            "use POST /api/organizer/run with an explicit source_dir to trigger organizer",
        ),
        _ => api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        ),
    }
}

async fn run_strm_task_inner(State(state): State<AppState>, index: usize) -> Response {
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
                let paths = vec![task.output_dir.clone()];
                let _ = state.notifier.notify_emby_paths(&emby_cfg, &paths).await;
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
        Ok(rep) => {
            crate::scheduler::notify_media_servers_if_changed(&state, &rep.strm_reports).await;
            Json(rep).into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn life_events_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let cursor = state
        .store
        .get_life_event_state("primary")
        .await
        .ok()
        .flatten();
    Json(json!({ "cursor": cursor })).into_response()
}

async fn life_events_reset(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.reset_life_event_state("primary").await {
        Ok(()) => Json(json!({ "reset": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_upload_records(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_upload_records(100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn clear_upload_records(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.clear_upload_records().await {
        Ok(deleted) => Json(json!({ "deleted": deleted })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn retry_upload_record(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let Some(driver) = state.drivers.default_115() else {
        return api_err(StatusCode::NOT_FOUND, "no upload storage driver configured");
    };
    match state.upload.retry_record(driver, id).await {
        Ok(res) => Json(res).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn run_upload_task(
    _auth: AdminAuth,
    state: State<AppState>,
    Path(index): Path<usize>,
) -> Response {
    run_upload_task_inner(state, index).await
}

async fn run_upload_task_inner(State(state): State<AppState>, index: usize) -> Response {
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
