//! System logs, API request logs, anomaly throttling, and 24h database cleanup repositories.

use std::collections::{HashMap, HashSet};
use std::time::Duration;

use chrono::{Duration as ChronoDuration, Utc};
use hexgate_core::Result;
use sqlx::{QueryBuilder, Sqlite};
use tracing::warn;

use crate::models::*;
use crate::repos::{db_err, now_iso, Store};
use crate::{parse_compat_timestamp, with_busy_retry};

const DEFAULT_LOG_SEARCH_WINDOW_DAYS: i64 = 7;
const MAX_LOG_SEARCH_WINDOW_DAYS: i64 = 30;
const DEFAULT_LOG_EXPORT_LIMIT: i64 = 2000;
const MAX_LOG_EXPORT_LIMIT: i64 = 5000;
const CLEANUP_BATCH_SIZE: i64 = 1000;

fn normalize_log_levels_filter(raw: Option<&str>) -> Vec<String> {
    let Some(raw) = raw else {
        return Vec::new();
    };
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for token in raw.split(',') {
        let t = token.trim().to_ascii_lowercase();
        match t.as_str() {
            "" => continue,
            "warn" | "warning" => {
                if seen.insert("warn".to_string()) {
                    out.push("warn".to_string());
                }
                if seen.insert("warning".to_string()) {
                    out.push("warning".to_string());
                }
            }
            _ => {
                if seen.insert(t.clone()) {
                    out.push(t);
                }
            }
        }
    }
    out
}

fn normalize_log_categories_filter(raw: Option<&str>) -> Vec<String> {
    let Some(raw) = raw else {
        return Vec::new();
    };
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for token in raw.split(',') {
        let c = token.trim().to_ascii_lowercase();
        if !c.is_empty() && seen.insert(c.clone()) {
            out.push(c);
        }
    }
    out
}

fn normalize_search_window_days(days: Option<i64>) -> i64 {
    match days {
        None => DEFAULT_LOG_SEARCH_WINDOW_DAYS,
        Some(d) if d <= 0 || d > MAX_LOG_SEARCH_WINDOW_DAYS => MAX_LOG_SEARCH_WINDOW_DAYS,
        Some(d) => d,
    }
}

fn push_system_log_filters(
    qb: &mut QueryBuilder<Sqlite>,
    levels: &[String],
    categories: &[String],
    search: Option<&str>,
    search_cutoff_iso: Option<&str>,
    after_id: i64,
) {
    qb.push(" WHERE 1 = 1");
    if after_id > 0 {
        qb.push(" AND id > ");
        qb.push_bind(after_id);
    }
    if !levels.is_empty() {
        qb.push(" AND level IN (");
        let mut sep = qb.separated(", ");
        for l in levels {
            sep.push_bind(l.clone());
        }
        sep.push_unseparated(")");
    }
    if categories.len() == 1 {
        qb.push(" AND LOWER(category) = ");
        qb.push_bind(categories[0].clone());
    } else if categories.len() > 1 {
        qb.push(" AND LOWER(category) IN (");
        let mut sep = qb.separated(", ");
        for c in categories {
            sep.push_bind(c.clone());
        }
        sep.push_unseparated(")");
    } else {
        // Keep literal `category <> 'playback_route'` so SQLite uses partial index `idx_system_logs_visible_created`.
        qb.push(" AND category <> 'playback_route'");
    }
    if let (Some(term), Some(cutoff)) = (search, search_cutoff_iso)
        && !term.is_empty()
    {
        let pat = format!("%{term}%");
        qb.push(" AND created_at >= ");
        qb.push_bind(cutoff.to_string());
        qb.push(" AND (message LIKE ");
        qb.push_bind(pat.clone());
        qb.push(" OR metadata LIKE ");
        qb.push_bind(pat);
        qb.push(")");
    }
}

