//! Unified File Manager & Pending Deletion Recycle Bin across all registered cloud drivers.

use std::collections::{BTreeMap, HashMap};
use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::{Duration as ChronoDuration, Utc};
use dashmap::DashMap;
use hexgate_core::{HexError, Result, SpaceInfo, StorageDriver, VfsFile, VfsKind};
use hexgate_db::{PendingDeletionRow, Store};
use hexgate_drivers::DriverRegistry;
use tracing::warn;

const LIST_CACHE_TTL: Duration = Duration::from_secs(60);
const LIST_CACHE_MAX_ENTRIES: usize = 512;
const PURGE_BATCH_CHUNK: usize = 50;
const PURGE_CIRCUIT_BREAKER_FILES: usize = 50;
const PURGE_CIRCUIT_BREAKER_BYTES: i64 = 200 * 1024 * 1024 * 1024; // 200 GiB

#[derive(Clone)]
pub struct FileManagerService {
    drivers: DriverRegistry,
    store: Store,
    list_cache: Arc<DashMap<String, (Vec<VfsFile>, Instant)>>,
}

impl FileManagerService {
    pub fn new(drivers: DriverRegistry, store: Store) -> Self {
        Self {
            drivers,
            store,
            list_cache: Arc::new(DashMap::new()),
        }
    }

    fn resolve_driver(&self, storage_name: &str) -> Result<Arc<dyn StorageDriver>> {
        if storage_name.trim().is_empty() {
            self.drivers
                .default_115()
                .ok_or_else(|| HexError::NotFound("no default storage driver configured".into()))
        } else {
            self.drivers
                .get(storage_name)
                .ok_or_else(|| HexError::NotFound(format!("storage not found: {storage_name}")))
        }
    }

    async fn resolve_target_dir_id(
        &self,
        driver: &Arc<dyn StorageDriver>,
        target_dir: &str,
    ) -> Result<String> {
        let trimmed = target_dir.trim();
        if trimmed.is_empty() || trimmed == "/" {
            return Ok(match driver.kind() {
                VfsKind::Local | VfsKind::WebDav => "/".to_owned(),
                _ => "0".to_owned(),
            });
        }
        if trimmed.starts_with('/') {
            let norm = hexgate_core::normalize_cloud_path(trimmed);
            return Ok(driver.get_dir_by_path(&norm).await?.id);
        }
        Ok(trimmed.to_owned())
    }

    fn cache_storage_prefix(storage: &str) -> String {
        let s = storage.trim();
        if s.is_empty() {
            "default|".to_owned()
        } else {
            format!("{s}|")
        }
    }

    fn invalidate_storage_cache(&self, storage: &str) {
        let prefix = Self::cache_storage_prefix(storage);
        self.list_cache
            .retain(|k, _| !k.starts_with(&prefix) && !k.starts_with("default|"));
    }

    pub async fn list(&self, storage: &str, path: &str) -> Result<Vec<VfsFile>> {
        self.list_with_refresh(storage, path, false).await
    }

    pub async fn list_with_refresh(
        &self,
        storage: &str,
        path: &str,
        refresh: bool,
    ) -> Result<Vec<VfsFile>> {
        let trimmed_path = path.trim();
        let norm_key = if trimmed_path.is_empty() || trimmed_path == "/" {
            "/".to_owned()
        } else if trimmed_path.starts_with('/') {
            hexgate_core::normalize_cloud_path(trimmed_path)
        } else {
            trimmed_path.to_owned()
        };
        let cache_key = format!("{}{}", Self::cache_storage_prefix(storage), norm_key);

        if !refresh
            && let Some(hit) = self.list_cache.get(&cache_key)
            && hit.1.elapsed() < LIST_CACHE_TTL
        {
            return Ok(hit.0.clone());
        }

        let driver = self.resolve_driver(storage)?;
        let dir_id = if norm_key == "/" {
            driver.get_dir_by_path("/").await?.id
        } else if norm_key.starts_with('/') {
            driver.get_dir_by_path(&norm_key).await?.id
        } else {
            norm_key
        };
        let entries = driver.list_dir(&dir_id).await?;

        if self.list_cache.len() >= LIST_CACHE_MAX_ENTRIES {
            self.list_cache
                .retain(|_, (_, ts)| ts.elapsed() < LIST_CACHE_TTL);
            if self.list_cache.len() >= LIST_CACHE_MAX_ENTRIES {
                self.list_cache.clear();
            }
        }
        self.list_cache
            .insert(cache_key, (entries.clone(), Instant::now()));
        Ok(entries)
    }

