//! HexPool P2P rapid-upload pool service:
//! - Published allowlist management (preserves user_disabled)
//! - Browse / search published resources & transfer logs
//! - 115 status=7 Range SHA-1 challenge responder using single Range GET

use std::collections::VecDeque;
use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::Utc;
use hexgate_core::budget::RequestPriority;
use hexgate_core::{HexError, Result, StreamRequest};
use hexgate_db::{HexPoolPublishedFileRow, Store};
use hexgate_p115::Pool115;
use reqwest::header::RANGE;
use serde::{Deserialize, Serialize};
use sha1::{Digest as _, Sha1};
use sqlx::FromRow;
use tokio::sync::{Mutex, OwnedSemaphorePermit, Semaphore};

const ASSIST_MAX_CONCURRENCY: usize = 2;
const ASSIST_MIN_INTERVAL: Duration = Duration::from_secs(2); // <= 0.5 QPS
const ASSIST_HOURLY_CAP: usize = 60;
const ASSIST_DAILY_CAP: usize = 300;

struct AssistRateState {
    next_allowed_at: Option<Instant>,
    hour_timestamps: VecDeque<Instant>,
    day_timestamps: VecDeque<Instant>,
}

/// Dedicated rate/concurrency/quota limiter protecting 115 accounts from HexPool assist storms
/// (Go parity: concurrency <= 2, <= 0.5 QPS, <= 60/hour, <= 300/day).
#[derive(Clone)]
pub struct AssistLimiter {
    semaphore: Arc<Semaphore>,
    min_interval: Duration,
    hourly_cap: usize,
    daily_cap: usize,
    state: Arc<Mutex<AssistRateState>>,
}

impl AssistLimiter {
    pub fn default_limits() -> Self {
        Self::new(
            ASSIST_MAX_CONCURRENCY,
            ASSIST_MIN_INTERVAL,
            ASSIST_HOURLY_CAP,
            ASSIST_DAILY_CAP,
        )
    }

    pub fn new(
        max_concurrency: usize,
        min_interval: Duration,
        hourly_cap: usize,
        daily_cap: usize,
    ) -> Self {
        Self {
            semaphore: Arc::new(Semaphore::new(max_concurrency.max(1))),
            min_interval,
            hourly_cap: hourly_cap.max(1),
            daily_cap: daily_cap.max(1),
            state: Arc::new(Mutex::new(AssistRateState {
                next_allowed_at: None,
                hour_timestamps: VecDeque::new(),
                day_timestamps: VecDeque::new(),
            })),
        }
    }

