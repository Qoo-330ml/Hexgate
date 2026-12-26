//! Telegram local SQLite WAL + FTS5 historical index, channel backfill cursors,
//! preset channel groups, and recent-feed ring buffer cache
//! (aligned with Go `sources/tg/{history_index,backfill,sync_latest}.go`).

use std::collections::{BTreeMap, HashMap, HashSet, VecDeque};
use std::path::{Path, PathBuf};
use std::str::FromStr as _;
use std::sync::{Mutex, OnceLock};

use chrono::Utc;
use hexgate_core::{HexError, Result};
use regex::Regex;
use serde::{Deserialize, Serialize};
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePoolOptions, SqliteSynchronous};
use sqlx::{Row as _, SqlitePool};

use crate::SourceItem;

const HISTORY_DB_NAME: &str = "history_index.db";

fn re_detail_msg_id() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"/(\d+)(?:\?.*)?$").unwrap())
}

fn re_season_ep_suffix() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)(?:\s+|[-_.])?(?:s\d{1,2}(?:e\d{1,3})?|第[0-9一二三四五六七八九十百]+[季部集话期])(?:\s|$)")
            .unwrap()
    })
}

fn re_year_suffix() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"\s*[\(\[（【]?\b(?:19|20)\d{2}\b[\)\]）】]?\s*$").unwrap())
}

fn re_subtitle_split() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"\s*[:：\-—–|｜]\s*").unwrap())
}

/// Built-in Telegram channel presets matching Go `presetChannelGroups`.
pub fn preset_channel_groups() -> BTreeMap<&'static str, Vec<&'static str>> {
    BTreeMap::from([
        (
            "115_focus",
            vec![
                "Lsp115",
                "guaguale115",
                "vip115hot",
                "Channel_Shares_115",
                "tgsearchers7",
            ],
        ),
        (
            "multi_4k",
            vec![
                "Lsp115",
                "vip115hot",
                "Quark_Movies",
                "Aliyun_4K_Movies",
                "alyp_4K_Movies",
                "PanjClub",
                "tgsearchers7",
            ],
        ),
        (
            "all_recommended",
            vec![
                "Lsp115",
                "guaguale115",
                "vip115hot",
                "Channel_Shares_115",
                "Quark_Movies",
                "Aliyun_4K_Movies",
                "alyp_4K_Movies",
                "Q66Share",
                "tgsearchers7",
                "PanjClub",
                "yunpanpan",
                "tianyirigeng",
            ],
        ),
    ])
}

/// Per-channel backfill/sync cursor state.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TgChannelCursor {
    pub channel_key: String,
    pub channel_label: String,
    pub oldest_msg_id: i64,
    pub newest_msg_id: i64,
    pub scanned_messages: i64,
    pub indexed_items: i64,
    pub exhausted: bool,
    pub last_backfill_at: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub last_error: String,
}

/// Cursor update patch for backfill / incremental sync.
#[derive(Debug, Clone, Default)]
pub struct TgCursorUpdate {
    pub channel_key: String,
    pub channel_label: String,
    pub oldest_msg_id: i64,
    pub newest_msg_id: i64,
    pub scanned_delta: i64,
    pub exhausted: bool,
    pub last_backfill_at: i64,
    pub last_error: String,
    pub mark_backfill_run: bool,
    pub clear_error: bool,
}

/// Search options for the local SQLite FTS5 history index.
#[derive(Debug, Clone, Default)]
pub struct TgHistorySearchOptions {
    pub query: String,
    pub tmdb_id: i64,
    pub imdb_id: String,
    pub douban_id: String,
    pub providers: Vec<String>,
    pub channel_keys: Vec<String>,
    pub include_all_channels: bool,
    pub limit: usize,
}

/// Summary statistics for the local SQLite TG history index.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TgHistoryStats {
    pub db_path: String,
    pub total_items: i64,
    pub total_channels: i64,
    pub fts_enabled: bool,
    pub provider_counts: BTreeMap<String, i64>,
    pub oldest_published_at: i64,
    pub newest_published_at: i64,
    pub channels: Vec<TgChannelCursor>,
}

/// Bounded ring buffer caching recently fetched TG channel feed items in memory.
pub struct TgFeedRingBuffer {
    cap: usize,
    buf: Mutex<VecDeque<SourceItem>>,
}

impl TgFeedRingBuffer {
    pub fn new(capacity: usize) -> Self {
        Self {
            cap: capacity.max(16),
            buf: Mutex::new(VecDeque::with_capacity(capacity.max(16))),
        }
    }

    pub fn push_items(&self, items: &[SourceItem]) {
        let Ok(mut q) = self.buf.lock() else {
            return;
        };
        let existing: HashSet<String> = q.iter().map(|it| it.external_id.clone()).collect();
        let mut seen = existing;
        for it in items {
            if !it.external_id.is_empty() && seen.insert(it.external_id.clone()) {
                if q.len() >= self.cap {
                    q.pop_back();
                }
                q.push_front(it.clone());
            }
        }
    }

