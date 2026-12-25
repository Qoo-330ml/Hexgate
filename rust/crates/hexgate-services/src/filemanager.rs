//! Unified File Manager & Pending Deletion Recycle Bin across all registered cloud drivers.

use chrono::{Duration as ChronoDuration, Utc};
use hexgate_core::{HexError, Result, SpaceInfo, StorageDriver, VfsFile};
use hexgate_db::{PendingDeletionRow, Store};
use hexgate_drivers::DriverRegistry;
use std::collections::HashMap;
use std::sync::Arc;

#[derive(Clone)]
pub struct FileManagerService {
    drivers: DriverRegistry,
    store: Store,
}

impl FileManagerService {
    pub fn new(drivers: DriverRegistry, store: Store) -> Self {
        Self { drivers, store }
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

    pub async fn list(&self, storage: &str, path: &str) -> Result<Vec<VfsFile>> {
        let driver = self.resolve_driver(storage)?;
        let dir_id = if path.trim().is_empty() || path.trim() == "/" {
            "0".to_owned()
        } else if path.starts_with('/') {
            driver.get_dir_by_path(path).await?.id
        } else {
            path.trim().to_owned()
        };
        driver.list_dir(&dir_id).await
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
        let parent_id = if parent_path == "/" {
            "0".to_owned()
        } else {
            driver.get_dir_by_path(parent_path).await?.id
        };
        driver.mkdir(&parent_id, name).await
    }

    pub async fn rename(&self, storage: &str, file_id: &str, new_name: &str) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let mut map = HashMap::with_capacity(1);
        map.insert(file_id.to_owned(), new_name.to_owned());
        driver.batch_rename(&map).await
    }

    pub async fn move_files(
        &self,
        storage: &str,
        file_ids: &[String],
        target_dir_id: &str,
    ) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        driver.move_files(target_dir_id, file_ids).await
    }

    pub async fn copy_files(
        &self,
        storage: &str,
        file_ids: &[String],
        target_dir_id: &str,
    ) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        driver.copy_files(target_dir_id, file_ids).await
    }

    pub async fn delete_immediate(&self, storage: &str, file_ids: &[String]) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        driver.delete_files(file_ids).await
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

    /// Execute due pending deletions safely.
    pub async fn purge_due_deletions(&self, limit: i64) -> Result<usize> {
        let due = self.store.list_due_pending_deletions(limit).await?;
        let mut purged = 0usize;
        for item in due {
            let mut err_msg = String::new();
            if !item.remote_file_id.is_empty()
                && let Ok(driver) = self.resolve_driver(&item.driver_name)
                    && let Err(e) = driver.delete_files(std::slice::from_ref(&item.remote_file_id)).await {
                        err_msg = e.to_string();
                    }
            if !item.local_path.is_empty() && err_msg.is_empty() {
                let _ = tokio::fs::remove_file(&item.local_path).await;
            }
            let status = if err_msg.is_empty() {
                purged += 1;
                "purged"
            } else {
                "failed"
            };
            let now = Utc::now().to_rfc3339();
            let _ = sqlx::query(
                "UPDATE pending_deletions SET status = ?, error_message = ?, updated_at = ? WHERE id = ?",
            )
            .bind(status)
            .bind(&err_msg)
            .bind(&now)
            .bind(item.id)
            .execute(self.store.pool())
            .await;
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
        if !item.remote_file_id.is_empty()
            && let Ok(driver) = self.resolve_driver(&item.driver_name)
                && let Err(e) = driver.delete_files(std::slice::from_ref(&item.remote_file_id)).await {
                    err_msg = e.to_string();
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
        driver
            .receive_share(share_code, receive_code, target_dir)
            .await
    }

    pub async fn add_offline(&self, storage: &str, url: &str, target_dir_id: &str) -> Result<String> {
        let driver = self.resolve_driver(storage)?;
        driver.add_offline_download(url, target_dir_id).await
    }

    pub async fn space_info(&self, storage: &str) -> Result<SpaceInfo> {
        let driver = self.resolve_driver(storage)?;
        driver.space_info().await
    }
}