    pub async fn stat(&self, storage: &str, path: &str) -> Result<VfsFile> {
        let driver = self.resolve_driver(storage)?;
        driver.get_dir_by_path(path).await
    }

    pub async fn mkdir(&self, storage: &str, path: &str) -> Result<String> {
        let driver = self.resolve_driver(storage)?;
        let norm = hexgate_core::normalize_cloud_path(path);
        let trimmed = norm.trim_end_matches('/');
        let (parent_path, name) = match trimmed.rsplit_once('/') {
            Some(("", n)) => ("/", n),
            Some((p, n)) => (p, n),
            None => ("/", trimmed),
        };
        let parent_id = driver.get_dir_by_path(parent_path).await?.id;
        let id = driver.mkdir(&parent_id, name).await?;
        self.invalidate_storage_cache(storage);
        Ok(id)
    }

    pub async fn rename(&self, storage: &str, file_id: &str, new_name: &str) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let mut map = HashMap::with_capacity(1);
        map.insert(file_id.to_owned(), new_name.to_owned());
        driver.batch_rename(&map).await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    pub async fn move_files(
        &self,
        storage: &str,
        file_ids: &[String],
        target_dir_id: &str,
    ) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let resolved_dir = self.resolve_target_dir_id(&driver, target_dir_id).await?;
        driver.move_files(&resolved_dir, file_ids).await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    pub async fn copy_files(
        &self,
        storage: &str,
        file_ids: &[String],
        target_dir_id: &str,
    ) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let resolved_dir = self.resolve_target_dir_id(&driver, target_dir_id).await?;
        driver.copy_files(&resolved_dir, file_ids).await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    pub async fn delete_immediate(&self, storage: &str, file_ids: &[String]) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        driver.delete_files(file_ids).await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    /// Queue a safe delayed deletion (default 24h cooling period) instead of immediate irreversible removal.
    #[allow(clippy::too_many_arguments)]
    pub async fn schedule_deletion(
        &self,
        storage: &str,
        remote_file_id: &str,
        remote_path: &str,
        local_path: &str,
        size_bytes: i64,
        reason: &str,
        delay_hours: i64,
    ) -> Result<i64> {
        let purge_after = (Utc::now() + ChronoDuration::hours(delay_hours.max(1))).to_rfc3339();
        let row = PendingDeletionRow {
            id: 0,
            source: "filemanager".into(),
            driver_name: storage.to_owned(),
            remote_file_id: remote_file_id.to_owned(),
            remote_path: remote_path.to_owned(),
            local_path: local_path.to_owned(),
            size_bytes,
            reason: reason.to_owned(),
            status: "pending".into(),
            purge_after,
            error_message: String::new(),
            created_at: String::new(),
            updated_at: String::new(),
        };
        self.store.enqueue_pending_deletion(&row).await
    }

