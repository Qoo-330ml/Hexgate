use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::sync::Arc;

use futures_util::stream::{self, StreamExt};
use hexgate_core::budget::RequestPriority;
use hexgate_core::{
    build_ext_set, normalize_cloud_path, safe_output_path, strip_path_prefix, EventBus, HexError,
    Result, StorageDriver, StrmConfig, StrmTaskConfig, VfsFile,
};
use hexgate_db::Store;
use serde::{Deserialize, Serialize};
use tokio::fs;
use tracing::{info, warn};

use crate::baseline::{
    load_baseline_snapshot, save_baseline_snapshot, BaselineFileEntry, BaselineSnapshot,
    ObservedFile,
};

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct StrmRunReport {
    pub task_name: String,
    pub total_remote_files: usize,
    pub strm_written: usize,
    pub strm_unchanged: usize,
    pub metadata_downloaded: usize,
    pub metadata_skipped: usize,
    pub orphans_deleted: usize,
    pub orphan_guard_triggered: bool,
    pub pickcodes_cached: usize,
    pub observed_files: Vec<ObservedFile>,
    pub errors: Vec<String>,
}

#[derive(Clone)]
pub struct StrmGenerator {
    store: Store,
    events: EventBus,
    http: reqwest::Client,
    write_concurrency: usize,
    skip_existing: bool,
}

