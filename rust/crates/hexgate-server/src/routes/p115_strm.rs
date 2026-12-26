//! Native 302 redirect engine, 115 Cookie & OpenAPI routes (multi-account sign-in, recycle bin,
//! offline downloads, binding generations), precision direct cache, STRM tasks/life-events,
//! unified non-blocking async task runtime (`/api/tasks/*`), and Upload queue.

use std::collections::{HashMap, HashSet};
use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::{Html, IntoResponse, Response};
use axum::routing::{delete, get, post};
use axum::{Json, Router};
use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::config::{
    extract_cookie_field, normalize_rapid_cooldown_minutes, parse_user_id_from_uid,
};
use hexgate_core::{normalize_cloud_path, HexError, StorageDriver, VfsKind};
use hexgate_db::{binding_scope_for_strm_task, UploadRecordQuery};
use hexgate_organizer::{
    LocalOrganizer, LocalOrganizerOptions, OrganizeRunOptions, OrganizerEngine, TmdbClient,
};
use hexgate_p115::{AccountInfo, Driver115, Open115Client, Pan115Client, QRCodeSession};
use hexgate_services::normalize_storage_id;
use hexgate_strm::{check_strm_ready, StrmRunOptions};
use hexgate_upload::{TaskKind, TaskStatus, UploadRunOptions};
use serde::Deserialize;
use serde_json::{json, Value};
use uuid::Uuid;

use crate::auth::AdminAuth;
use crate::redirect302;
use crate::routes::api_err;
use crate::state::AppState;

/// Short-lived OAuth state cache for `/api/115/open/authorize_url` -> `/api/115/open/callback`.
#[derive(Clone)]
struct PendingOpenOAuthState {
    client_id: String,
    client_secret: String,
    redirect_uri: String,
    expires_at: Instant,
}

static OPEN115_OAUTH_STATES: OnceLock<DashMap<String, PendingOpenOAuthState>> = OnceLock::new();

fn oauth_states() -> &'static DashMap<String, PendingOpenOAuthState> {
    OPEN115_OAUTH_STATES.get_or_init(DashMap::new)
}

pub fn routes() -> Router<AppState> {
    Router::new()
        // Native 302 Redirect Engine (replaces Caddy)
        .route(
            "/d/pickcode/{pick_code}",
            get(redirect302::redirect_by_pickcode),
        )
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
        // 115 Cookie QR, Account Info, Sign-in, Folders, Binding Generations & OpenAPI
        .route("/api/115/qrcode/start", post(qr_start))
        .route("/api/115/qrcode/poll", post(qr_poll))
        .route("/api/115/qrcode/token", get(qr_token_get))
        .route("/api/115/qrcode/status", get(qr_status_get))
        .route(
            "/api/115/qrcode/result",
            get(qr_result_get).post(qr_result_post),
        )
        .route(
            "/api/115/cookie/account/info",
            get(p115_account_info_get).post(p115_account_info_post),
        )
        .route("/api/115/signin", post(p115_signin))
        .route("/api/115/folders", get(p115_folders))
        .route("/api/115/binding-generations", get(p115_binding_generations))
        // 115 Recycle Bin & Offline Downloads (Stage 2A Driver115)
        .route("/api/115/recycle/list", get(p115_recycle_list))
        .route("/api/115/recycle/clean", post(p115_recycle_clean))
        .route("/api/115/recycle/revert", post(p115_recycle_revert))
        .route("/api/115/offline/list", get(p115_offline_list))
        .route("/api/115/offline/add", post(p115_offline_add))
        .route("/api/115/offline/delete", post(p115_offline_delete))
        .route("/api/115/offline/clear", post(p115_offline_clear))
        // 115 Open Platform OAuth & QR
        .route("/api/115/open/qrcode/token", get(open115_qr_token))
        .route("/api/115/open/qrcode/status", post(open115_qr_status))
        .route("/api/115/open/qrcode/result", post(open115_qr_result))
        .route("/api/115/open/account/info", post(open115_account_info))
        .route("/api/115/open/authorize_url", get(open115_authorize_url))
        .route("/api/115/open/callback", get(open115_oauth_callback))
        .route("/api/accounts", get(list_accounts))
        // Direct Link Cache (GET list + precision single-key DELETE vs clear-all DELETE)
        .route(
            "/api/playback/direct-cache",
            get(direct_cache_list).delete(direct_cache_delete_query_or_all),
        )
        .route(
            "/api/playback/direct-cache/{*key}",
            delete(direct_cache_delete_by_path),
        )
        // Unified Async Tasks (STRM / Upload / Organize) + legacy /api/tasks/{index}/run
        .route("/api/tasks", get(list_strm_tasks))
        .route("/api/tasks/{task_type}", get(list_tasks_by_type))
        .route("/api/tasks/{task_type}/status", get(get_task_status))
        .route("/api/tasks/{task_type}/check", get(check_task_ready))
        .route("/api/tasks/{task_type}/progress", get(get_task_progress))
        .route("/api/tasks/{task_type}/run", post(run_strm_task_or_type))
        .route("/api/tasks/{task_type}/cancel", post(cancel_task_by_type))
        .route("/api/tasks/{task_type}/{index}/run", post(run_indexed_task))
        .route(
            "/api/tasks/{task_type}/{index}/cancel",
            post(cancel_indexed_task),
        )
        .route("/api/tasks/{task_type}/{index}", delete(delete_indexed_task))
        // STRM Records, Readiness Check & Incremental Life Events
        .route("/api/strm/check", get(check_strm_ready_endpoint))
        .route("/api/strm/records", get(list_strm_records))
        .route("/api/strm/life-events/sync", post(sync_life_events))
        .route("/api/strm/life-events/poll", post(sync_life_events))
        .route("/api/strm/life-events/status", get(life_events_status))
        .route("/api/strm/life-events/reset", post(life_events_reset))
        // Upload Queue, Progress, Records & Real-Driver Retry
        .route("/api/upload/progress", get(get_upload_progress))
        .route(
            "/api/upload/records",
            get(list_upload_records).delete(clear_upload_records),
        )
        .route("/api/upload/records/{id}/retry", post(retry_upload_record))
        .route("/api/upload/tasks/{index}/run", post(run_upload_task))
}

// =============================================================================
// 115 Cookie QR Login
// =============================================================================

