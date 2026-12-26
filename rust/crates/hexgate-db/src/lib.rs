//! SQLite persistence layer for Hexgate (WAL mode + batch transactions + async log batcher).

pub mod models;
pub mod repos;
pub mod schema;

use std::collections::HashSet;
use std::path::Path;
use std::str::FromStr;
use std::time::Duration;

use chrono::{DateTime, NaiveDateTime, Utc};
use hexgate_core::{HexError, Result};
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePoolOptions, SqliteSynchronous};
use sqlx::SqlitePool;
use tokio::sync::{mpsc, oneshot};
use tracing::warn;

pub use models::*;
pub use repos::Store;

/// Parse timestamps across RFC3339 (`2026-12-25T15:59:59+00:00`), legacy Go SQLite format
/// (`2026-12-25 23:59:59+08:00` or with fractional seconds), and SQLite `CURRENT_TIMESTAMP`
/// (`2026-12-25 15:59:59`). Always returns UTC.
pub fn parse_compat_timestamp(raw: &str) -> Option<DateTime<Utc>> {
    let s = raw.trim();
    if s.is_empty() {
        return None;
    }
    if let Ok(dt) = DateTime::parse_from_rfc3339(s) {
        return Some(dt.with_timezone(&Utc));
    }
    // Go `time.Time` serialized to SQLite: "2006-01-02 15:04:05.999999999-07:00" or "...+08:00"
    for fmt in [
        "%Y-%m-%d %H:%M:%S%.f%:z",
        "%Y-%m-%d %H:%M:%S%:z",
        "%Y-%m-%d %H:%M:%S%.f%#z",
        "%Y-%m-%d %H:%M:%S%#z",
        "%Y-%m-%dT%H:%M:%S%.f%:z",
        "%Y-%m-%dT%H:%M:%S%:z",
    ] {
        if let Ok(dt) = DateTime::parse_from_str(s, fmt) {
            return Some(dt.with_timezone(&Utc));
        }
    }
    // Naive UTC timestamps (SQLite CURRENT_TIMESTAMP / date strings)
    for fmt in ["%Y-%m-%d %H:%M:%S%.f", "%Y-%m-%d %H:%M:%S", "%Y-%m-%dT%H:%M:%S"] {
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

enum SysLogMsg {
    Entry(SystemLogEntry),
    Flush(oneshot::Sender<()>),
}

enum ApiLogMsg {
    Entry(Box<ApiRequestLogEntry>),
    Flush(oneshot::Sender<()>),
}

/// Async log batcher that aggregates `system_logs` & `api_request_logs` into
/// single SQLite transactions every 500ms or 100 entries (minimizing WAL lock contention).
#[derive(Clone)]
pub struct LogBatcher {
    sys_tx: mpsc::Sender<SysLogMsg>,
    api_tx: mpsc::Sender<ApiLogMsg>,
}

impl LogBatcher {
    pub fn spawn(store: Store) -> Self {
        let (sys_tx, mut sys_rx) = mpsc::channel::<SysLogMsg>(2048);
        let (api_tx, mut api_rx) = mpsc::channel::<ApiLogMsg>(2048);

        let store_sys = store.clone();
        tokio::spawn(async move {
            let mut buf = Vec::with_capacity(128);
            let mut interval = tokio::time::interval(Duration::from_millis(500));
            loop {
                tokio::select! {
                    maybe = sys_rx.recv() => {
                        match maybe {
                            Some(SysLogMsg::Entry(item)) => {
                                buf.push(item);
                                if buf.len() >= 100 {
                                    let _ = store_sys.insert_system_logs_batch(&buf).await;
                                    buf.clear();
                                }
                            }
                            Some(SysLogMsg::Flush(ack)) => {
                                if !buf.is_empty() {
                                    let _ = store_sys.insert_system_logs_batch(&buf).await;
                                    buf.clear();
                                }
                                let _ = ack.send(());
                            }
                            None => {
                                if !buf.is_empty() {
                                    let _ = store_sys.insert_system_logs_batch(&buf).await;
                                }
                                break;
                            }
                        }
                    }
                    _ = interval.tick() => {
                        if !buf.is_empty() {
                            let _ = store_sys.insert_system_logs_batch(&buf).await;
                            buf.clear();
                        }
                    }
                }
            }
        });

        tokio::spawn(async move {
            let mut buf = Vec::with_capacity(128);
            let mut interval = tokio::time::interval(Duration::from_millis(500));
            loop {
                tokio::select! {
                    maybe = api_rx.recv() => {
                        match maybe {
                            Some(ApiLogMsg::Entry(item)) => {
                                buf.push(*item);
                                if buf.len() >= 100 {
                                    let _ = store.insert_api_logs_batch(&buf).await;
                                    buf.clear();
                                }
                            }
                            Some(ApiLogMsg::Flush(ack)) => {
                                if !buf.is_empty() {
                                    let _ = store.insert_api_logs_batch(&buf).await;
                                    buf.clear();
                                }
                                let _ = ack.send(());
                            }
                            None => {
                                if !buf.is_empty() {
                                    let _ = store.insert_api_logs_batch(&buf).await;
                                }
                                break;
                            }
                        }
                    }
                    _ = interval.tick() => {
                        if !buf.is_empty() {
                            let _ = store.insert_api_logs_batch(&buf).await;
                            buf.clear();
                        }
                    }
                }
            }
        });

        Self { sys_tx, api_tx }
    }

    pub fn push_system_log(&self, entry: SystemLogEntry) {
        let _ = self.sys_tx.try_send(SysLogMsg::Entry(entry));
    }

    pub fn push_api_log(&self, entry: ApiRequestLogEntry) {
        let _ = self.api_tx.try_send(ApiLogMsg::Entry(Box::new(entry)));
    }

    pub fn log_system(&self, entry: SystemLogEntry) {
        self.push_system_log(entry);
    }

    pub fn log_api(&self, entry: ApiRequestLogEntry) {
        self.push_api_log(entry);
    }

    /// Flush all buffered log entries to SQLite (used during graceful SIGTERM/SIGINT shutdown).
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

/// Top-level database handle managing the SQLite pool, schema migration, and log batcher.
#[derive(Clone)]
pub struct Database {
    pool: SqlitePool,
    store: Store,
}

impl Database {
    pub async fn open(path: impl AsRef<Path>) -> Result<Self> {
        let path = path.as_ref();
        if let Some(parent) = path.parent()
            && !parent.as_os_str().is_empty() {
                std::fs::create_dir_all(parent)?;
            }
        let dsn = format!("sqlite://{}", path.display());
        let opts = SqliteConnectOptions::from_str(&dsn)
            .map_err(|e| HexError::Config(format!("invalid sqlite dsn: {e}")))?
            .create_if_missing(true)
            .journal_mode(SqliteJournalMode::Wal)
            .synchronous(SqliteSynchronous::Normal)
            .busy_timeout(Duration::from_secs(10))
            .foreign_keys(true)
            .pragma("cache_size", "-64000")
            .pragma("temp_store", "MEMORY");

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

    pub async fn open_in_memory() -> Result<Self> {
        let opts = SqliteConnectOptions::from_str("sqlite::memory:")
            .map_err(|e| HexError::Config(format!("invalid memory sqlite dsn: {e}")))?
            .foreign_keys(true);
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
            if !stmt.trim_start().starts_with("CREATE INDEX")
                && !stmt.trim_start().starts_with("CREATE UNIQUE INDEX")
            {
                sqlx::query(*stmt).execute(&self.pool).await.map_err(|e| {
                    HexError::Other(format!("schema table migration failed: {e}\nSQL: {stmt}"))
                })?;
            }
        }

        // Phase 2: Upgrade legacy Go SQLite schemas (rename GORM columns, add missing columns,
        // scrub legacy NULLs, downgrade unique shadow index, normalize space-formatted timestamps).
        self.migrate_legacy_go_schema().await?;

        // Phase 3: Create all schema indexes + extra idempotency/query indexes.
        for stmt in schema::SCHEMA_STATEMENTS {
            if stmt.trim_start().starts_with("CREATE INDEX")
                || stmt.trim_start().starts_with("CREATE UNIQUE INDEX")
            {
                sqlx::query(*stmt).execute(&self.pool).await.map_err(|e| {
                    HexError::Other(format!("schema index migration failed: {e}\nSQL: {stmt}"))
                })?;
            }
        }

        const EXTRA_INDEXES: &[&str] = &[
            "CREATE UNIQUE INDEX IF NOT EXISTS idx_wallet_transactions_idempotency ON wallet_transactions(idempotency_key) WHERE idempotency_key <> ''",
            "CREATE INDEX IF NOT EXISTS idx_payment_orders_user ON payment_orders(emby_user_id, created_at)",
            "CREATE INDEX IF NOT EXISTS idx_payment_orders_status_exp ON payment_orders(pay_status, expires_at)",
            "CREATE INDEX IF NOT EXISTS idx_wallet_transactions_user ON wallet_transactions(emby_user_id, created_at)",
            "CREATE INDEX IF NOT EXISTS idx_emby_invites_token_hash ON emby_invites(token_hash)",
            "CREATE INDEX IF NOT EXISTS idx_emby_shadow_episode_item ON emby_shadow_episodes(item_id)",
        ];
        for stmt in EXTRA_INDEXES {
            if let Err(err) = sqlx::query(*stmt).execute(&self.pool).await {
                warn!(sql = *stmt, error = %err, "optional migration index skipped");
            }
        }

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

    async fn rename_column_if_needed(&self, table: &str, old_col: &str, new_col: &str) -> Result<()> {
        let cols = self.table_columns(table).await?;
        if cols.contains(old_col) && !cols.contains(new_col) {
            let sql = sqlx::AssertSqlSafe(format!(
                "ALTER TABLE {table} RENAME COLUMN {old_col} TO {new_col}"
            ));
            sqlx::query(sql)
                .execute(&self.pool)
                .await
                .map_err(|e| {
                    HexError::Other(format!(
                        "rename column {table}.{old_col} -> {new_col} failed: {e}"
                    ))
                })?;
        }
        Ok(())
    }

    async fn ensure_column(&self, table: &str, col: &str, ddl_type: &str) -> Result<()> {
        let cols = self.table_columns(table).await?;
        if !cols.is_empty() && !cols.contains(col) {
            let sql = sqlx::AssertSqlSafe(format!(
                "ALTER TABLE {table} ADD COLUMN {col} {ddl_type}"
            ));
            sqlx::query(sql)
                .execute(&self.pool)
                .await
                .map_err(|e| {
                    HexError::Other(format!("add column {table}.{col} failed: {e}"))
                })?;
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

        // 2. Add missing columns introduced across Go & Rust schema iterations.
        const REQUIRED_COLUMNS: &[(&str, &str, &str)] = &[
            ("path_pickcode", "binding_generation", "INTEGER NOT NULL DEFAULT 0"),
            ("strm_task_records", "binding_generation", "INTEGER NOT NULL DEFAULT 0"),
            ("strm_life_event_state", "binding_generation", "INTEGER NOT NULL DEFAULT 1"),
            ("strm_incremental_baselines", "binding_generation", "INTEGER NOT NULL DEFAULT 1"),
            ("upload_records", "binding_generation", "INTEGER NOT NULL DEFAULT 0"),
            ("upload_records", "driver_name", "TEXT NOT NULL DEFAULT ''"),
            ("upload_records", "ed2k", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "pipeline_job_id", "INTEGER NOT NULL DEFAULT 0"),
            ("organizer_records", "current_path", "TEXT NOT NULL DEFAULT ''"),
            ("organizer_records", "manual_override", "INTEGER NOT NULL DEFAULT 0"),
            ("media_items", "imdb_id", "TEXT NOT NULL DEFAULT ''"),
            ("media_items", "douban_id", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "imdb_id", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "ed2k", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "douban_id", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "sha1", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "info_hash", "TEXT NOT NULL DEFAULT ''"),
            ("resource_candidates", "tmdb_id", "INTEGER NOT NULL DEFAULT 0"),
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
            ("emby_invites", "token_hash", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "token_prefix", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "inviter_emby_user_id", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "invitee_emby_user_id", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "invitee_emby_user_name", "TEXT NOT NULL DEFAULT ''"),
            ("emby_invites", "cost_granules", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_products", "reserved", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_products", "sold", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_products", "per_user_limit", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "stock_reserved", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "points_held", "INTEGER NOT NULL DEFAULT 0"),
            ("payment_orders", "late_payment", "INTEGER NOT NULL DEFAULT 0"),
            ("points_shop_items", "per_user_limit", "INTEGER NOT NULL DEFAULT 0"),
            ("points_shop_items", "deleted_at", "TEXT"),
            ("ip_location_cache", "provider", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "location", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "district", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "street", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "isp", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "formatted", "TEXT NOT NULL DEFAULT ''"),
            ("ip_location_cache", "expires_at", "TEXT NOT NULL DEFAULT ''"),
        ];
        for (table, col, ddl) in REQUIRED_COLUMNS {
            self.ensure_column(table, col, ddl).await?;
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

        // 4. Scrub legacy NULL values in non-null TEXT/INTEGER columns added by GORM AutoMigrate.
        const NULL_SCRUB_TABLES: &[&str] = &[
            "path_pickcode",
            "strm_task_records",
            "upload_records",
            "organizer_records",
            "media_items",
            "subscriptions",
            "subscription_wanted_items",
            "emby_user_accounts",
            "emby_invites",
            "payment_products",
            "payment_orders",
            "points_shop_items",
            "media_segments",
            "pending_deletions",
            "ip_location_cache",
        ];
        for table in NULL_SCRUB_TABLES {
            let pragma_sql = sqlx::AssertSqlSafe(format!(
                "SELECT name, type, \"notnull\", dflt_value FROM pragma_table_info('{table}')"
            ));
            let info: Vec<(String, String, i64, Option<String>)> = sqlx::query_as(pragma_sql)
                .fetch_all(&self.pool)
                .await
                .unwrap_or_default();
            for (col, col_type, notnull, dflt) in info {
                if notnull == 0 {
                    continue;
                }
                let ty = col_type.to_ascii_uppercase();
                let fallback = if ty.contains("INT") || ty.contains("REAL") || ty.contains("NUM") {
                    "0"
                } else if dflt
                    .as_deref()
                    .is_some_and(|d| d.contains("CURRENT_TIMESTAMP"))
                {
                    "CURRENT_TIMESTAMP"
                } else {
                    "''"
                };
                let scrub_sql = sqlx::AssertSqlSafe(format!(
                    "UPDATE {table} SET {col} = {fallback} WHERE {col} IS NULL"
                ));
                let _ = sqlx::query(scrub_sql).execute(&self.pool).await;
            }
        }

        // 5. Normalize legacy Go space-formatted timestamps ("YYYY-MM-DD HH:MM:SS+08:00") to UTC RFC3339
        // in time-compared columns so SQLite comparisons and Rust RFC3339 parsing never drift.
        const TIMESTAMP_COLS: &[(&str, &str, &str)] = &[
            ("pending_deletions", "id", "purge_after"),
            ("emby_invites", "code", "expires_at"),
            ("emby_user_accounts", "emby_user_id", "expires_at"),
            ("playback_stat_dedupes", "dedupe_key", "expires_at"),
            ("download_episode_claims", "id", "expires_at"),
            ("points_coupons", "id", "expires_at"),
            ("payment_orders", "order_id", "expires_at"),
            ("ip_location_cache", "ip", "expires_at"),
        ];
        for (table, pk_col, ts_col) in TIMESTAMP_COLS {
            let select_sql = sqlx::AssertSqlSafe(format!(
                "SELECT CAST({pk_col} AS TEXT), {ts_col} FROM {table} WHERE {ts_col} IS NOT NULL AND {ts_col} LIKE '% %'"
            ));
            let rows: Vec<(String, String)> = sqlx::query_as(select_sql)
                .fetch_all(&self.pool)
                .await
                .unwrap_or_default();
            for (pk_val, raw_ts) in rows {
                if let Some(dt) = parse_compat_timestamp(&raw_ts) {
                    let norm = dt.to_rfc3339();
                    let update_sql = sqlx::AssertSqlSafe(format!(
                        "UPDATE {table} SET {ts_col} = ? WHERE CAST({pk_col} AS TEXT) = ?"
                    ));
                    let _ = sqlx::query(update_sql)
                        .bind(&norm)
                        .bind(&pk_val)
                        .execute(&self.pool)
                        .await;
                }
            }
        }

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
            store.get_pickcode_by_path("/Media/Movies/Test.mkv", gen1).await.unwrap(),
            Some("pc_abc123".into())
        );
        assert_eq!(
            store.get_path_by_pickcode("pc_def456").await.unwrap(),
            Some("/Media/TV/S01E01.mkv".into())
        );

        // 2. Life-event idempotent dedupe
        assert!(store
            .mark_life_event_processed("115:primary", "ev-1", "upload", "fid-1", "a.mkv")
            .await
            .unwrap());
        assert!(!store
            .mark_life_event_processed("115:primary", "ev-1", "upload", "fid-1", "a.mkv")
            .await
            .unwrap());

        // 3. Atomic episode claim lock
        assert!(store
            .try_claim_episode("tmdb:1399:s1", 1, 1, "t1", "pt", "sub", None)
            .await
            .unwrap());
        assert!(!store
            .try_claim_episode("tmdb:1399:s1", 1, 1, "t2", "tg", "sub", None)
            .await
            .unwrap());
        store.release_episode_claim("tmdb:1399:s1", 1).await.unwrap();
        assert!(store
            .try_claim_episode("tmdb:1399:s1", 1, 1, "t2", "tg", "sub", None)
            .await
            .unwrap());

        // 4. HexPool batch upsert preserves user_disabled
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
        store.upsert_hexpool_published_batch(&[row]).await.unwrap();
        assert!(store
            .find_hexpool_published_by_sha1("AABBCC")
            .await
            .unwrap()
            .is_some());
    }

    #[tokio::test]
    async fn migrates_legacy_go_schema_columns_nulls_and_timestamps() {
        let opts = SqliteConnectOptions::from_str("sqlite::memory:")
            .unwrap()
            .foreign_keys(true);
        let pool = SqlitePoolOptions::new()
            .max_connections(1)
            .connect_with(opts)
            .await
            .unwrap();

        // Simulate an old Go hexgate.db schema with missing columns, GORM names, NULLs, and +08:00 timestamps
        sqlx::query(
            r#"CREATE TABLE path_pickcode (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                path TEXT NOT NULL UNIQUE,
                pick_code TEXT NOT NULL DEFAULT '',
                updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
            )"#,
        )
        .execute(&pool)
        .await
        .unwrap();
        sqlx::query(
            r#"CREATE TABLE media_items (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                kind TEXT NOT NULL,
                tmdb_id INTEGER NOT NULL,
                im_db_id TEXT DEFAULT NULL,
                douban_id TEXT DEFAULT NULL,
                title TEXT NOT NULL,
                original_title TEXT DEFAULT NULL,
                year INTEGER DEFAULT NULL,
                status TEXT DEFAULT NULL,
                release_date TEXT DEFAULT NULL,
                poster_path TEXT DEFAULT NULL,
                backdrop_path TEXT DEFAULT NULL,
                created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
                updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
                UNIQUE(kind, tmdb_id)
            )"#,
        )
        .execute(&pool)
        .await
        .unwrap();
        sqlx::query(
            r#"CREATE TABLE resource_candidates (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                fingerprint TEXT NOT NULL UNIQUE,
                title TEXT NOT NULL,
                im_db_id TEXT DEFAULT '',
                ed2_k TEXT DEFAULT ''
            )"#,
        )
        .execute(&pool)
        .await
        .unwrap();
        sqlx::query(
            r#"CREATE TABLE pending_deletions (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                source TEXT NOT NULL DEFAULT '',
                driver_name TEXT NOT NULL DEFAULT '',
                remote_file_id TEXT NOT NULL DEFAULT '',
                remote_path TEXT NOT NULL DEFAULT '',
                local_path TEXT NOT NULL DEFAULT '',
                size_bytes INTEGER NOT NULL DEFAULT 0,
                reason TEXT NOT NULL DEFAULT '',
                status TEXT NOT NULL DEFAULT 'pending',
                purge_after TEXT NOT NULL,
                error_message TEXT NOT NULL DEFAULT '',
                created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
                updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
            )"#,
        )
        .execute(&pool)
        .await
        .unwrap();

        sqlx::query(
            "INSERT INTO media_items (kind, tmdb_id, im_db_id, title) VALUES ('movie', 603, 'tt0133093', 'The Matrix')",
        )
        .execute(&pool)
        .await
        .unwrap();
        // Future Go timestamp in +08:00 format (must NOT be prematurely purged!)
        let future_go = (Utc::now() + chrono::Duration::hours(24))
            .format("%Y-%m-%d %H:%M:%S+00:00")
            .to_string();
        sqlx::query(
            "INSERT INTO pending_deletions (source, driver_name, remote_path, status, purge_after) VALUES ('test', '115', '/a.mkv', 'pending', ?)",
        )
        .bind(&future_go)
        .execute(&pool)
        .await
        .unwrap();

        let db = Database {
            store: Store::new(pool.clone()),
            pool,
        };
        db.migrate().await.expect("legacy Go schema must migrate cleanly");

        // Verify GORM columns were renamed and binding_generation was added
        let media_cols = db.table_columns("media_items").await.unwrap();
        assert!(media_cols.contains("imdb_id"));
        assert!(!media_cols.contains("im_db_id"));
        let rc_cols = db.table_columns("resource_candidates").await.unwrap();
        assert!(rc_cols.contains("imdb_id"));
        assert!(rc_cols.contains("ed2k"));
        let pc_cols = db.table_columns("path_pickcode").await.unwrap();
        assert!(pc_cols.contains("binding_generation"));

        // Verify normalized future pending deletion is NOT due
        let due = db.store().list_due_pending_deletions(10).await.unwrap();
        assert!(due.is_empty());

        // Verify parse_compat_timestamp handles Go +08:00 properly
        let dt = parse_compat_timestamp("2026-12-25 23:59:59+08:00").unwrap();
        assert_eq!(dt.to_rfc3339(), "2026-12-25T15:59:59+00:00");
    }
}