    pub async fn acquire(&self) -> Result<OwnedSemaphorePermit> {
        let permit = self
            .semaphore
            .clone()
            .acquire_owned()
            .await
            .map_err(|_| HexError::Other("hexpool assist semaphore closed".into()))?;

        let sleep_dur = {
            let mut st = self.state.lock().await;
            let now = Instant::now();
            let hour_ago = now.checked_sub(Duration::from_secs(3600));
            if let Some(cutoff) = hour_ago {
                while st.hour_timestamps.front().is_some_and(|t| *t < cutoff) {
                    st.hour_timestamps.pop_front();
                }
            }
            let day_ago = now.checked_sub(Duration::from_secs(86400));
            if let Some(cutoff) = day_ago {
                while st.day_timestamps.front().is_some_and(|t| *t < cutoff) {
                    st.day_timestamps.pop_front();
                }
            }
            if st.hour_timestamps.len() >= self.hourly_cap {
                return Err(HexError::RateLimited(format!(
                    "hexpool assist hourly cap reached ({}/{})",
                    st.hour_timestamps.len(),
                    self.hourly_cap
                )));
            }
            if st.day_timestamps.len() >= self.daily_cap {
                return Err(HexError::RateLimited(format!(
                    "hexpool assist daily cap reached ({}/{})",
                    st.day_timestamps.len(),
                    self.daily_cap
                )));
            }
            let wait = st
                .next_allowed_at
                .and_then(|t| t.checked_duration_since(now))
                .unwrap_or(Duration::ZERO);
            let scheduled = now + wait;
            st.next_allowed_at = Some(scheduled + self.min_interval);
            st.hour_timestamps.push_back(scheduled);
            st.day_timestamps.push_back(scheduled);
            wait
        };

        if !sleep_dur.is_zero() {
            tokio::time::sleep(sleep_dur).await;
        }
        Ok(permit)
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ChallengeRequest {
    pub sha1: String,
    pub sign_check: String,
    #[serde(default)]
    pub pick_code: String,
    #[serde(default)]
    pub requester: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ChallengeResponse {
    pub sha1: String,
    pub sign_check: String,
    pub sign_val: String,
    pub pick_code: String,
    pub bytes_read: usize,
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

#[derive(Clone)]
pub struct HexPoolService {
    store: Store,
    pool115: Pool115,
    http: reqwest::Client,
    assist_limiter: AssistLimiter,
}

impl HexPoolService {
    pub fn new(store: Store, pool115: Pool115) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        Self {
            store,
            pool115,
            http,
            assist_limiter: AssistLimiter::default_limits(),
        }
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
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            r#"INSERT INTO hexpool_transfer_logs
               (direction, sha1, file_name, peer_node_id, status, latency_ms, error_message, created_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?)"#,
        )
        .bind(direction)
        .bind(sha1)
        .bind(file_name)
        .bind(peer_node_id)
        .bind(status)
        .bind(latency_ms)
        .bind(error_message)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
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

    /// Answer a 115 status=7 `sign_check` ("start-end" inclusive) challenge by fetching ONLY that
    /// byte range via the 115 direct URL and returning uppercase SHA-1.
    pub async fn answer_challenge(&self, req: &ChallengeRequest) -> Result<ChallengeResponse> {
        let started = Instant::now();
        let (start, end) = parse_sign_check(&req.sign_check)?;
        let span = end.saturating_sub(start).saturating_add(1);
        if span == 0 || span > 16 * 1024 * 1024 {
            return Err(HexError::InvalidInput(format!(
                "challenge range too large or empty: {start}-{end}"
            )));
        }

        let published = self
            .store
            .find_hexpool_published_by_sha1(&req.sha1)
            .await?
            .ok_or_else(|| HexError::NotFound(format!("sha1 not in allowlist: {}", req.sha1)))?;

        let pick_code = published.pick_code.trim().to_owned();
        if pick_code.is_empty() {
            return Err(HexError::InvalidInput(
                "published item missing trusted pick_code".into(),
            ));
        }

        let _assist_permit = self.assist_limiter.acquire().await?;

        let stream = self
            .pool115
            .resolve_stream_with_options(
                &StreamRequest {
                    path: published.file_path.clone(),
                    pick_code: Some(pick_code.clone()),
                    user_agent: "Mozilla/5.0 Hexgate-Rust".into(),
                    client_ip: String::new(),
                    force_refresh: false,
                },
                RequestPriority::Background,
                false,
            )
            .await?;

        let mut builder = self
            .http
            .get(&stream.url)
            .header(RANGE, format!("bytes={start}-{end}"))
            .header("User-Agent", "Mozilla/5.0 Hexgate-Rust");
        for (k, v) in &stream.headers {
            builder = builder.header(k, v);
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
        let mut body = Vec::with_capacity(max_bytes.min(1024 * 1024));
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
        let sign_val = sha1_upper_hex(&body);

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
            sha1: published.sha1,
            sign_check: req.sign_check.clone(),
            sign_val,
            pick_code,
            bytes_read: body.len(),
        })
    }
}

pub fn parse_sign_check(raw: &str) -> Result<(u64, u64)> {
    let mut parts = raw.trim().split('-');
    let start: u64 = parts
        .next()
        .and_then(|s| s.parse().ok())
        .ok_or_else(|| HexError::InvalidInput(format!("invalid sign_check: {raw}")))?;
    let end: u64 = parts
        .next()
        .and_then(|s| s.parse().ok())
        .ok_or_else(|| HexError::InvalidInput(format!("invalid sign_check: {raw}")))?;
    if end < start {
        return Err(HexError::InvalidInput(format!(
            "sign_check end < start: {raw}"
        )));
    }
    Ok((start, end))
}

pub fn sha1_upper_hex(data: &[u8]) -> String {
    let mut h = Sha1::new();
    h.update(data);
    hex::encode_upper(h.finalize())
}

pub type SharedHexPoolService = Arc<HexPoolService>;

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn assist_limiter_enforces_hourly_and_daily_caps() {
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
    }
}