    pub fn recent(&self, allowed_providers: &[String], since_unix: i64, limit: usize) -> Vec<SourceItem> {
        let Ok(q) = self.buf.lock() else {
            return Vec::new();
        };
        let allowed: HashSet<String> = allowed_providers
            .iter()
            .map(|p| p.trim().to_ascii_lowercase())
            .filter(|p| !p.is_empty())
            .collect();
        let mut out = Vec::new();
        for it in q.iter() {
            if since_unix > 0 && it.published_at > 0 && it.published_at < since_unix {
                continue;
            }
            if !allowed.is_empty() && !allowed.contains(&it.provider.to_ascii_lowercase()) {
                continue;
            }
            out.push(it.clone());
            if limit > 0 && out.len() >= limit {
                break;
            }
        }
        out
    }

    pub fn len(&self) -> usize {
        self.buf.lock().map(|q| q.len()).unwrap_or(0)
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }
}

/// SQLite WAL + FTS5 trigram local historical index for Telegram channel messages.
#[derive(Clone)]
pub struct TgHistoryIndex {
    pool: SqlitePool,
    db_path: String,
    fts_enabled: bool,
}

/// Canonical alias for `TgHistoryIndex` used by downstream crates (e.g. `Arc<TgIndexStore>`).
pub type TgIndexStore = TgHistoryIndex;

fn is_sqlx_busy_error(err: &sqlx::Error) -> bool {
    if let sqlx::Error::Database(db_err) = err {
        if let Some(code) = db_err.code()
            && matches!(code.as_ref(), "5" | "6" | "261" | "517" | "773" | "SQLITE_BUSY" | "SQLITE_LOCKED")
        {
            return true;
        }
        let msg = db_err.message().to_ascii_lowercase();
        return msg.contains("database is locked")
            || msg.contains("database is busy")
            || msg.contains("sqlite_busy")
            || msg.contains("sqlite_locked");
    }
    false
}

impl TgHistoryIndex {
    /// Open or create `<state_dir>/history_index.db` in SQLite WAL mode with FTS5 trigram index.
    pub async fn open(state_dir: &Path) -> Result<Self> {
        std::fs::create_dir_all(state_dir)?;
        let db_path: PathBuf = state_dir.join(HISTORY_DB_NAME);
        let opts = SqliteConnectOptions::new()
            .filename(&db_path)
            .create_if_missing(true)
            .journal_mode(SqliteJournalMode::Wal)
            .synchronous(SqliteSynchronous::Normal)
            .busy_timeout(std::time::Duration::from_secs(5));
        let pool = SqlitePoolOptions::new()
            .max_connections(4)
            .connect_with(opts)
            .await
            .map_err(|e| HexError::Database(format!("open tg history db: {e}")))?;

        let mut store = Self {
            pool,
            db_path: db_path.to_string_lossy().into_owned(),
            fts_enabled: false,
        };
        store.init_schema().await?;
        Ok(store)
    }

    /// Open an in-memory SQLite FTS5 index (ideal for fast unit tests).
    pub async fn open_in_memory() -> Result<Self> {
        let opts = SqliteConnectOptions::from_str("sqlite::memory:")
            .map_err(|e| HexError::Database(e.to_string()))?;
        let pool = SqlitePoolOptions::new()
            .max_connections(1)
            .connect_with(opts)
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
        let mut store = Self {
            pool,
            db_path: ":memory:".into(),
            fts_enabled: false,
        };
        store.init_schema().await?;
        Ok(store)
    }

    pub fn fts_enabled(&self) -> bool {
        self.fts_enabled
    }

    pub fn db_path(&self) -> &str {
        &self.db_path
    }

