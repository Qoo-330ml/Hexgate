//! SQLite persistence layer for Hexgate (WAL mode + batch transactions + async log batcher).

pub mod models;
pub mod repos;
pub mod repos_emby;
pub mod repos_logs;
pub mod repos_organizer;
pub mod repos_subscription;
pub mod schema;

use std::collections::{HashMap, HashSet};
use std::future::Future;
use std::path::Path;
use std::pin::Pin;
use std::str::FromStr;
use std::sync::{Arc, Mutex, RwLock};
use std::time::{Duration, Instant};

use chrono::{DateTime, Local, NaiveDateTime, Utc};
use hexgate_core::{HexError, Result};
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePoolOptions, SqliteSynchronous};
use sqlx::SqlitePool;
use tokio::sync::{mpsc, oneshot};
use tracing::warn;

pub use models::*;
pub use repos::Store;
pub use repos_emby::build_playback_stat_dedupe_keys;
pub use repos_organizer::{
    normalize_organizer_correction_title, BINDING_GENERATION_GLOBAL_SCOPE,
};
pub use repos_subscription::{
    build_compact_search_text, compact_candidate_keyword, is_generic_season_keyword,
    is_smart_memory_conflict, SMART_MEMORY_CONFLICT_MSG,
};

// =============================================================================
// Timestamp Compatibility Parsing (RFC3339, Go mattn/go-sqlite3, pure-Go modernc)
// =============================================================================

/// Parse timestamps across RFC3339 (`2026-12-25T15:59:59+00:00`), legacy Go SQLite format
/// (`2026-12-25 23:59:59+08:00`), pure-Go `modernc` format (`2026-01-01 12:00:00 +0800 CST`,
/// with optional fractional seconds or Go monotonic `m=+...` suffix), and SQLite `CURRENT_TIMESTAMP`
/// (`2026-12-25 15:59:59`). Always returns UTC.
pub fn parse_compat_timestamp(raw: &str) -> Option<DateTime<Utc>> {
    let s = raw.trim();
    if s.is_empty() {
        return None;
    }
    // Strip optional Go monotonic clock suffix (" m=+0.123456").
    let s = s.split(" m=").next().unwrap_or(s).trim();
    if s.is_empty() {
        return None;
    }
    if let Ok(dt) = DateTime::parse_from_rfc3339(s) {
        return Some(dt.with_timezone(&Utc));
    }
    // Go `time.Time` serialized to SQLite:
    // "2006-01-02 15:04:05.999999999-07:00", "...+08:00", or "... +0800"
    for fmt in [
        "%Y-%m-%d %H:%M:%S%.f%:z",
        "%Y-%m-%d %H:%M:%S%:z",
        "%Y-%m-%d %H:%M:%S%.f%#z",
        "%Y-%m-%d %H:%M:%S%#z",
        "%Y-%m-%d %H:%M:%S%.f %#z",
        "%Y-%m-%d %H:%M:%S %#z",
        "%Y-%m-%dT%H:%M:%S%.f%:z",
        "%Y-%m-%dT%H:%M:%S%:z",
        "%Y-%m-%dT%H:%M:%S%.f%#z",
        "%Y-%m-%dT%H:%M:%S%#z",
    ] {
        if let Ok(dt) = DateTime::parse_from_str(s, fmt) {
            return Some(dt.with_timezone(&Utc));
        }
    }
    // Pure-Go modernc `time.Time.String()` with trailing timezone abbreviation:
    // e.g. "2026-01-01 12:00:00 +0800 CST", "2026-01-01 12:00:00.123456789 +0000 UTC",
    //      "2026-01-01 12:00:00 -0700 PDT", "2026-01-01 12:00:00 +0800 +08"
    let parts: Vec<&str> = s.split_whitespace().collect();
    if parts.len() >= 3 {
        let candidate_with_offset = format!("{} {} {}", parts[0], parts[1], parts[2]);
        for fmt in [
            "%Y-%m-%d %H:%M:%S%.f %#z",
            "%Y-%m-%d %H:%M:%S %#z",
            "%Y-%m-%d %H:%M:%S%.f %:z",
            "%Y-%m-%d %H:%M:%S %:z",
        ] {
            if let Ok(dt) = DateTime::parse_from_str(&candidate_with_offset, fmt) {
                return Some(dt.with_timezone(&Utc));
            }
        }
        if parts[2].eq_ignore_ascii_case("UTC") || parts[2].eq_ignore_ascii_case("GMT") {
            let naive_str = format!("{} {}", parts[0], parts[1]);
            for fmt in ["%Y-%m-%d %H:%M:%S%.f", "%Y-%m-%d %H:%M:%S"] {
                if let Ok(naive) = NaiveDateTime::parse_from_str(&naive_str, fmt) {
                    return Some(DateTime::from_naive_utc_and_offset(naive, Utc));
                }
            }
        }
    }
    // Naive UTC timestamps (SQLite CURRENT_TIMESTAMP / date strings)
    for fmt in [
        "%Y-%m-%d %H:%M:%S%.f",
        "%Y-%m-%d %H:%M:%S",
        "%Y-%m-%dT%H:%M:%S%.f",
        "%Y-%m-%dT%H:%M:%S",
    ] {
        if let Ok(naive) = NaiveDateTime::parse_from_str(s, fmt) {
            return Some(DateTime::from_naive_utc_and_offset(naive, Utc));
        }
    }
    None
}

/// Returns `true` if `raw_ts` parses cleanly and is `<= now`.
pub fn is_timestamp_due(raw_ts: &str, now: DateTime<Utc>) -> bool {
    parse_compat_timestamp(raw_ts).is_some_and(|dt| dt <= now)
}

// =============================================================================
// SQLite Busy Retry with Equal-Jitter Exponential Backoff (Go busy_retry.go)
// =============================================================================

#[derive(Debug, Clone, Copy)]
pub struct BusyRetryPolicy {
    pub max_attempts: u32,
    pub base_delay: Duration,
    pub max_delay: Duration,
    pub max_backoff: Duration,
}

impl Default for BusyRetryPolicy {
    fn default() -> Self {
        Self {
            max_attempts: 3,
            base_delay: Duration::from_millis(50),
            max_delay: Duration::from_secs(1),
            max_backoff: Duration::from_secs(3),
        }
    }
}

impl BusyRetryPolicy {
    /// Conservative retry policy for interactive HTTP paths (at most 1 retry).
    pub fn interactive() -> Self {
        Self {
            max_attempts: 2,
            ..Self::default()
        }
    }

    fn normalized(self) -> Self {
        let max_attempts = self.max_attempts.max(1);
        let base_delay = if self.base_delay.is_zero() {
            Duration::from_millis(50)
        } else {
            self.base_delay
        };
        let max_delay = self.max_delay.max(base_delay);
        let max_backoff = if self.max_backoff.is_zero() {
            Duration::from_secs(3)
        } else {
            self.max_backoff
        };
        Self {
            max_attempts,
            base_delay,
            max_delay,
            max_backoff,
        }
    }

    fn backoff_delay(&self, attempt: u32) -> Duration {
        let shift = attempt.saturating_sub(1).min(10);
        let factor = 1_u32 << shift;
        let capped = self
            .base_delay
            .saturating_mul(factor)
            .min(self.max_delay);
        let half = capped / 2;
        if half.is_zero() {
            return capped;
        }
        // Lightweight equal jitter in [d/2, d] using uuid entropy.
        let jitter_frac = (uuid::Uuid::new_v4().as_u128() % 1000) as f64 / 1000.0;
        let jitter_ns = (half.as_nanos() as f64 * jitter_frac) as u64;
        half + Duration::from_nanos(jitter_ns)
    }
}

pub fn is_sqlite_busy_error(err: &HexError) -> bool {
    let msg = err.to_string().to_ascii_lowercase();
    msg.contains("database is locked")
        || msg.contains("database is busy")
        || msg.contains("sqlite_busy")
        || msg.contains("sqlite_locked")
        || msg.contains("locked")
        || msg.contains("busy")
}

/// Execute an idempotent async SQLite operation with bounded exponential-jitter retry on SQLITE_BUSY/LOCKED.
pub async fn with_busy_retry<T, F, Fut>(f: F) -> Result<T>
where
    F: FnMut() -> Fut,
    Fut: Future<Output = Result<T>>,
{
    with_busy_retry_policy(BusyRetryPolicy::default(), f).await
}

/// Execute an idempotent async SQLite operation with a custom `BusyRetryPolicy`.
pub async fn with_busy_retry_policy<T, F, Fut>(policy: BusyRetryPolicy, mut f: F) -> Result<T>
where
    F: FnMut() -> Fut,
    Fut: Future<Output = Result<T>>,
{
    let policy = policy.normalized();
    let mut backoff_spent = Duration::ZERO;
    let mut attempt = 0_u32;

    loop {
        attempt += 1;
        match f().await {
            Ok(v) => return Ok(v),
            Err(err) => {
                if !is_sqlite_busy_error(&err) || attempt >= policy.max_attempts {
                    return Err(err);
                }
                let delay = policy.backoff_delay(attempt);
                if backoff_spent + delay > policy.max_backoff {
                    return Err(err);
                }
                backoff_spent += delay;
                tokio::time::sleep(delay).await;
            }
        }
    }
}

// =============================================================================
// Async LogBatcher (Original Timestamps, 2s Dedupe, Async Hook, Flush)
// =============================================================================

/// Optional async callback invoked after each accepted system log batch commits to SQLite
/// (e.g., to push SSE `"logs"` notifications and trigger anomaly alerts).
pub type SystemLogHook = Arc<
    dyn Fn(SystemLogEntry, String) -> Pin<Box<dyn Future<Output = ()> + Send>>
        + Send
        + Sync
        + 'static,
>;

enum SysLogMsg {
    Entry(SystemLogEntry, String),
    Flush(oneshot::Sender<()>),
}

enum ApiLogMsg {
    Entry(Box<ApiRequestLogEntry>, String),
    Flush(oneshot::Sender<()>),
}

#[derive(Clone)]
pub(crate) struct LogFlusher {
    sys_tx: mpsc::WeakSender<SysLogMsg>,
    api_tx: mpsc::WeakSender<ApiLogMsg>,
}

impl LogFlusher {
    pub(crate) async fn flush(&self) {
        let mut rxs = Vec::with_capacity(2);
        if let Some(tx) = self.sys_tx.upgrade() {
            let (ack_tx, ack_rx) = oneshot::channel();
            if tx.send(SysLogMsg::Flush(ack_tx)).await.is_ok() {
                rxs.push(ack_rx);
            }
        }
        if let Some(tx) = self.api_tx.upgrade() {
            let (ack_tx, ack_rx) = oneshot::channel();
            if tx.send(ApiLogMsg::Flush(ack_tx)).await.is_ok() {
                rxs.push(ack_rx);
            }
        }
        if !rxs.is_empty() {
            let _ = tokio::time::timeout(Duration::from_secs(3), async move {
                for rx in rxs {
                    let _ = rx.await;
                }
            })
            .await;
        }
    }
}

const SYSTEM_LOG_DEDUPE_WINDOW: Duration = Duration::from_secs(2);
const LOG_BATCH_FLUSH_SIZE: usize = 64;
const LOG_BATCH_FLUSH_INTERVAL: Duration = Duration::from_millis(250);

fn normalize_system_log_level(level: &str) -> String {
    match level.trim().to_ascii_lowercase().as_str() {
        "warning" | "warn" => "warn".to_string(),
        "error" | "err" => "error".to_string(),
        "success" | "ok" => "success".to_string(),
        "debug" => "debug".to_string(),
        _ => "info".to_string(),
    }
}

fn normalize_system_log_message(message: &str) -> String {
    message
        .replace("\r\n", "\n")
        .replace('\r', "\n")
        .trim()
        .to_string()
}

/// Async log batcher that aggregates `system_logs` & `api_request_logs` into
/// single SQLite transactions every 250ms or 64 entries, preserving each log's original
/// `created_at` timestamp, deduplicating burst identical messages over a 2-second window,
/// and invoking an optional async hook for SSE / anomaly notifications.
#[derive(Clone)]
pub struct LogBatcher {
    sys_tx: mpsc::Sender<SysLogMsg>,
    api_tx: mpsc::Sender<ApiLogMsg>,
    dedupe: Arc<Mutex<HashMap<String, Instant>>>,
    hook: Arc<RwLock<Option<SystemLogHook>>>,
}

impl LogBatcher {
    pub fn spawn(store: Store) -> Self {
        Self::spawn_with_hook(store, None)
    }

    pub fn spawn_with_hook(store: Store, initial_hook: Option<SystemLogHook>) -> Self {
        let (sys_tx, mut sys_rx) = mpsc::channel::<SysLogMsg>(2048);
        let (api_tx, mut api_rx) = mpsc::channel::<ApiLogMsg>(2048);
        let hook = Arc::new(RwLock::new(initial_hook));

        // Attach a weak flusher to Store so query/export/cleanup auto-flush before reading SQLite.
        store.attach_log_flusher(LogFlusher {
            sys_tx: sys_tx.downgrade(),
            api_tx: api_tx.downgrade(),
        });

        let store_sys = store.clone();
        let hook_sys = Arc::clone(&hook);
        tokio::spawn(async move {
            let mut buf: Vec<(SystemLogEntry, String)> = Vec::with_capacity(128);
            let mut interval = tokio::time::interval(LOG_BATCH_FLUSH_INTERVAL);
            loop {
                tokio::select! {
                    maybe = sys_rx.recv() => {
                        match maybe {
                            Some(SysLogMsg::Entry(item, created_at)) => {
                                buf.push((item, created_at));
                                if buf.len() >= LOG_BATCH_FLUSH_SIZE {
                                    Self::commit_sys_batch(&store_sys, &hook_sys, &mut buf).await;
                                }
                            }
                            Some(SysLogMsg::Flush(ack)) => {
                                Self::commit_sys_batch(&store_sys, &hook_sys, &mut buf).await;
                                let _ = ack.send(());
                            }
                            None => {
                                Self::commit_sys_batch(&store_sys, &hook_sys, &mut buf).await;
                                break;
                            }
                        }
                    }
                    _ = interval.tick() => {
                        Self::commit_sys_batch(&store_sys, &hook_sys, &mut buf).await;
                    }
                }
            }
        });

        tokio::spawn(async move {
            let mut buf: Vec<(ApiRequestLogEntry, String)> = Vec::with_capacity(128);
            let mut interval = tokio::time::interval(LOG_BATCH_FLUSH_INTERVAL);
            loop {
                tokio::select! {
                    maybe = api_rx.recv() => {
                        match maybe {
                            Some(ApiLogMsg::Entry(item, created_at)) => {
                                buf.push((*item, created_at));
                                if buf.len() >= LOG_BATCH_FLUSH_SIZE {
                                    let _ = store.insert_api_logs_batch_timed(&buf).await;
                                    buf.clear();
                                }
                            }
                            Some(ApiLogMsg::Flush(ack)) => {
                                if !buf.is_empty() {
                                    let _ = store.insert_api_logs_batch_timed(&buf).await;
                                    buf.clear();
                                }
                                let _ = ack.send(());
                            }
                            None => {
                                if !buf.is_empty() {
                                    let _ = store.insert_api_logs_batch_timed(&buf).await;
                                }
                                break;
                            }
                        }
                    }
                    _ = interval.tick() => {
                        if !buf.is_empty() {
                            let _ = store.insert_api_logs_batch_timed(&buf).await;
                            buf.clear();
                        }
                    }
                }
            }
        });

        Self {
            sys_tx,
            api_tx,
            dedupe: Arc::new(Mutex::new(HashMap::with_capacity(64))),
            hook,
        }
    }

