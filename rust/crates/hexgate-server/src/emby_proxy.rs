//! Native Axum Emby/Jellyfin HTTP + WebSocket Reverse Proxy (P0-09, replaces Caddy + Go `redir302`).
//!
//! Capabilities:
//! - Blocks `/Users/ForgotPassword*` & `/emby/Users/ForgotPassword*` with `403 Forbidden`
//! - Bidirectional WebSocket proxy (`/embywebsocket`, `/socket`) with graceful shutdown wakeup
//! - `/Items/{id}/PlaybackInfo` interception: source extraction, direct-link rewrite, async preheat
//! - `/Videos/{id}/stream*`, `/Videos/{id}/original*`, `/Audio/{id}/stream*`, `/Items/{id}/Download*`
//!   interception: user expiry/ban enforcement, 302 engine resolution with real Emby user/group
//!   `PlaybackRouteContext`, transparent fallback to upstream Emby for local non-cloud media
//! - `/MediaSegments/{id}` & `/Items/{id}/MediaSegments` + Item Detail/List `Chapters` real-time
//!   skip-intro/outro injection via Stage 2E `MediaSegmentsService`
//! - Transparent HTTP streaming reverse proxy with single trusted `X-Forwarded-For` and upstream
//!   302/307 STRM `Location` signing/rewriting.

use std::net::SocketAddr;
use std::path::Path;
use std::time::{Duration, Instant};

use axum::body::Body;
use axum::extract::ws::{Message as AxumWsMsg, WebSocket, WebSocketUpgrade};
use axum::extract::{Extension, Request, State};
use axum::http::header::{
    ACCEPT_ENCODING, CACHE_CONTROL, CONNECTION, CONTENT_LENGTH, CONTENT_TYPE, HOST, LOCATION,
    UPGRADE, VARY,
};
use axum::http::{HeaderMap, HeaderName, HeaderValue, Method, StatusCode, Uri};
use axum::response::{IntoResponse, Response};
use axum::{Json, Router};
use futures_util::{SinkExt, StreamExt};
use hexgate_core::StreamRequest;
use hexgate_p115::PlaybackRouteContext;
use hexgate_services::{inject_emby_chapters, normalize_imdb_id, SegmentItemMeta};
use reqwest::Url;
use serde_json::{json, Value};
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::Message as TungMsg;
use tracing::{debug, warn};

use crate::auth::{
    check_emby_user_playback_access, extract_client_ip, extract_emby_device_id, extract_emby_token,
    extract_emby_user_id, sign_playback_url, verify_emby_token_for_upstream, EmbyUserAccessStatus,
    PlaybackAuthIdentity, DEFAULT_PLAYBACK_SIGNATURE_TTL_SECS,
};
use crate::redirect302::{
    extract_user_agent, find_expired_notice_video, resolve_source_with_context,
    serve_expired_notice, serve_resolved_playback, should_proxy_stream, OptionalPeerIp,
};
use crate::state::AppState;

const MAX_INTERCEPT_BODY_BYTES: usize = 16 * 1024 * 1024;
const SOURCE_CACHE_TTL: Duration = Duration::from_secs(30 * 60);
const ITEM_USER_CACHE_TTL: Duration = Duration::from_secs(6 * 3600);

#[derive(Clone, Copy, Debug)]
struct TargetServerIndex(Option<usize>);

/// Build the native Axum Emby/Jellyfin reverse-proxy router for either the primary Emby server
/// (`None`) or an entry in `emby.additional_servers` (`Some(index)`).
pub fn emby_proxy_router(target_server_index: Option<usize>) -> Router<AppState> {
    Router::new()
        .fallback(handle_emby_proxy)
        .layer(Extension(TargetServerIndex(target_server_index)))
}

#[derive(Debug, Clone)]
struct UpstreamTarget {
    base_url: String,
    api_key: String,
}

fn resolve_upstream_target(state: &AppState, idx: Option<usize>) -> Option<UpstreamTarget> {
    let cfg = state.config.read();
    if let Some(i) = idx
        && let Some(srv) = cfg.emby.additional_servers.get(i)
        && !srv.url.trim().is_empty()
    {
        return Some(UpstreamTarget {
            base_url: srv.url.trim().trim_end_matches('/').to_owned(),
            api_key: srv.api_key.trim().to_owned(),
        });
    }
    let url = cfg.emby.url.trim().trim_end_matches('/').to_owned();
    if url.is_empty() {
        return None;
    }
    Some(UpstreamTarget {
        base_url: url,
        api_key: cfg.emby.api_key.trim().to_owned(),
    })
}

fn strip_emby_prefix(path: &str) -> &str {
    let trimmed = path;
    if let Some(rest) = trimmed.strip_prefix("/emby/") {
        rest
    } else if let Some(rest) = trimmed.strip_prefix("/EMBY/") {
        rest
    } else if trimmed.len() >= 6 && trimmed[..6].eq_ignore_ascii_case("/emby/") {
        &trimmed[6..]
    } else {
        trimmed.trim_start_matches('/')
    }
}

fn is_forgot_password_path(path: &str) -> bool {
    let sub = strip_emby_prefix(path).trim_end_matches('/');
    let low = sub.to_ascii_lowercase();
    low == "users/forgotpassword" || low.starts_with("users/forgotpassword/")
}

fn is_websocket_upgrade(headers: &HeaderMap, path: &str) -> bool {
    let has_upgrade = headers
        .get(UPGRADE)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|v| v.eq_ignore_ascii_case("websocket"));
    let has_conn = headers
        .get(CONNECTION)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|v| {
            v.split(',')
                .any(|p| p.trim().eq_ignore_ascii_case("upgrade"))
        });
    if has_upgrade && has_conn {
        return true;
    }
    let sub = strip_emby_prefix(path).trim_end_matches('/').to_ascii_lowercase();
    (sub == "embywebsocket" || sub == "socket") && has_upgrade
}

fn match_playback_info(path: &str) -> Option<String> {
    let segs: Vec<&str> = strip_emby_prefix(path)
        .trim_end_matches('/')
        .split('/')
        .collect();
    if segs.len() == 3
        && segs[0].eq_ignore_ascii_case("items")
        && segs[2].eq_ignore_ascii_case("playbackinfo")
        && !segs[1].is_empty()
    {
        return Some(segs[1].to_owned());
    }
    None
}

fn match_media_stream_or_download(path: &str) -> Option<String> {
    let segs: Vec<&str> = strip_emby_prefix(path)
        .trim_end_matches('/')
        .split('/')
        .collect();
    // /Videos/{id}/stream* or /Videos/{id}/original* or /Audio/{id}/stream*
    if segs.len() >= 3
        && (segs[0].eq_ignore_ascii_case("videos") || segs[0].eq_ignore_ascii_case("audio"))
    {
        let action = segs[2].to_ascii_lowercase();
        if action == "stream"
            || action.starts_with("stream.")
            || action == "original"
            || action.starts_with("original.")
        {
            let raw_id = segs[1];
            let id = raw_id
                .strip_prefix("mediasource_")
                .or_else(|| raw_id.strip_prefix("MediaSource_"))
                .unwrap_or(raw_id);
            if !id.is_empty() {
                return Some(id.to_owned());
            }
        }
    }
    // /Items/{id}/Download*
    if segs.len() >= 3
        && segs[0].eq_ignore_ascii_case("items")
        && segs[2].to_ascii_lowercase().starts_with("download")
        && !segs[1].is_empty()
    {
        return Some(segs[1].to_owned());
    }
    None
}