#[derive(Deserialize, Default)]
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
    body: Bytes,
) -> Response {
    let req: QrStartReq = serde_json::from_slice(&body).unwrap_or_default();
    let app = if req.app.trim().is_empty() {
        default_app()
    } else {
        req.app.trim().to_owned()
    };
    match state.shared_qr_pan_client() {
        Ok(client) => match client.qrcode_start().await {
            Ok(session) => {
                state
                    .qr_sessions
                    .insert(session.uid.clone(), session.clone());
                Json(json!({
                    "state": true,
                    "session": session,
                    "data": session,
                    "app": app,
                }))
                .into_response()
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        },
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn qr_token_get(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.shared_qr_pan_client() {
        Ok(client) => match client.qrcode_start().await {
            Ok(session) => {
                state
                    .qr_sessions
                    .insert(session.uid.clone(), session.clone());
                Json(json!({
                    "state": true,
                    "uid": session.uid,
                    "time": session.time,
                    "sign": session.sign,
                    "qrcode": session.qrcode,
                    "data": session,
                }))
                .into_response()
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        },
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct QrStatusQuery {
    uid: String,
    #[serde(default)]
    time: i64,
    #[serde(default)]
    sign: String,
}

async fn qr_status_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<QrStatusQuery>,
) -> Response {
    let session = if q.time > 0 && !q.sign.trim().is_empty() {
        QRCodeSession {
            uid: q.uid,
            time: q.time,
            sign: q.sign,
            qrcode: String::new(),
        }
    } else if let Some(cached) = state.qr_sessions.get(q.uid.trim()) {
        cached.value().clone()
    } else {
        QRCodeSession {
            uid: q.uid,
            time: q.time,
            sign: q.sign,
            qrcode: String::new(),
        }
    };
    match state.shared_qr_pan_client() {
        Ok(client) => match client.qrcode_status(&session).await {
            Ok(status) => Json(json!({
                "state": true,
                "status": status.status,
                "msg": status.msg,
                "version": status.version,
                "data": status,
            }))
            .into_response(),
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
    let app = if req.app.trim().is_empty() {
        default_app()
    } else {
        req.app.trim().to_owned()
    };
    match state.shared_qr_pan_client() {
        Ok(client) => match client.qrcode_status(&req.session).await {
            Ok(status) => {
                if status.status == 2 {
                    match client.qrcode_login_with_app(&req.session, &app).await {
                        Ok(cred) => {
                            let cookie_str = cred.to_cookie_header();
                            state.qr_sessions.remove(&req.session.uid);
                            Json(json!({
                                "state": true,
                                "status": status,
                                "cookie": cookie_str,
                                "uid": cred.uid,
                                "data": {
                                    "cookie": cookie_map_from_cred(&cred),
                                    "cookie_str": cookie_str,
                                    "uid": cred.uid,
                                }
                            }))
                            .into_response()
                        }
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    }
                } else {
                    Json(json!({ "state": true, "status": status })).into_response()
                }
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        },
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct QrResultReq {
    #[serde(default)]
    uid: String,
    #[serde(default = "default_app")]
    app: String,
    #[serde(default)]
    session: Option<QRCodeSession>,
    #[serde(default)]
    time: i64,
    #[serde(default)]
    sign: String,
}

async fn qr_result_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<QrResultReq>,
) -> Response {
    qr_result_inner(state, q).await
}

async fn qr_result_post(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Bytes,
) -> Response {
    let req: QrResultReq = match serde_json::from_slice(&body) {
        Ok(r) => r,
        Err(e) => {
            return api_err(
                StatusCode::BAD_REQUEST,
                format!("invalid qrcode result payload: {e}"),
            );
        }
    };
    qr_result_inner(state, req).await
}

async fn qr_result_inner(state: AppState, req: QrResultReq) -> Response {
    let app = if req.app.trim().is_empty() {
        default_app()
    } else {
        req.app.trim().to_owned()
    };
    let session = if let Some(s) = req.session {
        s
    } else {
        let uid = req.uid.trim();
        if uid.is_empty() {
            return api_err(StatusCode::BAD_REQUEST, "uid or session is required");
        }
        if let Some(cached) = state.qr_sessions.get(uid) {
            cached.value().clone()
        } else {
            QRCodeSession {
                uid: uid.to_owned(),
                time: req.time,
                sign: req.sign,
                qrcode: String::new(),
            }
        }
    };

    let client = match state.shared_qr_pan_client() {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    match client.qrcode_login_with_app(&session, &app).await {
        Ok(cred) => {
            let cookie_str = cred.to_cookie_header();
            state.qr_sessions.remove(&session.uid);
            // Best-effort account info lookup so the UI can display user_name immediately.
            let proxy = {
                let p = state.config.read().system.proxy.trim().to_owned();
                (!p.is_empty()).then_some(p)
            };
            let user_name = match Pan115Client::from_cookie(&cookie_str, proxy.as_deref()) {
                Ok(c) => c
                    .get_user()
                    .await
                    .ok()
                    .map(|u| u.user_name)
                    .unwrap_or_default(),
                Err(_) => String::new(),
            };
            let cookie_map = cookie_map_from_cred(&cred);
            Json(json!({
                "state": true,
                "cookie": cookie_str,
                "uid": cred.uid,
                "user_name": user_name,
                "data": {
                    "cookie": cookie_map,
                    "cookie_str": cookie_str,
                    "uid": cred.uid,
                    "user_name": user_name,
                    "account_name": user_name,
                },
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

fn cookie_map_from_cred(cred: &hexgate_p115::Credential) -> Value {
    let mut m = serde_json::Map::new();
    m.insert("UID".into(), json!(cred.uid));
    m.insert("CID".into(), json!(cred.cid));
    m.insert("SEID".into(), json!(cred.seid));
    if !cred.kid.is_empty() {
        m.insert("KID".into(), json!(cred.kid));
    }
    Value::Object(m)
}

// =============================================================================
// 115 Account Info, Multi-Account Sign-In, Folders & Binding Generations
// =============================================================================

#[derive(Deserialize, Default)]
struct AccountInfoReq {
    #[serde(default)]
    cookie: String,
    #[serde(default, alias = "name")]
    account_name: String,
    #[serde(default)]
    #[allow(dead_code)]
    force: bool,
}

async fn p115_account_info_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<AccountInfoReq>,
) -> Response {
    p115_account_info_inner(state, q).await
}

async fn p115_account_info_post(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Bytes,
) -> Response {
    let req: AccountInfoReq = if body.is_empty() {
        AccountInfoReq::default()
    } else {
        match serde_json::from_slice(&body) {
            Ok(v) => v,
            Err(e) => {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    format!("invalid account info request: {e}"),
                );
            }
        }
    };
    p115_account_info_inner(state, req).await
}

async fn p115_account_info_inner(state: AppState, req: AccountInfoReq) -> Response {
    let proxy = {
        let p = state.config.read().system.proxy.trim().to_owned();
        (!p.is_empty()).then_some(p)
    };
    let raw_cookie = req.cookie.trim();
    let is_raw_unmasked = !raw_cookie.is_empty() && !raw_cookie.contains("***");
    let acct_name = req.account_name.trim();

    // 1. Direct raw cookie query (used when testing/inspecting a newly scanned or saved cookie).
    //    If it matches an active pooled driver for the same account, reuse the paced driver so
    //    rate-limiting & daily budget accounting remain authoritative (2 minimal calls).
    if is_raw_unmasked {
        let matched_pool_driver = if !acct_name.is_empty() {
            let cfg = state.config.read();
            find_configured_cookie_by_name(&cfg.cookies, acct_name).and_then(|(label, stored)| {
                if stored.trim() == raw_cookie {
                    state.pool115.driver_by_name(&label)
                } else {
                    None
                }
            })
        } else {
            None
        };

        let (label, info) = if let Some(driver) = matched_pool_driver {
            match driver.get_account_info().await {
                Ok(info) => (driver.account_name().to_owned(), info),
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        } else {
            let client = match Pan115Client::from_cookie(raw_cookie, proxy.as_deref()) {
                Ok(c) => c,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            match client.get_account_info().await {
                Ok(info) => {
                    let lbl = if !acct_name.is_empty() {
                        acct_name.to_owned()
                    } else {
                        info.user_name.clone()
                    };
                    (lbl, info)
                }
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        };

        sync_account_vip_expire(&state, &label, acct_name, &info);
        return Json(build_account_info_json(&label, &info)).into_response();
    }

    // 2. Named account lookup in Pool115 or configured cookies (handles masked cookies cleanly)
    if !acct_name.is_empty() {
        if let Some(driver) = state.pool115.driver_by_name(acct_name) {
            let info = match driver.get_account_info().await {
                Ok(i) => i,
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            };
            sync_account_vip_expire(&state, driver.account_name(), acct_name, &info);
            return Json(build_account_info_json(driver.account_name(), &info)).into_response();
        }
        // Fallback: check configured main/guest cookies matching `account_name` or index label
        let found_cookie = {
            let cfg = state.config.read();
            find_configured_cookie_by_name(&cfg.cookies, acct_name)
        };
        if let Some((label, cookie)) = found_cookie {
            let client = match Pan115Client::from_cookie(&cookie, proxy.as_deref()) {
                Ok(c) => c,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            let info = match client.get_account_info().await {
                Ok(i) => i,
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            };
            sync_account_vip_expire(&state, &label, acct_name, &info);
            return Json(build_account_info_json(&label, &info)).into_response();
        }
    }

    // 3. Fallback to primary 115 driver
    let driver = match state.primary_115_or_err() {
        Ok(d) => d,
        Err(e) => return api_err(StatusCode::NOT_FOUND, e.to_string()),
    };
    let info = match driver.get_account_info().await {
        Ok(i) => i,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    };
    sync_account_vip_expire(&state, driver.account_name(), acct_name, &info);
    Json(build_account_info_json(driver.account_name(), &info)).into_response()
}

fn sync_account_vip_expire(state: &AppState, label: &str, requested_name: &str, info: &AccountInfo) {
    let vip_exp = info.effective_vip_expire_at();
    if !label.trim().is_empty() {
        let _ = state.pool115.update_account_vip_expire(label, vip_exp);
    }
    if !requested_name.trim().is_empty() && requested_name.trim() != label.trim() {
        let _ = state
            .pool115
            .update_account_vip_expire(requested_name.trim(), vip_exp);
    }
}

fn find_configured_cookie_by_name(
    cookies: &hexgate_core::CookiesConfig,
    target: &str,
) -> Option<(String, String)> {
    let want = target.trim();
    for (idx, acc) in cookies.main_cookies.iter().enumerate() {
        let label = if acc.name.trim().is_empty() {
            format!("主账号 #{}", idx + 1)
        } else {
            acc.name.trim().to_owned()
        };
        if !acc.cookie.trim().is_empty()
            && (label.eq_ignore_ascii_case(want) || acc.name.trim().eq_ignore_ascii_case(want))
        {
            return Some((label, acc.cookie.clone()));
        }
    }
    for (idx, acc) in cookies.guest_cookies.iter().enumerate() {
        let label = if acc.name.trim().is_empty() {
            format!("客号 #{}", idx + 1)
        } else {
            acc.name.trim().to_owned()
        };
        if !acc.cookie.trim().is_empty()
            && (label.eq_ignore_ascii_case(want) || acc.name.trim().eq_ignore_ascii_case(want))
        {
            return Some((label, acc.cookie.clone()));
        }
    }
    None
}

fn build_account_info_json(account_name: &str, info: &AccountInfo) -> Value {
    json!({
        "account_name": account_name,
        "user_id": info.user_id,
        "user_name": info.user_name,
        "face": info.face,
        "avatar": info.face,
        "level_name": info.level_name,
        "is_vip": info.is_vip,
        "forever": info.forever,
        "expire": info.expire,
        "vip_expire": info.expire,
        "total_size": info.total_size,
        "used_size": info.used_size,
        "free_size": info.free_size,
        "all_total": info.total_size,
        "all_use": info.used_size,
        "all_remain": info.free_size,
        "ssoent": info.ssoent,
        "login_devices": info.login_devices,
        "space": {
            "total": info.total_size,
            "used": info.used_size,
            "remain": info.free_size,
            "total_bytes": info.total_size,
            "used_bytes": info.used_size,
            "free_bytes": info.free_size,
        },
    })
}

#[derive(Deserialize, Default)]
struct SignInReq {
    #[serde(default)]
    cookie_type: String,
    #[serde(default, alias = "account_name")]
    name: String,
}

fn extract_115_uid_key(cookie: &str) -> Option<String> {
    let raw = extract_cookie_field(cookie, "UID")?;
    if let Some(num) = parse_user_id_from_uid(&raw) {
        return Some(num.to_string());
    }
    let head = raw.split('_').next().unwrap_or(&raw).trim();
    (!head.is_empty()).then(|| head.to_owned())
}

fn extract_points_from_signin(val: &Value) -> i64 {
    val.pointer("/data/points")
        .or_else(|| val.pointer("/data/sign_points"))
        .or_else(|| val.pointer("/points"))
        .and_then(|v| {
            v.as_i64()
                .or_else(|| v.as_str().and_then(|s| s.trim().parse::<i64>().ok()))
        })
        .unwrap_or(0)
}

async fn p115_signin(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Bytes,
) -> Response {
    let req: SignInReq = if body.is_empty() {
        SignInReq::default()
    } else {
        serde_json::from_slice(&body).unwrap_or_default()
    };

    let want_type = req.cookie_type.trim().to_ascii_lowercase();
    let want_name = req.name.trim().to_owned();

    let (targets, proxy) = {
        let cfg = state.config.read();
        let proxy = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());
        let mut list: Vec<(String, String, String)> = Vec::new(); // (label, cookie, kind)
        let mut seen_uids: HashSet<String> = HashSet::new();

        let include_main = want_type.is_empty() || want_type == "all" || want_type == "main_cookies" || want_type == "main";
        let include_guest = want_type.is_empty() || want_type == "all" || want_type == "guest_cookies" || want_type == "guest";

        if include_main {
            for (idx, acc) in cfg.cookies.main_cookies.iter().enumerate() {
                if !acc.enabled || acc.cookie.trim().is_empty() {
                    continue;
                }
                let label = if acc.name.trim().is_empty() {
                    format!("主账号 #{}", idx + 1)
                } else {
                    acc.name.trim().to_owned()
                };
                if !want_name.is_empty() && !label.eq_ignore_ascii_case(&want_name) {
                    continue;
                }
                let dedup = extract_115_uid_key(&acc.cookie)
                    .unwrap_or_else(|| format!("main:{label}"));
                if seen_uids.insert(dedup) {
                    list.push((label, acc.cookie.clone(), "main".into()));
                }
            }
        }
        if include_guest {
            for (idx, acc) in cfg.cookies.guest_cookies.iter().enumerate() {
                if !acc.enabled || acc.cookie.trim().is_empty() {
                    continue;
                }
                let label = if acc.name.trim().is_empty() {
                    format!("客号 #{}", idx + 1)
                } else {
                    acc.name.trim().to_owned()
                };
                if !want_name.is_empty() && !label.eq_ignore_ascii_case(&want_name) {
                    continue;
                }
                let dedup = extract_115_uid_key(&acc.cookie)
                    .unwrap_or_else(|| format!("guest:{label}"));
                if seen_uids.insert(dedup) {
                    list.push((label, acc.cookie.clone(), "guest".into()));
                }
            }
        }
        (list, proxy)
    };

    if targets.is_empty() {
        return api_err(StatusCode::NOT_FOUND, "no enabled 115 account configured");
    }

    let mut results = Vec::with_capacity(targets.len());
    let mut total_points: i64 = 0;
    let mut success_count: usize = 0;

    for (label, cookie, role) in targets {
        let uid = extract_115_uid_key(&cookie).unwrap_or_default();
        let sign_res = if let Some(driver) = state.pool115.driver_by_name(&label) {
            driver.points_sign_in().await
        } else {
            match Pan115Client::from_cookie(&cookie, proxy.as_deref()) {
                Ok(client) => client.points_sign_in().await,
                Err(e) => Err(e),
            }
        };

        match sign_res {
            Ok(raw) => {
                let pts = extract_points_from_signin(&raw);
                let msg = raw
                    .get("message")
                    .or_else(|| raw.get("msg"))
                    .or_else(|| raw.pointer("/data/msg"))
                    .and_then(Value::as_str)
                    .filter(|s| !s.trim().is_empty())
                    .unwrap_or("签到成功")
                    .to_owned();
                total_points += pts;
                success_count += 1;
                results.push(json!({
                    "name": label,
                    "account_name": label,
                    "role": role,
                    "uid": uid,
                    "success": true,
                    "points": pts,
                    "msg": msg,
                    "raw": raw,
                }));
            }
            Err(e) => {
                results.push(json!({
                    "name": label,
                    "account_name": label,
                    "role": role,
                    "uid": uid,
                    "success": false,
                    "points": 0,
                    "msg": e.to_string(),
                    "error": e.to_string(),
                }));
            }
        }
    }

    let all_ok = success_count > 0;
    let summary_msg = if success_count == results.len() {
        format!(
            "已完成 {} 个 115 账号签到，共获得 {} 积分",
            success_count, total_points
        )
    } else {
        format!(
            "签到完成：成功 {}/{} 个账号，共获得 {} 积分",
            success_count,
            results.len(),
            total_points
        )
    };
    state.emit_system_log(
        if all_ok { "info" } else { "warn" },
        "115",
        &summary_msg,
        Some(json!({
            "action": "p115.signin",
            "success_count": success_count,
            "total_accounts": results.len(),
            "total_points": total_points,
        })),
    );

    Json(json!({
        "success": all_ok,
        "signed_in": all_ok,
        "total_points": total_points,
        "points": total_points,
        "msg": summary_msg,
        "results": results,
    }))
    .into_response()
}

const FOLDER_CACHE_TTL_SECS: i64 = 600;

#[derive(Deserialize, Default)]
struct FolderQuery {
    #[serde(default)]
    cid: String,
    #[serde(default)]
    path: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    storage: String,
    #[serde(default)]
    account_name: String,
    #[serde(default)]
    refresh: String,
}

fn parse_loose_bool(raw: &str) -> bool {
    matches!(
        raw.trim().to_ascii_lowercase().as_str(),
        "1" | "true" | "yes" | "on"
    )
}

fn driver_kind_label(kind: VfsKind) -> &'static str {
    match kind {
        VfsKind::P115 | VfsKind::P115Open => "115",
        VfsKind::WebDav => "webdav",
        VfsKind::OpenList => "openlist",
        VfsKind::Alipan => "alipan",
        VfsKind::Pan123 => "123pan",
        VfsKind::Cloud189 => "cloud189",
        VfsKind::Guangya => "guangyapan",
        VfsKind::Local => "local",
    }
}

fn resolve_non_115_folder_driver(
    state: &AppState,
    requested: &str,
) -> Option<(Arc<dyn StorageDriver>, String, String)> {
    let norm = normalize_storage_id(requested).trim();
    let cfg = state.config.read();

    if !norm.is_empty() {
        let low = norm.to_ascii_lowercase();
        if low == "115" || low == "p115" || low == "dual115" {
            return None;
        }
        if state.pool115.driver_by_name(norm).is_some() {
            return None;
        }

        // 1. Check configured non-115 storage plugin instances by id or name
        for inst in &cfg.plugins.instances {
            let ptype = inst.plugin_type.trim().to_ascii_lowercase();
            if ptype == "115" || ptype == "p115" {
                continue;
            }
            if (inst.id.eq_ignore_ascii_case(norm) || inst.name.eq_ignore_ascii_case(norm))
                && let Some(drv) = state
                    .drivers
                    .get(&inst.id)
                    .or_else(|| state.drivers.get(&inst.name))
            {
                let display = if !inst.name.trim().is_empty() {
                    inst.name.trim().to_owned()
                } else {
                    inst.id.trim().to_owned()
                };
                let dtype = if !ptype.is_empty() {
                    ptype
                } else {
                    driver_kind_label(drv.kind()).to_owned()
                };
                return Some((drv, display, dtype));
            }
        }

        // 2. Direct lookup in DriverRegistry for any non-115 driver (e.g. "local" or runtime-registered)
        if let Some(drv) = state.drivers.get(norm)
            && !matches!(drv.kind(), VfsKind::P115 | VfsKind::P115Open)
        {
            let dtype = driver_kind_label(drv.kind()).to_owned();
            return Some((drv, norm.to_owned(), dtype));
        }
        return None;
    }

    // Fallback when no 115 account is configured and caller left driver_name empty
    if state.pool115.primary_driver().is_none() {
        for inst in &cfg.plugins.instances {
            if !inst.enabled {
                continue;
            }
            let ptype = inst.plugin_type.trim().to_ascii_lowercase();
            if !matches!(
                ptype.as_str(),
                "webdav" | "openlist" | "alist" | "alipan" | "aliyun" | "123pan" | "pan123"
                    | "cloud189" | "189" | "guangyapan" | "guangya" | "local" | "localfs"
            ) {
                continue;
            }
            if let Some(drv) = state
                .drivers
                .get(&inst.id)
                .or_else(|| state.drivers.get(&inst.name))
            {
                let display = if !inst.name.trim().is_empty() {
                    inst.name.trim().to_owned()
                } else {
                    inst.id.trim().to_owned()
                };
                let dtype = driver_kind_label(drv.kind()).to_owned();
                return Some((drv, display, dtype));
            }
        }
    }
    None
}

async fn load_folder_browser_cache(
    state: &AppState,
    cache_keys: &[String],
    parent_path: &str,
) -> Option<(String, String, Vec<Value>)> {
    let now = Utc::now();
    for key in cache_keys {
        if key.trim().is_empty() {
            continue;
        }
        let dir_row: Option<(String, String, String)> = sqlx::query_as(
            "SELECT folder_id, driver_type, updated_at FROM remote_dir_cache WHERE driver_name = ? AND path = ? LIMIT 1",
        )
        .bind(key)
        .bind(parent_path)
        .fetch_optional(state.store.pool())
        .await
        .ok()
        .flatten();

        let Some((folder_id, driver_type, updated_at)) = dir_row else {
            continue;
        };
        if let Some(ts) = hexgate_db::parse_compat_timestamp(&updated_at)
            && (now - ts).num_seconds() > FOLDER_CACHE_TTL_SECS
        {
            continue;
        }

        let children: Vec<(String, String, String)> = sqlx::query_as(
            "SELECT folder_id, name, path FROM remote_folder_cache WHERE driver_name = ? AND parent_path = ? ORDER BY LOWER(name) ASC",
        )
        .bind(key)
        .bind(parent_path)
        .fetch_all(state.store.pool())
        .await
        .unwrap_or_default();

        let folders: Vec<Value> = children
            .into_iter()
            .map(|(fid, name, path)| {
                json!({
                    "id": fid,
                    "name": name,
                    "path": path,
                    "is_dir": true,
                    "parent_id": folder_id,
                })
            })
            .collect();
        return Some((folder_id, driver_type, folders));
    }
    None
}

async fn lookup_cached_folder_id(
    state: &AppState,
    cache_keys: &[String],
    path: &str,
) -> Option<String> {
    if path.is_empty() {
        return None;
    }
    let now = Utc::now();
    for key in cache_keys {
        if key.trim().is_empty() {
            continue;
        }
        if let Ok(Some((fid, updated_at))) = sqlx::query_as::<_, (String, String)>(
            "SELECT folder_id, updated_at FROM remote_dir_cache WHERE driver_name = ? AND path = ? LIMIT 1",
        )
        .bind(key)
        .bind(path)
        .fetch_optional(state.store.pool())
        .await
            && !fid.trim().is_empty()
            && hexgate_db::parse_compat_timestamp(&updated_at)
                .is_none_or(|ts| (now - ts).num_seconds() <= FOLDER_CACHE_TTL_SECS)
        {
            return Some(fid);
        }
        if let Ok(Some((fid, updated_at))) = sqlx::query_as::<_, (String, String)>(
            "SELECT folder_id, updated_at FROM remote_folder_cache WHERE driver_name = ? AND path = ? LIMIT 1",
        )
        .bind(key)
        .bind(path)
        .fetch_optional(state.store.pool())
        .await
            && !fid.trim().is_empty()
            && hexgate_db::parse_compat_timestamp(&updated_at)
                .is_none_or(|ts| (now - ts).num_seconds() <= FOLDER_CACHE_TTL_SECS)
        {
            return Some(fid);
        }
    }
    None
}

async fn save_folder_browser_cache(
    state: &AppState,
    cache_key: &str,
    driver_type: &str,
    parent_path: &str,
    folder_id: &str,
    children: &[(String, String, String)], // (id, name, path)
) {
    if cache_key.trim().is_empty() {
        return;
    }
    let now = Utc::now().to_rfc3339();
    let Ok(mut tx) = state.store.pool().begin().await else {
        return;
    };
    let _ = sqlx::query(
        r#"INSERT INTO remote_dir_cache (driver_name, driver_type, path, folder_id, updated_at)
           VALUES (?, ?, ?, ?, ?)
           ON CONFLICT(driver_name, path) DO UPDATE SET
             driver_type = excluded.driver_type,
             folder_id = excluded.folder_id,
             updated_at = excluded.updated_at"#,
    )
    .bind(cache_key)
    .bind(driver_type)
    .bind(parent_path)
    .bind(folder_id)
    .bind(&now)
    .execute(&mut *tx)
    .await;

    let _ = sqlx::query(
        "DELETE FROM remote_folder_cache WHERE driver_name = ? AND parent_path = ?",
    )
    .bind(cache_key)
    .bind(parent_path)
    .execute(&mut *tx)
    .await;

    for (fid, name, child_path) in children {
        let _ = sqlx::query(
            r#"INSERT INTO remote_folder_cache
               (driver_name, driver_type, parent_path, path, folder_id, name, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(driver_name, path) DO UPDATE SET
                 driver_type = excluded.driver_type,
                 parent_path = excluded.parent_path,
                 folder_id = excluded.folder_id,
                 name = excluded.name,
                 updated_at = excluded.updated_at"#,
        )
        .bind(cache_key)
        .bind(driver_type)
        .bind(parent_path)
        .bind(child_path)
        .bind(fid)
        .bind(name)
        .bind(&now)
        .execute(&mut *tx)
        .await;
    }
    let _ = tx.commit().await;
}

async fn p115_folders(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<FolderQuery>,
) -> Response {
    let refresh = parse_loose_bool(&q.refresh);
    let raw_requested = if !q.driver_name.trim().is_empty() {
        q.driver_name.trim()
    } else if !q.storage.trim().is_empty() {
        q.storage.trim()
    } else {
        q.account_name.trim()
    };
    let normalized_req = normalize_storage_id(raw_requested).trim().to_owned();
    let trimmed_path = q.path.trim().trim_matches('/').to_owned();
    let norm_cloud_path = if trimmed_path.is_empty() {
        "/".to_owned()
    } else {
        normalize_cloud_path(&trimmed_path)
    };

    // 1. Non-115 managed storage driver path (WebDAV / OpenList / AliPan / 123Pan / Cloud189 / GuangyaPan / Local)
    if let Some((driver, driver_label, driver_type)) =
        resolve_non_115_folder_driver(&state, &normalized_req)
    {
        let cache_key = format!("{driver_type}:{driver_label}");
        let cache_keys = vec![cache_key.clone(), driver_label.clone()];
        if !refresh
            && q.cid.trim().is_empty()
            && let Some((cached_id, cached_dtype, folders)) =
                load_folder_browser_cache(&state, &cache_keys, &trimmed_path).await
        {
            let total = folders.len();
            return Json(json!({
                "path": trimmed_path,
                "id": cached_id,
                "driver_name": driver_label,
                "driver_type": if cached_dtype.is_empty() { driver_type } else { cached_dtype },
                "folders": folders,
                "items": folders,
                "total": total,
                "cached": true,
            }))
            .into_response();
        }

        let (target_id, list_ref) = if !q.cid.trim().is_empty() {
            let cid = q.cid.trim().to_owned();
            (cid.clone(), cid)
        } else if trimmed_path.is_empty() {
            ("/".to_owned(), "/".to_owned())
        } else {
            match driver.get_dir_by_path(&norm_cloud_path).await {
                Ok(dir) => {
                    let id = if dir.id.trim().is_empty() {
                        norm_cloud_path.clone()
                    } else {
                        dir.id
                    };
                    (id.clone(), id)
                }
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, format!("目录不存在: {e}")),
            }
        };

        return match driver.list_dir(&list_ref).await {
            Ok(items) => {
                let total = items.len();
                let mut dir_items: Vec<_> = items.iter().filter(|it| it.is_dir).collect();
                dir_items.sort_by(|a, b| {
                    a.name
                        .to_ascii_lowercase()
                        .cmp(&b.name.to_ascii_lowercase())
                });
                let mut cache_rows = Vec::with_capacity(dir_items.len());
                let folders: Vec<Value> = dir_items
                    .into_iter()
                    .map(|it| {
                        let child_path = if trimmed_path.is_empty() {
                            it.name.clone()
                        } else {
                            format!("{trimmed_path}/{}", it.name)
                        };
                        cache_rows.push((it.id.clone(), it.name.clone(), child_path.clone()));
                        json!({
                            "id": it.id,
                            "name": it.name,
                            "path": child_path,
                            "is_dir": true,
                            "parent_id": it.parent_id,
                            "pick_code": it.pick_code,
                        })
                    })
                    .collect();

                save_folder_browser_cache(
                    &state,
                    &cache_key,
                    &driver_type,
                    &trimmed_path,
                    &target_id,
                    &cache_rows,
                )
                .await;

                Json(json!({
                    "path": trimmed_path,
                    "id": target_id,
                    "driver_name": driver_label,
                    "driver_type": driver_type,
                    "folders": folders,
                    "items": items,
                    "total": total,
                    "cached": false,
                }))
                .into_response()
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, format!("读取目录失败: {e}")),
        };
    }

    // 2. 115 Cookie / Pool driver with SQLite directory cache (obeys minimal-request discipline)
    let driver = match resolve_115_driver(&state, &normalized_req) {
        Ok(d) => d,
        Err(resp) => return resp,
    };

    let primary_cache_key = if !driver.quota_key().trim().is_empty() {
        driver.quota_key().trim().to_owned()
    } else {
        driver.account_name().to_owned()
    };
    let mut cache_keys = vec![primary_cache_key.clone()];
    if driver.account_name() != primary_cache_key {
        cache_keys.push(driver.account_name().to_owned());
    }

    if !refresh
        && q.cid.trim().is_empty()
        && let Some((cached_id, _cached_dtype, folders)) =
            load_folder_browser_cache(&state, &cache_keys, &trimmed_path).await
    {
        let total = folders.len();
        return Json(json!({
            "path": trimmed_path,
            "id": if cached_id.is_empty() && trimmed_path.is_empty() { "0".to_owned() } else { cached_id },
            "driver_name": driver.account_name(),
            "driver_type": "115",
            "folders": folders,
            "items": folders,
            "total": total,
            "cached": true,
        }))
        .into_response();
    }

    let target_cid = if !q.cid.trim().is_empty() {
        q.cid.trim().to_owned()
    } else if trimmed_path.is_empty() {
        "0".to_owned()
    } else if !refresh
        && let Some(cached_fid) =
            lookup_cached_folder_id(&state, &cache_keys, &trimmed_path).await
    {
        cached_fid
    } else {
        match driver.get_dir_by_path(&norm_cloud_path).await {
            Ok(dir) => dir.id,
            Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    };

    match driver.list_dir_page(&target_cid, 0, 1150).await {
        Ok((items, total)) => {
            let mut dir_items: Vec<_> = items.iter().filter(|it| it.is_dir).collect();
            dir_items.sort_by(|a, b| {
                a.name
                    .to_ascii_lowercase()
                    .cmp(&b.name.to_ascii_lowercase())
            });
            let mut cache_rows = Vec::with_capacity(dir_items.len());
            let folders: Vec<Value> = dir_items
                .into_iter()
                .map(|it| {
                    let child_path = if trimmed_path.is_empty() {
                        it.name.clone()
                    } else {
                        format!("{trimmed_path}/{}", it.name)
                    };
                    cache_rows.push((it.id.clone(), it.name.clone(), child_path.clone()));
                    json!({
                        "id": it.id,
                        "name": it.name,
                        "path": child_path,
                        "is_dir": true,
                        "parent_id": it.parent_id,
                        "pick_code": it.pick_code,
                    })
                })
                .collect();

            if q.cid.trim().is_empty() {
                save_folder_browser_cache(
                    &state,
                    &primary_cache_key,
                    "115",
                    &trimmed_path,
                    &target_cid,
                    &cache_rows,
                )
                .await;
            }

            Json(json!({
                "path": trimmed_path,
                "id": target_cid,
                "driver_name": driver.account_name(),
                "driver_type": "115",
                "folders": folders,
                "items": items,
                "total": total,
                "cached": false,
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn p115_binding_generations(
    _auth: AdminAuth,
    State(state): State<AppState>,
) -> Response {
    let high_water = state
        .store
        .get_binding_generation_high_water()
        .await
        .unwrap_or(1);
    match state.store.list_binding_generations().await {
        Ok(items) => Json(json!({
            "high_water": high_water,
            "items": items,
            "pool": state.pool115.stats(),
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// 115 Recycle Bin & Offline Downloads (Stage 2A Driver115)
// =============================================================================

fn resolve_115_driver(state: &AppState, account_name: &str) -> Result<Arc<Driver115>, Response> {
    let name = account_name.trim();
    if !name.is_empty() && name != "115" {
        if let Some(d) = state.pool115.driver_by_name(name) {
            return Ok(d);
        }
        return Err(api_err(
            StatusCode::NOT_FOUND,
            format!("115 account not found: {name}"),
        ));
    }
    state
        .primary_115_or_err()
        .map_err(|e| api_err(StatusCode::NOT_FOUND, e.to_string()))
}

#[derive(Deserialize, Default)]
struct RecycleListQuery {
    #[serde(default)]
    offset: usize,
    #[serde(default = "default_recycle_limit")]
    limit: usize,
    #[serde(default, alias = "driver_name")]
    account_name: String,
}

fn default_recycle_limit() -> usize {
    50
}

async fn p115_recycle_list(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<RecycleListQuery>,
) -> Response {
    let driver = match resolve_115_driver(&state, &q.account_name) {
        Ok(d) => d,
        Err(resp) => return resp,
    };
    let limit = q.limit.clamp(1, 200);
    match driver.rb_list(q.offset, limit).await {
        Ok(items) => Json(json!({
            "account_name": driver.account_name(),
            "offset": q.offset,
            "limit": limit,
            "count": items.len(),
            "items": items,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct RecycleCleanReq {
    #[serde(default)]
    password: String,
    #[serde(default, alias = "ids", alias = "file_ids")]
    rids: Vec<String>,
    #[serde(default, alias = "driver_name")]
    account_name: String,
}

async fn p115_recycle_clean(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RecycleCleanReq>,
) -> Response {
    let driver = match resolve_115_driver(&state, &req.account_name) {
        Ok(d) => d,
        Err(resp) => return resp,
    };
    match driver.rb_clean(req.password.trim(), &req.rids).await {
        Ok(()) => {
            state.emit_system_log(
                "info",
                "115",
                format!("已清理 115 回收站（{}）", driver.account_name()),
                Some(json!({
                    "action": "p115.recycle.clean",
                    "account": driver.account_name(),
                    "count": req.rids.len(),
                })),
            );
            Json(json!({
                "ok": true,
                "cleaned": true,
                "account_name": driver.account_name(),
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct RecycleRevertReq {
    #[serde(default, alias = "ids", alias = "file_ids")]
    rids: Vec<String>,
    #[serde(default, alias = "driver_name")]
    account_name: String,
}

async fn p115_recycle_revert(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RecycleRevertReq>,
) -> Response {
    let clean_rids: Vec<String> = req
        .rids
        .into_iter()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .collect();
    if clean_rids.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "rids is required");
    }
    let driver = match resolve_115_driver(&state, &req.account_name) {
        Ok(d) => d,
        Err(resp) => return resp,
    };
    match driver.rb_revert(&clean_rids).await {
        Ok(()) => {
            state.emit_system_log(
                "info",
                "115",
                format!(
                    "已从 115 回收站还原 {} 项（{}）",
                    clean_rids.len(),
                    driver.account_name()
                ),
                Some(json!({
                    "action": "p115.recycle.revert",
                    "account": driver.account_name(),
                    "count": clean_rids.len(),
                })),
            );
            Json(json!({
                "ok": true,
                "reverted": clean_rids.len(),
                "account_name": driver.account_name(),
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct OfflineListQuery {
    #[serde(default = "default_page_one")]
    page: u64,
    #[serde(default, alias = "driver_name")]
    account_name: String,
}

fn default_page_one() -> u64 {
    1
}

async fn p115_offline_list(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<OfflineListQuery>,
) -> Response {
    let driver = match resolve_115_driver(&state, &q.account_name) {
        Ok(d) => d,
        Err(resp) => return resp,
    };
    match driver.offline_list(q.page.max(1)).await {
        Ok(resp) => Json(json!({
            "account_name": driver.account_name(),
            "page": resp.page,
            "page_count": resp.page_count,
            "count": resp.count,
            "quota_total": resp.quota_total,
            "quota_remain": resp.quota_remain,
            "tasks": resp.tasks,
            "items": resp.tasks,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct OfflineAddReq {
    #[serde(default)]
    url: String,
    #[serde(default)]
    urls: Vec<String>,
    #[serde(default, alias = "wp_path_id", alias = "target_dir_id")]
    save_dir_id: String,
    #[serde(default, alias = "target_dir")]
    save_path: String,
    #[serde(default, alias = "driver_name")]
    account_name: String,
}

async fn p115_offline_add(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<OfflineAddReq>,
) -> Response {
    let mut urls: Vec<String> = req
        .urls
        .into_iter()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .collect();
    if !req.url.trim().is_empty() {
        urls.push(req.url.trim().to_owned());
    }
    if urls.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "url or urls is required");
    }

    let driver = match resolve_115_driver(&state, &req.account_name) {
        Ok(d) => d,
        Err(resp) => return resp,
    };

    let target_dir_id = if !req.save_dir_id.trim().is_empty() {
        req.save_dir_id.trim().to_owned()
    } else if !req.save_path.trim().is_empty() {
        match driver.ensure_dir_path(&req.save_path).await {
            Ok(id) => id,
            Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    } else {
        "0".to_owned()
    };

    if urls.len() == 1 {
        match driver.add_offline_download(&urls[0], &target_dir_id).await {
            Ok(hash) => {
                state.emit_system_log(
                    "info",
                    "115",
                    format!("已添加 115 离线下载任务（{}）", driver.account_name()),
                    Some(json!({
                        "action": "p115.offline.add",
                        "account": driver.account_name(),
                        "info_hash": hash,
                    })),
                );
                Json(json!({
                    "ok": true,
                    "info_hash": hash,
                    "hashes": [hash],
                    "account_name": driver.account_name(),
                }))
                .into_response()
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    } else {
        match driver.add_offline_downloads(&urls, &target_dir_id).await {
            Ok(hashes) => {
                state.emit_system_log(
                    "info",
                    "115",
                    format!(
                        "已批量添加 {} 条 115 离线下载任务（{}）",
                        hashes.len(),
                        driver.account_name()
                    ),
                    Some(json!({
                        "action": "p115.offline.add_batch",
                        "account": driver.account_name(),
                        "count": hashes.len(),
                    })),
                );
                Json(json!({
                    "ok": true,
                    "count": hashes.len(),
                    "hashes": hashes,
                    "account_name": driver.account_name(),
                }))
                .into_response()
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    }
}

#[derive(Deserialize, Default)]
struct OfflineDeleteReq {
    #[serde(default, alias = "info_hashes", alias = "hash")]
    hashes: Vec<String>,
    #[serde(default)]
    info_hash: String,
    #[serde(default)]
    delete_files: bool,
    #[serde(default, alias = "driver_name")]
    account_name: String,
}

async fn p115_offline_delete(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<OfflineDeleteReq>,
) -> Response {
    let mut hashes: Vec<String> = req
        .hashes
        .into_iter()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .collect();
    if !req.info_hash.trim().is_empty() {
        hashes.push(req.info_hash.trim().to_owned());
    }
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "hashes is required");
    }
    let driver = match resolve_115_driver(&state, &req.account_name) {
        Ok(d) => d,
        Err(resp) => return resp,
    };
    match driver.offline_delete(&hashes, req.delete_files).await {
        Ok(()) => Json(json!({
            "ok": true,
            "deleted": hashes.len(),
            "delete_files": req.delete_files,
            "account_name": driver.account_name(),
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct OfflineClearReq {
    #[serde(default, alias = "clear_flag")]
    flag: i64,
    #[serde(default, alias = "driver_name")]
    account_name: String,
}

async fn p115_offline_clear(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Bytes,
) -> Response {
    let req: OfflineClearReq = if body.is_empty() {
        OfflineClearReq::default()
    } else {
        serde_json::from_slice(&body).unwrap_or_default()
    };
    let driver = match resolve_115_driver(&state, &req.account_name) {
        Ok(d) => d,
        Err(resp) => return resp,
    };
    match driver.offline_clear(req.flag).await {
        Ok(()) => Json(json!({
            "ok": true,
            "cleared": true,
            "flag": req.flag,
            "account_name": driver.account_name(),
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

// =============================================================================
// 115 Open Platform OAuth & QR
// =============================================================================

#[derive(Deserialize, Default)]
struct OpenQrQuery {
    #[serde(default)]
    client_id: String,
}

async fn open115_qr_token(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<OpenQrQuery>,
) -> Response {
    let client_id = if q.client_id.trim().is_empty() {
        state.config.read().open_platform.client_id.clone()
    } else {
        q.client_id.trim().to_owned()
    };
    let client = state.open_anon_client().with_client_id(&client_id);
    match client.auth_device_code().await {
        Ok(dev) => Json(json!({ "state": true, "device": dev, "data": dev })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct OpenQrStatusReq {
    uid: String,
    time: i64,
    sign: String,
}

async fn open115_qr_status(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<OpenQrStatusReq>,
) -> Response {
    let client = state.open_anon_client();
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

async fn open115_qr_result(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<OpenQrResultReq>,
) -> Response {
    let client = state.open_anon_client();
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

#[derive(Deserialize, Default)]
struct AuthorizeUrlQuery {
    #[serde(default)]
    client_id: String,
    #[serde(default)]
    client_secret: String,
    #[serde(default)]
    redirect_uri: String,
    #[serde(default)]
    state: String,
}

async fn open115_authorize_url(
    _auth: AdminAuth,
    State(app_state): State<AppState>,
    Query(q): Query<AuthorizeUrlQuery>,
) -> Response {
    let (cfg_cid, cfg_secret, cfg_redirect) = {
        let cfg = app_state.config.read();
        (
            cfg.open_platform.client_id.clone(),
            cfg.open_platform.client_secret.clone(),
            cfg.open_platform.redirect_uri.clone(),
        )
    };
    let client_id = if q.client_id.trim().is_empty() {
        cfg_cid
    } else {
        q.client_id.trim().to_owned()
    };
    let client_secret = if q.client_secret.trim().is_empty() {
        cfg_secret
    } else {
        q.client_secret.trim().to_owned()
    };
    let redirect_uri = if q.redirect_uri.trim().is_empty() {
        cfg_redirect
    } else {
        q.redirect_uri.trim().to_owned()
    };
    if client_id.trim().is_empty() || redirect_uri.trim().is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "client_id and redirect_uri are required",
        );
    }

    let oauth_state = if q.state.trim().is_empty() {
        Uuid::now_v7().simple().to_string()
    } else {
        q.state.trim().to_owned()
    };

    // Prune expired OAuth state tokens and store the new state for 10 minutes.
    let now = Instant::now();
    let map = oauth_states();
    map.retain(|_, v| now < v.expires_at);
    map.insert(
        oauth_state.clone(),
        PendingOpenOAuthState {
            client_id: client_id.clone(),
            client_secret,
            redirect_uri: redirect_uri.clone(),
            expires_at: now + Duration::from_secs(600),
        },
    );

    let client = app_state.open_anon_client().with_client_id(&client_id);
    let url = client.authorize_url(&redirect_uri, &oauth_state);
    Json(json!({
        "state": true,
        "url": url,
        "authorize_url": url,
        "redirect_uri": redirect_uri,
        "oauth_state": oauth_state,
    }))
    .into_response()
}

#[derive(Deserialize, Default)]
struct OpenCallbackQuery {
    #[serde(default)]
    code: String,
    #[serde(default)]
    state: String,
    #[serde(default)]
    error: String,
}

fn escape_html(raw: &str) -> String {
    raw.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&quot;")
        .replace('\'', "&#39;")
}

async fn open115_oauth_callback(
    State(app_state): State<AppState>,
    Query(q): Query<OpenCallbackQuery>,
) -> Response {
    if !q.error.trim().is_empty() {
        let msg = escape_html(q.error.trim());
        return (
            StatusCode::BAD_REQUEST,
            Html(format!(
                "<!doctype html><html><meta charset='utf-8'><body><h3>115 开放平台授权失败</h3><p>{msg}</p></body></html>"
            )),
        )
            .into_response();
    }
    let code = q.code.trim();
    if code.is_empty() {
        return (
            StatusCode::BAD_REQUEST,
            Html("<!doctype html><html><meta charset='utf-8'><body><h3>缺少授权码 code</h3></body></html>"),
        )
            .into_response();
    }

    let pending = if !q.state.trim().is_empty() {
        oauth_states()
            .remove(q.state.trim())
            .map(|(_, v)| v)
            .filter(|v| Instant::now() < v.expires_at)
    } else {
        None
    };

    let (client_id, client_secret, redirect_uri, proxy) = {
        let cfg = app_state.config.read();
        let proxy = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());
        if let Some(p) = pending {
            (p.client_id, p.client_secret, p.redirect_uri, proxy)
        } else {
            (
                cfg.open_platform.client_id.clone(),
                cfg.open_platform.client_secret.clone(),
                cfg.open_platform.redirect_uri.clone(),
                proxy,
            )
        }
    };

    if client_id.trim().is_empty() || client_secret.trim().is_empty() {
        return (
            StatusCode::BAD_REQUEST,
            Html("<!doctype html><html><meta charset='utf-8'><body><h3>未配置 115 开放平台 client_id / client_secret</h3></body></html>"),
        )
            .into_response();
    }

    let mut builder = reqwest::Client::builder().timeout(Duration::from_secs(15));
    if let Some(ref p) = proxy
        && let Ok(px) = reqwest::Proxy::all(p)
    {
        builder = builder.proxy(px);
    }
    let http = builder.build().unwrap_or_default();

    let mut form = HashMap::new();
    form.insert("client_id", client_id.as_str());
    form.insert("client_secret", client_secret.as_str());
    form.insert("code", code);
    form.insert("grant_type", "authorization_code");
    if !redirect_uri.trim().is_empty() {
        form.insert("redirect_uri", redirect_uri.as_str());
    }

    let resp = match http
        .post("https://passportapi.115.com/open/authCodeToToken")
        .form(&form)
        .send()
        .await
    {
        Ok(r) => r,
        Err(e) => {
            let msg = escape_html(&e.to_string());
            return (
                StatusCode::BAD_GATEWAY,
                Html(format!(
                    "<!doctype html><html><meta charset='utf-8'><body><h3>115 Token 换取失败</h3><p>{msg}</p></body></html>"
                )),
            )
                .into_response();
        }
    };
    let val: Value = resp.json().await.unwrap_or(Value::Null);
    let access_token = val
        .pointer("/data/access_token")
        .or_else(|| val.get("access_token"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_owned();
    let refresh_token = val
        .pointer("/data/refresh_token")
        .or_else(|| val.get("refresh_token"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_owned();
    let expires_in = val
        .pointer("/data/expires_in")
        .or_else(|| val.get("expires_in"))
        .and_then(Value::as_i64)
        .unwrap_or(0);

    if access_token.is_empty() {
        let err_msg = escape_html(
            val.get("error_description")
                .or_else(|| val.get("message"))
                .and_then(Value::as_str)
                .unwrap_or("115 开放平台未返回 access_token"),
        );
        return (
            StatusCode::BAD_GATEWAY,
            Html(format!(
                "<!doctype html><html><meta charset='utf-8'><body><h3>115 授权换取令牌失败</h3><p>{err_msg}</p></body></html>"
            )),
        )
            .into_response();
    }

    app_state.emit_system_log(
        "info",
        "115",
        "115 开放平台 OAuth 授权回调成功",
        Some(json!({ "action": "p115.open.callback", "expires_in": expires_in })),
    );

    let payload_json = serde_json::to_string(&json!({
        "type": "hexgate_115_open_oauth",
        "access_token": access_token,
        "refresh_token": refresh_token,
        "expires_in": expires_in,
    }))
    .unwrap_or_else(|_| "{}".into());

    let html = format!(
        "<!doctype html><html><meta charset='utf-8'><title>115 授权成功</title><body style='font-family:system-ui;padding:24px'>\
         <h3>115 开放平台授权成功</h3>\
         <p>令牌已回传至管理界面，此窗口可关闭。</p>\
         <script>try{{if(window.opener){{window.opener.postMessage({payload_json}, window.location.origin);}}}}catch(e){{}}</script>\
         </body></html>"
    );
    Html(html).into_response()
}

fn is_storage_plugin_instance(inst: &hexgate_core::config::PluginInstanceConfig) -> bool {
    let cat = inst.category.trim().to_ascii_lowercase();
    if cat == "storage" {
        return true;
    }
    if !cat.is_empty() && cat != "other" {
        return false;
    }
    matches!(
        inst.plugin_type.trim().to_ascii_lowercase().as_str(),
        "webdav"
            | "openlist"
            | "alist"
            | "alipan"
            | "aliyun"
            | "123pan"
            | "pan123"
            | "cloud189"
            | "189"
            | "guangyapan"
            | "guangya"
            | "local"
            | "localfs"
    )
}

fn normalize_storage_account_type(raw: &str) -> String {
    match raw.trim().to_ascii_lowercase().as_str() {
        "alist" | "openlist" => "openlist".into(),
        "aliyun" | "alipan" => "alipan".into(),
        "pan123" | "123pan" => "123pan".into(),
        "189" | "cloud189" => "cloud189".into(),
        "guangya" | "guangyapan" => "guangyapan".into(),
        "localfs" | "local" => "local".into(),
        "" => "storage".into(),
        other => other.to_owned(),
    }
}

async fn list_accounts(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let cfg = state.config.read();
    let mut accounts: Vec<Value> = Vec::new();
    let mut seen_keys: HashSet<String> = HashSet::new();

    for (idx, a) in cfg.cookies.main_cookies.iter().enumerate() {
        if a.cookie.trim().is_empty() {
            continue;
        }
        let name = if a.name.trim().is_empty() {
            format!("主账号 #{}", idx + 1)
        } else {
            a.name.trim().to_owned()
        };
        seen_keys.insert(name.to_ascii_lowercase());
        accounts.push(json!({
            "id": name,
            "name": name,
            "enabled": a.enabled,
            "type": "cookie",
            "role": "main",
            "quota_key": a.quota_key(),
            "daily_budget": a.daily_budget,
        }));
    }

    for (idx, a) in cfg.cookies.guest_cookies.iter().enumerate() {
        if a.cookie.trim().is_empty() {
            continue;
        }
        let name = if a.name.trim().is_empty() {
            format!("客号 #{}", idx + 1)
        } else {
            a.name.trim().to_owned()
        };
        seen_keys.insert(name.to_ascii_lowercase());
        accounts.push(json!({
            "id": name,
            "name": name,
            "enabled": a.enabled,
            "type": "cookie",
            "role": "guest",
            "quota_key": a.quota_key(),
            "daily_budget": a.daily_budget,
        }));
    }

    for inst in &cfg.plugins.instances {
        let raw_type = inst.plugin_type.trim().to_ascii_lowercase();
        if raw_type == "115" || raw_type == "p115" || !is_storage_plugin_instance(inst) {
            continue;
        }
        let name = if !inst.name.trim().is_empty() {
            inst.name.trim().to_owned()
        } else {
            inst.id.trim().to_owned()
        };
        if name.is_empty() {
            continue;
        }
        let id = if !inst.id.trim().is_empty() {
            inst.id.trim().to_owned()
        } else {
            name.clone()
        };
        seen_keys.insert(id.to_ascii_lowercase());
        seen_keys.insert(name.to_ascii_lowercase());
        accounts.push(json!({
            "id": id,
            "name": name,
            "enabled": inst.enabled,
            "type": normalize_storage_account_type(&inst.plugin_type),
            "role": "storage",
        }));
    }

    for drv in state.drivers.list() {
        let dname = drv.name.trim();
        if dname.is_empty()
            || dname.eq_ignore_ascii_case("115")
            || seen_keys.contains(&dname.to_ascii_lowercase())
        {
            continue;
        }
        if matches!(drv.kind, VfsKind::P115 | VfsKind::P115Open) {
            continue;
        }
        seen_keys.insert(dname.to_ascii_lowercase());
        accounts.push(json!({
            "id": dname,
            "name": dname,
            "enabled": true,
            "type": driver_kind_label(drv.kind),
            "role": "storage",
        }));
    }

    Json(json!({
        "accounts": accounts,
        "main_cookies": cfg.cookies.main_cookies.iter().map(|a| json!({
            "name": a.name,
            "enabled": a.enabled,
            "quota_key": a.quota_key(),
            "daily_budget": a.daily_budget,
        })).collect::<Vec<_>>(),
        "guest_cookies": cfg.cookies.guest_cookies.iter().map(|a| json!({
            "name": a.name,
            "enabled": a.enabled,
            "quota_key": a.quota_key(),
            "daily_budget": a.daily_budget,
        })).collect::<Vec<_>>(),
        "open_accounts": cfg.open_platform.accounts.iter().map(|a| json!({
            "name": a.name,
            "enabled": a.enabled,
            "has_token": !a.access_token.trim().is_empty() || !a.refresh_token.trim().is_empty(),
        })).collect::<Vec<_>>(),
        "pool": state.pool115.stats(),
    }))
}

// =============================================================================
// Direct Link Cache (List + Precision Single-Key Delete vs Clear-All)
// =============================================================================

#[derive(Deserialize, Default)]
struct DirectCacheListQuery {
    #[serde(default)]
    q: String,
}

#[derive(Deserialize, Default)]
struct DirectCacheDeleteQuery {
    #[serde(default)]
    key: String,
}

async fn enrich_direct_cache_pickcode_labels(
    state: &AppState,
    pick_codes: &[String],
) -> (HashMap<String, String>, HashMap<String, String>) {
    let mut display_by_pc = HashMap::new();
    let mut file_by_pc = HashMap::new();
    if pick_codes.is_empty() {
        return (display_by_pc, file_by_pc);
    }

    for pc in pick_codes {
        let clean = pc.trim();
        if clean.is_empty() {
            continue;
        }
        // 1. Read-only lookup in organizer_records for scraped media title & filename
        if let Ok(Some((title, year, season, episode, target_name, orig_name))) =
            sqlx::query_as::<_, (String, i64, i64, i64, String, String)>(
                "SELECT tmdb_title, tmdb_year, season, episode, target_name, original_name \
                 FROM organizer_records WHERE pick_code = ? ORDER BY updated_at DESC LIMIT 1",
            )
            .bind(clean)
            .fetch_optional(state.store.pool())
            .await
        {
            let t = title.trim();
            if !t.is_empty() {
                let dn = if season > 0 && episode > 0 {
                    format!("{t} S{season:02}E{episode:02}")
                } else if episode > 0 {
                    format!("{t} E{episode:02}")
                } else if season > 0 {
                    format!("{t} S{season:02}")
                } else if year > 0 && !t.contains(&year.to_string()) {
                    format!("{t} ({year})")
                } else {
                    t.to_owned()
                };
                display_by_pc.insert(clean.to_owned(), dn);
            }
            let fn_val = if !target_name.trim().is_empty() {
                target_name.trim().to_owned()
            } else {
                orig_name.trim().to_owned()
            };
            if !fn_val.is_empty() {
                file_by_pc.insert(clean.to_owned(), fn_val);
            }
        }

        // 2. Fallback read-only filename lookup across remote_file_cache -> path_pickcode
        if !file_by_pc.contains_key(clean)
            && let Ok(Some((name, path))) = sqlx::query_as::<_, (String, String)>(
                "SELECT name, path FROM remote_file_cache WHERE pick_code = ? ORDER BY updated_at DESC LIMIT 1",
            )
            .bind(clean)
            .fetch_optional(state.store.pool())
            .await
        {
            let base = if !name.trim().is_empty() {
                name.trim().to_owned()
            } else {
                path.rsplit('/').next().unwrap_or("").trim().to_owned()
            };
            if !base.is_empty() {
                file_by_pc.insert(clean.to_owned(), base);
            }
        }
        if !file_by_pc.contains_key(clean)
            && let Ok(Some((path,))) = sqlx::query_as::<_, (String,)>(
                "SELECT path FROM path_pickcode WHERE pick_code = ? ORDER BY updated_at DESC LIMIT 1",
            )
            .bind(clean)
            .fetch_optional(state.store.pool())
            .await
        {
            let base = path.rsplit('/').next().unwrap_or("").trim().to_owned();
            if !base.is_empty() {
                file_by_pc.insert(clean.to_owned(), base);
            }
        }
    }
    (display_by_pc, file_by_pc)
}

async fn direct_cache_list(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DirectCacheListQuery>,
) -> Json<Value> {
    let (cache_ttl, playback_preheat, detail_preheat_enabled, detail_preheat_delay_ms) = {
        let cfg = state.config.read();
        (
            cfg.cookies.cache_ttl,
            cfg.emby.playback_preheat_enabled,
            cfg.emby.detail_preheat_enabled,
            cfg.emby.effective_detail_preheat_debounce_ms(),
        )
    };

    // Read strictly LIVE direct URL cache entries from Pool115 (NEVER dump historical path_pickcode rows).
    let live_entries = state.pool115.list_direct_cache_entries();
    let missing_pcs: Vec<String> = live_entries
        .iter()
        .filter(|e| !e.pick_code.trim().is_empty())
        .map(|e| e.pick_code.clone())
        .collect::<HashSet<_>>()
        .into_iter()
        .collect();
    let (display_by_pc, file_by_pc) =
        enrich_direct_cache_pickcode_labels(&state, &missing_pcs).await;

    let needle = q.q.trim().to_ascii_lowercase();
    let mut items: Vec<Value> = Vec::with_capacity(live_entries.len());

    for entry in live_entries {
        let file_name = if !entry.file_name.trim().is_empty() {
            entry.file_name.clone()
        } else {
            file_by_pc
                .get(entry.pick_code.trim())
                .cloned()
                .unwrap_or_default()
        };
        let display_name = display_by_pc
            .get(entry.pick_code.trim())
            .cloned()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| {
                if !file_name.is_empty() {
                    file_name.clone()
                } else {
                    entry.pick_code.clone()
                }
            });
        let source = if !entry.pick_code.trim().is_empty() {
            format!("pickcode:{}", entry.pick_code)
        } else {
            entry.key.clone()
        };
        let driver_name = if !entry.account_name.trim().is_empty() {
            entry.account_name.clone()
        } else {
            "115".to_owned()
        };
        let driver_type = if !entry.driver_type.trim().is_empty() {
            entry.driver_type.clone()
        } else {
            "115".to_owned()
        };

        if !needle.is_empty()
            && !entry.key.to_ascii_lowercase().contains(&needle)
            && !display_name.to_ascii_lowercase().contains(&needle)
            && !file_name.to_ascii_lowercase().contains(&needle)
            && !entry.pick_code.to_ascii_lowercase().contains(&needle)
            && !entry.account_name.to_ascii_lowercase().contains(&needle)
            && !driver_name.to_ascii_lowercase().contains(&needle)
            && !entry.cdn_host.to_ascii_lowercase().contains(&needle)
            && !entry.user_agent.to_ascii_lowercase().contains(&needle)
            && !entry.ua_hash.to_ascii_lowercase().contains(&needle)
            && !source.to_ascii_lowercase().contains(&needle)
        {
            continue;
        }

        items.push(json!({
            "key": entry.key,
            "display_name": display_name,
            "file_name": file_name,
            "source": source,
            "pick_code": entry.pick_code,
            "url": entry.url,
            "user_agent": entry.user_agent,
            "ua_hash": entry.ua_hash,
            "driver_name": driver_name,
            "driver_type": driver_type,
            "account_name": entry.account_name,
            "cdn_host": entry.cdn_host,
            "trace": entry.trace,
            "created_at": entry.created_at.to_rfc3339(),
            "expires_at": entry.expires_at.to_rfc3339(),
            "ttl_seconds": entry.ttl_seconds,
            "remaining_seconds": entry.remaining_seconds,
            "ttl_remaining_sec": entry.remaining_seconds,
            "endpoint": "hexgate-rs",
        }));
    }

    let pool_stats = state.pool115.stats();
    let count = items.len();
    Json(json!({
        "available": true,
        "reachable_endpoints": 1,
        "total_endpoints": 1,
        "count": count,
        "items": items,
        "cache_ttl": cache_ttl,
        "playback_preheat": playback_preheat,
        "detail_preheat_enabled": detail_preheat_enabled,
        "detail_preheat_delay_ms": detail_preheat_delay_ms,
        "pool": pool_stats,
    }))
}

async fn direct_cache_delete_query_or_all(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DirectCacheDeleteQuery>,
) -> Json<Value> {
    let key = q.key.trim();
    if !key.is_empty() {
        return delete_single_direct_cache_key(&state, key).await;
    }

    // Clear ONLY in-memory live direct URL caches (NEVER truncate/delete SQLite `path_pickcode`).
    let removed = state.pool115.clear_direct_cache();
    state.emby_source_cache.clear();
    state.emby_item_user_cache.clear();
    state.emit_topic_event(
        "playback",
        json!({ "action": "direct_cache_invalidated", "direct_cache_cleared": true, "removed": removed }),
    );
    Json(json!({
        "status": "ok",
        "available": true,
        "cleared": true,
        "scope": "all",
        "key": "",
        "removed": removed,
    }))
}

async fn direct_cache_delete_by_path(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(raw_key): Path<String>,
) -> Json<Value> {
    let decoded = urlencoding::decode(raw_key.trim())
        .map(|s| s.into_owned())
        .unwrap_or_else(|_| raw_key.trim().to_owned());
    delete_single_direct_cache_key(&state, &decoded).await
}

/// Precision single-key direct cache deletion: evicts ONLY the targeted in-memory direct URL entry
/// (exact key first, then pickcode fallback) and NEVER deletes from SQLite `path_pickcode`.
async fn delete_single_direct_cache_key(state: &AppState, raw_key: &str) -> Json<Value> {
    let key = raw_key.trim();
    let mut removed: usize = 0;

    if state.pool115.evict_direct_cache_key(key) {
        removed += 1;
    } else {
        removed += state.pool115.evict_direct_cache_by_pickcode(key);
    }

    // Also clear matching ephemeral in-memory Emby source resolution entries (never SQLite path_pickcode).
    if state.emby_source_cache.remove(key).is_some() {
        removed += 1;
    }
    if let Some(emby_id) = key.strip_prefix("emby:")
        && state.emby_source_cache.remove(emby_id).is_some()
    {
        removed += 1;
    }

    state.emit_topic_event(
        "playback",
        json!({ "action": "direct_cache_invalidated", "direct_cache_evicted": key, "removed": removed }),
    );
    Json(json!({
        "status": "ok",
        "available": true,
        "cleared": true,
        "scope": "single",
        "key": key,
        "removed": removed,
    }))
}

// =============================================================================
// Unified Scheduler API (`GET /api/tasks/scheduler`, `POST /api/tasks/scheduler/{id}/run`)
// =============================================================================

pub(crate) async fn list_scheduler_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
) -> Response {
    let jobs = state
        .scheduler_bridge()
        .map(|b| b.list_jobs())
        .unwrap_or_default();
    Json(json!({
        "tasks": jobs,
        "jobs": jobs,
        "data": jobs,
    }))
    .into_response()
}

pub(crate) async fn run_scheduler_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    let trimmed = id.trim();
    if trimmed.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "scheduler task id is required");
    }
    let Some(bridge) = state.scheduler_bridge() else {
        return api_err(StatusCode::SERVICE_UNAVAILABLE, "scheduler is not running");
    };
    match bridge.trigger_job(trimmed).await {
        Ok(res) => Json(json!({
            "ok": true,
            "id": trimmed,
            "result": res,
            "data": res,
        }))
        .into_response(),
        Err(HexError::NotFound(msg)) => api_err(StatusCode::NOT_FOUND, msg),
        Err(HexError::InvalidInput(msg)) => api_err(StatusCode::BAD_REQUEST, msg),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Unified Non-Blocking Async Tasks (STRM / Upload / Organize) — P0-17
// =============================================================================

fn parse_task_kind(task_type: &str) -> Option<TaskKind> {
    match task_type.trim().to_ascii_lowercase().as_str() {
        "strm" => Some(TaskKind::Strm),
        "upload" => Some(TaskKind::Upload),
        "organize" | "organizer" => Some(TaskKind::Organize),
        _ => None,
    }
}

fn task_runtime_id(kind: TaskKind, index: usize) -> String {
    format!("{}:{index}", kind.as_str())
}

async fn list_strm_tasks(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let tasks = state.config.read().strm.tasks.clone();
    let runtime = state.runtime_tasks.list(Some(TaskKind::Strm));
    Json(json!({ "tasks": tasks, "runtime": runtime }))
}

async fn list_tasks_by_type(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(task_type): Path<String>,
) -> Response {
    if task_type.trim().eq_ignore_ascii_case("scheduler") {
        let jobs = state
            .scheduler_bridge()
            .map(|b| b.list_jobs())
            .unwrap_or_default();
        return Json(json!({
            "type": "scheduler",
            "tasks": jobs,
            "jobs": jobs,
            "data": jobs,
        }))
        .into_response();
    }
    let Some(kind) = parse_task_kind(&task_type) else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        );
    };
    let runtime = state.runtime_tasks.list(Some(kind));
    let cfg = state.config.read();
    match kind {
        TaskKind::Strm => {
            Json(json!({ "type": "strm", "tasks": cfg.strm.tasks, "runtime": runtime }))
                .into_response()
        }
        TaskKind::Upload => {
            let tasks: Vec<Value> = cfg
                .upload
                .tasks
                .iter()
                .enumerate()
                .map(|(index, t)| {
                    let running = state.upload.is_task_running(index);
                    let progress = state.upload.task_progress(index);
                    let driver_name = t.effective_driver_name().to_owned();
                    let cookie_name = t
                        .extra
                        .get("cookie_name")
                        .and_then(serde_yaml_ng::Value::as_str)
                        .map(str::trim)
                        .filter(|s| !s.is_empty())
                        .map(str::to_owned)
                        .unwrap_or_else(|| driver_name.clone());
                    json!({
                        "index": index,
                        "name": t.name,
                        "enabled": t.enabled,
                        "local_path": t.local_dir,
                        "remote_path": t.remote_dir,
                        "conflict_mode": t.conflict_mode,
                        "driver_name": driver_name,
                        "cookie_name": cookie_name,
                        "watch": t.watch,
                        "rapid_upload": t.rapid_upload,
                        "generate_strm": t.generate_strm,
                        "strm_task_index": t.strm_task_index,
                        "include_exts": t.include_exts,
                        "exclude_exts": t.exclude_exts,
                        "exclude_dirs": t.exclude_dirs,
                        "delete_after_upload": t.delete_after_upload,
                        "rapid_cooldown_mode": t.effective_rapid_cooldown_mode(),
                        "rapid_cooldown_minutes": normalize_rapid_cooldown_minutes(&t.rapid_cooldown_minutes),
                        "running": running,
                        "progress": progress,
                    })
                })
                .collect();
            Json(json!({ "type": "upload", "tasks": tasks, "runtime": runtime })).into_response()
        }
        TaskKind::Organize => {
            let tasks: Vec<Value> = if cfg.organizer.tasks.is_empty() {
                vec![json!({
                    "name": "default",
                    "movie_target_dir": cfg.organizer.movie_target_dir,
                    "tv_target_dir": cfg.organizer.tv_target_dir,
                    "anime_target_dir": cfg.organizer.anime_target_dir,
                })]
            } else {
                cfg.organizer
                    .tasks
                    .iter()
                    .map(|t| serde_json::to_value(t).unwrap_or(Value::Null))
                    .collect()
            };
            Json(json!({ "type": "organizer", "tasks": tasks, "runtime": runtime })).into_response()
        }
    }
}

async fn get_task_status(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(task_type): Path<String>,
) -> Response {
    let Some(kind) = parse_task_kind(&task_type) else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        );
    };
    let snapshots = state.runtime_tasks.list(Some(kind));
    let running_snap = snapshots
        .iter()
        .find(|s| s.status == TaskStatus::Running)
        .cloned();
    let latest_snap = running_snap
        .clone()
        .or_else(|| snapshots.iter().max_by(|a, b| a.updated_at.cmp(&b.updated_at)).cloned());
    let running = running_snap.is_some();
    let task_index: i64 = running_snap
        .as_ref()
        .and_then(|s| s.task_index)
        .map(|i| i as i64)
        .unwrap_or(-1);

    let (status_str, processed, total, bytes_done, bytes_total, current_item, message, started_at, finished_at, error) =
        match &latest_snap {
            Some(s) => (
                s.status.as_str(),
                s.processed,
                s.total,
                s.bytes_done,
                s.bytes_total,
                s.current_item.clone(),
                s.message.clone(),
                s.started_at.clone(),
                s.finished_at.clone(),
                s.error.clone(),
            ),
            None => (
                "idle",
                0,
                0,
                0,
                0,
                String::new(),
                String::new(),
                None,
                None,
                None,
            ),
        };

    Json(json!({
        "type": task_type,
        "kind": kind.as_str(),
        "running": running,
        "task_index": task_index,
        "status": status_str,
        "active_count": snapshots.iter().filter(|s| s.status == TaskStatus::Running).count(),
        "processed": processed,
        "total": total,
        "bytes_done": bytes_done,
        "bytes_total": bytes_total,
        "current_item": current_item,
        "message": message,
        "started_at": started_at,
        "finished_at": finished_at,
        "error": error,
        "current": latest_snap,
        "tasks": snapshots,
    }))
    .into_response()
}

#[derive(Deserialize, Default)]
struct StrmCheckQuery {
    #[serde(default)]
    task_index: Option<usize>,
}

fn has_active_cloud_driver(state: &AppState) -> bool {
    if state.pool115.primary_driver().is_some() || state.drivers.default_115().is_some() {
        return true;
    }
    state
        .drivers
        .list()
        .iter()
        .any(|d| !d.name.eq_ignore_ascii_case("local"))
}

async fn check_strm_ready_inner(state: &AppState, task_index: Option<usize>) -> Response {
    let cfg = state.config.read().clone();
    if let Some(idx) = task_index {
        let Some(task) = cfg.strm.tasks.get(idx).cloned() else {
            return api_err(
                StatusCode::NOT_FOUND,
                format!("strm task #{idx} not found"),
            );
        };
        let storage_key = if task.storage_name.trim().is_empty() {
            "115"
        } else {
            task.storage_name.trim()
        };
        let Some(driver) = resolve_storage_driver(state, storage_key) else {
            return api_err(
                StatusCode::NOT_FOUND,
                format!("storage driver not found: {storage_key}"),
            );
        };
        return match state.strm.check_task(driver, &cfg.strm, &task).await {
            Ok(report) => Json(json!({
                "type": "strm",
                "ready": report.missing.is_empty(),
                "task_index": idx,
                "task_name": report.task_name,
                "total_remote_media": report.total_remote_media,
                "existing_strm": report.existing_strm,
                "missing": report.missing,
                "orphans": report.orphans,
            }))
            .into_response(),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        };
    }

    let has_driver = has_active_cloud_driver(state);
    let readiness = check_strm_ready(&cfg, has_driver);
    Json(json!({
        "type": "strm",
        "ready": readiness.ready,
        "missing": readiness.missing,
        "task_count": cfg.strm.tasks.len(),
        "running": state.runtime_tasks.is_kind_running(TaskKind::Strm),
    }))
    .into_response()
}

async fn check_strm_ready_endpoint(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<StrmCheckQuery>,
) -> Response {
    check_strm_ready_inner(&state, q.task_index).await
}

async fn check_task_ready(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(task_type): Path<String>,
    Query(q): Query<StrmCheckQuery>,
) -> Response {
    let Some(kind) = parse_task_kind(&task_type) else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        );
    };
    if kind == TaskKind::Strm {
        return check_strm_ready_inner(&state, q.task_index).await;
    }
    let cfg = state.config.read();
    let has_driver = has_active_cloud_driver(&state) || !state.drivers.list().is_empty();
    let task_count = match kind {
        TaskKind::Strm => cfg.strm.tasks.len(),
        TaskKind::Upload => cfg.upload.tasks.len(),
        TaskKind::Organize => cfg.organizer.tasks.len(),
    };
    let running = state.runtime_tasks.is_kind_running(kind);
    let missing: Vec<String> = if has_driver {
        Vec::new()
    } else {
        vec!["没有可用的存储驱动".to_owned()]
    };
    Json(json!({
        "type": task_type,
        "ready": has_driver,
        "missing": missing,
        "task_count": task_count,
        "running": running,
    }))
    .into_response()
}

async fn get_upload_progress(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    Json(state.upload.task_progress_map()).into_response()
}

async fn get_task_progress(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(task_type): Path<String>,
) -> Response {
    let Some(kind) = parse_task_kind(&task_type) else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        );
    };
    // Frontend `/api/tasks/upload/progress` expects `Record<number, TaskProgress>` directly.
    if kind == TaskKind::Upload {
        return Json(state.upload.task_progress_map()).into_response();
    }
    let snapshots = state.runtime_tasks.list(Some(kind));
    let running_snap = snapshots
        .iter()
        .find(|s| s.status == TaskStatus::Running)
        .cloned();
    let latest = running_snap
        .clone()
        .or_else(|| snapshots.iter().max_by(|a, b| a.updated_at.cmp(&b.updated_at)).cloned());

    let (processed, total, bytes_done, bytes_total, status, current_item, message) = match &latest {
        Some(s) => (
            s.processed,
            s.total,
            s.bytes_done,
            s.bytes_total,
            s.status.as_str(),
            s.current_item.clone(),
            s.message.clone(),
        ),
        None => (0, 0, 0, 0, "idle", String::new(), String::new()),
    };
    let percent = if total > 0 {
        ((processed as f64 / total as f64) * 100.0).clamp(0.0, 100.0)
    } else if bytes_total > 0 {
        ((bytes_done as f64 / bytes_total as f64) * 100.0).clamp(0.0, 100.0)
    } else if status == "completed" {
        100.0
    } else {
        0.0
    };

    Json(json!({
        "type": task_type,
        "running": running_snap.is_some(),
        "status": status,
        "progress": processed,
        "processed": processed,
        "total": total,
        "percent": percent,
        "bytes_done": bytes_done,
        "bytes_total": bytes_total,
        "current_item": current_item,
        "message": message,
        "tasks": snapshots,
    }))
    .into_response()
}

async fn cancel_task_by_type(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(task_type): Path<String>,
) -> Response {
    let Some(kind) = parse_task_kind(&task_type) else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        );
    };
    let mut organizer_token_cancelled: usize = 0;
    if kind == TaskKind::Organize {
        let active_indices: Vec<usize> = state
            .organizer_cancels
            .iter()
            .map(|e| *e.key())
            .collect();
        for idx in active_indices {
            if state.cancel_organizer_task(idx) {
                organizer_token_cancelled += 1;
            }
        }
    }
    let runtime_cancelled = state.runtime_tasks.cancel_kind(kind);
    let cancelled_count = organizer_token_cancelled.max(runtime_cancelled);
    let cancelled = cancelled_count > 0;
    if cancelled {
        state.emit_system_log(
            "info",
            kind.as_str(),
            format!("已请求取消 {} 个 {} 任务", cancelled_count, kind.as_str()),
            None,
        );
    }
    let message = if cancelled {
        "停止请求已发送"
    } else {
        "没有正在运行的任务"
    };
    Json(json!({
        "type": task_type,
        "cancelled": cancelled,
        "cancelled_count": cancelled_count,
        "message": message,
    }))
    .into_response()
}

async fn cancel_indexed_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((task_type, index)): Path<(String, usize)>,
) -> Response {
    let Some(kind) = parse_task_kind(&task_type) else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        );
    };
    let tid = task_runtime_id(kind, index);
    let mut cancelled = if kind == TaskKind::Organize {
        state.cancel_organizer_task(index)
    } else {
        false
    };
    cancelled |= state.runtime_tasks.cancel(&tid);
    if !cancelled {
        // Also check any running task matching kind + task_index
        for snap in state.runtime_tasks.list(Some(kind)) {
            if snap.task_index == Some(index) && snap.status == TaskStatus::Running {
                cancelled |= state.runtime_tasks.cancel(&snap.task_id);
            }
        }
    }
    let message = if cancelled {
        "停止请求已发送"
    } else {
        "任务未在运行"
    };
    Json(json!({
        "type": task_type,
        "index": index,
        "task_id": tid,
        "cancelled": cancelled,
        "message": message,
    }))
    .into_response()
}

async fn delete_indexed_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((task_type, index)): Path<(String, usize)>,
) -> Response {
    if task_type == "upload" {
        if state.upload.is_task_running(index) {
            return api_err(StatusCode::CONFLICT, "任务正在运行中，无法删除");
        }
        if state.upload.has_running_at_or_after(index) {
            return api_err(
                StatusCode::CONFLICT,
                "后续上传任务正在运行中，为避免索引错位请等待运行完成后再删除",
            );
        }
    }
    let old_cfg = state.config.read().clone();
    let mut next = old_cfg.clone();
    match task_type.as_str() {
        "strm" if index < next.strm.tasks.len() => {
            next.strm.tasks.remove(index);
        }
        "upload" if index < next.upload.tasks.len() => {
            next.upload.tasks.remove(index);
        }
        "organizer" | "organize" if index < next.organizer.tasks.len() => {
            next.organizer.tasks.remove(index);
        }
        _ => return api_err(StatusCode::NOT_FOUND, "task not found"),
    }
    match state.persist_config(None, next.clone()) {
        Ok(_) => {
            if task_type == "upload" {
                state.upload.remove_task_state(index);
            }
            state.after_config_saved(&old_cfg, &next).await;
            Json(json!({ "deleted": true, "message": format!("任务 #{index} 已删除") }))
                .into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn run_strm_task_or_type(
    auth: AdminAuth,
    state: State<AppState>,
    Path(task_type): Path<String>,
) -> Response {
    if let Ok(idx) = task_type.parse::<usize>() {
        return spawn_strm_task_inner(state.0, idx).await;
    }
    run_indexed_task(auth, state, Path((task_type, 0))).await
}

async fn run_indexed_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((task_type, index)): Path<(String, usize)>,
) -> Response {
    match task_type.trim().to_ascii_lowercase().as_str() {
        "strm" => spawn_strm_task_inner(state, index).await,
        "upload" => spawn_upload_task_inner(state, index).await,
        "organizer" | "organize" => spawn_organizer_task_inner(state, index).await,
        _ => api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported task type: {task_type}"),
        ),
    }
}

async fn spawn_strm_task_inner(state: AppState, index: usize) -> Response {
    let (task, strm_cfg, system_host, lux_cfg, emby_cfg) = {
        let cfg = state.config.read();
        let Some(task) = cfg.strm.tasks.get(index).cloned() else {
            return api_err(
                StatusCode::NOT_FOUND,
                format!("strm task #{index} not found"),
            );
        };
        (
            task,
            cfg.strm.clone(),
            cfg.system.host.clone(),
            cfg.lux.clone(),
            cfg.emby.clone(),
        )
    };

    let storage_key = if task.storage_name.trim().is_empty() {
        "115"
    } else {
        task.storage_name.trim()
    };
    let Some(driver) = resolve_storage_driver(&state, storage_key) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("storage driver not found: {storage_key}"),
        );
    };

    let task_id = task_runtime_id(TaskKind::Strm, index);
    let task_name = if task.name.trim().is_empty() {
        format!("STRM #{index}")
    } else {
        task.name.clone()
    };
    let handle = match state
        .runtime_tasks
        .start(&task_id, TaskKind::Strm, &task_name, Some(index))
    {
        Ok(h) => h,
        Err(e) => return api_err(StatusCode::CONFLICT, e.to_string()),
    };

    let bg_state = state.clone();
    let bg_task_name = task_name.clone();
    let bg_task_id = task_id.clone();
    tokio::spawn(async move {
        handle.set_current_item(&task.path, "正在扫描目录并生成 STRM...");
        let opts = StrmRunOptions {
            all_output_dirs: strm_cfg
                .tasks
                .iter()
                .map(|t| t.output_dir.clone())
                .filter(|d| !d.trim().is_empty())
                .collect(),
            cancel: Some(handle.cancel_token().subscribe()),
            system_host,
            ..Default::default()
        };
        let scope = binding_scope_for_strm_task(index);
        let bg_gen = bg_state
            .store
            .get_binding_generation(&scope)
            .await
            .ok()
            .filter(|&g| g > 0)
            .unwrap_or(1);

        match bg_state
            .strm
            .run_task_with_options(driver, &strm_cfg, &task, bg_gen, opts)
            .await
        {
            Ok(report) => {
                if handle.is_cancelled() {
                    handle.mark_cancelled(format!("STRM 任务「{bg_task_name}」已取消"));
                } else {
                    handle.set_total(report.total_remote_files, 0);
                    handle.advance(
                        report.strm_written + report.strm_unchanged,
                        0,
                        &task.output_dir,
                    );
                    if report.strm_written > 0 || report.orphans_deleted > 0 {
                        if lux_cfg.enabled {
                            let _ = bg_state.notifier.notify_lux(&lux_cfg, None).await;
                        }
                        if !emby_cfg.url.trim().is_empty() && !emby_cfg.api_key.trim().is_empty() {
                            let paths = vec![task.output_dir.clone()];
                            let _ = bg_state.notifier.notify_emby_paths(&emby_cfg, &paths).await;
                        }
                    }
                    let summary = format!(
                        "STRM 任务「{bg_task_name}」完成：新增 {}，未变 {}，清理孤儿 {}",
                        report.strm_written, report.strm_unchanged, report.orphans_deleted
                    );
                    handle.complete(&summary);
                    bg_state.emit_system_log(
                        "info",
                        "strm",
                        &summary,
                        Some(json!({
                            "task_id": bg_task_id,
                            "task_name": bg_task_name,
                            "written": report.strm_written,
                            "unchanged": report.strm_unchanged,
                            "orphans_deleted": report.orphans_deleted,
                        })),
                    );
                }
                bg_state.emit_topic_event("strm", json!({ "task_id": bg_task_id, "done": true }));
            }
            Err(e) => {
                let err_str = e.to_string();
                if handle.is_cancelled() {
                    handle.mark_cancelled(format!("STRM 任务「{bg_task_name}」已取消"));
                } else {
                    handle.fail(format!("STRM 任务失败: {err_str}"));
                }
                bg_state.emit_system_log(
                    "error",
                    "strm",
                    format!("STRM 任务「{bg_task_name}」失败: {err_str}"),
                    Some(json!({ "task_id": bg_task_id, "error": err_str })),
                );
                bg_state.emit_topic_event("strm", json!({ "task_id": bg_task_id, "error": err_str }));
            }
        }
    });

    state.emit_topic_event(
        "strm",
        json!({ "task_id": task_id, "status": "running", "index": index }),
    );
    Json(json!({
        "started": true,
        "accepted": true,
        "running": true,
        "task_id": task_id,
        "task_name": task_name,
        "index": index,
        "status": "running",
        "message": format!("STRM 任务「{task_name}」已在后台启动"),
    }))
    .into_response()
}

async fn spawn_upload_task_inner(state: AppState, index: usize) -> Response {
    let task = {
        let cfg = state.config.read();
        let Some(t) = cfg.upload.tasks.get(index).cloned() else {
            return api_err(
                StatusCode::NOT_FOUND,
                format!("upload task #{index} not found"),
            );
        };
        t
    };

    let target_driver = task.effective_driver_name().to_owned();
    let Some(driver) = resolve_storage_driver(&state, &target_driver) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!(
                "upload storage driver not found: {}",
                if target_driver.is_empty() {
                    "115"
                } else {
                    target_driver.as_str()
                }
            ),
        );
    };

    let task_id = task_runtime_id(TaskKind::Upload, index);
    let task_name = if task.name.trim().is_empty() {
        format!("Upload #{index}")
    } else {
        task.name.clone()
    };
    let handle = match state
        .runtime_tasks
        .start(&task_id, TaskKind::Upload, &task_name, Some(index))
    {
        Ok(h) => h,
        Err(e) => return api_err(StatusCode::CONFLICT, e.to_string()),
    };

    let bg_state = state.clone();
    let bg_task_name = task_name.clone();
    let bg_task_id = task_id.clone();
    tokio::spawn(async move {
        let binding_gen = bg_state
            .store
            .get_binding_generation_high_water()
            .await
            .unwrap_or(1);
        let opts = UploadRunOptions {
            task_index: Some(index),
            task_handle: Some(handle.clone()),
            ..Default::default()
        };
        match bg_state
            .upload
            .run_task_with_options(driver, &task, binding_gen, opts)
            .await
        {
            Ok(summary) => {
                let msg = format!(
                    "上传任务「{bg_task_name}」结束：秒传 {}，直传 {}，跳过 {}，失败 {}",
                    summary.uploaded_rapid,
                    summary.uploaded_oss,
                    summary.skipped_existing,
                    summary.failed
                );
                if summary.cancelled || handle.is_cancelled() {
                    handle.mark_cancelled(&msg);
                } else {
                    handle.complete(&msg);
                }
                bg_state.emit_system_log(
                    if summary.failed > 0 { "warn" } else { "info" },
                    "upload",
                    &msg,
                    Some(json!({
                        "task_id": bg_task_id,
                        "uploaded_rapid": summary.uploaded_rapid,
                        "uploaded_oss": summary.uploaded_oss,
                        "failed": summary.failed,
                    })),
                );
                bg_state.emit_topic_event(
                    "downloads",
                    json!({ "task_id": bg_task_id, "done": true }),
                );
            }
            Err(e) => {
                let err_str = e.to_string();
                if handle.is_cancelled() {
                    handle.mark_cancelled(format!("上传任务「{bg_task_name}」已取消"));
                } else {
                    handle.fail(format!("上传任务失败: {err_str}"));
                }
                bg_state.emit_system_log(
                    "error",
                    "upload",
                    format!("上传任务「{bg_task_name}」失败: {err_str}"),
                    Some(json!({ "task_id": bg_task_id, "error": err_str })),
                );
                bg_state.emit_topic_event(
                    "downloads",
                    json!({ "task_id": bg_task_id, "error": err_str }),
                );
            }
        }
    });

    state.emit_topic_event(
        "downloads",
        json!({ "task_id": task_id, "status": "running", "index": index }),
    );
    Json(json!({
        "started": true,
        "accepted": true,
        "running": true,
        "task_id": task_id,
        "task_name": task_name,
        "index": index,
        "status": "running",
        "message": format!("上传任务「{task_name}」已在后台启动"),
    }))
    .into_response()
}

struct OrganizerCancelGuard {
    state: AppState,
    index: usize,
}

impl Drop for OrganizerCancelGuard {
    fn drop(&mut self) {
        self.state.finish_organizer_cancel_token(self.index);
    }
}

fn path_is_under_root(path: &str, root: &str) -> bool {
    let norm_path = normalize_cloud_path(path);
    let norm_root = normalize_cloud_path(root);
    if norm_root == "/" {
        return true;
    }
    norm_path == norm_root || norm_path.starts_with(&format!("{norm_root}/"))
}

fn matching_strm_tasks_for_organizer(
    state: &AppState,
    strm_cfg: &hexgate_core::StrmConfig,
    task: &hexgate_core::OrganizerTaskConfig,
    strm_paths: &[String],
) -> Vec<(usize, hexgate_core::StrmTaskConfig)> {
    if let Some(idx) = task.explicit_strm_task_index() {
        return strm_cfg
            .tasks
            .get(idx)
            .filter(|t| !t.path.trim().is_empty())
            .cloned()
            .map(|t| vec![(idx, t)])
            .unwrap_or_default();
    }

    let org_drv = normalize_storage_id(&task.driver_name).trim();
    let is_115_name = |name: &str| {
        let t = normalize_storage_id(name).trim();
        t.is_empty()
            || t.eq_ignore_ascii_case("115")
            || t.eq_ignore_ascii_case("p115")
            || t.eq_ignore_ascii_case("dual115")
            || state.pool115.driver_by_name(t).is_some()
    };
    let org_is_115 = is_115_name(org_drv);

    strm_cfg
        .tasks
        .iter()
        .enumerate()
        .filter(|(_, st)| {
            if !st.enabled || st.path.trim().is_empty() {
                return false;
            }
            let st_drv = if !st.storage_name.trim().is_empty() {
                st.storage_name.trim()
            } else {
                st.storage_type.trim()
            };
            let driver_ok = if org_is_115 && is_115_name(st_drv) {
                true
            } else {
                normalize_storage_id(st_drv).eq_ignore_ascii_case(org_drv)
            };
            if !driver_ok {
                return false;
            }
            (!task.movie_dest_path.trim().is_empty()
                && path_is_under_root(&task.movie_dest_path, &st.path))
                || (!task.tv_dest_path.trim().is_empty()
                    && path_is_under_root(&task.tv_dest_path, &st.path))
                || strm_paths
                    .iter()
                    .any(|p| path_is_under_root(p, &st.path))
        })
        .map(|(i, st)| (i, st.clone()))
        .collect()
}

async fn spawn_organizer_task_inner(state: AppState, index: usize) -> Response {
    let (task, org_cfg, movie_policy, tv_policy, proxy_url, strm_cfg, system_host, emby_cfg, lux_cfg) = {
        let cfg = state.config.read();
        let Some(t) = cfg.organizer.tasks.get(index).cloned() else {
            return api_err(
                StatusCode::BAD_REQUEST,
                "use POST /api/organizer/run with an explicit source_dir or configure organizer.tasks first",
            );
        };
        let proxy = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());
        (
            t,
            cfg.organizer.clone(),
            cfg.movie.clone(),
            cfg.tv.clone(),
            proxy,
            cfg.strm.clone(),
            cfg.system.host.clone(),
            cfg.emby.clone(),
            cfg.lux.clone(),
        )
    };
    if task.source_path.trim().is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("organizer task #{index} has empty source_path"),
        );
    }

    let is_local = task.task_type.trim().eq_ignore_ascii_case("local")
        || task.driver_name.trim().eq_ignore_ascii_case("local");
    let cloud_driver = if is_local {
        None
    } else {
        let Some(d) = resolve_storage_driver(&state, &task.driver_name) else {
            return api_err(
                StatusCode::NOT_FOUND,
                format!("organizer storage driver not found: {}", task.driver_name),
            );
        };
        Some(d)
    };

    let task_id = task_runtime_id(TaskKind::Organize, index);
    let task_name = if task.name.trim().is_empty() {
        format!("Organizer #{index}")
    } else {
        task.name.clone()
    };
    let handle = match state
        .runtime_tasks
        .start(&task_id, TaskKind::Organize, &task_name, Some(index))
    {
        Ok(h) => h,
        Err(e) => return api_err(StatusCode::CONFLICT, e.to_string()),
    };
    let cancel_token = state.start_organizer_cancel_token(index);

    let bg_state = state.clone();
    let bg_task_name = task_name.clone();
    let bg_task_id = task_id.clone();
    tokio::spawn(async move {
        let _cancel_guard = OrganizerCancelGuard {
            state: bg_state.clone(),
            index,
        };
        handle.set_current_item(&task.source_path, "正在执行媒体整理...");
        let tmdb = bg_state.shared_tmdb_client().unwrap_or_else(|| {
            Arc::new(TmdbClient::with_options(
                &org_cfg.tmdb_api_key,
                &org_cfg.tmdb_language,
                &org_cfg.region,
                proxy_url.as_deref(),
            ))
        });
        let douban = bg_state.shared_douban_client();

        let res_outcome: Result<(String, bool), String> = if is_local {
            let local_org = LocalOrganizer::new(
                bg_state.store.clone(),
                bg_state.events.clone(),
                tmdb,
                douban,
            );
            let opts = LocalOrganizerOptions {
                cancel: Some(cancel_token.clone()),
                ..Default::default()
            };
            match local_org
                .run_task(index, &task, &movie_policy, &tv_policy, None, &opts)
                .await
            {
                Ok(rep) => {
                    if !task.dry_run && rep.succeeded > 0 {
                        if lux_cfg.enabled {
                            let _ = bg_state.notifier.notify_lux(&lux_cfg, None).await;
                        }
                        if !emby_cfg.url.trim().is_empty() && !emby_cfg.api_key.trim().is_empty() {
                            let local_paths: Vec<String> = rep
                                .items
                                .iter()
                                .filter(|i| i.status == "success" && !i.target_path.as_os_str().is_empty())
                                .map(|i| i.target_path.to_string_lossy().into_owned())
                                .collect();
                            if !local_paths.is_empty() {
                                let _ = bg_state
                                    .notifier
                                    .notify_emby_grouped(&emby_cfg, &local_paths, &[])
                                    .await;
                            }
                        }
                    }
                    Ok((
                        format!(
                            "本地整理「{bg_task_name}」完成：成功 {}，失败 {}，跳过 {}",
                            rep.succeeded, rep.failed, rep.skipped
                        ),
                        rep.cancelled,
                    ))
                }
                Err(e) => Err(e.to_string()),
            }
        } else {
            let driver = cloud_driver.expect("checked above");
            let engine = OrganizerEngine::new(
                bg_state.store.clone(),
                bg_state.events.clone(),
                org_cfg.clone(),
            )
            .with_policies(movie_policy.clone(), tv_policy.clone())
            .with_tmdb_client(tmdb)
            .with_douban_client(douban);
            let opts = OrganizeRunOptions {
                task_index: index as i64,
                task_config: Some(task.clone()),
                movie_policy: Some(movie_policy.clone()),
                tv_policy: Some(tv_policy.clone()),
                min_video_size_mb: task.min_video_size_mb,
                cancel: Some(cancel_token.clone()),
                ..Default::default()
            };
            match engine
                .organize_with_options(
                    driver.clone(),
                    &bg_task_name,
                    &task.source_path,
                    task.dry_run,
                    opts,
                )
                .await
            {
                Ok(rep) => {
                    // Auto-generate incremental STRM with system_host when configured
                    if task.auto_generate_strm
                        && !task.dry_run
                        && !rep.cancelled
                        && !rep.strm_paths.is_empty()
                    {
                        let matched_strm = matching_strm_tasks_for_organizer(
                            &bg_state,
                            &strm_cfg,
                            &task,
                            &rep.strm_paths,
                        );
                        let mut strm_reports = Vec::new();
                        for (strm_idx, strm_task) in matched_strm {
                            let strm_drv_key = if !strm_task.storage_name.trim().is_empty() {
                                strm_task.storage_name.trim()
                            } else {
                                task.driver_name.trim()
                            };
                            let strm_drv = resolve_storage_driver(&bg_state, strm_drv_key)
                                .unwrap_or_else(|| driver.clone());
                            let scope = binding_scope_for_strm_task(strm_idx);
                            let bg_gen = bg_state
                                .store
                                .get_binding_generation(&scope)
                                .await
                                .unwrap_or(1);
                            let strm_opts = StrmRunOptions {
                                system_host: system_host.clone(),
                                ..Default::default()
                            };
                            match bg_state
                                .strm
                                .apply_targeted_paths_with_options(
                                    strm_drv,
                                    &strm_cfg,
                                    &strm_task,
                                    &rep.strm_paths,
                                    bg_gen,
                                    strm_opts,
                                )
                                .await
                            {
                                Ok(srep) => strm_reports.push(srep),
                                Err(se) => {
                                    bg_state.emit_system_log(
                                        "error",
                                        "strm",
                                        format!(
                                            "整理任务「{bg_task_name}」联动 STRM「{}」失败: {se}",
                                            strm_task.name
                                        ),
                                        None,
                                    );
                                }
                            }
                        }
                        if !strm_reports.is_empty() {
                            crate::scheduler::notify_media_servers_if_changed(
                                &bg_state,
                                &strm_reports,
                            )
                            .await;
                            bg_state.emit_topic_event(
                                "strm",
                                json!({ "origin": "organizer_auto_strm", "task_index": index }),
                            );
                        }
                    }
                    Ok((
                        format!(
                            "云端整理「{bg_task_name}」完成：成功 {}，失败 {}，跳过 {}",
                            rep.succeeded, rep.failed, rep.skipped
                        ),
                        rep.cancelled,
                    ))
                }
                Err(e) => Err(e.to_string()),
            }
        };

        match res_outcome {
            Ok((summary, was_cancelled)) => {
                if was_cancelled || handle.is_cancelled() {
                    handle.mark_cancelled(&summary);
                } else {
                    handle.complete(&summary);
                }
                bg_state.emit_system_log("info", "organizer", &summary, None);
                bg_state.emit_topic_event(
                    "downloads",
                    json!({ "task_id": bg_task_id, "task_index": index, "done": true }),
                );
            }
            Err(err_str) => {
                handle.fail(format!("整理任务失败: {err_str}"));
                bg_state.emit_system_log(
                    "error",
                    "organizer",
                    format!("整理任务「{bg_task_name}」失败: {err_str}"),
                    None,
                );
                bg_state.emit_topic_event(
                    "downloads",
                    json!({ "task_id": bg_task_id, "task_index": index, "error": err_str }),
                );
            }
        }
    });

    Json(json!({
        "started": true,
        "accepted": true,
        "running": true,
        "task_id": task_id,
        "task_name": task_name,
        "index": index,
        "task_index": index,
        "status": "running",
        "message": format!("整理任务「{task_name}」已在后台启动"),
    }))
    .into_response()
}

fn resolve_storage_driver(state: &AppState, name: &str) -> Option<Arc<dyn StorageDriver>> {
    let trimmed = normalize_storage_id(name).trim();
    if trimmed.is_empty() || trimmed == "115" {
        return state
            .drivers
            .get("115")
            .or_else(|| state.drivers.default_115())
            .or_else(|| {
                state
                    .pool115
                    .primary_driver()
                    .map(|d| d as Arc<dyn StorageDriver>)
            });
    }
    state.drivers.get(trimmed).or_else(|| {
        state
            .pool115
            .driver_by_name(trimmed)
            .map(|d| d as Arc<dyn StorageDriver>)
    })
}

// =============================================================================
// STRM Records & Incremental Life Events
// =============================================================================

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
    let binding_gen = state
        .store
        .get_binding_generation_high_water()
        .await
        .unwrap_or(1);
    let account_key = if driver.quota_key().trim().is_empty() {
        "primary".to_owned()
    } else {
        driver.quota_key().to_owned()
    };
    match state
        .incremental
        .poll_and_sync(&account_key, binding_gen, driver, &strm_cfg, &tasks)
        .await
    {
        Ok(rep) => {
            crate::scheduler::notify_media_servers_if_changed(&state, &rep.strm_reports).await;
            state.emit_topic_event("strm", json!({ "life_events_polled": true }));
            Json(json!({
                "message": "已完成 115 变动检查",
                "report": rep,
                "polled_events": rep.polled_events,
                "new_events": rep.new_events,
                "strm_reports": rep.strm_reports,
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn life_events_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let life_cfg = state.config.read().strm.life_events.clone();
    let high_water = state
        .store
        .get_binding_generation_high_water()
        .await
        .unwrap_or(1);
    let states = state
        .store
        .list_life_event_states()
        .await
        .unwrap_or_default();
    let init_mode = life_cfg.effective_init_mode();
    let accounts: Vec<Value> = states
        .iter()
        .map(|row| {
            json!({
                "account_key": row.account_key,
                "binding_generation": row.binding_generation,
                "cursor": row.cursor,
                "init_mode": init_mode,
                "last_poll_at": row.last_poll_at,
                "last_event_at": row.last_event_at,
                "last_error": row.last_error,
                "consecutive_failures": row.consecutive_failures,
                "events_processed_total": row.events_processed_total,
                "updated_at": row.updated_at,
            })
        })
        .collect();
    let primary_cursor = states.first().cloned();
    let running = life_cfg.enabled && state.pool115.primary_driver().is_some();

    Json(json!({
        "enabled": life_cfg.enabled,
        "running": running,
        "poll_interval_seconds": life_cfg.effective_poll_interval_secs(),
        "error_backoff_seconds": life_cfg.effective_error_backoff_secs(),
        "init_mode": init_mode,
        "binding_generation_high_water": high_water,
        "accounts": accounts,
        "cursor": primary_cursor,
    }))
    .into_response()
}

#[derive(Deserialize, Default)]
struct LifeEventsResetReq {
    #[serde(default)]
    account_key: String,
}

async fn life_events_reset(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Bytes,
) -> Response {
    let req: LifeEventsResetReq = if body.is_empty() {
        LifeEventsResetReq::default()
    } else {
        serde_json::from_slice(&body).unwrap_or_default()
    };

    let target_key = req.account_key.trim();
    if !target_key.is_empty() {
        if let Err(e) = state.store.reset_life_event_state(target_key).await {
            return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
        }
    } else {
        let keys: Vec<String> = state
            .store
            .list_life_event_states()
            .await
            .unwrap_or_default()
            .into_iter()
            .map(|r| r.account_key)
            .collect();
        for k in keys {
            if let Err(e) = state.store.reset_life_event_state(&k).await {
                return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
            }
        }
        let _ = state.store.reset_life_event_state("primary").await;
    }

    state.emit_topic_event("strm", json!({ "life_events_reset": true }));
    Json(json!({
        "reset": true,
        "message": "已重置 115 变动监听起点",
    }))
    .into_response()
}

// =============================================================================
// Upload Records & Real-Driver Retry
// =============================================================================

#[derive(Deserialize, Default)]
struct UploadRecordsQueryParams {
    #[serde(default)]
    task_name: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    status: String,
    #[serde(default)]
    exclude_status: String,
    #[serde(default = "default_i64_one")]
    page: i64,
    #[serde(default = "default_upload_limit")]
    limit: i64,
}

fn default_i64_one() -> i64 {
    1
}
fn default_upload_limit() -> i64 {
    50
}

async fn list_upload_records(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<UploadRecordsQueryParams>,
) -> Response {
    let page = q.page.max(1);
    let limit = q.limit.clamp(1, 200);
    let db_q = UploadRecordQuery {
        task_name: (!q.task_name.trim().is_empty()).then(|| q.task_name.trim().to_owned()),
        driver_name: (!q.driver_name.trim().is_empty()).then(|| q.driver_name.trim().to_owned()),
        status: (!q.status.trim().is_empty()).then(|| q.status.trim().to_owned()),
        exclude_status: (!q.exclude_status.trim().is_empty())
            .then(|| q.exclude_status.trim().to_owned()),
        page: Some(page),
        limit: Some(limit),
    };
    match state.store.query_upload_records(&db_q).await {
        Ok((rows, total)) => {
            let total_pages = if total <= 0 {
                1
            } else {
                (total + limit - 1) / limit
            };
            Json(json!({
                "records": rows,
                "items": rows,
                "total": total,
                "page": page,
                "limit": limit,
                "total_pages": total_pages,
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct ClearUploadQuery {
    #[serde(default)]
    scope: String,
}

async fn clear_upload_records(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<ClearUploadQuery>,
) -> Response {
    let deleted = if q.scope.trim().eq_ignore_ascii_case("uploaded") {
        match sqlx::query("DELETE FROM upload_records WHERE status IN ('uploaded', 'completed')")
            .execute(state.store.pool())
            .await
        {
            Ok(res) => res.rows_affected(),
            Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
        }
    } else {
        match state.store.clear_upload_records().await {
            Ok(n) => n,
            Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
        }
    };
    state.emit_topic_event("downloads", json!({ "upload_records_cleared": deleted }));
    Json(json!({ "deleted": deleted })).into_response()
}

/// Retry a single upload record using its ACTUAL recorded `driver_name` (never hardcoded `"115"`).
async fn retry_upload_record(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let record = match state.store.get_upload_record(id).await {
        Ok(Some(r)) => r,
        Ok(None) => return api_err(StatusCode::NOT_FOUND, format!("upload record #{id} not found")),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let target_driver_name = if !record.driver_name.trim().is_empty() {
        record.driver_name.trim().to_owned()
    } else {
        // Fallback to the configured upload task's `account_name` if the row omitted driver_name
        state
            .config
            .read()
            .upload
            .tasks
            .iter()
            .find(|t| t.name == record.task_name)
            .map(|t| t.account_name.trim().to_owned())
            .unwrap_or_default()
    };

    let Some(driver) = resolve_storage_driver(&state, &target_driver_name) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!(
                "upload storage driver not found: {}",
                if target_driver_name.is_empty() {
                    "115"
                } else {
                    target_driver_name.as_str()
                }
            ),
        );
    };

    match state.upload.retry_record(driver, id).await {
        Ok(res) => {
            state.emit_topic_event("downloads", json!({ "upload_retried": id }));
            Json(res).into_response()
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn run_upload_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(index): Path<usize>,
) -> Response {
    spawn_upload_task_inner(state, index).await
}
