//! HexPool P2P rapid-upload pool service, federation gateway client & WebSocket reverse tunnel.
//!
//! Security redlines (**P0-07**):
//! - `ChallengeResponse` NEVER contains `pick_code` (completely removed from struct & JSON wire).
//! - Range challenge hard cap tightened to `MAX_RANGE_BYTES = 256 * 1024` (256 KiB), enforcing
//!   40-hex-char SHA-1 and `end < file_size` when `file_size > 0`.
//! - Webhook HMAC authentication strictly uses `hexpool.callback_secret` (NEVER `webhook_api_key`).
//! - 0.2 QPS fast-fail `AssistLimiter` (concurrency=2, 0.2 QPS, 60/hour, 300/day) returns
//!   `HexError::RateLimited` immediately without sleeping when saturated.
//! - Target 115 driver routing by `published.driver_name` + short-lived `DownloadURLCache`.

use std::collections::{HashMap, VecDeque};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, RwLock};
use std::time::{Duration, Instant};

use chrono::Utc;
use futures_util::{SinkExt, StreamExt};
use hexgate_core::budget::RequestPriority;
use hexgate_core::config::HexPoolConfig;
use hexgate_core::{DownloadInfo, HexError, Result, StorageDriver, StreamRequest};
use hexgate_db::{
    HexPoolPublishedFileRow, HexPoolTransferLogRow as DbHexPoolTransferLogRow, Store,
};
use hexgate_p115::Pool115;
use hmac::{Hmac, Mac};
use reqwest::header::RANGE;
use serde::{Deserialize, Serialize};
use sha1::{Digest as _, Sha1};
use sha2::Sha256;
use sqlx::FromRow;
use tokio::sync::{watch, Mutex, OwnedSemaphorePermit, Semaphore};
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::http::HeaderValue;
use tokio_tungstenite::tungstenite::Message as WsFrame;
use tracing::{debug, warn};
use uuid::Uuid;

pub const PROTOCOL_VERSION: &str = "v1";
pub const MAX_RANGE_BYTES: u64 = 256 * 1024; // 256 KiB hard upper bound (P0-07)
pub const MAX_BATCH_SIZE: usize = 200;
pub const DEFAULT_WS_PING_SECS: u64 = 25;
pub const DEFAULT_WEBHOOK_SKEW_SECS: i64 = 300;

pub const HEXPOOL_HEADER_TIMESTAMP: &str = "X-HexPool-Timestamp";
pub const HEXPOOL_HEADER_SIGNATURE: &str = "X-HexPool-Signature";

pub const ERR_CODE_NO_ONLINE_HOLDER: &str = "NO_ONLINE_HOLDER";
pub const ERR_CODE_CHALLENGE_TIMEOUT: &str = "CHALLENGE_TIMEOUT";
pub const ERR_CODE_RATE_LIMITED: &str = "RATE_LIMITED";
pub const ERR_CODE_NOT_SHARED: &str = "NOT_SHARED";
pub const ERR_CODE_INVALID_RANGE: &str = "INVALID_RANGE";
pub const ERR_CODE_HOLDER_FILE_MISSING: &str = "HOLDER_FILE_MISSING";
pub const ERR_CODE_DEADLINE_EXCEEDED: &str = "DEADLINE_EXCEEDED";
pub const ERR_CODE_ASSIST_DISABLED: &str = "ASSIST_DISABLED";
pub const ERR_CODE_DUPLICATE_REQUEST: &str = "DUPLICATE_REQUEST";
pub const ERR_CODE_INTERNAL: &str = "INTERNAL_ERROR";

pub const WS_TYPE_PING: &str = "ping";
pub const WS_TYPE_PONG: &str = "pong";
pub const WS_TYPE_CHALLENGE_REQ: &str = "challenge_req";
pub const WS_TYPE_CHALLENGE_RESP: &str = "challenge_resp";

const ASSIST_MAX_CONCURRENCY: usize = 2;
const ASSIST_DEFAULT_QPS: f64 = 0.2; // 1 req / 5s (Go parity)
const ASSIST_HOURLY_CAP: usize = 60;
const ASSIST_DAILY_CAP: usize = 300;
const MAX_DOWNLOAD_URL_CACHE_ENTRIES: usize = 1024;
const DEFAULT_DOWNLOAD_URL_CACHE_TTL: Duration = Duration::from_secs(120);
const MAX_DYNAMIC_DOWNLOAD_URL_TTL: Duration = Duration::from_secs(45 * 60);
const DOWNLOAD_URL_SAFETY_GAP: Duration = Duration::from_secs(5 * 60);
const ASSIST_UA: &str = "Mozilla/5.0 115disk/30.5.1";

type HmacSha256 = Hmac<Sha256>;

// =============================================================================
// Fast-Fail 0.2 QPS Assist Limiter & Short-Lived Download URL Cache
// =============================================================================

struct AssistRateState {
    min_interval: Duration,
    hourly_cap: usize,
    daily_cap: usize,
    max_concurrency: usize,
    in_flight: usize,
    next_allowed_at: Option<Instant>,
    hour_timestamps: VecDeque<Instant>,
    day_timestamps: VecDeque<Instant>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct AssistQuotaSnapshot {
    pub in_flight: usize,
    pub max_concurrency: usize,
    pub hourly_used: usize,
    pub hourly_limit: usize,
    pub hourly_remaining: usize,
    pub daily_used: usize,
    pub daily_limit: usize,
    pub daily_remaining: usize,
}

/// RAII permit decrementing `in_flight` on drop.
pub struct AssistPermit {
    _sem_permit: OwnedSemaphorePermit,
    state: Arc<Mutex<AssistRateState>>,
}

impl std::fmt::Debug for AssistPermit {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("AssistPermit").finish_non_exhaustive()
    }
}

impl Drop for AssistPermit {
    fn drop(&mut self) {
        if let Ok(mut st) = self.state.try_lock() {
            st.in_flight = st.in_flight.saturating_sub(1);
        } else {
            let state = self.state.clone();
            if let Ok(handle) = tokio::runtime::Handle::try_current() {
                handle.spawn(async move {
                    let mut st = state.lock().await;
                    st.in_flight = st.in_flight.saturating_sub(1);
                });
            }
        }
    }
}

/// Fast-fail rate/concurrency/quota limiter protecting 115 accounts from HexPool assist storms
/// (Go parity: concurrency <= 2, <= 0.2 QPS, <= 60/hour, <= 300/day; never blocks/sleeps).
#[derive(Clone)]
pub struct AssistLimiter {
    semaphore: Arc<Semaphore>,
    state: Arc<Mutex<AssistRateState>>,
}

impl AssistLimiter {
    pub fn default_limits() -> Self {
        Self::new_from_qps(
            ASSIST_DEFAULT_QPS,
            ASSIST_HOURLY_CAP,
            ASSIST_DAILY_CAP,
            ASSIST_MAX_CONCURRENCY,
        )
    }

    pub fn new_from_qps(
        max_qps: f64,
        hourly_cap: usize,
        daily_cap: usize,
        max_concurrency: usize,
    ) -> Self {
        let qps = if max_qps > 0.0 {
            max_qps
        } else {
            ASSIST_DEFAULT_QPS
        };
        let min_interval = Duration::from_secs_f64(1.0 / qps);
        Self::new(max_concurrency, min_interval, hourly_cap, daily_cap)
    }

    pub fn new(
        max_concurrency: usize,
        min_interval: Duration,
        hourly_cap: usize,
        daily_cap: usize,
    ) -> Self {
        let conc = max_concurrency.max(1);
        Self {
            semaphore: Arc::new(Semaphore::new(conc)),
            state: Arc::new(Mutex::new(AssistRateState {
                min_interval,
                hourly_cap: hourly_cap.max(1),
                daily_cap: daily_cap.max(1),
                max_concurrency: conc,
                in_flight: 0,
                next_allowed_at: None,
                hour_timestamps: VecDeque::new(),
                day_timestamps: VecDeque::new(),
            })),
        }
    }