fn match_media_segments(path: &str) -> Option<String> {
    let segs: Vec<&str> = strip_emby_prefix(path)
        .trim_end_matches('/')
        .split('/')
        .collect();
    // /MediaSegments/{id}
    if segs.len() == 2 && segs[0].eq_ignore_ascii_case("mediasegments") && !segs[1].is_empty() {
        return Some(segs[1].to_owned());
    }
    // /Items/{id}/MediaSegments
    if segs.len() == 3
        && segs[0].eq_ignore_ascii_case("items")
        && segs[2].eq_ignore_ascii_case("mediasegments")
        && !segs[1].is_empty()
    {
        return Some(segs[1].to_owned());
    }
    None
}

fn match_item_detail(path: &str) -> Option<(String, Option<String>)> {
    let segs: Vec<&str> = strip_emby_prefix(path)
        .trim_end_matches('/')
        .split('/')
        .collect();
    // /Users/{uid}/Items/{id}
    if segs.len() == 4
        && segs[0].eq_ignore_ascii_case("users")
        && segs[2].eq_ignore_ascii_case("items")
        && !segs[3].is_empty()
        && !segs[3].eq_ignore_ascii_case("resume")
    {
        return Some((segs[3].to_owned(), Some(segs[1].to_owned())));
    }
    // /Items/{id}
    if segs.len() == 2 && segs[0].eq_ignore_ascii_case("items") && !segs[1].is_empty() {
        return Some((segs[1].to_owned(), None));
    }
    None
}

fn match_episode_list(path: &str, query: Option<&str>) -> bool {
    let segs: Vec<&str> = strip_emby_prefix(path)
        .trim_end_matches('/')
        .split('/')
        .collect();
    if segs.len() == 3
        && segs[0].eq_ignore_ascii_case("shows")
        && segs[2].eq_ignore_ascii_case("episodes")
    {
        return true;
    }
    if segs.len() == 2
        && segs[0].eq_ignore_ascii_case("shows")
        && segs[1].eq_ignore_ascii_case("nextup")
    {
        return true;
    }
    if segs.len() == 4
        && segs[0].eq_ignore_ascii_case("users")
        && segs[2].eq_ignore_ascii_case("items")
        && segs[3].eq_ignore_ascii_case("resume")
    {
        return true;
    }
    let is_items_list = (segs.len() == 1 && segs[0].eq_ignore_ascii_case("items"))
        || (segs.len() == 3
            && segs[0].eq_ignore_ascii_case("users")
            && segs[2].eq_ignore_ascii_case("items"));
    if is_items_list && let Some(q) = query {
        let low = q.to_ascii_lowercase();
        if low.contains("ids=") || low.contains("episode") || low.contains("chapters") {
            return true;
        }
    }
    false
}

fn query_param_ci(query: Option<&str>, key: &str) -> Option<String> {
    let q = query?;
    for pair in q.split('&') {
        let Some((k, v)) = pair.split_once('=') else {
            continue;
        };
        if k.eq_ignore_ascii_case(key) && !v.is_empty() {
            return Some(
                urlencoding::decode(v)
                    .map(|c| c.into_owned())
                    .unwrap_or_else(|_| v.to_owned()),
            );
        }
    }
    None
}

fn is_hop_by_hop(name: &str) -> bool {
    matches!(
        name.to_ascii_lowercase().as_str(),
        "connection"
            | "keep-alive"
            | "proxy-authenticate"
            | "proxy-authorization"
            | "te"
            | "trailers"
            | "transfer-encoding"
            | "upgrade"
    )
}

fn build_upstream_url(base_url: &str, uri: &Uri) -> Option<String> {
    let path_and_query = uri
        .path_and_query()
        .map(|pq| pq.as_str())
        .unwrap_or("/");
    let base = base_url.trim_end_matches('/');
    // Avoid doubling `/emby/emby/...` when configured base_url already ends with `/emby`
    if base.ends_with("/emby")
        && path_and_query.len() >= 6
        && path_and_query[..6].eq_ignore_ascii_case("/emby/")
    {
        Some(format!("{base}{}", &path_and_query[5..]))
    } else {
        Some(format!("{base}{path_and_query}"))
    }
}

fn copy_request_headers_for_upstream(
    src: &HeaderMap,
    client_ip: &str,
    upstream_url: &str,
    strip_accept_encoding: bool,
) -> HeaderMap {
    let mut dst = HeaderMap::new();
    for (k, v) in src {
        if is_hop_by_hop(k.as_str())
            || k == HOST
            || k == CONTENT_LENGTH
            || k.as_str().eq_ignore_ascii_case("x-forwarded-for")
            || k.as_str().eq_ignore_ascii_case("x-real-ip")
        {
            continue;
        }
        if strip_accept_encoding && k == ACCEPT_ENCODING {
            continue;
        }
        dst.append(k.clone(), v.clone());
    }
    if !client_ip.is_empty()
        && let Ok(hv) = HeaderValue::from_str(client_ip)
    {
        dst.insert(HeaderName::from_static("x-forwarded-for"), hv.clone());
        dst.insert(HeaderName::from_static("x-real-ip"), hv);
    }
    if let Ok(parsed) = Url::parse(upstream_url)
        && let Some(host) = parsed.host_str()
    {
        let host_val = match parsed.port() {
            Some(p) => format!("{host}:{p}"),
            None => host.to_owned(),
        };
        if let Ok(hv) = HeaderValue::from_str(&host_val) {
            dst.insert(HOST, hv);
        }
    }
    dst
}

// =============================================================================
// Cloud Source Extraction from Emby Paths / STRM Files
// =============================================================================

#[derive(Debug, Clone)]
enum ParsedCloudSource {
    PickCode { storage: String, pick_code: String },
    StoragePath { storage: String, path: String },
}

impl ParsedCloudSource {
    fn to_cache_string(&self) -> String {
        match self {
            Self::PickCode { storage, pick_code } => format!("pc:{storage}:{pick_code}"),
            Self::StoragePath { storage, path } => format!("path:{storage}:{path}"),
        }
    }

    fn from_cache_string(raw: &str) -> Option<Self> {
        if let Some(rest) = raw.strip_prefix("pc:")
            && let Some((storage, pick_code)) = rest.split_once(':')
            && !pick_code.is_empty()
        {
            return Some(Self::PickCode {
                storage: storage.to_owned(),
                pick_code: pick_code.to_owned(),
            });
        }
        if let Some(rest) = raw.strip_prefix("path:")
            && let Some((storage, path)) = rest.split_once(':')
            && !path.is_empty()
        {
            return Some(Self::StoragePath {
                storage: storage.to_owned(),
                path: path.to_owned(),
            });
        }
        None
    }
}

