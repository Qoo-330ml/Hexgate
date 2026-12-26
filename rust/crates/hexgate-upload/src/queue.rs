use std::collections::{HashMap, HashSet};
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
pub struct UploadFilterRules {
    pub ignore_extensions: Vec<String>,
    pub ignore_substrings: Vec<String>,
    pub allowed_extensions: Vec<String>,
}

impl Default for UploadFilterRules {
    fn default() -> Self {
        Self {
            ignore_extensions: vec![
                ".part".into(),
                ".!qb".into(),
                ".crdownload".into(),
                ".tmp".into(),
                ".downloading".into(),
            ],
            ignore_substrings: vec!["@eadir".into(), ".ds_store".into(), "thumbs.db".into()],
            allowed_extensions: vec![],
        }
    }
}

impl UploadFilterRules {
    pub fn should_ignore_file(&self, path: &Path) -> bool {
        let lower_full = path.to_string_lossy().to_ascii_lowercase();
        let file_name = path
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or_default();
        if file_name.is_empty() || file_name.starts_with('.') {
            return true;
        }
        let lower_name = file_name.to_ascii_lowercase();
        for sub in &self.ignore_substrings {
            let s = sub.trim().to_ascii_lowercase();
            if !s.is_empty() && (lower_full.contains(&s) || lower_name.contains(&s)) {
                return true;
            }
        }
        for ext in &self.ignore_extensions {
            let e = ext.trim().to_ascii_lowercase();
            if !e.is_empty() && lower_name.ends_with(&e) {
                return true;
            }
        }
        if !self.allowed_extensions.is_empty() {
            let allowed = self.allowed_extensions.iter().any(|ext| {
                let e = ext.trim().to_ascii_lowercase();
                !e.is_empty() && lower_name.ends_with(&e)
            });
            if !allowed {
                return true;
            }
        }
        false
    }
}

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
    pub skipped_ignored: usize,
    pub failed: usize,
    pub errors: Vec<String>,
}

/// Concurrent rapid-upload-first uploader backed by any `StorageDriver`.
#[derive(Clone)]
pub struct UploadQueue {
    store: Store,
    events: EventBus,
    semaphore: Arc<Semaphore>,
    filters: UploadFilterRules,
}

impl UploadQueue {
    pub fn new(store: Store, events: EventBus, concurrency: usize) -> Self {
        Self {
            store,
            events,
            semaphore: Arc::new(Semaphore::new(concurrency.max(1))),
            filters: UploadFilterRules::default(),
        }
    }

    pub fn with_filter_rules(mut self, filters: UploadFilterRules) -> Self {
        self.filters = filters;
        self
    }

    /// Scan `task.local_dir` recursively and upload all eligible files to `task.remote_dir`.
    pub async fn run_task(
        &self,
        driver: Arc<dyn StorageDriver>,
        task: &UploadTaskConfig,
        binding_generation: i64,
    ) -> Result<UploadTaskSummary> {
        let local_root = PathBuf::from(&task.local_dir);
        if !local_root.exists() {
            return Err(HexError::NotFound(format!(
                "local upload dir not found: {}",
                local_root.display()
            )));
        }

        let files = collect_local_files(&local_root).await?;
        self.run_task_for_file_list(driver, task, &local_root, files, binding_generation)
            .await
    }

    /// Upload ONLY a targeted batch of stabilized local paths (used by `DirectoryWatcher`
    /// so single-file drops never re-walk the entire watch folder or re-query unrelated dirs).
    pub async fn run_task_for_paths(
        &self,
        driver: Arc<dyn StorageDriver>,
        task: &UploadTaskConfig,
        paths: &[PathBuf],
        binding_generation: i64,
    ) -> Result<UploadTaskSummary> {
        let local_root = PathBuf::from(&task.local_dir);
        if !local_root.exists() {
            return Err(HexError::NotFound(format!(
                "local upload dir not found: {}",
                local_root.display()
            )));
        }

        let mut seen = HashSet::new();
        let mut files = Vec::new();
        for p in paths {
            if !p.starts_with(&local_root) || !seen.insert(p.clone()) {
                continue;
            }
            if let Ok(meta) = fs::metadata(p).await
                && meta.is_file()
            {
                files.push(p.clone());
            }
        }
        files.sort();
        if files.is_empty() {
            return Ok(UploadTaskSummary {
                task_name: task.name.clone(),
                ..Default::default()
            });
        }
        self.run_task_for_file_list(driver, task, &local_root, files, binding_generation)
            .await
    }

