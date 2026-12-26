//! Plugin catalog & instance lifecycle (`/api/plugins/*`), 115 QRCode login compat,
//! and downloader management (`/api/downloaders/*`).

use std::collections::BTreeMap;

use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post, put};
use axum::{Json, Router};
use hexgate_core::config::PluginInstanceConfig;
use hexgate_p115::Pan115Client;
use serde::Deserialize;
use serde_json::{json, Value};
use uuid::Uuid;

use crate::auth::AdminAuth;
use crate::routes::api_err;
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        // Plugin catalog & instance CRUD
        .route("/api/plugins", get(list_plugins))
        .route("/api/plugins/{id}/instances", post(create_plugin_instance))
        .route(
            "/api/plugins/{id}/instances/{instance_id}",
            put(update_plugin_instance).delete(delete_plugin_instance),
        )
        // Frontend QRCodeModal.tsx compat endpoints for 115 Cookie QR login
        .route(
            "/api/plugins/115/auth/cookie_qrcode/start",
            post(p115_qrcode_start),
        )
        .route(
            "/api/plugins/115/auth/cookie_qrcode/status",
            get(p115_qrcode_status),
        )
        .route(
            "/api/plugins/115/actions/cookie_qrcode_result",
            post(p115_qrcode_result),
        )
        // Downloader management endpoints (complements GET /api/downloaders and /api/downloaders/tasks)
        .route(
            "/api/downloaders/landing-health",
            get(downloader_landing_health),
        )
        .route("/api/downloaders/{id}/status", get(downloader_status))
        .route("/api/downloaders/{id}/limits", put(downloader_set_limits))
        .route("/api/downloaders/{id}/submit", post(downloader_submit))
        .route(
            "/api/downloaders/{id}/tasks/pause",
            post(downloader_pause_tasks),
        )
        .route(
            "/api/downloaders/{id}/tasks/resume",
            post(downloader_resume_tasks),
        )
        .route(
            "/api/downloaders/{id}/tasks/delete",
            post(downloader_delete_tasks),
        )
}

fn infer_plugin_category(plugin_type: &str) -> &'static str {
    match plugin_type.trim().to_ascii_lowercase().as_str() {
        "115" | "webdav" | "alipan" | "aliyun" | "123pan" | "pan123" | "cloud189" | "189"
        | "openlist" | "alist" | "guangya" | "guangyapan" | "local" | "localfs" => "storage",
        "pansou" | "dian115" | "nullbr" | "tg" | "telegram" | "anime" | "rss" | "mikan" | "pt"
        | "torznab" => "source",
        "qbittorrent" | "qb" | "transmission" | "tr" => "downloader",
        _ => "other",
    }
}

fn builtin_plugin_catalog() -> Vec<Value> {
    vec![
        json!({ "id": "115", "name": "115 网盘", "category": "storage", "builtin": true }),
        json!({ "id": "webdav", "name": "WebDAV", "category": "storage", "builtin": true }),
        json!({ "id": "alipan", "name": "阿里云盘 OpenAPI", "category": "storage", "builtin": true }),
        json!({ "id": "123pan", "name": "123 云盘 OpenAPI", "category": "storage", "builtin": true }),
        json!({ "id": "cloud189", "name": "天翼云盘", "category": "storage", "builtin": true }),
        json!({ "id": "openlist", "name": "OpenList / AList", "category": "storage", "builtin": true }),
        json!({ "id": "guangya", "name": "光鸭云盘", "category": "storage", "builtin": true }),
        json!({ "id": "local", "name": "本地文件系统", "category": "storage", "builtin": true }),
        json!({ "id": "pansou", "name": "PanSou 网盘聚合搜索", "category": "source", "builtin": true }),
        json!({ "id": "dian115", "name": "点115 / Nullbr", "category": "source", "builtin": true }),
        json!({ "id": "tg", "name": "Telegram 公开频道", "category": "source", "builtin": true }),
        json!({ "id": "anime", "name": "Mikan / 番剧 RSS", "category": "source", "builtin": true }),
        json!({ "id": "pt", "name": "PT / Torznab 索引器", "category": "source", "builtin": true }),
        json!({ "id": "qbittorrent", "name": "qBittorrent", "category": "downloader", "builtin": true }),
        json!({ "id": "transmission", "name": "Transmission", "category": "downloader", "builtin": true }),
    ]
}