fn parse_cloud_source_url(raw: &str) -> Option<ParsedCloudSource> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return None;
    }
    let parse_str = if trimmed.starts_with('/') {
        format!("http://hexgate.local{trimmed}")
    } else {
        trimmed.to_owned()
    };
    let parsed = Url::parse(&parse_str).ok()?;
    let url_path = parsed.path();

    if url_path.eq_ignore_ascii_case("/strm/api/302") {
        let mut storage = "115".to_owned();
        let mut pick_code = String::new();
        let mut file_path = String::new();
        for (k, v) in parsed.query_pairs() {
            if k.eq_ignore_ascii_case("storage") && !v.trim().is_empty() {
                storage = v.trim().to_owned();
            } else if (k.eq_ignore_ascii_case("pickcode") || k.eq_ignore_ascii_case("pick_code"))
                && !v.trim().is_empty()
            {
                pick_code = v.trim().to_owned();
            } else if k.eq_ignore_ascii_case("path") && !v.trim().is_empty() {
                file_path = v.trim().to_owned();
            }
        }
        if !pick_code.is_empty() {
            return Some(ParsedCloudSource::PickCode { storage, pick_code });
        }
        if !file_path.is_empty() {
            return Some(ParsedCloudSource::StoragePath {
                storage,
                path: file_path,
            });
        }
        return None;
    }

    if let Some(rest) = url_path.strip_prefix("/d/pickcode/") {
        let pc = rest.split('/').next().unwrap_or("");
        let decoded = urlencoding::decode(pc)
            .map(|c| c.into_owned())
            .unwrap_or_else(|_| pc.to_owned());
        if !decoded.is_empty() {
            return Some(ParsedCloudSource::PickCode {
                storage: "115".to_owned(),
                pick_code: decoded,
            });
        }
    }

    if let Some(rest) = url_path.strip_prefix("/d/")
        && let Some((st, fp)) = rest.split_once('/')
    {
        let storage = urlencoding::decode(st)
            .map(|c| c.into_owned())
            .unwrap_or_else(|_| st.to_owned());
        let path = urlencoding::decode(fp)
            .map(|c| c.into_owned())
            .unwrap_or_else(|_| fp.to_owned());
        if !storage.is_empty() && !path.is_empty() {
            return Some(ParsedCloudSource::StoragePath { storage, path });
        }
    }

    None
}

fn resolve_strm_file_source(state: &AppState, emby_path: &str) -> Option<ParsedCloudSource> {
    let trimmed = emby_path.trim();
    if trimmed.is_empty() {
        return None;
    }
    // 1. Direct URL stored in Emby Path / DirectStreamUrl
    if let Some(src) = parse_cloud_source_url(trimmed) {
        return Some(src);
    }
    // 2. Local `.strm` file path (translating `emby_strm_path` prefix -> `hexgate_strm_path`)
    if !trimmed.to_ascii_lowercase().ends_with(".strm") {
        return None;
    }
    let (emby_prefix, local_prefix) = {
        let cfg = state.config.read();
        (
            cfg.emby.emby_strm_path.trim().trim_end_matches('/').to_owned(),
            cfg.emby.hexgate_strm_path.trim().trim_end_matches('/').to_owned(),
        )
    };
    let candidate = if !emby_prefix.is_empty()
        && !local_prefix.is_empty()
        && let Some(suffix) = trimmed.strip_prefix(&emby_prefix)
    {
        format!("{local_prefix}{suffix}")
    } else {
        trimmed.to_owned()
    };
    let local_path = Path::new(&candidate);
    if !local_path.is_file() {
        return None;
    }
    let content = std::fs::read_to_string(local_path).ok()?;
    let first_line = content.lines().find(|l| !l.trim().is_empty())?.trim();
    parse_cloud_source_url(first_line)
}

fn cache_emby_source(state: &AppState, item_id: &str, ms_id: Option<&str>, src: &ParsedCloudSource) {
    let now = Instant::now();
    if state.emby_source_cache.len() >= 4096 {
        state.emby_source_cache.retain(|_, (_, exp)| now < *exp);
    }
    let val = (src.to_cache_string(), now + SOURCE_CACHE_TTL);
    if let Some(ms) = ms_id.filter(|s| !s.is_empty()) {
        state
            .emby_source_cache
            .insert(format!("{item_id}|{ms}"), val.clone());
    }
    state.emby_source_cache.insert(item_id.to_owned(), val);
}

fn lookup_cached_emby_source(
    state: &AppState,
    item_id: &str,
    ms_id: Option<&str>,
) -> Option<ParsedCloudSource> {
    let now = Instant::now();
    if let Some(ms) = ms_id.filter(|s| !s.is_empty()) {
        let key = format!("{item_id}|{ms}");
        if let Some(e) = state.emby_source_cache.get(&key)
            && now < e.1
        {
            return ParsedCloudSource::from_cache_string(&e.0);
        }
    }
    if let Some(e) = state.emby_source_cache.get(item_id)
        && now < e.1
    {
        return ParsedCloudSource::from_cache_string(&e.0);
    }
    None
}

async fn fetch_emby_item_cloud_source(
    state: &AppState,
    upstream: &UpstreamTarget,
    item_id: &str,
    ms_id: Option<&str>,
) -> Option<ParsedCloudSource> {
    if upstream.api_key.is_empty() {
        return None;
    }
    let base = upstream.base_url.trim_end_matches('/');
    let url = if base.ends_with("/emby") {
        format!(
            "{base}/Items?Ids={}&Fields=Path,MediaSources&api_key={}",
            urlencoding::encode(item_id),
            urlencoding::encode(&upstream.api_key)
        )
    } else {
        format!(
            "{base}/emby/Items?Ids={}&Fields=Path,MediaSources&api_key={}",
            urlencoding::encode(item_id),
            urlencoding::encode(&upstream.api_key)
        )
    };

    let resp = state
        .proxy_http
        .get(&url)
        .header("X-Emby-Token", &upstream.api_key)
        .timeout(Duration::from_secs(5))
        .send()
        .await
        .ok()?;
    if !resp.status().is_success() {
        return None;
    }
    let doc: Value = resp.json().await.ok()?;
    let item = doc.get("Items")?.as_array()?.first()?;

    if let Some(sources) = item.get("MediaSources").and_then(Value::as_array) {
        if let Some(target_ms) = ms_id.filter(|s| !s.is_empty())
            && let Some(ms) = sources.iter().find(|s| {
                s.get("Id")
                    .and_then(Value::as_str)
                    .is_some_and(|id| id == target_ms)
            })
        {
            for field in ["Path", "DirectStreamUrl"] {
                if let Some(p) = ms.get(field).and_then(Value::as_str)
                    && let Some(parsed) = resolve_strm_file_source(state, p)
                {
                    cache_emby_source(state, item_id, ms_id, &parsed);
                    return Some(parsed);
                }
            }
        }
        for ms in sources {
            for field in ["Path", "DirectStreamUrl"] {
                if let Some(p) = ms.get(field).and_then(Value::as_str)
                    && let Some(parsed) = resolve_strm_file_source(state, p)
                {
                    cache_emby_source(state, item_id, ms_id, &parsed);
                    return Some(parsed);
                }
            }
        }
    }

    if let Some(p) = item.get("Path").and_then(Value::as_str)
        && let Some(parsed) = resolve_strm_file_source(state, p)
    {
        cache_emby_source(state, item_id, ms_id, &parsed);
        return Some(parsed);
    }
    None
}

// =============================================================================
// Main Dispatcher
// =============================================================================