    /// Acquire a `BEGIN IMMEDIATE` SQLite write transaction with bounded retry on busy/locked errors.
    /// Prevents concurrent DEFERRED transactions from deadlocking with `SQLITE_BUSY` on read->write upgrades.
    async fn begin_immediate(&self) -> Result<sqlx::Transaction<'_, sqlx::Sqlite>> {
        const MAX_ATTEMPTS: u32 = 8;
        let mut last_err = None;
        for attempt in 1..=MAX_ATTEMPTS {
            match self.pool.begin_with("BEGIN IMMEDIATE").await {
                Ok(tx) => return Ok(tx),
                Err(e) => {
                    let retryable = is_sqlx_busy_error(&e);
                    last_err = Some(e);
                    if !retryable || attempt == MAX_ATTEMPTS {
                        break;
                    }
                    tokio::time::sleep(std::time::Duration::from_millis(25 * u64::from(attempt)))
                        .await;
                }
            }
        }
        Err(HexError::Database(format!(
            "begin immediate tg history tx: {}",
            last_err
                .map(|e| e.to_string())
                .unwrap_or_else(|| "unknown sqlite error".into())
        )))
    }

    async fn init_schema(&mut self) -> Result<()> {
        let ddl = [
            "CREATE TABLE IF NOT EXISTS tg_history_items (
                external_id TEXT PRIMARY KEY,
                channel_key TEXT NOT NULL,
                channel_label TEXT NOT NULL,
                msg_id INTEGER NOT NULL DEFAULT 0,
                title TEXT NOT NULL,
                search_text TEXT NOT NULL,
                provider TEXT NOT NULL,
                share_url TEXT NOT NULL,
                receive_code TEXT NOT NULL DEFAULT '',
                detail_url TEXT NOT NULL DEFAULT '',
                published_at INTEGER NOT NULL DEFAULT 0,
                tmdb_id INTEGER NOT NULL DEFAULT 0,
                imdb_id TEXT NOT NULL DEFAULT '',
                douban_id TEXT NOT NULL DEFAULT '',
                item_json TEXT NOT NULL,
                indexed_at INTEGER NOT NULL DEFAULT 0
            )",
            "CREATE INDEX IF NOT EXISTS idx_tg_hist_ch_pub ON tg_history_items(channel_key, published_at DESC)",
            "CREATE INDEX IF NOT EXISTS idx_tg_hist_pub ON tg_history_items(published_at DESC)",
            "CREATE INDEX IF NOT EXISTS idx_tg_hist_provider ON tg_history_items(provider, published_at DESC)",
            "CREATE INDEX IF NOT EXISTS idx_tg_hist_tmdb ON tg_history_items(tmdb_id)",
            "CREATE INDEX IF NOT EXISTS idx_tg_hist_imdb ON tg_history_items(imdb_id)",
            "CREATE INDEX IF NOT EXISTS idx_tg_hist_douban ON tg_history_items(douban_id)",
            "CREATE TABLE IF NOT EXISTS tg_channel_cursors (
                channel_key TEXT PRIMARY KEY,
                channel_label TEXT NOT NULL,
                oldest_msg_id INTEGER NOT NULL DEFAULT 0,
                newest_msg_id INTEGER NOT NULL DEFAULT 0,
                scanned_messages INTEGER NOT NULL DEFAULT 0,
                exhausted INTEGER NOT NULL DEFAULT 0,
                last_backfill_at INTEGER NOT NULL DEFAULT 0,
                last_error TEXT NOT NULL DEFAULT ''
            )",
        ];
        for stmt in ddl {
            sqlx::query(stmt)
                .execute(&self.pool)
                .await
                .map_err(|e| HexError::Database(format!("init tg history schema: {e}")))?;
        }

        // Enable FTS5 trigram virtual table + sync triggers
        let fts_stmts = [
            "CREATE VIRTUAL TABLE IF NOT EXISTS tg_history_fts USING fts5(
                search_text,
                content='tg_history_items',
                content_rowid='rowid',
                tokenize='trigram'
            )",
            "CREATE TRIGGER IF NOT EXISTS tg_history_items_ai AFTER INSERT ON tg_history_items BEGIN
                INSERT INTO tg_history_fts(rowid, search_text) VALUES (new.rowid, new.search_text);
            END",
            "CREATE TRIGGER IF NOT EXISTS tg_history_items_ad AFTER DELETE ON tg_history_items BEGIN
                INSERT INTO tg_history_fts(tg_history_fts, rowid, search_text) VALUES ('delete', old.rowid, old.search_text);
            END",
            "CREATE TRIGGER IF NOT EXISTS tg_history_items_au AFTER UPDATE OF search_text ON tg_history_items BEGIN
                INSERT INTO tg_history_fts(tg_history_fts, rowid, search_text) VALUES ('delete', old.rowid, old.search_text);
                INSERT INTO tg_history_fts(rowid, search_text) VALUES (new.rowid, new.search_text);
            END",
        ];
        let mut fts_ok = true;
        for stmt in fts_stmts {
            if sqlx::query(stmt).execute(&self.pool).await.is_err() {
                fts_ok = false;
                break;
            }
        }
        self.fts_enabled = fts_ok;
        Ok(())
    }

    /// Upsert items for one channel into the local SQLite + FTS5 index; returns newly inserted count.
    pub async fn upsert_items(
        &self,
        channel_key: &str,
        channel_label: &str,
        items: &[SourceItem],
    ) -> Result<usize> {
        if items.is_empty() {
            return Ok(0);
        }
        let ck = if channel_key.trim().is_empty() {
            "unknown"
        } else {
            channel_key.trim()
        };
        let cl = if channel_label.trim().is_empty() {
            ck
        } else {
            channel_label.trim()
        };
        let now = Utc::now().timestamp();
        let mut tx = self.begin_immediate().await?;
        let mut inserted = 0usize;

        for it in items {
            let ext_id = it.external_id.trim();
            if ext_id.is_empty() {
                continue;
            }
            let raw_json = serde_json::to_string(it)
                .map_err(|e| HexError::Serialization(e.to_string()))?;
            let msg_id = extract_msg_id_from_detail_url(&it.detail_url);
            let search_text = build_item_search_text(it, cl);
            let prov = it.provider.trim().to_ascii_lowercase();
            let imdb = it.imdb_id.trim().to_ascii_lowercase();
            let douban = it.douban_id.trim();

            let res = sqlx::query(
                "INSERT OR IGNORE INTO tg_history_items (
                    external_id, channel_key, channel_label, msg_id, title, search_text,
                    provider, share_url, receive_code, detail_url, published_at,
                    tmdb_id, imdb_id, douban_id, item_json, indexed_at
                 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
            )
            .bind(ext_id)
            .bind(ck)
            .bind(cl)
            .bind(msg_id)
            .bind(&it.title)
            .bind(&search_text)
            .bind(&prov)
            .bind(&it.download_url)
            .bind(&it.receive_code)
            .bind(&it.detail_url)
            .bind(it.published_at)
            .bind(it.tmdb_id)
            .bind(&imdb)
            .bind(douban)
            .bind(&raw_json)
            .bind(now)
            .execute(&mut *tx)
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;

            if res.rows_affected() > 0 {
                inserted += 1;
            } else {
                sqlx::query(
                    "UPDATE tg_history_items SET
                        channel_key = ?,
                        channel_label = ?,
                        msg_id = CASE WHEN ? > 0 THEN ? ELSE msg_id END,
                        title = ?,
                        search_text = ?,
                        provider = ?,
                        share_url = ?,
                        receive_code = CASE WHEN ? != '' THEN ? ELSE receive_code END,
                        detail_url = CASE WHEN ? != '' THEN ? ELSE detail_url END,
                        published_at = CASE WHEN ? > 0 THEN ? ELSE published_at END,
                        tmdb_id = CASE WHEN ? > 0 THEN ? ELSE tmdb_id END,
                        imdb_id = CASE WHEN ? != '' THEN ? ELSE imdb_id END,
                        douban_id = CASE WHEN ? != '' THEN ? ELSE douban_id END,
                        item_json = ?,
                        indexed_at = ?
                     WHERE external_id = ?",
                )
                .bind(ck)
                .bind(cl)
                .bind(msg_id)
                .bind(msg_id)
                .bind(&it.title)
                .bind(&search_text)
                .bind(&prov)
                .bind(&it.download_url)
                .bind(&it.receive_code)
                .bind(&it.receive_code)
                .bind(&it.detail_url)
                .bind(&it.detail_url)
                .bind(it.published_at)
                .bind(it.published_at)
                .bind(it.tmdb_id)
                .bind(it.tmdb_id)
                .bind(&imdb)
                .bind(&imdb)
                .bind(douban)
                .bind(douban)
                .bind(&raw_json)
                .bind(now)
                .bind(ext_id)
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Database(e.to_string()))?;
            }
        }
        tx.commit()
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
        Ok(inserted)
    }

    /// Search local SQLite + FTS5 history index in milliseconds.
    pub async fn search(&self, opts: &TgHistorySearchOptions) -> Result<Vec<SourceItem>> {
        let limit = if opts.limit == 0 {
            40
        } else {
            opts.limit.min(200)
        };
        let mut results: HashMap<String, (SourceItem, i32)> = HashMap::new();

        let allowed_channels: HashSet<String> = if opts.include_all_channels {
            HashSet::new()
        } else {
            opts.channel_keys
                .iter()
                .map(|s| s.trim().to_owned())
                .filter(|s| !s.is_empty())
                .collect()
        };
        let allowed_providers: HashSet<String> = opts
            .providers
            .iter()
            .map(|s| s.trim().to_ascii_lowercase())
            .filter(|s| !s.is_empty())
            .collect();

        let filter_row = |ch_key: &str, prov: &str| -> bool {
            if !allowed_channels.is_empty() && !allowed_channels.contains(ch_key) {
                return false;
            }
            if !allowed_providers.is_empty() && !allowed_providers.contains(prov) {
                return false;
            }
            true
        };

        // 1. Exact media ID match (TMDB / IMDb / Douban)
        if opts.tmdb_id > 0 || !opts.imdb_id.trim().is_empty() || !opts.douban_id.trim().is_empty()
        {
            let rows = sqlx::query(
                "SELECT external_id, channel_key, provider, item_json FROM tg_history_items
                 WHERE (? > 0 AND tmdb_id = ?)
                    OR (? != '' AND imdb_id = ?)
                    OR (? != '' AND douban_id = ?)
                 ORDER BY published_at DESC LIMIT ?",
            )
            .bind(opts.tmdb_id)
            .bind(opts.tmdb_id)
            .bind(opts.imdb_id.trim().to_ascii_lowercase())
            .bind(opts.imdb_id.trim().to_ascii_lowercase())
            .bind(opts.douban_id.trim())
            .bind(opts.douban_id.trim())
            .bind((limit * 2) as i64)
            .fetch_all(&self.pool)
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
            for row in rows {
                let ext: String = row.get(0);
                let ck: String = row.get(1);
                let prov: String = row.get(2);
                let json_str: String = row.get(3);
                if !filter_row(&ck, &prov) {
                    continue;
                }
                if let Ok(item) = serde_json::from_str::<SourceItem>(&json_str) {
                    results.insert(ext, (item, 100));
                }
            }
        }

        // 2. Query variants using FTS5 trigram (>= 3 chars) or LIKE fallback
        let variants = build_query_variants(&opts.query);
        for (idx, v) in variants.iter().enumerate() {
            let norm = normalize_search_text(v);
            if norm.is_empty() {
                continue;
            }
            let boost = (80 - (idx as i32) * 15).max(20);
            let rows = if self.fts_enabled && norm.chars().count() >= 3 {
                let fts_q = format!("\"{}\"", norm.replace('"', "\"\""));
                sqlx::query(
                    "SELECT external_id, channel_key, provider, item_json FROM tg_history_items
                     WHERE rowid IN (SELECT rowid FROM tg_history_fts WHERE tg_history_fts MATCH ?)
                     ORDER BY published_at DESC LIMIT ?",
                )
                .bind(fts_q)
                .bind((limit * 2) as i64)
                .fetch_all(&self.pool)
                .await
                .map_err(|e| HexError::Database(e.to_string()))?
            } else {
                let like_pat = format!("%{}%", escape_like(&norm));
                sqlx::query(
                    "SELECT external_id, channel_key, provider, item_json FROM tg_history_items
                     WHERE search_text LIKE ? ESCAPE '\\'
                     ORDER BY published_at DESC LIMIT ?",
                )
                .bind(like_pat)
                .bind((limit * 2) as i64)
                .fetch_all(&self.pool)
                .await
                .map_err(|e| HexError::Database(e.to_string()))?
            };

            for row in rows {
                let ext: String = row.get(0);
                let ck: String = row.get(1);
                let prov: String = row.get(2);
                let json_str: String = row.get(3);
                if !filter_row(&ck, &prov) {
                    continue;
                }
                if results.get(&ext).is_some_and(|(_, sc)| *sc >= boost + 10) {
                    continue;
                }
                if let Ok(item) = serde_json::from_str::<SourceItem>(&json_str) {
                    results.insert(ext, (item, boost + 10));
                }
            }

            if results.len() >= limit * 2 && idx >= 1 {
                break;
            }
        }

        // 3. No constraints -> newest indexed items
        if variants.is_empty()
            && opts.tmdb_id <= 0
            && opts.imdb_id.trim().is_empty()
            && opts.douban_id.trim().is_empty()
        {
            let rows = sqlx::query(
                "SELECT external_id, channel_key, provider, item_json FROM tg_history_items
                 ORDER BY published_at DESC LIMIT ?",
            )
            .bind((limit * 2) as i64)
            .fetch_all(&self.pool)
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
            for row in rows {
                let ext: String = row.get(0);
                let ck: String = row.get(1);
                let prov: String = row.get(2);
                let json_str: String = row.get(3);
                if !filter_row(&ck, &prov) {
                    continue;
                }
                if let Ok(item) = serde_json::from_str::<SourceItem>(&json_str) {
                    results.insert(ext, (item, 10));
                }
            }
        }

        let mut ranked: Vec<(SourceItem, i32)> = results.into_values().collect();
        ranked.sort_by(|a, b| {
            b.1.cmp(&a.1)
                .then_with(|| b.0.published_at.cmp(&a.0.published_at))
        });
        ranked.truncate(limit);
        Ok(ranked.into_iter().map(|(it, _)| it).collect())
    }

    pub async fn get_cursor(&self, channel_key: &str) -> Result<Option<TgChannelCursor>> {
        let row = sqlx::query(
            "SELECT channel_key, channel_label, oldest_msg_id, newest_msg_id,
                    scanned_messages, exhausted, last_backfill_at, last_error
             FROM tg_channel_cursors WHERE channel_key = ?",
        )
        .bind(channel_key.trim())
        .fetch_optional(&self.pool)
        .await
        .map_err(|e| HexError::Database(e.to_string()))?;

        Ok(row.map(|r| TgChannelCursor {
            channel_key: r.get(0),
            channel_label: r.get(1),
            oldest_msg_id: r.get(2),
            newest_msg_id: r.get(3),
            scanned_messages: r.get(4),
            indexed_items: 0,
            exhausted: r.get::<i64, _>(5) != 0,
            last_backfill_at: r.get(6),
            last_error: r.get(7),
        }))
    }

    pub async fn update_cursor(&self, upd: &TgCursorUpdate) -> Result<()> {
        let key = upd.channel_key.trim();
        if key.is_empty() {
            return Ok(());
        }
        let mut tx = self.begin_immediate().await?;
        let existing_row = sqlx::query(
            "SELECT channel_label, oldest_msg_id, newest_msg_id,
                    scanned_messages, exhausted, last_backfill_at, last_error
             FROM tg_channel_cursors WHERE channel_key = ?",
        )
        .bind(key)
        .fetch_optional(&mut *tx)
        .await
        .map_err(|e| HexError::Database(e.to_string()))?;

        let (old_label, old_min, old_max, old_scanned, old_exhausted, old_last_at, old_err) =
            match existing_row {
                Some(r) => (
                    r.get::<String, _>(0),
                    r.get::<i64, _>(1),
                    r.get::<i64, _>(2),
                    r.get::<i64, _>(3),
                    r.get::<i64, _>(4) != 0,
                    r.get::<i64, _>(5),
                    r.get::<String, _>(6),
                ),
                None => (String::new(), 0, 0, 0, false, 0, String::new()),
            };

        let label = if !upd.channel_label.trim().is_empty() {
            upd.channel_label.trim().to_owned()
        } else if !old_label.is_empty() {
            old_label
        } else {
            key.to_owned()
        };
        let new_min = if upd.oldest_msg_id > 0 && (old_min == 0 || upd.oldest_msg_id < old_min) {
            upd.oldest_msg_id
        } else {
            old_min
        };
        let new_max = if upd.newest_msg_id > old_max {
            upd.newest_msg_id
        } else {
            old_max
        };
        let new_scanned = old_scanned + upd.scanned_delta.max(0);
        let new_exhausted = if old_exhausted || upd.exhausted {
            1_i64
        } else {
            0_i64
        };
        let new_last_at = if upd.mark_backfill_run {
            if upd.last_backfill_at > 0 {
                upd.last_backfill_at
            } else {
                Utc::now().timestamp()
            }
        } else {
            old_last_at
        };
        let new_err = if !upd.mark_backfill_run && !upd.clear_error && upd.last_error.is_empty() {
            old_err
        } else {
            upd.last_error.clone()
        };

        sqlx::query(
            "INSERT INTO tg_channel_cursors (
                channel_key, channel_label, oldest_msg_id, newest_msg_id,
                scanned_messages, exhausted, last_backfill_at, last_error
             ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
             ON CONFLICT(channel_key) DO UPDATE SET
                channel_label = excluded.channel_label,
                oldest_msg_id = excluded.oldest_msg_id,
                newest_msg_id = excluded.newest_msg_id,
                scanned_messages = excluded.scanned_messages,
                exhausted = excluded.exhausted,
                last_backfill_at = excluded.last_backfill_at,
                last_error = excluded.last_error",
        )
        .bind(key)
        .bind(label)
        .bind(new_min)
        .bind(new_max)
        .bind(new_scanned)
        .bind(new_exhausted)
        .bind(new_last_at)
        .bind(new_err)
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Database(e.to_string()))?;

        tx.commit()
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
        Ok(())
    }

    pub async fn reset_cursors(&self) -> Result<()> {
        let mut tx = self.begin_immediate().await?;
        sqlx::query(
            "UPDATE tg_channel_cursors SET oldest_msg_id = 0, exhausted = 0, last_error = ''",
        )
        .execute(&mut *tx)
        .await
        .map_err(|e| HexError::Database(e.to_string()))?;
        tx.commit()
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
        Ok(())
    }

    pub async fn stats(&self) -> Result<TgHistoryStats> {
        let row = sqlx::query(
            "SELECT COUNT(*), COUNT(DISTINCT channel_key),
                    COALESCE(MIN(CASE WHEN published_at > 0 THEN published_at END), 0),
                    COALESCE(MAX(published_at), 0)
             FROM tg_history_items",
        )
        .fetch_one(&self.pool)
        .await
        .map_err(|e| HexError::Database(e.to_string()))?;

        let mut provider_counts = BTreeMap::new();
        let p_rows = sqlx::query("SELECT provider, COUNT(*) FROM tg_history_items GROUP BY provider")
            .fetch_all(&self.pool)
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
        for pr in p_rows {
            let p: String = pr.get(0);
            let cnt: i64 = pr.get(1);
            if !p.is_empty() {
                provider_counts.insert(p, cnt);
            }
        }

        let mut item_counts: HashMap<String, (String, i64)> = HashMap::new();
        let c_rows = sqlx::query(
            "SELECT channel_key, MAX(channel_label), COUNT(*) FROM tg_history_items GROUP BY channel_key",
        )
        .fetch_all(&self.pool)
        .await
        .map_err(|e| HexError::Database(e.to_string()))?;
        for cr in c_rows {
            item_counts.insert(cr.get(0), (cr.get(1), cr.get(2)));
        }

        let mut cursor_map: HashMap<String, TgChannelCursor> = HashMap::new();
        let cur_rows = sqlx::query(
            "SELECT channel_key, channel_label, oldest_msg_id, newest_msg_id,
                    scanned_messages, exhausted, last_backfill_at, last_error
             FROM tg_channel_cursors",
        )
        .fetch_all(&self.pool)
        .await
        .map_err(|e| HexError::Database(e.to_string()))?;
        for r in cur_rows {
            let ck: String = r.get(0);
            let cnt = item_counts.get(&ck).map(|(_, c)| *c).unwrap_or(0);
            cursor_map.insert(
                ck.clone(),
                TgChannelCursor {
                    channel_key: ck,
                    channel_label: r.get(1),
                    oldest_msg_id: r.get(2),
                    newest_msg_id: r.get(3),
                    scanned_messages: r.get(4),
                    indexed_items: cnt,
                    exhausted: r.get::<i64, _>(5) != 0,
                    last_backfill_at: r.get(6),
                    last_error: r.get(7),
                },
            );
        }
        for (ck, (cl, cnt)) in item_counts {
            cursor_map.entry(ck.clone()).or_insert_with(|| TgChannelCursor {
                channel_key: ck,
                channel_label: cl,
                indexed_items: cnt,
                ..Default::default()
            });
        }
        let mut channels: Vec<TgChannelCursor> = cursor_map.into_values().collect();
        channels.sort_by(|a, b| {
            b.indexed_items
                .cmp(&a.indexed_items)
                .then_with(|| a.channel_label.cmp(&b.channel_label))
        });

        Ok(TgHistoryStats {
            db_path: self.db_path.clone(),
            total_items: row.get(0),
            total_channels: row.get(1),
            fts_enabled: self.fts_enabled,
            provider_counts,
            oldest_published_at: row.get(2),
            newest_published_at: row.get(3),
            channels,
        })
    }

    pub async fn clear(&self) -> Result<u64> {
        self.clear_channels(&[]).await
    }

    /// Clear indexed items and cursors for the given `channel_keys` (or ALL channels when empty)
    /// atomically inside a `BEGIN IMMEDIATE` transaction.
    pub async fn clear_channels(&self, channel_keys: &[String]) -> Result<u64> {
        let mut tx = self.begin_immediate().await?;
        let removed = if channel_keys.is_empty() {
            let res = sqlx::query("DELETE FROM tg_history_items")
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Database(e.to_string()))?;
            sqlx::query("DELETE FROM tg_channel_cursors")
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Database(e.to_string()))?;
            res.rows_affected()
        } else {
            let mut total = 0u64;
            for ck in channel_keys {
                let k = ck.trim();
                if k.is_empty() {
                    continue;
                }
                let res = sqlx::query("DELETE FROM tg_history_items WHERE channel_key = ?")
                    .bind(k)
                    .execute(&mut *tx)
                    .await
                    .map_err(|e| HexError::Database(e.to_string()))?;
                total += res.rows_affected();
                sqlx::query("DELETE FROM tg_channel_cursors WHERE channel_key = ?")
                    .bind(k)
                    .execute(&mut *tx)
                    .await
                    .map_err(|e| HexError::Database(e.to_string()))?;
            }
            total
        };
        tx.commit()
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
        Ok(removed)
    }

    /// Rebuild the SQLite FTS5 trigram index inside a `BEGIN IMMEDIATE` transaction and return
    /// the total number of indexed history items.
    pub async fn rebuild_fts(&self) -> Result<usize> {
        let mut tx = self.begin_immediate().await?;
        if self.fts_enabled {
            sqlx::query("INSERT INTO tg_history_fts(tg_history_fts) VALUES('rebuild')")
                .execute(&mut *tx)
                .await
                .map_err(|e| HexError::Database(format!("rebuild tg FTS5 index: {e}")))?;
        }
        let count: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM tg_history_items")
            .fetch_one(&mut *tx)
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
        tx.commit()
            .await
            .map_err(|e| HexError::Database(e.to_string()))?;
        Ok(count.max(0) as usize)
    }
}

