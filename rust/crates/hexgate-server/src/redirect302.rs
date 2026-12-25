//! Native Axum 302 Redirect Engine (replaces Go Caddy + `redir302` plugin):
//! - Zero-overhead in-process 302 redirects for `/d/pickcode/{pick_code}/{*name}` and `/d/{storage}/{*path}`
//! - JSON direct-link resolution API `/api/v1/resolve` (for Lux / Emby / native players)
//! - Cloud HLS M3U8 endpoint `/api/v1/hls/{pick_code}` (zero local FFmpeg!)

use std::time::Instant;

use axum::extract::{Path, Query, State};
use axum::http::header::{CACHE_CONTROL, LOCATION, USER_AGENT};
use axum::http::{HeaderMap, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::Json;
use hexgate_core::{StreamRequest, StreamResolution};
use hexgate_db::ApiRequestLogEntry;
use hexgate_p115::Open115Client;
use serde::{Deserialize, Serialize};
use serde_json::json;

use crate::state::AppState;

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ResolveQuery {
    #[serde(default)]
    pub pick_code: Option<String>,
    #[serde(default)]
    pub path: Option<String>,
    #[serde(default)]
    pub storage: Option<String>,
    #[serde(default)]
    pub force_refresh: bool,
}

#[derive(Debug, Clone, Serialize)]
pub struct ResolveResponse {
    pub url: String,
    pub file_name: String,
    pub pick_code: String,
    pub account_name: String,
    pub driver_type: String,
    pub cache_hit: bool,
    pub trace: String,
}

impl From<StreamResolution> for ResolveResponse {
    fn from(r: StreamResolution) -> Self {
        Self {
            url: r.url,
            file_name: r.file_name,
            pick_code: r.pick_code,
            account_name: r.account_name,
            driver_type: r.driver_type,
            cache_hit: r.cache_hit,
            trace: r.trace,
        }
    }
}

pub fn extract_client_ip(headers: &HeaderMap, trusted_proxies: &[String]) -> String {
    let trust_forwarded = !trusted_proxies.is_empty()
        || headers.contains_key("x-forwarded-for")
        || headers.contains_key("x-real-ip");
    if trust_forwarded {
        if let Some(xff) = headers.get("x-forwarded-for").and_then(|v| v.to_str().ok()) {
            if let Some(first) = xff.split(',').next().map(str::trim).filter(|s| !s.is_empty()) {
                return first.to_owned();
            }
        }
        if let Some(xri) = headers.get("x-real-ip").and_then(|v| v.to_str().ok()) {
            let trimmed = xri.trim();
            if !trimmed.is_empty() {
                return trimmed.to_owned();
            }
        }
    }
    String::new()
}

pub fn extract_user_agent(headers: &HeaderMap) -> String {
    headers
        .get(USER_AGENT)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or("Mozilla/5.0")
        .to_owned()
}

async fn resolve_internal(
    state: &AppState,
    storage: &str,
    path: &str,
    pick_code: Option<String>,
    headers: &HeaderMap,
    force_refresh: bool,
) -> Result<StreamResolution, (StatusCode, String)> {
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(headers, &trusted);
    let user_agent = extract_user_agent(headers);

    // 1. Direct 115 pool resolution if pick_code is provided or found in SQLite path_pickcode cache.
    let mut resolved_pc = pick_code.filter(|s| !s.trim().is_empty());
    if resolved_pc.is_none() && (storage.is_empty() || storage.eq_ignore_ascii_case("115")) && !path.is_empty() {
        let normalized = if path.starts_with('/') {
            path.to_owned()
        } else {
            format!("/{path}")
        };
        if let Ok(Some(pc)) = state.store.get_pickcode_by_path(&normalized, 0).await {
            resolved_pc = Some(pc);
        }
    }

    if let Some(pc) = resolved_pc {
        let req = StreamRequest {
            path: path.to_owned(),
            pick_code: Some(pc),
            user_agent,
            client_ip: client_ip.clone(),
            force_refresh,
        };
        return state
            .pool115
            .resolve_stream(&req)
            .await
            .map_err(|e| (StatusCode::BAD_GATEWAY, e.to_string()));
    }

    // 2. Fallback to any registered VFS driver by storage name (123pan, alipan, cloud189, openlist, webdav, local).
    let driver_name = if storage.is_empty() { "115" } else { storage };
    let driver = state
        .drivers
        .get(driver_name)
        .ok_or_else(|| (StatusCode::NOT_FOUND, format!("storage driver not found: {driver_name}")))?;

    let normalized = if path.starts_with('/') {
        path.to_owned()
    } else {
        format!("/{path}")
    };
    let file = driver
        .get_dir_by_path(&normalized)
        .await
        .map_err(|e| (StatusCode::NOT_FOUND, e.to_string()))?;

    let target_key = if file.pick_code.is_empty() {
        file.id.as_str()
    } else {
        file.pick_code.as_str()
    };
    let dl = driver
        .resolve_download(target_key, &user_agent)
        .await
        .map_err(|e| (StatusCode::BAD_GATEWAY, e.to_string()))?;

    Ok(StreamResolution {
        url: dl.url,
        file_name: if dl.file_name.is_empty() { file.name } else { dl.file_name },
        pick_code: file.pick_code,
        account_name: driver.account_name().to_owned(),
        driver_type: driver.kind().as_str().to_owned(),
        cache_hit: false,
        trace: format!("driver:{driver_name}"),
        headers: dl.headers,
    })
}

fn build_302_response(res: &StreamResolution) -> Response {
    let mut resp = StatusCode::FOUND.into_response();
    if let Ok(loc) = HeaderValue::from_str(&res.url) {
        resp.headers_mut().insert(LOCATION, loc);
    }
    resp.headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store, no-cache"));
    if let Ok(trace) = HeaderValue::from_str(&res.trace) {
        resp.headers_mut().insert("x-hexgate-trace", trace);
    }
    resp.headers_mut().insert(
        "x-hexgate-cache",
        HeaderValue::from_static(if res.cache_hit { "HIT" } else { "MISS" }),
    );
    resp
}

fn log_redirect(state: &AppState, method: &str, url: &str, client_ip: &str, start: Instant, res: &Result<StreamResolution, (StatusCode, String)>) {
    let duration_ms = start.elapsed().as_millis() as i64;
    let (status_code, is_success, driver_type, account_name, error_msg) = match res {
        Ok(ok) => (302, true, ok.driver_type.clone(), ok.account_name.clone(), String::new()),
        Err((code, msg)) => (code.as_u16() as i64, false, "unknown".into(), String::new(), msg.clone()),
    };
    state.logs.log_api(ApiRequestLogEntry {
        event_type: "redirect_302".into(),
        category: "playback".into(),
        method: method.into(),
        url: url.into(),
        status_code,
        driver_type,
        account_name,
        duration_ms,
        is_success,
        error_msg,
        request_size: 0,
        response_size: 0,
        client_ip: client_ip.into(),
        extra: String::new(),
    });
}

/// `GET/HEAD /d/pickcode/{pick_code}` or `/d/pickcode/{pick_code}/{*name}`
pub async fn redirect_by_pickcode(
    State(state): State<AppState>,
    Path(pick_code): Path<String>,
    headers: HeaderMap,
) -> Response {
    let start = Instant::now();
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(&headers, &trusted);
    let result = resolve_internal(&state, "115", "", Some(pick_code.clone()), &headers, false).await;
    log_redirect(&state, "GET", &format!("/d/pickcode/{pick_code}"), &client_ip, start, &result);
    match result {
        Ok(res) => {
            state.events.publish(
                "playback.redirect",
                json!({ "pick_code": res.pick_code, "account": res.account_name, "cache_hit": res.cache_hit }),
            );
            build_302_response(&res)
        }
        Err((status, msg)) => (status, Json(json!({ "error": msg }))).into_response(),
    }
}

pub async fn redirect_by_pickcode_with_name(
    State(state): State<AppState>,
    Path((pick_code, _name)): Path<(String, String)>,
    headers: HeaderMap,
) -> Response {
    redirect_by_pickcode(State(state), Path(pick_code), headers).await
}

/// `GET/HEAD /d/{storage}/{*path}`
pub async fn redirect_by_storage_path(
    State(state): State<AppState>,
    Path((storage, raw_path)): Path<(String, String)>,
    headers: HeaderMap,
) -> Response {
    let start = Instant::now();
    let decoded = urlencoding::decode(&raw_path)
        .map(|c| c.into_owned())
        .unwrap_or(raw_path);
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(&headers, &trusted);
    let result = resolve_internal(&state, &storage, &decoded, None, &headers, false).await;
    log_redirect(&state, "GET", &format!("/d/{storage}/{decoded}"), &client_ip, start, &result);
    match result {
        Ok(res) => build_302_response(&res),
        Err((status, msg)) => (status, Json(json!({ "error": msg }))).into_response(),
    }
}

/// `GET /api/v1/resolve` and `POST /api/v1/resolve` — JSON direct-link resolution for Lux / Emby.
pub async fn resolve_json_get(
    State(state): State<AppState>,
    Query(q): Query<ResolveQuery>,
    headers: HeaderMap,
) -> Response {
    resolve_json_impl(state, q, headers).await
}

pub async fn resolve_json_post(
    State(state): State<AppState>,
    headers: HeaderMap,
    Json(q): Json<ResolveQuery>,
) -> Response {
    resolve_json_impl(state, q, headers).await
}

async fn resolve_json_impl(state: AppState, q: ResolveQuery, headers: HeaderMap) -> Response {
    let storage = q.storage.as_deref().unwrap_or("115");
    let path = q.path.as_deref().unwrap_or("");
    match resolve_internal(&state, storage, path, q.pick_code, &headers, q.force_refresh).await {
        Ok(res) => Json(ResolveResponse::from(res)).into_response(),
        Err((status, msg)) => (status, Json(json!({ "error": msg }))).into_response(),
    }
}

/// `GET /api/v1/hls/{pick_code}` — 115 Cloud Transcoding M3U8 variants (Zero local FFmpeg!).
pub async fn resolve_cloud_hls(
    State(state): State<AppState>,
    Path(pick_code): Path<String>,
) -> Response {
    let cfg = state.config.read().clone();
    let account = cfg
        .open_platform
        .accounts
        .iter()
        .find(|a| a.enabled && !a.access_token.trim().is_empty());

    let Some(acc) = account else {
        return (
            StatusCode::SERVICE_UNAVAILABLE,
            Json(json!({ "error": "no enabled 115 open platform account with access_token configured" })),
        )
            .into_response();
    };

    match Open115Client::new(&acc.access_token, &acc.refresh_token) {
        Ok(client) => match client.video_play(&pick_code).await {
            Ok(variants) => Json(json!({ "pick_code": pick_code, "variants": variants })).into_response(),
            Err(e) => (StatusCode::BAD_GATEWAY, Json(json!({ "error": e.to_string() }))).into_response(),
        },
        Err(e) => (StatusCode::INTERNAL_SERVER_ERROR, Json(json!({ "error": e.to_string() }))).into_response(),
    }
}
