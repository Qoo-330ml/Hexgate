//! HexPool P2P rapid-upload pool service:
//! - Published allowlist management (preserves user_disabled)
//! - Browse / search published resources & transfer logs
//! - 115 status=7 Range SHA-1 challenge responder using single Range GET

use std::sync::Arc;
use std::time::Instant;

use chrono::Utc;
use hexgate_core::{HexError, Result, StreamRequest};
use hexgate_db::{HexPoolPublishedFileRow, Store};
use hexgate_p115::Pool115;
use reqwest::header::RANGE;
use serde::{Deserialize, Serialize};
use sha1::{Digest as _, Sha1};
use sqlx::FromRow;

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

        let stream = self
            .pool115
            .resolve_stream(&StreamRequest {
                path: published.file_path.clone(),
                pick_code: Some(pick_code.clone()),
                user_agent: "Mozilla/5.0 Hexgate-Rust".into(),
                client_ip: String::new(),
                force_refresh: false,
            })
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