async fn handle_emby_proxy(
    State(state): State<AppState>,
    Extension(TargetServerIndex(target_idx)): Extension<TargetServerIndex>,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    req: Request,
) -> Response {
    let path = req.uri().path().to_owned();

    // 1. P0 Security: ALWAYS block Emby ForgotPassword endpoints with 403 Forbidden
    if is_forgot_password_path(&path) {
        return (
            StatusCode::FORBIDDEN,
            Json(json!({ "error": "password reset is disabled by Hexgate" })),
        )
            .into_response();
    }

    let Some(upstream) = resolve_upstream_target(&state, target_idx) else {
        return (
            StatusCode::BAD_GATEWAY,
            Json(json!({ "error": "emby upstream url is not configured" })),
        )
            .into_response();
    };

    let peer_addr = peer_ip.map(|ip| SocketAddr::new(ip, 0));
    let client_ip = {
        let cfg = state.config.read();
        extract_client_ip(&cfg, req.headers(), peer_addr)
    };

    // 2. WebSocket Upgrade (`/embywebsocket`, `/socket`)
    if is_websocket_upgrade(req.headers(), &path) {
        return handle_websocket_proxy(state, upstream, client_ip, req).await;
    }

    let method = req.method().clone();
    let uri = req.uri().clone();

    // 3. `/MediaSegments/{id}` or `/Items/{id}/MediaSegments` real-time segment injection
    if method == Method::GET
        && let Some(item_id) = match_media_segments(&path)
    {
        let seg_enabled = state.config.read().emby.media_segments.enabled;
        if seg_enabled {
            return handle_media_segments_intercept(&state, &upstream, &item_id, &uri, req.headers(), &client_ip).await;
        }
    }

    // 4. `/Items/{id}/PlaybackInfo` interception (preheat & direct-link rewrite)
    if let Some(item_id) = match_playback_info(&path) {
        return handle_playback_info_intercept(state, upstream, item_id, client_ip, req).await;
    }

    // 5. `/Videos/{id}/stream*`, `/Audio/{id}/stream*`, `/Items/{id}/Download*` interception
    if (method == Method::GET || method == Method::HEAD)
        && let Some(item_id) = match_media_stream_or_download(&path)
    {
        return handle_media_stream_intercept(state, upstream, item_id, client_ip, req).await;
    }

    // 6. Item detail & episode list `Chapters` injection + debounced detail preheat
    if method == Method::GET {
        let (seg_enabled, merge_chapters, detail_preheat, playback_preheat) = {
            let cfg = state.config.read();
            (
                cfg.emby.media_segments.enabled,
                cfg.emby.media_segments.merge_chapters,
                cfg.emby.detail_preheat_enabled,
                cfg.emby.playback_preheat_enabled,
            )
        };
        if let Some((item_id, path_uid)) = match_item_detail(&path) {
            let effective_uid = path_uid
                .or_else(|| extract_emby_user_id(req.headers(), uri.query()))
                .unwrap_or_default();
            if !effective_uid.is_empty() {
                state.emby_item_user_cache.insert(
                    format!("{client_ip}|{item_id}"),
                    (effective_uid.clone(), Instant::now() + ITEM_USER_CACHE_TTL),
                );
            }
            if playback_preheat && detail_preheat {
                schedule_detail_preheat(
                    &state,
                    &upstream,
                    &item_id,
                    &effective_uid,
                    &client_ip,
                    &extract_user_agent(req.headers()),
                );
            }
            if seg_enabled && merge_chapters {
                return handle_item_chapters_intercept(
                    &state,
                    &upstream,
                    Some(&item_id),
                    &uri,
                    req.headers(),
                    &client_ip,
                )
                .await;
            }
        } else if seg_enabled && merge_chapters && match_episode_list(&path, uri.query()) {
            return handle_item_chapters_intercept(
                &state,
                &upstream,
                None,
                &uri,
                req.headers(),
                &client_ip,
            )
            .await;
        }
    }

    // 7. General transparent HTTP reverse proxy (+ upstream 302/307 STRM Location rewrite)
    proxy_http_transparent(&state, &upstream, &client_ip, req).await
}

// =============================================================================
// Bidirectional WebSocket Proxy (`axum::extract::ws` <-> `tokio-tungstenite`)
// =============================================================================

async fn handle_websocket_proxy(
    state: AppState,
    upstream: UpstreamTarget,
    client_ip: String,
    req: Request,
) -> Response {
    let uri = req.uri().clone();
    let headers = req.headers().clone();
    let Some(http_url) = build_upstream_url(&upstream.base_url, &uri) else {
        return StatusCode::BAD_GATEWAY.into_response();
    };
    let ws_url = if let Some(rest) = http_url.strip_prefix("https://") {
        format!("wss://{rest}")
    } else if let Some(rest) = http_url.strip_prefix("http://") {
        format!("ws://{rest}")
    } else {
        http_url
    };

    use axum::extract::FromRequestParts as _;
    let (mut parts, _body) = req.into_parts();
    let ws_upgrade = match WebSocketUpgrade::from_request_parts(&mut parts, &state).await {
        Ok(u) => u,
        Err(e) => return e.into_response(),
    };

    ws_upgrade.on_upgrade(move |client_ws| async move {
        if let Err(e) = bridge_websocket(state, client_ws, ws_url, headers, client_ip).await {
            debug!(error = %e, "emby websocket bridge closed");
        }
    })
}

async fn bridge_websocket(
    state: AppState,
    client_ws: WebSocket,
    ws_url: String,
    client_headers: HeaderMap,
    client_ip: String,
) -> anyhow::Result<()> {
    let mut ws_req = ws_url.as_str().into_client_request()?;
    for (k, v) in &client_headers {
        let lower = k.as_str().to_ascii_lowercase();
        if matches!(
            lower.as_str(),
            "connection"
                | "upgrade"
                | "sec-websocket-key"
                | "sec-websocket-version"
                | "sec-websocket-extensions"
                | "sec-websocket-accept"
                | "x-forwarded-for"
                | "x-real-ip"
                | "content-length"
        ) {
            continue;
        }
        if let (Ok(hk), Ok(hv)) = (
            tokio_tungstenite::tungstenite::http::HeaderName::from_bytes(k.as_str().as_bytes()),
            tokio_tungstenite::tungstenite::http::HeaderValue::from_bytes(v.as_bytes()),
        ) {
            ws_req.headers_mut().insert(hk, hv);
        }
    }
    if !client_ip.is_empty()
        && let Ok(hv) = tokio_tungstenite::tungstenite::http::HeaderValue::from_str(&client_ip)
    {
        ws_req
            .headers_mut()
            .insert("x-forwarded-for", hv.clone());
        ws_req.headers_mut().insert("x-real-ip", hv);
    }

    let (upstream_ws, _) = tokio_tungstenite::connect_async(ws_req).await?;
    let (mut client_tx, mut client_rx) = client_ws.split();
    let (mut up_tx, mut up_rx) = upstream_ws.split();
    let mut shutdown_rx = state.shutdown_rx();

    loop {
        tokio::select! {
            _ = shutdown_rx.changed() => {
                if *shutdown_rx.borrow() {
                    let _ = client_tx.send(AxumWsMsg::Close(None)).await;
                    let _ = up_tx.send(TungMsg::Close(None)).await;
                    break;
                }
            }
            from_client = client_rx.next() => {
                match from_client {
                    Some(Ok(AxumWsMsg::Text(t))) => {
                        if up_tx.send(TungMsg::Text(t.to_string().into())).await.is_err() { break; }
                    }
                    Some(Ok(AxumWsMsg::Binary(b))) => {
                        if up_tx.send(TungMsg::Binary(b)).await.is_err() { break; }
                    }
                    Some(Ok(AxumWsMsg::Ping(p))) => {
                        if up_tx.send(TungMsg::Ping(p)).await.is_err() { break; }
                    }
                    Some(Ok(AxumWsMsg::Pong(p))) => {
                        if up_tx.send(TungMsg::Pong(p)).await.is_err() { break; }
                    }
                    Some(Ok(AxumWsMsg::Close(_))) | None => {
                        let _ = up_tx.send(TungMsg::Close(None)).await;
                        break;
                    }
                    Some(Err(_)) => break,
                }
            }
            from_upstream = up_rx.next() => {
                match from_upstream {
                    Some(Ok(TungMsg::Text(t))) => {
                        if client_tx.send(AxumWsMsg::Text(t.to_string().into())).await.is_err() { break; }
                    }
                    Some(Ok(TungMsg::Binary(b))) => {
                        if client_tx.send(AxumWsMsg::Binary(b)).await.is_err() { break; }
                    }
                    Some(Ok(TungMsg::Ping(p))) => {
                        if client_tx.send(AxumWsMsg::Ping(p)).await.is_err() { break; }
                    }
                    Some(Ok(TungMsg::Pong(p))) => {
                        if client_tx.send(AxumWsMsg::Pong(p)).await.is_err() { break; }
                    }
                    Some(Ok(TungMsg::Close(_))) | None => {
                        let _ = client_tx.send(AxumWsMsg::Close(None)).await;
                        break;
                    }
                    Some(Ok(TungMsg::Frame(_))) => {}
                    Some(Err(_)) => break,
                }
            }
        }
    }
    Ok(())
}

