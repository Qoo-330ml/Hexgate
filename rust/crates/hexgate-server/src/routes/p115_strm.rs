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
use hexgate_core::config::{extract_cookie_field, parse_user_id_from_uid};
use hexgate_core::{normalize_cloud_path, CategoryPolicyConfig, StorageDriver};
use hexgate_db::UploadRecordQuery;
use hexgate_organizer::{LocalOrganizer, LocalOrganizerOptions, OrganizerEngine};
use hexgate_p115::sdk::UserInfo;
use hexgate_p115::{Driver115, Open115Client, Pan115Client, QRCodeSession};
use hexgate_strm::StrmRunOptions;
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
        // STRM Records & Incremental Life Events
        .route("/api/strm/records", get(list_strm_records))
        .route("/api/strm/life-events/sync", post(sync_life_events))
        .route("/api/strm/life-events/poll", post(sync_life_events))
        .route("/api/strm/life-events/status", get(life_events_status))
        .route("/api/strm/life-events/reset", post(life_events_reset))
        // Upload Queue, Records & Real-Driver Retry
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

    // 1. Direct raw cookie query (used when testing/inspecting a newly scanned or unsaved cookie)
    if is_raw_unmasked {
        let client = match Pan115Client::from_cookie(raw_cookie, proxy.as_deref()) {
            Ok(c) => c,
            Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
        let user = match client.get_user().await {
            Ok(u) => u,
            Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        };
        let space = client.space_info().await.ok();
        let label = if !req.account_name.trim().is_empty() {
            req.account_name.trim().to_owned()
        } else {
            user.user_name.clone()
        };
        return Json(build_account_info_json(&label, &user, space.as_ref())).into_response();
    }

    // 2. Named account lookup in Pool115 or configured cookies (handles masked cookies cleanly)
    let acct_name = req.account_name.trim();
    if !acct_name.is_empty() {
        if let Some(driver) = state.pool115.driver_by_name(acct_name) {
            let user = match driver.get_user_info_cached(req.force).await {
                Ok(u) => u,
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            };
            let space = driver.space_info().await.ok();
            return Json(build_account_info_json(
                driver.account_name(),
                &user,
                space.as_ref(),
            ))
            .into_response();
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
            let user = match client.get_user().await {
                Ok(u) => u,
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            };
            let space = client.space_info().await.ok();
            return Json(build_account_info_json(&label, &user, space.as_ref())).into_response();
        }
    }

    // 3. Fallback to primary 115 driver
    let driver = match state.primary_115_or_err() {
        Ok(d) => d,
        Err(e) => return api_err(StatusCode::NOT_FOUND, e.to_string()),
    };
    let user = match driver.get_user_info_cached(req.force).await {
        Ok(u) => u,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    };
    let space = driver.space_info().await.ok();
    Json(build_account_info_json(
        driver.account_name(),
        &user,
        space.as_ref(),
    ))
    .into_response()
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

fn build_account_info_json(
    account_name: &str,
    user: &UserInfo,
    space: Option<&hexgate_core::SpaceInfo>,
) -> Value {
    let (all_total, all_use, all_remain) = match space {
        Some(sp) => (sp.total_bytes, sp.used_bytes, sp.free_bytes),
        None => (0, 0, 0),
    };
    json!({
        "account_name": account_name,
        "user_id": user.user_id,
        "user_name": user.user_name,
        "is_vip": user.is_vip,
        "vip_expire": user.vip_expire,
        "face": user.face,
        "avatar": user.face,
        "all_total": all_total,
        "all_use": all_use,
        "all_remain": all_remain,
        "space": {
            "total": all_total,
            "used": all_use,
            "remain": all_remain,
            "total_bytes": all_total,
            "used_bytes": all_use,
            "free_bytes": all_remain,
        },
    })
}

#[derive(Deserialize, Default)]
struct SignInReq {
    #[serde(default)]
    cookie_type: String,
    #[serde(default)]
    account_name: String,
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
    let want_name = req.account_name.trim().to_owned();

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
                    "account_name": label,
                    "role": role,
                    "uid": uid,
                    "success": false,
                    "points": 0,
                    "msg": e.to_string(),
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

#[derive(Deserialize, Default)]
struct FolderQuery {
    #[serde(default)]
    cid: String,
    #[serde(default)]
    path: String,
    #[serde(default, alias = "account_name", alias = "storage")]
    driver_name: String,
    #[serde(default)]
    refresh: bool,
}

async fn p115_folders(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<FolderQuery>,
) -> Response {
    let driver = match resolve_115_driver(&state, &q.driver_name) {
        Ok(d) => d,
        Err(resp) => return resp,
    };

    let (target_cid, resolved_path) = if !q.cid.trim().is_empty() {
        let p = if q.path.trim().is_empty() {
            "/".to_owned()
        } else {
            normalize_cloud_path(&q.path)
        };
        (q.cid.trim().to_owned(), p)
    } else if !q.path.trim().is_empty() && q.path.trim() != "/" {
        let norm = normalize_cloud_path(&q.path);
        match driver.get_dir_by_path(&norm).await {
            Ok(dir) => (dir.id, norm),
            Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    } else {
        ("0".to_owned(), "/".to_owned())
    };

    match driver.list_dir_page(&target_cid, 0, 1150).await {
        Ok((items, total)) => {
            let folders: Vec<Value> = items
                .iter()
                .filter(|it| it.is_dir)
                .map(|it| {
                    let item_path = if it.path.is_empty() {
                        if resolved_path == "/" {
                            format!("/{}", it.name)
                        } else {
                            format!("{}/{}", resolved_path.trim_end_matches('/'), it.name)
                        }
                    } else {
                        it.path.clone()
                    };
                    json!({
                        "id": it.id,
                        "name": it.name,
                        "path": item_path,
                        "is_dir": true,
                        "parent_id": it.parent_id,
                        "pick_code": it.pick_code,
                    })
                })
                .collect();
            Json(json!({
                "path": resolved_path,
                "id": target_cid,
                "driver_name": driver.account_name(),
                "driver_type": "115",
                "folders": folders,
                "items": items,
                "total": total,
                "cached": !q.refresh,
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

async fn list_accounts(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let cfg = state.config.read();
    Json(json!({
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

    let now_inst = Instant::now();
    let now_utc = Utc::now();
    let needle = q.q.trim().to_ascii_lowercase();
    let mut items: Vec<Value> = Vec::new();
    let mut seen_keys: HashSet<String> = HashSet::new();

    // 1. Active in-memory Emby item -> source resolution cache (`state.emby_source_cache`)
    for entry in state.emby_source_cache.iter() {
        let key = entry.key().clone();
        let (source, exp_inst) = entry.value();
        if *exp_inst <= now_inst {
            continue;
        }
        let ttl_rem = exp_inst.saturating_duration_since(now_inst).as_secs();
        let exp_utc = now_utc + chrono::Duration::seconds(ttl_rem as i64);
        let file_name = source
            .rsplit('/')
            .next()
            .filter(|s| !s.is_empty())
            .unwrap_or(source)
            .to_owned();
        let pick_code = source
            .strip_prefix("pickcode:")
            .map(str::to_owned)
            .unwrap_or_default();
        let item_key = format!("emby:{key}");
        if !needle.is_empty()
            && !item_key.to_ascii_lowercase().contains(&needle)
            && !file_name.to_ascii_lowercase().contains(&needle)
            && !source.to_ascii_lowercase().contains(&needle)
            && !pick_code.to_ascii_lowercase().contains(&needle)
        {
            continue;
        }
        seen_keys.insert(item_key.clone());
        items.push(json!({
            "key": item_key,
            "display_name": file_name,
            "file_name": file_name,
            "source": source,
            "pick_code": pick_code,
            "user_agent": "",
            "driver_name": "115",
            "driver_type": "115",
            "account_name": "",
            "cdn_host": "",
            "created_at": now_utc.to_rfc3339(),
            "expires_at": exp_utc.to_rfc3339(),
            "ttl_remaining_sec": ttl_rem,
            "endpoint": "hexgate-rs",
        }));
    }

    // 2. Recent `path_pickcode` cache entries persisted in SQLite (up to 200 latest)
    let db_rows: Vec<(String, String, String)> = sqlx::query_as(
        "SELECT path, pick_code, updated_at FROM path_pickcode ORDER BY updated_at DESC LIMIT 200",
    )
    .fetch_all(state.store.pool())
    .await
    .unwrap_or_default();
    let ttl_secs = cache_ttl.max(60) as i64;
    for (path, pick_code, updated_at) in db_rows {
        let item_key = format!("pickcode:{pick_code}");
        if seen_keys.contains(&item_key) {
            continue;
        }
        let file_name = path
            .rsplit('/')
            .next()
            .filter(|s| !s.is_empty())
            .unwrap_or(&path)
            .to_owned();
        if !needle.is_empty()
            && !item_key.to_ascii_lowercase().contains(&needle)
            && !file_name.to_ascii_lowercase().contains(&needle)
            && !path.to_ascii_lowercase().contains(&needle)
            && !pick_code.to_ascii_lowercase().contains(&needle)
        {
            continue;
        }
        let created_dt = hexgate_db::parse_compat_timestamp(&updated_at).unwrap_or(now_utc);
        let expires_dt = created_dt + chrono::Duration::seconds(ttl_secs);
        let rem = (expires_dt - now_utc).num_seconds().max(0);
        seen_keys.insert(item_key.clone());
        items.push(json!({
            "key": item_key,
            "display_name": file_name,
            "file_name": file_name,
            "source": path,
            "pick_code": pick_code,
            "user_agent": "",
            "driver_name": "115",
            "driver_type": "115",
            "account_name": "",
            "cdn_host": "",
            "created_at": created_dt.to_rfc3339(),
            "expires_at": expires_dt.to_rfc3339(),
            "ttl_remaining_sec": rem,
            "endpoint": "hexgate-rs",
        }));
    }

    let pool_stats = state.pool115.stats();
    let count = items.len().max(pool_stats.cached_urls);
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

    let removed = state.pool115.stats().cached_urls + state.emby_source_cache.len();
    state.pool115.invalidate_all();
    state.emby_source_cache.clear();
    state.emby_item_user_cache.clear();
    state.emit_topic_event("playback", json!({ "direct_cache_cleared": true }));
    Json(json!({
        "cleared": true,
        "scope": "all",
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

/// Precision single-key direct cache deletion: removes ONLY the targeted key and NEVER clears
/// the entire 115 pool cache (`invalidate_all` is strictly forbidden here).
async fn delete_single_direct_cache_key(state: &AppState, raw_key: &str) -> Json<Value> {
    let key = raw_key.trim();
    let mut removed: u64 = 0;

    if state.emby_source_cache.remove(key).is_some() {
        removed += 1;
    }
    if let Some(emby_id) = key.strip_prefix("emby:") {
        if state.emby_source_cache.remove(emby_id).is_some() {
            removed += 1;
        }
        if let Ok(n) = state.store.delete_emby_path_cache(emby_id).await {
            removed += n;
        }
    } else if let Some(pc) = key.strip_prefix("pickcode:") {
        let clean_pc = pc.trim();
        if !clean_pc.is_empty() {
            let res = sqlx::query("DELETE FROM path_pickcode WHERE pick_code = ?")
                .bind(clean_pc)
                .execute(state.store.pool())
                .await;
            if let Ok(r) = res {
                removed += r.rows_affected();
            }
            // Remove any emby_source_cache entry pointing to this pickcode
            let matching: Vec<String> = state
                .emby_source_cache
                .iter()
                .filter(|e| e.value().0 == key || e.value().0.ends_with(clean_pc))
                .map(|e| e.key().clone())
                .collect();
            for mk in matching {
                if state.emby_source_cache.remove(&mk).is_some() {
                    removed += 1;
                }
            }
        }
    } else if let Some(acct) = key.strip_prefix("account:") {
        let clean_acct = acct.trim();
        if !clean_acct.is_empty() {
            state.pool115.purge_caches_for_account(clean_acct);
            removed += 1;
        }
    } else if let Some((acct, _rest)) = key.split_once('|') {
        let clean_acct = acct.trim();
        if !clean_acct.is_empty() {
            state.pool115.purge_caches_for_account(clean_acct);
            removed += 1;
        }
    } else {
        // Generic key match across path_pickcode (by path or pick_code) and emby_path_cache
        if let Ok(r) = sqlx::query("DELETE FROM path_pickcode WHERE path = ? OR pick_code = ?")
            .bind(key)
            .bind(key)
            .execute(state.store.pool())
            .await
        {
            removed += r.rows_affected();
        }
        if let Ok(n) = state.store.delete_emby_path_cache(key).await {
            removed += n;
        }
    }

    state.emit_topic_event("playback", json!({ "direct_cache_evicted": key }));
    Json(json!({
        "cleared": true,
        "scope": "single",
        "key": key,
        "removed": removed,
    }))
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
            Json(json!({ "type": "upload", "tasks": cfg.upload.tasks, "runtime": runtime }))
                .into_response()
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

async fn check_task_ready(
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
    let cfg = state.config.read();
    let has_driver = state.drivers.default_115().is_some() || !state.drivers.list().is_empty();
    let task_count = match kind {
        TaskKind::Strm => cfg.strm.tasks.len(),
        TaskKind::Upload => cfg.upload.tasks.len(),
        TaskKind::Organize => cfg.organizer.tasks.len(),
    };
    let running = state.runtime_tasks.is_kind_running(kind);
    Json(json!({
        "type": task_type,
        "ready": has_driver,
        "task_count": task_count,
        "running": running,
    }))
    .into_response()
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
    let cancelled_count = state.runtime_tasks.cancel_kind(kind);
    if cancelled_count > 0 {
        state.emit_system_log(
            "info",
            kind.as_str(),
            format!("已请求取消 {} 个 {} 任务", cancelled_count, kind.as_str()),
            None,
        );
    }
    Json(json!({
        "type": task_type,
        "cancelled": cancelled_count > 0,
        "cancelled_count": cancelled_count,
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
    let mut cancelled = state.runtime_tasks.cancel(&tid);
    if !cancelled {
        // Also check any running task matching kind + task_index
        for snap in state.runtime_tasks.list(Some(kind)) {
            if snap.task_index == Some(index) && snap.status == TaskStatus::Running {
                cancelled |= state.runtime_tasks.cancel(&snap.task_id);
            }
        }
    }
    Json(json!({
        "type": task_type,
        "index": index,
        "task_id": tid,
        "cancelled": cancelled,
    }))
    .into_response()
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
        "organizer" | "organize" if index < next.organizer.tasks.len() => {
            next.organizer.tasks.remove(index);
        }
        _ => return api_err(StatusCode::NOT_FOUND, "task not found"),
    }
    match state.persist_config(None, next) {
        Ok(_) => Json(json!({ "deleted": true })).into_response(),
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
    let (task, strm_cfg, lux_cfg, emby_cfg) = {
        let cfg = state.config.read();
        let Some(task) = cfg.strm.tasks.get(index).cloned() else {
            return api_err(
                StatusCode::NOT_FOUND,
                format!("strm task #{index} not found"),
            );
        };
        (task, cfg.strm.clone(), cfg.lux.clone(), cfg.emby.clone())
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
            ..Default::default()
        };
        let bg_gen = bg_state
            .store
            .get_binding_generation_high_water()
            .await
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

    let Some(driver) = resolve_storage_driver(&state, &task.account_name) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!(
                "upload storage driver not found: {}",
                if task.account_name.trim().is_empty() {
                    "115"
                } else {
                    task.account_name.trim()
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
        let opts = UploadRunOptions {
            task_handle: Some(handle.clone()),
            ..Default::default()
        };
        match bg_state
            .upload
            .run_task_with_options(driver, &task, 0, opts)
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

async fn spawn_organizer_task_inner(state: AppState, index: usize) -> Response {
    let (task, org_cfg) = {
        let cfg = state.config.read();
        let Some(t) = cfg.organizer.tasks.get(index).cloned() else {
            return api_err(
                StatusCode::BAD_REQUEST,
                "use POST /api/organizer/run with an explicit source_dir or configure organizer.tasks first",
            );
        };
        (t, cfg.organizer.clone())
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

    let bg_state = state.clone();
    let bg_task_name = task_name.clone();
    let bg_task_id = task_id.clone();
    tokio::spawn(async move {
        handle.set_current_item(&task.source_path, "正在执行媒体整理...");
        let tmdb = Arc::new(bg_state.tmdb_client());
        let douban = Arc::new(bg_state.douban_client());
        let res_msg = if is_local {
            let local_org = LocalOrganizer::new(
                bg_state.store.clone(),
                bg_state.events.clone(),
                tmdb,
                douban,
            );
            let default_policy = CategoryPolicyConfig::default();
            let opts = LocalOrganizerOptions::default();
            match local_org
                .run_task(index, &task, &default_policy, &default_policy, None, &opts)
                .await
            {
                Ok(rep) => Ok(format!(
                    "本地整理「{bg_task_name}」完成：成功 {}，失败 {}，跳过 {}",
                    rep.succeeded, rep.failed, rep.skipped
                )),
                Err(e) => Err(e.to_string()),
            }
        } else {
            let driver = cloud_driver.expect("checked above");
            let engine = OrganizerEngine::new(
                bg_state.store.clone(),
                bg_state.events.clone(),
                org_cfg.clone(),
            );
            match engine
                .organize_directory(driver, &bg_task_name, &task.source_path, task.dry_run)
                .await
            {
                Ok(rep) => Ok(format!(
                    "云端整理「{bg_task_name}」完成：成功 {}，失败 {}，跳过 {}",
                    rep.succeeded, rep.failed, rep.skipped
                )),
                Err(e) => Err(e.to_string()),
            }
        };

        match res_msg {
            Ok(summary) => {
                if handle.is_cancelled() {
                    handle.mark_cancelled(&summary);
                } else {
                    handle.complete(&summary);
                }
                bg_state.emit_system_log("info", "organizer", &summary, None);
                bg_state.emit_topic_event(
                    "downloads",
                    json!({ "task_id": bg_task_id, "done": true }),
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
                    json!({ "task_id": bg_task_id, "error": err_str }),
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
        "status": "running",
        "message": format!("整理任务「{task_name}」已在后台启动"),
    }))
    .into_response()
}

fn resolve_storage_driver(state: &AppState, name: &str) -> Option<Arc<dyn StorageDriver>> {
    let trimmed = name.trim();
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
