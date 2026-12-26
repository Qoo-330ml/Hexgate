//! Native Axum 302 Redirect Engine & Streaming Proxy (replaces Go Caddy + `redir302` plugin):
//! - Authenticated 302 redirects & streaming proxy for `/d/pickcode/{pick_code}/{*name}`,
//!   `/d/{storage}/{*path}`, `/strm/api/302`, `/api/v1/resolve`, and `/api/v1/hls/{pick_code}`
//! - Full Emby `PlaybackRouteContext` V2 4-tier routing via `Pool115::resolve_download_with_context`
//! - Stage 2E `PlaybackStateService` 8s lease + 3x reopen / repeated-Range forced direct-link refresh
//! - `StreamModeProxy` with full `res.headers` passthrough, `Content-Disposition`, `Vary: User-Agent`,
//!   Range forwarding, and cross-origin credential stripping
//! - `CdnOutboundGuard` (3 QPS / max 3 concurrent per URL + 403 `pmt` / expired-signature self-heal retry)
//! - `DeviceReadSlotGuard` (per-account concurrent stream slot limiting with 45s idle TTL)

use std::collections::HashMap;
use std::future::Future;
use std::net::{IpAddr, SocketAddr};
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{Duration, Instant};

use axum::body::Body;
use axum::extract::{ConnectInfo, FromRequestParts, Path, Query, State};
use axum::http::header::{
    ACCEPT_RANGES, CACHE_CONTROL, CONTENT_DISPOSITION, CONTENT_LENGTH, CONTENT_RANGE, CONTENT_TYPE,
    LOCATION, RANGE, USER_AGENT, VARY,
};
use axum::http::request::Parts;
use axum::http::{HeaderMap, HeaderName, HeaderValue, Method, StatusCode, Uri};
use axum::response::{IntoResponse, Response};
use axum::Json;
use bytes::Bytes;
use dashmap::DashMap;
use hexgate_core::trusted_proxy::{is_ip_trusted, parse_trusted_proxy_prefixes};
use hexgate_core::{StreamRequest, StreamResolution};
use hexgate_db::{
    ApiRequestLogEntry, PlaybackStatEvent, BINDING_GENERATION_GLOBAL_SCOPE,
};
use hexgate_p115::{Open115Client, PlaybackRouteContext};
use parking_lot::Mutex;
use reqwest::Url;
use serde::{Deserialize, Serialize};
use serde_json::json;
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use tracing::warn;

use crate::auth::{
    extract_client_ip_from_peer, verify_playback_auth, PlaybackAuthIdentity, PlaybackAuthRejection,
};
use crate::state::AppState;

const CDN_OUTBOUND_QPS: f64 = 3.0;
const CDN_OUTBOUND_BURST: f64 = 3.0;
const CDN_PER_URL_CONCURRENCY: usize = 3;
const CDN_GUARD_MAX_SLOTS: usize = 4096;
const CDN_FAILURE_BODY_PEEK: usize = 4096;
const CDN_TRANSIENT_RETRY_DELAY: Duration = Duration::from_millis(300);
const DEFAULT_READ_SLOT_IDLE_TTL: Duration = Duration::from_secs(45);
const MAX_PROXY_REDIRECTS: usize = 10;

// =============================================================================
// CdnOutboundGuard & DeviceReadSlotGuard (Go `redir302_cdn_guard.go` parity)
// =============================================================================

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CdnFailureKind {
    None,
    TransientPmt,
    StaleLink,
}

/// Classify a CDN 403 response body matching 115 CDN failure semantics (`pmt` vs expired/invalid signature).
pub fn classify_cdn_403(body: &[u8]) -> CdnFailureKind {
    let text = String::from_utf8_lossy(body).to_ascii_lowercase();
    if text.contains("pmt") {
        CdnFailureKind::TransientPmt
    } else if text.contains("invalid signature") || text.contains("request expired") {
        CdnFailureKind::StaleLink
    } else {
        CdnFailureKind::None
    }
}

struct TokenBucket {
    rate: f64,
    burst: f64,
    tokens: f64,
    last: Instant,
}

impl TokenBucket {
    fn new(rate: f64, burst: f64) -> Self {
        Self {
            rate: rate.max(0.1),
            burst: burst.max(1.0),
            tokens: burst.max(1.0),
            last: Instant::now(),
        }
    }

    fn take_or_wait_duration(&mut self) -> Duration {
        let now = Instant::now();
        let elapsed = now.saturating_duration_since(self.last).as_secs_f64();
        self.tokens = (self.tokens + elapsed * self.rate).min(self.burst);
        self.last = now;
        if self.tokens >= 1.0 {
            self.tokens -= 1.0;
            Duration::ZERO
        } else {
            let missing = 1.0 - self.tokens;
            let wait = Duration::from_secs_f64(missing / self.rate);
            self.tokens = 0.0;
            self.last = now + wait;
            wait
        }
    }
}

/// Outbound CDN proxy shaper: global 3 QPS token bucket + max 3 concurrent requests per URL.
pub struct CdnOutboundGuard {
    bucket: tokio::sync::Mutex<TokenBucket>,
    per_url_limit: usize,
    url_slots: DashMap<String, Arc<Semaphore>>,
    transient_retry_delay: Duration,
}

impl Default for CdnOutboundGuard {
    fn default() -> Self {
        Self::new(
            CDN_OUTBOUND_QPS,
            CDN_OUTBOUND_BURST,
            CDN_PER_URL_CONCURRENCY,
        )
    }
}

impl CdnOutboundGuard {
    pub fn new(qps: f64, burst: f64, per_url_limit: usize) -> Self {
        Self {
            bucket: tokio::sync::Mutex::new(TokenBucket::new(qps, burst)),
            per_url_limit: per_url_limit.max(1),
            url_slots: DashMap::new(),
            transient_retry_delay: CDN_TRANSIENT_RETRY_DELAY,
        }
    }

    pub fn with_transient_delay(mut self, delay: Duration) -> Self {
        self.transient_retry_delay = delay;
        self
    }

    pub fn transient_retry_delay(&self) -> Duration {
        self.transient_retry_delay
    }