// =============================================================================
// PlaybackInfo Interception (Source Discovery, Preheat & Direct-Link Rewrite)
// =============================================================================

async fn handle_playback_info_intercept(
    state: AppState,
    upstream: UpstreamTarget,
    item_id: String,
    client_ip: String,
    req: Request,
) -> Response {
    let method = req.method().clone();
    let uri = req.uri().clone();
    let headers = req.headers().clone();
    let body_bytes = match axum::body::to_bytes(req.into_body(), MAX_INTERCEPT_BODY_BYTES).await {
        Ok(b) => b,
        Err(_) => return StatusCode::PAYLOAD_TOO_LARGE.into_response(),
    };

    let Some(upstream_url) = build_upstream_url(&upstream.base_url, &uri) else {
        return StatusCode::BAD_GATEWAY.into_response();
    };
    let req_method = reqwest::Method::from_bytes(method.as_str().as_bytes())
        .unwrap_or(reqwest::Method::POST);
    let out_headers = copy_request_headers_for_upstream(&headers, &client_ip, &upstream_url, true);

    let resp = match state
        .proxy_http
        .request(req_method, &upstream_url)
        .headers(out_headers)
        .body(body_bytes)
        .timeout(Duration::from_secs(20))
        .send()
        .await
    {
        Ok(r) => r,
        Err(e) => {
            warn!(error = %e, item_id, "upstream PlaybackInfo proxy failed");
            return (
                StatusCode::BAD_GATEWAY,
                Json(json!({ "error": format!("emby PlaybackInfo proxy error: {e}") })),
            )
                .into_response();
        }
    };

    let status = StatusCode::from_u16(resp.status().as_u16()).unwrap_or(StatusCode::BAD_GATEWAY);
    let resp_headers = resp.headers().clone();
    let resp_bytes = match resp.bytes().await {
        Ok(b) => b,
        Err(_) => return StatusCode::BAD_GATEWAY.into_response(),
    };

    let is_json = resp_headers
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|ct| ct.contains("json"));

    if status != StatusCode::OK || !is_json {
        return rebuild_buffered_response(status, &resp_headers, resp_bytes.to_vec());
    }

    let Ok(mut doc) = serde_json::from_slice::<Value>(&resp_bytes) else {
        return rebuild_buffered_response(status, &resp_headers, resp_bytes.to_vec());
    };

    let is_playback = query_param_ci(uri.query(), "isplayback")
        .is_some_and(|v| v.eq_ignore_ascii_case("true"));
    let requested_ms = query_param_ci(uri.query(), "mediasourceid");
    let user_agent = extract_user_agent(&headers);

    let mut emby_uid = extract_emby_user_id(&headers, uri.query()).unwrap_or_default();
    if let Some(tok) = extract_emby_token(&headers, uri.query())
        && let Some(verified) = verify_emby_token_for_upstream(
            &state,
            &upstream.base_url,
            &upstream.api_key,
            &tok,
            (!emby_uid.is_empty()).then_some(emby_uid.as_str()),
            extract_emby_device_id(&headers, uri.query()).as_deref(),
        )
        .await
        && !verified.is_empty()
    {
        emby_uid = verified;
    }
    if emby_uid.is_empty()
        && let Some(cached) = state.emby_item_user_cache.get(&format!("{client_ip}|{item_id}"))
        && Instant::now() < cached.1
    {
        emby_uid = cached.0.clone();
    }
    if !emby_uid.is_empty() {
        state.emby_item_user_cache.insert(
            format!("{client_ip}|{item_id}"),
            (emby_uid.clone(), Instant::now() + ITEM_USER_CACHE_TTL),
        );
    }

    let preheat_enabled = state.config.read().emby.playback_preheat_enabled;
    let mut found_source: Option<(usize, ParsedCloudSource)> = None;

    if let Some(sources) = doc.get("MediaSources").and_then(Value::as_array) {
        for (idx, ms) in sources.iter().enumerate() {
            let ms_id = ms.get("Id").and_then(Value::as_str);
            if let Some(ref wanted) = requested_ms
                && ms_id != Some(wanted.as_str())
            {
                continue;
            }
            for field in ["Path", "DirectStreamUrl"] {
                if let Some(raw_p) = ms.get(field).and_then(Value::as_str)
                    && let Some(parsed) = resolve_strm_file_source(&state, raw_p)
                {
                    cache_emby_source(&state, &item_id, ms_id, &parsed);
                    found_source = Some((idx, parsed));
                    break;
                }
            }
            if found_source.is_some() {
                break;
            }
        }
    }

    if let Some((ms_idx, cloud_src)) = found_source {
        let access = check_emby_user_playback_access(&state, &emby_uid).await;
        match access {
            EmbyUserAccessStatus::Banned { reason, .. } if is_playback => {
                return (
                    StatusCode::FORBIDDEN,
                    Json(json!({ "error": reason, "code": "banned" })),
                )
                    .into_response();
            }
            EmbyUserAccessStatus::Expired { reason, .. } if is_playback => {
                if find_expired_notice_video(&state).is_some() {
                    if let Some(ms) = doc
                        .get_mut("MediaSources")
                        .and_then(Value::as_array_mut)
                        .and_then(|arr| arr.get_mut(ms_idx))
                        .and_then(Value::as_object_mut)
                    {
                        ms.insert(
                            "DirectStreamUrl".into(),
                            Value::String("/hexgate/expired-notice.mp4".into()),
                        );
                        ms.insert(
                            "Path".into(),
                            Value::String("/hexgate/expired-notice.mp4".into()),
                        );
                    }
                    let out = serde_json::to_vec(&doc).unwrap_or_else(|_| resp_bytes.to_vec());
                    return rebuild_buffered_response(status, &resp_headers, out);
                }
                return (
                    StatusCode::FORBIDDEN,
                    Json(json!({ "error": "账号已到期，禁止播放", "reason": reason })),
                )
                    .into_response();
            }
            EmbyUserAccessStatus::Allowed {
                user_id,
                user_name,
                group_id,
            } => {
                let route_ctx = PlaybackRouteContext {
                    emby_user_id: user_id,
                    emby_user_name: user_name,
                    emby_group_id: group_id,
                    client_ip: client_ip.clone(),
                    user_agent: user_agent.clone(),
                };
                if is_playback && preheat_enabled {
                    let (stor, path_s, pc_opt) = match &cloud_src {
                        ParsedCloudSource::PickCode { storage, pick_code } => {
                            (storage.as_str(), "", Some(pick_code.clone()))
                        }
                        ParsedCloudSource::StoragePath { storage, path } => {
                            (storage.as_str(), path.as_str(), None)
                        }
                    };
                    if let Ok(resolved) =
                        resolve_source_with_context(&state, stor, path_s, pc_opt, &route_ctx, false)
                            .await
                        && !should_proxy_stream(&state, stor, &resolved)
                        && !resolved.url.is_empty()
                        && let Some(ms) = doc
                            .get_mut("MediaSources")
                            .and_then(Value::as_array_mut)
                            .and_then(|arr| arr.get_mut(ms_idx))
                            .and_then(Value::as_object_mut)
                    {
                        ms.insert("DirectStreamUrl".into(), Value::String(resolved.url.clone()));
                        ms.insert("SupportsDirectStream".into(), Value::Bool(true));
                        ms.insert("SupportsDirectPlay".into(), Value::Bool(true));
                    }
                } else if preheat_enabled {
                    spawn_background_preheat(state.clone(), item_id, cloud_src, route_ctx);
                }
            }
            _ => {}
        }
    }

    let out = serde_json::to_vec(&doc).unwrap_or_else(|_| resp_bytes.to_vec());
    rebuild_buffered_response(status, &resp_headers, out)
}