    async fn run_task_for_file_list(
        &self,
        driver: Arc<dyn StorageDriver>,
        task: &UploadTaskConfig,
        local_root: &Path,
        files: Vec<PathBuf>,
        binding_generation: i64,
    ) -> Result<UploadTaskSummary> {
        let mut summary = UploadTaskSummary {
            task_name: task.name.clone(),
            scanned: files.len(),
            ..Default::default()
        };

        let min_bytes = task.min_size_mb * 1024 * 1024;
        let remote_base = normalize_cloud_path(&task.remote_dir);

        // Cache remote directory IDs + existing (size, sha1) per dir to avoid redundant API calls
        let mut dir_id_cache: HashMap<String, String> = HashMap::new();
        let mut remote_files_cache: HashMap<String, HashMap<String, (i64, String)>> =
            HashMap::new();

        for local_file in files {
            if self.filters.should_ignore_file(&local_file) {
                summary.skipped_ignored += 1;
                continue;
            }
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
            let rel = match local_file.strip_prefix(local_root) {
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

            // Local DB pre-flight dedup: 0 remote API calls if already uploaded with matching size.
            if let Ok(Some(recorded_sha1)) = self
                .store
                .find_completed_upload_sha1(
                    driver.account_name(),
                    &remote_full_path,
                    meta.len() as i64,
                )
                .await
            {
                summary.skipped_existing += 1;
                if task.delete_after_upload && !recorded_sha1.trim().is_empty() {
                    if let Ok(local_sha1) = compute_local_file_sha1(&local_file).await
                        && local_sha1.eq_ignore_ascii_case(recorded_sha1.trim())
                    {
                        let _ = safe_delete_unchanged(&local_file, meta.len(), meta.modified().ok()).await;
                    } else {
                        warn!(
                            path = %local_file.display(),
                            "skipping delete_after_upload on DB dedup hit: SHA-1 mismatch"
                        );
                    }
                }
                continue;
            }

            let (remote_dir_id, dir_created_now) =
                match ensure_remote_dir(&driver, &mut dir_id_cache, &remote_dir_path).await {
                    Ok(res) => res,
                    Err(e) => {
                        let fatal = is_fatal_cloud_err(&e);
                        summary.failed += 1;
                        summary
                            .errors
                            .push(format!("ensure dir {remote_dir_path}: {e}"));
                        if fatal {
                            warn!(task = %task.name, error = %e, "aborting upload task on fatal cloud error");
                            break;
                        }
                        continue;
                    }
                };

            // A freshly created directory is guaranteed empty -> 0 remote list_dir calls needed.
            if dir_created_now {
                remote_files_cache.entry(remote_dir_id.clone()).or_default();
            }

            // Remote dedup check (at most 1 list_dir per pre-existing directory, cached for the whole task)
            if !remote_files_cache.contains_key(&remote_dir_id) {
                match driver.list_dir(&remote_dir_id).await {
                    Ok(entries) => {
                        let mut existing = HashMap::new();
                        for e in entries {
                            if !e.is_dir {
                                existing.insert(e.name, (e.size, e.sha1));
                            }
                        }
                        remote_files_cache.insert(remote_dir_id.clone(), existing);
                    }
                    Err(e) if is_fatal_cloud_err(&e) => {
                        summary.failed += 1;
                        summary
                            .errors
                            .push(format!("list dir {remote_dir_path}: {e}"));
                        warn!(task = %task.name, error = %e, "aborting upload task on fatal list_dir error");
                        break;
                    }
                    Err(_) => {
                        remote_files_cache.insert(remote_dir_id.clone(), HashMap::new());
                    }
                }
            }
            if let Some(existing) = remote_files_cache.get(&remote_dir_id)
                && let Some((remote_size, remote_sha1)) = existing.get(&file_name)
                && *remote_size == meta.len() as i64
            {
                summary.skipped_existing += 1;
                // Only delete local file when remote SHA-1 is present and matches local SHA-1.
                if task.delete_after_upload && !remote_sha1.trim().is_empty() {
                    if let Ok(local_sha1) = compute_local_file_sha1(&local_file).await
                        && local_sha1.eq_ignore_ascii_case(remote_sha1.trim())
                    {
                        let _ = safe_delete_unchanged(&local_file, meta.len(), meta.modified().ok()).await;
                    } else {
                        warn!(
                            path = %local_file.display(),
                            "skipping delete_after_upload on remote dedup hit: SHA-1 mismatch"
                        );
                    }
                }
                continue;
            }

            let initial_len = meta.len();
            let initial_mtime = meta.modified().ok();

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

                    if task.delete_after_upload
                        && let Err(e) = safe_delete_unchanged(&local_file, initial_len, initial_mtime).await {
                            warn!(path = %local_file.display(), error = %e, "delete after upload skipped/failed");
                        }
                    if let Some(map) = remote_files_cache.get_mut(&remote_dir_id) {
                        map.insert(file_name, (outcome.file_size, outcome.sha1));
                    }
                }
                Err(e) => {
                    let fatal = is_fatal_cloud_err(&e);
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
                    if fatal {
                        warn!(task = %task.name, error = %e, "aborting remaining uploads on fatal cloud error");
                        break;
                    }
                }
            }
        }