    fn semaphore_for(&self, key: &str) -> Arc<Semaphore> {
        if let Some(sem) = self.url_slots.get(key) {
            return sem.value().clone();
        }
        if self.url_slots.len() >= CDN_GUARD_MAX_SLOTS {
            let limit = self.per_url_limit;
            self.url_slots
                .retain(|_, sem| sem.available_permits() < limit);
        }
        self.url_slots
            .entry(key.to_owned())
            .or_insert_with(|| Arc::new(Semaphore::new(self.per_url_limit)))
            .value()
            .clone()
    }

    /// Wait for the global QPS limiter and acquire a per-URL concurrency permit.
    pub async fn acquire(&self, url_key: &str) -> Option<OwnedSemaphorePermit> {
        let wait = {
            let mut bucket = self.bucket.lock().await;
            bucket.take_or_wait_duration()
        };
        if !wait.is_zero() {
            tokio::time::sleep(wait).await;
        }
        let sem = self.semaphore_for(url_key);
        sem.acquire_owned().await.ok()
    }
}

/// Per-account concurrent read-slot guard (`max_read_slots`, 45s idle TTL per stream key).
/// Concurrent Range requests from the same `(source, client_ip, user_agent)` share a single slot.
pub struct DeviceReadSlotGuard {
    max_slots: Mutex<usize>,
    idle_ttl: Duration,
    slots: Mutex<HashMap<String, HashMap<String, Instant>>>,
}

impl DeviceReadSlotGuard {
    pub fn new(max_slots: usize) -> Self {
        Self::with_idle_ttl(max_slots, DEFAULT_READ_SLOT_IDLE_TTL)
    }

    pub fn with_idle_ttl(max_slots: usize, idle_ttl: Duration) -> Self {
        Self {
            max_slots: Mutex::new(max_slots),
            idle_ttl: if idle_ttl.is_zero() {
                DEFAULT_READ_SLOT_IDLE_TTL
            } else {
                idle_ttl
            },
            slots: Mutex::new(HashMap::new()),
        }
    }

    pub fn set_max_slots(&self, max_slots: usize) {
        *self.max_slots.lock() = max_slots;
    }

    pub fn acquire(&self, account: &str, stream_key: &str) -> bool {
        let limit = *self.max_slots.lock();
        if limit == 0 {
            return true;
        }
        let acct = {
            let a = account.trim();
            if a.is_empty() { "_default" } else { a }
        };
        let sk = stream_key.trim();
        if sk.is_empty() {
            return true;
        }
        let now = Instant::now();
        let mut all = self.slots.lock();
        let map = all.entry(acct.to_owned()).or_default();
        map.retain(|_, exp| now < *exp);
        if map.contains_key(sk) {
            map.insert(sk.to_owned(), now + self.idle_ttl);
            return true;
        }
        if map.len() >= limit {
            return false;
        }
        map.insert(sk.to_owned(), now + self.idle_ttl);
        true
    }
}

// =============================================================================
// Query / Response DTOs & Trusted-Proxy Compatibility Helpers
// =============================================================================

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

/// Check whether `peer_ip` matches any configured trusted proxy entry via `hexgate_core::trusted_proxy`.
pub fn ip_matches_trusted_proxies(peer_ip: IpAddr, trusted_proxies: &[String]) -> bool {
    let (prefixes, _) = parse_trusted_proxy_prefixes(trusted_proxies);
    is_ip_trusted(peer_ip, &prefixes)
}