impl StrmGenerator {
    pub fn new(store: Store, events: EventBus) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(60))
            .build()
            .unwrap_or_default();
        Self {
            store,
            events,
            http,
            write_concurrency: 16,
            skip_existing: false,
        }
    }

    pub fn with_concurrency(mut self, concurrency: usize) -> Self {
        self.write_concurrency = concurrency.max(1);
        self
    }

    /// When `true`, existing `.strm` files on disk are never overwritten (conflict_mode = skip).
    pub fn with_skip_existing(mut self, skip_existing: bool) -> Self {
        self.skip_existing = skip_existing;
        self
    }

    /// Execute a full flat-tree STRM generation run for one task.
    pub async fn run_task(
        &self,
        driver: Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        task: &StrmTaskConfig,
        binding_generation: i64,
    ) -> Result<StrmRunReport> {
        let mut report = StrmRunReport {
            task_name: task.name.clone(),
            ..Default::default()
        };

        let record_id = self
            .store
            .create_strm_task_record(&task.name, binding_generation)
            .await?;

        let root_path = normalize_cloud_path(&task.path);
        let root_dir = match driver.get_dir_by_path(&root_path).await {
            Ok(d) => d,
            Err(e) => {
                let msg = format!("resolve root dir {root_path} failed: {e}");
                let _ = self
                    .store
                    .finish_strm_task_record(record_id, "failed", 0, 0, &msg)
                    .await;
                return Err(e);
            }
        };

        let strm_exts = build_ext_set(&global_cfg.strm_exts);
        let meta_exts = build_ext_set(&global_cfg.metadata_exts);
        // Only push server-side `type=4` (video-only) when metadata download is disabled AND
        // every configured STRM extension is a standard video format (never drop audio/ISO libraries!).
        let file_type = if !task.download_metadata && is_video_only_ext_set(&strm_exts) {
            Some(4)
        } else {
            None
        };
        let (files, mut dir_map) = match driver
            .list_flat_tree_with_dirs(&root_dir.id, &root_path, file_type)
            .await
        {
            Ok(res) => res,
            Err(e) => {
                let msg = format!("list_flat_tree {root_path} failed: {e}");
                let _ = self
                    .store
                    .finish_strm_task_record(record_id, "failed", 0, 0, &msg)
                    .await;
                return Err(e);
            }
        };
        dir_map
            .entry(root_dir.id.clone())
            .or_insert_with(|| root_path.clone());

        report.total_remote_files = files.len();
        let output_root = PathBuf::from(&task.output_dir);
        fs::create_dir_all(&output_root).await?;

        // 1. Batch-cache path -> pick_code mappings in SQLite
        let mut pickcode_pairs = Vec::with_capacity(files.len());
        for f in &files {
            if !f.is_dir && !f.pick_code.is_empty() && !f.path.is_empty() {
                pickcode_pairs.push((f.path.clone(), f.pick_code.clone()));
            }
        }
        if !pickcode_pairs.is_empty() {
            report.pickcodes_cached = self
                .store
                .upsert_path_pickcodes_batch(&pickcode_pairs, binding_generation)
                .await?;
        }

        // 2. Partition into STRM targets and optional metadata sidecars, and build incremental index
        let mut expected_strm_paths = HashSet::new();
        let mut strm_jobs: Vec<(PathBuf, String)> = Vec::new();
        let mut meta_jobs: Vec<(VfsFile, PathBuf)> = Vec::new();
        let mut file_map: HashMap<String, BaselineFileEntry> = HashMap::with_capacity(files.len());

        for f in files {
            if f.is_dir {
                if !f.id.is_empty() && !f.path.is_empty() {
                    dir_map.entry(f.id.clone()).or_insert_with(|| f.path.clone());
                }
                continue;
            }
            let ext = Path::new(&f.name)
                .extension()
                .and_then(|e| e.to_str())
                .map(|e| format!(".{}", e.to_ascii_lowercase()))
                .unwrap_or_default();

            let is_media = strm_exts.contains(&ext);
            if !f.id.is_empty() {
                file_map.insert(
                    f.id.clone(),
                    BaselineFileEntry {
                        path: f.path.clone(),
                        pick_code: f.pick_code.clone(),
                        name: f.name.clone(),
                        size: f.size,
                        sha1: f.sha1.clone(),
                        is_media,
                    },
                );
            }

            let stripped = strip_path_prefix(&f.path, task.strip_prefix);
            if is_media {
                let out_path = safe_output_path(&output_root, &stripped, Some(".strm"));
                let content = render_strm_content(&f, global_cfg, task);
                expected_strm_paths.insert(out_path.clone());
                report.observed_files.push(ObservedFile {
                    file_id: f.id.clone(),
                    path: f.path.clone(),
                    name: f.name.clone(),
                    size: f.size,
                    sha1: f.sha1.clone(),
                    pick_code: f.pick_code.clone(),
                });
                strm_jobs.push((out_path, content));
            } else if task.download_metadata && meta_exts.contains(&ext) {
                let out_path = safe_output_path(&output_root, &stripped, None);
                meta_jobs.push((f, out_path));
            }
        }

        // 3. Concurrent bounded STRM writes (skip unchanged or existing files to avoid SSD churn)
        let skip_existing = self.skip_existing;
        let write_results: Vec<std::result::Result<bool, String>> = stream::iter(strm_jobs)
            .map(|(path, content)| async move {
                write_strm_with_mode(&path, &content, skip_existing).await
            })
            .buffer_unordered(self.write_concurrency)
            .collect()
            .await;

        for res in write_results {
            match res {
                Ok(true) => report.strm_written += 1,
                Ok(false) => report.strm_unchanged += 1,
                Err(e) => report.errors.push(e),
            }
        }

        // 4. Optional metadata downloads (paced at <= 1 QPS, Background priority, skip existing non-empty)
        if task.download_metadata && !meta_jobs.is_empty() {
            let mut last_dl_at: Option<tokio::time::Instant> = None;
            for (file, out_path) in meta_jobs {
                if let Ok(meta) = fs::metadata(&out_path).await
                    && meta.is_file()
                    && meta.len() > 0
                {
                    report.metadata_skipped += 1;
                    continue;
                }
                if let Some(prev) = last_dl_at {
                    let elapsed = prev.elapsed();
                    if elapsed < std::time::Duration::from_secs(1) {
                        tokio::time::sleep(std::time::Duration::from_secs(1) - elapsed).await;
                    }
                }
                last_dl_at = Some(tokio::time::Instant::now());
                match self.download_sidecar(&driver, &file, &out_path).await {
                    Ok(()) => report.metadata_downloaded += 1,
                    Err(e) => report.errors.push(format!("sidecar {}: {e}", file.path)),
                }
            }
        }

        // 5. Safe orphan cleanup with multi-layer circuit breaker (matches Go strm_cleanup.go):
        //    - Never clean when scan had errors or remote returned zero files
        //    - Coverage guard: require >= 80% retention on non-trivial libraries (>= 5 files)
        //    - Per-run hard cap: refuse automatic deletion if > 50 orphans in a single pass
        //    - Symlink escape guard: canonicalize and confirm every target stays strictly inside output_root
        if task.clean_orphans {
            let existing_strms = collect_local_strm_files(&output_root).await?;
            let orphans: Vec<PathBuf> = existing_strms
                .iter()
                .filter(|p| !expected_strm_paths.contains(*p))
                .cloned()
                .collect();

            if !orphans.is_empty() {
                let retained = existing_strms.len().saturating_sub(orphans.len());
                let low_coverage =
                    existing_strms.len() >= 5 && (retained * 100 < existing_strms.len() * 80);
                let over_cap = orphans.len() > 50;
                let scan_unhealthy = !report.errors.is_empty() || report.total_remote_files == 0;

                if scan_unhealthy || low_coverage || over_cap {
                    report.orphan_guard_triggered = true;
                    warn!(
                        task = %task.name,
                        existing = existing_strms.len(),
                        orphans = orphans.len(),
                        remote = report.total_remote_files,
                        errors = report.errors.len(),
                        "orphan deletion guard triggered, skipping deletion"
                    );
                } else {
                    let canon_root = std::fs::canonicalize(&output_root)
                        .unwrap_or_else(|_| output_root.clone());
                    for p in orphans {
                        let Ok(meta) = fs::symlink_metadata(&p).await else {
                            continue;
                        };
                        if !meta.file_type().is_file() {
                            continue;
                        }
                        let Ok(canon_p) = std::fs::canonicalize(&p) else {
                            continue;
                        };
                        if !canon_p.starts_with(&canon_root) || canon_p == canon_root {
                            warn!(path = %p.display(), "skipping orphan outside output_root");
                            continue;
                        }
                        if fs::remove_file(&canon_p).await.is_ok() {
                            report.orphans_deleted += 1;
                        }
                    }
                }
            }
        }

        let processed = (report.strm_written + report.strm_unchanged) as i64;
        if !task.name.trim().is_empty() {
            let now_ts = chrono::Utc::now().timestamp();
            let snapshot = BaselineSnapshot {
                task_key: task.name.clone(),
                root_path: root_path.clone(),
                root_dir_id: root_dir.id.clone(),
                cursor: now_ts.to_string(),
                captured_at: now_ts,
                files: report.observed_files.clone(),
                dir_map,
                file_map,
            };
            if let Err(e) = save_baseline_snapshot(
                &self.store,
                driver.account_name(),
                &task.output_dir,
                binding_generation,
                &root_dir.id,
                &snapshot,
            )
            .await
            {
                warn!(task = %task.name, error = %e, "failed to persist STRM baseline snapshot");
            }
        }
        let err_summary = if report.errors.is_empty() {
            String::new()
        } else {
            format!("{} errors (first: {})", report.errors.len(), report.errors[0])
        };
        self.store
            .finish_strm_task_record(
                record_id,
                "completed",
                report.total_remote_files as i64,
                processed,
                &err_summary,
            )
            .await?;

        self.events.publish(
            "strm.completed",
            serde_json::json!({
                "task_name": task.name,
                "created": report.strm_written,
                "deleted": report.orphans_deleted,
            }),
        );

        info!(
            task = %task.name,
            written = report.strm_written,
            unchanged = report.strm_unchanged,
            orphans = report.orphans_deleted,
            "STRM task completed"
        );
        Ok(report)
    }

    /// Generate or update a single `.strm` file (and upsert its `path -> pick_code` mapping)
    /// without running a full cloud tree scan. Returns `Ok(true)` if the `.strm` file was written.
    pub async fn apply_single_file(
        &self,
        global_cfg: &StrmConfig,
        task: &StrmTaskConfig,
        file: &VfsFile,
        binding_generation: i64,
    ) -> Result<bool> {
        if file.is_dir || file.name.trim().is_empty() || file.path.trim().is_empty() {
            return Ok(false);
        }
        let strm_exts = build_ext_set(&global_cfg.strm_exts);
        let ext = Path::new(&file.name)
            .extension()
            .and_then(|e| e.to_str())
            .map(|e| format!(".{}", e.to_ascii_lowercase()))
            .unwrap_or_default();
        if !strm_exts.contains(&ext) {
            return Ok(false);
        }

        if !file.pick_code.is_empty() {
            let _ = self
                .store
                .upsert_path_pickcodes_batch(
                    &[(file.path.clone(), file.pick_code.clone())],
                    binding_generation,
                )
                .await?;
        }

        let output_root = PathBuf::from(&task.output_dir);
        fs::create_dir_all(&output_root).await?;
        let stripped = strip_path_prefix(&file.path, task.strip_prefix);
        let out_path = safe_output_path(&output_root, &stripped, Some(".strm"));
        let content = render_strm_content(file, global_cfg, task);
        write_strm_with_mode(&out_path, &content, self.skip_existing)
            .await
            .map_err(HexError::Other)
    }

    /// Safely remove a single `.strm` file corresponding to `cloud_path` (with canonical path
    /// confinement inside `task.output_dir`). Returns `Ok(true)` if a file was deleted.
    pub async fn remove_single_file(
        &self,
        task: &StrmTaskConfig,
        cloud_path: &str,
    ) -> Result<bool> {
        let output_root = PathBuf::from(&task.output_dir);
        if !fs::try_exists(&output_root).await.unwrap_or(false) {
            return Ok(false);
        }
        let stripped = strip_path_prefix(cloud_path, task.strip_prefix);
        let out_path = safe_output_path(&output_root, &stripped, Some(".strm"));
        let Ok(meta) = fs::symlink_metadata(&out_path).await else {
            return Ok(false);
        };
        if !meta.file_type().is_file() {
            return Ok(false);
        }
        let canon_root =
            std::fs::canonicalize(&output_root).unwrap_or_else(|_| output_root.clone());
        let Ok(canon_p) = std::fs::canonicalize(&out_path) else {
            return Ok(false);
        };
        if !canon_p.starts_with(&canon_root) || canon_p == canon_root {
            warn!(path = %out_path.display(), "refusing to remove strm outside output_root");
            return Ok(false);
        }
        fs::remove_file(&canon_p).await?;
        Ok(true)
    }

    /// Targeted STRM refresh for a known set of newly organized/uploaded cloud paths without
    /// scanning the entire library tree (replaces full `run_task` in post-organizer pipelines).
    pub async fn apply_targeted_paths(
        &self,
        driver: Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        task: &StrmTaskConfig,
        cloud_paths: &[String],
        binding_generation: i64,
    ) -> Result<StrmRunReport> {
        let mut report = StrmRunReport {
            task_name: task.name.clone(),
            ..Default::default()
        };
        let root_path = normalize_cloud_path(&task.path);
        let strm_exts = build_ext_set(&global_cfg.strm_exts);
        let mut dir_cache: HashMap<String, String> = HashMap::new();
        let mut seen: HashSet<String> = HashSet::new();
        let mut updated_snapshot = if !task.name.trim().is_empty() {
            load_baseline_snapshot(&self.store, &task.name)
                .await
                .ok()
                .flatten()
        } else {
            None
        };
        let mut snap_dirty = false;

        for raw in cloud_paths {
            let norm = normalize_cloud_path(raw);
            if norm.is_empty() || !seen.insert(norm.clone()) {
                continue;
            }
            if root_path != "/"
                && norm != root_path
                && !norm.starts_with(&format!("{}/", root_path.trim_end_matches('/')))
            {
                continue;
            }
            let Some((parent_raw, file_name)) = norm.rsplit_once('/') else {
                continue;
            };
            if file_name.is_empty() {
                continue;
            }
            let ext = Path::new(file_name)
                .extension()
                .and_then(|e| e.to_str())
                .map(|e| format!(".{}", e.to_ascii_lowercase()))
                .unwrap_or_default();
            if !strm_exts.contains(&ext) {
                continue;
            }
            let parent_path = if parent_raw.is_empty() {
                "/".to_owned()
            } else {
                parent_raw.to_owned()
            };
            let dir_id = if let Some(cached) = dir_cache.get(&parent_path) {
                cached.clone()
            } else {
                match driver.get_dir_by_path(&parent_path).await {
                    Ok(dir) => {
                        dir_cache.insert(parent_path.clone(), dir.id.clone());
                        if let Some(ref mut snap) = updated_snapshot {
                            snap.dir_map.insert(dir.id.clone(), parent_path.clone());
                            snap_dirty = true;
                        }
                        dir.id
                    }
                    Err(e) => {
                        report.errors.push(format!("resolve parent {parent_path}: {e}"));
                        continue;
                    }
                }
            };

            let mut file = match driver.search_file_in_dir(&dir_id, file_name).await {
                Ok(Some(f)) => f,
                Ok(None) => {
                    report.errors.push(format!("targeted file not found: {norm}"));
                    continue;
                }
                Err(e) => {
                    report.errors.push(format!("lookup {norm}: {e}"));
                    continue;
                }
            };
            if file.path.is_empty() {
                file.path = norm.clone();
            }
            report.total_remote_files += 1;
            if !file.pick_code.is_empty() {
                report.pickcodes_cached += 1;
            }
            match self
                .apply_single_file(global_cfg, task, &file, binding_generation)
                .await
            {
                Ok(true) => report.strm_written += 1,
                Ok(false) => report.strm_unchanged += 1,
                Err(e) => {
                    report.errors.push(format!("write strm {norm}: {e}"));
                    continue;
                }
            }
            let obs = ObservedFile {
                file_id: file.id.clone(),
                path: file.path.clone(),
                name: file.name.clone(),
                size: file.size,
                sha1: file.sha1.clone(),
                pick_code: file.pick_code.clone(),
            };
            if let Some(ref mut snap) = updated_snapshot {
                if !file.id.is_empty() {
                    snap.file_map.insert(
                        file.id.clone(),
                        BaselineFileEntry {
                            path: file.path.clone(),
                            pick_code: file.pick_code.clone(),
                            name: file.name.clone(),
                            size: file.size,
                            sha1: file.sha1.clone(),
                            is_media: true,
                        },
                    );
                }
                snap.files.retain(|x| x.path != obs.path);
                snap.files.push(obs.clone());
                snap_dirty = true;
            }
            report.observed_files.push(obs);
        }

        if snap_dirty
            && let Some(ref snap) = updated_snapshot
            && let Err(e) = save_baseline_snapshot(
                &self.store,
                driver.account_name(),
                &task.output_dir,
                binding_generation,
                &snap.root_dir_id,
                snap,
            )
            .await
        {
            warn!(task = %task.name, error = %e, "failed to update baseline after targeted STRM refresh");
        }

        if report.strm_written > 0 {
            self.events.publish(
                "strm.completed",
                serde_json::json!({
                    "task_name": task.name,
                    "created": report.strm_written,
                    "deleted": 0,
                    "targeted": true,
                }),
            );
        }
        Ok(report)
    }

    async fn download_sidecar(
        &self,
        driver: &Arc<dyn StorageDriver>,
        file: &VfsFile,
        out_path: &Path,
    ) -> Result<()> {
        const SIDECAR_USER_AGENT: &str = "Hexgate-Rust/1.0";
        if file.pick_code.is_empty() {
            return Err(HexError::InvalidInput("missing pick_code for sidecar".into()));
        }
        let info = driver
            .resolve_download_with_priority(
                &file.pick_code,
                SIDECAR_USER_AGENT,
                RequestPriority::Background,
            )
            .await?;
        let mut req = self.http.get(&info.url);
        let has_ua = info
            .headers
            .keys()
            .any(|k| k.eq_ignore_ascii_case("user-agent"));
        if !has_ua {
            req = req.header(reqwest::header::USER_AGENT, SIDECAR_USER_AGENT);
        }
        for (k, v) in &info.headers {
            req = req.header(k, v);
        }
        let bytes = req
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .bytes()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;

        if let Some(parent) = out_path.parent() {
            fs::create_dir_all(parent).await?;
        }
        fs::write(out_path, &bytes).await?;
        Ok(())
    }
}