pub fn extract_msg_id_from_detail_url(detail_url: &str) -> i64 {
    re_detail_msg_id()
        .captures(detail_url.trim())
        .and_then(|c| c[1].parse::<i64>().ok())
        .unwrap_or(0)
}

fn build_item_search_text(item: &SourceItem, channel_label: &str) -> String {
    let mut parts = vec![
        item.title.clone(),
        item.subtitle.clone(),
        channel_label.to_owned(),
        item.imdb_id.clone(),
        item.douban_id.clone(),
    ];
    if item.tmdb_id > 0 {
        parts.push(format!("tmdb{}", item.tmdb_id));
    }
    normalize_search_text(&parts.join(" "))
}

/// Fold full-width characters, lowercase text, and strip punctuation noise for resilient CJK/Latin search.
pub fn normalize_search_text(raw: &str) -> String {
    if raw.trim().is_empty() {
        return String::new();
    }
    let mut out = String::with_capacity(raw.len());
    let mut last_space = true;
    for mut ch in raw.chars() {
        if ('\u{FF01}'..='\u{FF5E}').contains(&ch) {
            if let Some(hw) = char::from_u32((ch as u32) - 0xFEE0) {
                ch = hw;
            }
        } else if ch == '\u{3000}' {
            ch = ' ';
        }
        if ch.is_alphanumeric() {
            for lc in ch.to_lowercase() {
                out.push(lc);
            }
            last_space = false;
        } else if !last_space {
            out.push(' ');
            last_space = true;
        }
    }
    out.trim().to_owned()
}