    pub async fn reconfigure(
        &self,
        max_qps: f64,
        hourly_cap: usize,
        daily_cap: usize,
        max_concurrency: usize,
    ) {
        let qps = if max_qps > 0.0 {
            max_qps
        } else {
            ASSIST_DEFAULT_QPS
        };
        let mut st = self.state.lock().await;
        st.min_interval = Duration::from_secs_f64(1.0 / qps);
        st.hourly_cap = hourly_cap.max(1);
        st.daily_cap = daily_cap.max(1);
        st.max_concurrency = max_concurrency.max(1);
    }

    /// Fast-fail acquire: returns `Err(HexError::RateLimited)` immediately when concurrency,
    /// QPS interval (0.2 QPS = 5s), hourly cap, or daily cap is saturated (zero sleeping).
    pub async fn acquire(&self) -> Result<AssistPermit> {
        let permit = self
            .semaphore
            .clone()
            .try_acquire_owned()
            .map_err(|_| HexError::RateLimited("hexpool assist concurrency limit reached".into()))?;

        let mut st = self.state.lock().await;
        let now = Instant::now();
        if st.in_flight >= st.max_concurrency {
            return Err(HexError::RateLimited(
                "hexpool assist concurrency limit reached".into(),
            ));
        }
        Self::prune_locked(&mut st, now);
        if st.hour_timestamps.len() >= st.hourly_cap {
            return Err(HexError::RateLimited(format!(
                "hexpool assist hourly cap reached ({}/{})",
                st.hour_timestamps.len(),
                st.hourly_cap
            )));
        }
        if st.day_timestamps.len() >= st.daily_cap {
            return Err(HexError::RateLimited(format!(
                "hexpool assist daily cap reached ({}/{})",
                st.day_timestamps.len(),
                st.daily_cap
            )));
        }
        if !st.min_interval.is_zero()
            && let Some(next_at) = st.next_allowed_at
            && now < next_at
        {
            return Err(HexError::RateLimited(
                "hexpool assist qps limit reached".into(),
            ));
        }
        st.in_flight += 1;
        if !st.min_interval.is_zero() {
            st.next_allowed_at = Some(now + st.min_interval);
        }
        st.hour_timestamps.push_back(now);
        st.day_timestamps.push_back(now);

        Ok(AssistPermit {
            _sem_permit: permit,
            state: self.state.clone(),
        })
    }

    pub async fn snapshot(&self) -> AssistQuotaSnapshot {
        let mut st = self.state.lock().await;
        Self::prune_locked(&mut st, Instant::now());
        let hourly_used = st.hour_timestamps.len();
        let daily_used = st.day_timestamps.len();
        AssistQuotaSnapshot {
            in_flight: st.in_flight,
            max_concurrency: st.max_concurrency,
            hourly_used,
            hourly_limit: st.hourly_cap,
            hourly_remaining: st.hourly_cap.saturating_sub(hourly_used),
            daily_used,
            daily_limit: st.daily_cap,
            daily_remaining: st.daily_cap.saturating_sub(daily_used),
        }
    }

    fn prune_locked(st: &mut AssistRateState, now: Instant) {
        if let Some(cutoff) = now.checked_sub(Duration::from_secs(3600)) {
            while st.hour_timestamps.front().is_some_and(|t| *t < cutoff) {
                st.hour_timestamps.pop_front();
            }
        }
        if let Some(cutoff) = now.checked_sub(Duration::from_secs(86400)) {
            while st.day_timestamps.front().is_some_and(|t| *t < cutoff) {
                st.day_timestamps.pop_front();
            }
        }
    }
}

#[derive(Clone)]
struct CachedDownloadUrl {
    info: DownloadInfo,
    expires_at: Instant,
}

#[derive(Clone)]
struct DownloadUrlCache {
    ttl: Duration,
    entries: Arc<dashmap::DashMap<String, CachedDownloadUrl>>,
}

impl DownloadUrlCache {
    fn new(ttl: Duration) -> Self {
        Self {
            ttl: if ttl.is_zero() {
                DEFAULT_DOWNLOAD_URL_CACHE_TTL
            } else {
                ttl
            },
            entries: Arc::new(dashmap::DashMap::new()),
        }
    }

    fn key(driver_name: &str, pick_code: &str, ua: &str) -> String {
        format!("{driver_name}\0{pick_code}\0{ua}")
    }

    fn get(&self, driver_name: &str, pick_code: &str, ua: &str) -> Option<DownloadInfo> {
        let k = Self::key(driver_name, pick_code, ua);
        let now = Instant::now();
        if let Some(entry) = self.entries.get(&k) {
            if now < entry.expires_at {
                return Some(entry.info.clone());
            }
            drop(entry);
            self.entries.remove(&k);
        }
        None
    }

    fn set(&self, driver_name: &str, pick_code: &str, ua: &str, info: DownloadInfo) {
        if info.url.trim().is_empty() {
            return;
        }
        let now = Instant::now();
        if self.entries.len() >= MAX_DOWNLOAD_URL_CACHE_ENTRIES {
            self.entries.retain(|_, v| now < v.expires_at);
            if self.entries.len() >= MAX_DOWNLOAD_URL_CACHE_ENTRIES {
                let to_drop: Vec<String> = self
                    .entries
                    .iter()
                    .take(MAX_DOWNLOAD_URL_CACHE_ENTRIES / 10)
                    .map(|e| e.key().clone())
                    .collect();
                for k in to_drop {
                    self.entries.remove(&k);
                }
            }
        }
        let exp = compute_download_url_expiry(&info.url, now, self.ttl);
        self.entries.insert(
            Self::key(driver_name, pick_code, ua),
            CachedDownloadUrl {
                info,
                expires_at: exp,
            },
        );
    }

    fn delete(&self, driver_name: &str, pick_code: &str, ua: &str) {
        self.entries.remove(&Self::key(driver_name, pick_code, ua));
    }
}

fn compute_download_url_expiry(raw_url: &str, now: Instant, fallback: Duration) -> Instant {
    if let Ok(parsed) = reqwest::Url::parse(raw_url.trim()) {
        for (k, v) in parsed.query_pairs() {
            if k == "t"
                && let Ok(unix_sec) = v.trim().parse::<i64>()
                && unix_sec > 0
            {
                let rem_secs = unix_sec - Utc::now().timestamp();
                if rem_secs > 15 {
                    let rem = Duration::from_secs(rem_secs as u64);
                    let mut ttl = rem
                        .checked_sub(DOWNLOAD_URL_SAFETY_GAP)
                        .unwrap_or(rem / 2);
                    if ttl < Duration::from_secs(15) {
                        ttl = rem / 2;
                    }
                    if ttl > MAX_DYNAMIC_DOWNLOAD_URL_TTL {
                        ttl = MAX_DYNAMIC_DOWNLOAD_URL_TTL;
                    }
                    return now + ttl;
                }
            }
        }
    }
    now + fallback
}

// =============================================================================
// Protocol Wire Models (P0-07 Compliant: NO `pick_code` in ChallengeResponse or ResourceMetadata!)
// =============================================================================

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ChallengeRequest {
    #[serde(default)]
    pub request_id: String,
    pub sha1: String,
    pub sign_check: String,
    #[serde(default)]
    pub deadline_unix: i64,
    /// Deprecated legacy input field (ignored by server; allowlist lookup always uses local DB).
    #[serde(default)]
    pub pick_code: String,
    #[serde(default)]
    pub requester: String,
}