fn is_video_only_ext_set(exts: &HashSet<String>) -> bool {
    const VIDEO_EXTS: &[&str] = &[
        ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".flv", ".webm", ".m2ts", ".ts", ".rmvb",
        ".rm", ".m4v", ".mpg", ".mpeg", ".vob", ".3gp", ".asf", ".ogm", ".divx",
    ];
    !exts.is_empty() && exts.iter().all(|e| VIDEO_EXTS.contains(&e.as_str()))
}

pub fn render_strm_content(
    file: &VfsFile,
    global_cfg: &StrmConfig,
    task: &StrmTaskConfig,
) -> String {
    if task.mode.eq_ignore_ascii_case("path") {
        return file.path.clone();
    }
    let host = global_cfg.redirect_host.trim_end_matches('/');
    let storage = if task.storage_name.trim().is_empty() {
        task.storage_type.trim()
    } else {
        task.storage_name.trim()
    };
    let storage = if storage.is_empty() { "115" } else { storage };

    if task.strm_format.eq_ignore_ascii_case("pickcode") && !file.pick_code.is_empty() {
        let name_enc = urlencoding::encode(&file.name);
        if host.is_empty() {
            return format!("/d/pickcode/{}/{}", file.pick_code, name_enc);
        }
        return format!("{host}/d/pickcode/{}/{name_enc}", file.pick_code);
    }

    // Default URL path format: encode each path segment cleanly
    let encoded_segments: Vec<String> = file
        .path
        .trim_start_matches('/')
        .split('/')
        .filter(|s| !s.is_empty())
        .map(|s| urlencoding::encode(s).into_owned())
        .collect();
    let encoded_path = encoded_segments.join("/");
    let storage_enc = urlencoding::encode(storage);
    if host.is_empty() {
        format!("/d/{storage_enc}/{encoded_path}")
    } else {
        format!("{host}/d/{storage_enc}/{encoded_path}")
    }
}