fn spawn_background_preheat(
    state: AppState,
    item_id: String,
    src: ParsedCloudSource,
    route_ctx: PlaybackRouteContext,
) {
    let user_key = route_ctx.emby_user_key().unwrap_or_default();
    let Some(sf_key) = state
        .services
        .playbackstate
        .try_begin_detail_preheat(&item_id, &route_ctx.user_agent, &user_key)
    else {
        return;
    };
    tokio::spawn(async move {
        let (stor, path_s, pc_opt) = match src {
            ParsedCloudSource::PickCode { storage, pick_code } => (storage, String::new(), Some(pick_code)),
            ParsedCloudSource::StoragePath { storage, path } => (storage, path, None),
        };
        let _ = resolve_source_with_context(&state, &stor, &path_s, pc_opt, &route_ctx, false).await;
        state.services.playbackstate.finish_detail_preheat(&sf_key);
    });
}

fn schedule_detail_preheat(
    state: &AppState,
    upstream: &UpstreamTarget,
    item_id: &str,
    emby_uid: &str,
    client_ip: &str,
    user_agent: &str,
) {
    let st = state.clone();
    let up = upstream.clone();
    let iid = item_id.to_owned();
    let uid = emby_uid.to_owned();
    let ip = client_ip.to_owned();
    let ua = user_agent.to_owned();
    state.services.playbackstate.schedule_detail_preheat(
        client_ip,
        item_id,
        None,
        move || async move {
            let src = match lookup_cached_emby_source(&st, &iid, None) {
                Some(s) => s,
                None => match fetch_emby_item_cloud_source(&st, &up, &iid, None).await {
                    Some(s) => s,
                    None => {
                        st.services.playbackstate.record_detail_preheat_miss(&iid);
                        return;
                    }
                },
            };
            let access = check_emby_user_playback_access(&st, &uid).await;
            let route_ctx = match access {
                EmbyUserAccessStatus::Allowed {
                    user_id,
                    user_name,
                    group_id,
                } => PlaybackRouteContext {
                    emby_user_id: user_id,
                    emby_user_name: user_name,
                    emby_group_id: group_id,
                    client_ip: ip,
                    user_agent: ua,
                },
                _ => return,
            };
            if let ParsedCloudSource::PickCode { storage, pick_code } = &src
                && (storage.is_empty() || storage.eq_ignore_ascii_case("115"))
            {
                let req = StreamRequest {
                    path: String::new(),
                    pick_code: Some(pick_code.clone()),
                    user_agent: route_ctx.user_agent.clone(),
                    client_ip: route_ctx.client_ip.clone(),
                    force_refresh: false,
                };
                let _ = st.pool115.resolve_download_with_context(&req, &route_ctx).await;
            } else {
                spawn_background_preheat(st, iid, src, route_ctx);
            }
        },
    );
}

// =============================================================================
// Video / Audio Stream & Download Interception
// =============================================================================

async fn handle_media_stream_intercept(
    state: AppState,
    upstream: UpstreamTarget,
    item_id: String,
    client_ip: String,
    req: Request,
) -> Response {
    let method = req.method().clone();
    let uri = req.uri().clone();
    let headers = req.headers().clone();

    let claimed_uid = extract_emby_user_id(&headers, uri.query()).or_else(|| {
        state
            .emby_item_user_cache
            .get(&format!("{client_ip}|{item_id}"))
            .and_then(|e| (Instant::now() < e.1).then(|| e.0.clone()))
    });

    // Verify Emby token if provided (unauthenticated stream requests fall through to upstream Emby's own auth)
    let emby_token = extract_emby_token(&headers, uri.query());
    let verified_uid = if let Some(ref tok) = emby_token {
        match verify_emby_token_for_upstream(
            &state,
            &upstream.base_url,
            &upstream.api_key,
            tok,
            claimed_uid.as_deref(),
            extract_emby_device_id(&headers, uri.query()).as_deref(),
        )
        .await
        {
            Some(uid) if !uid.is_empty() => uid,
            Some(_) => claimed_uid.clone().unwrap_or_default(),
            None => {
                // Invalid token -> proxy directly to Emby so Emby returns its native 401
                return proxy_http_transparent(&state, &upstream, &client_ip, req).await;
            }
        }
    } else {
        // No token on request -> fall through to upstream Emby unless local user is already known
        return proxy_http_transparent(&state, &upstream, &client_ip, req).await;
    };

    // Enforce local Emby user expiry / ban state
    let identity = match check_emby_user_playback_access(&state, &verified_uid).await {
        EmbyUserAccessStatus::Allowed {
            user_id,
            user_name,
            group_id,
        } => PlaybackAuthIdentity {
            method: "emby_proxy".into(),
            emby_user_id: user_id,
            emby_user_name: user_name,
            emby_group_id: group_id,
            normalized_path: None,
        },
        EmbyUserAccessStatus::Banned { reason, .. } => {
            return (
                StatusCode::FORBIDDEN,
                Json(json!({ "error": reason, "code": "banned" })),
            )
                .into_response();
        }
        EmbyUserAccessStatus::Expired { reason, .. } => {
            if find_expired_notice_video(&state).is_some()
                && state
                    .config
                    .read()
                    .emby
                    .extra
                    .get("expired_notice_enabled")
                    .and_then(|v| v.as_bool())
                    .unwrap_or(false)
            {
                return serve_expired_notice(State(state), method).await;
            }
            return (
                StatusCode::FORBIDDEN,
                Json(json!({ "error": "账号已到期，禁止播放", "code": "expired", "reason": reason })),
            )
                .into_response();
        }
    };

    let ms_id = query_param_ci(uri.query(), "mediasourceid");
    let cloud_src = match lookup_cached_emby_source(&state, &item_id, ms_id.as_deref()) {
        Some(s) => Some(s),
        None => fetch_emby_item_cloud_source(&state, &upstream, &item_id, ms_id.as_deref()).await,
    };

    let Some(cloud_src) = cloud_src else {
        // Local / non-cloud Emby media -> transparent pass-through to Emby!
        return proxy_http_transparent(&state, &upstream, &client_ip, req).await;
    };

    let (storage, path_s, pick_code) = match cloud_src {
        ParsedCloudSource::PickCode { storage, pick_code } => (storage, String::new(), Some(pick_code)),
        ParsedCloudSource::StoragePath { storage, path } => (storage, path, None),
    };

    let resp = serve_resolved_playback(
        &state,
        &storage,
        &path_s,
        pick_code,
        &method,
        &headers,
        &client_ip,
        &identity,
        false,
        uri.path(),
    )
    .await;

    // On transient 502/404 from cloud lookup, transparently fall back to native Emby stream
    if resp.status().is_server_error() || resp.status() == StatusCode::NOT_FOUND {
        return proxy_http_transparent(&state, &upstream, &client_ip, req).await;
    }
    resp
}

// =============================================================================
// MediaSegments & Chapters Real-Time Injection (Stage 2E `MediaSegmentsService`)
// =============================================================================

