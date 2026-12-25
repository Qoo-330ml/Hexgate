use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use hexgate_core::{
    normalize_cloud_path, EventBus, HexError, Result, StorageDriver, UploadTaskConfig,
};
use hexgate_db::{Store, UploadRecordRow};
use serde::{Deserialize, Serialize};
use tokio::fs;
use tokio::sync::Semaphore;
use tracing::{info, warn};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct UploadJobResult {
    pub local_path: String,
    pub remote_path: String,
    pub file_size: i64,
    pub rapid: bool,
    pub skipped_existing: bool,
    pub deleted_local: bool,
    pub sha1: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct UploadTaskSummary {
    pub task_name: String,
    pub scanned: usize,
    pub uploaded_rapid: usize,
    pub uploaded_oss: usize,
    pub skipped_existing: usize,
    pub skipped_too_small: usize,
    pub failed: usize,
    pub errors: Vec<String>,
}

/// Concurrent rapid-upload-first uploader backed by any `StorageDriver`.
#[derive(Clone)]
pub struct UploadQueue {
    store: Store,
    events: EventBus,
    semaphore: Arc<Semaphore>,
}

impl UploadQueue {
    pub fn new(store: Store, events: EventBus, concurrency: usize) -> Self {
        Self {
            store,
            events,
            semaphore: Arc::new(Semaphore::new(concurrency.max(1))),
        }
    }

    /// Scan `task.local_dir` recursively and upload all eligible files to `task.remote_dir`.
    pub async fn run_task(
        &self,
        driver: Arc<dyn StorageDriver>,
        task: &UploadTaskConfig,
        binding_generation: i64,
    ) -> Result<UploadTaskSummary> {
        let mut summary = UploadTaskSummary {
            task_name: task.name.clone(),
            ..Default::default()
        };

        let local_root = PathBuf::from(&task.local_dir);
        if !local_root.exists() {
            return Err(HexError::NotFound(format!(
                "local upload dir not found: {}",
                local_root.display()
            )));
        }

        let files = collect_local_files(&local_root).await?;
        summary.scanned = files.len();
        let min_bytes = task.min_size_mb * 1024 * 1024;
        let remote_base = normalize_cloud_path(&task.remote_dir);

        // Cache remote directory IDs + existing file sizes per dir to avoid redundant API calls
        let mut dir_id_cache: HashMap<String, String> = HashMap::new();
        let mut remote_files_cache: HashMap<String, HashMap<String, i64>> = HashMap::new();

        for local_file in files {
            let meta = match fs::metadata(&local_file).await {
                Ok(m) => m,
                Err(e) => {
                    summary.failed += 1;
                    summary.errors.push(format!("{}: {e}", local_file.display()));
                    continue;
                }
            };
            if meta.len() < min_bytes {
                summary.skipped_too_small += 1;
                continue;
            }
            let rel = match local_file.strip_prefix(&local_root) {
                Ok(r) => r,
                Err(_) => continue,
            };
            let file_name = match local_file.file_name().and_then(|n| n.to_str()) {
                Some(n) if !n.starts_with('.') => n.to_owned(),
                _ => continue,
            };
            let rel_parent = rel
                .parent()
                .map(|p| p.to_string_lossy().replace('\\', "/"))
                .unwrap_or_default();
            let remote_dir_path = if rel_parent.is_empty() {
                remote_base.clone()
            } else {
                normalize_cloud_path(&format!("{remote_base}/{rel_parent}"))
            };
            let remote_full_path = normalize_cloud_path(&format!("{remote_dir_path}/{file_name}"));

            let remote_dir_id = match ensure_remote_dir(&driver, &mut dir_id_cache, &remote_dir_path)
                .await
            {
                Ok(id) => id,
                Err(e) => {
                    summary.failed += 1;
                    summary
                        .errors
                        .push(format!("ensure dir {remote_dir_path}: {e}"));
                    continue;
                }
            };

            // Remote dedup check (1 list_dir per directory, cached for the whole task)
            if !remote_files_cache.contains_key(&remote_dir_id) {
                let mut existing = HashMap::new();
                if let Ok(entries) = driver.list_dir(&remote_dir_id).await {
                    for e in entries {
                        if !e.is_dir {
                            existing.insert(e.name, e.size);
                        }
                    }
                }
                remote_files_cache.insert(remote_dir_id.clone(), existing);
            }
            if let Some(existing) = remote_files_cache.get(&remote_dir_id) {
                if existing.get(&file_name).copied() == Some(meta.len() as i64) {
                    summary.skipped_existing += 1;
                    if task.delete_after_upload {
                        let _ = fs::remove_file(&local_file).await;
                    }
                    continue;
                }
            }

            let _permit = self
                .semaphore
                .acquire()
                .await
                .map_err(|_| HexError::Other("upload semaphore closed".into()))?;

            match driver
                .upload_file(&local_file, &remote_dir_id, &file_name)
                .await
            {
                Ok(outcome) => {
                    if outcome.rapid {
                        summary.uploaded_rapid += 1;
                    } else {
                        summary.uploaded_oss += 1;
                    }
                    let upload_type = if outcome.rapid { "rapid" } else { "oss" };
                    let _ = self
                        .store
                        .insert_upload_record(&UploadRecordRow {
                            id: 0,
                            task_name: task.name.clone(),
                            driver_name: driver.account_name().to_owned(),
                            binding_generation,
                            file_name: file_name.clone(),
                            file_path: local_file.to_string_lossy().into_owned(),
                            remote_path: remote_full_path.clone(),
                            file_size: outcome.file_size,
                            sha1: outcome.sha1.clone(),
                            ed2k: String::new(),
                            status: "completed".into(),
                            upload_type: upload_type.into(),
                            message: String::new(),
                            created_at: String::new(),
                            updated_at: String::new(),
                        })
                        .await;

                    self.events.publish(
                        "upload.completed",
                        serde_json::json!({
                            "file_name": file_name,
                            "rapid": outcome.rapid,
                            "size_bytes": outcome.file_size as u64,
                        }),
                    );

                    if task.delete_after_upload {
                        if let Err(e) = fs::remove_file(&local_file).await {
                            warn!(path = %local_file.display(), error = %e, "delete after upload failed");
                        }
                    }
                    if let Some(map) = remote_files_cache.get_mut(&remote_dir_id) {
                        map.insert(file_name, outcome.file_size);
                    }
                }
                Err(e) => {
                    summary.failed += 1;
                    summary.errors.push(format!("{file_name}: {e}"));
                    let _ = self
                        .store
                        .insert_upload_record(&UploadRecordRow {
                            id: 0,
                            task_name: task.name.clone(),
                            driver_name: driver.account_name().to_owned(),
                            binding_generation,
                            file_name,
                            file_path: local_file.to_string_lossy().into_owned(),
                            remote_path: remote_full_path,
                            file_size: meta.len() as i64,
                            sha1: String::new(),
                            ed2k: String::new(),
                            status: "failed".into(),
                            upload_type: String::new(),
                            message: e.to_string(),
                            created_at: String::new(),
                            updated_at: String::new(),
                        })
                        .await;
                }
            }
        }

        info!(
            task = %task.name,
            rapid = summary.uploaded_rapid,
            oss = summary.uploaded_oss,
            skipped = summary.skipped_existing,
            failed = summary.failed,
            "upload task completed"
        );
        Ok(summary)
    }
}

async fn ensure_remote_dir(
    driver: &Arc<dyn StorageDriver>,
    cache: &mut HashMap<String, String>,
    remote_path: &str,
) -> Result<String> {
    let norm = normalize_cloud_path(remote_path);
    if let Some(id) = cache.get(&norm) {
        return Ok(id.clone());
    }
    if norm == "/" {
        cache.insert("/".into(), "0".into());
        return Ok("0".into());
    }
    if let Ok(existing) = driver.get_dir_by_path(&norm).await {
        cache.insert(norm, existing.id.clone());
        return Ok(existing.id);
    }
    let mut cur_id = "0".to_owned();
    let mut built = String::new();
    for seg in norm.trim_start_matches('/').split('/').filter(|s| !s.is_empty()) {
        built.push('/');
        built.push_str(seg);
        if let Some(cached) = cache.get(&built) {
            cur_id = cached.clone();
            continue;
        }
        match driver.get_dir_by_path(&built).await {
            Ok(d) => {
                cur_id = d.id;
            }
            Err(_) => {
                cur_id = driver.mkdir(&cur_id, seg).await?;
            }
        }
        cache.insert(built.clone(), cur_id.clone());
    }
    Ok(cur_id)
}

async fn collect_local_files(root: &Path) -> Result<Vec<PathBuf>> {
    let mut out = Vec::new();
    let mut stack = vec![root.to_path_buf()];
    while let Some(dir) = stack.pop() {
        let mut rd = fs::read_dir(&dir).await?;
        while let Ok(Some(entry)) = rd.next_entry().await {
            let p = entry.path();
            if let Ok(ft) = entry.file_type().await {
                if ft.is_dir() {
                    stack.push(p);
                } else if ft.is_file() {
                    out.push(p);
                }
            }
        }
    }
    out.sort();
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use async_trait::async_trait;
    use hexgate_core::{BehaviorEvent, DownloadInfo, SpaceInfo, UploadOutcome, VfsFile, VfsKind};
    use hexgate_db::Database;
    use std::sync::atomic::{AtomicUsize, Ordering};

    struct MockUploadDriver {
        uploads: AtomicUsize,
    }

    #[async_trait]
    impl StorageDriver for MockUploadDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "mock115"
        }
        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            Ok(VfsFile {
                id: format!("cid:{path}"),
                name: "dir".into(),
                path: path.into(),
                is_dir: true,
                ..Default::default()
            })
        }
        async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
            Ok(vec![])
        }
        async fn list_flat_tree(&self, _d: &str, _r: &str, _t: Option<u8>) -> Result<Vec<VfsFile>> {
            Ok(vec![])
        }
        async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
            unreachable!()
        }
        async fn mkdir(&self, _p: &str, n: &str) -> Result<String> {
            Ok(format!("cid:{n}"))
        }
        async fn move_files(&self, _d: &str, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn batch_rename(&self, _r: &HashMap<String, String>) -> Result<()> {
            Ok(())
        }
        async fn delete_files(&self, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn upload_file(
            &self,
            local_path: &Path,
            remote_dir_id: &str,
            remote_name: &str,
        ) -> Result<UploadOutcome> {
            self.uploads.fetch_add(1, Ordering::SeqCst);
            let len = tokio::fs::metadata(local_path).await?.len() as i64;
            Ok(UploadOutcome {
                rapid: true,
                file_name: remote_name.to_owned(),
                file_size: len,
                sha1: "DEADBEEF".into(),
                remote_dir_id: remote_dir_id.to_owned(),
                pick_code: Some("pc_up".into()),
            })
        }
        async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
            Ok(vec![])
        }
        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
    }

    #[tokio::test]
    async fn uploads_files_records_history_and_deletes_local() {
        let db = Database::open_in_memory().await.unwrap();
        let queue = UploadQueue::new(db.store().clone(), EventBus::new(16), 2);
        let tmp = tempfile::tempdir().unwrap();
        let sample = tmp.path().join("demo.mkv");
        tokio::fs::write(&sample, b"hello video stream").await.unwrap();

        let driver = Arc::new(MockUploadDriver {
            uploads: AtomicUsize::new(0),
        });
        let task = UploadTaskConfig {
            name: "inbox".into(),
            local_dir: tmp.path().to_string_lossy().into_owned(),
            remote_dir: "/Uploads".into(),
            account_name: "mock115".into(),
            enabled: true,
            watch: false,
            delete_after_upload: true,
            min_size_mb: 0,
        };

        let summary = queue.run_task(driver.clone(), &task, 1).await.unwrap();
        assert_eq!(summary.uploaded_rapid, 1);
        assert_eq!(driver.uploads.load(Ordering::SeqCst), 1);
        assert!(!sample.exists());

        let recs = db.store().list_upload_records(10).await.unwrap();
        assert_eq!(recs.len(), 1);
        assert_eq!(recs[0].upload_type, "rapid");
    }
}