pub fn replace_ext_with_strm(rel_path: &str) -> String {
    let trimmed = rel_path.trim_start_matches('/');
    match trimmed.rsplit_once('.') {
        Some((stem, _)) if !stem.ends_with('/') => format!("{stem}.strm"),
        _ => format!("{trimmed}.strm"),
    }
}

async fn write_strm_with_mode(
    path: &Path,
    content: &str,
    skip_existing: bool,
) -> std::result::Result<bool, String> {
    if skip_existing && fs::try_exists(path).await.unwrap_or(false) {
        return Ok(false);
    }
    if let Ok(existing) = fs::read_to_string(path).await
        && existing == content {
            return Ok(false);
        }
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent)
            .await
            .map_err(|e| format!("mkdir {}: {e}", parent.display()))?;
    }
    let tmp = path.with_extension("strm.tmp");
    fs::write(&tmp, content)
        .await
        .map_err(|e| format!("write {}: {e}", tmp.display()))?;
    fs::rename(&tmp, path)
        .await
        .map_err(|e| format!("rename {}: {e}", path.display()))?;
    Ok(true)
}

async fn collect_local_strm_files(root: &Path) -> Result<Vec<PathBuf>> {
    let mut out = Vec::new();
    let mut stack = vec![root.to_path_buf()];
    while let Some(dir) = stack.pop() {
        let mut rd = match fs::read_dir(&dir).await {
            Ok(rd) => rd,
            Err(_) => continue,
        };
        while let Ok(Some(entry)) = rd.next_entry().await {
            let p = entry.path();
            if let Ok(ft) = entry.file_type().await {
                if ft.is_dir() {
                    stack.push(p);
                } else if ft.is_file()
                    && p.extension()
                        .and_then(|e| e.to_str())
                        .is_some_and(|e| e.eq_ignore_ascii_case("strm"))
                {
                    out.push(p);
                }
            }
        }
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;
    use async_trait::async_trait;
    use hexgate_core::{BehaviorEvent, DownloadInfo, SpaceInfo, UploadOutcome, VfsKind};
    use hexgate_db::Database;

    struct MockDriver {
        files: Vec<VfsFile>,
    }

    #[async_trait]
    impl StorageDriver for MockDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "mock115"
        }
        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            Ok(VfsFile {
                id: "100".into(),
                name: "Media".into(),
                path: path.into(),
                is_dir: true,
                ..Default::default()
            })
        }
        async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
            Ok(self.files.clone())
        }
        async fn list_flat_tree(
            &self,
            _dir_id: &str,
            _root_path: &str,
            _file_type: Option<u8>,
        ) -> Result<Vec<VfsFile>> {
            Ok(self.files.clone())
        }
        async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
            unreachable!()
        }
        async fn mkdir(&self, _p: &str, _n: &str) -> Result<String> {
            Ok("1".into())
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
        async fn upload_file(&self, _l: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
            unreachable!()
        }
        async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
            Ok(vec![])
        }
        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
    }

    #[tokio::test]
    async fn generates_strm_skips_unchanged_and_cleans_orphans() {
        let db = Database::open_in_memory().await.unwrap();
        let events = EventBus::new(32);
        let generator = StrmGenerator::new(db.store().clone(), events);
        let tmp = tempfile::tempdir().unwrap();

        let driver = Arc::new(MockDriver {
            files: vec![VfsFile {
                id: "1".into(),
                parent_id: "100".into(),
                name: "Inception (2010).mkv".into(),
                path: "/Media/Movies/Inception (2010).mkv".into(),
                size: 10_000_000,
                is_dir: false,
                pick_code: "pc_inc123".into(),
                ..Default::default()
            }],
        });

        let global = StrmConfig {
            redirect_host: "http://127.0.0.1:2084".into(),
            ..Default::default()
        };
        let task = StrmTaskConfig {
            name: "movies".into(),
            path: "/Media".into(),
            mode: "url".into(),
            output_dir: tmp.path().to_string_lossy().into_owned(),
            strip_prefix: 1,
            strm_format: "path".into(),
            storage_name: "115".into(),
            storage_type: "115".into(),
            download_metadata: false,
            enabled: true,
            clean_orphans: true,
        };

        // Create an orphan strm file
        let orphan = tmp.path().join("Movies/Old.strm");
        tokio::fs::create_dir_all(orphan.parent().unwrap()).await.unwrap();
        tokio::fs::write(&orphan, "old").await.unwrap();

        let r1 = generator.run_task(driver.clone(), &global, &task, 1).await.unwrap();
        assert_eq!(r1.strm_written, 1);
        assert_eq!(r1.orphans_deleted, 1);
        assert_eq!(r1.pickcodes_cached, 1);
        assert_eq!(r1.observed_files.len(), 1);
        assert_eq!(r1.observed_files[0].pick_code, "pc_inc123");
        assert!(!orphan.exists());

        let snap = crate::baseline::load_baseline_snapshot(&db.store(), "movies")
            .await
            .unwrap()
            .unwrap();
        assert_eq!(snap.files.len(), 1);

        let expected = tmp.path().join("Movies/Inception (2010).strm");
        let content = tokio::fs::read_to_string(&expected).await.unwrap();
        assert_eq!(
            content,
            "http://127.0.0.1:2084/d/115/Media/Movies/Inception%20%282010%29.mkv"
        );

        // Second run skips unchanged file
        let r2 = generator.run_task(driver.clone(), &global, &task, 1).await.unwrap();
        assert_eq!(r2.strm_written, 0);
        assert_eq!(r2.strm_unchanged, 1);

        // skip_existing mode preserves manually customized strm content
        tokio::fs::write(&expected, "custom-url").await.unwrap();
        let skip_gen = generator.with_skip_existing(true);
        let r3 = skip_gen.run_task(driver, &global, &task, 1).await.unwrap();
        assert_eq!(r3.strm_written, 0);
        assert_eq!(r3.strm_unchanged, 1);
        assert_eq!(tokio::fs::read_to_string(&expected).await.unwrap(), "custom-url");
    }

    #[tokio::test]
    async fn sidecar_download_sends_matching_user_agent_header() {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let captured_header_ua = Arc::new(std::sync::Mutex::new(String::new()));
        let captured_header_ua_srv = captured_header_ua.clone();

        tokio::spawn(async move {
            if let Ok((mut sock, _)) = listener.accept().await {
                let mut buf = vec![0u8; 4096];
                if let Ok(n) = sock.read(&mut buf).await {
                    let req = String::from_utf8_lossy(&buf[..n]);
                    for line in req.lines() {
                        if let Some((k, v)) = line.split_once(':')
                            && k.trim().eq_ignore_ascii_case("user-agent")
                        {
                            *captured_header_ua_srv.lock().unwrap() = v.trim().to_owned();
                        }
                    }
                    let body = b"<movie><title>Inception</title></movie>";
                    let resp = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        body.len()
                    );
                    let _ = sock.write_all(resp.as_bytes()).await;
                    let _ = sock.write_all(body).await;
                }
            }
        });

        struct SidecarDriver {
            files: Vec<VfsFile>,
            cdn_url: String,
            resolved_ua: Arc<std::sync::Mutex<String>>,
        }

        #[async_trait]
        impl StorageDriver for SidecarDriver {
            fn kind(&self) -> VfsKind {
                VfsKind::P115
            }
            fn account_name(&self) -> &str {
                "sidecar115"
            }
            async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
                Ok(VfsFile {
                    id: "100".into(),
                    name: "Media".into(),
                    path: path.into(),
                    is_dir: true,
                    ..Default::default()
                })
            }
            async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
                Ok(self.files.clone())
            }
            async fn list_flat_tree(
                &self,
                _dir_id: &str,
                _root_path: &str,
                _file_type: Option<u8>,
            ) -> Result<Vec<VfsFile>> {
                Ok(self.files.clone())
            }
            async fn resolve_download(&self, _pc: &str, ua: &str) -> Result<DownloadInfo> {
                *self.resolved_ua.lock().unwrap() = ua.to_owned();
                Ok(DownloadInfo {
                    url: self.cdn_url.clone(),
                    headers: HashMap::new(),
                    ..Default::default()
                })
            }
            async fn mkdir(&self, _p: &str, _n: &str) -> Result<String> {
                Ok("1".into())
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
            async fn upload_file(&self, _l: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
                unreachable!()
            }
            async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
                Ok(vec![])
            }
            async fn space_info(&self) -> Result<SpaceInfo> {
                Ok(SpaceInfo::default())
            }
        }

        let db = Database::open_in_memory().await.unwrap();
        let generator = StrmGenerator::new(db.store().clone(), EventBus::new(16));
        let tmp = tempfile::tempdir().unwrap();
        let resolved_ua = Arc::new(std::sync::Mutex::new(String::new()));
        let driver = Arc::new(SidecarDriver {
            files: vec![VfsFile {
                id: "2".into(),
                parent_id: "100".into(),
                name: "Inception (2010).nfo".into(),
                path: "/Media/Movies/Inception (2010).nfo".into(),
                size: 39,
                is_dir: false,
                pick_code: "pc_nfo".into(),
                ..Default::default()
            }],
            cdn_url: format!("http://{addr}/sidecar.nfo"),
            resolved_ua: resolved_ua.clone(),
        });
        let global = StrmConfig::default();
        let task = StrmTaskConfig {
            name: "movies-meta".into(),
            path: "/Media".into(),
            mode: "url".into(),
            output_dir: tmp.path().to_string_lossy().into_owned(),
            strip_prefix: 1,
            strm_format: "path".into(),
            storage_name: "115".into(),
            storage_type: "115".into(),
            download_metadata: true,
            enabled: true,
            clean_orphans: false,
        };

        let rep = generator.run_task(driver, &global, &task, 1).await.unwrap();
        assert_eq!(rep.metadata_downloaded, 1);
        assert!(rep.errors.is_empty());

        let r_ua = resolved_ua.lock().unwrap().clone();
        let h_ua = captured_header_ua.lock().unwrap().clone();
        assert_eq!(r_ua, "Hexgate-Rust/1.0");
        assert_eq!(h_ua, r_ua, "CDN download UA must match resolve_download UA");

        let nfo_path = tmp.path().join("Movies/Inception (2010).nfo");
        assert_eq!(
            tokio::fs::read_to_string(&nfo_path).await.unwrap(),
            "<movie><title>Inception</title></movie>"
        );
    }
}