    /// Execute due pending deletions safely:
    /// - Circuit breaker: refuses automatic purge when batch exceeds 50 files or 200 GiB
    /// - Groups by driver and batches up to 50 remote file IDs per `delete_files` call
    /// - Marks missing/unresolvable drivers as `"failed"` (never silently `"purged"`)
    /// - Aborts remaining batches for a driver on rate-limit/risk/auth errors
    pub async fn purge_due_deletions(&self, limit: i64) -> Result<usize> {
        let due = self.store.list_due_pending_deletions(limit).await?;
        if due.is_empty() {
            return Ok(0);
        }

        let total_files = due.len();
        let total_bytes: i64 = due.iter().map(|r| r.size_bytes.max(0)).sum();
        if total_files > PURGE_CIRCUIT_BREAKER_FILES || total_bytes > PURGE_CIRCUIT_BREAKER_BYTES {
            warn!(
                total_files,
                total_bytes,
                max_files = PURGE_CIRCUIT_BREAKER_FILES,
                max_bytes = PURGE_CIRCUIT_BREAKER_BYTES,
                "pending deletion batch exceeded safety circuit breaker; refusing automatic purge"
            );
            return Err(HexError::InvalidInput(format!(
                "pending deletion circuit breaker triggered ({total_files} files, {total_bytes} bytes)"
            )));
        }

        let mut grouped: BTreeMap<String, Vec<PendingDeletionRow>> = BTreeMap::new();
        for item in due {
            grouped
                .entry(item.driver_name.clone())
                .or_default()
                .push(item);
        }

        let mut purged = 0usize;
        for (driver_name, rows) in grouped {
            let (remote_rows, local_only_rows): (Vec<_>, Vec<_>) = rows
                .into_iter()
                .partition(|r| !r.remote_file_id.trim().is_empty());

            for item in local_only_rows {
                let mut err_msg = String::new();
                if !item.local_path.is_empty()
                    && let Err(e) = tokio::fs::remove_file(&item.local_path).await
                    && e.kind() != std::io::ErrorKind::NotFound
                {
                    err_msg = e.to_string();
                }
                let status = if err_msg.is_empty() {
                    purged += 1;
                    "purged"
                } else {
                    "failed"
                };
                let _ = self
                    .store
                    .update_pending_deletion_status(item.id, status, &err_msg)
                    .await;
            }

            if remote_rows.is_empty() {
                continue;
            }

            let driver = match self.resolve_driver(&driver_name) {
                Ok(d) => d,
                Err(e) => {
                    let msg = e.to_string();
                    for item in remote_rows {
                        let _ = self
                            .store
                            .update_pending_deletion_status(item.id, "failed", &msg)
                            .await;
                    }
                    continue;
                }
            };

            let mut any_remote_deleted = false;
            for chunk in remote_rows.chunks(PURGE_BATCH_CHUNK) {
                let ids: Vec<String> = chunk.iter().map(|r| r.remote_file_id.clone()).collect();
                match driver.delete_files(&ids).await {
                    Ok(()) => {
                        any_remote_deleted = true;
                        for item in chunk {
                            if !item.local_path.is_empty() {
                                let _ = tokio::fs::remove_file(&item.local_path).await;
                            }
                            purged += 1;
                            let _ = self
                                .store
                                .update_pending_deletion_status(item.id, "purged", "")
                                .await;
                        }
                    }
                    Err(e) => {
                        let msg = e.to_string();
                        for item in chunk {
                            let _ = self
                                .store
                                .update_pending_deletion_status(item.id, "failed", &msg)
                                .await;
                        }
                        if e.is_rate_limited_or_risk() || e.is_auth() {
                            warn!(
                                driver = %driver_name,
                                error = %msg,
                                "aborting remaining pending deletion batches after rate-limit/risk/auth"
                            );
                            break;
                        }
                    }
                }
            }
            if any_remote_deleted {
                self.invalidate_storage_cache(&driver_name);
            }
        }
        Ok(purged)
    }

    pub async fn restore_pending_deletion(&self, id: i64) -> Result<()> {
        let item = self
            .store
            .get_pending_deletion(id)
            .await?
            .ok_or_else(|| HexError::NotFound(format!("pending deletion {id} not found")))?;
        if item.status != "pending" {
            return Err(HexError::InvalidInput(format!(
                "cannot restore pending deletion in status {}",
                item.status
            )));
        }
        self.store
            .update_pending_deletion_status(id, "restored", "")
            .await
    }

