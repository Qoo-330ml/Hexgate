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

use std::net::{IpAddr, SocketAddr};
use std::path::Path;
use std::time::{Duration, Instant};

use axum::body::Body;
use axum::extract::ws::{CloseFrame as AxumCloseFrame, Message as AxumWsMsg, WebSocket, WebSocketUpgrade};
use axum::extract::{Extension, Request, State};
use axum::http::header::{
    ACCEPT_ENCODING, CACHE_CONTROL, CONNECTION, CONTENT_DISPOSITION, CONTENT_LENGTH, CONTENT_TYPE,
    ETAG, HOST, IF_MODIFIED_SINCE, IF_NONE_MATCH, LAST_MODIFIED, LOCATION, UPGRADE, VARY,
};
use axum::http::{HeaderMap, HeaderName, HeaderValue, Method, StatusCode, Uri};
use axum::response::{IntoResponse, Response};
use axum::{Json, Router};
use futures_util::{SinkExt, StreamExt};
use hexgate_core::StreamRequest;
use hexgate_p115::PlaybackRouteContext;
use hexgate_services::{
    inject_emby_chapters, normalize_imdb_id, EmbyItemDetail, MediaSegmentBackfillWorker,
    SegmentItemMeta,
};
use reqwest::Url;
use serde_json::{json, Value};
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::protocol::frame::coding::CloseCode as TungCloseCode;
use tokio_tungstenite::tungstenite::protocol::CloseFrame as TungCloseFrame;
use tokio_tungstenite::tungstenite::Message as TungMsg;
use tokio_tungstenite::WebSocketStream;
use tracing::{debug, warn};

use crate::auth::{
    check_emby_user_playback_access, extract_client_ip, extract_emby_device_id, extract_emby_token,
    extract_emby_user_id, sign_playback_url, verify_emby_token_for_upstream, EmbyUserAccessStatus,
    PlaybackAuthIdentity, DEFAULT_PLAYBACK_SIGNATURE_TTL_SECS,
};
use crate::redirect302::{
    build_content_disposition, extract_user_agent, fetch_emby_user_group_ids,
    ip_matches_trusted_proxies, is_expired_notice_enabled, resolve_source_with_context,
    serve_expired_notice, serve_resolved_playback, should_proxy_stream, OptionalPeerIp,
};
use crate::state::{effective_emby_detail_preheat_debounce_ms, AppState};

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

fn is_public_https_upstream(u: &Url) -> bool {
    if !u.scheme().eq_ignore_ascii_case("https") {
        return false;
    }
    let Some(host) = u.host_str() else {
        return false;
    };
    let h = host.trim().trim_end_matches('.').to_ascii_lowercase();
    if h.is_empty() || h.parse::<IpAddr>().is_ok() || h == "localhost" || !h.contains('.') {
        return false;
    }
    for suffix in [".localhost", ".local", ".lan", ".internal", ".home.arpa"] {
        if h.ends_with(suffix) {
            return false;
        }
    }
    true
}

/// Match Go `resolveEmbyProxyHost` (P0 #2):
/// - WebSocket upgrades and non-public-HTTPS upstreams (HTTP, IP, localhost, container name, LAN suffixes)
///   preserve the client's original `Host` header so downstream Origin/Host checks & redirects work cleanly.
/// - Public HTTPS domain upstreams use `upstream_url.host` so Cloudflare / Nginx virtual hosts route cleanly.
fn resolve_emby_proxy_host(
    client_headers: &HeaderMap,
    upstream_url: &Url,
    is_ws: bool,
) -> Option<String> {
    let client_host = client_headers
        .get(HOST)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    if (is_ws || !is_public_https_upstream(upstream_url)) && client_host.is_some() {
        return client_host;
    }
    upstream_url.host_str().map(|host| match upstream_url.port() {
        Some(p) => format!("{host}:{p}"),
        None => host.to_owned(),
    })
}

/// Only trust incoming `X-Forwarded-Proto` when the TCP peer IP matches configured `trusted_proxies`
/// (P0 #2); otherwise derive scheme strictly from the listener (`"http"`).
fn resolve_request_scheme(
    state: &AppState,
    client_headers: &HeaderMap,
    peer_ip: Option<IpAddr>,
) -> &'static str {
    if let Some(ip) = peer_ip {
        let trusted = state.config.read().system.trusted_proxies.clone();
        if ip_matches_trusted_proxies(ip, &trusted)
            && let Some(raw) = client_headers
                .get("x-forwarded-proto")
                .and_then(|v| v.to_str().ok())
        {
            let first = raw.split(',').next().unwrap_or("").trim();
            if first.eq_ignore_ascii_case("https") {
                return "https";
            }
            if first.eq_ignore_ascii_case("http") {
                return "http";
            }
        }
    }
    "http"
}

