//! Native Axum 302 Redirect Engine (replaces Go Caddy + `redir302` plugin):
//! - Zero-overhead in-process 302 redirects for `/d/pickcode/{pick_code}/{*name}` and `/d/{storage}/{*path}`
//! - JSON direct-link resolution API `/api/v1/resolve` (for Lux / Emby / native players)
//! - Cloud HLS M3U8 endpoint `/api/v1/hls/{pick_code}` (zero local FFmpeg!)

use std::net::{IpAddr, SocketAddr};
use std::time::Instant;

use axum::extract::{ConnectInfo, FromRequestParts, Path, Query, State};
use axum::http::header::{CACHE_CONTROL, LOCATION, USER_AGENT};
use axum::http::request::Parts;
use axum::http::{HeaderMap, HeaderValue, Method, StatusCode};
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
    #[serde(default, alias = "pickcode")]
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

fn is_private_range_ip(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(v4) => {
            v4.is_private()
                || v4.is_loopback()
                || v4.is_link_local()
                || (v4.octets()[0] == 100 && (v4.octets()[1] & 0b1100_0000) == 64)
        }
        IpAddr::V6(v6) => {
            v6.is_loopback()
                || ((v6.segments()[0] & 0xfe00) == 0xfc00) // fc00::/7 ULA
                || ((v6.segments()[0] & 0xffc0) == 0xfe80) // fe80::/10 link-local
        }
    }
}

/// Check whether `peer_ip` matches any configured trusted proxy entry (single IP, IPv4/IPv6 CIDR,
/// `private_ranges`, or `*`).
pub fn ip_matches_trusted_proxies(peer_ip: IpAddr, trusted_proxies: &[String]) -> bool {
    for raw in trusted_proxies {
        let entry = raw.trim();
        if entry.is_empty() {
            continue;
        }
        if entry == "*" {
            return true;
        }
        if entry.eq_ignore_ascii_case("private_ranges") && is_private_range_ip(peer_ip) {
            return true;
        }
        if let Some((net_str, prefix_str)) = entry.split_once('/') {
            let (Ok(net_ip), Ok(prefix_len)) = (net_str.trim().parse::<IpAddr>(), prefix_str.trim().parse::<u32>()) else {
                continue;
            };
            match (peer_ip, net_ip) {
                (IpAddr::V4(p), IpAddr::V4(n)) if prefix_len <= 32 => {
                    let mask = if prefix_len == 0 {
                        0u32
                    } else {
                        !0u32 << (32 - prefix_len)
                    };
                    if (u32::from(p) & mask) == (u32::from(n) & mask) {
                        return true;
                    }
                }
                (IpAddr::V6(p), IpAddr::V6(n)) if prefix_len <= 128 => {
                    let mask = if prefix_len == 0 {
                        0u128
                    } else {
                        !0u128 << (128 - prefix_len)
                    };
                    if (u128::from(p) & mask) == (u128::from(n) & mask) {
                        return true;
                    }
                }
                _ => {}
            }
        } else if let Ok(exact_ip) = entry.parse::<IpAddr>()
            && exact_ip == peer_ip
        {
            return true;
        }
    }
    false
}