    async fn commit_sys_batch(
        store: &Store,
        hook_lock: &Arc<RwLock<Option<SystemLogHook>>>,
        buf: &mut Vec<(SystemLogEntry, String)>,
    ) {
        if buf.is_empty() {
            return;
        }
        let batch = std::mem::take(buf);
        if let Err(err) = store.insert_system_logs_batch_timed(&batch).await {
            warn!(count = batch.len(), error = %err, "batch system log write failed");
            return;
        }
        let hook_opt = hook_lock.read().ok().and_then(|g| g.clone());
        if let Some(hook) = hook_opt {
            tokio::spawn(async move {
                for (entry, created_at) in batch {
                    hook(entry, created_at).await;
                }
            });
        }
    }

    /// Install or replace the async system-log callback hook (for SSE `"logs"` / anomaly notifications).
    pub fn set_system_log_hook(&self, hook: Option<SystemLogHook>) {
        if let Ok(mut guard) = self.hook.write() {
            *guard = hook;
        }
    }

    fn should_skip_duplicate(&self, level: &str, category: &str, message: &str, has_meta: bool) -> bool {
        if has_meta {
            return false;
        }
        let now = Instant::now();
        let key = format!("{level}\0{category}\0{message}");
        let Ok(mut map) = self.dedupe.lock() else {
            return false;
        };
        if let Some(&prev) = map.get(&key)
            && now.saturating_duration_since(prev) < SYSTEM_LOG_DEDUPE_WINDOW
        {
            return true;
        }
        map.insert(key, now);
        if map.len() > 256 {
            map.retain(|_, ts| now.saturating_duration_since(*ts) < SYSTEM_LOG_DEDUPE_WINDOW * 2);
        }
        false
    }

    pub fn push_system_log(&self, entry: SystemLogEntry) {
        self.push_system_log_at(entry, Utc::now().to_rfc3339());
    }

    /// Push a system log entry with an explicit RFC3339 `created_at` timestamp.
    pub fn push_system_log_at(&self, mut entry: SystemLogEntry, created_at: String) {
        entry.level = normalize_system_log_level(&entry.level);
        entry.category = entry.category.trim().to_ascii_lowercase();
        if entry.category.is_empty() {
            entry.category = "system".to_string();
        }
        entry.message = normalize_system_log_message(&entry.message);
        if entry.message.is_empty() {
            return;
        }
        let has_meta = !entry.metadata.trim().is_empty();
        if self.should_skip_duplicate(&entry.level, &entry.category, &entry.message, has_meta) {
            return;
        }
        let ts = if created_at.trim().is_empty() {
            Utc::now().to_rfc3339()
        } else {
            created_at
        };
        let _ = self.sys_tx.try_send(SysLogMsg::Entry(entry, ts));
    }

    pub fn push_api_log(&self, entry: ApiRequestLogEntry) {
        self.push_api_log_at(entry, Utc::now().to_rfc3339());
    }

    /// Push an API request log entry with an explicit RFC3339 `created_at` timestamp.
    pub fn push_api_log_at(&self, entry: ApiRequestLogEntry, created_at: String) {
        let ts = if created_at.trim().is_empty() {
            Utc::now().to_rfc3339()
        } else {
            created_at
        };
        let _ = self.api_tx.try_send(ApiLogMsg::Entry(Box::new(entry), ts));
    }

    pub fn log_system(&self, entry: SystemLogEntry) {
        self.push_system_log(entry);
    }

    pub fn log_api(&self, entry: ApiRequestLogEntry) {
        self.push_api_log(entry);
    }

    /// Flush all buffered log entries to SQLite (used before queries and during graceful shutdown).
    pub async fn flush(&self) {
        let (tx1, rx1) = oneshot::channel();
        let (tx2, rx2) = oneshot::channel();
        let _ = self.sys_tx.send(SysLogMsg::Flush(tx1)).await;
        let _ = self.api_tx.send(ApiLogMsg::Flush(tx2)).await;
        let _ = tokio::time::timeout(Duration::from_secs(3), async move {
            let _ = rx1.await;
            let _ = rx2.await;
        })
        .await;
    }
}

// =============================================================================
// Database Handle, Legacy Go SQLite Migration & Startup Backfills
// =============================================================================

/// Columns that legitimately allow `NULL` in Go/Rust business semantics and must NEVER
/// be forcibly overwritten with `''` or `0` during legacy NULL scrubbing.
fn is_nullable_business_column(table: &str, col: &str) -> bool {
    // Global nullable timestamp / pointer columns
    if matches!(
        col,
        "expires_at"
            | "ended_at"
            | "paid_at"
            | "granted_at"
            | "cleared_at"
            | "used_at"
            | "reverted_at"
            | "last_login_at"
            | "bound_at"
            | "grace_started_at"
            | "next_search_at"
            | "next_retry_at"
            | "open_until"
            | "cooldown_until"
            | "deleted_at"
            | "purge_after"
            | "completed_at"
            | "last_poll_at"
            | "last_event_at"
            | "last_attempt_at"
            | "metadata_refreshed_at"
            | "next_refresh_at"
            | "grabbed_at"
            | "fulfilled_at"
            | "stalled_since"
            | "next_upload_retry"
            | "air_at"
            | "previous_air_at"
            | "last_rescheduled_at"
            | "last_searched_at"
            | "emby_date_created"
            | "emby_date_last_saved"
            | "last_synced"
            | "account_expiry_date"
            | "last_failure_at"
            | "last_success_at"
            | "uploaded_at"
    ) {
        return true;
    }

    // Table-specific nullable columns (pointers / three-state JSON / optional IDs / coords)
    matches!(
        (table, col),
        ("strm_task_records", "started_at")
            | ("strm_incremental_baselines", "snapshot_gzip")
            | ("media_pipeline_jobs", "season_number")
            | ("media_items", "identity_twins_json")
            | ("subscriptions", "rule_set_id")
            | ("subscriptions", "organizer_task_index")
            | ("subscription_wanted_items", "current_quality_json")
            | ("subscription_wanted_items", "active_attempt_id")
            | ("subscription_wanted_items", "pipeline_job_id")
            | ("resource_candidates", "seeders")
            | ("resource_candidates", "leechers")
            | ("resource_candidates", "download_factor")
            | ("resource_candidates", "hit_and_run")
            | ("resource_candidates", "published_at")
            | ("subscription_attempts", "candidate_id")
            | ("subscription_attempts", "pipeline_job_id")
            | ("subscription_attempts", "replaced_attempt_id")
            | ("subscription_activities", "wanted_item_id")
            | ("download_episode_claims", "wanted_item_id")
            | ("download_episode_claims", "attempt_id")
            | ("download_episode_plans", "subscription_id")
            | ("download_episode_plans", "attempt_id")
            | ("download_episode_plans", "pipeline_job_id")
            | ("download_episode_plans", "organizer_record_id")
            | ("subscription_share_list_cache", "entries_gzip")
            | ("ip_location_cache", "latitude")
            | ("ip_location_cache", "longitude")
    )
}

fn is_non_null_timestamp_column(table: &str, col: &str) -> bool {
    matches!(
        col,
        "created_at"
            | "updated_at"
            | "checked_at"
            | "seen_at"
            | "observed_at"
            | "last_seen_at"
            | "last_activity_at"
            | "processed_at"
            | "last_full_sync_at"
            | "first_seen_at"
            | "last_notified_at"
            | "applied_at"
    ) || matches!(
        (table, col),
        ("emby_playback_sessions", "started_at") | ("hexpool_published_files", "published_at")
    )
}

/// Top-level database handle managing the SQLite pool, schema migration, and log batcher.
#[derive(Clone)]
pub struct Database {
    pool: SqlitePool,
    store: Store,
}

impl Database {
    /// Open or create a SQLite database at `path` with WAL tuning and automatic Go-compatible migration.
    pub async fn open(path: impl AsRef<Path>) -> Result<Self> {
        let path = path.as_ref();
        if let Some(parent) = path.parent()
            && !parent.as_os_str().is_empty()
        {
            std::fs::create_dir_all(parent)?;
        }
        let dsn = format!("sqlite://{}", path.display());
        let opts = SqliteConnectOptions::from_str(&dsn)
            .map_err(|e| HexError::Config(format!("invalid sqlite dsn: {e}")))?
            .create_if_missing(true)
            .journal_mode(SqliteJournalMode::Wal)
            .synchronous(SqliteSynchronous::Normal)
            .busy_timeout(Duration::from_millis(15_000))
            .foreign_keys(false)
            .pragma("cache_size", "-32000")
            .pragma("temp_store", "MEMORY")
            .pragma("mmap_size", "134217728")
            .pragma("wal_autocheckpoint", "2000");

        let pool = SqlitePoolOptions::new()
            .max_connections(8)
            .connect_with(opts)
            .await
            .map_err(|e| HexError::Other(format!("open sqlite failed: {e}")))?;

        let db = Self {
            store: Store::new(pool.clone()),
            pool,
        };
        db.migrate().await?;
        Ok(db)
    }

    /// Alias for [`Database::open`].
    pub async fn connect(path: impl AsRef<Path>) -> Result<Self> {
        Self::open(path).await
    }

    pub async fn open_in_memory() -> Result<Self> {
        let opts = SqliteConnectOptions::from_str("sqlite::memory:")
            .map_err(|e| HexError::Config(format!("invalid memory sqlite dsn: {e}")))?
            .busy_timeout(Duration::from_millis(15_000))
            .foreign_keys(false);
        let pool = SqlitePoolOptions::new()
            .max_connections(1)
            .connect_with(opts)
            .await
            .map_err(|e| HexError::Other(format!("open memory sqlite failed: {e}")))?;
        let db = Self {
            store: Store::new(pool.clone()),
            pool,
        };
        db.migrate().await?;
        Ok(db)
    }

    pub async fn migrate(&self) -> Result<()> {
        // Phase 1: Create any missing tables first (defer CREATE INDEX until after column migrations).
        for stmt in schema::SCHEMA_STATEMENTS {
            let trimmed = stmt.trim_start();
            if !trimmed.starts_with("CREATE INDEX") && !trimmed.starts_with("CREATE UNIQUE INDEX") {
                sqlx::query(*stmt).execute(&self.pool).await.map_err(|e| {
                    HexError::Other(format!("schema table migration failed: {e}\nSQL: {stmt}"))
                })?;
            }
        }

        // Seed baseline schema_migrations row (aligned with Go migration/types.go).
        let now = Utc::now().to_rfc3339();
        let _ = sqlx::query(
            "INSERT OR IGNORE INTO schema_migrations (version, name, batch, applied_at) VALUES (1, 'baseline_schema', 1, ?)",
        )
        .bind(&now)
        .execute(&self.pool)
        .await;

        // Phase 2: Upgrade legacy Go SQLite schemas (rename GORM columns, add missing columns,
        // downgrade unique shadow index, scrub legacy NULLs across ALL tables, normalize timestamps).
        self.migrate_legacy_go_schema().await?;

        // Phase 3: Create all 140+ schema indexes (including partial & unique indexes).
        for stmt in schema::SCHEMA_STATEMENTS {
            let trimmed = stmt.trim_start();
            if (trimmed.starts_with("CREATE INDEX") || trimmed.starts_with("CREATE UNIQUE INDEX"))
                && let Err(err) = sqlx::query(*stmt).execute(&self.pool).await
            {
                warn!(sql = *stmt, error = %err, "migration index skipped");
            }
        }

        // Phase 4: Idempotent startup backfills (compact_search_text & playback_daily_stats).
        self.backfill_candidate_compact_search_text().await?;
        self.backfill_playback_daily_stats().await?;

        Ok(())
    }

    async fn table_columns(&self, table: &str) -> Result<HashSet<String>> {
        let sql = sqlx::AssertSqlSafe(format!("SELECT cid, name FROM pragma_table_info('{table}')"));
        let rows: Vec<(i64, String)> = sqlx::query_as(sql)
            .fetch_all(&self.pool)
            .await
            .map_err(|e| HexError::Other(format!("pragma_table_info({table}) failed: {e}")))?;
        Ok(rows.into_iter().map(|(_, n)| n).collect())
    }

    async fn list_all_tables(&self) -> Result<Vec<String>> {
        let rows: Vec<(String,)> = sqlx::query_as(
            "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name ASC",
        )
        .fetch_all(&self.pool)
        .await
        .map_err(|e| HexError::Other(format!("list tables failed: {e}")))?;
        Ok(rows.into_iter().map(|(n,)| n).collect())
    }

    async fn rename_column_if_needed(&self, table: &str, old_col: &str, new_col: &str) -> Result<()> {
        let cols = self.table_columns(table).await?;
        if cols.contains(old_col) && !cols.contains(new_col) {
            let sql = sqlx::AssertSqlSafe(format!(
                "ALTER TABLE {table} RENAME COLUMN {old_col} TO {new_col}"
            ));
            sqlx::query(sql).execute(&self.pool).await.map_err(|e| {
                HexError::Other(format!(
                    "rename column {table}.{old_col} -> {new_col} failed: {e}"
                ))
            })?;
        }
        Ok(())
    }

    async fn ensure_column(
        &self,
        table: &str,
        col: &str,
        ddl_type: &str,
        cache: &mut HashMap<String, HashSet<String>>,
    ) -> Result<()> {
        if !cache.contains_key(table) {
            let cols = self.table_columns(table).await?;
            cache.insert(table.to_string(), cols);
        }
        let cols = cache.get_mut(table).expect("table cached");
        if !cols.is_empty() && !cols.contains(col) {
            let sql = sqlx::AssertSqlSafe(format!(
                "ALTER TABLE {table} ADD COLUMN {col} {ddl_type}"
            ));
            sqlx::query(sql).execute(&self.pool).await.map_err(|e| {
                HexError::Other(format!("add column {table}.{col} failed: {e}"))
            })?;
            cols.insert(col.to_string());
        }
        Ok(())
    }

