//! Emby / Lux playback monitor:
//! - Lock-free active playback session tracking
//! - Concurrent IP / device anomaly risk detection
//! - Daily playback stats with deduplication

use std::collections::HashSet;
use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::{Duration as ChronoDuration, Utc};
use dashmap::DashMap;
use hexgate_core::{HexError, Result};
use hexgate_db::Store;
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ActivePlaybackSession {
    pub session_id: String,
    pub user_id: String,
    pub user_name: String,
    pub item_id: String,
    pub item_name: String,
    pub client_ip: String,
    pub device_name: String,
    pub client_name: String,
    pub started_at: String,
    pub last_seen_at: String,
    #[serde(skip)]
    pub last_seen_instant: Option<Instant>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RiskAlert {
    pub user_id: String,
    pub user_name: String,
    pub risk_type: String,
    pub detail: String,
    pub distinct_ips: usize,
    pub threshold: usize,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MonitorStatus {
    pub active_sessions: usize,
    pub active_users: usize,
    pub sessions: Vec<ActivePlaybackSession>,
}

#[derive(Clone)]
pub struct EmbyMonitorService {
    store: Store,
    sessions: Arc<DashMap<String, ActivePlaybackSession>>,
    session_ttl: Duration,
}

impl EmbyMonitorService {
    pub fn new(store: Store) -> Self {
        Self {
            store,
            sessions: Arc::new(DashMap::new()),
            session_ttl: Duration::from_secs(180),
        }
    }

    /// Record or heartbeat a playback session; returns a `RiskAlert` if IP threshold is exceeded.
    pub async fn record_playback(
        &self,
        mut session: ActivePlaybackSession,
        ip_threshold: usize,
    ) -> Result<Option<RiskAlert>> {
        let now = Utc::now();
        let now_iso = now.to_rfc3339();
        if session.started_at.is_empty() {
            session.started_at = now_iso.clone();
        }
        session.last_seen_at = now_iso.clone();
        session.last_seen_instant = Some(Instant::now());

        self.sessions.insert(session.session_id.clone(), session.clone());

        // Deduplicated daily playback stat (10-minute window per user+item).
        let date = now.format("%Y-%m-%d").to_string();
        let dedupe_key = format!("{}:{}", session.user_id, session.item_id);
        let ttl_iso = (now + ChronoDuration::minutes(10)).to_rfc3339();
        let _ = self
            .store
            .record_playback_daily_stat(&date, &dedupe_key, &ttl_iso)
            .await;

        // Check concurrent distinct IPs for this user.
        let threshold = ip_threshold.max(1);
        let distinct_ips: HashSet<String> = self
            .sessions
            .iter()
            .filter(|e| e.value().user_id == session.user_id && !e.value().client_ip.is_empty())
            .map(|e| e.value().client_ip.clone())
            .collect();

        if distinct_ips.len() > threshold {
            let alert = RiskAlert {
                user_id: session.user_id.clone(),
                user_name: session.user_name.clone(),
                risk_type: "concurrent_ip_exceeded".into(),
                detail: format!(
                    "user {} active on {} distinct IPs (threshold {}): {:?}",
                    session.user_name,
                    distinct_ips.len(),
                    threshold,
                    distinct_ips
                ),
                distinct_ips: distinct_ips.len(),
                threshold,
            };
            let _ = sqlx::query(
                r#"INSERT INTO emby_risk_events
                   (user_id, user_name, risk_type, severity, detail, ips_json, action_taken, created_at)
                   VALUES (?, ?, ?, 'high', ?, ?, 'alerted', ?)"#,
            )
            .bind(&alert.user_id)
            .bind(&alert.user_name)
            .bind(&alert.risk_type)
            .bind(&alert.detail)
            .bind(serde_json::to_string(&distinct_ips).unwrap_or_default())
            .bind(&now_iso)
            .execute(self.store.pool())
            .await;
            return Ok(Some(alert));
        }

        Ok(None)
    }

    pub fn stop_session(&self, session_id: &str) {
        self.sessions.remove(session_id);
    }

    pub fn gc_stale_sessions(&self) -> usize {
        let now = Instant::now();
        let before = self.sessions.len();
        self.sessions.retain(|_, v| {
            v.last_seen_instant
                .is_none_or(|t| now.saturating_duration_since(t) < self.session_ttl)
        });
        before.saturating_sub(self.sessions.len())
    }

    pub fn status(&self) -> MonitorStatus {
        self.gc_stale_sessions();
        let sessions: Vec<ActivePlaybackSession> =
            self.sessions.iter().map(|e| e.value().clone()).collect();
        let users: HashSet<&str> = sessions.iter().map(|s| s.user_id.as_str()).collect();
        MonitorStatus {
            active_sessions: sessions.len(),
            active_users: users.len(),
            sessions,
        }
    }

    pub async fn recent_risk_events(
        &self,
        limit: i64,
    ) -> Result<Vec<(i64, String, String, String, String, String)>> {
        sqlx::query_as(
            "SELECT id, user_id, user_name, risk_type, detail, created_at FROM emby_risk_events ORDER BY id DESC LIMIT ?",
        )
        .bind(limit.clamp(1, 200))
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }
}