/// Extract the true client IP with strict trusted-proxy enforcement:
/// - Never trusts `X-Forwarded-For` / `X-Real-IP` when `trusted_proxies` is empty or the TCP peer
///   is not inside `trusted_proxies`.
/// - Walks `X-Forwarded-For` from **right to left**, peeling only hops that match `trusted_proxies`,
///   and returns the first untrusted valid IP (prevents client-supplied leftmost XFF spoofing).
pub fn extract_client_ip(
    peer_ip: Option<IpAddr>,
    headers: &HeaderMap,
    trusted_proxies: &[String],
) -> String {
    let wildcard_all = trusted_proxies.iter().any(|p| p.trim() == "*");
    let trust_forwarded = !trusted_proxies.is_empty()
        && match peer_ip {
            Some(ip) => ip_matches_trusted_proxies(ip, trusted_proxies),
            None => wildcard_all,
        };

    if trust_forwarded {
        if let Some(xff) = headers.get("x-forwarded-for").and_then(|v| v.to_str().ok()) {
            let valid_ips: Vec<IpAddr> = xff
                .split(',')
                .filter_map(|s| s.trim().parse::<IpAddr>().ok())
                .collect();
            if !valid_ips.is_empty() {
                if wildcard_all {
                    return valid_ips[0].to_string();
                }
                for ip in valid_ips.iter().rev() {
                    if !ip_matches_trusted_proxies(*ip, trusted_proxies) {
                        return ip.to_string();
                    }
                }
                return valid_ips[0].to_string();
            }
        }
        if let Some(xri) = headers.get("x-real-ip").and_then(|v| v.to_str().ok())
            && let Ok(ip) = xri.trim().parse::<IpAddr>()
        {
            return ip.to_string();
        }
    }
    peer_ip.map(|ip| ip.to_string()).unwrap_or_default()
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
    peer_ip: Option<IpAddr>,
    headers: &HeaderMap,
    force_refresh: bool,
) -> Result<StreamResolution, (StatusCode, String)> {
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(peer_ip, headers, &trusted);
    let user_agent = extract_user_agent(headers);

    let is_115 = storage.is_empty() || storage.eq_ignore_ascii_case("115");

    // 1. Direct 115 pool resolution if pick_code is provided or found in SQLite path_pickcode cache.
    let mut resolved_pc = pick_code.filter(|s| !s.trim().is_empty());
    if resolved_pc.is_none() && is_115 && !path.is_empty() {
        let normalized = hexgate_core::normalize_cloud_path(path);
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
            .map_err(|e| match e {
                hexgate_core::HexError::NotFound(_) => (StatusCode::NOT_FOUND, e.to_string()),
                _ => (StatusCode::BAD_GATEWAY, e.to_string()),
            });
    }

    // 1b. Cold 115 path miss: route through `Pool115::resolve_path_stream` (30s negative cache,
    //     detached singleflight, Foreground search-first lookup) and backfill SQLite `path_pickcode`
    //     instead of falling through to uncached `driver.list_dir` scans!
    if is_115 && !path.is_empty() && state.pool115.primary_driver().is_some() {
        let normalized = hexgate_core::normalize_cloud_path(path);
        let req = StreamRequest {
            path: normalized.clone(),
            pick_code: None,
            user_agent,
            client_ip: client_ip.clone(),
            force_refresh,
        };
        return match state.pool115.resolve_path_stream(&req).await {
            Ok((res, maybe_file)) => {
                let pc_to_cache = maybe_file
                    .as_ref()
                    .map(|f| f.pick_code.as_str())
                    .filter(|s| !s.is_empty())
                    .unwrap_or(res.pick_code.as_str());
                if !pc_to_cache.is_empty() {
                    let _ = state
                        .store
                        .upsert_path_pickcodes_batch(&[(normalized, pc_to_cache.to_owned())], 0)
                        .await;
                }
                Ok(res)
            }
            Err(hexgate_core::HexError::NotFound(msg)) => Err((StatusCode::NOT_FOUND, msg)),
            Err(e) => Err((StatusCode::BAD_GATEWAY, e.to_string())),
        };
    }

    // 2. Fallback to any registered VFS driver by storage name (123pan, alipan, cloud189, openlist, webdav, local).
    let driver_name = if storage.is_empty() { "115" } else { storage };
    let driver = state
        .drivers
        .get(driver_name)
        .ok_or_else(|| (StatusCode::NOT_FOUND, format!("storage driver not found: {driver_name}")))?;

    let normalized = hexgate_core::normalize_cloud_path(path);
    // Resolve non-115 file paths by locating the parent directory and matching the file entry,
    // because ID-based drivers (123pan, Cloud189, Guangya) only match folders in `get_dir_by_path`.
    let file = {
        let trimmed = normalized.trim_end_matches('/');
        let resolved_via_parent = if let Some((parent_raw, file_name)) = trimmed.rsplit_once('/')
            && !file_name.is_empty()
        {
            let parent_path = if parent_raw.is_empty() { "/" } else { parent_raw };
            if let Ok(parent_dir) = driver.get_dir_by_path(parent_path).await
                && let Ok(entries) = driver.list_dir(&parent_dir.id).await
            {
                entries
                    .into_iter()
                    .find(|e| !e.is_dir && e.name == file_name)
            } else {
                None
            }
        } else {
            None
        };
        match resolved_via_parent {
            Some(found) => found,
            None => driver
                .get_dir_by_path(&normalized)
                .await
                .map_err(|e| (StatusCode::NOT_FOUND, e.to_string()))?,
        }
    };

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

/// Infallible extractor for the TCP peer IP (populated when served via
/// `into_make_service_with_connect_info::<SocketAddr>()`, `None` in direct `oneshot` tests).
pub struct OptionalPeerIp(pub Option<IpAddr>);

impl<S: Send + Sync> FromRequestParts<S> for OptionalPeerIp {
    type Rejection = std::convert::Infallible;

    async fn from_request_parts(
        parts: &mut Parts,
        _state: &S,
    ) -> Result<Self, Self::Rejection> {
        let ip = parts
            .extensions
            .get::<ConnectInfo<SocketAddr>>()
            .map(|c| c.0.ip());
        Ok(Self(ip))
    }
}

/// `GET/HEAD /d/pickcode/{pick_code}` or `/d/pickcode/{pick_code}/{*name}`
pub async fn redirect_by_pickcode(
    State(state): State<AppState>,
    Path(pick_code): Path<String>,
    method: Method,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    let start = Instant::now();
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(peer_ip, &headers, &trusted);
    let result = resolve_internal(
        &state,
        "115",
        "",
        Some(pick_code.clone()),
        peer_ip,
        &headers,
        false,
    )
    .await;
    log_redirect(
        &state,
        method.as_str(),
        &format!("/d/pickcode/{pick_code}"),
        &client_ip,
        start,
        &result,
    );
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
    method: Method,
    peer: OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    redirect_by_pickcode(State(state), Path(pick_code), method, peer, headers).await
}

/// `GET/HEAD /d/{storage}/{*path}`
pub async fn redirect_by_storage_path(
    State(state): State<AppState>,
    Path((storage, raw_path)): Path<(String, String)>,
    method: Method,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    let start = Instant::now();
    // Axum's `Path` extractor already percent-decodes once; do NOT decode a second time or
    // filenames containing literal `%` sequences (e.g. `100%25.mkv` -> `100%.mkv`) break.
    let decoded = raw_path;
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(peer_ip, &headers, &trusted);
    let result = resolve_internal(&state, &storage, &decoded, None, peer_ip, &headers, false).await;
    log_redirect(
        &state,
        method.as_str(),
        &format!("/d/{storage}/{decoded}"),
        &client_ip,
        start,
        &result,
    );
    match result {
        Ok(res) => build_302_response(&res),
        Err((status, msg)) => (status, Json(json!({ "error": msg }))).into_response(),
    }
}

/// Legacy Go-compatible `GET/HEAD /strm/api/302?path=...&pick_code=...&storage=...` redirector.
pub async fn redirect_legacy_strm_302(
    State(state): State<AppState>,
    Query(q): Query<ResolveQuery>,
    method: Method,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    let path = q.path.as_deref().unwrap_or("").trim();
    let pick_code = q
        .pick_code
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    if path.is_empty() && pick_code.is_none() {
        return (
            StatusCode::BAD_REQUEST,
            Json(json!({ "error": "missing path or pick_code query parameter" })),
        )
            .into_response();
    }
    let start = Instant::now();
    let storage = q.storage.as_deref().unwrap_or("115");
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(peer_ip, &headers, &trusted);
    let result = resolve_internal(
        &state,
        storage,
        path,
        pick_code,
        peer_ip,
        &headers,
        q.force_refresh,
    )
    .await;
    log_redirect(
        &state,
        method.as_str(),
        &format!("/strm/api/302?path={path}"),
        &client_ip,
        start,
        &result,
    );
    match result {
        Ok(res) => build_302_response(&res),
        Err((status, msg)) => (status, Json(json!({ "error": msg }))).into_response(),
    }
}

/// `GET /api/v1/resolve` and `POST /api/v1/resolve` — JSON direct-link resolution for Lux / Emby.
pub async fn resolve_json_get(
    State(state): State<AppState>,
    Query(q): Query<ResolveQuery>,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    resolve_json_impl(state, q, peer_ip, headers).await
}

pub async fn resolve_json_post(
    State(state): State<AppState>,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
    Json(q): Json<ResolveQuery>,
) -> Response {
    resolve_json_impl(state, q, peer_ip, headers).await
}

async fn resolve_json_impl(
    state: AppState,
    q: ResolveQuery,
    peer_ip: Option<IpAddr>,
    headers: HeaderMap,
) -> Response {
    let storage = q.storage.as_deref().unwrap_or("115");
    let path = q.path.as_deref().unwrap_or("");
    match resolve_internal(
        &state,
        storage,
        path,
        q.pick_code,
        peer_ip,
        &headers,
        q.force_refresh,
    )
    .await
    {
        Ok(res) => Json(ResolveResponse::from(res)).into_response(),
        Err((status, msg)) => (status, Json(json!({ "error": msg }))).into_response(),
    }
}

/// `GET /api/v1/hls/{pick_code}` — 115 Cloud Transcoding M3U8 variants (Zero local FFmpeg!).
pub async fn resolve_cloud_hls(
    State(state): State<AppState>,
    Path(pick_code): Path<String>,
) -> Response {
    let account_with_idx = {
        let cfg = state.config.read();
        cfg.open_platform
            .accounts
            .iter()
            .enumerate()
            .find(|(_, a)| a.enabled && !a.access_token.trim().is_empty())
            .map(|(idx, a)| (idx, a.clone()))
    };

    let Some((acc_idx, acc)) = account_with_idx else {
        return (
            StatusCode::SERVICE_UNAVAILABLE,
            Json(json!({ "error": "no enabled 115 open platform account with access_token configured" })),
        )
            .into_response();
    };

    match Open115Client::new(&acc.access_token, &acc.refresh_token) {
        Ok(client) => {
            let result = client.video_play(&pick_code).await;
            // Persist rotated OAuth2 access_token/refresh_token immediately so single-use refresh
            // tokens are never lost on restart or next request.
            let updated = client.current_tokens();
            if (!updated.access_token.is_empty() && updated.access_token != acc.access_token)
                || (!updated.refresh_token.is_empty() && updated.refresh_token != acc.refresh_token)
            {
                let mut next_cfg = state.config.read().clone();
                if let Some(slot) = next_cfg.open_platform.accounts.get_mut(acc_idx) {
                    if !updated.access_token.is_empty() {
                        slot.access_token = updated.access_token;
                    }
                    if !updated.refresh_token.is_empty() {
                        slot.refresh_token = updated.refresh_token;
                    }
                    let _ = state.save_config(next_cfg);
                }
            }
            match result {
                Ok(variants) => Json(json!({ "pick_code": pick_code, "variants": variants })).into_response(),
                Err(e) => (StatusCode::BAD_GATEWAY, Json(json!({ "error": e.to_string() }))).into_response(),
            }
        }
        Err(e) => (StatusCode::INTERNAL_SERVER_ERROR, Json(json!({ "error": e.to_string() }))).into_response(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rejects_spoofed_forwarded_headers_when_no_trusted_proxies_configured() {
        let mut headers = HeaderMap::new();
        headers.insert("x-forwarded-for", HeaderValue::from_static("1.2.3.4"));
        headers.insert("x-real-ip", HeaderValue::from_static("5.6.7.8"));
        let peer: IpAddr = "203.0.113.9".parse().unwrap();

        assert_eq!(extract_client_ip(Some(peer), &headers, &[]), "203.0.113.9");
        assert_eq!(
            extract_client_ip(Some(peer), &headers, &["10.0.0.0/8".into()]),
            "203.0.113.9"
        );
    }

    #[test]
    fn honors_forwarded_headers_only_for_matching_cidr_or_ipv6_proxy() {
        let mut headers = HeaderMap::new();
        headers.insert(
            "x-forwarded-for",
            HeaderValue::from_static("198.51.100.42, 10.0.0.2"),
        );
        let trusted = vec!["10.0.0.0/8".into(), "fc00::/7".into(), "127.0.0.1".into()];

        let v4_proxy: IpAddr = "10.24.1.5".parse().unwrap();
        assert_eq!(
            extract_client_ip(Some(v4_proxy), &headers, &trusted),
            "198.51.100.42"
        );

        let v6_proxy: IpAddr = "fd12::1".parse().unwrap();
        assert_eq!(
            extract_client_ip(Some(v6_proxy), &headers, &trusted),
            "198.51.100.42"
        );

        let exact_proxy: IpAddr = "127.0.0.1".parse().unwrap();
        assert_eq!(
            extract_client_ip(Some(exact_proxy), &headers, &trusted),
            "198.51.100.42"
        );
    }

    #[test]
    fn peels_xff_right_to_left_blocking_leftmost_spoof_and_supports_private_ranges() {
        let mut headers = HeaderMap::new();
        // Attacker spoofed "1.2.3.4", real client is "198.51.100.88", behind 2 private proxies
        headers.insert(
            "x-forwarded-for",
            HeaderValue::from_static("1.2.3.4, 198.51.100.88, 172.16.0.5"),
        );
        let peer: IpAddr = "192.168.1.10".parse().unwrap();
        let trusted = vec!["private_ranges".into()];
        assert_eq!(
            extract_client_ip(Some(peer), &headers, &trusted),
            "198.51.100.88"
        );
    }
}