    async fn migrate_legacy_go_schema(&self) -> Result<()> {
        // 1. Rename GORM snake_case edge-case columns (`IMDbID` -> `im_db_id`, `ED2K` -> `ed2_k`).
        self.rename_column_if_needed("media_items", "im_db_id", "imdb_id")
            .await?;
        self.rename_column_if_needed("resource_candidates", "im_db_id", "imdb_id")
            .await?;
        self.rename_column_if_needed("resource_candidates", "ed2_k", "ed2k")
            .await?;

        // 2. Add ALL missing late-added columns across Go & Rust schema iterations.
        // Note: SQLite ALTER TABLE ADD COLUMN requires constant defaults (no CURRENT_TIMESTAMP).
        const REQUIRED_COLUMNS: &[(&str, &str, &str)] = &[
            // path_pickcode & strm_*
            ("path_pickcode", "binding_generation", "INTEGER NOT NULL DEFAULT 0"),
            ("strm_task_records", "binding_generation", "INTEGER NOT NULL DEFAULT 0"),
            ("strm_life_event_state", "binding_generation", "INTEGER NOT NULL DEFAULT 1"),
            ("strm_life_event_state", "init_mode", "TEXT NOT NULL DEFAULT 'latest'"),
            ("strm_life_event_state", "last_poll_at", "TEXT"),
            ("strm_life_event_state", "last_event_at", "TEXT"),
            ("strm_life_event_state", "last_error", "TEXT NOT NULL DEFAULT ''"),
            ("strm_life_event_state", "consecutive_failures", "INTEGER NOT NULL DEFAULT 0"),
            ("strm_life_event_state", "events_processed_total", "INTEGER NOT NULL DEFAULT 0"),
            ("strm_incremental_baselines", "account_key", "TEXT NOT NULL DEFAULT ''"),
            ("strm_incremental_baselines", "root_path", "TEXT NOT NULL DEFAULT ''"),
            ("strm_incremental_baselines", "output_dir", "TEXT NOT NULL DEFAULT ''"),
            ("strm_incremental_baselines", "binding_generation", "INTEGER NOT NULL DEFAULT 1"),
            ("strm_incremental_baselines", "cursor", "TEXT NOT NULL DEFAULT ''"),
            ("strm_incremental_baselines", "root_cid", "TEXT NOT NULL DEFAULT ''"),
            ("strm_incremental_baselines", "last_full_sync_at", "TEXT NOT NULL DEFAULT ''"),
            ("strm_incremental_baselines", "snapshot_gzip", "BLOB"),
            // upload_records
            ("upload_records", "binding_generation", "INTEGER NOT NULL DEFAULT 0"),
            ("upload_records", "driver_name", "TEXT NOT NULL DEFAULT ''"),
            ("upload_records", "ed2k", "TEXT NOT NULL DEFAULT ''"),
            // organizer_records & organizer_record_metas & share_transfer_snapshots
            ("organizer_records", "pipeline_job_id", "INTEGER NOT NULL DEFAULT 0"),
            ("organizer_records", "current_path", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "remote_file_id", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "pick_code", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "sha1", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "file_size", "INTEGER NOT NULL DEFAULT 0"),
            ("organizer_records", "quality", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "source", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "video_codec", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "manual_override", "INTEGER NOT NULL DEFAULT 0"),
            ("organizer_record_metas", "identity_confidence", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_record_metas", "review_reason", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_record_metas", "ambiguous_count", "INTEGER NOT NULL DEFAULT 0"),
            ("share_transfer_snapshots", "pipeline_job_id", "INTEGER NOT NULL DEFAULT 0"),
            ("share_transfer_snapshots", "receive_code", "TEXT NOT NULL DEFAULT ''"),
            ("share_transfer_snapshots", "task_index", "INTEGER NOT NULL DEFAULT 0"),
            ("share_transfer_snapshots", "top_level_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("share_transfer_snapshots", "files_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("share_transfer_snapshots", "status", "TEXT NOT NULL DEFAULT 'pending'"),
            ("share_transfer_snapshots", "skipped_count", "INTEGER NOT NULL DEFAULT 0"),
            ("share_transfer_snapshots", "pending_count", "INTEGER NOT NULL DEFAULT 0"),
            // media_pipeline_jobs
            ("media_pipeline_jobs", "identity_mode", "TEXT NOT NULL DEFAULT 'auto'"),
            ("media_pipeline_jobs", "origin", "TEXT NOT NULL DEFAULT ''"),
            ("media_pipeline_jobs", "subscription_id", "INTEGER NOT NULL DEFAULT 0"),
            ("media_pipeline_jobs", "media_request_id", "INTEGER NOT NULL DEFAULT 0"),
            ("media_pipeline_jobs", "original_title", "TEXT NOT NULL DEFAULT ''"),
            ("media_pipeline_jobs", "media_year", "INTEGER NOT NULL DEFAULT 0"),
            ("media_pipeline_jobs", "season_number", "INTEGER"),
            ("media_pipeline_jobs", "start_episode_number", "INTEGER NOT NULL DEFAULT 1"),
            ("media_pipeline_jobs", "total_episode_count", "INTEGER NOT NULL DEFAULT 0"),
            ("media_pipeline_jobs", "organizer_task_index", "INTEGER NOT NULL DEFAULT 0"),
            ("media_pipeline_jobs", "strm_task_indexes_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("media_pipeline_jobs", "auto_organize", "INTEGER NOT NULL DEFAULT 1"),
            ("media_pipeline_jobs", "auto_generate_strm", "INTEGER NOT NULL DEFAULT 1"),
            ("media_pipeline_jobs", "overwrite_existing", "INTEGER NOT NULL DEFAULT 0"),
            ("media_pipeline_jobs", "snapshot_id", "INTEGER NOT NULL DEFAULT 0"),
            ("media_pipeline_jobs", "error_code", "TEXT NOT NULL DEFAULT ''"),
            ("media_pipeline_jobs", "error_message", "TEXT NOT NULL DEFAULT ''"),
            ("media_pipeline_jobs", "attempts", "INTEGER NOT NULL DEFAULT 0"),
            ("media_pipeline_jobs", "last_attempt_at", "TEXT"),
            // media_items
            ("media_items", "imdb_id", "TEXT NOT NULL DEFAULT ''"),
            ("media_items", "douban_id", "TEXT NOT NULL DEFAULT ''"),
            ("media_items", "original_language", "TEXT NOT NULL DEFAULT ''"),
            ("media_items", "origin_countries_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("media_items", "genre_ids_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("media_items", "studios_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("media_items", "aliases_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("media_items", "identity_twins_json", "TEXT"),
            ("media_items", "metadata_refreshed_at", "TEXT"),
            ("media_items", "next_refresh_at", "TEXT"),
            // subscriptions
            ("subscriptions", "selection_mode", "TEXT NOT NULL DEFAULT 'smart'"),
            ("subscriptions", "rule_set_id", "INTEGER"),
            ("subscriptions", "smart_policy_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("subscriptions", "seasons_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("subscriptions", "follow_future", "INTEGER NOT NULL DEFAULT 1"),
            ("subscriptions", "episode_caps_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("subscriptions", "episode_floors_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("subscriptions", "episode_evidence_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("subscriptions", "target_storage_id", "TEXT NOT NULL DEFAULT ''"),
            ("subscriptions", "playback_storage_id", "TEXT NOT NULL DEFAULT ''"),
            ("subscriptions", "organizer_task_index", "INTEGER"),
            ("subscriptions", "strm_task_indexes_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("subscriptions", "delivery_order_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("subscriptions", "upgrade_enabled", "INTEGER NOT NULL DEFAULT 0"),
            ("subscriptions", "pinned_shares_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("subscriptions", "source_ids_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("subscriptions", "downloader_id", "TEXT NOT NULL DEFAULT ''"),
            ("subscriptions", "last_activity_at", "TEXT NOT NULL DEFAULT ''"),
            ("subscriptions", "created_by", "TEXT NOT NULL DEFAULT ''"),
            ("subscriptions", "origin", "TEXT NOT NULL DEFAULT ''"),
            // subscription_wanted_items
            ("subscription_wanted_items", "in_scope", "INTEGER NOT NULL DEFAULT 1"),
            ("subscription_wanted_items", "air_date", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_wanted_items", "selection_state_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("subscription_wanted_items", "next_search_at", "TEXT"),
            ("subscription_wanted_items", "search_attempts", "INTEGER NOT NULL DEFAULT 0"),
            ("subscription_wanted_items", "current_quality_json", "TEXT"),
            ("subscription_wanted_items", "current_file_path", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_wanted_items", "current_storage_id", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_wanted_items", "locked_series_key", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_wanted_items", "active_attempt_id", "INTEGER"),
            ("subscription_wanted_items", "active_info_hash", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_wanted_items", "pipeline_job_id", "INTEGER"),
            ("subscription_wanted_items", "emby_synced", "INTEGER NOT NULL DEFAULT 0"),
            ("subscription_wanted_items", "grabbed_at", "TEXT"),
            ("subscription_wanted_items", "fulfilled_at", "TEXT"),
            // resource_candidates
            ("resource_candidates", "source_instance_id", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "source_kind", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "provider", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "category", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "external_id", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "subtitle", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "compact_search_text", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "detail_url", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "download_url", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "receive_code", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "sha1", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "ed2k", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "info_hash", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "imdb_id", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "douban_id", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "tmdb_id", "INTEGER NOT NULL DEFAULT 0"),
            ("resource_candidates", "size_bytes", "INTEGER NOT NULL DEFAULT 0"),
            ("resource_candidates", "seeders", "INTEGER"),
            ("resource_candidates", "leechers", "INTEGER"),
            ("resource_candidates", "download_factor", "REAL"),
            ("resource_candidates", "hit_and_run", "INTEGER"),
            ("resource_candidates", "requires_unlock", "INTEGER NOT NULL DEFAULT 0"),
            ("resource_candidates", "unlock_cost", "INTEGER NOT NULL DEFAULT 0"),
            ("resource_candidates", "published_at", "TEXT"),
            ("resource_candidates", "observed_at", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "parsed_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("resource_candidates", "parse_version", "INTEGER NOT NULL DEFAULT 1"),
            ("resource_candidates", "last_seen_at", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "expires_at", "TEXT"),
            // subscription_attempts
            ("subscription_attempts", "candidate_id", "INTEGER"),
            ("subscription_attempts", "candidate_fingerprint", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "units_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("subscription_attempts", "delivery_method", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "owned_by_hexgate", "INTEGER NOT NULL DEFAULT 1"),
            ("subscription_attempts", "target_storage_id", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "downloader_id", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "info_hash", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "offline_task_id", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "save_path", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "selected_files_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("subscription_attempts", "stage_local_path", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "remote_path", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "pipeline_job_id", "INTEGER"),
            ("subscription_attempts", "replaced_attempt_id", "INTEGER"),
            ("subscription_attempts", "last_downloaded_bytes", "INTEGER NOT NULL DEFAULT 0"),
            ("subscription_attempts", "stalled_since", "TEXT"),
            ("subscription_attempts", "upload_retry_count", "INTEGER NOT NULL DEFAULT 0"),
            ("subscription_attempts", "next_upload_retry", "TEXT"),
            ("subscription_attempts", "quality_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("subscription_attempts", "failure_reason", "TEXT NOT NULL DEFAULT ''"),
            ("subscription_attempts", "blacklisted", "INTEGER NOT NULL DEFAULT 0"),
            // download_episode_plans & custom_pt_site_adapters
            ("download_episode_plans", "subscription_id", "INTEGER"),
            ("download_episode_plans", "attempt_id", "INTEGER"),
            ("download_episode_plans", "pipeline_job_id", "INTEGER"),
            ("download_episode_plans", "organizer_record_id", "INTEGER"),
            ("download_episode_plans", "canonical_season", "INTEGER NOT NULL DEFAULT 0"),
            ("download_episode_plans", "canonical_episode", "INTEGER NOT NULL DEFAULT 0"),
            ("download_episode_plans", "split_package_detected", "INTEGER NOT NULL DEFAULT 0"),
            ("download_episode_plans", "split_package_reason", "TEXT NOT NULL DEFAULT ''"),
            ("download_episode_plans", "note", "TEXT NOT NULL DEFAULT ''"),
            ("custom_pt_site_adapters", "previous_package_json", "TEXT NOT NULL DEFAULT ''"),
            ("custom_pt_site_adapters", "previous_version", "TEXT NOT NULL DEFAULT ''"),
            ("custom_pt_site_adapters", "settings_json", "TEXT NOT NULL DEFAULT '{}'"),
            // hexpool_published_files
            ("hexpool_published_files", "media_type", "TEXT NOT NULL DEFAULT ''"),
            ("hexpool_published_files", "tmdb_id", "INTEGER NOT NULL DEFAULT 0"),
            ("hexpool_published_files", "tmdb_title", "TEXT NOT NULL DEFAULT ''"),
            ("hexpool_published_files", "tmdb_year", "INTEGER NOT NULL DEFAULT 0"),
            ("hexpool_published_files", "season", "INTEGER NOT NULL DEFAULT 0"),
            ("hexpool_published_files", "episode", "INTEGER NOT NULL DEFAULT 0"),
            ("hexpool_published_files", "quality", "TEXT NOT NULL DEFAULT ''"),
            ("hexpool_published_files", "source", "TEXT NOT NULL DEFAULT ''"),
            ("hexpool_published_files", "video_codec", "TEXT NOT NULL DEFAULT ''"),
            ("hexpool_published_files", "publish_origin", "TEXT NOT NULL DEFAULT 'strm'"),
            ("hexpool_published_files", "published_at", "TEXT NOT NULL DEFAULT ''"),
            ("hexpool_published_files", "enabled", "INTEGER NOT NULL DEFAULT 1"),
            ("hexpool_published_files", "user_disabled", "INTEGER NOT NULL DEFAULT 0"),
            // media_segments
            ("media_segments", "series_id", "TEXT NOT NULL DEFAULT ''"),
            ("media_segments", "series_key", "TEXT NOT NULL DEFAULT ''"),
            ("media_segments", "series_name", "TEXT NOT NULL DEFAULT ''"),
            ("media_segments", "episode_name", "TEXT NOT NULL DEFAULT ''"),
            ("media_segments", "imdb_id", "TEXT NOT NULL DEFAULT ''"),
            ("media_segments", "tmdb_id", "INTEGER NOT NULL DEFAULT 0"),
            ("media_segments", "season_number", "INTEGER NOT NULL DEFAULT 0"),
            ("media_segments", "episode_number", "INTEGER NOT NULL DEFAULT 0"),
            ("media_segments", "confidence", "REAL NOT NULL DEFAULT 0"),
            ("media_segments", "status", "TEXT NOT NULL DEFAULT 'ok'"),
            ("media_segments", "anomaly_reason", "TEXT NOT NULL DEFAULT ''"),
            ("media_segments", "checked_at", "TEXT NOT NULL DEFAULT ''"),
            // emby_shadow_episodes & emby_playback_sessions
            ("emby_shadow_episodes", "series_id", "TEXT NOT NULL DEFAULT ''"),
            ("emby_shadow_episodes", "series_name", "TEXT NOT NULL DEFAULT ''"),
            ("emby_shadow_episodes", "path", "TEXT NOT NULL DEFAULT ''"),
            ("emby_shadow_episodes", "emby_date_created", "TEXT"),
            ("emby_shadow_episodes", "emby_date_last_saved", "TEXT"),
            ("emby_shadow_episodes", "seen_at", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "emby_user_name", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "source", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "driver", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "ip", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "network", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "location", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "client", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "device", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "started_at", "TEXT NOT NULL DEFAULT ''"),
            ("emby_playback_sessions", "ended_at", "TEXT"),
            ("emby_playback_sessions", "duration_seconds", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_playback_sessions", "last_progress_percent", "REAL NOT NULL DEFAULT 0"),
            // emby_user_accounts
            ("emby_user_accounts", "display_name", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "email", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "avatar_url", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "theme", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "ui_theme", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "role", "TEXT NOT NULL DEFAULT 'user'"),
            ("emby_user_accounts", "enabled", "INTEGER NOT NULL DEFAULT 1"),
            ("emby_user_accounts", "expires_at", "TEXT"),
            ("emby_user_accounts", "never_expires", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_user_accounts", "ip_threshold", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_user_accounts", "granules", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_user_accounts", "invite_quota", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_user_accounts", "inviter_emby_user_id", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "last_checkin_date", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "checkin_streak", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_user_accounts", "grace_deducted_days", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_user_accounts", "grace_started_at", "TEXT"),
            ("emby_user_accounts", "portal_pass_hash", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "cookie", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "account_name", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "account_user_id", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "account_user_name", "TEXT NOT NULL DEFAULT ''"),
            ("emby_user_accounts", "bound_at", "TEXT"),
            ("emby_user_accounts", "last_login_at", "TEXT"),
            // emby_invites
            ("emby_invites", "token_hash", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "token_prefix", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "group_id", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "library_scope", "TEXT NOT NULL DEFAULT 'all'"),
            ("emby_invites", "allowed_library_ids_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("emby_invites", "allowed_library_names_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("emby_invites", "account_valid_days", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_invites", "account_expiry_date", "TEXT"),
            ("emby_invites", "inviter_emby_user_id", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "invitee_emby_user_id", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "invitee_emby_user_name", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "cost_granules", "INTEGER NOT NULL DEFAULT 0"),
            ("emby_invites", "note", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "is_active", "INTEGER NOT NULL DEFAULT 1"),
            ("emby_invites", "created_by", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "used_at", "TEXT"),
            // wallet_transactions
            ("wallet_transactions", "emby_user_name", "TEXT NOT NULL DEFAULT ''"),
            ("wallet_transactions", "related_type", "TEXT NOT NULL DEFAULT ''"),
            ("wallet_transactions", "related_id", "TEXT NOT NULL DEFAULT ''"),
            ("wallet_transactions", "related_order_id", "TEXT NOT NULL DEFAULT ''"),
            ("wallet_transactions", "idempotency_key", "TEXT NOT NULL DEFAULT ''"),
            ("wallet_transactions", "note", "TEXT NOT NULL DEFAULT ''"),
            ("wallet_transactions", "operator", "TEXT NOT NULL DEFAULT ''"),
            // payment_products & payment_orders
            ("payment_products", "currency", "TEXT NOT NULL DEFAULT 'CNY'"),
            ("payment_products", "duration_days", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_products", "group_id", "TEXT NOT NULL DEFAULT ''"),
            ("payment_products", "library_scope", "TEXT NOT NULL DEFAULT 'all'"),
            ("payment_products", "allowed_library_ids_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("payment_products", "badge", "TEXT NOT NULL DEFAULT ''"),
            ("payment_products", "features_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("payment_products", "stock", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_products", "reserved", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_products", "sold", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_products", "per_user_limit", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_products", "deleted_at", "TEXT"),
            ("payment_orders", "entitlement_snapshot_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("payment_orders", "original_amount_cents", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "points_used", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "points_discount_cents", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "cashback_granules", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "points_held", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "refunded_cents", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "currency", "TEXT NOT NULL DEFAULT 'CNY'"),
            ("payment_orders", "provider_order_id", "TEXT NOT NULL DEFAULT ''"),
            ("payment_orders", "pay_url", "TEXT NOT NULL DEFAULT ''"),
            ("payment_orders", "qr_code", "TEXT NOT NULL DEFAULT ''"),
            ("payment_orders", "grant_status", "TEXT NOT NULL DEFAULT 'none'"),
            ("payment_orders", "grant_attempts", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "grant_result_json", "TEXT NOT NULL DEFAULT ''"),
            ("payment_orders", "last_error", "TEXT NOT NULL DEFAULT ''"),
            ("payment_orders", "provisioning_payload_enc", "TEXT NOT NULL DEFAULT ''"),
            ("payment_orders", "client_ip", "TEXT NOT NULL DEFAULT ''"),
            ("payment_orders", "verify_source", "TEXT NOT NULL DEFAULT ''"),
            ("payment_orders", "late_payment", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "stock_reserved", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "paid_at", "TEXT"),
            ("payment_orders", "granted_at", "TEXT"),
            // points_shop_items, points_coupons, points_redeem_orders
            ("points_shop_items", "duration_days", "INTEGER NOT NULL DEFAULT 0"),
            ("points_shop_items", "ip_delta", "INTEGER NOT NULL DEFAULT 0"),
            ("points_shop_items", "group_id", "TEXT NOT NULL DEFAULT ''"),
            ("points_shop_items", "valid_days", "INTEGER NOT NULL DEFAULT 0"),
            ("points_shop_items", "stock", "INTEGER NOT NULL DEFAULT 0"),
            ("points_shop_items", "sold", "INTEGER NOT NULL DEFAULT 0"),
            ("points_shop_items", "per_user_limit", "INTEGER NOT NULL DEFAULT 0"),
            ("points_shop_items", "badge", "TEXT NOT NULL DEFAULT ''"),
            ("points_shop_items", "features_json", "TEXT NOT NULL DEFAULT '[]'"),
            ("points_shop_items", "deleted_at", "TEXT"),
            ("points_coupons", "creator_type", "TEXT NOT NULL DEFAULT 'admin'"),
            ("points_coupons", "creator_emby_user_id", "TEXT NOT NULL DEFAULT ''"),
            ("points_coupons", "creator_name", "TEXT NOT NULL DEFAULT ''"),
            ("points_coupons", "split_mode", "TEXT NOT NULL DEFAULT 'fixed'"),
            ("points_coupons", "total_granules", "INTEGER NOT NULL DEFAULT 0"),
            ("points_coupons", "remaining_granules", "INTEGER NOT NULL DEFAULT 0"),
            ("points_coupons", "fee_granules", "INTEGER NOT NULL DEFAULT 0"),
            ("points_coupons", "per_claim_granules", "INTEGER NOT NULL DEFAULT 0"),
            ("points_coupons", "max_claims", "INTEGER NOT NULL DEFAULT 1"),
            ("points_coupons", "claimed_count", "INTEGER NOT NULL DEFAULT 0"),
            ("points_coupons", "expires_at", "TEXT"),
            ("points_coupons", "enabled", "INTEGER NOT NULL DEFAULT 1"),
            ("points_coupons", "note", "TEXT NOT NULL DEFAULT ''"),
            ("points_redeem_orders", "emby_user_name", "TEXT NOT NULL DEFAULT ''"),
            ("points_redeem_orders", "result_summary", "TEXT NOT NULL DEFAULT ''"),
            ("points_redeem_orders", "result_json", "TEXT NOT NULL DEFAULT '{}'"),
            ("points_redeem_orders", "expires_at", "TEXT"),
            ("points_redeem_orders", "reverted_at", "TEXT"),
            ("points_redeem_orders", "revert_payload_json", "TEXT NOT NULL DEFAULT ''"),
            // ip_location_cache & system_logs
            ("ip_location_cache", "provider", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "location", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "district", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "street", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "isp", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "latitude", "REAL"),
            ("ip_location_cache", "longitude", "REAL"),
            ("ip_location_cache", "formatted", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "uploaded_at", "TEXT"),
            ("ip_location_cache", "expires_at", "TEXT NOT NULL DEFAULT ''"),
            ("system_logs", "metadata", "TEXT NOT NULL DEFAULT ''"),
        ];
        let mut col_cache: HashMap<String, HashSet<String>> = HashMap::new();
        for (table, col, ddl) in REQUIRED_COLUMNS {
            self.ensure_column(table, col, ddl, &mut col_cache).await?;
        }

        // 3. Downgrade legacy unique idx_emby_shadow_episode_item so non-unique index can be created.
        let is_unique: Option<(i64,)> = sqlx::query_as(
            "SELECT \"unique\" FROM pragma_index_list('emby_shadow_episodes') WHERE name = 'idx_emby_shadow_episode_item'",
        )
        .fetch_optional(&self.pool)
        .await
        .ok()
        .flatten();
        if matches!(is_unique, Some((1,))) {
            let _ = sqlx::query("DROP INDEX IF EXISTS idx_emby_shadow_episode_item")
                .execute(&self.pool)
                .await;
        }

        // 4. Scrub legacy NULL values across ALL 73+ tables (even when Go GORM declared `notnull = 0`!),
        // while preserving NULL in legitimately nullable business time/pointer columns and BLOBs.
        let all_tables = self.list_all_tables().await?;
        for table in &all_tables {
            let pragma_sql = sqlx::AssertSqlSafe(format!(
                "SELECT name, type, \"notnull\", dflt_value, pk FROM pragma_table_info('{table}')"
            ));
            let info: Vec<(String, String, i64, Option<String>, i64)> = sqlx::query_as(pragma_sql)
                .fetch_all(&self.pool)
                .await
                .unwrap_or_default();

            let mut scrub_cols: Vec<(String, &'static str)> = Vec::new();
            for (col, col_type, _notnull, dflt, pk) in info {
                if pk > 0 {
                    continue;
                }
                let ty = col_type.to_ascii_uppercase();
                if ty.contains("BLOB") {
                    continue;
                }
                if is_nullable_business_column(table, &col) {
                    continue;
                }
                let fallback: &'static str = if ty.contains("INT")
                    || ty.contains("REAL")
                    || ty.contains("NUM")
                    || ty.contains("FLOAT")
                    || ty.contains("DOUBLE")
                    || ty.contains("BOOL")
                    || ty.contains("DECIMAL")
                {
                    if dflt.as_deref().is_some_and(|d| {
                        let t = d.trim();
                        t == "1" || t.eq_ignore_ascii_case("true")
                    }) {
                        "1"
                    } else {
                        "0"
                    }
                } else if is_non_null_timestamp_column(table, &col)
                    || dflt
                        .as_deref()
                        .is_some_and(|d| d.to_ascii_uppercase().contains("CURRENT_TIMESTAMP"))
                {
                    "CURRENT_TIMESTAMP"
                } else {
                    "''"
                };
                scrub_cols.push((col, fallback));
            }

            if scrub_cols.is_empty() {
                continue;
            }

            // Single-pass UPDATE per table touching only rows with at least one NULL column.
            let set_clause = scrub_cols
                .iter()
                .map(|(c, fb)| format!("\"{c}\" = COALESCE(\"{c}\", {fb})"))
                .collect::<Vec<_>>()
                .join(", ");
            let where_clause = scrub_cols
                .iter()
                .map(|(c, _)| format!("\"{c}\" IS NULL"))
                .collect::<Vec<_>>()
                .join(" OR ");
            let batch_sql = sqlx::AssertSqlSafe(format!(
                "UPDATE \"{table}\" SET {set_clause} WHERE {where_clause}"
            ));
            if sqlx::query(batch_sql).execute(&self.pool).await.is_err() {
                // Fallback to per-column scrubbing if a UNIQUE constraint rejected one column.
                for (col, fb) in scrub_cols {
                    let single_sql = sqlx::AssertSqlSafe(format!(
                        "UPDATE \"{table}\" SET \"{col}\" = {fb} WHERE \"{col}\" IS NULL"
                    ));
                    let _ = sqlx::query(single_sql).execute(&self.pool).await;
                }
            }
        }

        // 5. Normalize legacy Go & pure-Go modernc space-formatted timestamps
        // (e.g. "2026-01-01 12:00:00 +0800 CST" or "2026-12-25 23:59:59+08:00") to UTC RFC3339
        // across all time-compared columns inside per-table transactions.
        const TIMESTAMP_COLS: &[(&str, &str, &str)] = &[
            ("pending_deletions", "id", "purge_after"),
            ("emby_invites", "code", "expires_at"),
            ("emby_user_accounts", "emby_user_id", "expires_at"),
            ("playback_stat_dedupes", "dedupe_key", "expires_at"),
            ("download_episode_claims", "id", "expires_at"),
            ("points_coupons", "id", "expires_at"),
            ("points_redeem_orders", "id", "expires_at"),
            ("payment_orders", "order_id", "expires_at"),
            ("payment_orders", "order_id", "paid_at"),
            ("payment_orders", "order_id", "granted_at"),
            ("ip_location_cache", "ip", "expires_at"),
            ("subscription_wanted_items", "id", "next_search_at"),
            ("resource_candidates", "id", "expires_at"),
            ("resource_candidates", "id", "last_seen_at"),
            ("resource_candidates", "id", "created_at"),
            ("subscription_share_list_cache", "share_code", "expires_at"),
            ("subscription_share_skips", "id", "expires_at"),
            ("segment_backfill_queue", "item_id", "next_retry_at"),
            ("segment_source_circuit_state", "source", "open_until"),
            ("log_anomaly_throttle", "id", "cooldown_until"),
            ("emby_playback_sessions", "id", "started_at"),
            ("emby_playback_sessions", "id", "ended_at"),
            ("system_logs", "id", "created_at"),
            ("api_request_logs", "id", "created_at"),
            ("transfer_logs", "id", "created_at"),
            ("upload_records", "id", "created_at"),
            ("strm_task_records", "id", "created_at"),
            ("strm_life_event_processed", "id", "processed_at"),
            ("path_pickcode", "id", "updated_at"),
            ("emby_path_cache", "id", "updated_at"),
            ("subscription_activities", "id", "created_at"),
            ("hexpool_transfer_logs", "id", "created_at"),
            ("emby_risk_events", "id", "created_at"),
            ("emby_shadow_episodes", "id", "seen_at"),
            ("emby_shadow_episodes", "id", "emby_date_created"),
            ("movie_search_schedules", "id", "next_search_at"),
            ("subscription_schedule_obligations", "id", "air_at"),
        ];
        for (table, pk_col, ts_col) in TIMESTAMP_COLS {
            let probe_sql = sqlx::AssertSqlSafe(format!(
                "SELECT 1 FROM {table} WHERE {ts_col} IS NOT NULL AND {ts_col} LIKE '% %' LIMIT 1"
            ));
            let has_space: Option<(i64,)> = sqlx::query_as(probe_sql)
                .fetch_optional(&self.pool)
                .await
                .ok()
                .flatten();
            if has_space.is_none() {
                continue;
            }
            let select_sql = sqlx::AssertSqlSafe(format!(
                "SELECT CAST({pk_col} AS TEXT), {ts_col} FROM {table} WHERE {ts_col} IS NOT NULL AND {ts_col} LIKE '% %'"
            ));
            let rows: Vec<(String, String)> = sqlx::query_as(select_sql)
                .fetch_all(&self.pool)
                .await
                .unwrap_or_default();
            if rows.is_empty() {
                continue;
            }
            if let Ok(mut tx) = self.store.begin_immediate().await {
                for (pk_val, raw_ts) in rows {
                    if let Some(dt) = parse_compat_timestamp(&raw_ts) {
                        let norm = dt.to_rfc3339();
                        let update_sql = sqlx::AssertSqlSafe(format!(
                            "UPDATE {table} SET {ts_col} = ? WHERE CAST({pk_col} AS TEXT) = ?"
                        ));
                        let _ = sqlx::query(update_sql)
                            .bind(&norm)
                            .bind(&pk_val)
                            .execute(&mut *tx)
                            .await;
                    }
                }
                let _ = tx.commit().await;
            }
        }

        Ok(())
    }

    /// Idempotently backfill `resource_candidates.compact_search_text` for legacy rows on startup.
    async fn backfill_candidate_compact_search_text(&self) -> Result<()> {
        let probe: Option<(i64,)> = sqlx::query_as(
            "SELECT 1 FROM resource_candidates WHERE compact_search_text = '' AND (TRIM(title) <> '' OR TRIM(subtitle) <> '') LIMIT 1",
        )
        .fetch_optional(&self.pool)
        .await
        .ok()
        .flatten();
        if probe.is_none() {
            return Ok(());
        }
        const COMPACT_TITLE: &str = "REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(LOWER(TRIM(title)), '.', ''), '_', ''), '-', ''), ':', ''), '：', ''), '/', ''), ' ', ''), CHAR(9), '')";
        const COMPACT_SUB: &str = "REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(LOWER(TRIM(subtitle)), '.', ''), '_', ''), '-', ''), ':', ''), '：', ''), '/', ''), ' ', ''), CHAR(9), '')";
        let sql = sqlx::AssertSqlSafe(format!(
            r#"UPDATE resource_candidates
               SET compact_search_text = CASE
                 WHEN {COMPACT_TITLE} <> '' AND {COMPACT_SUB} <> '' THEN {COMPACT_TITLE} || CHAR(10) || {COMPACT_SUB}
                 WHEN {COMPACT_TITLE} <> '' THEN {COMPACT_TITLE}
                 ELSE {COMPACT_SUB}
               END
               WHERE compact_search_text = ''
                 AND ({COMPACT_TITLE} <> '' OR {COMPACT_SUB} <> '')"#
        ));
        sqlx::query(sql)
            .execute(&self.pool)
            .await
            .map_err(|e| HexError::Other(format!("backfill compact_search_text failed: {e}")))?;
        Ok(())
    }

    /// Idempotently backfill `playback_daily_stats` from historical `emby_playback_sessions`
    /// and `system_logs` when `playback_daily_stats` is currently empty.
    async fn backfill_playback_daily_stats(&self) -> Result<()> {
        let probe: Option<(i64,)> =
            sqlx::query_as("SELECT 1 FROM playback_daily_stats LIMIT 1")
                .fetch_optional(&self.pool)
                .await
                .ok()
                .flatten();
        if probe.is_some() {
            return Ok(());
        }

        let mut session_counts: HashMap<String, i64> = HashMap::new();
        let sess_rows: Vec<(String,)> =
            sqlx::query_as("SELECT started_at FROM emby_playback_sessions WHERE started_at <> ''")
                .fetch_all(&self.pool)
                .await
                .unwrap_or_default();
        for (raw_ts,) in sess_rows {
            if let Some(dt) = parse_compat_timestamp(&raw_ts) {
                let d = dt.with_timezone(&Local).format("%Y-%m-%d").to_string();
                *session_counts.entry(d).or_insert(0) += 1;
            }
        }

        let mut log_counts: HashMap<String, i64> = HashMap::new();
        let log_rows: Vec<(String,)> = sqlx::query_as(
            r#"SELECT created_at FROM system_logs
               WHERE category = 'playback'
                 AND (message LIKE '播放 (开始)%' OR metadata LIKE '%"action":"playback.start"%')"#,
        )
        .fetch_all(&self.pool)
        .await
        .unwrap_or_default();
        for (raw_ts,) in log_rows {
            if let Some(dt) = parse_compat_timestamp(&raw_ts) {
                let d = dt.with_timezone(&Local).format("%Y-%m-%d").to_string();
                *log_counts.entry(d).or_insert(0) += 1;
            }
        }

        let mut merged = session_counts;
        for (d, c) in log_counts {
            let entry = merged.entry(d).or_insert(0);
            if c > *entry {
                *entry = c;
            }
        }
        if merged.is_empty() {
            return Ok(());
        }

        let now = Utc::now().to_rfc3339();
        let mut pairs: Vec<(String, i64)> = merged.into_iter().filter(|(_, c)| *c > 0).collect();
        pairs.sort_by(|a, b| a.0.cmp(&b.0));

        let mut tx = self.store.begin_immediate().await?;
        for (date, count) in pairs {
            sqlx::query(
                "INSERT OR IGNORE INTO playback_daily_stats (date, count, updated_at) VALUES (?, ?, ?)",
            )
            .bind(&date)
            .bind(count)
            .bind(&now)
            .execute(&mut *tx)
            .await
            .map_err(|e| HexError::Other(format!("backfill playback_daily_stats failed: {e}")))?;
        }
        tx.commit()
            .await
            .map_err(|e| HexError::Other(format!("commit playback_daily_stats backfill failed: {e}")))?;
        Ok(())
    }

    pub fn pool(&self) -> &SqlitePool {
        &self.pool
    }

    pub fn store(&self) -> Store {
        self.store.clone()
    }

    pub fn spawn_log_batcher(&self) -> LogBatcher {
        LogBatcher::spawn(self.store.clone())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicUsize, Ordering};

    #[tokio::test]
    async fn full_schema_migrates_and_crud_works() {
        let db = Database::open_in_memory().await.expect("open in-memory db");
        let store = db.store();

        // 1. Binding generation & PathPickCode batch upsert
        let gen1 = store
            .bump_binding_generation("115:primary", "uid-123", "/Media", "initial bind")
            .await
            .unwrap();
        assert_eq!(gen1, 1);
        store
            .upsert_path_pickcodes_batch(
                &[
                    ("/Media/Movies/Test.mkv".into(), "pc_abc123".into()),
                    ("/Media/TV/S01E01.mkv".into(), "pc_def456".into()),
                ],
                gen1,
            )
            .await
            .unwrap();
        assert_eq!(
            store
                .get_pickcode_by_path("/Media/Movies/Test.mkv", gen1)
                .await
                .unwrap(),
            Some("pc_abc123".into())
        );
        assert_eq!(
            store.get_path_by_pickcode("pc_def456").await.unwrap(),
            Some("/Media/TV/S01E01.mkv".into())
        );

        // Legacy binding_generation=0 row and `files` table fallback both work
        sqlx::query("INSERT INTO path_pickcode (path, pick_code, binding_generation) VALUES ('/Legacy/a.mkv', 'pc_legacy', 0)")
            .execute(store.pool())
            .await
            .unwrap();
        assert_eq!(
            store.get_pickcode_by_path("/Legacy/a.mkv", 5).await.unwrap(),
            Some("pc_legacy".into())
        );
        store
            .upsert_file(&FileRow {
                fid: "fid_99".into(),
                path: "/FilesTable/b.mkv".into(),
                pick_code: "pc_from_files".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(
            store
                .get_pickcode_by_path("/FilesTable/b.mkv", 5)
                .await
                .unwrap(),
            Some("pc_from_files".into())
        );

        // 2. Life-event idempotent dedupe + reset clears baselines too
        assert!(store
            .mark_life_event_processed("115:primary", "ev-1", "upload", "fid-1", "a.mkv")
            .await
            .unwrap());
        assert!(!store
            .mark_life_event_processed("115:primary", "ev-1", "upload", "fid-1", "a.mkv")
            .await
            .unwrap());
        store
            .save_strm_baseline(&StrmIncrementalBaselineRow {
                task_key: "task-1".into(),
                account_key: "115:primary".into(),
                root_path: "/Media".into(),
                output_dir: "/strm".into(),
                binding_generation: 1,
                cursor: "cur-1".into(),
                root_cid: "0".into(),
                last_full_sync_at: Utc::now().to_rfc3339(),
                snapshot_gzip: None,
                updated_at: String::new(),
            })
            .await
            .unwrap();
        store.reset_life_event_state("115:primary").await.unwrap();
        assert!(store.get_strm_baseline("task-1").await.unwrap().is_none());

        // 3. Atomic episode claim lock (single + batch all_or_nothing + bind_attempt + release)
        assert!(store
            .try_claim_episode("tmdb:1399:s1", 1, 1, "t1", "pt", "sub", None)
            .await
            .unwrap());
        assert!(!store
            .try_claim_episode("tmdb:1399:s1", 1, 1, "t2", "tg", "sub", None)
            .await
            .unwrap());
        let (acq, conflicts) = store
            .acquire_episode_claims_batch(
                &[
                    DownloadEpisodeClaimInput {
                        scope_key: "tmdb:1399:s1".into(),
                        episode: 1,
                        subscription_id: 1,
                        source_type: "pt".into(),
                        ..Default::default()
                    },
                    DownloadEpisodeClaimInput {
                        scope_key: "tmdb:1399:s1".into(),
                        episode: 2,
                        subscription_id: 1,
                        source_type: "pt".into(),
                        ..Default::default()
                    },
                ],
                true,
            )
            .await
            .unwrap();
        assert!(acq.is_empty());
        assert_eq!(conflicts.len(), 1);
        // Episode 2 must have rolled back cleanly!
        store.release_episode_claim("tmdb:1399:s1", 1).await.unwrap();
        let (acq2, conflicts2) = store
            .acquire_episode_claims_batch(
                &[
                    DownloadEpisodeClaimInput {
                        scope_key: "tmdb:1399:s1".into(),
                        episode: 1,
                        subscription_id: 1,
                        source_type: "pt".into(),
                        ..Default::default()
                    },
                    DownloadEpisodeClaimInput {
                        scope_key: "tmdb:1399:s1".into(),
                        episode: 2,
                        subscription_id: 1,
                        source_type: "pt".into(),
                        ..Default::default()
                    },
                ],
                true,
            )
            .await
            .unwrap();
        assert_eq!(acq2.len(), 2);
        assert!(conflicts2.is_empty());
        let claim_ids: Vec<i64> = acq2.iter().map(|c| c.id).collect();
        store
            .bind_episode_claims_attempt(&claim_ids, 42, "task-42")
            .await
            .unwrap();
        assert_eq!(
            store.release_episode_claims_by_attempt(42).await.unwrap(),
            2
        );

        // 4. HexPool batch upsert preserves user_disabled & updates all metadata cols
        let row = HexPoolPublishedFileRow {
            id: 0,
            driver_name: "115-main".into(),
            sha1: "aabbcc".into(),
            file_size: 1024,
            file_name: "movie.mkv".into(),
            file_path: "/Movies/movie.mkv".into(),
            pick_code: "pc1".into(),
            media_type: "movie".into(),
            tmdb_id: 550,
            tmdb_title: "Fight Club".into(),
            tmdb_year: 1999,
            season: 0,
            episode: 0,
            quality: "1080p".into(),
            source: "BluRay".into(),
            video_codec: "x265".into(),
            publish_origin: "strm".into(),
            enabled: true,
            user_disabled: false,
            updated_at: String::new(),
        };
        store
            .upsert_hexpool_published_batch(std::slice::from_ref(&row))
            .await
            .unwrap();
        let found = store
            .find_hexpool_published_by_sha1("AABBCC")
            .await
            .unwrap()
            .unwrap();
        assert_eq!(found.quality, "1080p");
        store.toggle_hexpool_published(found.id, false).await.unwrap();
        let mut updated = row;
        updated.quality = "2160p".into();
        updated.video_codec = "HEVC".into();
        store.upsert_hexpool_published_batch(&[updated]).await.unwrap();
        // user_disabled=1 must stay disabled while metadata is refreshed
        assert!(store
            .find_hexpool_published_by_sha1("AABBCC")
            .await
            .unwrap()
            .is_none());
        let (disabled_rows, total) = store
            .query_hexpool_published(Some("Fight"), Some("disabled"), 1, 20)
            .await
            .unwrap();
        assert_eq!(total, 1);
        assert_eq!(disabled_rows[0].quality, "2160p");
        assert_eq!(disabled_rows[0].video_codec, "HEVC");
    }

    #[tokio::test]
    async fn migrates_real_legacy_go_gorm_db_with_nulls_missing_cols_and_modernc_timestamps() {
        let dir = tempfile::tempdir().expect("tempdir");
        let db_path = dir.path().join("legacy_go_hexgate.db");
        let dsn = format!("sqlite://{}", db_path.display());

        // Create a realistic legacy Go GORM SQLite DB where almost every column has `notnull = 0`
        // (no NOT NULL constraints), contains NULL values in business columns, misses late-added
        // columns, uses GORM `im_db_id`/`ed2_k` names, and stores pure-Go modernc `+0800 CST` timestamps.
        {
            let opts = SqliteConnectOptions::from_str(&dsn)
                .unwrap()
                .create_if_missing(true);
            let pool = SqlitePoolOptions::new()
                .max_connections(1)
                .connect_with(opts)
                .await
                .unwrap();

            sqlx::query(
                r#"CREATE TABLE path_pickcode (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    path TEXT UNIQUE,
                    pick_code TEXT,
                    updated_at TEXT
                )"#,
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                r#"CREATE TABLE media_items (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    kind TEXT,
                    tmdb_id INTEGER,
                    im_db_id TEXT,
                    douban_id TEXT,
                    title TEXT,
                    original_title TEXT,
                    year INTEGER,
                    status TEXT,
                    release_date TEXT,
                    poster_path TEXT,
                    backdrop_path TEXT,
                    created_at TEXT,
                    updated_at TEXT,
                    UNIQUE(kind, tmdb_id)
                )"#,
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                r#"CREATE TABLE resource_candidates (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    fingerprint TEXT UNIQUE,
                    title TEXT,
                    subtitle TEXT,
                    im_db_id TEXT,
                    ed2_k TEXT,
                    created_at TEXT,
                    updated_at TEXT
                )"#,
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                r#"CREATE TABLE emby_user_accounts (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    emby_user_id TEXT UNIQUE,
                    emby_user_name TEXT,
                    expires_at TEXT,
                    created_at TEXT,
                    updated_at TEXT
                )"#,
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                r#"CREATE TABLE hexpool_published_files (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    driver_name TEXT,
                    sha1 TEXT,
                    file_size INTEGER,
                    file_name TEXT,
                    file_path TEXT,
                    pick_code TEXT,
                    enabled INTEGER,
                    created_at TEXT,
                    updated_at TEXT,
                    UNIQUE(driver_name, sha1)
                )"#,
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                r#"CREATE TABLE emby_playback_sessions (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    session_id TEXT,
                    emby_user_id TEXT,
                    item_id TEXT,
                    media TEXT,
                    started_at TEXT,
                    ended_at TEXT,
                    created_at TEXT,
                    updated_at TEXT
                )"#,
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                r#"CREATE TABLE pending_deletions (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    source TEXT,
                    driver_name TEXT,
                    remote_file_id TEXT,
                    remote_path TEXT,
                    local_path TEXT,
                    size_bytes INTEGER,
                    reason TEXT,
                    status TEXT,
                    purge_after TEXT,
                    error_message TEXT,
                    created_at TEXT,
                    updated_at TEXT
                )"#,
            )
            .execute(&pool)
            .await
            .unwrap();

            // Insert Go rows with NULLs everywhere + pure-Go modernc `+0800 CST` timestamps.
            sqlx::query(
                "INSERT INTO media_items (kind, tmdb_id, im_db_id, title, original_title, year, poster_path) VALUES ('movie', 603, 'tt0133093', 'The Matrix', NULL, NULL, NULL)",
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                "INSERT INTO resource_candidates (fingerprint, title, subtitle, im_db_id, ed2_k, created_at) VALUES ('fp-legacy-1', 'The.Matrix.1999.2160p', '黑客帝国', 'tt0133093', 'ed2k://|file|a|1|2|/', '2026-01-01 12:00:00 +0800 CST')",
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                "INSERT INTO emby_user_accounts (emby_user_id, emby_user_name, expires_at, created_at, updated_at) VALUES ('u-legacy', NULL, NULL, NULL, NULL)",
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                "INSERT INTO hexpool_published_files (driver_name, sha1, file_size, file_name, file_path, pick_code, enabled) VALUES ('115', 'DEADBEEF', NULL, NULL, '/m.mkv', NULL, 1)",
            )
            .execute(&pool)
            .await
            .unwrap();

            sqlx::query(
                "INSERT INTO emby_playback_sessions (session_id, emby_user_id, item_id, media, started_at, ended_at) VALUES ('sess-legacy', 'u-legacy', 'item-1', NULL, '2026-01-01 12:00:00 +0800 CST', NULL)",
            )
            .execute(&pool)
            .await
            .unwrap();

            let future_modernc = (Utc::now() + chrono::Duration::hours(24))
                .format("%Y-%m-%d %H:%M:%S +0000 UTC")
                .to_string();
            sqlx::query(
                "INSERT INTO pending_deletions (source, driver_name, remote_path, local_path, size_bytes, status, purge_after, error_message) VALUES ('test', '115', '/a.mkv', NULL, NULL, 'pending', ?, NULL)",
            )
            .bind(&future_modernc)
            .execute(&pool)
            .await
            .unwrap();

            pool.close().await;
        }

        // Now connect via Database::connect — must migrate cleanly with ZERO errors!
        let db = Database::connect(&db_path)
            .await
            .expect("Database::connect must migrate legacy Go GORM db cleanly");
        let store = db.store();

        // Verify PRAGMA settings
        let (fk,): (i64,) = sqlx::query_as("PRAGMA foreign_keys")
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!(fk, 0, "foreign_keys must be OFF for legacy Go compatibility");

        // Verify schema_migrations exists and is seeded
        let migs: Vec<SchemaMigrationRow> = sqlx::query_as("SELECT * FROM schema_migrations")
            .fetch_all(db.pool())
            .await
            .unwrap();
        assert!(!migs.is_empty());

        // Verify GORM columns renamed & late columns added
        let media: MediaItemRow = sqlx::query_as("SELECT * FROM media_items WHERE tmdb_id = 603")
            .fetch_one(db.pool())
            .await
            .expect("query_as MediaItemRow must succeed without UnexpectedNullError");
        assert_eq!(media.imdb_id, "tt0133093");
        assert_eq!(media.original_title, "");
        assert_eq!(media.year, 0);

        // Verify resource_candidates compact_search_text startup backfill & modernc timestamp normalization
        let cand: ResourceCandidateRow =
            sqlx::query_as("SELECT * FROM resource_candidates WHERE fingerprint = 'fp-legacy-1'")
                .fetch_one(db.pool())
                .await
                .expect("query_as ResourceCandidateRow must succeed without UnexpectedNullError");
        assert_eq!(cand.imdb_id, "tt0133093");
        assert!(cand.compact_search_text.contains("thematrix19992160p"));
        assert!(cand.compact_search_text.contains("黑客帝国"));
        assert_eq!(cand.created_at, "2026-01-01T04:00:00+00:00");

        // Verify nullable whitelist preserved NULL in expires_at / ended_at while scrubbing non-null columns
        let user: EmbyUserAccountRow =
            sqlx::query_as("SELECT * FROM emby_user_accounts WHERE emby_user_id = 'u-legacy'")
                .fetch_one(db.pool())
                .await
                .expect("query_as EmbyUserAccountRow must succeed without UnexpectedNullError");
        assert!(user.expires_at.is_none(), "nullable expires_at must remain NULL");
        assert_eq!(user.emby_user_name, "");
        assert_eq!(user.granules, 0);
        assert!(!user.created_at.is_empty());

        let pub_row: HexPoolPublishedFileRow =
            sqlx::query_as("SELECT * FROM hexpool_published_files WHERE sha1 = 'DEADBEEF'")
                .fetch_one(db.pool())
                .await
                .expect("query_as HexPoolPublishedFileRow must succeed");
        assert_eq!(pub_row.file_size, 0);
        assert!(!pub_row.user_disabled);
        assert_eq!(pub_row.publish_origin, "strm");

        let sess: EmbyPlaybackSessionRow =
            sqlx::query_as("SELECT * FROM emby_playback_sessions WHERE session_id = 'sess-legacy'")
                .fetch_one(db.pool())
                .await
                .expect("query_as EmbyPlaybackSessionRow must succeed");
        assert!(sess.ended_at.is_none(), "nullable ended_at must remain NULL");
        assert_eq!(sess.started_at, "2026-01-01T04:00:00+00:00");
        assert_eq!(sess.media, "");

        // Verify playback_daily_stats was backfilled from historical emby_playback_sessions
        let stats = store
            .list_playback_daily_stats_range("2025-12-31", "2026-01-02")
            .await
            .unwrap();
        assert_eq!(stats.len(), 1);
        assert_eq!(stats[0].count, 1);

        // Verify future pending deletion is not prematurely due and NULL fields scrubbed
        let pds = store.list_pending_deletions(10).await.unwrap();
        assert_eq!(pds.len(), 1);
        assert_eq!(pds[0].local_path, "");
        assert_eq!(pds[0].size_bytes, 0);
        assert!(store.list_due_pending_deletions(10).await.unwrap().is_empty());

        // Verify pure-Go modernc timestamp parsing variants
        assert_eq!(
            parse_compat_timestamp("2026-01-01 12:00:00 +0800 CST")
                .unwrap()
                .to_rfc3339(),
            "2026-01-01T04:00:00+00:00"
        );
        assert_eq!(
            parse_compat_timestamp("2026-01-01 12:00:00.123456 +0800 CST m=+0.042")
                .unwrap()
                .to_rfc3339(),
            "2026-01-01T04:00:00.123456+00:00"
        );
        assert_eq!(
            parse_compat_timestamp("2026-12-25 23:59:59+08:00")
                .unwrap()
                .to_rfc3339(),
            "2026-12-25T15:59:59+00:00"
        );
    }

    #[tokio::test]
    async fn log_batcher_preserves_timestamps_dedupes_hooks_and_queries() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let hook_hits = Arc::new(AtomicUsize::new(0));
        let hook_hits_clone = Arc::clone(&hook_hits);
        let hook: SystemLogHook = Arc::new(move |_entry, _ts| {
            let counter = Arc::clone(&hook_hits_clone);
            Box::pin(async move {
                counter.fetch_add(1, Ordering::SeqCst);
            })
        });
        let batcher = LogBatcher::spawn_with_hook(store.clone(), Some(hook));

        let t1 = "2026-12-20T10:00:00+00:00".to_string();
        let t2 = "2026-12-20T10:05:00+00:00".to_string();
        let t3 = "2026-12-20T10:10:00+00:00".to_string();

        batcher.push_system_log_at(
            SystemLogEntry {
                level: "warning".into(),
                category: "STRM".into(),
                message: "strm warning alpha".into(),
                metadata: String::new(),
            },
            t1.clone(),
        );
        // Immediate duplicate without metadata must be deduplicated within 2s!
        batcher.push_system_log_at(
            SystemLogEntry {
                level: "warn".into(),
                category: "strm".into(),
                message: "strm warning alpha".into(),
                metadata: String::new(),
            },
            t2.clone(),
        );
        // Playback route entry must be hidden from default queries & categories
        batcher.push_system_log_at(
            SystemLogEntry {
                level: "info".into(),
                category: "playback_route".into(),
                message: "hidden route noise".into(),
                metadata: String::new(),
            },
            t2.clone(),
        );
        // Error entry with distinct timestamp
        batcher.push_system_log_at(
            SystemLogEntry {
                level: "error".into(),
                category: "Organizer".into(),
                message: "tmdb lookup failed".into(),
                metadata: r#"{"tmdb_id":550}"#.into(),
            },
            t3.clone(),
        );

        // Querying automatically flushes the attached LogBatcher!
        let page = store
            .query_system_logs(SystemLogQuery::default())
            .await
            .unwrap();
        assert_eq!(page.total, 2, "duplicate and playback_route must be excluded");
        assert_eq!(page.entries.len(), 2);
        // Ordered DESC by created_at: t3 first, then t1 (original timestamps preserved!)
        assert_eq!(page.entries[0].time, t3);
        assert_eq!(page.entries[0].level, "error");
        assert_eq!(page.entries[1].time, t1);
        assert_eq!(page.entries[1].level, "warn");
        let lc = page.level_counts.unwrap();
        assert_eq!(lc.get("warn").copied().unwrap_or(0), 1);
        assert_eq!(lc.get("error").copied().unwrap_or(0), 1);

        // Explicit category=playback_route reveals hidden route logs
        let route_page = store
            .query_system_logs(SystemLogQuery {
                category: Some("playback_route".into()),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(route_page.total, 1);

        // list_log_categories excludes playback_route and lowercases
        let cats = store.list_log_categories().await.unwrap();
        assert_eq!(cats, vec!["organizer".to_string(), "strm".to_string()]);

        // export_system_logs respects filters & limit
        let exported = store
            .export_system_logs(&SystemLogQuery {
                level: Some("error".into()),
                limit: Some(10),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(exported.len(), 1);
        assert_eq!(exported[0].message, "tmdb lookup failed");

        // Give spawned async hook task a moment to finish
        tokio::time::sleep(Duration::from_millis(30)).await;
        assert_eq!(hook_hits.load(Ordering::SeqCst), 3);
    }

    #[tokio::test]
    async fn run_cleanup_prunes_all_14_historical_tables_and_keeps_recent() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let old_100d = (Utc::now() - chrono::Duration::days(100)).to_rfc3339();
        let old_35d = (Utc::now() - chrono::Duration::days(35)).to_rfc3339();
        let old_15d = (Utc::now() - chrono::Duration::days(15)).to_rfc3339();
        let old_10d = (Utc::now() - chrono::Duration::days(10)).to_rfc3339();
        let recent = Utc::now().to_rfc3339();

        // Seed 1 expired + 1 recent row in each of the 14 cleaned tables
        sqlx::query("INSERT INTO system_logs (level, category, message, created_at) VALUES ('info','sys','old',?),('info','sys','new',?)")
            .bind(&old_35d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO api_request_logs (event_type, created_at) VALUES ('old',?),('new',?)")
            .bind(&old_35d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO transfer_logs (path, created_at) VALUES ('/old',?),('/new',?)")
            .bind(&old_100d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO upload_records (task_name, created_at) VALUES ('old',?),('new',?)")
            .bind(&old_100d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO strm_task_records (task_name, created_at) VALUES ('old',?),('new',?)")
            .bind(&old_100d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO strm_life_event_processed (account_key, event_id, processed_at) VALUES ('a','e1',?),('a','e2',?)")
            .bind(&old_15d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO ip_location_cache (ip, expires_at) VALUES ('1.1.1.1',?),('2.2.2.2',?)")
            .bind(&old_10d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO path_pickcode (path, pick_code, updated_at) VALUES ('/old','p1',?),('/new','p2',?)")
            .bind(&old_35d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO emby_path_cache (item_id, path_115, updated_at) VALUES ('i1','/old',?),('i2','/new',?)")
            .bind(&old_35d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO resource_candidates (fingerprint, title, created_at) VALUES ('fp1','old',?),('fp2','new',?)")
            .bind(&old_35d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO subscription_activities (subscription_id, event_type, summary, created_at) VALUES (1,'a','old',?),(1,'a','new',?)")
            .bind(&old_100d).bind(&recent).execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO hexpool_transfer_logs (direction, created_at) VALUES ('assist',?),('assist',?)")
            .bind(&old_100d).bind(&recent).execute(store.pool()).await.unwrap();
        // Active playback session (ended_at IS NULL) must NOT be deleted even if old!
        sqlx::query("INSERT INTO emby_playback_sessions (session_id, started_at, ended_at) VALUES ('s-old',?,?),('s-active',?,NULL),('s-new',?,?)")
            .bind(&old_100d).bind(&old_100d).bind(&old_100d).bind(&recent).bind(&recent)
            .execute(store.pool()).await.unwrap();
        sqlx::query("INSERT INTO emby_risk_events (rule_type, created_at) VALUES ('ip',?),('ip',?)")
            .bind(&old_100d).bind(&recent).execute(store.pool()).await.unwrap();

        let report = store.run_cleanup().await.unwrap();
        assert_eq!(report.system_logs, 1);
        assert_eq!(report.api_request_logs, 1);
        assert_eq!(report.transfer_logs, 1);
        assert_eq!(report.upload_records, 1);
        assert_eq!(report.strm_task_records, 1);
        assert_eq!(report.strm_life_event_processed, 1);
        assert_eq!(report.ip_location_cache, 1);
        assert_eq!(report.path_pickcode, 1);
        assert_eq!(report.emby_path_cache, 1);
        assert_eq!(report.resource_candidates, 1);
        assert_eq!(report.subscription_activities, 1);
        assert_eq!(report.hexpool_transfer_logs, 1);
        assert_eq!(report.emby_playback_sessions, 1);
        assert_eq!(report.emby_risk_events, 1);
        assert_eq!(report.total_deleted, 14);

        let (sessions, total) = store
            .query_playback_sessions(&EmbyPlaybackSessionQuery::default())
            .await
            .unwrap();
        assert_eq!(total, 2, "active + recent playback sessions must remain");
        assert!(sessions.iter().any(|s| s.session_id == "s-active"));
    }

    #[tokio::test]
    async fn emby_playback_sessions_updates_in_place_and_5dim_stats_dedupe() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();

        let mut sess = EmbyPlaybackSessionRow {
            session_id: "sess-1".into(),
            emby_user_id: "u1".into(),
            emby_user_name: "Alice".into(),
            item_id: "item-100".into(),
            media: "Inception".into(),
            ip: "10.0.0.1".into(),
            client: "Infuse".into(),
            last_progress_percent: 10.0,
            ..Default::default()
        };
        let id1 = store.start_or_update_playback_session(&sess).await.unwrap();
        sess.last_progress_percent = 45.5;
        let id2 = store.start_or_update_playback_session(&sess).await.unwrap();
        assert_eq!(id1, id2, "polling active session must UPDATE instead of duplicate INSERT");

        let (rows, total) = store
            .query_playback_sessions(&EmbyPlaybackSessionQuery {
                user: Some("Alice".into()),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(total, 1);
        assert!((rows[0].last_progress_percent - 45.5).abs() < 0.01);

        let ended = store
            .end_playback_session("sess-1", None, 1200, 99.0)
            .await
            .unwrap();
        assert_eq!(ended, 1);
        assert!(store
            .get_active_playback_session("sess-1")
            .await
            .unwrap()
            .is_none());

        // 5-dimension playback stat dedupe across monitor & 302 sources
        let now = Utc::now().to_rfc3339();
        let counted1 = store
            .record_playback_stat(&PlaybackStatEvent {
                at: Some(now.clone()),
                source: "emby_monitor".into(),
                session_id: "sess-1".into(),
                user_id: "u1".into(),
                item_id: "item-100".into(),
                media_key: "/Movies/Inception.mkv".into(),
                client_ip: "::ffff:10.0.0.1".into(),
                ttl_seconds: Some(900),
            })
            .await
            .unwrap();
        assert!(counted1);
        // Same IP + media from 302 redirect (no session_id/user_id) must be deduplicated!
        let counted2 = store
            .record_playback_stat(&PlaybackStatEvent {
                at: Some(now),
                source: "redir302".into(),
                session_id: String::new(),
                user_id: String::new(),
                item_id: String::new(),
                media_key: "路径=/Movies/Inception.mkv".into(),
                client_ip: "10.0.0.1".into(),
                ttl_seconds: Some(900),
            })
            .await
            .unwrap();
        assert!(!counted2, "cross-source ipmedia dedupe must prevent double counting");
    }

    #[tokio::test]
    async fn rule_sets_single_default_and_smart_memory_optimistic_lock_and_pt_adapter_semantics() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();

        // Single default rule set enforcement in one transaction
        let r1 = SubscriptionRuleSetRow {
            id: 0,
            name: "Default A".into(),
            is_default: true,
            priority: 10,
            match_rules_json: "{}".into(),
            spec_json: "{}".into(),
            upgrade_enabled: false,
            upgrade_ladder_json: "[]".into(),
            cutoff_json: "{}".into(),
            created_at: String::new(),
            updated_at: String::new(),
        };
        let id1 = store.save_subscription_rule_set(&r1).await.unwrap();
        let r2 = SubscriptionRuleSetRow {
            name: "Default B".into(),
            is_default: true,
            ..r1.clone()
        };
        let id2 = store.save_subscription_rule_set(&r2).await.unwrap();
        let all = store.list_subscription_rule_sets().await.unwrap();
        let defaults: Vec<i64> = all.iter().filter(|r| r.is_default).map(|r| r.id).collect();
        assert_eq!(defaults, vec![id2]);
        assert_ne!(id1, id2);

        // Smart subscription memory optimistic locking
        let mem = store.get_smart_memory().await.unwrap();
        assert_eq!(mem.revision, 1);
        let mem2 = store
            .update_smart_memory_optimistic(1, r#"["zh","en","ja"]"#, "{}", "{}")
            .await
            .unwrap();
        assert_eq!(mem2.revision, 2);
        let err = store
            .update_smart_memory_optimistic(1, r#"["en"]"#, "{}", "{}")
            .await
            .unwrap_err();
        assert!(is_smart_memory_conflict(&err));

        // Custom PT adapter: lowercase ID, preserve settings_json, force enabled=0, rollback swaps
        store
            .upsert_custom_pt_adapter(&CustomPtAdapterRow {
                id: "MySite".into(),
                name: "MySite".into(),
                version: "1.0.0".into(),
                description: "v1".into(),
                enabled: true, // must be forced false on import!
                package_json: r#"{"v":1}"#.into(),
                previous_package_json: String::new(),
                previous_version: String::new(),
                settings_json: r#"{"cookie":"secret-1"}"#.into(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        let a1 = store.get_custom_pt_adapter("mysite").await.unwrap().unwrap();
        assert_eq!(a1.id, "mysite");
        assert!(!a1.enabled);
        store.set_custom_pt_adapter_enabled("MYSITE", true).await.unwrap();
        store
            .upsert_custom_pt_adapter(&CustomPtAdapterRow {
                id: "MYSITE".into(),
                name: "MySite".into(),
                version: "2.0.0".into(),
                description: "v2".into(),
                enabled: true,
                package_json: r#"{"v":2}"#.into(),
                previous_package_json: String::new(),
                previous_version: String::new(),
                settings_json: "{}".into(), // must NOT overwrite existing settings_json!
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        let a2 = store.get_custom_pt_adapter("mysite").await.unwrap().unwrap();
        assert!(!a2.enabled);
        assert_eq!(a2.version, "2.0.0");
        assert_eq!(a2.previous_version, "1.0.0");
        assert_eq!(a2.settings_json, r#"{"cookie":"secret-1"}"#);

        store.set_custom_pt_adapter_enabled("mysite", true).await.unwrap();
        assert!(store.rollback_custom_pt_adapter("MYSITE").await.unwrap());
        let a3 = store.get_custom_pt_adapter("mysite").await.unwrap().unwrap();
        assert!(!a3.enabled, "rollback must force enabled=0");
        assert_eq!(a3.version, "1.0.0");
        assert_eq!(a3.package_json, r#"{"v":1}"#);
        assert_eq!(a3.previous_version, "2.0.0");
        assert_eq!(a3.previous_package_json, r#"{"v":2}"#);
    }

    #[tokio::test]
    async fn organizer_corrections_4col_and_new_domain_repos_work() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();

        // Organizer corrections keep distinct bad_tmdb_id rows & match Go normalized keys
        store
            .upsert_organizer_correction("Spider-Man: No Way Home", 2021, "movie", 111, 634649, "Spider-Man: No Way Home")
            .await
            .unwrap();
        store
            .upsert_organizer_correction("Spider-Man: No Way Home", 2021, "movie", 222, 634649, "Spider-Man: No Way Home")
            .await
            .unwrap();
        let corrs = store
            .find_organizer_corrections("Spider Man No Way Home", 2021, "movie")
            .await
            .unwrap();
        assert_eq!(corrs.len(), 2);

        // Organizer record meta + status IN ('success', 'succeeded') compat
        let rec_id = store
            .insert_organizer_record(&OrganizerRecordRow {
                id: 0,
                pipeline_job_id: 7,
                task_index: 0,
                task_name: "Movies".into(),
                media_type: "movie".into(),
                status: "success".into(),
                original_name: "a.mkv".into(),
                original_path: "/in/a.mkv".into(),
                current_path: "/out/a.mkv".into(),
                remote_file_id: "rf1".into(),
                pick_code: "pc1".into(),
                sha1: "aa".into(),
                file_size: 100,
                target_name: "A.mkv".into(),
                target_path: "/out/A.mkv".into(),
                tmdb_id: 550,
                tmdb_title: "Fight Club".into(),
                tmdb_year: 1999,
                season: 0,
                episode: 0,
                quality: "1080p".into(),
                source: "BluRay".into(),
                video_codec: "x264".into(),
                message: String::new(),
                manual_override: false,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        store
            .upsert_organizer_record_meta(rec_id, "low", "ambiguous match", 3)
            .await
            .unwrap();
        assert_eq!(
            store
                .list_succeeded_organizer_paths_by_pipeline(7)
                .await
                .unwrap(),
            vec!["/out/a.mkv".to_string()]
        );
        let (hydrated, total) = store
            .query_organizer_records_with_meta(&OrganizerRecordQuery {
                status: Some("succeeded".into()),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(total, 1);
        assert_eq!(hydrated[0].identity_confidence, "low");
        assert_eq!(hydrated[0].ambiguous_count, 3);

        // Upload status compat ('uploaded' + 'completed' + 'skipped')
        store
            .insert_upload_record(&UploadRecordRow {
                id: 0,
                task_name: "t1".into(),
                driver_name: "115".into(),
                binding_generation: 1,
                file_name: "a.mkv".into(),
                file_path: "/local/a.mkv".into(),
                remote_path: "/remote/a.mkv".into(),
                file_size: 999,
                sha1: "SHA1GO".into(),
                ed2k: String::new(),
                status: "uploaded".into(),
                upload_type: "rapid".into(),
                message: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        assert_eq!(
            store
                .find_completed_upload_sha1("115", "/remote/a.mkv", 999)
                .await
                .unwrap(),
            Some("SHA1GO".into())
        );

        // Emby shadow episodes + sync state
        store
            .upsert_emby_shadow_episodes_batch(&[EmbyShadowEpisodeRow {
                item_id: "emby-ep-1".into(),
                series_id: "emby-s-1".into(),
                series_name: "Breaking Bad".into(),
                tmdb_id: 1396,
                season_number: 1,
                episode_number: 1,
                path: "/TV/BB/S01E01.strm".into(),
                ..Default::default()
            }])
            .await
            .unwrap();
        assert!(store.has_emby_shadow_episode(1396, 1, 1).await.unwrap());
        assert_eq!(
            store
                .count_emby_shadow_episodes_by_tmdb(&[1396])
                .await
                .unwrap()
                .get(&1396)
                .copied(),
            Some(1)
        );
        store
            .set_emby_shadow_sync_state("full", &Utc::now().to_rfc3339())
            .await
            .unwrap();
        assert!(store
            .get_emby_shadow_sync_state("full")
            .await
            .unwrap()
            .is_some());

        // Subscription activities 24h folding + schedule obligation reschedule tracking + payment events
        let mi_id = store
            .upsert_media_item(&MediaItemRow {
                id: 0,
                kind: "tv".into(),
                tmdb_id: 1396,
                imdb_id: "tt0903747".into(),
                douban_id: String::new(),
                title: "Breaking Bad".into(),
                original_title: "Breaking Bad".into(),
                year: 2008,
                status: "Ended".into(),
                release_date: "2008-01-20".into(),
                poster_path: String::new(),
                backdrop_path: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        let sub_id = store
            .create_subscription(&SubscriptionRow {
                id: 0,
                media_item_id: mi_id,
                status: "active".into(),
                selection_mode: "smart".into(),
                rule_set_id: None,
                seasons_json: "[1]".into(),
                follow_future: true,
                target_storage_id: "115".into(),
                playback_storage_id: "115".into(),
                organizer_task_index: Some(0),
                strm_task_indexes_json: "[0]".into(),
                upgrade_enabled: false,
                source_ids_json: "[]".into(),
                downloader_id: String::new(),
                last_activity_at: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        let a1 = store
            .record_subscription_activity(&SubscriptionActivityRow {
                subscription_id: sub_id,
                event_type: "search".into(),
                dedupe_key: "sub:1:wait".into(),
                summary: "waiting for subs".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        let a2 = store
            .record_subscription_activity(&SubscriptionActivityRow {
                subscription_id: sub_id,
                event_type: "search".into(),
                dedupe_key: "sub:1:wait".into(),
                summary: "still waiting".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(a1.id, a2.id);
        assert_eq!(a2.repeat_count, 2);

        let (_, resched1) = store
            .upsert_schedule_obligation(
                &SubscriptionScheduleObligationRow {
                    subscription_id: sub_id,
                    media_item_id: mi_id,
                    season_number: 1,
                    episode_number: 1,
                    air_date: "2026-05-01".into(),
                    ..Default::default()
                },
                "initial",
            )
            .await
            .unwrap();
        assert!(!resched1);
        let (ob2, resched2) = store
            .upsert_schedule_obligation(
                &SubscriptionScheduleObligationRow {
                    subscription_id: sub_id,
                    media_item_id: mi_id,
                    season_number: 1,
                    episode_number: 1,
                    air_date: "2026-05-08".into(),
                    ..Default::default()
                },
                "network delay",
            )
            .await
            .unwrap();
        assert!(resched2);
        assert_eq!(ob2.rescheduled_count, 1);
        assert_eq!(ob2.previous_air_date, "2026-05-01");

        // Log anomaly throttle cooldown
        let d1 = store
            .evaluate_log_anomaly_throttle("fp-err-1", "strm", "boom", 600)
            .await
            .unwrap();
        assert!(d1.allow);
        let d2 = store
            .evaluate_log_anomaly_throttle("fp-err-1", "strm", "boom", 600)
            .await
            .unwrap();
        assert!(!d2.allow);
        assert_eq!(d2.suppressed_before, 1);

        // Payment events
        store
            .insert_payment_event(&PaymentEventRow {
                order_id: "ORD-1".into(),
                event_type: "created".into(),
                actor: "system".into(),
                message: "order created".into(),
                payload_json: r#"{"amount":100}"#.into(),
                ..Default::default()
            })
            .await
            .unwrap();
        let pevs = store.list_payment_events_by_order("ORD-1").await.unwrap();
        assert_eq!(pevs.len(), 1);
        assert_eq!(pevs[0].event_type, "created");

        // Remote file cache replace_children + list_children + delete_by_file_ids
        store
            .replace_remote_file_children(
                &RemoteFileDirCacheRow {
                    driver_name: "115".into(),
                    path: "/Movies".into(),
                    folder_id: "cid-1".into(),
                    ..Default::default()
                },
                &[
                    RemoteFileCacheRow {
                        id: 0,
                        driver_name: "115".into(),
                        parent_path: "/Movies".into(),
                        path: "/Movies/SubDir".into(),
                        file_id: "f1".into(),
                        parent_id: "cid-1".into(),
                        name: "SubDir".into(),
                        is_dir: true,
                        size: 0,
                        modified_at: 10,
                        pick_code: "pc_dir".into(),
                        sha1: String::new(),
                        updated_at: String::new(),
                    },
                    RemoteFileCacheRow {
                        id: 0,
                        driver_name: "115".into(),
                        parent_path: "/Movies".into(),
                        path: "/Movies/a.mkv".into(),
                        file_id: "f2".into(),
                        parent_id: "cid-1".into(),
                        name: "a.mkv".into(),
                        is_dir: false,
                        size: 4096,
                        modified_at: 20,
                        pick_code: "pc_a".into(),
                        sha1: "AA".into(),
                        updated_at: String::new(),
                    },
                ],
            )
            .await
            .unwrap();
        let children = store.list_remote_file_children("115", "/Movies").await.unwrap();
        assert_eq!(children.len(), 2);
        assert!(children[0].is_dir);
        assert_eq!(
            store
                .delete_remote_files_by_file_ids("115", &["f2".into()])
                .await
                .unwrap(),
            1
        );
        assert_eq!(
            store
                .list_remote_file_children("115", "/Movies")
                .await
                .unwrap()
                .len(),
            1
        );
    }

    #[tokio::test]
    async fn remaining_repos_and_busy_retry_work_end_to_end() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();

        // 1. with_busy_retry retries SQLITE_BUSY and succeeds; does not retry non-busy error
        let attempts = Arc::new(AtomicUsize::new(0));
        let attempts_c = Arc::clone(&attempts);
        let val = with_busy_retry_policy(
            BusyRetryPolicy {
                max_attempts: 3,
                base_delay: Duration::from_millis(2),
                max_delay: Duration::from_millis(10),
                max_backoff: Duration::from_millis(100),
            },
            || {
                let c = Arc::clone(&attempts_c);
                async move {
                    let n = c.fetch_add(1, Ordering::SeqCst);
                    if n < 2 {
                        Err(HexError::Other("sqlite error: database is locked".into()))
                    } else {
                        Ok(42_i64)
                    }
                }
            },
        )
        .await
        .unwrap();
        assert_eq!(val, 42);
        assert_eq!(attempts.load(Ordering::SeqCst), 3);

        // 2. binding_generation_states: ensure_and_check + list + purge_driver_remote_caches
        let (g1, bumped1) = store
            .ensure_and_check_binding_generation("115:main", "fp-1", "/Media", "init")
            .await
            .unwrap();
        assert_eq!(g1, 1);
        assert!(!bumped1);
        let (g2, bumped2) = store
            .ensure_and_check_binding_generation("115:main", "fp-2", "/Media", "rebind")
            .await
            .unwrap();
        assert_eq!(g2, 2);
        assert!(bumped2);
        assert_eq!(store.get_binding_generation_high_water().await.unwrap(), 2);
        assert!(store.list_binding_generations().await.unwrap().len() >= 2);
        store
            .replace_remote_file_children(
                &RemoteFileDirCacheRow {
                    driver_name: "115-main".into(),
                    path: "/Media".into(),
                    folder_id: "1".into(),
                    ..Default::default()
                },
                &[],
            )
            .await
            .unwrap();
        assert!(store.purge_driver_remote_caches("115-main").await.unwrap() >= 1);

        // 3. media_pipeline_jobs recovery + interrupted transfer review + share_transfer_snapshots
        let snap_id = store
            .create_share_transfer_snapshot(&ShareTransferSnapshotRow {
                pipeline_job_id: 1,
                share_code: "sc1".into(),
                save_path: "/Inbox".into(),
                task_index: 0,
                status: "pending".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(
            store
                .list_protected_pipeline_snapshots("/Inbox", 0)
                .await
                .unwrap()
                .len(),
            1
        );
        store
            .prepare_share_transfer_snapshot(snap_id, r#"["a.mkv"]"#, 0, 1)
            .await
            .unwrap();
        store
            .complete_share_transfer_snapshot(snap_id, r#"["a.mkv"]"#, 0, 0)
            .await
            .unwrap();
        assert_eq!(
            store
                .batch_record_share_transfer_original_names(&[ShareTransferOriginalNameRow {
                    original_name: "Demo.MKV".into(),
                    share_code: "sc1".into(),
                    save_path: "/Inbox".into(),
                    ..Default::default()
                }])
                .await
                .unwrap(),
            1
        );
        assert!(store
            .existing_share_transfer_original_names(&["demo.mkv".into()])
            .await
            .unwrap()
            .contains("demo.mkv"));

        let j_transfer = store
            .create_media_pipeline_job(&MediaPipelineJobRow {
                id: 0,
                correlation_id: "corr-1".into(),
                identity_mode: "locked".into(),
                origin: "sub".into(),
                subscription_id: 1,
                media_request_id: 0,
                media_type: "movie".into(),
                tmdb_id: 550,
                canonical_title: "Fight Club".into(),
                original_title: "Fight Club".into(),
                media_year: 1999,
                season_number: None,
                start_episode_number: 1,
                total_episode_count: 1,
                organizer_task_index: 0,
                strm_task_indexes_json: "[0]".into(),
                auto_organize: true,
                auto_generate_strm: true,
                overwrite_existing: false,
                snapshot_id: 0,
                stage: "transfer".into(),
                status: "queued".into(),
                error_code: String::new(),
                error_message: String::new(),
                attempts: 0,
                last_attempt_at: None,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        let _j_org = store
            .create_media_pipeline_job(&MediaPipelineJobRow {
                id: 0,
                correlation_id: "corr-2".into(),
                identity_mode: "locked".into(),
                origin: "sub".into(),
                subscription_id: 1,
                media_request_id: 0,
                media_type: "movie".into(),
                tmdb_id: 550,
                canonical_title: "Fight Club".into(),
                original_title: "Fight Club".into(),
                media_year: 1999,
                season_number: None,
                start_episode_number: 1,
                total_episode_count: 1,
                organizer_task_index: 0,
                strm_task_indexes_json: "[0]".into(),
                auto_organize: true,
                auto_generate_strm: true,
                overwrite_existing: false,
                snapshot_id: snap_id,
                stage: "organize".into(),
                status: "queued".into(),
                error_code: String::new(),
                error_message: String::new(),
                attempts: 0,
                last_attempt_at: None,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        assert_eq!(store.list_recoverable_media_pipelines().await.unwrap().len(), 1);
        assert_eq!(store.mark_interrupted_transfers_needs_review().await.unwrap(), 1);
        assert_eq!(
            store.get_media_pipeline_job(j_transfer).await.unwrap().unwrap().status,
            "needs_review"
        );

        // 4. Subscription ecosystem: media_seasons, resource_candidates, attempts, notices, share cache/skips, movie schedule
        store
            .upsert_media_seasons(
                10,
                &[MediaSeasonRow {
                    season_number: 1,
                    name: "Season 1".into(),
                    episode_count: 12,
                    ..Default::default()
                }],
            )
            .await
            .unwrap();
        assert_eq!(store.list_media_seasons(10).await.unwrap().len(), 1);

        let cand = store
            .upsert_resource_candidate(&ResourceCandidateRow {
                fingerprint: "fp-cand-1".into(),
                source_kind: "pt".into(),
                provider: "mteam".into(),
                title: "Dune.Part.Two.2024.2160p".into(),
                subtitle: "沙丘2".into(),
                tmdb_id: 693134,
                imdb_id: "TT15239678".into(),
                info_hash: "ABCDEF".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert!(cand.compact_search_text.contains("duneparttwo20242160p"));
        let matched_cands = store
            .list_candidates_for_media(
                &MediaCandidateFilter {
                    tmdb_id: 693134,
                    titles: vec!["Dune: Part Two".into()],
                    ..Default::default()
                },
                50,
            )
            .await
            .unwrap();
        assert_eq!(matched_cands.len(), 1);

        let att_id = store
            .create_subscription_attempt(&SubscriptionAttemptRow {
                subscription_id: 1,
                candidate_id: Some(cand.id),
                candidate_fingerprint: "fp-cand-1".into(),
                delivery_method: "pt_upload".into(),
                owned_by_hexgate: true,
                info_hash: "ABCDEF".into(),
                status: "active".into(),
                blacklisted: true,
                ..Default::default()
            })
            .await
            .unwrap();
        assert!(store.find_owned_pack_attempt(1, "abcdef").await.unwrap().is_some());
        assert!(store.is_candidate_blacklisted(1, "fp-cand-1").await.unwrap());
        assert!(store.get_subscription_attempt(att_id).await.unwrap().is_some());

        store
            .upsert_subscription_notice(&SubscriptionNoticeRow {
                dedupe_key: "brake:115".into(),
                scope: "storage".into(),
                severity: "warning".into(),
                status: "active".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(store.list_active_subscription_notices(Some("stor")).await.unwrap().len(), 1);
        assert_eq!(store.resolve_subscription_notice("brake:115").await.unwrap(), 1);

        let future = (Utc::now() + chrono::Duration::hours(24)).to_rfc3339();
        store
            .upsert_share_list_cache(&SubscriptionShareListCacheRow {
                share_code: "SC999".into(),
                provider: "115".into(),
                status: "ok".into(),
                share_title: "Pack".into(),
                entries_gzip: Some(vec![1, 2, 3]),
                expires_at: future.clone(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        assert!(store.get_share_list_cache("sc999").await.unwrap().is_some());
        store
            .merge_share_skip_units(1, "SC999", &["s01e01".into()], &future)
            .await
            .unwrap();
        store
            .merge_share_skip_units(1, "sc999", &["s01e02".into()], &future)
            .await
            .unwrap();
        let skip = store.get_share_skip(1, "sc999").await.unwrap().unwrap();
        assert_eq!(skip.hit_count, 2);
        assert!(skip.checked_units_json.contains("s01e01"));
        assert!(skip.checked_units_json.contains("s01e02"));

        let (_, r1) = store
            .upsert_movie_search_schedule(&MovieSearchScheduleRow {
                subscription_id: 1,
                media_item_id: 10,
                release_date: "2026-06-01".into(),
                phase: "pending_release".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert!(!r1);
        let (ms2, r2) = store
            .upsert_movie_search_schedule(&MovieSearchScheduleRow {
                subscription_id: 1,
                media_item_id: 10,
                release_date: "2026-07-01".into(),
                phase: "pending_release".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert!(r2);
        assert_eq!(ms2.previous_release_date, "2026-06-01");

        // 5. Media segments: intro mark, circuit breaker, backfill queue
        store
            .upsert_season_intro_mark(&MediaSeasonIntroMarkRow {
                series_key: "tmdb:1396".into(),
                tmdb_id: 1396,
                season_number: 1,
                from_episode: 1,
                intro_start_ms: 10_000,
                intro_end_ms: 95_000,
                ..Default::default()
            })
            .await
            .unwrap();
        assert!(store
            .match_season_intro_mark(&["tmdb:1396".into()], 1396, 1, 5)
            .await
            .unwrap()
            .is_some());
        store
            .upsert_segment_circuit_state(&SegmentSourceCircuitStateRow {
                source: "introdb".into(),
                category: "rate_limit".into(),
                consecutive_failures: 3,
                last_status_code: 429,
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(
            store
                .get_segment_circuit_state("INTRODB")
                .await
                .unwrap()
                .unwrap()
                .consecutive_failures,
            3
        );
        store.reset_segment_circuit_state("introdb").await.unwrap();
        assert_eq!(
            store
                .get_segment_circuit_state("introdb")
                .await
                .unwrap()
                .unwrap()
                .consecutive_failures,
            0
        );
        store
            .enqueue_segment_backfill(
                &SegmentBackfillQueueRow {
                    item_id: "ep-1".into(),
                    priority: 10,
                    reason: "playback".into(),
                    ..Default::default()
                },
                false,
            )
            .await
            .unwrap();
        let claimed = store.claim_next_segment_backfill().await.unwrap().unwrap();
        assert_eq!(claimed.item_id, "ep-1");
        assert_eq!(claimed.attempts, 1);
        store
            .complete_segment_backfill("ep-1", "done", "", None)
            .await
            .unwrap();

        // 6. API request logs stats/hourly, transfer logs, emby path cache, risk events
        store
            .insert_api_logs_batch_timed(&[
                (
                    ApiRequestLogEntry {
                        event_type: "115.downurl".into(),
                        category: "playback".into(),
                        method: "POST".into(),
                        url: "https://proapi.115.com".into(),
                        status_code: 200,
                        driver_type: "115".into(),
                        account_name: "main".into(),
                        duration_ms: 120,
                        is_success: true,
                        error_msg: String::new(),
                        request_size: 10,
                        response_size: 200,
                        client_ip: "127.0.0.1".into(),
                        extra: String::new(),
                    },
                    Utc::now().to_rfc3339(),
                ),
                (
                    ApiRequestLogEntry {
                        event_type: "115.downurl".into(),
                        category: "playback".into(),
                        method: "POST".into(),
                        url: "https://proapi.115.com".into(),
                        status_code: 500,
                        driver_type: "115".into(),
                        account_name: "main".into(),
                        duration_ms: 280,
                        is_success: false,
                        error_msg: "timeout".into(),
                        request_size: 10,
                        response_size: 0,
                        client_ip: "127.0.0.1".into(),
                        extra: String::new(),
                    },
                    Utc::now().to_rfc3339(),
                ),
            ])
            .await
            .unwrap();
        let api_stats = store
            .get_api_request_stats_by_event_type(None, None)
            .await
            .unwrap();
        assert_eq!(api_stats.len(), 1);
        assert_eq!(api_stats[0].total_count, 2);
        assert!((api_stats[0].success_rate - 0.5).abs() < 0.001);
        assert!(!store.get_api_request_hourly_count(None, None).await.unwrap().is_empty());

        store
            .insert_transfer_log(&TransferLogRow {
                path: "/Movies/A.mkv".into(),
                status: "success".into(),
                size: 1024,
                ..Default::default()
            })
            .await
            .unwrap();
        let (_, t_total) = store
            .query_transfer_logs(&TransferLogQuery::default())
            .await
            .unwrap();
        assert_eq!(t_total, 1);

        store.set_emby_path_cache("item-x", "/Movies/X.mkv").await.unwrap();
        assert_eq!(
            store.get_emby_path_cache("item-x").await.unwrap(),
            Some("/Movies/X.mkv".into())
        );

        store
            .insert_risk_event(&EmbyRiskEventRow {
                rule_type: "ip_limit".into(),
                action: "kick".into(),
                result: "success".into(),
                emby_user_id: "u1".into(),
                emby_user_name: "Alice".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        let (_, r_total) = store
            .query_risk_events(&EmbyRiskEventQuery {
                rule_type: Some("ip_limit".into()),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(r_total, 1);
    }
}