/// Extract the true client IP strictly via `hexgate_core::trusted_proxy::resolve_client_ip`.
pub fn extract_client_ip(
    peer_ip: Option<IpAddr>,
    headers: &HeaderMap,
    trusted_proxies: &[String],
) -> String {
    extract_client_ip_from_peer(trusted_proxies, headers, peer_ip)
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

/// Build an RFC 5987 safe `Content-Disposition` header preserving UTF-8 filenames.
pub fn build_content_disposition(file_name: &str) -> String {
    let clean = file_name.trim().replace(['\r', '\n', '"', '\\'], "_");
    let ascii_fallback: String = clean
        .chars()
        .map(|c| if c.is_ascii() && !c.is_control() { c } else { '_' })
        .collect();
    let encoded = urlencoding::encode(&clean);
    format!("inline; filename=\"{ascii_fallback}\"; filename*=UTF-8''{encoded}")
}

/// Embedded fallback expired-account notice MP4 (matching Go `//go:embed expired_notice.mp4`).
pub const EMBEDDED_EXPIRED_NOTICE_MP4: &[u8] = include_bytes!("../assets/expired_notice.mp4");

/// Report whether serving the expired/banned notice video is enabled (P0 #5: defaults to `true`,
/// disabled ONLY when explicitly configured `expired_notice_enabled: false`).
pub fn is_expired_notice_enabled(state: &AppState) -> bool {
    let cfg = state.config.read();
    for map in [&cfg.emby.extra, &cfg.system.extra, &cfg.server.extra] {
        if let Some(val) = map.get("expired_notice_enabled") {
            if let Some(b) = val.as_bool() {
                return b;
            }
            if let Some(s) = val.as_str() {
                let low = s.trim().to_ascii_lowercase();
                if matches!(low.as_str(), "false" | "0" | "off" | "no") {
                    return false;
                }
                if matches!(low.as_str(), "true" | "1" | "on" | "yes") {
                    return true;
                }
            }
        }
    }
    true
}

/// Determine whether a resolved playback stream MUST be proxied through Hexgate instead of 302 redirected:
/// - Non-`User-Agent` upstream headers (`Authorization`, `Cookie`, `Referer`, etc.) OR an upstream
///   pinned `User-Agent` differing from the client's `User-Agent` (`requires_proxy_for_client_ua`)
/// - Or plugin instance explicitly configured with `stream_mode == "proxy"`
///
/// P0 #1: NEVER forces proxy mode merely because `res.headers` contains a matching `User-Agent`!
pub fn should_proxy_stream(
    state: &AppState,
    storage: &str,
    res: &StreamResolution,
    client_ua: &str,
) -> bool {
    if res.requires_proxy_for_client_ua(client_ua) {
        return true;
    }
    if state
        .storage_stream_mode(storage)
        .is_some_and(|m| m.eq_ignore_ascii_case("proxy"))
    {
        return true;
    }
    if !res.account_name.is_empty()
        && state
            .storage_stream_mode(&res.account_name)
            .is_some_and(|m| m.eq_ignore_ascii_case("proxy"))
    {
        return true;
    }
    false
}

fn is_hop_by_hop_header(name: &str) -> bool {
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

fn is_credential_header(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    matches!(
        lower.as_str(),
        "cookie"
            | "authorization"
            | "proxy-authorization"
            | "x-api-key"
            | "x-emby-token"
            | "x-emby-authorization"
    ) || lower.contains("token")
}

fn is_115_cdn_host(raw_url: &str) -> bool {
    let Ok(u) = Url::parse(raw_url.trim()) else {
        return false;
    };
    let Some(host) = u.host_str() else {
        return false;
    };
    let h = host.trim_end_matches('.').to_ascii_lowercase();
    matches!(h.as_str(), "115.com" | "115cdn.com" | "115cdn.net")
        || h.ends_with(".115.com")
        || h.ends_with(".115cdn.com")
        || h.ends_with(".115cdn.net")
}

fn same_origin(a: &Url, b: &Url) -> bool {
    a.scheme().eq_ignore_ascii_case(b.scheme())
        && a.host_str()
            .unwrap_or("")
            .eq_ignore_ascii_case(b.host_str().unwrap_or(""))
        && a.port_or_known_default() == b.port_or_known_default()
}

fn apply_outbound_stream_headers(
    out: &mut HeaderMap,
    client_headers: &HeaderMap,
    res_headers: &HashMap<String, String>,
    target_url: &str,
) {
    let mut has_auth = false;
    let mut has_ua = false;
    let mut has_referer = false;

    for (k, v) in res_headers {
        let trimmed_v = v.trim();
        if trimmed_v.is_empty() {
            continue;
        }
        if k.eq_ignore_ascii_case("authorization") {
            has_auth = true;
        }
        if k.eq_ignore_ascii_case("user-agent") {
            has_ua = true;
        }
        if k.eq_ignore_ascii_case("referer") {
            has_referer = true;
        }
        if let (Ok(hk), Ok(hv)) = (
            HeaderName::from_bytes(k.as_bytes()),
            HeaderValue::from_str(trimmed_v),
        ) {
            out.insert(hk, hv);
        }
    }

    if !has_auth && is_115_cdn_host(target_url) {
        if !has_ua {
            out.insert(
                USER_AGENT,
                HeaderValue::from_static("Mozilla/5.0 115disk/30.5.1"),
            );
        }
        if !has_referer {
            out.insert(
                HeaderName::from_static("referer"),
                HeaderValue::from_static("https://115.com/"),
            );
        }
    } else if !has_ua
        && let Some(ua) = client_headers.get(USER_AGENT)
    {
        out.insert(USER_AGENT, ua.clone());
    }

    // Forward Range & conditional headers from the media player
    for fwd in ["range", "if-range", "if-modified-since", "if-none-match"] {
        if let Some(val) = client_headers.get(fwd) {
            out.insert(HeaderName::from_static(fwd), val.clone());
        }
    }
}

/// Follow up to `MAX_PROXY_REDIRECTS` redirects while stripping credential headers on cross-origin hops.
async fn send_with_credential_safe_redirects(
    client: &reqwest::Client,
    method: &Method,
    initial_url: &str,
    initial_headers: HeaderMap,
) -> std::result::Result<reqwest::Response, reqwest::Error> {
    let mut current_url = Url::parse(initial_url).unwrap_or_else(|_| {
        Url::parse("http://invalid.local").expect("static fallback url")
    });
    let mut headers = initial_headers;
    let req_method = reqwest::Method::from_bytes(method.as_str().as_bytes())
        .unwrap_or(reqwest::Method::GET);

    for hop in 0..=MAX_PROXY_REDIRECTS {
        let resp = client
            .request(req_method.clone(), current_url.clone())
            .headers(headers.clone())
            .send()
            .await?;

        let status = resp.status();
        if !status.is_redirection() || hop == MAX_PROXY_REDIRECTS {
            return Ok(resp);
        }
        let Some(loc) = resp
            .headers()
            .get(LOCATION)
            .and_then(|v| v.to_str().ok())
            .map(str::trim)
            .filter(|s| !s.is_empty())
        else {
            return Ok(resp);
        };
        let Ok(next_url) = current_url.join(loc) else {
            return Ok(resp);
        };
        if !same_origin(&current_url, &next_url) {
            let to_remove: Vec<HeaderName> = headers
                .keys()
                .filter(|k| is_credential_header(k.as_str()))
                .cloned()
                .collect();
            for k in to_remove {
                headers.remove(k);
            }
        }
        current_url = next_url;
    }

    client
        .request(req_method, current_url)
        .headers(headers)
        .send()
        .await
}

/// Stream an upstream URL through Axum with `CdnOutboundGuard` rate/concurrency shaping,
/// full `res.headers` forwarding, cross-origin credential stripping, `insecure_tls` support,
/// and single self-healing retry on 403 `pmt` / `invalid signature` / `request expired`.
pub async fn stream_proxy_response<F, Fut>(
    state: &AppState,
    storage: &str,
    method: &Method,
    client_headers: &HeaderMap,
    initial_res: &StreamResolution,
    mut refresh_fn: Option<F>,
) -> Response
where
    F: FnMut() -> Fut,
    Fut: Future<Output = Option<StreamResolution>>,
{
    let mut current_url = initial_res.url.clone();
    let mut current_headers = initial_res.headers.clone();
    let mut file_name = initial_res.file_name.clone();
    let mut refreshed = false;

    let use_insecure_tls = state.drivers.driver_insecure_tls(storage)
        || (!initial_res.account_name.is_empty()
            && state.drivers.driver_insecure_tls(&initial_res.account_name));
    let http_client = if use_insecure_tls {
        &state.cdn_http_insecure
    } else {
        &state.cdn_http
    };

    let mut _permit = match state.cdn_guard.acquire(&current_url).await {
        Some(p) => p,
        None => {
            return (
                StatusCode::SERVICE_UNAVAILABLE,
                Json(json!({ "error": "CDN proxy outbound guard busy" })),
            )
                .into_response();
        }
    };

    let mut final_resp: Option<reqwest::Response> = None;
    let mut peeked_403_body: Option<Vec<u8>> = None;

    for attempt in 0..2 {
        let mut out_headers = HeaderMap::new();
        apply_outbound_stream_headers(
            &mut out_headers,
            client_headers,
            &current_headers,
            &current_url,
        );

        let resp = match send_with_credential_safe_redirects(
            http_client,
            method,
            &current_url,
            out_headers,
        )
        .await
        {
            Ok(r) => r,
            Err(e) => {
                warn!(error = %e, "upstream stream proxy request failed");
                return (
                    StatusCode::BAD_GATEWAY,
                    Json(json!({ "error": format!("upstream proxy error: {e}") })),
                )
                    .into_response();
            }
        };

        if resp.status() != StatusCode::FORBIDDEN {
            final_resp = Some(resp);
            peeked_403_body = None;
            break;
        }

        // 403 Forbidden: peek up to 4 KiB to classify `pmt` vs `invalid signature` / `request expired`
        let mut resp = resp;
        let mut peek = Vec::with_capacity(512);
        while let Ok(Some(chunk)) = resp.chunk().await {
            let remain = CDN_FAILURE_BODY_PEEK.saturating_sub(peek.len());
            if remain == 0 {
                break;
            }
            let take = chunk.len().min(remain);
            peek.extend_from_slice(&chunk[..take]);
            if peek.len() >= CDN_FAILURE_BODY_PEEK {
                break;
            }
        }

        let failure_kind = classify_cdn_403(&peek);
        if attempt == 0 && failure_kind != CdnFailureKind::None {
            // Evict cached URLs before self-healing retry
            if initial_res.driver_type.eq_ignore_ascii_case("115") {
                state.pool115.invalidate_all();
            }
            if let Some(ref mut refresh) = refresh_fn
                && !refreshed
                && let Some(fresh) = refresh().await
                && !fresh.url.is_empty()
            {
                current_url = fresh.url;
                current_headers = fresh.headers;
                if !fresh.file_name.is_empty() {
                    file_name = fresh.file_name;
                }
                refreshed = true;
                drop(_permit);
                match state.cdn_guard.acquire(&current_url).await {
                    Some(p) => _permit = p,
                    None => {
                        return (
                            StatusCode::SERVICE_UNAVAILABLE,
                            Json(json!({ "error": "CDN proxy outbound guard busy" })),
                        )
                            .into_response();
                    }
                }
            }
            if failure_kind == CdnFailureKind::TransientPmt {
                let delay = state.cdn_guard.transient_retry_delay();
                if !delay.is_zero() {
                    tokio::time::sleep(delay).await;
                }
            }
            warn!(
                ?failure_kind,
                refreshed,
                "upstream CDN returned 403; evicted cache and executing single self-heal retry"
            );
            continue;
        }

        final_resp = Some(resp);
        peeked_403_body = Some(peek);
        break;
    }

    let Some(resp) = final_resp else {
        return (
            StatusCode::BAD_GATEWAY,
            Json(json!({ "error": "no upstream response" })),
        )
            .into_response();
    };

    let status = StatusCode::from_u16(resp.status().as_u16()).unwrap_or(StatusCode::BAD_GATEWAY);
    let mut builder = Response::builder().status(status);
    if let Some(hdrs) = builder.headers_mut() {
        for (k, v) in resp.headers() {
            if is_hop_by_hop_header(k.as_str()) {
                continue;
            }
            hdrs.append(k.clone(), v.clone());
        }
        hdrs.insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
        hdrs.insert(VARY, HeaderValue::from_static("User-Agent"));
        if !file_name.is_empty()
            && let Ok(cd) = HeaderValue::from_str(&build_content_disposition(&file_name))
        {
            hdrs.insert(CONTENT_DISPOSITION, cd);
        }
        hdrs.insert("x-hexgate-stream-mode", HeaderValue::from_static("proxy"));
        if refreshed {
            hdrs.insert("x-hexgate-self-healed", HeaderValue::from_static("1"));
        }
    }

    if let Some(body_bytes) = peeked_403_body {
        builder
            .body(Body::from(body_bytes))
            .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
    } else if *method == Method::HEAD {
        builder
            .body(Body::empty())
            .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
    } else {
        // Hold `_permit` alive until the streamed response body finishes!
        let permit_holder = _permit;
        let stream = futures_util::stream::unfold(
            (resp.bytes_stream(), permit_holder),
            |(mut inner, permit)| async move {
                use futures_util::StreamExt as _;
                match inner.next().await {
                    Some(item) => Some((item, (inner, permit))),
                    None => {
                        drop(permit);
                        None
                    }
                }
            },
        );
        builder
            .body(Body::from_stream(stream))
            .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
    }
}

// =============================================================================
// Core Stream Resolution with V2 Emby Context & PlaybackState Lease
// =============================================================================

pub(crate) fn compute_source_key(storage: &str, path: &str, pick_code: Option<&str>) -> String {
    if let Some(pc) = pick_code.map(str::trim).filter(|s| !s.is_empty()) {
        return format!("pickcode:{pc}");
    }
    let norm = hexgate_core::normalize_cloud_path(path);
    if !storage.is_empty() && !storage.eq_ignore_ascii_case("115") {
        format!("storage:{}:{norm}", storage.trim())
    } else {
        norm
    }
}

pub(crate) async fn resolve_source_with_context(
    state: &AppState,
    storage: &str,
    path: &str,
    pick_code: Option<String>,
    route_ctx: &PlaybackRouteContext,
    force_refresh: bool,
) -> Result<StreamResolution, (StatusCode, String)> {
    let client_ip = route_ctx.client_ip.clone();
    let user_agent = if route_ctx.user_agent.trim().is_empty() {
        "Mozilla/5.0".to_owned()
    } else {
        route_ctx.user_agent.clone()
    };

    let is_115 = storage.is_empty() || storage.eq_ignore_ascii_case("115");

    // P0 #15: Use real SQLite binding generation high-water mark instead of hardcoded `0`.
    let binding_gen = if is_115 && !path.is_empty() {
        state
            .store
            .get_binding_generation(BINDING_GENERATION_GLOBAL_SCOPE)
            .await
            .unwrap_or(1)
            .max(1)
    } else {
        1
    };

    // 1. Direct 115 pool resolution via Stage 2A `resolve_download_with_context`
    let mut resolved_pc = pick_code.filter(|s| !s.trim().is_empty());
    if resolved_pc.is_none() && is_115 && !path.is_empty() {
        let normalized = hexgate_core::normalize_cloud_path(path);
        if let Ok(Some(pc)) = state
            .store
            .get_pickcode_by_path(&normalized, binding_gen)
            .await
        {
            resolved_pc = Some(pc);
        }
    }

    if let Some(pc) = resolved_pc {
        let req = StreamRequest {
            path: path.to_owned(),
            pick_code: Some(pc),
            user_agent,
            client_ip,
            force_refresh,
        };
        return state
            .pool115
            .resolve_download_with_context(&req, route_ctx)
            .await
            .map_err(|e| match e {
                hexgate_core::HexError::NotFound(_) => (StatusCode::NOT_FOUND, e.to_string()),
                hexgate_core::HexError::RateLimited(_) => {
                    (StatusCode::TOO_MANY_REQUESTS, e.to_string())
                }
                _ => (StatusCode::BAD_GATEWAY, e.to_string()),
            });
    }

    // 1b. Cold 115 path miss: use `Pool115::resolve_path_stream_with_context` and backfill SQLite
    if is_115 && !path.is_empty() && state.pool115.primary_driver().is_some() {
        let normalized = hexgate_core::normalize_cloud_path(path);
        let req = StreamRequest {
            path: normalized.clone(),
            pick_code: None,
            user_agent,
            client_ip,
            force_refresh,
        };
        return match state
            .pool115
            .resolve_path_stream_with_context(&req, route_ctx)
            .await
        {
            Ok((res, maybe_file)) => {
                let pc_to_cache = maybe_file
                    .as_ref()
                    .map(|f| f.pick_code.as_str())
                    .filter(|s| !s.is_empty())
                    .unwrap_or(res.pick_code.as_str());
                if !pc_to_cache.is_empty() {
                    let _ = state
                        .store
                        .upsert_path_pickcodes_batch(
                            &[(normalized, pc_to_cache.to_owned())],
                            binding_gen,
                        )
                        .await;
                }
                Ok(res)
            }
            Err(hexgate_core::HexError::NotFound(msg)) => Err((StatusCode::NOT_FOUND, msg)),
            Err(hexgate_core::HexError::RateLimited(msg)) => {
                Err((StatusCode::TOO_MANY_REQUESTS, msg))
            }
            Err(e) => Err((StatusCode::BAD_GATEWAY, e.to_string())),
        };
    }

    // 2. Non-115 registered VFS driver (123pan, alipan, cloud189, guangyapan, openlist, webdav, local)
    let driver_name = if storage.is_empty() { "115" } else { storage };
    let driver = state.drivers.get(driver_name).ok_or_else(|| {
        (
            StatusCode::NOT_FOUND,
            format!("storage driver not found: {driver_name}"),
        )
    })?;

    let normalized = hexgate_core::normalize_cloud_path(path);
    let file = {
        let trimmed = normalized.trim_end_matches('/');
        let resolved_via_parent = if let Some((parent_raw, file_name)) = trimmed.rsplit_once('/')
            && !file_name.is_empty()
        {
            let parent_path = if parent_raw.is_empty() {
                "/"
            } else {
                parent_raw
            };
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
        file_name: if dl.file_name.is_empty() {
            file.name
        } else {
            dl.file_name
        },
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
    resp.headers_mut()
        .insert(VARY, HeaderValue::from_static("User-Agent"));
    if !res.file_name.is_empty()
        && let Ok(cd) = HeaderValue::from_str(&build_content_disposition(&res.file_name))
    {
        resp.headers_mut().insert(CONTENT_DISPOSITION, cd);
    }
    if let Ok(trace) = HeaderValue::from_str(&res.trace) {
        resp.headers_mut().insert("x-hexgate-trace", trace);
    }
    resp.headers_mut().insert(
        "x-hexgate-cache",
        HeaderValue::from_static(if res.cache_hit { "HIT" } else { "MISS" }),
    );
    resp
}

fn log_redirect(
    state: &AppState,
    method: &str,
    url: &str,
    client_ip: &str,
    start: Instant,
    res: &Result<StreamResolution, (StatusCode, String)>,
) {
    let duration_ms = start.elapsed().as_millis() as i64;
    let (status_code, is_success, driver_type, account_name, error_msg) = match res {
        Ok(ok) => (
            302,
            true,
            ok.driver_type.clone(),
            ok.account_name.clone(),
            String::new(),
        ),
        Err((code, msg)) => (
            code.as_u16() as i64,
            false,
            "unknown".into(),
            String::new(),
            msg.clone(),
        ),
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

fn rejection_to_response(rej: PlaybackAuthRejection) -> Response {
    match rej {
        PlaybackAuthRejection::Unauthorized(msg) => (
            StatusCode::UNAUTHORIZED,
            Json(json!({ "error": msg, "code": "unauthorized" })),
        )
            .into_response(),
        PlaybackAuthRejection::Forbidden(msg) => (
            StatusCode::FORBIDDEN,
            Json(json!({ "error": msg, "code": "forbidden" })),
        )
            .into_response(),
        PlaybackAuthRejection::Expired {
            user_id,
            user_name,
            reason,
        } => (
            StatusCode::FORBIDDEN,
            Json(json!({
                "error": "账号已到期，禁止播放",
                "code": "expired",
                "user_id": user_id,
                "user_name": user_name,
                "reason": reason,
            })),
        )
            .into_response(),
        PlaybackAuthRejection::Banned {
            user_id,
            user_name,
            reason,
        } => (
            StatusCode::FORBIDDEN,
            Json(json!({
                "error": "账号已被禁用，禁止播放",
                "code": "banned",
                "user_id": user_id,
                "user_name": user_name,
                "reason": reason,
            })),
        )
            .into_response(),
    }
}

/// Convert a playback auth rejection on streaming endpoints (`/strm/api/302`, `/d/*`) into either
/// the Range-capable `expired_notice.mp4` video (for expired/banned users when enabled) or 401/403 JSON.
async fn stream_rejection_to_response(
    state: AppState,
    method: Method,
    headers: HeaderMap,
    rej: PlaybackAuthRejection,
) -> Response {
    match rej {
        PlaybackAuthRejection::Expired { .. } | PlaybackAuthRejection::Banned { .. }
            if is_expired_notice_enabled(&state) =>
        {
            serve_expired_notice(State(state), method, headers).await
        }
        other => rejection_to_response(other),
    }
}

/// Locate an optional custom `expired_notice.mp4` override file on disk.
/// When absent, `serve_expired_notice` transparently falls back to `EMBEDDED_EXPIRED_NOTICE_MP4`.
pub fn find_expired_notice_video(state: &AppState) -> Option<PathBuf> {
    if let Ok(env_path) = std::env::var("HEXGATE_EXPIRED_NOTICE_MP4") {
        let p = PathBuf::from(env_path.trim());
        if p.is_file() {
            return Some(p);
        }
    }
    let candidates = [
        state.data_dir().join("expired_notice.mp4"),
        PathBuf::from("plugins/expired_notice.mp4"),
        PathBuf::from("../plugins/expired_notice.mp4"),
        PathBuf::from("../../plugins/expired_notice.mp4"),
    ];
    candidates.into_iter().find(|p| p.is_file())
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ParsedByteRange {
    Range(u64, u64),
    Unsatisfiable,
    Ignore,
}

fn parse_single_byte_range(header_val: &str, total: u64) -> ParsedByteRange {
    let trimmed = header_val.trim();
    let Some(spec) = trimmed
        .strip_prefix("bytes=")
        .or_else(|| trimmed.strip_prefix("BYTES="))
    else {
        return ParsedByteRange::Ignore;
    };
    let first = spec.split(',').next().unwrap_or("").trim();
    let Some((start_s, end_s)) = first.split_once('-') else {
        return ParsedByteRange::Ignore;
    };
    if total == 0 {
        return ParsedByteRange::Unsatisfiable;
    }
    let start_s = start_s.trim();
    let end_s = end_s.trim();
    if start_s.is_empty() {
        // Suffix range: bytes=-N
        let Ok(suffix) = end_s.parse::<u64>() else {
            return ParsedByteRange::Ignore;
        };
        if suffix == 0 {
            return ParsedByteRange::Unsatisfiable;
        }
        let start = total.saturating_sub(suffix);
        return ParsedByteRange::Range(start, total - 1);
    }
    let Ok(start) = start_s.parse::<u64>() else {
        return ParsedByteRange::Ignore;
    };
    if start >= total {
        return ParsedByteRange::Unsatisfiable;
    }
    if end_s.is_empty() {
        return ParsedByteRange::Range(start, total - 1);
    }
    let Ok(end) = end_s.parse::<u64>() else {
        return ParsedByteRange::Ignore;
    };
    if end < start {
        return ParsedByteRange::Unsatisfiable;
    }
    ParsedByteRange::Range(start, end.min(total - 1))
}

/// Serve `/hexgate/expired-notice.mp4` with full HTTP `Range`/`206 Partial Content`, `200 OK`,
/// and `HEAD` support (critical for Apple TV / iOS / Infuse). Falls back to the compiled-in
/// `EMBEDDED_EXPIRED_NOTICE_MP4` whenever no disk override file exists.
pub async fn serve_expired_notice(
    State(state): State<AppState>,
    method: Method,
    headers: HeaderMap,
) -> Response {
    let bytes: Bytes = if let Some(path) = find_expired_notice_video(&state) {
        match tokio::fs::read(&path).await {
            Ok(v) if !v.is_empty() => Bytes::from(v),
            _ => Bytes::from_static(EMBEDDED_EXPIRED_NOTICE_MP4),
        }
    } else {
        Bytes::from_static(EMBEDDED_EXPIRED_NOTICE_MP4)
    };

    let total = bytes.len() as u64;
    let range_res = headers
        .get(RANGE)
        .and_then(|v| v.to_str().ok())
        .map(|raw| parse_single_byte_range(raw, total))
        .unwrap_or(ParsedByteRange::Ignore);

    match range_res {
        ParsedByteRange::Unsatisfiable => Response::builder()
            .status(StatusCode::RANGE_NOT_SATISFIABLE)
            .header(CONTENT_RANGE, format!("bytes */{total}"))
            .header(ACCEPT_RANGES, "bytes")
            .body(Body::empty())
            .unwrap_or_else(|_| StatusCode::RANGE_NOT_SATISFIABLE.into_response()),
        ParsedByteRange::Range(start, end) => {
            let slice_len = end - start + 1;
            let resp = Response::builder()
                .status(StatusCode::PARTIAL_CONTENT)
                .header(CONTENT_TYPE, "video/mp4")
                .header(ACCEPT_RANGES, "bytes")
                .header(CACHE_CONTROL, "no-store")
                .header(
                    CONTENT_DISPOSITION,
                    build_content_disposition("账号过期提示.mp4"),
                )
                .header(CONTENT_RANGE, format!("bytes {start}-{end}/{total}"))
                .header(CONTENT_LENGTH, slice_len.to_string());
            if method == Method::HEAD {
                resp.body(Body::empty())
            } else {
                resp.body(Body::from(bytes.slice(start as usize..=(end as usize))))
            }
            .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
        }
        ParsedByteRange::Ignore => {
            let resp = Response::builder()
                .status(StatusCode::OK)
                .header(CONTENT_TYPE, "video/mp4")
                .header(ACCEPT_RANGES, "bytes")
                .header(CACHE_CONTROL, "no-store")
                .header(
                    CONTENT_DISPOSITION,
                    build_content_disposition("账号过期提示.mp4"),
                )
                .header(CONTENT_LENGTH, total.to_string());
            if method == Method::HEAD {
                resp.body(Body::empty())
            } else {
                resp.body(Body::from(bytes))
            }
            .unwrap_or_else(|_| StatusCode::INTERNAL_SERVER_ERROR.into_response())
        }
    }
}

/// Unified resolve + lease + read-slot + 302-or-StreamModeProxy responder shared by `redirect302` and `emby_proxy`.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn serve_resolved_playback(
    state: &AppState,
    storage: &str,
    path: &str,
    pick_code: Option<String>,
    method: &Method,
    headers: &HeaderMap,
    client_ip: &str,
    identity: &PlaybackAuthIdentity,
    explicit_force_refresh: bool,
    log_url: &str,
) -> Response {
    let start = Instant::now();
    let user_agent = extract_user_agent(headers);
    let source_key = compute_source_key(storage, path, pick_code.as_deref());
    let range_header = headers
        .get(RANGE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");

    let has_lease = state
        .services
        .playbackstate
        .has_lease_for_source(&source_key, client_ip, &user_agent);
    let auto_refresh = !has_lease
        && state.services.playbackstate.should_force_refresh_playback(
            client_ip,
            &source_key,
            &user_agent,
            method.as_str(),
            range_header,
        );
    let force_refresh = explicit_force_refresh || auto_refresh;

    let route_ctx = PlaybackRouteContext {
        emby_user_id: identity.emby_user_id.clone(),
        emby_user_name: identity.emby_user_name.clone(),
        emby_group_id: identity.emby_group_id.clone(),
        client_ip: client_ip.to_owned(),
        user_agent: user_agent.clone(),
    };

    let result = resolve_source_with_context(
        state,
        storage,
        path,
        pick_code.clone(),
        &route_ctx,
        force_refresh,
    )
    .await;

    log_redirect(state, method.as_str(), log_url, client_ip, start, &result);

    let res = match result {
        Ok(res) => res,
        Err((status, msg)) => return (status, Json(json!({ "error": msg }))).into_response(),
    };

    let lease_account = if !res.account_name.trim().is_empty() {
        res.account_name.as_str()
    } else {
        res.driver_type.as_str()
    };

    let stream_slot_key = format!("{source_key}|{client_ip}|{user_agent}");
    if !state.read_slot_guard.acquire(lease_account, &stream_slot_key) {
        return (
            StatusCode::SERVICE_UNAVAILABLE,
            Json(json!({ "error": "concurrent playback read slots exhausted for storage account" })),
        )
            .into_response();
    }

    // Refresh 8-second active playback lease
    state.services.playbackstate.mark_default_lease(
        lease_account,
        &source_key,
        client_ip,
        &user_agent,
    );

    // P1 #5.1: Record 5-dimension deduplicated daily playback stats (skipping HEAD probes & direct Emby ffprobe).
    if *method != Method::HEAD && identity.method != "direct_emby_server" {
        let stat_store = state.store.clone();
        let stat_ev = PlaybackStatEvent {
            at: None,
            source: if identity.method == "emby_proxy" {
                "emby_proxy".into()
            } else {
                "redirect302".into()
            },
            session_id: String::new(),
            user_id: identity.emby_user_id.clone(),
            item_id: String::new(),
            media_key: source_key.clone(),
            client_ip: client_ip.to_owned(),
            ttl_seconds: None,
        };
        tokio::spawn(async move {
            let _ = stat_store.record_playback_stat(&stat_ev).await;
        });
    }

    state.emit_topic_event(
        "playback",
        json!({
            "pick_code": res.pick_code,
            "account": res.account_name,
            "driver": res.driver_type,
            "cache_hit": res.cache_hit,
            "emby_user_id": identity.emby_user_id,
        }),
    );

    if should_proxy_stream(state, storage, &res, &user_agent) {
        let st_clone = state.clone();
        let storage_owned = storage.to_owned();
        let path_owned = path.to_owned();
        let pc_owned = pick_code;
        let ctx_owned = route_ctx;
        let refresh = move || {
            let st = st_clone.clone();
            let stor = storage_owned.clone();
            let p = path_owned.clone();
            let pc = pc_owned.clone();
            let ctx = ctx_owned.clone();
            async move {
                resolve_source_with_context(&st, &stor, &p, pc, &ctx, true)
                    .await
                    .ok()
            }
        };
        stream_proxy_response(state, storage, method, headers, &res, Some(refresh)).await
    } else {
        build_302_response(&res)
    }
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

// =============================================================================
// HTTP Route Handlers
// =============================================================================

/// `GET/HEAD /d/pickcode/{pick_code}` or `/d/pickcode/{pick_code}/{*name}`
pub async fn redirect_by_pickcode(
    State(state): State<AppState>,
    Path(pick_code): Path<String>,
    method: Method,
    uri: Uri,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    let peer_addr = peer_ip.map(|ip| SocketAddr::new(ip, 0));
    let identity = match verify_playback_auth(
        &state,
        &headers,
        &uri,
        peer_addr,
        "115",
        &pick_code,
        "",
    )
    .await
    {
        Ok(id) => id,
        Err(rej) => return stream_rejection_to_response(state, method, headers, rej).await,
    };
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(peer_ip, &headers, &trusted);
    serve_resolved_playback(
        &state,
        "115",
        "",
        Some(pick_code.clone()),
        &method,
        &headers,
        &client_ip,
        &identity,
        false,
        &format!("/d/pickcode/{pick_code}"),
    )
    .await
}

pub async fn redirect_by_pickcode_with_name(
    State(state): State<AppState>,
    Path((pick_code, _name)): Path<(String, String)>,
    method: Method,
    uri: Uri,
    peer: OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    redirect_by_pickcode(State(state), Path(pick_code), method, uri, peer, headers).await
}

/// `GET/HEAD /d/{storage}/{*path}`
pub async fn redirect_by_storage_path(
    State(state): State<AppState>,
    Path((storage, raw_path)): Path<(String, String)>,
    method: Method,
    uri: Uri,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    let peer_addr = peer_ip.map(|ip| SocketAddr::new(ip, 0));
    let identity = match verify_playback_auth(
        &state,
        &headers,
        &uri,
        peer_addr,
        &storage,
        "",
        &raw_path,
    )
    .await
    {
        Ok(id) => id,
        Err(rej) => return stream_rejection_to_response(state, method, headers, rej).await,
    };
    let effective_path = identity
        .normalized_path
        .clone()
        .unwrap_or(raw_path);
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(peer_ip, &headers, &trusted);
    serve_resolved_playback(
        &state,
        &storage,
        &effective_path,
        None,
        &method,
        &headers,
        &client_ip,
        &identity,
        false,
        &format!("/d/{storage}/{effective_path}"),
    )
    .await
}

/// Legacy Go-compatible `GET/HEAD /strm/api/302?path=...&pick_code=...&storage=...` redirector.
pub async fn redirect_legacy_strm_302(
    State(state): State<AppState>,
    Query(q): Query<ResolveQuery>,
    method: Method,
    uri: Uri,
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
    let storage = q.storage.as_deref().unwrap_or("115");
    let peer_addr = peer_ip.map(|ip| SocketAddr::new(ip, 0));
    let identity = match verify_playback_auth(
        &state,
        &headers,
        &uri,
        peer_addr,
        storage,
        pick_code.as_deref().unwrap_or(""),
        path,
    )
    .await
    {
        Ok(id) => id,
        Err(rej) => return stream_rejection_to_response(state, method, headers, rej).await,
    };

    let effective_path = identity
        .normalized_path
        .clone()
        .unwrap_or_else(|| path.to_owned());
    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(peer_ip, &headers, &trusted);
    serve_resolved_playback(
        &state,
        storage,
        &effective_path,
        pick_code,
        &method,
        &headers,
        &client_ip,
        &identity,
        q.force_refresh,
        &format!("/strm/api/302?path={effective_path}"),
    )
    .await
}

/// `GET /api/v1/resolve` and `POST /api/v1/resolve` — JSON direct-link resolution for Lux / Emby.
pub async fn resolve_json_get(
    State(state): State<AppState>,
    Query(q): Query<ResolveQuery>,
    uri: Uri,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    resolve_json_impl(state, q, uri, peer_ip, headers).await
}

pub async fn resolve_json_post(
    State(state): State<AppState>,
    uri: Uri,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
    Json(q): Json<ResolveQuery>,
) -> Response {
    resolve_json_impl(state, q, uri, peer_ip, headers).await
}

async fn resolve_json_impl(
    state: AppState,
    q: ResolveQuery,
    uri: Uri,
    peer_ip: Option<IpAddr>,
    headers: HeaderMap,
) -> Response {
    let storage = q.storage.as_deref().unwrap_or("115");
    let path = q.path.as_deref().unwrap_or("");
    let pick_code = q
        .pick_code
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    let peer_addr = peer_ip.map(|ip| SocketAddr::new(ip, 0));

    let identity = match verify_playback_auth(
        &state,
        &headers,
        &uri,
        peer_addr,
        storage,
        pick_code.as_deref().unwrap_or(""),
        path,
    )
    .await
    {
        Ok(id) => id,
        Err(rej) => return rejection_to_response(rej),
    };

    let trusted = state.config.read().system.trusted_proxies.clone();
    let client_ip = extract_client_ip(peer_ip, &headers, &trusted);
    let user_agent = extract_user_agent(&headers);
    let route_ctx = PlaybackRouteContext {
        emby_user_id: identity.emby_user_id,
        emby_user_name: identity.emby_user_name,
        emby_group_id: identity.emby_group_id,
        client_ip,
        user_agent,
    };

    match resolve_source_with_context(&state, storage, path, pick_code, &route_ctx, q.force_refresh)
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
    uri: Uri,
    OptionalPeerIp(peer_ip): OptionalPeerIp,
    headers: HeaderMap,
) -> Response {
    let peer_addr = peer_ip.map(|ip| SocketAddr::new(ip, 0));
    if let Err(rej) =
        verify_playback_auth(&state, &headers, &uri, peer_addr, "115", &pick_code, "").await
    {
        return rejection_to_response(rej);
    }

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
                Ok(variants) => {
                    Json(json!({ "pick_code": pick_code, "variants": variants })).into_response()
                }
                Err(e) => {
                    (StatusCode::BAD_GATEWAY, Json(json!({ "error": e.to_string() }))).into_response()
                }
            }
        }
        Err(e) => (
            StatusCode::INTERNAL_SERVER_ERROR,
            Json(json!({ "error": e.to_string() })),
        )
            .into_response(),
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

    #[test]
    fn device_read_slot_guard_shares_same_stream_and_caps_distinct_streams() {
        let guard = DeviceReadSlotGuard::new(2);
        assert!(guard.acquire("acct1", "pc1|1.1.1.1|Infuse"));
        // Same stream refreshes slot without consuming second slot
        assert!(guard.acquire("acct1", "pc1|1.1.1.1|Infuse"));
        assert!(guard.acquire("acct1", "pc2|2.2.2.2|VidHub"));
        // Third distinct stream exceeds max_slots=2
        assert!(!guard.acquire("acct1", "pc3|3.3.3.3|Safari"));
        // Different account has independent quota
        assert!(guard.acquire("acct2", "pc3|3.3.3.3|Safari"));
    }

    #[test]
    fn classifies_115_cdn_403_bodies() {
        assert_eq!(
            classify_cdn_403(br#"{"message":"115 pmt 4-2","status":403}"#),
            CdnFailureKind::TransientPmt
        );
        assert_eq!(
            classify_cdn_403(br#"{"message":"invalid signature","status":403}"#),
            CdnFailureKind::StaleLink
        );
        assert_eq!(
            classify_cdn_403(br#"{"message":"request expired","status":403}"#),
            CdnFailureKind::StaleLink
        );
        assert_eq!(
            classify_cdn_403(br#"{"message":"access denied"}"#),
            CdnFailureKind::None
        );
    }

    #[test]
    fn byte_range_parser_handles_standard_open_suffix_and_invalid_ranges() {
        assert_eq!(
            parse_single_byte_range("bytes=0-15", 100),
            ParsedByteRange::Range(0, 15)
        );
        assert_eq!(
            parse_single_byte_range("bytes=50-", 100),
            ParsedByteRange::Range(50, 99)
        );
        assert_eq!(
            parse_single_byte_range("bytes=-10", 100),
            ParsedByteRange::Range(90, 99)
        );
        assert_eq!(
            parse_single_byte_range("bytes=0-9999", 100),
            ParsedByteRange::Range(0, 99)
        );
        assert_eq!(
            parse_single_byte_range("bytes=100-120", 100),
            ParsedByteRange::Unsatisfiable
        );
        assert_eq!(
            parse_single_byte_range("bytes=20-10", 100),
            ParsedByteRange::Unsatisfiable
        );
    }
}