async fn resolve_segment_item_meta(
    state: &AppState,
    upstream: &UpstreamTarget,
    item_id: &str,
    query: Option<&str>,
) -> SegmentItemMeta {
    let mut meta = SegmentItemMeta {
        item_id: item_id.to_owned(),
        series_id: query_param_ci(query, "series_id").unwrap_or_default(),
        series_name: query_param_ci(query, "series_name").unwrap_or_default(),
        imdb_id: normalize_imdb_id(&query_param_ci(query, "imdb_id").unwrap_or_default()),
        tmdb_id: query_param_ci(query, "tmdb_id")
            .and_then(|s| s.parse().ok())
            .unwrap_or(0),
        season_number: query_param_ci(query, "season_number")
            .and_then(|s| s.parse().ok())
            .unwrap_or(0),
        episode_number: query_param_ci(query, "episode_number")
            .and_then(|s| s.parse().ok())
            .unwrap_or(0),
        ..Default::default()
    };

    if !upstream.api_key.is_empty() {
        let base = upstream.base_url.trim_end_matches('/');
        let items_url = |ids: &str, fields: &str| {
            if base.ends_with("/emby") {
                format!(
                    "{base}/Items?Ids={}&Fields={fields}&api_key={}",
                    urlencoding::encode(ids),
                    urlencoding::encode(&upstream.api_key)
                )
            } else {
                format!(
                    "{base}/emby/Items?Ids={}&Fields={fields}&api_key={}",
                    urlencoding::encode(ids),
                    urlencoding::encode(&upstream.api_key)
                )
            }
        };

        if let Ok(resp) = state
            .proxy_http
            .get(items_url(
                item_id,
                "ProviderIds,SeriesId,SeriesName,ParentIndexNumber,IndexNumber,RunTimeTicks",
            ))
            .header("X-Emby-Token", &upstream.api_key)
            .timeout(Duration::from_secs(4))
            .send()
            .await
            && resp.status().is_success()
            && let Ok(doc) = resp.json::<Value>().await
            && let Some(it) = doc.get("Items").and_then(Value::as_array).and_then(|a| a.first())
        {
            populate_segment_meta_from_item(&mut meta, it);
            if meta.item_type.eq_ignore_ascii_case("Episode")
                && !meta.series_id.is_empty()
                && let Ok(sresp) = state
                    .proxy_http
                    .get(items_url(&meta.series_id, "ProviderIds"))
                    .header("X-Emby-Token", &upstream.api_key)
                    .timeout(Duration::from_secs(4))
                    .send()
                    .await
                && sresp.status().is_success()
                && let Ok(sdoc) = sresp.json::<Value>().await
                && let Some(ser) = sdoc
                    .get("Items")
                    .and_then(Value::as_array)
                    .and_then(|a| a.first())
            {
                apply_series_provider_ids(&mut meta, ser);
            }
        }
    }

    meta.series_key = meta.canonical_series_key();
    meta
}

fn lookup_provider_ci(obj: &serde_json::Map<String, Value>, key: &str) -> String {
    for (k, v) in obj {
        if k.eq_ignore_ascii_case(key)
            && let Some(s) = v.as_str()
        {
            return s.trim().to_owned();
        }
    }
    String::new()
}

fn populate_segment_meta_from_item(meta: &mut SegmentItemMeta, item: &Value) {
    if let Some(id) = item.get("Id").and_then(Value::as_str).filter(|s| !s.is_empty()) {
        meta.item_id = id.to_owned();
    }
    if let Some(t) = item.get("Type").and_then(Value::as_str) {
        meta.item_type = t.trim().to_owned();
    }
    if let Some(n) = item.get("Name").and_then(Value::as_str) {
        meta.episode_name = n.trim().to_owned();
    }
    if let Some(sid) = item.get("SeriesId").and_then(Value::as_str) {
        meta.series_id = sid.trim().to_owned();
    }
    if let Some(sname) = item.get("SeriesName").and_then(Value::as_str) {
        meta.series_name = sname.trim().to_owned();
    }
    if let Some(sn) = item.get("ParentIndexNumber").and_then(Value::as_i64)
        && sn > 0
    {
        meta.season_number = sn;
    }
    if let Some(en) = item.get("IndexNumber").and_then(Value::as_i64)
        && en > 0
    {
        meta.episode_number = en;
    }
    if let Some(ticks) = item.get("RunTimeTicks").and_then(Value::as_i64)
        && ticks > 0
    {
        meta.run_time_ms = ticks / hexgate_services::TICKS_PER_MILLISECOND;
    }
    if let Some(pids) = item.get("ProviderIds").and_then(Value::as_object) {
        let imdb = normalize_imdb_id(&lookup_provider_ci(pids, "Imdb"));
        if !imdb.is_empty() {
            meta.imdb_id = imdb;
        }
        if let Ok(tmdb) = lookup_provider_ci(pids, "Tmdb").parse::<i64>()
            && tmdb > 0
        {
            meta.tmdb_id = tmdb;
        }
        if let Ok(tvdb) = lookup_provider_ci(pids, "Tvdb").parse::<i64>()
            && tvdb > 0
        {
            meta.tvdb_id = tvdb;
        }
    }
}

fn apply_series_provider_ids(meta: &mut SegmentItemMeta, series: &Value) {
    if meta.series_name.is_empty()
        && let Some(n) = series.get("Name").and_then(Value::as_str)
    {
        meta.series_name = n.trim().to_owned();
    }
    if let Some(pids) = series.get("ProviderIds").and_then(Value::as_object) {
        let imdb = normalize_imdb_id(&lookup_provider_ci(pids, "Imdb"));
        if !imdb.is_empty() {
            meta.imdb_id = imdb;
        }
        if let Ok(tmdb) = lookup_provider_ci(pids, "Tmdb").parse::<i64>()
            && tmdb > 0
        {
            meta.tmdb_id = tmdb;
        }
        if let Ok(tvdb) = lookup_provider_ci(pids, "Tvdb").parse::<i64>()
            && tvdb > 0
        {
            meta.tvdb_id = tvdb;
        }
    }
}

async fn handle_media_segments_intercept(
    state: &AppState,
    upstream: &UpstreamTarget,
    item_id: &str,
    uri: &Uri,
    headers: &HeaderMap,
    client_ip: &str,
) -> Response {
    let upstream_json = if let Some(upstream_url) = build_upstream_url(&upstream.base_url, uri) {
        let out_headers = copy_request_headers_for_upstream(headers, client_ip, &upstream_url, true);
        match state
            .proxy_http
            .get(&upstream_url)
            .headers(out_headers)
            .timeout(Duration::from_secs(4))
            .send()
            .await
        {
            Ok(resp) if resp.status().is_success() => {
                resp.json::<Value>().await.unwrap_or_else(|_| json!({ "Items": [] }))
            }
            _ => json!({ "Items": [] }),
        }
    } else {
        json!({ "Items": [] })
    };

    let meta = resolve_segment_item_meta(state, upstream, item_id, uri.query()).await;
    match state
        .services
        .segments
        .inject_emby_media_segments(&meta, &upstream_json)
        .await
    {
        Ok((payload, resolved)) => {
            let mut resp = Json(payload).into_response();
            if let Ok(tag) = HeaderValue::from_str(&resolved.source_tag) {
                resp.headers_mut().insert("x-hexgate-segments", tag);
            }
            resp
        }
        Err(e) => {
            warn!(item_id, error = %e, "media segments injection failed; returning upstream payload");
            Json(upstream_json).into_response()
        }
    }
}