impl Store {
    /// Batch-insert system logs preserving each entry's original `created_at` timestamp in a single transaction.
    pub async fn insert_system_logs_batch_timed(
        &self,
        entries: &[(SystemLogEntry, String)],
    ) -> Result<()> {
        if entries.is_empty() {
            return Ok(());
        }
        with_busy_retry(|| async {
            let mut tx = self.begin_immediate().await?;
            for (e, created_at) in entries {
                let ts = if created_at.trim().is_empty() {
                    now_iso()
                } else {
                    created_at.clone()
                };
                sqlx::query(
                    "INSERT INTO system_logs (level, category, message, metadata, created_at) VALUES (?, ?, ?, ?, ?)",
                )
                .bind(&e.level)
                .bind(&e.category)
                .bind(&e.message)
                .bind(&e.metadata)
                .bind(&ts)
                .execute(&mut *tx)
                .await
                .map_err(db_err)?;
            }
            tx.commit().await.map_err(db_err)?;
            Ok(())
        })
        .await
    }

    /// Batch-insert API request logs preserving each entry's original `created_at` timestamp in a single transaction.
    pub async fn insert_api_logs_batch_timed(
        &self,
        entries: &[(ApiRequestLogEntry, String)],
    ) -> Result<()> {
        if entries.is_empty() {
            return Ok(());
        }
        with_busy_retry(|| async {
            let mut tx = self.begin_immediate().await?;
            for (e, created_at) in entries {
                let ts = if created_at.trim().is_empty() {
                    now_iso()
                } else {
                    created_at.clone()
                };
                sqlx::query(
                    r#"INSERT INTO api_request_logs
                       (event_type, category, method, url, status_code, driver_type, account_name,
                        duration, is_success, error_msg, request_size, response_size, client_ip, extra, created_at)
                       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"#,
                )
                .bind(&e.event_type)
                .bind(&e.category)
                .bind(&e.method)
                .bind(&e.url)
                .bind(e.status_code)
                .bind(&e.driver_type)
                .bind(&e.account_name)
                .bind(e.duration_ms)
                .bind(e.is_success)
                .bind(&e.error_msg)
                .bind(e.request_size)
                .bind(e.response_size)
                .bind(&e.client_ip)
                .bind(&e.extra)
                .bind(&ts)
                .execute(&mut *tx)
                .await
                .map_err(db_err)?;
            }
            tx.commit().await.map_err(db_err)?;
            Ok(())
        })
        .await
    }