fn copy_request_headers_for_upstream(
    src: &HeaderMap,
    client_ip: &str,
    upstream_url: &str,
    strip_accept_encoding: bool,
    strip_conditional_cache: bool,
    preserve_local_host: bool,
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
        if strip_conditional_cache && (k == IF_NONE_MATCH || k == IF_MODIFIED_SINCE) {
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
    if let Ok(parsed) = Url::parse(upstream_url) {
        let host_opt = if preserve_local_host {
            resolve_emby_proxy_host(src, &parsed, false)
        } else {
            parsed.host_str().map(|host| match parsed.port() {
                Some(p) => format!("{host}:{p}"),
                None => host.to_owned(),
            })
        };
        if let Some(host_val) = host_opt
            && let Ok(hv) = HeaderValue::from_str(&host_val)
        {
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
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return None;
        }
        if let Some(rest) = trimmed.strip_prefix("pc:")
            && let Some((storage, pick_code)) = rest.split_once(':')
            && !pick_code.is_empty()
        {
            return Some(Self::PickCode {
                storage: storage.to_owned(),
                pick_code: pick_code.to_owned(),
            });
        }
        if let Some(rest) = trimmed.strip_prefix("pickcode:")
            && !rest.trim().is_empty()
        {
            return Some(Self::PickCode {
                storage: "115".to_owned(),
                pick_code: rest.trim().to_owned(),
            });
        }
        if let Some(rest) = trimmed.strip_prefix("path:")
            && let Some((storage, path)) = rest.split_once(':')
            && !path.is_empty()
        {
            return Some(Self::StoragePath {
                storage: storage.to_owned(),
                path: path.to_owned(),
            });
        }
        if let Some(parsed) = parse_cloud_source_url(trimmed) {
            return Some(parsed);
        }
        if trimmed.starts_with('/') {
            return Some(Self::StoragePath {
                storage: "115".to_owned(),
                path: trimmed.to_owned(),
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

fn cache_emby_source_memory(
    state: &AppState,
    item_id: &str,
    ms_id: Option<&str>,
    src: &ParsedCloudSource,
) {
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

/// Cache resolved `item_id -> cloud_source` in memory AND asynchronously persist to SQLite
/// `emby_path_cache` (Audit 2.5) so restarts avoid cold upstream Emby `/Items` roundtrips.
fn cache_emby_source(state: &AppState, item_id: &str, ms_id: Option<&str>, src: &ParsedCloudSource) {
    cache_emby_source_memory(state, item_id, ms_id, src);
    let cache_str = src.to_cache_string();
    let iid = item_id.to_owned();
    let ms_key = ms_id
        .filter(|s| !s.is_empty())
        .map(|ms| format!("{item_id}|{ms}"));
    let store = state.store.clone();
    if let Ok(handle) = tokio::runtime::Handle::try_current() {
        handle.spawn(async move {
            let _ = store.upsert_emby_path_cache(&iid, &cache_str).await;
            if let Some(mk) = ms_key {
                let _ = store.upsert_emby_path_cache(&mk, &cache_str).await;
            }
        });
    }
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

/// Look up `item_id -> cloud_source` from in-memory L1 cache first, falling back to persistent
/// SQLite `emby_path_cache` on memory miss before calling upstream Emby `/Items` (Audit 2.5).
async fn lookup_cached_emby_source_persistent(
    state: &AppState,
    item_id: &str,
    ms_id: Option<&str>,
) -> Option<ParsedCloudSource> {
    if let Some(mem) = lookup_cached_emby_source(state, item_id, ms_id) {
        return Some(mem);
    }
    if let Some(ms) = ms_id.filter(|s| !s.is_empty()) {
        let key = format!("{item_id}|{ms}");
        if let Ok(Some(raw)) = state.store.get_emby_path_cache(&key).await
            && let Some(parsed) = ParsedCloudSource::from_cache_string(&raw)
        {
            cache_emby_source_memory(state, item_id, ms_id, &parsed);
            return Some(parsed);
        }
    }
    if let Ok(Some(raw)) = state.store.get_emby_path_cache(item_id).await
        && let Some(parsed) = ParsedCloudSource::from_cache_string(&raw)
    {
        cache_emby_source_memory(state, item_id, ms_id, &parsed);
        return Some(parsed);
    }
    None
}

/// Perform an Emby/Jellyfin `/Items` GET using `X-Emby-Token` header ONLY (never `?api_key=`),
/// automatically falling back from `/emby/Items?...` to `/Items?...` on 404 (Jellyfin compat).
async fn fetch_emby_items_json(
    state: &AppState,
    upstream: &UpstreamTarget,
    ids: &str,
    fields: &str,
    timeout: Duration,
) -> Option<Value> {
    if upstream.api_key.is_empty() {
        return None;
    }
    let base = upstream.base_url.trim_end_matches('/');
    let enc_ids = urlencoding::encode(ids);
    let primary_url = if base.ends_with("/emby") {
        format!("{base}/Items?Ids={enc_ids}&Fields={fields}")
    } else {
        format!("{base}/emby/Items?Ids={enc_ids}&Fields={fields}")
    };

    let resp = state
        .proxy_http
        .get(&primary_url)
        .header("X-Emby-Token", &upstream.api_key)
        .timeout(timeout)
        .send()
        .await
        .ok()?;

    let resp = if resp.status() == reqwest::StatusCode::NOT_FOUND && !base.ends_with("/emby") {
        let fallback_url = format!("{base}/Items?Ids={enc_ids}&Fields={fields}");
        state
            .proxy_http
            .get(&fallback_url)
            .header("X-Emby-Token", &upstream.api_key)
            .timeout(timeout)
            .send()
            .await
            .ok()?
    } else {
        resp
    };

    if !resp.status().is_success() {
        return None;
    }
    resp.json().await.ok()
}

async fn fetch_emby_item_cloud_source(
    state: &AppState,
    upstream: &UpstreamTarget,
    item_id: &str,
    ms_id: Option<&str>,
) -> Option<ParsedCloudSource> {
    let doc = fetch_emby_items_json(
        state,
        upstream,
        item_id,
        "Path,MediaSources",
        Duration::from_secs(5),
    )
    .await?;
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
        return handle_playback_info_intercept(state, upstream, item_id, client_ip, peer_ip, req)
            .await;
    }

    // 5. `/Videos/{id}/stream*`, `/Audio/{id}/stream*`, `/Items/{id}/Download*` interception
    if (method == Method::GET || method == Method::HEAD)
        && let Some(item_id) = match_media_stream_or_download(&path)
    {
        return handle_media_stream_intercept(state, upstream, item_id, client_ip, peer_ip, req)
            .await;
    }

    // 6. Item detail & episode list `Chapters` injection + auth-first debounced detail preheat
    if method == Method::GET {
        let (seg_enabled, merge_chapters, detail_preheat, playback_preheat, debounce_ms) = {
            let cfg = state.config.read();
            (
                cfg.emby.media_segments.enabled,
                cfg.emby.media_segments.merge_chapters,
                cfg.emby.detail_preheat_enabled,
                cfg.emby.playback_preheat_enabled,
                effective_emby_detail_preheat_debounce_ms(&cfg),
            )
        };
        if let Some((item_id, path_uid)) = match_item_detail(&path) {
            // Audit 5.8: Verify a valid Emby token BEFORE caching item->user mapping or scheduling
            // detail preheat (never preheat on unauthenticated or forged-token requests!).
            let hint_uid = path_uid.or_else(|| extract_emby_user_id(req.headers(), uri.query()));
            if let Some(tok) = extract_emby_token(req.headers(), uri.query())
                && let Some(verified_uid) = verify_emby_token_for_upstream(
                    &state,
                    &upstream.base_url,
                    &upstream.api_key,
                    &tok,
                    hint_uid.as_deref(),
                    extract_emby_device_id(req.headers(), uri.query()).as_deref(),
                )
                .await
            {
                if !verified_uid.is_empty() {
                    state.emby_item_user_cache.insert(
                        format!("{client_ip}|{item_id}"),
                        (verified_uid.clone(), Instant::now() + ITEM_USER_CACHE_TTL),
                    );
                }
                if playback_preheat && detail_preheat {
                    schedule_detail_preheat(
                        &state,
                        &upstream,
                        &item_id,
                        &verified_uid,
                        &client_ip,
                        &extract_user_agent(req.headers()),
                        Duration::from_millis(debounce_ms),
                    );
                }
            }
            if seg_enabled {
                if merge_chapters {
                    return handle_item_chapters_intercept(
                        &state,
                        &upstream,
                        Some(&item_id),
                        &uri,
                        req.headers(),
                        &client_ip,
                    )
                    .await;
                } else {
                    spawn_segment_backfill_check(
                        state.clone(),
                        upstream.clone(),
                        item_id,
                        "detail_view",
                        60,
                    );
                }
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
    proxy_http_transparent(&state, &upstream, &client_ip, peer_ip, req).await
}

// =============================================================================
// Bidirectional WebSocket Proxy (`axum::extract::ws` <-> `tokio-tungstenite`)
// =============================================================================

fn is_valid_wire_close_code(code: u16) -> bool {
    // RFC 6455: 1005 (No Status), 1006 (Abnormal), 1015 (TLS Handshake) MUST NOT be sent on the wire
    !matches!(code, 1005 | 1006 | 1015) && code >= 1000
}

fn axum_close_to_tung(frame: Option<AxumCloseFrame>) -> Option<TungCloseFrame> {
    let cf = frame?;
    if !is_valid_wire_close_code(cf.code) {
        return None;
    }
    Some(TungCloseFrame {
        code: TungCloseCode::from(cf.code),
        reason: cf.reason.to_string().into(),
    })
}

fn tung_close_to_axum(frame: Option<TungCloseFrame>) -> Option<AxumCloseFrame> {
    let cf = frame?;
    let code: u16 = cf.code.into();
    if !is_valid_wire_close_code(code) {
        return None;
    }
    Some(AxumCloseFrame {
        code,
        reason: cf.reason.to_string().into(),
    })
}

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
    let mut ws_upgrade = match WebSocketUpgrade::from_request_parts(&mut parts, &state).await {
        Ok(u) => u,
        Err(e) => return e.into_response(),
    };

    // Audit 5.13: Connect to upstream WS BEFORE upgrading client so we can negotiate the exact
    // `Sec-WebSocket-Protocol` selected by upstream and fail cleanly with 502 if upstream rejects.
    let mut ws_req = match ws_url.as_str().into_client_request() {
        Ok(r) => r,
        Err(_) => return StatusCode::BAD_GATEWAY.into_response(),
    };
    for (k, v) in &headers {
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
            ws_req.headers_mut().append(hk, hv);
        }
    }
    if !client_ip.is_empty()
        && let Ok(hv) = tokio_tungstenite::tungstenite::http::HeaderValue::from_str(&client_ip)
    {
        ws_req.headers_mut().insert("x-forwarded-for", hv.clone());
        ws_req.headers_mut().insert("x-real-ip", hv);
    }

    let (upstream_ws, upstream_resp) = match tokio_tungstenite::connect_async(ws_req).await {
        Ok(pair) => pair,
        Err(e) => {
            warn!(error = %e, "failed to connect to upstream emby websocket");
            return (
                StatusCode::BAD_GATEWAY,
                Json(json!({ "error": format!("upstream websocket connect failed: {e}") })),
            )
                .into_response();
        }
    };

    if let Some(selected_proto) = upstream_resp
        .headers()
        .get("sec-websocket-protocol")
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        ws_upgrade = ws_upgrade.protocols([selected_proto.to_owned()]);
    }

    ws_upgrade.on_upgrade(move |client_ws| async move {
        if let Err(e) = bridge_websocket_streams(state, client_ws, upstream_ws).await {
            debug!(error = %e, "emby websocket bridge closed");
        }
    })
}

async fn bridge_websocket_streams(
    state: AppState,
    client_ws: WebSocket,
    upstream_ws: WebSocketStream<tokio_tungstenite::MaybeTlsStream<tokio::net::TcpStream>>,
) -> anyhow::Result<()> {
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
                    Some(Ok(AxumWsMsg::Close(frame))) => {
                        let _ = up_tx.send(TungMsg::Close(axum_close_to_tung(frame))).await;
                        break;
                    }
                    None => {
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
                    Some(Ok(TungMsg::Close(frame))) => {
                        let _ = client_tx.send(AxumWsMsg::Close(tung_close_to_axum(frame))).await;
                        break;
                    }
                    None => {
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

fn is_emby_playback_url(raw: &str) -> bool {
    let trimmed = raw.trim();
    let parse_str = if trimmed.starts_with('/') {
        format!("http://hexgate.local{trimmed}")
    } else {
        trimmed.to_owned()
    };
    let Ok(u) = Url::parse(&parse_str) else {
        return false;
    };
    let p = u.path().to_ascii_lowercase();
    p.starts_with("/emby/videos/")
        || p.starts_with("/videos/")
        || p.starts_with("/emby/audio/")
        || p.starts_with("/audio/")
}

fn is_non_standard_strm_playback_path(raw: &str) -> bool {
    let trimmed = raw.trim();
    let Ok(u) = Url::parse(trimmed) else {
        return false;
    };
    if !matches!(u.scheme(), "http" | "https") || u.host_str().is_none() {
        return false;
    }
    if parse_cloud_source_url(trimmed).is_some() {
        return false;
    }
    !is_emby_playback_url(trimmed)
}

fn rewrite_non_standard_strm_to_emby(doc: &mut Value) -> bool {
    let Some(sources) = doc.get_mut("MediaSources").and_then(Value::as_array_mut) else {
        return false;
    };
    let mut changed = false;
    for ms in sources.iter_mut() {
        let Some(obj) = ms.as_object_mut() else {
            continue;
        };
        let is_non_std = obj
            .get("Path")
            .and_then(Value::as_str)
            .is_some_and(is_non_standard_strm_playback_path);
        if !is_non_std {
            continue;
        }
        let fallback = ["DirectStreamUrl", "TranscodingUrl"]
            .iter()
            .find_map(|k| {
                obj.get(*k)
                    .and_then(Value::as_str)
                    .filter(|v| is_emby_playback_url(v))
                    .map(str::to_owned)
            });
        if let Some(fb) = fallback {
            obj.insert("Path".into(), Value::String(fb));
            changed = true;
        }
    }
    changed
}

fn rewrite_remaining_strm_urls_and_sign(
    state: &AppState,
    doc: &mut Value,
    client_headers: &HeaderMap,
    peer_ip: Option<IpAddr>,
    emby_uid: &str,
    sign_urls: bool,
) -> bool {
    let Some(sources) = doc.get_mut("MediaSources").and_then(Value::as_array_mut) else {
        return false;
    };
    let req_host = client_headers
        .get(HOST)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty());
    let scheme = resolve_request_scheme(state, client_headers, peer_ip);
    let secret = sign_urls.then(|| state.strm_sign_secret_bytes());
    let mut changed = false;

    for ms in sources.iter_mut() {
        let Some(obj) = ms.as_object_mut() else {
            continue;
        };
        for key in ["Path", "DirectStreamUrl", "TranscodingUrl"] {
            let Some(raw) = obj.get(key).and_then(Value::as_str).map(str::to_owned) else {
                continue;
            };
            if parse_cloud_source_url(&raw).is_none() {
                continue;
            }
            let parse_str = if raw.starts_with('/') {
                format!("http://hexgate.local{raw}")
            } else {
                raw.clone()
            };
            let Ok(mut parsed) = Url::parse(&parse_str) else {
                continue;
            };
            let mut next_url = if let Some(host_str) = req_host {
                let rebuilt = format!(
                    "{scheme}://{host_str}{}{}",
                    parsed.path(),
                    parsed
                        .query()
                        .map(|q| format!("?{q}"))
                        .unwrap_or_default()
                );
                if let Ok(u) = Url::parse(&rebuilt) {
                    parsed = u;
                }
                parsed.to_string()
            } else {
                raw.clone()
            };
            if let Some(ref sec) = secret {
                next_url = sign_playback_url(
                    sec,
                    &next_url,
                    emby_uid,
                    DEFAULT_PLAYBACK_SIGNATURE_TTL_SECS,
                );
            }
            if next_url != raw {
                obj.insert(key.into(), Value::String(next_url));
                changed = true;
            }
        }
    }
    changed
}

fn build_expired_notice_url_for_request(
    state: &AppState,
    client_headers: &HeaderMap,
    peer_ip: Option<IpAddr>,
) -> String {
    if let Some(host) = client_headers
        .get(HOST)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        let scheme = resolve_request_scheme(state, client_headers, peer_ip);
        format!("{scheme}://{host}/hexgate/expired-notice.mp4")
    } else {
        "/hexgate/expired-notice.mp4".to_owned()
    }
}

async fn handle_playback_info_intercept(
    state: AppState,
    upstream: UpstreamTarget,
    item_id: String,
    client_ip: String,
    peer_ip: Option<IpAddr>,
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
    let out_headers = copy_request_headers_for_upstream(
        &headers,
        &client_ip,
        &upstream_url,
        true,
        false,
        false,
    );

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
    let mut resp_headers = resp.headers().clone();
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

    if state.config.read().emby.media_segments.enabled {
        spawn_segment_backfill_check(
            state.clone(),
            upstream.clone(),
            item_id.clone(),
            "playback",
            100,
        );
    }

    let is_playback = query_param_ci(uri.query(), "isplayback")
        .is_some_and(|v| v.eq_ignore_ascii_case("true"));
    let requested_ms = query_param_ci(uri.query(), "mediasourceid");
    let user_agent = extract_user_agent(&headers);

    let claimed_uid = extract_emby_user_id(&headers, uri.query()).unwrap_or_default();
    let cached_uid = state
        .emby_item_user_cache
        .get(&format!("{client_ip}|{item_id}"))
        .and_then(|e| (Instant::now() < e.1).then(|| e.0.clone()))
        .unwrap_or_default();
    let hint_uid = if !claimed_uid.is_empty() {
        claimed_uid.as_str()
    } else {
        cached_uid.as_str()
    };

    // P0 #7: Verify Emby token and NEVER accept an unverified spoofed `claimed_uid`.
    let emby_uid = if let Some(tok) = extract_emby_token(&headers, uri.query()) {
        verify_emby_token_for_upstream(
            &state,
            &upstream.base_url,
            &upstream.api_key,
            &tok,
            (!hint_uid.is_empty()).then_some(hint_uid),
            extract_emby_device_id(&headers, uri.query()).as_deref(),
        )
        .await
        .unwrap_or_default()
    } else {
        String::new()
    };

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
            for field in ["Path", "DirectStreamUrl", "TranscodingUrl"] {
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
            EmbyUserAccessStatus::Banned { reason, .. }
            | EmbyUserAccessStatus::Expired { reason, .. }
                if is_playback =>
            {
                if is_expired_notice_enabled(&state) {
                    let notice_url =
                        build_expired_notice_url_for_request(&state, &headers, peer_ip);
                    if let Some(ms) = doc
                        .get_mut("MediaSources")
                        .and_then(Value::as_array_mut)
                        .and_then(|arr| arr.get_mut(ms_idx))
                        .and_then(Value::as_object_mut)
                    {
                        ms.insert("DirectStreamUrl".into(), Value::String(notice_url.clone()));
                        ms.insert("Path".into(), Value::String(notice_url.clone()));
                        if ms
                            .get("TranscodingUrl")
                            .and_then(Value::as_str)
                            .is_some_and(|u| parse_cloud_source_url(u).is_some())
                        {
                            ms.insert("TranscodingUrl".into(), Value::String(notice_url));
                        }
                        ms.insert("SupportsDirectStream".into(), Value::Bool(true));
                        ms.insert("SupportsDirectPlay".into(), Value::Bool(true));
                    }
                    if let Ok(cd) =
                        HeaderValue::from_str(&build_content_disposition("账号过期提示.mp4"))
                    {
                        resp_headers.insert(CONTENT_DISPOSITION, cd);
                    }
                    let out = serde_json::to_vec(&doc).unwrap_or_else(|_| resp_bytes.to_vec());
                    return rebuild_buffered_response(status, &resp_headers, out);
                }
                return (
                    StatusCode::FORBIDDEN,
                    Json(json!({ "error": "账号已到期或已禁用，禁止播放", "reason": reason })),
                )
                    .into_response();
            }
            EmbyUserAccessStatus::Allowed {
                user_id,
                user_name,
                group_id,
            } => {
                let user_groups = fetch_emby_user_group_ids(&state, &user_id).await;
                let route_ctx = PlaybackRouteContext {
                    emby_user_id: user_id,
                    emby_user_name: user_name,
                    emby_group_id: group_id,
                    client_ip: client_ip.clone(),
                    user_agent: user_agent.clone(),
                }
                .with_groups(&user_groups);
                // P0 #1 / #5.5: ALWAYS rewrite PlaybackInfo when `IsPlayback=true` even if
                // `playback_preheat_enabled == false` (matching Go `redir302_playbackinfo.go`).
                if is_playback {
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
                        && !should_proxy_stream(&state, stor, &resolved, &user_agent)
                        && !resolved.url.is_empty()
                    {
                        let target_key = cloud_src.to_cache_string();
                        if let Some(sources) =
                            doc.get_mut("MediaSources").and_then(Value::as_array_mut)
                        {
                            for (idx, ms) in sources.iter_mut().enumerate() {
                                let Some(obj) = ms.as_object_mut() else {
                                    continue;
                                };
                                let mut matched_any_field = false;
                                for field in ["Path", "DirectStreamUrl", "TranscodingUrl"] {
                                    if let Some(raw_p) = obj.get(field).and_then(Value::as_str)
                                        && let Some(parsed) = resolve_strm_file_source(&state, raw_p)
                                        && parsed.to_cache_string() == target_key
                                    {
                                        obj.insert(
                                            field.into(),
                                            Value::String(resolved.url.clone()),
                                        );
                                        matched_any_field = true;
                                    }
                                }
                                if idx == ms_idx || matched_any_field {
                                    obj.insert(
                                        "DirectStreamUrl".into(),
                                        Value::String(resolved.url.clone()),
                                    );
                                    obj.insert("SupportsDirectStream".into(), Value::Bool(true));
                                    obj.insert("SupportsDirectPlay".into(), Value::Bool(true));
                                }
                            }
                        }
                        if !resolved.file_name.is_empty()
                            && let Ok(cd) = HeaderValue::from_str(&build_content_disposition(
                                &resolved.file_name,
                            ))
                        {
                            resp_headers.insert(CONTENT_DISPOSITION, cd);
                        }
                    } else if preheat_enabled {
                        spawn_background_preheat(state.clone(), item_id, cloud_src, route_ctx);
                    }
                } else if preheat_enabled {
                    spawn_background_preheat(state.clone(), item_id, cloud_src, route_ctx);
                }
            }
            _ => {}
        }
    } else {
        // Rewrite non-standard external `.strm` URLs back to Emby proxy playback URLs
        let _ = rewrite_non_standard_strm_to_emby(&mut doc);
    }

    // Rewrite any remaining Hexgate STRM URLs to match incoming scheme+Host, and HMAC-sign on playback
    let _ = rewrite_remaining_strm_urls_and_sign(
        &state,
        &mut doc,
        &headers,
        peer_ip,
        &emby_uid,
        is_playback,
    );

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
    debounce: Duration,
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
        Some(debounce),
        move || async move {
            let src = match lookup_cached_emby_source_persistent(&st, &iid, None).await {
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
                } => {
                    let user_groups = fetch_emby_user_group_ids(&st, &user_id).await;
                    PlaybackRouteContext {
                        emby_user_id: user_id,
                        emby_user_name: user_name,
                        emby_group_id: group_id,
                        client_ip: ip,
                        user_agent: ua,
                    }
                    .with_groups(&user_groups)
                }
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
                let groups = route_ctx.group_ids();
                let _ = st
                    .pool115
                    .resolve_download_with_groups(&req, &route_ctx, &groups, false)
                    .await;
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
    peer_ip: Option<IpAddr>,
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
            // P0 #7: NEVER fall back to unverified `claimed_uid` when upstream returned empty uid!
            Some(uid) => uid,
            None => {
                // Invalid token -> proxy directly to Emby so Emby returns its native 401
                return proxy_http_transparent(&state, &upstream, &client_ip, peer_ip, req).await;
            }
        }
    } else {
        // No token on request -> fall through to upstream Emby
        return proxy_http_transparent(&state, &upstream, &client_ip, peer_ip, req).await;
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
            if is_expired_notice_enabled(&state) {
                return serve_expired_notice(State(state), method, headers).await;
            }
            return (
                StatusCode::FORBIDDEN,
                Json(json!({ "error": reason, "code": "banned" })),
            )
                .into_response();
        }
        EmbyUserAccessStatus::Expired { reason, .. } => {
            if is_expired_notice_enabled(&state) {
                return serve_expired_notice(State(state), method, headers).await;
            }
            return (
                StatusCode::FORBIDDEN,
                Json(json!({ "error": "账号已到期，禁止播放", "code": "expired", "reason": reason })),
            )
                .into_response();
        }
    };

    let ms_id = query_param_ci(uri.query(), "mediasourceid");
    let cloud_src = match lookup_cached_emby_source_persistent(&state, &item_id, ms_id.as_deref()).await
    {
        Some(s) => Some(s),
        None => fetch_emby_item_cloud_source(&state, &upstream, &item_id, ms_id.as_deref()).await,
    };

    let Some(cloud_src) = cloud_src else {
        // Local / non-cloud Emby media -> transparent pass-through to Emby!
        return proxy_http_transparent(&state, &upstream, &client_ip, peer_ip, req).await;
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
        return proxy_http_transparent(&state, &upstream, &client_ip, peer_ip, req).await;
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

    if !upstream.api_key.is_empty()
        && let Some(doc) = fetch_emby_items_json(
            state,
            upstream,
            item_id,
            "ProviderIds,SeriesId,SeriesName,ParentIndexNumber,IndexNumber,RunTimeTicks",
            Duration::from_secs(4),
        )
        .await
        && let Some(it) = doc
            .get("Items")
            .and_then(Value::as_array)
            .and_then(|a| a.first())
    {
        populate_segment_meta_from_item(&mut meta, it);
        if meta.item_type.eq_ignore_ascii_case("Episode")
            && !meta.series_id.is_empty()
            && let Some(sdoc) = fetch_emby_items_json(
                state,
                upstream,
                &meta.series_id,
                "ProviderIds",
                Duration::from_secs(4),
            )
            .await
            && let Some(ser) = sdoc
                .get("Items")
                .and_then(Value::as_array)
                .and_then(|a| a.first())
        {
            apply_series_provider_ids(&mut meta, ser);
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

fn can_enqueue_segment_backfill(meta: &SegmentItemMeta) -> bool {
    if meta.item_id.trim().is_empty() {
        return false;
    }
    if meta.can_fetch_external() {
        return true;
    }
    // Audit 5.9: Allow episodes lacking direct Imdb/Tmdb ProviderIds to enter backfill queue
    // with `series_id` populated so `resolve_episode_external_ids` can look up parent Series IDs.
    meta.item_type.eq_ignore_ascii_case("Episode")
        && !meta.series_id.trim().is_empty()
        && meta.season_number > 0
        && meta.episode_number > 0
}

fn enqueue_segment_backfill_nonblocking(
    state: &AppState,
    mut meta: SegmentItemMeta,
    reason: &'static str,
    priority: i64,
) {
    if !can_enqueue_segment_backfill(&meta) {
        return;
    }
    let seg_service = state.services.segments.clone();
    tokio::spawn(async move {
        if !meta.can_fetch_external() && !meta.series_id.trim().is_empty() {
            let detail = EmbyItemDetail {
                id: meta.item_id.clone(),
                name: meta.episode_name.clone(),
                item_type: meta.item_type.clone(),
                series_id: meta.series_id.clone(),
                series_name: meta.series_name.clone(),
                parent_index_number: meta.season_number,
                index_number: meta.episode_number,
                ..Default::default()
            };
            if let Ok(resolved_ids) = seg_service.resolve_episode_external_ids(&detail).await {
                if !resolved_ids.imdb_id.is_empty() {
                    meta.imdb_id = resolved_ids.imdb_id;
                }
                if resolved_ids.tmdb_id > 0 {
                    meta.tmdb_id = resolved_ids.tmdb_id;
                }
                if resolved_ids.tvdb_id > 0 {
                    meta.tvdb_id = resolved_ids.tvdb_id;
                }
                meta.series_key = meta.canonical_series_key();
            }
        }
        let worker = MediaSegmentBackfillWorker::new(seg_service);
        if let Err(e) = worker.enqueue(&meta, reason, priority, false).await {
            debug!(item_id = %meta.item_id, error = %e, "enqueue segment backfill failed");
        }
    });
}

fn spawn_segment_backfill_check(
    state: AppState,
    upstream: UpstreamTarget,
    item_id: String,
    reason: &'static str,
    priority: i64,
) {
    if item_id.trim().is_empty() {
        return;
    }
    tokio::spawn(async move {
        let meta = resolve_segment_item_meta(&state, &upstream, &item_id, None).await;
        if !can_enqueue_segment_backfill(&meta) {
            return;
        }
        if let Ok(resolved) = state.services.segments.resolve_for_item(&meta, &[]).await {
            let needs = resolved.needs_backfill
                || (!meta.can_fetch_external()
                    && resolved.segments.is_empty()
                    && !meta.series_id.trim().is_empty());
            if needs {
                enqueue_segment_backfill_nonblocking(&state, meta, reason, priority);
            }
        }
    });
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
        // P0 #21 / #5.9: Strip If-None-Match / If-Modified-Since so Emby doesn't 304 and bypass injection.
        let out_headers = copy_request_headers_for_upstream(
            headers,
            client_ip,
            &upstream_url,
            true,
            true,
            false,
        );
        match state
            .proxy_http
            .get(&upstream_url)
            .headers(out_headers)
            .timeout(Duration::from_secs(4))
            .send()
            .await
        {
            Ok(resp) => {
                let st = StatusCode::from_u16(resp.status().as_u16())
                    .unwrap_or(StatusCode::BAD_GATEWAY);
                // NEVER swallow upstream 401/403 auth rejections!
                if st == StatusCode::UNAUTHORIZED || st == StatusCode::FORBIDDEN {
                    let rh = resp.headers().clone();
                    let body = resp.bytes().await.unwrap_or_default();
                    return rebuild_buffered_response(st, &rh, body.to_vec());
                }
                if st.is_success() {
                    resp.json::<Value>()
                        .await
                        .unwrap_or_else(|_| json!({ "Items": [] }))
                } else {
                    json!({ "Items": [] })
                }
            }
            Err(_) => json!({ "Items": [] }),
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
            if resolved.needs_backfill {
                enqueue_segment_backfill_nonblocking(state, meta, "playback", 100);
            }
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
    // P0 #21 / #5.9: Strip If-None-Match / If-Modified-Since so Emby doesn't return 304 Not Modified.
    let out_headers = copy_request_headers_for_upstream(
        headers,
        client_ip,
        &upstream_url,
        true,
        true,
        false,
    );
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
    let mut resp_headers = resp.headers().clone();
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
        // Enrich parent Series ProviderIds if this is an Episode with missing external IDs
        if meta.item_type.eq_ignore_ascii_case("Episode") && !meta.can_fetch_external() {
            meta = resolve_segment_item_meta(state, upstream, item_id, uri.query()).await;
        } else {
            meta.series_key = meta.canonical_series_key();
        }
        if let Ok(resolved) = state.services.segments.resolve_for_item(&meta, &[]).await {
            let needs_backfill = resolved.needs_backfill
                || (can_enqueue_segment_backfill(&meta)
                    && !meta.can_fetch_external()
                    && resolved.segments.is_empty());
            if needs_backfill {
                enqueue_segment_backfill_nonblocking(state, meta, "detail_view", 80);
            }
            if inject_emby_chapters(&mut doc, &resolved.segments) {
                injected = true;
            }
        }
    } else if let Some(items) = doc.get_mut("Items").and_then(Value::as_array_mut) {
        // Audit 5.9: Collect all item IDs and warm MediaSegments L1 cache in a SINGLE batched
        // SQL query (`get_segments_batch`), completely eliminating N+1 SQL queries on item lists.
        let item_ids: Vec<String> = items
            .iter()
            .filter_map(|it| it.get("Id").and_then(Value::as_str))
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .collect();
        let batch_segments = if !item_ids.is_empty() {
            state
                .services
                .segments
                .get_segments_batch(&item_ids)
                .await
                .unwrap_or_default()
        } else {
            std::collections::HashMap::new()
        };

        let mut list_backfills_enqueued = 0usize;
        const MAX_LIST_BACKFILLS_PER_REQ: usize = 40;

        for item in items.iter_mut() {
            let mut meta = SegmentItemMeta::default();
            populate_segment_meta_from_item(&mut meta, item);
            if meta.item_id.is_empty() {
                continue;
            }
            if !meta.item_type.is_empty() && !meta.item_type.eq_ignore_ascii_case("Episode") {
                continue;
            }
            meta.series_key = meta.canonical_series_key();
            if let Ok(resolved) = state.services.segments.resolve_for_item(&meta, &[]).await {
                let has_batch_row = batch_segments.contains_key(&meta.item_id);
                let needs_backfill = resolved.needs_backfill
                    || (!has_batch_row
                        && resolved.segments.is_empty()
                        && can_enqueue_segment_backfill(&meta)
                        && !meta.can_fetch_external());
                if needs_backfill && list_backfills_enqueued < MAX_LIST_BACKFILLS_PER_REQ {
                    list_backfills_enqueued += 1;
                    enqueue_segment_backfill_nonblocking(state, meta, "episode_list", 40);
                }
                if inject_emby_chapters(item, &resolved.segments) {
                    injected = true;
                }
            }
        }
    }

    let out = if injected {
        resp_headers.remove(ETAG);
        resp_headers.remove(LAST_MODIFIED);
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
    peer_ip: Option<IpAddr>,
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
    // P0 #2: Preserve client Host for local/HTTP/LAN upstreams, forward Accept-Encoding untouched
    // (paired with `.no_gzip()` on `state.proxy_http`).
    let out_headers = copy_request_headers_for_upstream(
        &client_headers,
        client_ip,
        &upstream_url,
        false,
        false,
        true,
    );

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
                peer_ip,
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
    peer_ip: Option<IpAddr>,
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
    // P0 #2: Only trust X-Forwarded-Proto when peer IP matches configured `trusted_proxies`.
    let proto = resolve_request_scheme(state, client_headers, peer_ip);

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

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Arc;
    use axum::routing::get;
    use hexgate_db::{Database, MediaSegmentRow};
    use tokio::net::TcpListener;
    use tower::ServiceExt;

    #[tokio::test]
    async fn wave13_emby_path_cache_persistent_jellyfin_fallback_and_auth_first_preheat() {
        let items_hits = Arc::new(AtomicUsize::new(0));
        let seen_api_key_in_query = Arc::new(AtomicUsize::new(0));
        let hits_clone = items_hits.clone();
        let query_leak_clone = seen_api_key_in_query.clone();

        // Jellyfin-style upstream: /emby/Items returns 404, /Items succeeds when X-Emby-Token matches
        let mock_jellyfin = axum::Router::new()
            .route(
                "/emby/Items",
                get(|| async { StatusCode::NOT_FOUND }),
            )
            .route(
                "/Items",
                get(move |req: Request| {
                    let hc = hits_clone.clone();
                    let ql = query_leak_clone.clone();
                    async move {
                        hc.fetch_add(1, Ordering::SeqCst);
                        if req
                            .uri()
                            .query()
                            .unwrap_or("")
                            .to_ascii_lowercase()
                            .contains("api_key=")
                        {
                            ql.fetch_add(1, Ordering::SeqCst);
                        }
                        let token = req
                            .headers()
                            .get("x-emby-token")
                            .and_then(|v| v.to_str().ok())
                            .unwrap_or("");
                        if token != "jf-secret" {
                            return StatusCode::UNAUTHORIZED.into_response();
                        }
                        Json(json!({
                            "Items": [{
                                "Id": "jf-item-1",
                                "Path": "http://127.0.0.1:2083/d/pickcode/pc_jf_999/Movie.mkv"
                            }]
                        }))
                        .into_response()
                    }
                }),
            )
            .route(
                "/Users/u1/Items/jf-item-1",
                get(|| async { Json(json!({ "Id": "jf-item-1", "Type": "Movie", "Name": "Demo" })) }),
            );

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(listener, mock_jellyfin).await;
        });

        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        {
            let mut cfg = state.config.write();
            cfg.emby.url = format!("http://{addr}");
            cfg.emby.api_key = "jf-secret".into();
            cfg.emby.extra.insert(
                "detail_preheat_debounce_ms".into(),
                serde_yaml_ng::Value::Number(120.into()),
            );
        }

        let upstream = UpstreamTarget {
            base_url: format!("http://{addr}"),
            api_key: "jf-secret".into(),
        };

        // 1. Auth-first detail preheat: unauthenticated request MUST NOT trigger preheat!
        let app = emby_proxy_router(None).with_state(state.clone());
        let resp_unauth = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/Users/u1/Items/jf-item-1")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(resp_unauth.status(), StatusCode::OK);
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert_eq!(
            items_hits.load(Ordering::SeqCst),
            0,
            "unauthenticated detail request must NOT trigger preheat!"
        );

        // 2. Jellyfin /emby/Items 404 -> falls back to /Items using X-Emby-Token (zero ?api_key= leak)
        let fetched = fetch_emby_item_cloud_source(&state, &upstream, "jf-item-1", None)
            .await
            .expect("Jellyfin /Items fallback should succeed");
        assert_eq!(fetched.to_cache_string(), "pc:115:pc_jf_999");
        assert_eq!(items_hits.load(Ordering::SeqCst), 1);
        assert_eq!(
            seen_api_key_in_query.load(Ordering::SeqCst),
            0,
            "must send X-Emby-Token header and NEVER leak ?api_key= in query string"
        );

        // Allow async upsert_emby_path_cache task to commit to SQLite
        tokio::time::sleep(Duration::from_millis(80)).await;
        assert_eq!(
            state
                .store
                .get_emby_path_cache("jf-item-1")
                .await
                .unwrap()
                .as_deref(),
            Some("pc:115:pc_jf_999")
        );

        // 3. Clear memory cache -> lookup_cached_emby_source_persistent recovers from SQLite without upstream call!
        state.emby_source_cache.clear();
        let recovered = lookup_cached_emby_source_persistent(&state, "jf-item-1", None)
            .await
            .expect("should recover from persistent emby_path_cache");
        assert_eq!(recovered.to_cache_string(), "pc:115:pc_jf_999");
        assert_eq!(items_hits.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    async fn wave13_batched_media_segments_preserves_401_and_enqueues_series_id_backfill() {
        let mock_emby = axum::Router::new()
            .route(
                "/emby/Shows/ser-99/Episodes",
                get(|req: Request| async move {
                    if req.headers().get("x-emby-token").is_none() {
                        return (StatusCode::UNAUTHORIZED, "missing token").into_response();
                    }
                    Json(json!({
                        "Items": [
                            {
                                "Id": "ep-1",
                                "Type": "Episode",
                                "Name": "Pilot",
                                "SeriesId": "ser-99",
                                "SeriesName": "TestShow",
                                "ParentIndexNumber": 1,
                                "IndexNumber": 1,
                                "Chapters": []
                            },
                            {
                                "Id": "ep-2",
                                "Type": "Episode",
                                "Name": "Episode Two",
                                "SeriesId": "ser-99",
                                "SeriesName": "TestShow",
                                "ParentIndexNumber": 1,
                                "IndexNumber": 2,
                                "Chapters": []
                            }
                        ]
                    }))
                    .into_response()
                }),
            )
            .route(
                "/emby/MediaSegments/ep-1",
                get(|| async { (StatusCode::UNAUTHORIZED, "unauthorized").into_response() }),
            );

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(listener, mock_emby).await;
        });

        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        {
            let mut cfg = state.config.write();
            cfg.emby.url = format!("http://{addr}");
            cfg.emby.media_segments.enabled = true;
            cfg.emby.media_segments.merge_chapters = true;
        }
        state.sync_runtime_from_config().unwrap();

        // Seed cached intro segment for ep-1 ONLY; leave ep-2 uncached & without direct Imdb/Tmdb IDs
        let now = chrono::Utc::now().to_rfc3339();
        state
            .store
            .upsert_media_segment(&MediaSegmentRow {
                id: 0,
                item_id: "ep-1".into(),
                segment_type: "intro".into(),
                series_id: "ser-99".into(),
                series_key: "emby:ser-99".into(),
                series_name: "TestShow".into(),
                episode_name: "Pilot".into(),
                imdb_id: String::new(),
                tmdb_id: 0,
                season_number: 1,
                episode_number: 1,
                start_ms: 10_000,
                end_ms: 95_000,
                source: "introdb".into(),
                confidence: 0.95,
                status: "ok".into(),
                anomaly_reason: String::new(),
                checked_at: now.clone(),
                created_at: now.clone(),
                updated_at: now,
            })
            .await
            .unwrap();

        let app = emby_proxy_router(None).with_state(state.clone());

        // 1. Upstream 401 on /MediaSegments/{id} & /Shows/.../Episodes MUST NOT be swallowed!
        let r_401_seg = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/emby/MediaSegments/ep-1")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(r_401_seg.status(), StatusCode::UNAUTHORIZED);

        let r_401_list = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/emby/Shows/ser-99/Episodes")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(r_401_list.status(), StatusCode::UNAUTHORIZED);

        // 2. Authenticated episode list injects ep-1 Chapters via batched lookup AND enqueues ep-2 with series_id!
        let r_list = app
            .oneshot(
                Request::builder()
                    .uri("/emby/Shows/ser-99/Episodes")
                    .header("X-Emby-Token", "valid-tok")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(r_list.status(), StatusCode::OK);
        assert_eq!(
            r_list.headers().get("x-hexgate-chapters-injected").unwrap(),
            "1"
        );
        let bytes = axum::body::to_bytes(r_list.into_body(), 65536).await.unwrap();
        let doc: Value = serde_json::from_slice(&bytes).unwrap();
        let ep1_chapters = doc["Items"][0]["Chapters"].as_array().unwrap();
        assert!(
            ep1_chapters
                .iter()
                .any(|c| c.get("MarkerType").and_then(Value::as_str) == Some("IntroStart")),
            "ep-1 should have IntroStart injected"
        );

        // Wait briefly for non-blocking backfill enqueue of ep-2 (which had NO direct Imdb/Tmdb ProviderIds)
        tokio::time::sleep(Duration::from_millis(80)).await;
        let queued: Option<(String, String)> = sqlx::query_as(
            "SELECT item_id, series_id FROM segment_backfill_queue WHERE item_id = 'ep-2' LIMIT 1",
        )
        .fetch_optional(state.store.pool())
        .await
        .unwrap();
        assert_eq!(
            queued,
            Some(("ep-2".to_owned(), "ser-99".to_owned())),
            "episode without direct ProviderIds must enqueue backfill WITH series_id!"
        );
    }

    #[tokio::test]
    async fn wave13_websocket_forwards_subprotocol_and_close_frame() {
        use tokio_tungstenite::tungstenite::handshake::server::{Request as WsReq, Response as WsResp};

        // Upstream WS server negotiating subprotocol "emby-v1" and closing with custom code 4001 + reason
        let up_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let up_addr = up_listener.local_addr().unwrap();
        tokio::spawn(async move {
            if let Ok((stream, _)) = up_listener.accept().await {
                let ws = tokio_tungstenite::accept_hdr_async(
                    stream,
                    |req: &WsReq, mut resp: WsResp| {
                        if req.headers().contains_key("sec-websocket-protocol") {
                            resp.headers_mut().insert(
                                "sec-websocket-protocol",
                                "emby-v1".parse().unwrap(),
                            );
                        }
                        Ok(resp)
                    },
                )
                .await
                .unwrap();
                let (mut tx, mut rx) = ws.split();
                if let Some(Ok(TungMsg::Text(msg))) = rx.next().await {
                    let _ = tx.send(TungMsg::Text(format!("echo:{msg}").into())).await;
                }
                let _ = tx
                    .send(TungMsg::Close(Some(TungCloseFrame {
                        code: TungCloseCode::from(4001u16),
                        reason: "session_revoked".into(),
                    })))
                    .await;
            }
        });

        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        state.config.write().emby.url = format!("http://{up_addr}");

        let proxy_app = emby_proxy_router(None).with_state(state);
        let proxy_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let proxy_addr = proxy_listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(proxy_listener, proxy_app).await;
        });

        let mut req = format!("ws://{proxy_addr}/embywebsocket")
            .into_client_request()
            .unwrap();
        req.headers_mut()
            .insert("sec-websocket-protocol", "other-proto, emby-v1".parse().unwrap());

        let (mut client_ws, resp) = tokio_tungstenite::connect_async(req).await.unwrap();
        assert_eq!(
            resp.headers()
                .get("sec-websocket-protocol")
                .and_then(|v| v.to_str().ok()),
            Some("emby-v1"),
            "proxy must negotiate upstream Sec-WebSocket-Protocol"
        );

        client_ws.send(TungMsg::Text("ping".into())).await.unwrap();
        match client_ws.next().await.unwrap().unwrap() {
            TungMsg::Text(t) => assert_eq!(t.as_str(), "echo:ping"),
            other => panic!("expected echo text, got {other:?}"),
        }
        match client_ws.next().await.unwrap().unwrap() {
            TungMsg::Close(Some(cf)) => {
                assert_eq!(u16::from(cf.code), 4001);
                assert_eq!(cf.reason.as_str(), "session_revoked");
            }
            other => panic!("expected CloseFrame(4001, session_revoked), got {other:?}"),
        }
    }
}