async fn handle_item_chapters_intercept(
    state: &AppState,
    upstream: &UpstreamTarget,
    single_item_id: Option<&str>,
    uri: &Uri,
    headers: &HeaderMap,
    client_ip: &str,
) -> Response {
    let Some(upstream_url) = build_upstream_url(&upstream.base_url, uri) else {
        return StatusCode::BAD_GATEWAY.into_response();
    };
    let out_headers = copy_request_headers_for_upstream(headers, client_ip, &upstream_url, true);
    let resp = match state
        .proxy_http
        .get(&upstream_url)
        .headers(out_headers)
        .timeout(Duration::from_secs(15))
        .send()
        .await
    {
        Ok(r) => r,
        Err(e) => {
            return (
                StatusCode::BAD_GATEWAY,
                Json(json!({ "error": format!("emby item proxy error: {e}") })),
            )
                .into_response();
        }
    };

    let status = StatusCode::from_u16(resp.status().as_u16()).unwrap_or(StatusCode::BAD_GATEWAY);
    let resp_headers = resp.headers().clone();
    let resp_bytes = match resp.bytes().await {
        Ok(b) => b,
        Err(_) => return StatusCode::BAD_GATEWAY.into_response(),
    };

    let is_json = resp_headers
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|ct| ct.contains("json"));
    if status != StatusCode::OK || !is_json {
        return rebuild_buffered_response(status, &resp_headers, resp_bytes.to_vec());
    }

    let Ok(mut doc) = serde_json::from_slice::<Value>(&resp_bytes) else {
        return rebuild_buffered_response(status, &resp_headers, resp_bytes.to_vec());
    };

    let mut injected = false;
    if let Some(item_id) = single_item_id {
        let mut meta = SegmentItemMeta {
            item_id: item_id.to_owned(),
            ..Default::default()
        };
        populate_segment_meta_from_item(&mut meta, &doc);
        meta.series_key = meta.canonical_series_key();
        if let Ok(resolved) = state.services.segments.resolve_for_item(&meta, &[]).await
            && inject_emby_chapters(&mut doc, &resolved.segments)
        {
            injected = true;
        }
    } else if let Some(items) = doc.get_mut("Items").and_then(Value::as_array_mut) {
        for item in items.iter_mut() {
            let mut meta = SegmentItemMeta::default();
            populate_segment_meta_from_item(&mut meta, item);
            if meta.item_id.is_empty() {
                continue;
            }
            meta.series_key = meta.canonical_series_key();
            if let Ok(resolved) = state.services.segments.resolve_for_item(&meta, &[]).await
                && inject_emby_chapters(item, &resolved.segments)
            {
                injected = true;
            }
        }
    }

    let out = if injected {
        serde_json::to_vec(&doc).unwrap_or_else(|_| resp_bytes.to_vec())
    } else {
        resp_bytes.to_vec()
    };
    let mut response = rebuild_buffered_response(status, &resp_headers, out);
    if injected {
        response
            .headers_mut()
            .insert("x-hexgate-chapters-injected", HeaderValue::from_static("1"));
    }
    response
}

// =============================================================================
// Transparent HTTP Proxy + Upstream 302/307 STRM Location Rewrite
// =============================================================================

fn rebuild_buffered_response(status: StatusCode, upstream_headers: &HeaderMap, body: Vec<u8>) -> Response {
    let mut builder = Response::builder().status(status);
    if let Some(hdrs) = builder.headers_mut() {
        for (k, v) in upstream_headers {
            if is_hop_by_hop(k.as_str())
                || k == CONTENT_LENGTH
                || k.as_str().eq_ignore_ascii_case("content-encoding")
            {
                continue;
            }
            hdrs.append(k.clone(), v.clone());
        }
        hdrs.insert(
            CONTENT_LENGTH,
            HeaderValue::from_str(&body.len().to_string()).unwrap_or_else(|_| HeaderValue::from_static("0")),
        );
    }
    builder
        .body(Body::from(body))
        .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
}

async fn proxy_http_transparent(
    state: &AppState,
    upstream: &UpstreamTarget,
    client_ip: &str,
    req: Request,
) -> Response {
    let method = req.method().clone();
    let uri = req.uri().clone();
    let client_headers = req.headers().clone();

    let Some(upstream_url) = build_upstream_url(&upstream.base_url, &uri) else {
        return StatusCode::BAD_GATEWAY.into_response();
    };
    let req_method = reqwest::Method::from_bytes(method.as_str().as_bytes())
        .unwrap_or(reqwest::Method::GET);
    let out_headers =
        copy_request_headers_for_upstream(&client_headers, client_ip, &upstream_url, false);

    let mut req_builder = state
        .proxy_http
        .request(req_method, &upstream_url)
        .headers(out_headers);

    if method != Method::GET && method != Method::HEAD {
        let stream = req.into_body().into_data_stream();
        req_builder = req_builder.body(reqwest::Body::wrap_stream(stream));
    }

    let resp = match req_builder.send().await {
        Ok(r) => r,
        Err(e) => {
            warn!(error = %e, path = %uri.path(), "emby transparent reverse proxy failed");
            return (
                StatusCode::BAD_GATEWAY,
                Json(json!({ "error": format!("emby upstream error: {e}") })),
            )
                .into_response();
        }
    };

    let status = StatusCode::from_u16(resp.status().as_u16()).unwrap_or(StatusCode::BAD_GATEWAY);
    let mut builder = Response::builder().status(status);
    if let Some(hdrs) = builder.headers_mut() {
        for (k, v) in resp.headers() {
            if is_hop_by_hop(k.as_str()) {
                continue;
            }
            hdrs.append(k.clone(), v.clone());
        }

        // Rewrite upstream 302/307 STRM redirect Locations so internal addresses are never exposed unsigned
        if status.is_redirection()
            && let Some(raw_loc) = resp.headers().get(LOCATION).and_then(|v| v.to_str().ok())
            && let Some(rewritten) = maybe_rewrite_upstream_redirect_location(
                state,
                raw_loc,
                &client_headers,
                &uri,
            )
            && let Ok(hv) = HeaderValue::from_str(&rewritten)
        {
            hdrs.insert(LOCATION, hv);
            hdrs.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
            hdrs.insert(VARY, HeaderValue::from_static("User-Agent"));
        }
    }

    if method == Method::HEAD {
        builder
            .body(Body::empty())
            .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
    } else {
        builder
            .body(Body::from_stream(resp.bytes_stream()))
            .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
    }
}

fn maybe_rewrite_upstream_redirect_location(
    state: &AppState,
    raw_loc: &str,
    client_headers: &HeaderMap,
    orig_uri: &Uri,
) -> Option<String> {
    let trimmed = raw_loc.trim();
    parse_cloud_source_url(trimmed)?;
    let parse_str = if trimmed.starts_with('/') {
        format!("http://hexgate.local{trimmed}")
    } else {
        trimmed.to_owned()
    };
    let mut loc_url = Url::parse(&parse_str).ok()?;
    let req_host = client_headers
        .get(HOST)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty());
    let proto = client_headers
        .get("x-forwarded-proto")
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| s.eq_ignore_ascii_case("https") || s.eq_ignore_ascii_case("http"))
        .unwrap_or("http");

    if let Some(host_str) = req_host {
        let rebuilt = format!(
            "{proto}://{host_str}{}{}",
            loc_url.path(),
            loc_url
                .query()
                .map(|q| format!("?{q}"))
                .unwrap_or_default()
        );
        if let Ok(u) = Url::parse(&rebuilt) {
            loc_url = u;
        }
    }

    let uid = extract_emby_user_id(client_headers, orig_uri.query()).unwrap_or_default();
    Some(sign_playback_url(
        &state.strm_sign_secret_bytes(),
        loc_url.as_str(),
        &uid,
        DEFAULT_PLAYBACK_SIGNATURE_TTL_SECS,
    ))
}
