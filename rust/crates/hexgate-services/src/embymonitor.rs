//! Emby / Lux playback monitor, user lifecycle, groups, invites & risk alerting.

use std::collections::HashSet;
use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::{Duration as ChronoDuration, Utc};
use dashmap::DashMap;
use hexgate_core::{HexError, Result};
use hexgate_db::{EmbyUserAccountRow, Store};
use serde::{Deserialize, Serialize};
use sha2::{Digest as _, Sha256};
use sqlx::FromRow;
use uuid::Uuid;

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

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct EmbyRiskEventRow {
    pub id: i64,
    pub rule_type: String,
    pub action: String,
    pub result: String,
    pub emby_user_id: String,
    pub emby_user_name: String,
    pub session_id: String,
    pub item_id: String,
    pub media: String,
    pub ip: String,
    pub client: String,
    pub device: String,
    pub active_count: i64,
    pub threshold: i64,
    pub message: String,
    pub details: String,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct EmbyPlaybackSessionRow {
    pub id: i64,
    pub session_id: String,
    pub emby_user_id: String,
    pub emby_user_name: String,
    pub item_id: String,
    pub media: String,
    pub ip: String,
    pub client: String,
    pub device: String,
    pub started_at: String,
    pub ended_at: Option<String>,
    pub duration_seconds: i64,
    pub last_progress_percent: f64,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct EmbyUserGroupRow {
    pub id: String,
    pub name: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct EmbyInviteRow {
    pub code: String,
    pub expires_at: String,
    pub max_uses: i64,
    pub used_count: i64,
    pub group_id: String,
    pub library_scope: String,
    pub account_valid_days: i64,
    pub inviter_emby_user_id: String,
    pub invitee_emby_user_id: String,
    pub invitee_emby_user_name: String,
    pub cost_granules: i64,
    pub note: String,
    pub is_active: bool,
    pub created_by: String,
    pub created_at: String,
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

        self.sessions
            .insert(session.session_id.clone(), session.clone());

        let _ = sqlx::query(
            r#"INSERT INTO emby_playback_sessions
               (session_id, emby_user_id, emby_user_name, item_id, media, ip, client, device, started_at, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"#,
        )
        .bind(&session.session_id)
        .bind(&session.user_id)
        .bind(&session.user_name)
        .bind(&session.item_id)
        .bind(&session.item_name)
        .bind(&session.client_ip)
        .bind(&session.client_name)
        .bind(&session.device_name)
        .bind(&session.started_at)
        .bind(&now_iso)
        .bind(&now_iso)
        .execute(self.store.pool())
        .await;

        let date = now.format("%Y-%m-%d").to_string();
        let dedupe_key = format!("{}:{}", session.user_id, session.item_id);
        let ttl_iso = (now + ChronoDuration::minutes(10)).to_rfc3339();
        let _ = self
            .store
            .record_playback_daily_stat(&date, &dedupe_key, &ttl_iso)
            .await;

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
            sqlx::query(
                r#"INSERT INTO emby_risk_events
                   (rule_type, action, result, emby_user_id, emby_user_name, session_id, item_id, media,
                    ip, client, device, active_count, threshold, message, details, created_at)
                   VALUES (?, 'alert', 'alerted', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"#,
            )
            .bind(&alert.risk_type)
            .bind(&alert.user_id)
            .bind(&alert.user_name)
            .bind(&session.session_id)
            .bind(&session.item_id)
            .bind(&session.item_name)
            .bind(&session.client_ip)
            .bind(&session.client_name)
            .bind(&session.device_name)
            .bind(alert.distinct_ips as i64)
            .bind(alert.threshold as i64)
            .bind(&alert.detail)
            .bind(serde_json::to_string(&distinct_ips).unwrap_or_default())
            .bind(&now_iso)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
            return Ok(Some(alert));
        }

        Ok(None)
    }

    pub fn stop_session(&self, session_id: &str) -> bool {
        self.sessions.remove(session_id).is_some()
    }

    pub fn active_session_ids(&self) -> Vec<String> {
        self.sessions.iter().map(|e| e.key().clone()).collect()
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

    pub async fn recent_risk_events(&self, limit: i64) -> Result<Vec<EmbyRiskEventRow>> {
        sqlx::query_as(
            r#"SELECT id, rule_type, action, result, emby_user_id, emby_user_name, session_id,
                      item_id, media, ip, client, device, active_count, threshold, message,
                      details, created_at
               FROM emby_risk_events ORDER BY id DESC LIMIT ?"#,
        )
        .bind(limit.clamp(1, 200))
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn list_playback_sessions(&self, limit: i64) -> Result<Vec<EmbyPlaybackSessionRow>> {
        sqlx::query_as(
            r#"SELECT id, session_id, emby_user_id, emby_user_name, item_id, media, ip, client,
                      device, started_at, ended_at, duration_seconds, last_progress_percent
               FROM emby_playback_sessions ORDER BY id DESC LIMIT ?"#,
        )
        .bind(limit.clamp(1, 200))
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn list_client_candidates(&self) -> Result<Vec<(String, String, i64)>> {
        sqlx::query_as(
            r#"SELECT client, device, COUNT(*) as cnt
               FROM emby_playback_sessions
               WHERE client <> ''
                 AND NOT EXISTS (
                     SELECT 1 FROM emby_client_candidate_ignores i
                     WHERE i.client = emby_playback_sessions.client
                       AND i.device = emby_playback_sessions.device
                 )
               GROUP BY client, device
               ORDER BY cnt DESC LIMIT 100"#,
        )
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn ignore_client_candidate(&self, id: &str, client: &str, device: &str) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            r#"INSERT OR REPLACE INTO emby_client_candidate_ignores (id, client, device, created_at)
               VALUES (?, ?, ?, ?)"#,
        )
        .bind(id)
        .bind(client)
        .bind(device)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(())
    }

    // -------------------------------------------------------------------------
    // Emby Users, Expiry, IP Threshold & Groups
    // -------------------------------------------------------------------------

    pub async fn list_users(&self) -> Result<Vec<EmbyUserAccountRow>> {
        sqlx::query_as("SELECT * FROM emby_user_accounts ORDER BY id ASC")
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn get_user_by_id(&self, emby_user_id: &str) -> Result<Option<EmbyUserAccountRow>> {
        sqlx::query_as("SELECT * FROM emby_user_accounts WHERE emby_user_id = ?")
            .bind(emby_user_id)
            .fetch_optional(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn set_user_disabled(&self, emby_user_id: &str, disabled: bool) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            "UPDATE emby_user_accounts SET enabled = ?, updated_at = ? WHERE emby_user_id = ?",
        )
        .bind(!disabled)
        .bind(&now)
        .bind(emby_user_id)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(())
    }

    pub async fn delete_user_local(&self, emby_user_id: &str) -> Result<u64> {
        let res = sqlx::query("DELETE FROM emby_user_accounts WHERE emby_user_id = ?")
            .bind(emby_user_id)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }

    pub async fn set_user_expiry(
        &self,
        emby_user_id: &str,
        expires_at: Option<&str>,
        never_expires: bool,
    ) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            "UPDATE emby_user_accounts SET expires_at = ?, never_expires = ?, updated_at = ? WHERE emby_user_id = ?",
        )
        .bind(expires_at)
        .bind(never_expires)
        .bind(&now)
        .bind(emby_user_id)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(())
    }

    pub async fn set_user_ip_threshold(&self, emby_user_id: &str, threshold: i64) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            "UPDATE emby_user_accounts SET ip_threshold = ?, updated_at = ? WHERE emby_user_id = ?",
        )
        .bind(threshold.max(0))
        .bind(&now)
        .bind(emby_user_id)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(())
    }

    pub async fn batch_add_expiry(&self, user_ids: &[String], days: i64) -> Result<usize> {
        let now = Utc::now();
        let now_iso = now.to_rfc3339();
        let add_days = days.max(1);
        let mut tx = self.store.begin_immediate().await?;
        let mut updated = 0usize;
        for uid in user_ids {
            let current_exp: Option<String> = sqlx::query_scalar(
                "SELECT expires_at FROM emby_user_accounts WHERE emby_user_id = ?",
            )
            .bind(uid)
            .fetch_optional(&mut *tx)
            .await
            .map_err(|e| HexError::Other(e.to_string()))?
            .flatten();

            let base = current_exp
                .as_deref()
                .and_then(hexgate_db::parse_compat_timestamp)
                .filter(|dt| *dt > now)
                .unwrap_or(now);
            let target = (base + ChronoDuration::days(add_days)).to_rfc3339();

            let res = sqlx::query(
                "UPDATE emby_user_accounts SET expires_at = ?, never_expires = 0, updated_at = ? WHERE emby_user_id = ?",
            )
            .bind(&target)
            .bind(&now_iso)
            .bind(uid)
            .execute(&mut *tx)
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
            updated += res.rows_affected() as usize;
        }
        tx.commit()
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(updated)
    }

    pub async fn batch_clear_expiry(&self, user_ids: &[String]) -> Result<usize> {
        let now = Utc::now().to_rfc3339();
        let mut updated = 0usize;
        for uid in user_ids {
            let res = sqlx::query(
                "UPDATE emby_user_accounts SET expires_at = NULL, never_expires = 0, updated_at = ? WHERE emby_user_id = ?",
            )
            .bind(&now)
            .bind(uid)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
            updated += res.rows_affected() as usize;
        }
        Ok(updated)
    }

    pub async fn batch_set_never_expire(&self, user_ids: &[String], never: bool) -> Result<usize> {
        let now = Utc::now().to_rfc3339();
        let mut updated = 0usize;
        for uid in user_ids {
            let res = sqlx::query(
                "UPDATE emby_user_accounts SET never_expires = ?, updated_at = ? WHERE emby_user_id = ?",
            )
            .bind(never)
            .bind(&now)
            .bind(uid)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
            updated += res.rows_affected() as usize;
        }
        Ok(updated)
    }

    pub async fn list_groups(&self) -> Result<Vec<EmbyUserGroupRow>> {
        sqlx::query_as("SELECT * FROM emby_user_groups ORDER BY name ASC")
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn create_group(&self, name: &str) -> Result<EmbyUserGroupRow> {
        let name = name.trim();
        if name.is_empty() {
            return Err(HexError::InvalidInput("group name required".into()));
        }
        let id = format!("grp_{}", Uuid::now_v7().simple());
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            "INSERT INTO emby_user_groups (id, name, created_at, updated_at) VALUES (?, ?, ?, ?)",
        )
        .bind(&id)
        .bind(name)
        .bind(&now)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(EmbyUserGroupRow {
            id,
            name: name.to_owned(),
            created_at: now.clone(),
            updated_at: now,
        })
    }

    pub async fn delete_group(&self, group_id: &str) -> Result<u64> {
        let _ = sqlx::query("DELETE FROM emby_user_group_members WHERE group_id = ?")
            .bind(group_id)
            .execute(self.store.pool())
            .await;
        let res = sqlx::query("DELETE FROM emby_user_groups WHERE id = ?")
            .bind(group_id)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }

    pub async fn add_group_member(&self, group_id: &str, user_id: &str) -> Result<()> {
        let now = Utc::now().to_rfc3339();
        sqlx::query(
            "INSERT OR IGNORE INTO emby_user_group_members (group_id, user_id, created_at) VALUES (?, ?, ?)",
        )
        .bind(group_id)
        .bind(user_id)
        .bind(&now)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(())
    }

    pub async fn remove_group_member(&self, group_id: &str, user_id: &str) -> Result<u64> {
        let res = sqlx::query(
            "DELETE FROM emby_user_group_members WHERE group_id = ? AND user_id = ?",
        )
        .bind(group_id)
        .bind(user_id)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }

    pub async fn set_group_disabled(&self, group_id: &str, disabled: bool) -> Result<u64> {
        let now = Utc::now().to_rfc3339();
        let res = sqlx::query(
            r#"UPDATE emby_user_accounts SET enabled = ?, updated_at = ?
               WHERE emby_user_id IN (SELECT user_id FROM emby_user_group_members WHERE group_id = ?)"#,
        )
        .bind(!disabled)
        .bind(&now)
        .bind(group_id)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }

    // -------------------------------------------------------------------------
    // Emby Invites (Create / Inspect / Register / Delete)
    // -------------------------------------------------------------------------

    #[allow(clippy::too_many_arguments)]
    pub async fn create_invite(
        &self,
        max_uses: i64,
        valid_hours: i64,
        account_valid_days: i64,
        group_id: &str,
        inviter_user_id: &str,
        created_by: &str,
        note: &str,
    ) -> Result<EmbyInviteRow> {
        let code = format!("INV{}", Uuid::now_v7().simple().to_string()[..12].to_ascii_uppercase());
        let token_hash = hex::encode(Sha256::digest(code.as_bytes()));
        let token_prefix = code.chars().take(6).collect::<String>();
        let now = Utc::now();
        let now_iso = now.to_rfc3339();
        let expires_at = (now + ChronoDuration::hours(valid_hours.max(1))).to_rfc3339();

        sqlx::query(
            r#"INSERT INTO emby_invites
               (code, token_hash, token_prefix, expires_at, max_uses, used_count, group_id,
                library_scope, account_valid_days, inviter_emby_user_id, note, is_active,
                created_by, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, 0, ?, 'all', ?, ?, ?, 1, ?, ?, ?)"#,
        )
        .bind(&code)
        .bind(&token_hash)
        .bind(&token_prefix)
        .bind(&expires_at)
        .bind(max_uses.max(1))
        .bind(group_id)
        .bind(account_valid_days.max(0))
        .bind(inviter_user_id)
        .bind(note)
        .bind(created_by)
        .bind(&now_iso)
        .bind(&now_iso)
        .execute(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        self.inspect_invite(&code)
            .await?
            .ok_or_else(|| HexError::Other("failed to load newly created invite".into()))
    }

    pub async fn list_invites(&self, inviter_filter: Option<&str>) -> Result<Vec<EmbyInviteRow>> {
        if let Some(inviter) = inviter_filter {
            sqlx::query_as(
                r#"SELECT code, expires_at, max_uses, used_count, group_id, library_scope,
                          account_valid_days, inviter_emby_user_id, invitee_emby_user_id,
                          invitee_emby_user_name, cost_granules, note, is_active, created_by, created_at
                   FROM emby_invites WHERE inviter_emby_user_id = ? ORDER BY created_at DESC"#,
            )
            .bind(inviter)
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
        } else {
            sqlx::query_as(
                r#"SELECT code, expires_at, max_uses, used_count, group_id, library_scope,
                          account_valid_days, inviter_emby_user_id, invitee_emby_user_id,
                          invitee_emby_user_name, cost_granules, note, is_active, created_by, created_at
                   FROM emby_invites ORDER BY created_at DESC LIMIT 200"#,
            )
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
        }
    }

    pub async fn inspect_invite(&self, code: &str) -> Result<Option<EmbyInviteRow>> {
        let trimmed = code.trim();
        let token_hash = hex::encode(Sha256::digest(trimmed.as_bytes()));
        sqlx::query_as(
            r#"SELECT code, expires_at, max_uses, used_count, group_id, library_scope,
                      account_valid_days, inviter_emby_user_id, invitee_emby_user_id,
                      invitee_emby_user_name, cost_granules, note, is_active, created_by, created_at
               FROM emby_invites
               WHERE code = ? OR (token_hash <> '' AND token_hash = ?)"#,
        )
        .bind(trimmed)
        .bind(&token_hash)
        .fetch_optional(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn register_with_invite(
        &self,
        code: &str,
        username: &str,
    ) -> Result<EmbyUserAccountRow> {
        self.register_with_invite_and_id(code, username, None).await
    }

    pub async fn register_with_invite_and_id(
        &self,
        code: &str,
        username: &str,
        explicit_emby_user_id: Option<&str>,
    ) -> Result<EmbyUserAccountRow> {
        let username = username.trim();
        if username.is_empty() {
            return Err(HexError::InvalidInput("username required".into()));
        }
        let trimmed_code = code.trim();
        let token_hash = hex::encode(Sha256::digest(trimmed_code.as_bytes()));
        let now = Utc::now();
        let now_iso = now.to_rfc3339();

        let mut tx = self.store.begin_immediate().await?;
        let inv: EmbyInviteRow = sqlx::query_as(
            r#"SELECT code, expires_at, max_uses, used_count, group_id, library_scope,
                      account_valid_days, inviter_emby_user_id, invitee_emby_user_id,
                      invitee_emby_user_name, cost_granules, note, is_active, created_by, created_at
               FROM emby_invites
               WHERE code = ? OR (token_hash <> '' AND token_hash = ?)"#,
        )
        .bind(trimmed_code)
        .bind(&token_hash)
        .fetch_optional(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?
        .ok_or_else(|| HexError::NotFound(format!("invite not found: {code}")))?;

        if !inv.is_active
            || inv.used_count >= inv.max_uses
            || (!inv.expires_at.trim().is_empty()
                && hexgate_db::is_timestamp_due(&inv.expires_at, now))
        {
            return Err(HexError::InvalidInput("invite expired or exhausted".into()));
        }

        let emby_user_id = explicit_emby_user_id
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or_else(|| format!("usr_{}", &Uuid::now_v7().simple().to_string()[..12]));
        let expires_at = if inv.account_valid_days > 0 {
            Some((now + ChronoDuration::days(inv.account_valid_days)).to_rfc3339())
        } else {
            None
        };

        // Atomically claim one invite slot before creating the account
        let claimed = sqlx::query(
            r#"UPDATE emby_invites
               SET used_count = used_count + 1,
                   is_active = CASE WHEN used_count + 1 < max_uses THEN 1 ELSE 0 END,
                   invitee_emby_user_id = ?,
                   invitee_emby_user_name = ?,
                   used_at = ?,
                   updated_at = ?
               WHERE code = ? AND is_active = 1 AND used_count < max_uses"#,
        )
        .bind(&emby_user_id)
        .bind(username)
        .bind(&now_iso)
        .bind(&now_iso)
        .bind(&inv.code)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        if claimed.rows_affected() == 0 {
            return Err(HexError::InvalidInput("invite expired or exhausted".into()));
        }

        sqlx::query(
            r#"INSERT INTO emby_user_accounts
               (emby_user_id, emby_user_name, display_name, expires_at, inviter_emby_user_id, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?)"#,
        )
        .bind(&emby_user_id)
        .bind(username)
        .bind(username)
        .bind(&expires_at)
        .bind(&inv.inviter_emby_user_id)
        .bind(&now_iso)
        .bind(&now_iso)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;

        if !inv.group_id.is_empty() {
            sqlx::query(
                "INSERT OR IGNORE INTO emby_user_group_members (group_id, user_id, created_at) VALUES (?, ?, ?)",
            )
            .bind(&inv.group_id)
            .bind(&emby_user_id)
            .bind(&now_iso)
            .execute(&mut *tx)
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        }

        let account = sqlx::query_as("SELECT * FROM emby_user_accounts WHERE emby_user_id = ?")
            .bind(&emby_user_id)
            .fetch_one(&mut *tx)
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;

        tx.commit()
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(account)
    }

    pub async fn delete_invite(&self, code: &str) -> Result<u64> {
        let res = sqlx::query("DELETE FROM emby_invites WHERE code = ?")
            .bind(code)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }
}