    /// Structured, paginated query over `system_logs` aligned with Go `GET /api/logs`.
    /// Automatically flushes attached `LogBatcher` before querying, excludes `playback_route` by default,
    /// supports comma-separated `level` & `category`, windowed `search`, `after_id` incremental pull,
    /// anchor-based deep pagination, and aggregated `level_counts`.
    pub async fn query_system_logs(&self, q: SystemLogQuery) -> Result<SystemLogPage> {
        self.flush_logs().await;

        let now = Utc::now();
        let levels = normalize_log_levels_filter(q.level.as_deref());
        let categories = normalize_log_categories_filter(q.category.as_deref());
        let search_trimmed = q
            .search
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let search_days = normalize_search_window_days(q.days);
        let search_cutoff_iso = search_trimmed
            .map(|_| (now - ChronoDuration::days(search_days)).to_rfc3339());
        let after_id = q.after_id.unwrap_or(0).max(0);
        let limit = q.limit.unwrap_or(50).clamp(1, 500);
        let page = q.page.unwrap_or(1).max(1);
        let offset = (page - 1) * limit;
        let include_total = q.include_total.unwrap_or(true);

        let mut total = 0_i64;
        let mut level_counts: Option<HashMap<String, i64>> = None;

        if include_total {
            // Compute level distribution ignoring `level` filter & `after_id` (matching Go countByLevelWithRaw).
            let mut qb_lvl = QueryBuilder::<Sqlite>::new("SELECT level, COUNT(*) FROM system_logs");
            push_system_log_filters(
                &mut qb_lvl,
                &[],
                &categories,
                search_trimmed,
                search_cutoff_iso.as_deref(),
                0,
            );
            qb_lvl.push(" GROUP BY level");
            let lvl_rows: Vec<(String, i64)> = qb_lvl
                .build_query_as()
                .fetch_all(self.pool())
                .await
                .map_err(db_err)?;

            let mut counts: HashMap<String, i64> = HashMap::from([
                ("info".to_string(), 0),
                ("success".to_string(), 0),
                ("warn".to_string(), 0),
                ("error".to_string(), 0),
            ]);
            let mut raw_counts: HashMap<String, i64> = HashMap::new();
            for (lvl, cnt) in lvl_rows {
                *raw_counts.entry(lvl.clone()).or_insert(0) += cnt;
                let norm = match lvl.trim().to_ascii_lowercase().as_str() {
                    "warning" => "warn".to_string(),
                    other => other.to_string(),
                };
                *counts.entry(norm).or_insert(0) += cnt;
            }

            if after_id == 0 {
                if levels.is_empty() {
                    total = raw_counts.values().sum();
                } else {
                    total = levels
                        .iter()
                        .map(|l| raw_counts.get(l).copied().unwrap_or(0))
                        .sum();
                }
            } else {
                let mut qb_cnt = QueryBuilder::<Sqlite>::new("SELECT COUNT(*) FROM system_logs");
                push_system_log_filters(
                    &mut qb_cnt,
                    &levels,
                    &categories,
                    search_trimmed,
                    search_cutoff_iso.as_deref(),
                    after_id,
                );
                let (cnt,): (i64,) = qb_cnt
                    .build_query_as()
                    .fetch_one(self.pool())
                    .await
                    .map_err(db_err)?;
                total = cnt;
            }
            level_counts = Some(counts);
        }

        let rows: Vec<(i64, String, String, String, String, String)> = if after_id > 0 {
            let mut qb = QueryBuilder::<Sqlite>::new(
                "SELECT id, created_at, level, category, message, metadata FROM system_logs",
            );
            push_system_log_filters(
                &mut qb,
                &levels,
                &categories,
                search_trimmed,
                search_cutoff_iso.as_deref(),
                after_id,
            );
            qb.push(" ORDER BY id DESC LIMIT ");
            qb.push_bind(limit + 1);
            qb.build_query_as()
                .fetch_all(self.pool())
                .await
                .map_err(db_err)?
        } else if offset == 0 {
            let mut qb = QueryBuilder::<Sqlite>::new(
                "SELECT id, created_at, level, category, message, metadata FROM system_logs",
            );
            push_system_log_filters(
                &mut qb,
                &levels,
                &categories,
                search_trimmed,
                search_cutoff_iso.as_deref(),
                0,
            );
            qb.push(" ORDER BY created_at DESC, id DESC LIMIT ");
            qb.push_bind(limit);
            qb.build_query_as()
                .fetch_all(self.pool())
                .await
                .map_err(db_err)?
        } else {
            // Deep pagination: narrow index scan for page anchor (id, created_at), then keyset fetch.
            let mut qb_anchor =
                QueryBuilder::<Sqlite>::new("SELECT id, created_at FROM system_logs");
            push_system_log_filters(
                &mut qb_anchor,
                &levels,
                &categories,
                search_trimmed,
                search_cutoff_iso.as_deref(),
                0,
            );
            qb_anchor.push(" ORDER BY created_at DESC, id DESC LIMIT 1 OFFSET ");
            qb_anchor.push_bind(offset);
            let anchor: Option<(i64, String)> = qb_anchor
                .build_query_as()
                .fetch_optional(self.pool())
                .await
                .map_err(db_err)?;
            if let Some((anchor_id, anchor_created)) = anchor {
                let mut qb = QueryBuilder::<Sqlite>::new(
                    "SELECT id, created_at, level, category, message, metadata FROM system_logs",
                );
                push_system_log_filters(
                    &mut qb,
                    &levels,
                    &categories,
                    search_trimmed,
                    search_cutoff_iso.as_deref(),
                    0,
                );
                qb.push(" AND created_at <= ");
                qb.push_bind(anchor_created.clone());
                qb.push(" AND (created_at < ");
                qb.push_bind(anchor_created);
                qb.push(" OR id <= ");
                qb.push_bind(anchor_id);
                qb.push(") ORDER BY created_at DESC, id DESC LIMIT ");
                qb.push_bind(limit);
                qb.build_query_as()
                    .fetch_all(self.pool())
                    .await
                    .map_err(db_err)?
            } else {
                Vec::new()
            }
        };

        let mut truncated = false;
        let mut entries_raw = rows;
        if after_id > 0 && entries_raw.len() as i64 > limit {
            entries_raw.truncate(limit as usize);
            truncated = true;
        }

        let mut latest_id = after_id;
        let entries: Vec<SystemLogItem> = entries_raw
            .into_iter()
            .map(|(id, created_at, level, category, message, metadata)| {
                if id > latest_id {
                    latest_id = id;
                }
                let time = parse_compat_timestamp(&created_at)
                    .map(|dt| dt.to_rfc3339())
                    .unwrap_or(created_at);
                SystemLogItem {
                    id,
                    time,
                    level,
                    category,
                    message,
                    metadata,
                }
            })
            .collect();

        let total_pages = if include_total {
            ((total + limit - 1) / limit).max(1)
        } else {
            1
        };

        Ok(SystemLogPage {
            entries,
            total,
            page,
            total_pages,
            latest_id,
            truncated,
            level_counts,
        })
    }