        info!(
            task = %task.name,
            rapid = summary.uploaded_rapid,
            oss = summary.uploaded_oss,
            skipped = summary.skipped_existing,
            ignored = summary.skipped_ignored,
            failed = summary.failed,
            "upload task completed"
        );
        Ok(summary)
    }

    /// Stream a single newly-settled file from `DirectoryWatcher` directly into remote storage.
    pub async fn upload_single_file(
        &self,
        driver: Arc<dyn StorageDriver>,
        task: &UploadTaskConfig,
        local_file: &Path,
        binding_generation: i64,
    ) -> Result<UploadJobResult> {
        if self.filters.should_ignore_file(local_file) {
            return Err(HexError::InvalidInput(format!(
                "file ignored by upload filter rules: {}",
                local_file.display()
            )));
        }
        let meta = fs::metadata(local_file).await?;
        let min_bytes = task.min_size_mb * 1024 * 1024;
        if meta.len() < min_bytes {
            return Err(HexError::InvalidInput(format!(
                "file smaller than min_size_mb ({} < {})",
                meta.len(),
                min_bytes
            )));
        }
        let local_root = PathBuf::from(&task.local_dir);
        let file_name = local_file
            .file_name()
            .and_then(|n| n.to_str())
            .ok_or_else(|| HexError::InvalidInput("invalid local file name".into()))?
            .to_owned();
        let rel_parent = local_file
            .strip_prefix(&local_root)
            .ok()
            .and_then(|r| r.parent())
            .map(|p| p.to_string_lossy().replace('\\', "/"))
            .unwrap_or_default();
        let remote_base = normalize_cloud_path(&task.remote_dir);
        let remote_dir_path = if rel_parent.is_empty() {
            remote_base
        } else {
            normalize_cloud_path(&format!("{remote_base}/{rel_parent}"))
        };
        let remote_full_path = normalize_cloud_path(&format!("{remote_dir_path}/{file_name}"));
        if let Ok(Some(recorded_sha1)) = self
            .store
            .find_completed_upload_sha1(
                driver.account_name(),
                &remote_full_path,
                meta.len() as i64,
            )
            .await
        {
            let deleted_local = if task.delete_after_upload && !recorded_sha1.trim().is_empty() {
                if let Ok(local_sha1) = compute_local_file_sha1(local_file).await
                    && local_sha1.eq_ignore_ascii_case(recorded_sha1.trim())
                {
                    safe_delete_unchanged(local_file, meta.len(), meta.modified().ok())
                        .await
                        .is_ok()
                } else {
                    false
                }
            } else {
                false
            };
            return Ok(UploadJobResult {
                local_path: local_file.to_string_lossy().into_owned(),
                remote_path: remote_full_path,
                file_size: meta.len() as i64,
                rapid: true,
                skipped_existing: true,
                deleted_local,
                sha1: recorded_sha1,
            });
        }

        let mut dir_cache = HashMap::new();
        let (remote_dir_id, dir_created_now) =
            ensure_remote_dir(&driver, &mut dir_cache, &remote_dir_path).await?;

        if !dir_created_now
            && let Ok(entries) = driver.list_dir(&remote_dir_id).await
            && let Some(matched) = entries
                .iter()
                .find(|e| !e.is_dir && e.name == file_name && e.size == meta.len() as i64)
        {
            let deleted_local = if task.delete_after_upload && !matched.sha1.trim().is_empty() {
                if let Ok(local_sha1) = compute_local_file_sha1(local_file).await
                    && local_sha1.eq_ignore_ascii_case(matched.sha1.trim())
                {
                    safe_delete_unchanged(local_file, meta.len(), meta.modified().ok())
                        .await
                        .is_ok()
                } else {
                    false
                }
            } else {
                false
            };
            return Ok(UploadJobResult {
                local_path: local_file.to_string_lossy().into_owned(),
                remote_path: remote_full_path,
                file_size: meta.len() as i64,
                rapid: true,
                skipped_existing: true,
                deleted_local,
                sha1: matched.sha1.clone(),
            });
        }

        let _permit = self
            .semaphore
            .acquire()
            .await
            .map_err(|_| HexError::Other("upload semaphore closed".into()))?;
        let outcome = driver
            .upload_file(local_file, &remote_dir_id, &file_name)
            .await?;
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
        let deleted_local = if task.delete_after_upload {
            safe_delete_unchanged(local_file, meta.len(), meta.modified().ok())
                .await
                .is_ok()
        } else {
            false
        };
        Ok(UploadJobResult {
            local_path: local_file.to_string_lossy().into_owned(),
            remote_path: remote_full_path,
            file_size: outcome.file_size,
            rapid: outcome.rapid,
            skipped_existing: false,
            deleted_local,
            sha1: outcome.sha1,
        })
    }

    /// Retry a previously failed `upload_records` entry by ID.
    pub async fn retry_record(
        &self,
        driver: Arc<dyn StorageDriver>,
        record_id: i64,
    ) -> Result<UploadJobResult> {
        let rec = self
            .store
            .get_upload_record(record_id)
            .await?
            .ok_or_else(|| HexError::NotFound(format!("upload record {record_id} not found")))?;
        let local_path = PathBuf::from(&rec.file_path);
        if !local_path.exists() {
            let msg = format!("local file no longer exists: {}", local_path.display());
            let _ = self
                .store
                .update_upload_record_status(record_id, "failed", "", "", &msg)
                .await;
            return Err(HexError::NotFound(msg));
        }

        let remote_norm = normalize_cloud_path(&rec.remote_path);
        let remote_dir_path = Path::new(&remote_norm)
            .parent()
            .map(|p| normalize_cloud_path(&p.to_string_lossy()))
            .unwrap_or_else(|| "/".into());
        let file_name = if rec.file_name.trim().is_empty() {
            local_path
                .file_name()
                .and_then(|n| n.to_str())
                .unwrap_or("file")
                .to_owned()
        } else {
            rec.file_name.clone()
        };

        let mut dir_cache = HashMap::new();
        let (remote_dir_id, _) =
            ensure_remote_dir(&driver, &mut dir_cache, &remote_dir_path).await?;
        let _permit = self
            .semaphore
            .acquire()
            .await
            .map_err(|_| HexError::Other("upload semaphore closed".into()))?;

        match driver
            .upload_file(&local_path, &remote_dir_id, &file_name)
            .await
        {
            Ok(outcome) => {
                let upload_type = if outcome.rapid { "rapid" } else { "oss" };
                self.store
                    .update_upload_record_status(
                        record_id,
                        "completed",
                        upload_type,
                        &outcome.sha1,
                        "retried ok",
                    )
                    .await?;
                Ok(UploadJobResult {
                    local_path: rec.file_path,
                    remote_path: rec.remote_path,
                    file_size: outcome.file_size,
                    rapid: outcome.rapid,
                    skipped_existing: false,
                    deleted_local: false,
                    sha1: outcome.sha1,
                })
            }
            Err(e) => {
                let _ = self
                    .store
                    .update_upload_record_status(record_id, "failed", "", "", &e.to_string())
                    .await;
                Err(e)
            }
        }
    }
}