#[derive(Deserialize, Default)]
struct ListPluginsQuery {
    #[serde(default)]
    category: String,
}

async fn list_plugins(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<ListPluginsQuery>,
) -> Json<Value> {
    let filter_cat = q.category.trim().to_ascii_lowercase();
    let use_filter = !filter_cat.is_empty() && filter_cat != "all";

    let masked = state.config.read().masked_for_api();
    let catalog: Vec<Value> = builtin_plugin_catalog()
        .into_iter()
        .filter(|p| {
            !use_filter
                || p.get("category")
                    .and_then(Value::as_str)
                    .is_some_and(|c| c == filter_cat)
        })
        .collect();
    let instances: Vec<PluginInstanceConfig> = masked
        .plugins
        .instances
        .into_iter()
        .filter(|inst| {
            if !use_filter {
                return true;
            }
            let cat = if inst.category.trim().is_empty() {
                infer_plugin_category(&inst.plugin_type)
            } else {
                inst.category.trim()
            };
            cat.eq_ignore_ascii_case(&filter_cat)
        })
        .collect();

    Json(json!({
        "plugins": catalog,
        "instances": instances,
        "registered_drivers": state.drivers.list(),
        "registered_sources": state.sources.iter().map(|e| e.key().clone()).collect::<Vec<_>>(),
        "registered_downloaders": state.downloaders.iter().map(|e| e.key().clone()).collect::<Vec<_>>(),
    }))
}