    /// Export filtered `system_logs` entries (flushes buffered logs first; default limit 2000, max 5000).
    pub async fn export_system_logs(&self, q: &SystemLogQuery) -> Result<Vec<SystemLogItem>> {
        self.flush_logs().await;

        let now = Utc::now();
        let levels = normalize_log_levels_filter(q.level.as_deref());
        let categories = normalize_log_categories_filter(q.category.as_deref());
        let search_trimmed = q
            .search
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let search_days = normalize_search_window_days(q.days);
        let search_cutoff_iso = search_trimmed
            .map(|_| (now - ChronoDuration::days(search_days)).to_rfc3339());
        let limit = q
            .limit
            .unwrap_or(DEFAULT_LOG_EXPORT_LIMIT)
            .clamp(1, MAX_LOG_EXPORT_LIMIT);

        let mut qb = QueryBuilder::<Sqlite>::new(
            "SELECT id, created_at, level, category, message, metadata FROM system_logs",
        );
        push_system_log_filters(
            &mut qb,
            &levels,
            &categories,
            search_trimmed,
            search_cutoff_iso.as_deref(),
            0,
        );
        qb.push(" ORDER BY created_at DESC, id DESC LIMIT ");
        qb.push_bind(limit);

        let rows: Vec<(i64, String, String, String, String, String)> = qb
            .build_query_as()
            .fetch_all(self.pool())
            .await
            .map_err(db_err)?;

        Ok(rows
            .into_iter()
            .map(|(id, created_at, level, category, message, metadata)| {
                let time = parse_compat_timestamp(&created_at)
                    .map(|dt| dt.to_rfc3339())
                    .unwrap_or(created_at);
                SystemLogItem {
                    id,
                    time,
                    level,
                    category,
                    message,
                    metadata,
                }
            })
            .collect())
    }

    // -------------------------------------------------------------------------
    // API Request Logs Queries & Aggregations
    // -------------------------------------------------------------------------