fn is_fatal_cloud_err(e: &HexError) -> bool {
    e.is_rate_limited_or_risk()
        || e.is_auth()
        || matches!(
            e,
            HexError::RateLimitCooldown { .. } | HexError::DailyBudgetExceeded { .. }
        )
}

/// Ensure `remote_path` exists and return `(dir_id, created_now)`.
/// Once an ancestor directory is created via `mkdir`, skips guaranteed-miss `get_dir_by_path`
/// probes for all child segments and propagates rate-limit/risk/auth errors immediately.
async fn ensure_remote_dir(
    driver: &Arc<dyn StorageDriver>,
    cache: &mut HashMap<String, String>,
    remote_path: &str,
) -> Result<(String, bool)> {
    let norm = normalize_cloud_path(remote_path);
    if let Some(id) = cache.get(&norm) {
        return Ok((id.clone(), false));
    }
    if norm == "/" {
        cache.insert("/".into(), "0".into());
        return Ok(("0".into(), false));
    }
    match driver.get_dir_by_path(&norm).await {
        Ok(existing) => {
            cache.insert(norm, existing.id.clone());
            return Ok((existing.id, false));
        }
        Err(e) if is_fatal_cloud_err(&e) => return Err(e),
        Err(_) => {}
    }
    let mut cur_id = "0".to_owned();
    let mut built = String::new();
    let mut created_any = false;
    for seg in norm.trim_start_matches('/').split('/').filter(|s| !s.is_empty()) {
        built.push('/');
        built.push_str(seg);
        if let Some(cached) = cache.get(&built) {
            cur_id = cached.clone();
            continue;
        }
        if created_any {
            cur_id = driver.mkdir(&cur_id, seg).await?;
        } else {
            match driver.get_dir_by_path(&built).await {
                Ok(d) => {
                    cur_id = d.id;
                }
                Err(e) if is_fatal_cloud_err(&e) => return Err(e),
                Err(_) => {
                    cur_id = driver.mkdir(&cur_id, seg).await?;
                    created_any = true;
                }
            }
        }
        cache.insert(built.clone(), cur_id.clone());
    }
    Ok((cur_id, created_any))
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

async fn compute_local_file_sha1(path: &Path) -> Result<String> {
    let path_owned = path.to_path_buf();
    tokio::task::spawn_blocking(move || -> Result<String> {
        use sha1::{Digest as _, Sha1};
        use std::io::Read as _;
        let mut f = std::fs::File::open(&path_owned)?;
        let mut hasher = Sha1::new();
        let mut buf = vec![0u8; 256 * 1024];
        loop {
            let n = f.read(&mut buf)?;
            if n == 0 {
                break;
            }
            hasher.update(&buf[..n]);
        }
        Ok(hex::encode_upper(hasher.finalize()))
    })
    .await
    .map_err(|e| HexError::Other(format!("sha1 blocking task failed: {e}")))?
}

async fn safe_delete_unchanged(
    path: &Path,
    expected_len: u64,
    expected_mtime: Option<std::time::SystemTime>,
) -> Result<()> {
    let cur = fs::metadata(path).await?;
    if cur.len() != expected_len {
        return Err(HexError::InvalidInput(format!(
            "refusing to delete {}: file size changed ({} -> {})",
            path.display(),
            expected_len,
            cur.len()
        )));
    }
    if let (Some(exp), Ok(cur_mt)) = (expected_mtime, cur.modified())
        && cur_mt != exp
    {
        return Err(HexError::InvalidInput(format!(
            "refusing to delete {}: file mtime changed during upload",
            path.display()
        )));
    }
    fs::remove_file(path).await?;
    Ok(())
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

    #[tokio::test]
    async fn ignores_temp_extensions_and_retries_failed_record() {
        let rules = UploadFilterRules::default();
        assert!(rules.should_ignore_file(Path::new("/downloads/movie.mkv.!qb")));
        assert!(rules.should_ignore_file(Path::new("/downloads/temp.part")));
        assert!(rules.should_ignore_file(Path::new("/downloads/@eaDir/thumb.jpg")));
        assert!(!rules.should_ignore_file(Path::new("/downloads/movie.mkv")));

        let db = Database::open_in_memory().await.unwrap();
        let queue = UploadQueue::new(db.store().clone(), EventBus::new(16), 2);
        let tmp = tempfile::tempdir().unwrap();
        let file = tmp.path().join("retry_me.mkv");
        tokio::fs::write(&file, b"retry payload").await.unwrap();

        let rec_id = db
            .store()
            .insert_upload_record(&UploadRecordRow {
                id: 0,
                task_name: "inbox".into(),
                driver_name: "mock115".into(),
                binding_generation: 1,
                file_name: "retry_me.mkv".into(),
                file_path: file.to_string_lossy().into_owned(),
                remote_path: "/Uploads/retry_me.mkv".into(),
                file_size: 13,
                sha1: String::new(),
                ed2k: String::new(),
                status: "failed".into(),
                upload_type: String::new(),
                message: "transient network error".into(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        let driver = Arc::new(MockUploadDriver {
            uploads: AtomicUsize::new(0),
        });
        let res = queue.retry_record(driver.clone(), rec_id).await.unwrap();
        assert!(res.rapid);
        assert_eq!(driver.uploads.load(Ordering::SeqCst), 1);

        let updated = db.store().get_upload_record(rec_id).await.unwrap().unwrap();
        assert_eq!(updated.status, "completed");
        assert_eq!(updated.upload_type, "rapid");
    }

    #[tokio::test]
    async fn db_preflight_dedup_new_dir_skips_list_and_targeted_paths_avoid_full_scan() {
        struct CountingUploadDriver {
            dir_probes: AtomicUsize,
            list_calls: AtomicUsize,
            mkdir_calls: AtomicUsize,
            uploads: AtomicUsize,
        }

        #[async_trait]
        impl StorageDriver for CountingUploadDriver {
            fn kind(&self) -> VfsKind {
                VfsKind::P115
            }
            fn account_name(&self) -> &str {
                "count115"
            }
            async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
                self.dir_probes.fetch_add(1, Ordering::SeqCst);
                Err(HexError::NotFound(path.to_owned()))
            }
            async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
                self.list_calls.fetch_add(1, Ordering::SeqCst);
                Ok(vec![])
            }
            async fn list_flat_tree(&self, _d: &str, _r: &str, _t: Option<u8>) -> Result<Vec<VfsFile>> {
                Ok(vec![])
            }
            async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
                unreachable!()
            }
            async fn mkdir(&self, _p: &str, n: &str) -> Result<String> {
                self.mkdir_calls.fetch_add(1, Ordering::SeqCst);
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
                    sha1: "CAFEBABE".into(),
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

        let db = Database::open_in_memory().await.unwrap();
        let queue = UploadQueue::new(db.store().clone(), EventBus::new(16), 2);
        let tmp = tempfile::tempdir().unwrap();
        let nested = tmp.path().join("Show").join("S01");
        tokio::fs::create_dir_all(&nested).await.unwrap();
        let ep1 = nested.join("ep01.mkv");
        let ep2 = nested.join("ep02.mkv");
        tokio::fs::write(&ep1, b"episode one").await.unwrap();
        tokio::fs::write(&ep2, b"episode two").await.unwrap();

        let driver = Arc::new(CountingUploadDriver {
            dir_probes: AtomicUsize::new(0),
            list_calls: AtomicUsize::new(0),
            mkdir_calls: AtomicUsize::new(0),
            uploads: AtomicUsize::new(0),
        });
        let task = UploadTaskConfig {
            name: "watch-inbox".into(),
            local_dir: tmp.path().to_string_lossy().into_owned(),
            remote_dir: "/Uploads".into(),
            account_name: "count115".into(),
            enabled: true,
            watch: true,
            delete_after_upload: false,
            min_size_mb: 0,
        };

        // 1) Targeted run uploads ONLY ep1 (ignoring sibling ep2), creates nested dirs without
        //    probing child segments after the first mkdir, and makes 0 list_dir calls on the new dir.
        let s1 = queue
            .run_task_for_paths(driver.clone(), &task, std::slice::from_ref(&ep1), 1)
            .await
            .unwrap();
        assert_eq!(s1.uploaded_rapid, 1);
        assert_eq!(driver.uploads.load(Ordering::SeqCst), 1);
        assert_eq!(driver.list_calls.load(Ordering::SeqCst), 0);
        // Probes: 1 full-path probe (/Uploads/Show/S01) + 1 first-segment probe (/Uploads);
        // Show & S01 skip guaranteed-miss probes once /Uploads is created via mkdir.
        assert_eq!(driver.dir_probes.load(Ordering::SeqCst), 2);
        assert_eq!(driver.mkdir_calls.load(Ordering::SeqCst), 3);

        // 2) Re-running on ep1 hits DB pre-flight dedup with 0 remote API calls.
        let probes_before = driver.dir_probes.load(Ordering::SeqCst);
        let s2 = queue
            .run_task_for_paths(driver.clone(), &task, std::slice::from_ref(&ep1), 1)
            .await
            .unwrap();
        assert_eq!(s2.skipped_existing, 1);
        assert_eq!(driver.uploads.load(Ordering::SeqCst), 1);
        assert_eq!(driver.dir_probes.load(Ordering::SeqCst), probes_before);
        assert_eq!(driver.list_calls.load(Ordering::SeqCst), 0);
    }
}