async fn create_plugin_instance(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plugin_id): Path<String>,
    Json(mut inst): Json<PluginInstanceConfig>,
) -> Response {
    if inst.plugin_type.trim().is_empty() {
        inst.plugin_type = plugin_id.trim().to_owned();
    }
    if inst.plugin_type.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "plugin type is required");
    }
    if inst.id.trim().is_empty() {
        inst.id = format!(
            "{}_{}",
            inst.plugin_type.trim().to_ascii_lowercase(),
            &Uuid::now_v7().simple().to_string()[..8]
        );
    }
    if inst.name.trim().is_empty() {
        inst.name = inst.id.clone();
    }
    if inst.category.trim().is_empty() {
        inst.category = infer_plugin_category(&inst.plugin_type).to_owned();
    }

    let mut next = state.config.read().clone();
    if next.plugins.instances.iter().any(|i| i.id == inst.id) {
        return api_err(
            StatusCode::CONFLICT,
            format!("plugin instance already exists: {}", inst.id),
        );
    }
    let created_id = inst.id.clone();
    next.plugins.instances.push(inst);
    let masked_inst = next
        .masked_for_api()
        .plugins
        .instances
        .into_iter()
        .find(|i| i.id == created_id);
    match state.save_config(next) {
        Ok(()) => Json(json!({
            "saved": true,
            "id": created_id,
            "instance": masked_inst,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn update_plugin_instance(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, instance_id)): Path<(String, String)>,
    Json(mut inst): Json<PluginInstanceConfig>,
) -> Response {
    let existing = state.config.read().clone();
    let mut next = existing.clone();
    let Some(slot) = next
        .plugins
        .instances
        .iter_mut()
        .find(|i| i.id == instance_id)
    else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("plugin instance not found: {instance_id}"),
        );
    };

    inst.id = instance_id.clone();
    if inst.plugin_type.trim().is_empty() {
        inst.plugin_type = if slot.plugin_type.is_empty() {
            plugin_id.trim().to_owned()
        } else {
            slot.plugin_type.clone()
        };
    }
    if inst.name.trim().is_empty() {
        inst.name = slot.name.clone();
    }
    if inst.category.trim().is_empty() {
        inst.category = infer_plugin_category(&inst.plugin_type).to_owned();
    }
    *slot = inst;
    // Preserve masked passwords/tokens/extra secrets from existing config
    next.merge_secrets_from(&existing);

    let masked_inst = next
        .masked_for_api()
        .plugins
        .instances
        .into_iter()
        .find(|i| i.id == instance_id);
    match state.save_config(next) {
        Ok(()) => Json(json!({
            "updated": true,
            "id": instance_id,
            "instance": masked_inst,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_plugin_instance(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((_plugin_id, instance_id)): Path<(String, String)>,
) -> Response {
    let mut next = state.config.read().clone();
    let before = next.plugins.instances.len();
    next.plugins.instances.retain(|i| i.id != instance_id);
    if next.plugins.instances.len() == before {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("plugin instance not found: {instance_id}"),
        );
    }
    match state.save_config(next) {
        Ok(()) => Json(json!({ "deleted": 1, "id": instance_id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// 115 Cookie QR Code Login (Frontend QRCodeModal.tsx Compat)
// =============================================================================

async fn p115_qrcode_start(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let proxy = state.config.read().system.proxy.clone();
    let client = match Pan115Client::new((!proxy.trim().is_empty()).then_some(proxy.as_str())) {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };
    match client.qrcode_start().await {
        Ok(session) => {
            let sid = session.uid.clone();
            let qrcode_url = session.qrcode.clone();
            let result_val = json!({
                "uid": session.uid,
                "time": session.time,
                "sign": session.sign,
                "qrcode": session.qrcode,
            });
            state.qr_sessions.insert(sid.clone(), session);
            Json(json!({
                "session_id": sid,
                "qrcode_url": qrcode_url,
                "result": result_val,
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct QrStatusQuery {
    #[serde(default, alias = "uid")]
    session_id: String,
}

async fn p115_qrcode_status(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<QrStatusQuery>,
) -> Response {
    let sid = q.session_id.trim();
    let Some(session) = state.qr_sessions.get(sid).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, "qr session not found or expired");
    };
    let proxy = state.config.read().system.proxy.clone();
    let client = match Pan115Client::new((!proxy.trim().is_empty()).then_some(proxy.as_str())) {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };
    match client.qrcode_status(&session).await {
        Ok(st) => {
            let status_str = match st.status {
                0 => "pending",
                1 => "scanned",
                2 => "completed",
                -1 => "expired",
                -2 => "canceled",
                _ => "unknown",
            };
            if st.is_expired() || st.is_canceled() {
                state.qr_sessions.remove(sid);
            }
            Json(json!({
                "session_id": sid,
                "status": status_str,
                "raw_status": st.status,
                "msg": st.msg,
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct QrResultParams {
    #[serde(default = "default_qr_app")]
    app: String,
    #[serde(default, alias = "session_id")]
    uid: String,
}
fn default_qr_app() -> String {
    "web".into()
}

#[derive(Deserialize, Default)]
struct QrResultReq {
    #[serde(default)]
    params: Option<QrResultParams>,
    #[serde(default)]
    app: String,
    #[serde(default, alias = "session_id")]
    uid: String,
}

async fn p115_qrcode_result(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<QrResultReq>,
) -> Response {
    let (uid, app) = if let Some(p) = req.params {
        (p.uid, p.app)
    } else {
        (
            req.uid,
            if req.app.trim().is_empty() {
                default_qr_app()
            } else {
                req.app
            },
        )
    };
    let sid = uid.trim();
    let Some(session) = state.qr_sessions.get(sid).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, "qr session not found or expired");
    };
    let proxy = state.config.read().system.proxy.clone();
    let client = match Pan115Client::new((!proxy.trim().is_empty()).then_some(proxy.as_str())) {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };
    match client.qrcode_login_with_app(&session, app.trim()).await {
        Ok(cred) => {
            state.qr_sessions.remove(sid);
            let cookie_string = cred.to_cookie_header();
            Json(json!({
                "data": {
                    "cookie": cred,
                    "cookie_string": cookie_string,
                }
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

// =============================================================================
// Downloader Management Endpoints
// =============================================================================

async fn downloader_landing_health(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let default_save_dir = state.config.read().subscription.default_save_dir.clone();
    let drivers = state.drivers.list();
    let mut dl_entries = Vec::new();
    for entry in state.downloaders.iter() {
        dl_entries.push(json!({
            "id": entry.key(),
            "kind": entry.value().kind(),
        }));
    }
    let storage_ready = !drivers.is_empty();
    let healthy = !dl_entries.is_empty() || state.pool115.primary_driver().is_some();
    Json(json!({
        "healthy": healthy,
        "downloader_count": dl_entries.len(),
        "downloaders": dl_entries,
        "default_save_dir": default_save_dir,
        "storage_ready": storage_ready,
        "drivers": drivers,
    }))
}

async fn downloader_status(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.list_tasks().await {
        Ok(tasks) => {
            let mut dl_speed = 0i64;
            let mut up_speed = 0i64;
            let mut paused = 0usize;
            let mut downloading = 0usize;
            let mut seeding = 0usize;
            for t in &tasks {
                dl_speed += t.dlspeed;
                up_speed += t.upspeed;
                let s = t.state.to_ascii_lowercase();
                if s.contains("pause") || s.contains("stop") {
                    paused += 1;
                } else if s.contains("up") || s.contains("seed") || t.progress >= 1.0 {
                    seeding += 1;
                } else {
                    downloading += 1;
                }
            }
            Json(json!({
                "id": id,
                "kind": dl.kind(),
                "connected": true,
                "task_count": tasks.len(),
                "downloading": downloading,
                "seeding": seeding,
                "paused": paused,
                "dl_speed": dl_speed,
                "up_speed": up_speed,
            }))
            .into_response()
        }
        Err(e) => Json(json!({
            "id": id,
            "kind": dl.kind(),
            "connected": false,
            "error": e.to_string(),
        }))
        .into_response(),
    }
}

#[derive(Deserialize)]
struct DownloaderLimitsReq {
    #[serde(default)]
    dl_limit: i64,
    #[serde(default)]
    up_limit: i64,
}

async fn downloader_set_limits(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderLimitsReq>,
) -> Response {
    if !state.downloaders.contains_key(&id) {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    }
    let dl_limit = req.dl_limit.max(0);
    let up_limit = req.up_limit.max(0);

    // Persist on matching plugin instance if configured, and mirror to user_preferences.
    let mut next = state.config.read().clone();
    if let Some(inst) = next.plugins.instances.iter_mut().find(|i| i.id == id) {
        let mut extra: BTreeMap<String, serde_yaml_ng::Value> = inst.extra.clone();
        extra.insert(
            "dl_limit".into(),
            serde_yaml_ng::Value::Number(dl_limit.into()),
        );
        extra.insert(
            "up_limit".into(),
            serde_yaml_ng::Value::Number(up_limit.into()),
        );
        inst.extra = extra;
        if let Err(e) = state.save_config(next) {
            return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
        }
    }
    let _ = state
        .store
        .put_user_preference(
            "downloader_limits",
            &id,
            &json!({ "dl_limit": dl_limit, "up_limit": up_limit }).to_string(),
        )
        .await;
    Json(json!({
        "updated": true,
        "id": id,
        "dl_limit": dl_limit,
        "up_limit": up_limit,
    }))
    .into_response()
}

#[derive(Deserialize)]
struct DownloaderSubmitReq {
    url: String,
    #[serde(default)]
    save_path: Option<String>,
    #[serde(default)]
    category: Option<String>,
}

async fn downloader_submit(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderSubmitReq>,
) -> Response {
    if req.url.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "url is required");
    }
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl
        .add_url(
            req.url.trim(),
            req.save_path.as_deref(),
            req.category.as_deref(),
        )
        .await
    {
        Ok(()) => Json(json!({ "submitted": true, "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderHashesReq {
    hashes: Vec<String>,
    #[serde(default)]
    delete_files: bool,
}

async fn downloader_pause_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.pause(&req.hashes).await {
        Ok(()) => Json(json!({ "paused": req.hashes.len() })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_resume_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.resume(&req.hashes).await {
        Ok(()) => Json(json!({ "resumed": req.hashes.len() })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_delete_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.delete(&req.hashes, req.delete_files).await {
        Ok(()) => Json(json!({ "deleted": req.hashes.len() })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}