/// Produce fallback query variants stripping trailing season/episode/year/subtitle noise.
pub fn build_query_variants(raw: &str) -> Vec<String> {
    let q = raw.trim();
    if q.is_empty() {
        return Vec::new();
    }
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    let mut add = |cand: &str| {
        let c = cand.trim();
        if c.is_empty() {
            return;
        }
        let key = normalize_search_text(c);
        if !key.is_empty() && seen.insert(key) {
            out.push(c.to_owned());
        }
    };
    add(q);

    let stripped = re_season_ep_suffix().replace_all(q, " ");
    let stripped = re_year_suffix().replace(&stripped, "");
    let stripped = stripped.trim();
    if stripped.chars().count() >= 2 {
        add(stripped);
    }
    if let Some((head, _)) = re_subtitle_split().split(stripped).next().map(|h| (h, ())) {
        let h = head.trim();
        if h != stripped && h.chars().count() >= 2 {
            add(h);
        }
    }
    out
}

fn escape_like(s: &str) -> String {
    s.replace('\\', "\\\\")
        .replace('%', "\\%")
        .replace('_', "\\_")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn fts5_history_index_upserts_searches_and_tracks_cursors() {
        let idx = TgHistoryIndex::open_in_memory().await.unwrap();
        assert!(idx.fts_enabled());

        let items = [
            SourceItem {
                external_id: "tg-1".into(),
                source_kind: "cloud_share".into(),
                provider: "115".into(),
                title: "庆余年：第二季 2160p 杜比视界".into(),
                subtitle: "全36集 · tg:@Lsp115".into(),
                detail_url: "https://t.me/Lsp115/1001".into(),
                download_url: "https://115cdn.com/s/sw3qyn2?password=abcd".into(),
                receive_code: "abcd".into(),
                tmdb_id: 95909,
                imdb_id: "tt11306126".into(),
                published_at: 1_740_000_000,
                ..Default::default()
            },
            SourceItem {
                external_id: "tg-2".into(),
                source_kind: "cloud_share".into(),
                provider: "quark".into(),
                title: "Dune Part Two (2024) 2160p HDR".into(),
                subtitle: "沙丘2 · tg:@Quark_Movies".into(),
                detail_url: "https://t.me/Quark_Movies/500".into(),
                download_url: "https://pan.quark.cn/s/dune2".into(),
                imdb_id: "tt15239678".into(),
                published_at: 1_740_100_000,
                ..Default::default()
            },
        ];

        let inserted = idx.upsert_items("Lsp115", "@Lsp115", &items[..1]).await.unwrap();
        assert_eq!(inserted, 1);
        idx.upsert_items("Quark_Movies", "@Quark_Movies", &items[1..])
            .await
            .unwrap();

        // Search by Chinese keyword via FTS5 trigram
        let hits = idx
            .search(&TgHistorySearchOptions {
                query: "庆余年 S02".into(),
                include_all_channels: true,
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(hits.len(), 1);
        assert_eq!(hits[0].external_id, "tg-1");

        // Search by exact IMDb ID
        let imdb_hits = idx
            .search(&TgHistorySearchOptions {
                imdb_id: "tt15239678".into(),
                include_all_channels: true,
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(imdb_hits.len(), 1);
        assert_eq!(imdb_hits[0].provider, "quark");

        // Cursor tracking
        idx.update_cursor(&TgCursorUpdate {
            channel_key: "Lsp115".into(),
            channel_label: "@Lsp115".into(),
            oldest_msg_id: 900,
            newest_msg_id: 1001,
            scanned_delta: 20,
            mark_backfill_run: true,
            ..Default::default()
        })
        .await
        .unwrap();

        let stats = idx.stats().await.unwrap();
        assert_eq!(stats.total_items, 2);
        assert_eq!(stats.total_channels, 2);
        assert_eq!(stats.provider_counts.get("115"), Some(&1));

        let cur = idx.get_cursor("Lsp115").await.unwrap().unwrap();
        assert_eq!(cur.oldest_msg_id, 900);
        assert_eq!(cur.newest_msg_id, 1001);
        assert_eq!(cur.scanned_messages, 20);

        // Rebuild FTS5 inside BEGIN IMMEDIATE
        let rebuilt = idx.rebuild_fts().await.unwrap();
        assert_eq!(rebuilt, 2);

        // Scoped channel clear only removes the specified channel
        let removed = idx.clear_channels(&["Quark_Movies".into()]).await.unwrap();
        assert_eq!(removed, 1);
        assert_eq!(idx.stats().await.unwrap().total_items, 1);
    }

    #[tokio::test]
    async fn concurrent_reads_and_writes_succeed_without_sqlite_busy_using_begin_immediate() {
        let dir = std::env::temp_dir().join(format!(
            "hexgate_tg_idx_imm_{}_{}",
            std::process::id(),
            Utc::now().timestamp_nanos_opt().unwrap_or(0)
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let store = std::sync::Arc::new(TgIndexStore::open(&dir).await.unwrap());

        let mut handles = Vec::new();
        for worker in 0..6 {
            let st = store.clone();
            handles.push(tokio::spawn(async move {
                for i in 0..10 {
                    let item = SourceItem {
                        external_id: format!("w{worker}-i{i}"),
                        source_kind: "cloud_share".into(),
                        provider: "115".into(),
                        title: format!("并发测试电影 Worker{worker} Ep{i} 4K"),
                        download_url: format!("https://115cdn.com/s/sw3w{worker}i{i}"),
                        published_at: 1_740_000_000 + (worker * 100 + i) as i64,
                        ..Default::default()
                    };
                    st.upsert_items(&format!("ch{worker}"), &format!("@ch{worker}"), &[item])
                        .await
                        .unwrap();
                    st.update_cursor(&TgCursorUpdate {
                        channel_key: format!("ch{worker}"),
                        channel_label: format!("@ch{worker}"),
                        newest_msg_id: (i + 1) as i64,
                        scanned_delta: 1,
                        ..Default::default()
                    })
                    .await
                    .unwrap();
                    let _ = st
                        .search(&TgHistorySearchOptions {
                            query: "并发测试".into(),
                            include_all_channels: true,
                            limit: 10,
                            ..Default::default()
                        })
                        .await
                        .unwrap();
                }
            }));
        }
        for h in handles {
            h.await.unwrap();
        }
        let stats = store.stats().await.unwrap();
        assert_eq!(stats.total_items, 60);
        assert_eq!(stats.total_channels, 6);
        let _ = std::fs::remove_dir_all(&dir);
    }
}