    pub async fn purge_single_deletion(&self, id: i64) -> Result<()> {
        let item = self
            .store
            .get_pending_deletion(id)
            .await?
            .ok_or_else(|| HexError::NotFound(format!("pending deletion {id} not found")))?;
        let mut err_msg = String::new();
        if !item.remote_file_id.trim().is_empty() {
            match self.resolve_driver(&item.driver_name) {
                Ok(driver) => {
                    if let Err(e) = driver
                        .delete_files(std::slice::from_ref(&item.remote_file_id))
                        .await
                    {
                        err_msg = e.to_string();
                    } else {
                        self.invalidate_storage_cache(&item.driver_name);
                    }
                }
                Err(e) => {
                    err_msg = e.to_string();
                }
            }
        }
        if !item.local_path.is_empty() && err_msg.is_empty() {
            let _ = tokio::fs::remove_file(&item.local_path).await;
        }
        let status = if err_msg.is_empty() { "purged" } else { "failed" };
        self.store
            .update_pending_deletion_status(id, status, &err_msg)
            .await
    }

    pub async fn share_transfer(
        &self,
        storage: &str,
        share_code: &str,
        receive_code: &str,
        target_dir: &str,
    ) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let dir_id = self.resolve_target_dir_id(&driver, target_dir).await?;
        driver
            .receive_share(share_code, receive_code, &dir_id)
            .await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    pub async fn add_offline(
        &self,
        storage: &str,
        url: &str,
        target_dir_id: &str,
    ) -> Result<String> {
        let driver = self.resolve_driver(storage)?;
        let dir_id = self.resolve_target_dir_id(&driver, target_dir_id).await?;
        driver.add_offline_download(url, &dir_id).await
    }

    /// Submit multiple offline download URLs in a single batched call (e.g. up to 100/request on 115).
    pub async fn add_offline_batch(
        &self,
        storage: &str,
        urls: &[String],
        target_dir: &str,
    ) -> Result<Vec<String>> {
        let driver = self.resolve_driver(storage)?;
        let dir_id = self.resolve_target_dir_id(&driver, target_dir).await?;
        driver.add_offline_downloads(urls, &dir_id).await
    }

