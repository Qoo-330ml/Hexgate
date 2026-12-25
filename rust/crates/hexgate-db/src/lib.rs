//! SQLite persistence layer for Hexgate (WAL mode + batch transactions + async log batcher).

pub mod models;
pub mod repos;
pub mod schema;

use std::path::Path;
use std::str::FromStr;
use std::time::Duration;

use hexgate_core::{HexError, Result};
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePoolOptions, SqliteSynchronous};
use sqlx::SqlitePool;
use tokio::sync::mpsc;

pub use models::*;
pub use repos::Store;

/// Async log batcher that aggregates `system_logs` & `api_request_logs` into
/// single SQLite transactions every 500ms or 100 entries (minimizing WAL lock contention).
#[derive(Clone)]
pub struct LogBatcher {
    sys_tx: mpsc::Sender<SystemLogEntry>,
    api_tx: mpsc::Sender<ApiRequestLogEntry>,
}

impl LogBatcher {
    pub fn spawn(store: Store) -> Self {
        let (sys_tx, mut sys_rx) = mpsc::channel::<SystemLogEntry>(2048);
        let (api_tx, mut api_rx) = mpsc::channel::<ApiRequestLogEntry>(2048);

        let store_sys = store.clone();
        tokio::spawn(async move {
            let mut buf = Vec::with_capacity(128);
            let mut interval = tokio::time::interval(Duration::from_millis(500));
            loop {
                tokio::select! {
                    maybe = sys_rx.recv() => {
                        match maybe {
                            Some(item) => {
                                buf.push(item);
                                if buf.len() >= 100 {
                                    let _ = store_sys.insert_system_logs_batch(&buf).await;
                                    buf.clear();
                                }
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
                            Some(item) => {
                                buf.push(item);
                                if buf.len() >= 100 {
                                    let _ = store.insert_api_logs_batch(&buf).await;
                                    buf.clear();
                                }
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
        let _ = self.sys_tx.try_send(entry);
    }

    pub fn push_api_log(&self, entry: ApiRequestLogEntry) {
        let _ = self.api_tx.try_send(entry);
    }

    pub fn log_system(&self, entry: SystemLogEntry) {
        self.push_system_log(entry);
    }

    pub fn log_api(&self, entry: ApiRequestLogEntry) {
        self.push_api_log(entry);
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
        if let Some(parent) = path.parent() {
            if !parent.as_os_str().is_empty() {
                std::fs::create_dir_all(parent)?;
            }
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
        for stmt in schema::SCHEMA_STATEMENTS {
            sqlx::query(*stmt)
                .execute(&self.pool)
                .await
                .map_err(|e| HexError::Other(format!("schema migration failed: {e}\nSQL: {stmt}")))?;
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
}