    pub async fn query_api_request_logs(
        &self,
        q: &ApiRequestLogQuery,
    ) -> Result<(Vec<ApiRequestLogRow>, i64)> {
        self.flush_logs().await;

        let push_where = |qb: &mut QueryBuilder<Sqlite>| {
            qb.push(" WHERE 1 = 1");
            if let Some(v) = q.event_type.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                qb.push(" AND event_type = ");
                qb.push_bind(v.to_string());
            }
            if let Some(v) = q.category.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                qb.push(" AND category = ");
                qb.push_bind(v.to_string());
            }
            if let Some(v) = q.driver_type.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                qb.push(" AND driver_type = ");
                qb.push_bind(v.to_string());
            }
            if let Some(v) = q.account_name.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                qb.push(" AND account_name = ");
                qb.push_bind(v.to_string());
            }
            if let Some(ok) = q.is_success {
                qb.push(" AND is_success = ");
                qb.push_bind(ok);
            }
            if let Some(v) = q.search.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                let like = format!("%{v}%");
                qb.push(" AND (url LIKE ");
                qb.push_bind(like.clone());
                qb.push(" OR error_msg LIKE ");
                qb.push_bind(like.clone());
                qb.push(" OR extra LIKE ");
                qb.push_bind(like);
                qb.push(")");
            }
            if let Some(v) = q.start_time.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                qb.push(" AND created_at >= ");
                qb.push_bind(v.to_string());
            }
            if let Some(v) = q.end_time.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
                qb.push(" AND created_at <= ");
                qb.push_bind(v.to_string());
            }
        };

        let mut qb_cnt = QueryBuilder::<Sqlite>::new("SELECT COUNT(*) FROM api_request_logs");
        push_where(&mut qb_cnt);
        let (total,): (i64,) = qb_cnt
            .build_query_as()
            .fetch_one(self.pool())
            .await
            .map_err(db_err)?;

        let page = q.page.unwrap_or(1).max(1);
        let limit = q.limit.unwrap_or(200).clamp(1, 1000);
        let offset = (page - 1) * limit;

        let mut qb = QueryBuilder::<Sqlite>::new("SELECT * FROM api_request_logs");
        push_where(&mut qb);
        qb.push(" ORDER BY created_at DESC, id DESC LIMIT ");
        qb.push_bind(limit);
        qb.push(" OFFSET ");
        qb.push_bind(offset);

        let rows: Vec<ApiRequestLogRow> = qb
            .build_query_as()
            .fetch_all(self.pool())
            .await
            .map_err(db_err)?;
        Ok((rows, total))
    }

    pub async fn get_api_request_stats_by_event_type(
        &self,
        start_time: Option<&str>,
        end_time: Option<&str>,
    ) -> Result<Vec<ApiRequestLogStats>> {
        self.flush_logs().await;
        let mut qb = QueryBuilder::<Sqlite>::new(
            r#"SELECT
                 event_type,
                 category,
                 COUNT(*) AS total_count,
                 COALESCE(SUM(CASE WHEN is_success = 1 THEN 1 ELSE 0 END), 0) AS success_count,
                 COALESCE(SUM(CASE WHEN is_success = 0 THEN 1 ELSE 0 END), 0) AS fail_count,
                 COALESCE(CAST(ROUND(AVG(duration)) AS INTEGER), 0) AS avg_duration,
                 COALESCE(MAX(duration), 0) AS max_duration,
                 COALESCE(MIN(duration), 0) AS min_duration
               FROM api_request_logs WHERE 1 = 1"#,
        );
        if let Some(s) = start_time.map(str::trim).filter(|s| !s.is_empty()) {
            qb.push(" AND created_at >= ");
            qb.push_bind(s);
        }
        if let Some(e) = end_time.map(str::trim).filter(|s| !s.is_empty()) {
            qb.push(" AND created_at <= ");
            qb.push_bind(e);
        }
        qb.push(" GROUP BY event_type, category ORDER BY total_count DESC");

        type RawApiStatsRow = (String, String, i64, i64, i64, i64, i64, i64);
        let rows: Vec<RawApiStatsRow> = qb
            .build_query_as()
            .fetch_all(self.pool())
            .await
            .map_err(db_err)?;
        Ok(rows
            .into_iter()
            .map(
                |(
                    event_type,
                    category,
                    total_count,
                    success_count,
                    fail_count,
                    avg_duration,
                    max_duration,
                    min_duration,
                )| {
                    let success_rate = if total_count > 0 {
                        (success_count as f64) / (total_count as f64)
                    } else {
                        0.0
                    };
                    ApiRequestLogStats {
                        event_type,
                        category,
                        total_count,
                        success_count,
                        fail_count,
                        success_rate,
                        avg_duration,
                        max_duration,
                        min_duration,
                    }
                },
            )
            .collect())
    }

    pub async fn get_api_request_hourly_count(
        &self,
        start_time: Option<&str>,
        end_time: Option<&str>,
    ) -> Result<Vec<ApiRequestLogHourlyCount>> {
        self.flush_logs().await;
        let mut qb = QueryBuilder::<Sqlite>::new(
            "SELECT strftime('%Y-%m-%d %H:00', created_at) AS hour, COUNT(*) AS count, event_type FROM api_request_logs WHERE 1 = 1",
        );
        if let Some(s) = start_time.map(str::trim).filter(|s| !s.is_empty()) {
            qb.push(" AND created_at >= ");
            qb.push_bind(s);
        }
        if let Some(e) = end_time.map(str::trim).filter(|s| !s.is_empty()) {
            qb.push(" AND created_at <= ");
            qb.push_bind(e);
        }
        qb.push(" GROUP BY hour, event_type ORDER BY hour ASC");

        let rows: Vec<(Option<String>, i64, String)> = qb
            .build_query_as()
            .fetch_all(self.pool())
            .await
            .map_err(db_err)?;
        Ok(rows
            .into_iter()
            .map(|(hour, count, event_type)| ApiRequestLogHourlyCount {
                hour: hour.unwrap_or_default(),
                count,
                event_type,
            })
            .collect())
    }

    pub async fn count_api_requests_by_category(
        &self,
        start_time: Option<&str>,
        end_time: Option<&str>,
    ) -> Result<HashMap<String, i64>> {
        self.flush_logs().await;
        let mut qb = QueryBuilder::<Sqlite>::new(
            "SELECT category, COUNT(*) FROM api_request_logs WHERE 1 = 1",
        );
        if let Some(s) = start_time.map(str::trim).filter(|s| !s.is_empty()) {
            qb.push(" AND created_at >= ");
            qb.push_bind(s);
        }
        if let Some(e) = end_time.map(str::trim).filter(|s| !s.is_empty()) {
            qb.push(" AND created_at <= ");
            qb.push_bind(e);
        }
        qb.push(" GROUP BY category");
        let rows: Vec<(String, i64)> = qb
            .build_query_as()
            .fetch_all(self.pool())
            .await
            .map_err(db_err)?;
        Ok(rows.into_iter().collect())
    }

    pub async fn count_api_requests_by_account(
        &self,
        start_time: Option<&str>,
        end_time: Option<&str>,
    ) -> Result<HashMap<String, i64>> {
        self.flush_logs().await;
        let mut qb = QueryBuilder::<Sqlite>::new(
            "SELECT account_name, COUNT(*) FROM api_request_logs WHERE 1 = 1",
        );
        if let Some(s) = start_time.map(str::trim).filter(|s| !s.is_empty()) {
            qb.push(" AND created_at >= ");
            qb.push_bind(s);
        }
        if let Some(e) = end_time.map(str::trim).filter(|s| !s.is_empty()) {
            qb.push(" AND created_at <= ");
            qb.push_bind(e);
        }
        qb.push(" GROUP BY account_name");
        let rows: Vec<(String, i64)> = qb
            .build_query_as()
            .fetch_all(self.pool())
            .await
            .map_err(db_err)?;
        Ok(rows.into_iter().collect())
    }

    // -------------------------------------------------------------------------
    // Log Anomaly Throttle
    // -------------------------------------------------------------------------

    pub async fn evaluate_log_anomaly_throttle(
        &self,
        fingerprint: &str,
        category: &str,
        sample_title: &str,
        cooldown_secs: i64,
    ) -> Result<AnomalyThrottleDecision> {
        let fp = fingerprint.trim();
        if fp.is_empty() {
            return Ok(AnomalyThrottleDecision {
                allow: true,
                suppressed_before: 0,
            });
        }
        let cat = category.trim().to_ascii_lowercase();
        let title: String = sample_title.trim().chars().take(200).collect();
        let cooldown = if cooldown_secs <= 0 { 600 } else { cooldown_secs };
        let now = Utc::now();
        let now_str = now.to_rfc3339();
        let cooldown_until_str = (now + ChronoDuration::seconds(cooldown)).to_rfc3339();

        with_busy_retry(|| async {
            let mut tx = self.begin_immediate().await?;
            let existing: Option<LogAnomalyThrottleRow> =
                sqlx::query_as("SELECT * FROM log_anomaly_throttle WHERE fingerprint = ?")
                    .bind(fp)
                    .fetch_optional(&mut *tx)
                    .await
                    .map_err(db_err)?;

            let decision = if let Some(rec) = existing {
                let in_cooldown = parse_compat_timestamp(&rec.cooldown_until)
                    .is_some_and(|until| now < until);
                if in_cooldown {
                    let next_suppressed = rec.suppressed_count + 1;
                    let next_title = if title.is_empty() {
                        rec.sample_title
                    } else {
                        title.clone()
                    };
                    sqlx::query(
                        r#"UPDATE log_anomaly_throttle
                           SET suppressed_count = ?, last_seen_at = ?, sample_title = ?, updated_at = ?
                           WHERE id = ?"#,
                    )
                    .bind(next_suppressed)
                    .bind(&now_str)
                    .bind(&next_title)
                    .bind(&now_str)
                    .bind(rec.id)
                    .execute(&mut *tx)
                    .await
                    .map_err(db_err)?;
                    AnomalyThrottleDecision {
                        allow: false,
                        suppressed_before: next_suppressed,
                    }
                } else {
                    sqlx::query(
                        r#"UPDATE log_anomaly_throttle
                           SET category = ?, sample_title = ?, suppressed_count = 0,
                               last_seen_at = ?, last_notified_at = ?, cooldown_until = ?, updated_at = ?
                           WHERE id = ?"#,
                    )
                    .bind(&cat)
                    .bind(&title)
                    .bind(&now_str)
                    .bind(&now_str)
                    .bind(&cooldown_until_str)
                    .bind(&now_str)
                    .bind(rec.id)
                    .execute(&mut *tx)
                    .await
                    .map_err(db_err)?;
                    AnomalyThrottleDecision {
                        allow: true,
                        suppressed_before: rec.suppressed_count,
                    }
                }
            } else {
                sqlx::query(
                    r#"INSERT INTO log_anomaly_throttle
                       (fingerprint, category, sample_title, suppressed_count,
                        first_seen_at, last_seen_at, last_notified_at, cooldown_until, updated_at)
                       VALUES (?, ?, ?, 0, ?, ?, ?, ?, ?)"#,
                )
                .bind(fp)
                .bind(&cat)
                .bind(&title)
                .bind(&now_str)
                .bind(&now_str)
                .bind(&now_str)
                .bind(&cooldown_until_str)
                .bind(&now_str)
                .execute(&mut *tx)
                .await
                .map_err(db_err)?;
                AnomalyThrottleDecision {
                    allow: true,
                    suppressed_before: 0,
                }
            };
            tx.commit().await.map_err(db_err)?;
            Ok(decision)
        })
        .await
    }

    pub async fn list_recent_log_anomaly_throttles(
        &self,
        limit: i64,
    ) -> Result<Vec<LogAnomalyThrottleRow>> {
        sqlx::query_as("SELECT * FROM log_anomaly_throttle ORDER BY last_seen_at DESC LIMIT ?")
            .bind(limit.clamp(1, 200))
            .fetch_all(self.pool())
            .await
            .map_err(db_err)
    }

    // -------------------------------------------------------------------------
    // 24h Batched Historical Table Cleanup (Go cleanup.go + store.go:768-843)
    // -------------------------------------------------------------------------

    async fn delete_older_than_batched(
        &self,
        table: &str,
        pk_col: &str,
        time_col: &str,
        cutoff_iso: &str,
        extra_where: &str,
        batch_size: i64,
    ) -> Result<u64> {
        let batch_size = batch_size.max(1);
        let stmt = if extra_where.trim().is_empty() {
            format!(
                "DELETE FROM {table} WHERE {pk_col} IN (SELECT {pk_col} FROM {table} WHERE {time_col} IS NOT NULL AND {time_col} <> '' AND {time_col} < ? LIMIT ?)"
            )
        } else {
            format!(
                "DELETE FROM {table} WHERE {pk_col} IN (SELECT {pk_col} FROM {table} WHERE {time_col} IS NOT NULL AND {time_col} <> '' AND {time_col} < ? AND ({extra_where}) LIMIT ?)"
            )
        };

        let mut total = 0_u64;
        loop {
            let affected = with_busy_retry(|| {
                let sql = sqlx::AssertSqlSafe(stmt.clone());
                async move {
                    let res = sqlx::query(sql)
                        .bind(cutoff_iso)
                        .bind(batch_size)
                        .execute(self.pool())
                        .await
                        .map_err(db_err)?;
                    Ok(res.rows_affected())
                }
            })
            .await?;
            total += affected;
            if (affected as i64) < batch_size {
                break;
            }
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
        Ok(total)
    }

    /// Run periodic batched cleanup across all 14 historical tables and execute `PRAGMA optimize`.
    pub async fn run_cleanup(&self) -> Result<CleanupReport> {
        self.flush_logs().await;

        let now = Utc::now();
        let cutoff_7d = (now - ChronoDuration::days(7)).to_rfc3339();
        let cutoff_14d = (now - ChronoDuration::days(14)).to_rfc3339();
        let cutoff_30d = (now - ChronoDuration::days(30)).to_rfc3339();
        let cutoff_90d = (now - ChronoDuration::days(90)).to_rfc3339();

        let mut report = CleanupReport::default();

        macro_rules! clean_table {
            ($field:ident, $table:expr, $pk:expr, $col:expr, $cutoff:expr, $extra:expr) => {
                match self
                    .delete_older_than_batched($table, $pk, $col, &$cutoff, $extra, CLEANUP_BATCH_SIZE)
                    .await
                {
                    Ok(n) => {
                        report.$field = n;
                        report.total_deleted += n;
                    }
                    Err(err) => {
                        warn!(table = $table, error = %err, "periodic cleanup failed for table");
                    }
                }
            };
        }

        clean_table!(system_logs, "system_logs", "id", "created_at", cutoff_30d, "");
        clean_table!(api_request_logs, "api_request_logs", "id", "created_at", cutoff_30d, "");
        clean_table!(transfer_logs, "transfer_logs", "id", "created_at", cutoff_90d, "");
        clean_table!(upload_records, "upload_records", "id", "created_at", cutoff_90d, "");
        clean_table!(strm_task_records, "strm_task_records", "id", "created_at", cutoff_90d, "");
        clean_table!(
            strm_life_event_processed,
            "strm_life_event_processed",
            "id",
            "processed_at",
            cutoff_14d,
            ""
        );
        clean_table!(
            ip_location_cache,
            "ip_location_cache",
            "ip",
            "expires_at",
            cutoff_7d,
            ""
        );
        clean_table!(path_pickcode, "path_pickcode", "id", "updated_at", cutoff_30d, "");
        clean_table!(emby_path_cache, "emby_path_cache", "id", "updated_at", cutoff_30d, "");
        clean_table!(
            resource_candidates,
            "resource_candidates",
            "id",
            "created_at",
            cutoff_30d,
            ""
        );
        clean_table!(
            subscription_activities,
            "subscription_activities",
            "id",
            "created_at",
            cutoff_90d,
            ""
        );
        clean_table!(
            hexpool_transfer_logs,
            "hexpool_transfer_logs",
            "id",
            "created_at",
            cutoff_90d,
            ""
        );
        clean_table!(
            emby_playback_sessions,
            "emby_playback_sessions",
            "id",
            "ended_at",
            cutoff_90d,
            "ended_at IS NOT NULL"
        );
        clean_table!(emby_risk_events, "emby_risk_events", "id", "created_at", cutoff_90d, "");

        if let Err(err) = sqlx::query("PRAGMA optimize").execute(self.pool()).await {
            warn!(error = %err, "PRAGMA optimize failed after cleanup");
        }

        Ok(report)
    }
}