    pub async fn space_info(&self, storage: &str) -> Result<SpaceInfo> {
        let driver = self.resolve_driver(storage)?;
        driver.space_info().await
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::Path;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Mutex;

    use async_trait::async_trait;
    use hexgate_core::{BehaviorEvent, DownloadInfo, UploadOutcome};
    use hexgate_db::Database;

    struct MockFmDriver {
        list_calls: AtomicUsize,
        delete_batches: Mutex<Vec<Vec<String>>>,
        received_share_dirs: Mutex<Vec<String>>,
    }

    #[async_trait]
    impl StorageDriver for MockFmDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "mock115"
        }
        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            let id = match path {
                "/" => "0",
                "/Inbox" => "cid_inbox",
                _ => "cid_other",
            };
            Ok(VfsFile {
                id: id.into(),
                name: path.into(),
                path: path.into(),
                is_dir: true,
                ..Default::default()
            })
        }
        async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
            self.list_calls.fetch_add(1, Ordering::SeqCst);
            Ok(vec![VfsFile {
                id: "f1".into(),
                name: "movie.mkv".into(),
                ..Default::default()
            }])
        }
        async fn list_flat_tree(&self, _d: &str, _r: &str, _t: Option<u8>) -> Result<Vec<VfsFile>> {
            Ok(vec![])
        }
        async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
            unreachable!()
        }
        async fn mkdir(&self, _p: &str, _n: &str) -> Result<String> {
            Ok("cid_new".into())
        }
        async fn move_files(&self, _d: &str, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn batch_rename(&self, _r: &HashMap<String, String>) -> Result<()> {
            Ok(())
        }
        async fn delete_files(&self, ids: &[String]) -> Result<()> {
            self.delete_batches.lock().unwrap().push(ids.to_vec());
            Ok(())
        }
        async fn upload_file(&self, _l: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
            unreachable!()
        }
        async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
            Ok(vec![])
        }
        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
        async fn receive_share(&self, _sc: &str, _rc: &str, target_dir_id: &str) -> Result<()> {
            self.received_share_dirs
                .lock()
                .unwrap()
                .push(target_dir_id.to_owned());
            Ok(())
        }
    }

    #[tokio::test]
    async fn caches_directory_listing_and_resolves_share_target_path_to_cid() {
        let db = Database::open_in_memory().await.unwrap();
        let registry = DriverRegistry::new();
        let mock = Arc::new(MockFmDriver {
            list_calls: AtomicUsize::new(0),
            delete_batches: Mutex::new(Vec::new()),
            received_share_dirs: Mutex::new(Vec::new()),
        });
        registry.register("115", mock.clone());
        let fm = FileManagerService::new(registry, db.store());

        let _ = fm.list("115", "/Inbox").await.unwrap();
        let _ = fm.list("115", "/Inbox").await.unwrap();
        assert_eq!(mock.list_calls.load(Ordering::SeqCst), 1);

        let _ = fm.list_with_refresh("115", "/Inbox", true).await.unwrap();
        assert_eq!(mock.list_calls.load(Ordering::SeqCst), 2);

        fm.share_transfer("115", "sw123", "abcd", "/Inbox")
            .await
            .unwrap();
        assert_eq!(
            *mock.received_share_dirs.lock().unwrap(),
            vec!["cid_inbox".to_owned()]
        );
    }

    #[tokio::test]
    async fn purge_batches_remote_deletes_marks_missing_driver_failed_and_enforces_breaker() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let registry = DriverRegistry::new();
        let mock = Arc::new(MockFmDriver {
            list_calls: AtomicUsize::new(0),
            delete_batches: Mutex::new(Vec::new()),
            received_share_dirs: Mutex::new(Vec::new()),
        });
        registry.register("115", mock.clone());
        let fm = FileManagerService::new(registry, store.clone());

        let past = (Utc::now() - ChronoDuration::hours(2)).to_rfc3339();
        for i in 1..=3 {
            store
                .enqueue_pending_deletion(&PendingDeletionRow {
                    id: 0,
                    source: "test".into(),
                    driver_name: "115".into(),
                    remote_file_id: format!("fid_{i}"),
                    remote_path: format!("/a_{i}.mkv"),
                    local_path: String::new(),
                    size_bytes: 1024,
                    reason: "test".into(),
                    status: "pending".into(),
                    purge_after: past.clone(),
                    error_message: String::new(),
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await
                .unwrap();
        }
        let missing_id = store
            .enqueue_pending_deletion(&PendingDeletionRow {
                id: 0,
                source: "test".into(),
                driver_name: "nonexistent".into(),
                remote_file_id: "fid_missing".into(),
                remote_path: "/ghost.mkv".into(),
                local_path: String::new(),
                size_bytes: 1024,
                reason: "test".into(),
                status: "pending".into(),
                purge_after: past.clone(),
                error_message: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        let purged = fm.purge_due_deletions(50).await.unwrap();
        assert_eq!(purged, 3);
        // All 3 remote files on "115" deleted in ONE batched API call
        {
            let batches = mock.delete_batches.lock().unwrap();
            assert_eq!(batches.len(), 1);
            assert_eq!(batches[0].len(), 3);
        }
        // Missing driver row MUST be marked "failed", NEVER "purged"
        let missing_row = store.get_pending_deletion(missing_id).await.unwrap().unwrap();
        assert_eq!(missing_row.status, "failed");
        assert!(!missing_row.error_message.is_empty());

        // Oversized single deletion (>200 GiB) must trip safety circuit breaker
        store
            .enqueue_pending_deletion(&PendingDeletionRow {
                id: 0,
                source: "test".into(),
                driver_name: "115".into(),
                remote_file_id: "fid_huge".into(),
                remote_path: "/huge.mkv".into(),
                local_path: String::new(),
                size_bytes: PURGE_CIRCUIT_BREAKER_BYTES + 1,
                reason: "test".into(),
                status: "pending".into(),
                purge_after: past,
                error_message: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        assert!(fm.purge_due_deletions(50).await.is_err());
    }
}