/// P0-07: Deliberately omits `pick_code` so local 115 pick_codes are NEVER leaked over wire.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ChallengeResponse {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub request_id: String,
    #[serde(default)]
    pub ok: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sha1: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sign_check: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sign_val: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub holder_node_alias: String,
    #[serde(default)]
    pub bytes_read: usize,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error_code: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error_msg: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct HexPoolStats {
    pub published_total: i64,
    pub published_enabled: i64,
    pub assist_logs: i64,
    pub receive_logs: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct HexPoolTransferLogRow {
    pub id: i64,
    pub direction: String,
    pub sha1: String,
    pub file_name: String,
    pub peer_node_id: String,
    pub status: String,
    pub fallback_used: String,
    pub latency_ms: i64,
    pub error_message: String,
    pub created_at: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ApplyNodeRequest {
    pub node_name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub note: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub callback_url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub callback_secret: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ApplyNodeResponse {
    pub node_id: String,
    pub status: String,
    pub apply_secret: String,
    #[serde(default)]
    pub message: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ApplyStatusRequest {
    pub node_id: String,
    pub apply_secret: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ApplyStatusResponse {
    pub node_id: String,
    pub status: String,
    #[serde(default)]
    pub node_token: String,
    #[serde(default)]
    pub message: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct RegisterNodeRequest {
    pub invite_code: String,
    pub node_name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub callback_url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub callback_secret: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct RegisterNodeResponse {
    pub node_id: String,
    pub node_token: String,
    pub status: String,
}

/// Share-safe metadata published to a remote HexPool gateway (NEVER contains PickCode, Cookie, or IP).
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ResourceMetadata {
    pub sha1: String,
    pub file_size: i64,
    pub file_name: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub media_type: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub tmdb_id: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub tmdb_title: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub tmdb_year: i64,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub season: i64,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub episode: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub quality: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub source: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub video_codec: String,
}

impl From<&HexPoolPublishedFileRow> for ResourceMetadata {
    fn from(r: &HexPoolPublishedFileRow) -> Self {
        Self {
            sha1: r.sha1.trim().to_ascii_uppercase(),
            file_size: r.file_size,
            file_name: r.file_name.clone(),
            media_type: r.media_type.clone(),
            tmdb_id: r.tmdb_id,
            tmdb_title: r.tmdb_title.clone(),
            tmdb_year: r.tmdb_year,
            season: r.season,
            episode: r.episode,
            quality: r.quality.clone(),
            source: r.source.clone(),
            video_codec: r.video_codec.clone(),
        }
    }
}

fn is_zero_i64(v: &i64) -> bool {
    *v == 0
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BatchUpsertRequest {
    pub items: Vec<ResourceMetadata>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BatchUpsertResponse {
    #[serde(default)]
    pub upserted: usize,
    #[serde(default)]
    pub skipped: usize,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BatchDeleteRequest {
    pub sha1s: Vec<String>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BatchDeleteResponse {
    #[serde(default)]
    pub deleted: usize,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ResourceItem {
    pub sha1: String,
    pub file_size: i64,
    pub file_name: String,
    #[serde(default)]
    pub media_type: String,
    #[serde(default)]
    pub tmdb_id: i64,
    #[serde(default)]
    pub tmdb_title: String,
    #[serde(default)]
    pub tmdb_year: i64,
    #[serde(default)]
    pub season: i64,
    #[serde(default)]
    pub episode: i64,
    #[serde(default)]
    pub quality: String,
    #[serde(default)]
    pub source: String,
    #[serde(default)]
    pub video_codec: String,
    #[serde(default)]
    pub online_holders_count: i64,
    #[serde(default)]
    pub total_holders_count: i64,
    #[serde(default)]
    pub updated_at: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ResourceListResponse {
    #[serde(default)]
    pub items: Vec<ResourceItem>,
    #[serde(default)]
    pub total: i64,
    #[serde(default)]
    pub page: i64,
    #[serde(default)]
    pub page_size: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BrowseQuery {
    pub q: String,
    pub tmdb_id: i64,
    pub media_type: String,
    pub online_only: bool,
    pub page: i64,
    pub page_size: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct WsMessage {
    #[serde(rename = "type")]
    pub msg_type: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub ts: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub request_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sha1: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sign_check: String,
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub deadline_unix: i64,
    #[serde(default, skip_serializing_if = "is_false")]
    pub ok: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sign_val: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error_code: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error_msg: String,
}

fn is_false(b: &bool) -> bool {
    !*b
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ReceiveItemInput {
    pub sha1: String,
    pub file_size: i64,
    pub file_name: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ReceiveItemOutcome {
    pub sha1: String,
    pub file_name: String,
    pub status: String,
    pub existed: bool,
    pub pick_code: String,
    pub error_message: String,
    pub latency_ms: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ReceiveBatchResult {
    pub total: usize,
    pub succeeded: usize,
    pub existed: usize,
    pub failed: usize,
    pub outcomes: Vec<ReceiveItemOutcome>,
}

// =============================================================================
// Validation & Webhook HMAC Signing (P0-07 Strict Callback Secret Only)
// =============================================================================

/// Validate and uppercase a strict 40-character hexadecimal SHA-1 digest.
pub fn validate_sha1(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.len() != 40 || !trimmed.bytes().all(|b| b.is_ascii_hexdigit()) {
        return Err(HexError::InvalidInput(
            "invalid sha1: must be 40 hex chars".into(),
        ));
    }
    Ok(trimmed.to_ascii_uppercase())
}

/// Strictly validate a 115 status=7 `sign_check` ("start-end" inclusive):
/// - Digits only (`^\d+-\d+$`), `end >= start`
/// - `span = end - start + 1 <= MAX_RANGE_BYTES` (256 KiB)
/// - When `file_size > 0`, enforces `end < file_size`
pub fn validate_sign_check(raw: &str, file_size: i64) -> Result<(u64, u64)> {
    let spec = raw.trim();
    let Some((start_s, end_s)) = spec.split_once('-') else {
        return Err(HexError::InvalidInput(format!("invalid sign_check: {raw}")));
    };
    if start_s.is_empty()
        || end_s.is_empty()
        || !start_s.bytes().all(|b| b.is_ascii_digit())
        || !end_s.bytes().all(|b| b.is_ascii_digit())
    {
        return Err(HexError::InvalidInput(format!(
            "invalid sign_check format: {raw}"
        )));
    }
    let start: u64 = start_s
        .parse()
        .map_err(|_| HexError::InvalidInput(format!("invalid sign_check start: {raw}")))?;
    let end: u64 = end_s
        .parse()
        .map_err(|_| HexError::InvalidInput(format!("invalid sign_check end: {raw}")))?;
    if end < start {
        return Err(HexError::InvalidInput(format!(
            "sign_check end < start: {raw}"
        )));
    }
    let span = end.saturating_sub(start).saturating_add(1);
    if span == 0 || span > MAX_RANGE_BYTES {
        return Err(HexError::InvalidInput(format!(
            "sign_check span {span} exceeds limit {MAX_RANGE_BYTES}"
        )));
    }
    if file_size > 0 && end >= file_size as u64 {
        return Err(HexError::InvalidInput(format!(
            "sign_check end {end} out of file size {file_size}"
        )));
    }
    Ok((start, end))
}

/// Backward-compatible wrapper validating `sign_check` against `MAX_RANGE_BYTES` (256 KiB).
pub fn parse_sign_check(raw: &str) -> Result<(u64, u64)> {
    validate_sign_check(raw, 0)
}

pub fn sha1_upper_hex(data: &[u8]) -> String {
    let mut h = Sha1::new();
    h.update(data);
    hex::encode_upper(h.finalize())
}

/// Compute Go-compatible HexPool webhook signature: `"sha256=" + hex(HMAC-SHA256(secret, "{ts}\n{body}"))`.
pub fn compute_webhook_signature(secret: &str, ts: i64, body: &[u8]) -> String {
    let mut mac =
        HmacSha256::new_from_slice(secret.as_bytes()).expect("HMAC-SHA256 accepts any key length");
    mac.update(ts.to_string().as_bytes());
    mac.update(b"\n");
    mac.update(body);
    format!("sha256={}", hex::encode(mac.finalize().into_bytes()))
}

/// Verify HexPool webhook HMAC signature strictly against `cfg.callback_secret`
/// (NEVER falls back to `system.webhook_api_key`!).
pub fn verify_webhook_signature(
    cfg: &HexPoolConfig,
    ts_header: &str,
    sig_header: &str,
    body: &[u8],
) -> Result<()> {
    verify_webhook_signature_at(cfg, ts_header, sig_header, body, Utc::now().timestamp())
}

pub fn verify_webhook_signature_at(
    cfg: &HexPoolConfig,
    ts_header: &str,
    sig_header: &str,
    body: &[u8],
    now_unix: i64,
) -> Result<()> {
    let secret = cfg.callback_secret.trim();
    if secret.is_empty() {
        return Err(HexError::Auth(
            "hexpool callback_secret not configured".into(),
        ));
    }
    let ts: i64 = ts_header
        .trim()
        .parse()
        .map_err(|_| HexError::Auth("invalid X-HexPool-Timestamp header".into()))?;
    if (now_unix - ts).abs() > DEFAULT_WEBHOOK_SKEW_SECS {
        return Err(HexError::Auth(
            "webhook timestamp outside allowed replay window".into(),
        ));
    }
    let expected = compute_webhook_signature(secret, ts, body);
    let provided = sig_header.trim();
    if !constant_time_eq(expected.as_bytes(), provided.as_bytes()) {
        return Err(HexError::Auth("invalid hexpool hmac signature".into()));
    }
    Ok(())
}

fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff = 0u8;
    for (x, y) in a.iter().zip(b.iter()) {
        diff |= x ^ y;
    }
    diff == 0
}

// =============================================================================
// Federation Gateway HTTP Client
// =============================================================================

#[derive(Clone)]
pub struct HexPoolGatewayClient {
    base_url: String,
    node_token: String,
    http: reqwest::Client,
}

impl HexPoolGatewayClient {
    pub fn new(base_url: impl Into<String>, node_token: impl Into<String>) -> Self {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(60))
            .build()
            .unwrap_or_default();
        Self {
            base_url: base_url.into().trim().trim_end_matches('/').to_owned(),
            node_token: node_token.into().trim().to_owned(),
            http,
        }
    }

    pub fn from_config(cfg: &HexPoolConfig) -> Self {
        Self::new(&cfg.pool_url, &cfg.node_token)
    }

    async fn do_json<Req: Serialize, Resp: for<'de> Deserialize<'de>>(
        &self,
        method: reqwest::Method,
        path: &str,
        body: Option<&Req>,
        with_auth: bool,
    ) -> Result<Resp> {
        if self.base_url.is_empty() {
            return Err(HexError::Config("hexpool pool_url not configured".into()));
        }
        let url = format!("{}{path}", self.base_url);
        let mut req = self.http.request(method, &url);
        if with_auth {
            if self.node_token.is_empty() {
                return Err(HexError::Config("hexpool node_token not configured".into()));
            }
            req = req.header("Authorization", format!("Bearer {}", self.node_token));
        }
        if let Some(payload) = body {
            req = req.json(payload);
        }
        let resp = req
            .send()
            .await
            .map_err(|e| HexError::Network(format!("hexpool gateway request failed: {e}")))?;
        let status = resp.status().as_u16();
        let bytes = resp
            .bytes()
            .await
            .map_err(|e| HexError::Network(format!("hexpool gateway read failed: {e}")))?;
        if status >= 400 {
            let mut msg = String::from_utf8_lossy(&bytes).trim().to_owned();
            if let Ok(v) = serde_json::from_slice::<serde_json::Value>(&bytes)
                && let Some(m) = v
                    .get("error")
                    .or_else(|| v.get("error_msg"))
                    .and_then(|x| x.as_str())
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
            {
                msg = m.to_owned();
            }
            return Err(HexError::Upstream {
                code: status as i64,
                message: format!("hexpool gateway HTTP {status}: {msg}"),
            });
        }
        serde_json::from_slice(&bytes)
            .map_err(|e| HexError::Parse(format!("decode {path} response failed: {e}")))
    }

    pub async fn apply(&self, req: &ApplyNodeRequest) -> Result<ApplyNodeResponse> {
        self.do_json(
            reqwest::Method::POST,
            "/hexpool/v1/nodes/apply",
            Some(req),
            false,
        )
        .await
    }

    pub async fn check_apply_status(
        &self,
        req: &ApplyStatusRequest,
    ) -> Result<ApplyStatusResponse> {
        self.do_json(
            reqwest::Method::POST,
            "/hexpool/v1/nodes/apply-status",
            Some(req),
            false,
        )
        .await
    }

    pub async fn register(&self, req: &RegisterNodeRequest) -> Result<RegisterNodeResponse> {
        self.do_json(
            reqwest::Method::POST,
            "/hexpool/v1/nodes/register",
            Some(req),
            false,
        )
        .await
    }

    pub async fn browse_remote(&self, q: &BrowseQuery) -> Result<ResourceListResponse> {
        let mut pairs: Vec<String> = Vec::new();
        if !q.q.trim().is_empty() {
            pairs.push(format!("q={}", urlencoding::encode(q.q.trim())));
        }
        if q.tmdb_id > 0 {
            pairs.push(format!("tmdb_id={}", q.tmdb_id));
        }
        if !q.media_type.trim().is_empty() {
            pairs.push(format!(
                "media_type={}",
                urlencoding::encode(q.media_type.trim())
            ));
        }
        if q.online_only {
            pairs.push("online_only=true".into());
        }
        if q.page > 0 {
            pairs.push(format!("page={}", q.page));
        }
        if q.page_size > 0 {
            pairs.push(format!("page_size={}", q.page_size));
        }
        let path = if pairs.is_empty() {
            "/hexpool/v1/resources".to_owned()
        } else {
            format!("/hexpool/v1/resources?{}", pairs.join("&"))
        };
        self.do_json::<(), _>(reqwest::Method::GET, &path, None, true)
            .await
    }

    /// Batch-upsert share-safe `ResourceMetadata` (automatically chunked by `MAX_BATCH_SIZE = 200`;
    /// NEVER transmits `pick_code`).
    pub async fn publish_batch(&self, items: &[ResourceMetadata]) -> Result<BatchUpsertResponse> {
        let mut total = BatchUpsertResponse::default();
        for chunk in items.chunks(MAX_BATCH_SIZE) {
            let body = BatchUpsertRequest {
                items: chunk.to_vec(),
            };
            let part: BatchUpsertResponse = self
                .do_json(
                    reqwest::Method::POST,
                    "/hexpool/v1/resources/batch-upsert",
                    Some(&body),
                    true,
                )
                .await?;
            total.upserted += part.upserted;
            total.skipped += part.skipped;
        }
        Ok(total)
    }

    pub async fn unpublish_batch(&self, sha1s: &[String]) -> Result<BatchDeleteResponse> {
        let mut total = BatchDeleteResponse::default();
        for chunk in sha1s.chunks(MAX_BATCH_SIZE) {
            let body = BatchDeleteRequest {
                sha1s: chunk.to_vec(),
            };
            let part: BatchDeleteResponse = self
                .do_json(
                    reqwest::Method::POST,
                    "/hexpool/v1/resources/batch-delete",
                    Some(&body),
                    true,
                )
                .await?;
            total.deleted += part.deleted;
        }
        Ok(total)
    }

    pub async fn request_challenge(&self, req: &ChallengeRequest) -> Result<ChallengeResponse> {
        self.do_json(
            reqwest::Method::POST,
            "/hexpool/v1/challenge",
            Some(req),
            true,
        )
        .await
    }
}

// =============================================================================
// Core HexPool Service
// =============================================================================

#[derive(Clone)]
pub struct HexPoolService {
    store: Store,
    pool115: Pool115,
    http: reqwest::Client,
    assist_limiter: AssistLimiter,
    dl_cache: DownloadUrlCache,
    config: Arc<RwLock<Option<HexPoolConfig>>>,
    ws_connected: Arc<AtomicBool>,
}

impl HexPoolService {
    pub fn new(store: Store, pool115: Pool115) -> Self {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        Self {
            store,
            pool115,
            http,
            assist_limiter: AssistLimiter::default_limits(),
            dl_cache: DownloadUrlCache::new(DEFAULT_DOWNLOAD_URL_CACHE_TTL),
            config: Arc::new(RwLock::new(None)),
            ws_connected: Arc::new(AtomicBool::new(false)),
        }
    }

    pub fn with_config(self, cfg: HexPoolConfig) -> Self {
        let limiter = AssistLimiter::new_from_qps(
            cfg.assist_max_qps,
            cfg.assist_max_per_hour as usize,
            cfg.assist_max_per_day as usize,
            cfg.assist_max_concurrency,
        );
        Self {
            assist_limiter: limiter,
            config: Arc::new(RwLock::new(Some(cfg))),
            ..self
        }
    }

    /// Live WebSocket reverse-tunnel connectivity flag toggled by `HexPoolTunnelClient`.
    pub fn ws_connected(&self) -> bool {
        self.ws_connected.load(Ordering::Relaxed)
    }

    pub fn set_ws_connected(&self, connected: bool) {
        self.ws_connected.store(connected, Ordering::SeqCst);
    }

    pub fn ws_connected_flag(&self) -> Arc<AtomicBool> {
        self.ws_connected.clone()
    }

    pub async fn update_config(&self, cfg: HexPoolConfig) {
        self.assist_limiter
            .reconfigure(
                cfg.assist_max_qps,
                cfg.assist_max_per_hour as usize,
                cfg.assist_max_per_day as usize,
                cfg.assist_max_concurrency,
            )
            .await;
        if let Ok(mut g) = self.config.write() {
            *g = Some(cfg);
        }
    }

    pub fn config(&self) -> Option<HexPoolConfig> {
        self.config.read().ok().and_then(|g| g.clone())
    }

    pub fn assist_limiter(&self) -> &AssistLimiter {
        &self.assist_limiter
    }

    pub async fn assist_quota_snapshot(&self) -> AssistQuotaSnapshot {
        self.assist_limiter.snapshot().await
    }

    pub fn gateway_client(&self) -> Result<HexPoolGatewayClient> {
        let cfg = self
            .config()
            .ok_or_else(|| HexError::Config("hexpool config not set".into()))?;
        Ok(HexPoolGatewayClient::from_config(&cfg))
    }

    pub async fn publish_files(&self, files: &[HexPoolPublishedFileRow]) -> Result<usize> {
        self.store.upsert_hexpool_published_batch(files).await
    }

    pub async fn list_published(&self, limit: i64) -> Result<Vec<HexPoolPublishedFileRow>> {
        self.store.list_hexpool_published(limit).await
    }

    pub async fn browse_published(
        &self,
        keyword: &str,
        limit: i64,
    ) -> Result<Vec<HexPoolPublishedFileRow>> {
        let kw = keyword.trim();
        if kw.is_empty() {
            return sqlx::query_as(
                "SELECT * FROM hexpool_published_files WHERE enabled = 1 AND user_disabled = 0 ORDER BY id DESC LIMIT ?",
            )
            .bind(limit.clamp(1, 500))
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()));
        }
        let pattern = format!("%{kw}%");
        sqlx::query_as(
            "SELECT * FROM hexpool_published_files WHERE enabled = 1 AND user_disabled = 0 AND (file_name LIKE ? OR tmdb_title LIKE ? OR sha1 LIKE ?) ORDER BY id DESC LIMIT ?",
        )
        .bind(&pattern)
        .bind(&pattern)
        .bind(&pattern)
        .bind(limit.clamp(1, 500))
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn set_published_enabled(&self, id: i64, enabled: bool) -> Result<()> {
        self.store.toggle_hexpool_published(id, enabled).await
    }

    pub async fn delete_published(&self, id: i64) -> Result<u64> {
        self.store.delete_hexpool_published(id).await
    }

    pub async fn list_transfer_logs(&self, limit: i64) -> Result<Vec<HexPoolTransferLogRow>> {
        sqlx::query_as("SELECT * FROM hexpool_transfer_logs ORDER BY id DESC LIMIT ?")
            .bind(limit.clamp(1, 500))
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn record_transfer_log(
        &self,
        direction: &str,
        sha1: &str,
        file_name: &str,
        peer_node_id: &str,
        status: &str,
        latency_ms: i64,
        error_message: &str,
    ) -> Result<()> {
        let row = DbHexPoolTransferLogRow {
            id: 0,
            direction: direction.to_owned(),
            sha1: sha1.to_owned(),
            file_name: file_name.to_owned(),
            peer_node_id: peer_node_id.to_owned(),
            status: status.to_owned(),
            fallback_used: String::new(),
            latency_ms,
            error_message: error_message.to_owned(),
            created_at: Utc::now().to_rfc3339(),
        };
        let _ = self.store.insert_hexpool_transfer_log(&row).await?;
        Ok(())
    }

    pub async fn stats(&self) -> Result<HexPoolStats> {
        let (published_total,): (i64,) =
            sqlx::query_as("SELECT COUNT(*) FROM hexpool_published_files")
                .fetch_one(self.store.pool())
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
        let (published_enabled,): (i64,) = sqlx::query_as(
            "SELECT COUNT(*) FROM hexpool_published_files WHERE enabled = 1 AND user_disabled = 0",
        )
        .fetch_one(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        let (assist_logs,): (i64,) = sqlx::query_as(
            "SELECT COUNT(*) FROM hexpool_transfer_logs WHERE direction = 'assist'",
        )
        .fetch_one(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        let (receive_logs,): (i64,) = sqlx::query_as(
            "SELECT COUNT(*) FROM hexpool_transfer_logs WHERE direction = 'receive'",
        )
        .fetch_one(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(HexPoolStats {
            published_total,
            published_enabled,
            assist_logs,
            receive_logs,
        })
    }

    /// Answer a 115 status=7 `sign_check` ("start-end" inclusive) challenge using a single
    /// bounded HTTP Range GET (<= 256 KiB). NEVER includes `pick_code` in `ChallengeResponse`.
    pub async fn answer_challenge(&self, req: &ChallengeRequest) -> Result<ChallengeResponse> {
        let started = Instant::now();

        if let Some(cfg) = self.config()
            && cfg.enabled
            && !cfg.assist_enabled
        {
            return Err(HexError::Auth("hexpool assist is disabled on this node".into()));
        }

        if req.deadline_unix > 0 && Utc::now().timestamp() >= req.deadline_unix {
            return Err(HexError::InvalidInput("challenge deadline exceeded".into()));
        }

        let norm_sha1 = validate_sha1(&req.sha1)?;
        // First pass syntax & 256 KiB cap check before hitting SQLite
        let _ = validate_sign_check(&req.sign_check, 0)?;

        let published = self
            .store
            .find_hexpool_published_by_sha1(&norm_sha1)
            .await?
            .ok_or_else(|| HexError::NotFound(format!("sha1 not in allowlist: {norm_sha1}")))?;

        // Second pass enforcing `end < published.file_size`
        let (start, end) = validate_sign_check(&req.sign_check, published.file_size)?;
        let span = end.saturating_sub(start).saturating_add(1);

        let pick_code = published.pick_code.trim().to_owned();
        if pick_code.is_empty() {
            return Err(HexError::NotFound(
                "published item missing trusted pick_code".into(),
            ));
        }

        let _assist_permit = self.assist_limiter.acquire().await?;

        let driver_name = published.driver_name.trim();
        let dl_info = self
            .resolve_download_for_assist(driver_name, &published.file_path, &pick_code)
            .await?;

        let range_res = self
            .fetch_range_bytes(&dl_info, start, end, span)
            .await;

        let body = match range_res {
            Ok(b) => b,
            Err(first_err) => {
                // Evict possibly stale cached URL and retry once with fresh URL.
                self.dl_cache.delete(driver_name, &pick_code, ASSIST_UA);
                let fresh_dl = self
                    .resolve_download_for_assist(driver_name, &published.file_path, &pick_code)
                    .await
                    .map_err(|_| first_err)?;
                self.fetch_range_bytes(&fresh_dl, start, end, span).await?
            }
        };

        let sign_val = sha1_upper_hex(&body);
        let holder_alias = self
            .config()
            .map(|c| c.node_name)
            .unwrap_or_default();

        let _ = self
            .record_transfer_log(
                "assist",
                &published.sha1,
                &published.file_name,
                &req.requester,
                "success",
                started.elapsed().as_millis() as i64,
                "",
            )
            .await;

        Ok(ChallengeResponse {
            request_id: req.request_id.clone(),
            ok: true,
            sha1: published.sha1,
            sign_check: req.sign_check.clone(),
            sign_val,
            holder_node_alias: holder_alias,
            bytes_read: body.len(),
            error_code: String::new(),
            error_msg: String::new(),
        })
    }

    /// Protocol-level handler converting errors into structured `ChallengeResponse` error codes
    /// (used by both HTTP webhook handler and WebSocket reverse tunnel).
    pub async fn handle_challenge_protocol(&self, req: &ChallengeRequest) -> ChallengeResponse {
        match self.answer_challenge(req).await {
            Ok(resp) => resp,
            Err(err) => {
                let msg = err.to_string();
                let code = if msg.contains("assist is disabled") {
                    ERR_CODE_ASSIST_DISABLED
                } else if msg.contains("deadline exceeded") {
                    ERR_CODE_DEADLINE_EXCEEDED
                } else if matches!(err, HexError::RateLimited(_)) {
                    ERR_CODE_RATE_LIMITED
                } else if matches!(err, HexError::NotFound(_)) && msg.contains("allowlist") {
                    ERR_CODE_NOT_SHARED
                } else if matches!(err, HexError::NotFound(_)) {
                    ERR_CODE_HOLDER_FILE_MISSING
                } else if matches!(err, HexError::InvalidInput(_)) {
                    ERR_CODE_INVALID_RANGE
                } else {
                    ERR_CODE_INTERNAL
                };
                ChallengeResponse {
                    request_id: req.request_id.clone(),
                    ok: false,
                    sha1: req.sha1.trim().to_ascii_uppercase(),
                    sign_check: req.sign_check.clone(),
                    sign_val: String::new(),
                    holder_node_alias: String::new(),
                    bytes_read: 0,
                    error_code: code.to_owned(),
                    error_msg: msg,
                }
            }
        }
    }

    async fn resolve_download_for_assist(
        &self,
        driver_name: &str,
        file_path: &str,
        pick_code: &str,
    ) -> Result<DownloadInfo> {
        if let Some(cached) = self.dl_cache.get(driver_name, pick_code, ASSIST_UA) {
            return Ok(cached);
        }

        // Route directly to target 115 account by `published.driver_name` when available.
        let target_driver = if !driver_name.is_empty() && driver_name != "115" {
            self.pool115.driver_by_name(driver_name)
        } else {
            self.pool115.primary_driver()
        };

        let info = if let Some(drv) = target_driver {
            drv.resolve_download(pick_code, ASSIST_UA).await?
        } else {
            let stream = self
                .pool115
                .resolve_stream_with_options(
                    &StreamRequest {
                        path: file_path.to_owned(),
                        pick_code: Some(pick_code.to_owned()),
                        user_agent: ASSIST_UA.to_owned(),
                        client_ip: String::new(),
                        force_refresh: false,
                    },
                    RequestPriority::Background,
                    false,
                )
                .await?;
            DownloadInfo {
                url: stream.url,
                headers: stream.headers,
                file_name: String::new(),
                file_size: 0,
                pick_code: pick_code.to_owned(),
            }
        };

        self.dl_cache
            .set(driver_name, pick_code, ASSIST_UA, info.clone());
        Ok(info)
    }

    async fn fetch_range_bytes(
        &self,
        dl: &DownloadInfo,
        start: u64,
        end: u64,
        span: u64,
    ) -> Result<Vec<u8>> {
        let mut builder = self
            .http
            .get(&dl.url)
            .header(RANGE, format!("bytes={start}-{end}"))
            .header("User-Agent", ASSIST_UA);
        for (k, v) in &dl.headers {
            if !k.eq_ignore_ascii_case("range") {
                builder = builder.header(k, v);
            }
        }
        let mut resp = builder
            .send()
            .await
            .map_err(|e| HexError::Network(format!("hexpool range fetch failed: {e}")))?;
        if resp.status() != reqwest::StatusCode::PARTIAL_CONTENT {
            return Err(HexError::Upstream {
                code: resp.status().as_u16() as i64,
                message: format!(
                    "expected HTTP 206 Partial Content for range fetch, got {}",
                    resp.status()
                ),
            });
        }
        let max_bytes = span as usize;
        if let Some(cl) = resp.content_length()
            && cl > span
        {
            return Err(HexError::Upstream {
                code: 206,
                message: format!("range response Content-Length {cl} exceeds requested span {span}"),
            });
        }
        let mut body = Vec::with_capacity(max_bytes);
        while let Some(chunk) = resp
            .chunk()
            .await
            .map_err(|e| HexError::Network(format!("hexpool range read failed: {e}")))?
        {
            if body.len().saturating_add(chunk.len()) > max_bytes {
                return Err(HexError::Upstream {
                    code: 206,
                    message: format!("range response exceeded requested span ({max_bytes} bytes)"),
                });
            }
            body.extend_from_slice(&chunk);
        }
        if body.len() != max_bytes {
            return Err(HexError::Upstream {
                code: 206,
                message: format!(
                    "range response short read: expected {max_bytes} bytes, got {}",
                    body.len()
                ),
            });
        }
        Ok(body)
    }

    /// Receive a batch of remote HexPool resources into a local 115 account via rapid upload,
    /// handling 115 `status == 7` secondary Range SHA-1 challenges via `HexPoolGatewayClient`
    /// and recording every item in Stage 1B `hexpool_transfer_logs`.
    pub async fn receive_batch_instant_transfer(
        &self,
        gateway: &HexPoolGatewayClient,
        items: &[ReceiveItemInput],
        receive_driver_name: Option<&str>,
        receive_dir_path: Option<&str>,
    ) -> Result<ReceiveBatchResult> {
        let cfg = self.config().unwrap_or_default();
        let target_driver_name = receive_driver_name
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| cfg.receive_driver.trim());
        let target_dir_path = receive_dir_path
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| {
                if cfg.receive_dir.trim().is_empty() {
                    cfg.effective_receive_dir()
                } else {
                    cfg.receive_dir.trim()
                }
            });

        let driver = if !target_driver_name.is_empty() && target_driver_name != "115" {
            self.pool115.driver_by_name(target_driver_name)
        } else {
            self.pool115.primary_driver()
        }
        .ok_or_else(|| {
            HexError::NotFound(format!(
                "115 receive driver not available: {target_driver_name}"
            ))
        })?;

        let dir_id = driver.ensure_dir_path(target_dir_path).await?;
        let existing_children = driver.list_dir(&dir_id).await.unwrap_or_default();
        let mut existing_by_sha1: HashMap<String, String> = HashMap::new();
        for f in existing_children {
            if !f.is_dir && !f.sha1.trim().is_empty() {
                existing_by_sha1.insert(f.sha1.trim().to_ascii_uppercase(), f.pick_code);
            }
        }

        let mut result = ReceiveBatchResult {
            total: items.len(),
            ..Default::default()
        };

        for item in items {
            let started = Instant::now();
            let norm_sha1 = match validate_sha1(&item.sha1) {
                Ok(s) => s,
                Err(e) => {
                    result.failed += 1;
                    result.outcomes.push(ReceiveItemOutcome {
                        sha1: item.sha1.clone(),
                        file_name: item.file_name.clone(),
                        status: "failed".into(),
                        error_message: e.to_string(),
                        latency_ms: started.elapsed().as_millis() as i64,
                        ..Default::default()
                    });
                    continue;
                }
            };

            if let Some(pc) = existing_by_sha1.get(&norm_sha1) {
                result.existed += 1;
                result.succeeded += 1;
                let latency_ms = started.elapsed().as_millis() as i64;
                let _ = self
                    .record_transfer_log(
                        "receive",
                        &norm_sha1,
                        &item.file_name,
                        "local_cache",
                        "existed",
                        latency_ms,
                        "",
                    )
                    .await;
                result.outcomes.push(ReceiveItemOutcome {
                    sha1: norm_sha1,
                    file_name: item.file_name.clone(),
                    status: "existed".into(),
                    existed: true,
                    pick_code: pc.clone(),
                    error_message: String::new(),
                    latency_ms,
                });
                continue;
            }

            let init_res = driver
                .rapid_upload_single(
                    item.file_size.max(0) as u64,
                    &item.file_name,
                    &dir_id,
                    &norm_sha1,
                    "",
                    "",
                )
                .await;

            let final_res = match init_res {
                Ok(init) if init.status == 2 => Ok((init.pick_code, String::new())),
                Ok(init) if init.status == 7 => {
                    // Request secondary Range SHA-1 verification from a federation holder node.
                    let chal_req = ChallengeRequest {
                        request_id: format!("req_{}", Uuid::now_v7().simple()),
                        sha1: norm_sha1.clone(),
                        sign_check: init.sign_check.clone(),
                        deadline_unix: Utc::now().timestamp() + 45,
                        pick_code: String::new(),
                        requester: cfg.node_id.clone(),
                    };
                    match gateway.request_challenge(&chal_req).await {
                        Ok(chal_resp) if chal_resp.ok && !chal_resp.sign_val.trim().is_empty() => {
                            let peer = chal_resp.holder_node_alias.clone();
                            match driver
                                .rapid_upload_single(
                                    item.file_size.max(0) as u64,
                                    &item.file_name,
                                    &dir_id,
                                    &norm_sha1,
                                    &init.sign_key,
                                    chal_resp.sign_val.trim(),
                                )
                                .await
                            {
                                Ok(r2) if r2.status == 2 => Ok((r2.pick_code, peer)),
                                Ok(r2) => Err(HexError::Upstream {
                                    code: r2.status as i64,
                                    message: format!(
                                        "115 rapid upload after challenge returned status={}",
                                        r2.status
                                    ),
                                }),
                                Err(e) => Err(e),
                            }
                        }
                        Ok(chal_resp) => Err(HexError::Upstream {
                            code: 7,
                            message: format!(
                                "challenge rejected ({}): {}",
                                chal_resp.error_code, chal_resp.error_msg
                            ),
                        }),
                        Err(e) => Err(e),
                    }
                }
                Ok(init) => Err(HexError::Upstream {
                    code: init.status as i64,
                    message: format!("115 rapid upload miss (status={})", init.status),
                }),
                Err(e) => Err(e),
            };

            let latency_ms = started.elapsed().as_millis() as i64;
            match final_res {
                Ok((pick_code, peer)) => {
                    result.succeeded += 1;
                    existing_by_sha1.insert(norm_sha1.clone(), pick_code.clone());
                    let _ = self
                        .record_transfer_log(
                            "receive",
                            &norm_sha1,
                            &item.file_name,
                            &peer,
                            "success",
                            latency_ms,
                            "",
                        )
                        .await;
                    result.outcomes.push(ReceiveItemOutcome {
                        sha1: norm_sha1,
                        file_name: item.file_name.clone(),
                        status: "success".into(),
                        existed: false,
                        pick_code,
                        error_message: String::new(),
                        latency_ms,
                    });
                }
                Err(err) => {
                    result.failed += 1;
                    let msg = err.to_string();
                    let _ = self
                        .record_transfer_log(
                            "receive",
                            &norm_sha1,
                            &item.file_name,
                            "",
                            "failed",
                            latency_ms,
                            &msg,
                        )
                        .await;
                    result.outcomes.push(ReceiveItemOutcome {
                        sha1: norm_sha1,
                        file_name: item.file_name.clone(),
                        status: "failed".into(),
                        existed: false,
                        pick_code: String::new(),
                        error_message: msg,
                        latency_ms,
                    });
                }
            }
        }

        Ok(result)
    }
}

// =============================================================================
// WebSocket Reverse Tunnel Client (`tokio-tungstenite`)
// =============================================================================

/// Build a `wss://` or `ws://` HexPool tunnel URL from an `https://`/`http://` `pool_url`.
pub fn build_ws_url(pool_url: &str) -> Result<String> {
    let trimmed = pool_url.trim().trim_end_matches('/');
    if trimmed.is_empty() {
        return Err(HexError::Config("hexpool pool_url is empty".into()));
    }
    let base = if let Some(rest) = trimmed.strip_prefix("https://") {
        format!("wss://{rest}")
    } else if let Some(rest) = trimmed.strip_prefix("http://") {
        format!("ws://{rest}")
    } else if trimmed.starts_with("wss://") || trimmed.starts_with("ws://") {
        trimmed.to_owned()
    } else {
        return Err(HexError::Config(format!(
            "unsupported hexpool pool_url scheme: {pool_url}"
        )));
    };
    if base.ends_with("/hexpool/v1/ws") {
        Ok(base)
    } else {
        Ok(format!("{base}/hexpool/v1/ws"))
    }
}

/// Persistent `wss://` reverse tunnel client for NAT-traversed HexPool nodes:
/// - Connects with `Authorization: Bearer {node_token}`
/// - Sends periodic JSON `ping` heartbeats (default 25s) and replies to server `ping` with `pong`
/// - Routes inbound `challenge_req` messages to `HexPoolService::handle_challenge_protocol`
///   and writes `challenge_resp` frames back over the tunnel (strictly without `pick_code`)
/// - Exponential backoff reconnect (`1s..=30s`) until shutdown signal triggers
#[derive(Clone)]
pub struct HexPoolTunnelClient {
    service: HexPoolService,
    ws_url: String,
    node_token: String,
    ping_interval: Duration,
    initial_backoff: Duration,
    max_backoff: Duration,
}

impl HexPoolTunnelClient {
    pub fn new(
        service: HexPoolService,
        pool_url: &str,
        node_token: impl Into<String>,
    ) -> Result<Self> {
        let ws_url = build_ws_url(pool_url)?;
        Ok(Self {
            service,
            ws_url,
            node_token: node_token.into().trim().to_owned(),
            ping_interval: Duration::from_secs(DEFAULT_WS_PING_SECS),
            initial_backoff: Duration::from_secs(1),
            max_backoff: Duration::from_secs(30),
        })
    }

    pub fn with_timings(
        mut self,
        ping_interval: Duration,
        initial_backoff: Duration,
        max_backoff: Duration,
    ) -> Self {
        self.ping_interval = ping_interval.max(Duration::from_millis(50));
        self.initial_backoff = initial_backoff.max(Duration::from_millis(10));
        self.max_backoff = max_backoff.max(self.initial_backoff);
        self
    }

    pub fn ws_url(&self) -> &str {
        &self.ws_url
    }

    pub fn ws_connected(&self) -> bool {
        self.service.ws_connected()
    }

    /// Connect once and process messages until disconnection or shutdown signal.
    /// Toggles `HexPoolService::ws_connected()` via an RAII guard so every disconnect/error/abort
    /// accurately clears connectivity, and spawns incoming `challenge_req` handling asynchronously
    /// so slow Range SHA-1 calculations NEVER stall heartbeats or ping/pong responses.
    pub async fn run_once(&self, shutdown: &mut watch::Receiver<bool>) -> Result<()> {
        struct WsConnectedGuard(Arc<AtomicBool>);
        impl Drop for WsConnectedGuard {
            fn drop(&mut self) {
                self.0.store(false, Ordering::SeqCst);
            }
        }

        let mut req = self
            .ws_url
            .as_str()
            .into_client_request()
            .map_err(|e| HexError::Config(format!("invalid ws request: {e}")))?;
        if !self.node_token.is_empty() {
            let val = HeaderValue::from_str(&format!("Bearer {}", self.node_token))
                .map_err(|e| HexError::Config(format!("invalid node_token header: {e}")))?;
            req.headers_mut().insert("Authorization", val);
        }

        let (ws_stream, _) = tokio_tungstenite::connect_async(req)
            .await
            .map_err(|e| HexError::Network(format!("hexpool ws connect failed: {e}")))?;
        self.service.set_ws_connected(true);
        let _connected_guard = WsConnectedGuard(self.service.ws_connected_flag());

        let (mut write, mut read) = ws_stream.split();
        let (out_tx, mut out_rx) = tokio::sync::mpsc::channel::<WsFrame>(64);
        let mut ping_ticker = tokio::time::interval(self.ping_interval);
        ping_ticker.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        // Consume immediate first tick so first ping fires after `ping_interval`.
        ping_ticker.tick().await;

        loop {
            tokio::select! {
                _ = shutdown.changed() => {
                    if *shutdown.borrow() {
                        let _ = write.send(WsFrame::Close(None)).await;
                        return Ok(());
                    }
                }
                _ = ping_ticker.tick() => {
                    let ping_msg = WsMessage {
                        msg_type: WS_TYPE_PING.to_owned(),
                        ts: Utc::now().timestamp(),
                        ..Default::default()
                    };
                    if let Ok(txt) = serde_json::to_string(&ping_msg)
                        && let Err(e) = write.send(WsFrame::Text(txt.into())).await
                    {
                        return Err(HexError::Network(format!("hexpool ws ping failed: {e}")));
                    }
                }
                Some(outbound) = out_rx.recv() => {
                    if let Err(e) = write.send(outbound).await {
                        return Err(HexError::Network(format!("hexpool ws send resp failed: {e}")));
                    }
                }
                incoming = read.next() => {
                    match incoming {
                        Some(Ok(WsFrame::Text(txt))) => {
                            let Ok(msg) = serde_json::from_str::<WsMessage>(&txt) else {
                                debug!("ignoring malformed hexpool ws text frame");
                                continue;
                            };
                            match msg.msg_type.as_str() {
                                WS_TYPE_PING => {
                                    let pong = WsMessage {
                                        msg_type: WS_TYPE_PONG.to_owned(),
                                        ts: Utc::now().timestamp(),
                                        ..Default::default()
                                    };
                                    if let Ok(out) = serde_json::to_string(&pong) {
                                        let _ = write.send(WsFrame::Text(out.into())).await;
                                    }
                                }
                                WS_TYPE_PONG => {}
                                WS_TYPE_CHALLENGE_REQ => {
                                    let chal_req = ChallengeRequest {
                                        request_id: msg.request_id.clone(),
                                        sha1: msg.sha1.clone(),
                                        sign_check: msg.sign_check.clone(),
                                        deadline_unix: msg.deadline_unix,
                                        pick_code: String::new(),
                                        requester: "ws_tunnel".into(),
                                    };
                                    let service = self.service.clone();
                                    let reply_tx = out_tx.clone();
                                    tokio::spawn(async move {
                                        let resp = service.handle_challenge_protocol(&chal_req).await;
                                        let reply = WsMessage {
                                            msg_type: WS_TYPE_CHALLENGE_RESP.to_owned(),
                                            ts: Utc::now().timestamp(),
                                            request_id: resp.request_id,
                                            sha1: resp.sha1,
                                            sign_check: resp.sign_check,
                                            deadline_unix: 0,
                                            ok: resp.ok,
                                            sign_val: resp.sign_val,
                                            error_code: resp.error_code,
                                            error_msg: resp.error_msg,
                                        };
                                        if let Ok(out) = serde_json::to_string(&reply) {
                                            let _ = reply_tx.send(WsFrame::Text(out.into())).await;
                                        }
                                    });
                                }
                                _ => {}
                            }
                        }
                        Some(Ok(WsFrame::Ping(payload))) => {
                            let _ = write.send(WsFrame::Pong(payload)).await;
                        }
                        Some(Ok(WsFrame::Close(_))) | None => {
                            return Err(HexError::Network("hexpool ws closed by remote".into()));
                        }
                        Some(Err(e)) => {
                            return Err(HexError::Network(format!("hexpool ws read error: {e}")));
                        }
                        _ => {}
                    }
                }
            }
        }
    }

    /// Run persistently with exponential backoff reconnection until `*shutdown.borrow() == true`.
    pub async fn run_with_reconnect(&self, mut shutdown: watch::Receiver<bool>) {
        let mut backoff = self.initial_backoff;
        while !*shutdown.borrow() {
            let connected_at = Instant::now();
            match self.run_once(&mut shutdown).await {
                Ok(()) => break,
                Err(err) => {
                    if *shutdown.borrow() {
                        break;
                    }
                    if connected_at.elapsed() >= Duration::from_secs(30) {
                        backoff = self.initial_backoff;
                    }
                    warn!(ws_url = %self.ws_url, error = %err, retry_ms = backoff.as_millis() as u64, "hexpool ws tunnel disconnected; scheduling reconnect");
                    tokio::select! {
                        _ = shutdown.changed() => {
                            if *shutdown.borrow() {
                                break;
                            }
                        }
                        _ = tokio::time::sleep(backoff) => {}
                    }
                    backoff = (backoff * 2).min(self.max_backoff);
                }
            }
        }
    }
}

pub type SharedHexPoolService = Arc<HexPoolService>;

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn assist_limiter_enforces_fast_fail_qps_hourly_and_daily_caps() {
        let limiter = AssistLimiter::new(2, Duration::ZERO, 2, 5);
        let p1 = limiter.acquire().await.unwrap();
        drop(p1);
        let p2 = limiter.acquire().await.unwrap();
        drop(p2);
        let err = limiter.acquire().await.unwrap_err();
        assert!(matches!(err, HexError::RateLimited(_)));
        assert!(err.to_string().contains("hourly cap"));

        let daily_limiter = AssistLimiter::new(2, Duration::ZERO, 10, 1);
        let _p = daily_limiter.acquire().await.unwrap();
        let err2 = daily_limiter.acquire().await.unwrap_err();
        assert!(matches!(err2, HexError::RateLimited(_)));
        assert!(err2.to_string().contains("daily cap"));

        // 0.2 QPS fast-fail must reject immediately without sleeping
        let qps_limiter = AssistLimiter::new_from_qps(0.2, 60, 300, 2);
        let t0 = Instant::now();
        let p = qps_limiter.acquire().await.unwrap();
        drop(p);
        let fast_err = qps_limiter.acquire().await.unwrap_err();
        assert!(matches!(fast_err, HexError::RateLimited(_)));
        assert!(t0.elapsed() < Duration::from_millis(500), "must fast-fail without sleeping 5s");
    }

    #[test]
    fn p0_07_challenge_response_omits_pick_code_and_enforces_256k_and_hmac() {
        let resp = ChallengeResponse {
            request_id: "req-1".into(),
            ok: true,
            sha1: "A".repeat(40),
            sign_check: "0-1023".into(),
            sign_val: "B".repeat(40),
            holder_node_alias: "node-a".into(),
            bytes_read: 1024,
            error_code: String::new(),
            error_msg: String::new(),
        };
        let serialized = serde_json::to_string(&resp).unwrap();
        assert!(!serialized.contains("pick_code"));

        // 256 KiB exact ok; 256 KiB + 1 rejected; end >= file_size rejected
        assert!(validate_sign_check("0-262143", 500_000).is_ok());
        assert!(validate_sign_check("0-262144", 500_000).is_err());
        assert!(validate_sign_check("0-1023", 1023).is_err());
        assert!(validate_sha1("a".repeat(40).as_str()).is_ok());
        assert!(validate_sha1("short").is_err());

        // Strict callback_secret HMAC verification
        let mut cfg = HexPoolConfig::default();
        assert!(verify_webhook_signature_at(&cfg, "1700000000", "sha256=dead", b"{}", 1700000000).is_err());
        cfg.callback_secret = "cb-secret-123".into();
        let sig = compute_webhook_signature("cb-secret-123", 1700000000, b"{\"a\":1}");
        assert!(verify_webhook_signature_at(&cfg, "1700000000", &sig, b"{\"a\":1}", 1700000010).is_ok());
        assert!(verify_webhook_signature_at(&cfg, "1700000000", &sig, b"{\"a\":1}", 1700000500).is_err());
        assert_eq!(build_ws_url("https://pool.example.com/").unwrap(), "wss://pool.example.com/hexpool/v1/ws");
    }
}
