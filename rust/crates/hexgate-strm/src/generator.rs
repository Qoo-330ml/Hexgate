use std::collections::{HashMap, HashSet};
use std::path::{Component, Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

use futures_util::stream::{self, StreamExt};
use hexgate_core::budget::RequestPriority;
use hexgate_core::{
    build_ext_set, expected_strm_rel_path, normalize_cloud_path, relative_strm_path,
    shorten_output_rel_path, EventBus, HexError, Result, StorageDriver, StrmConfig,
    StrmTaskConfig, VfsFile, VfsKind,
};
use hexgate_db::Store;
use serde::{Deserialize, Serialize};
use tokio::fs;
use tokio::sync::watch;
use tracing::{info, warn};

use crate::baseline::{
    load_baseline_snapshot, save_baseline_snapshot, BaselineFileEntry, BaselineSnapshot,
    ObservedFile,
};

const SIDECAR_USER_AGENT: &str = "Hexgate-Rust/1.0";
const NON_115_SIDECAR_CONCURRENCY: usize = 4;

static ATOMIC_TMP_SEQ: AtomicU64 = AtomicU64::new(1);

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

/// Optional execution controls for [`StrmGenerator::run_task_with_options`].
#[derive(Clone, Default)]
pub struct StrmRunOptions {
    /// All configured STRM output directories across tasks (for shared/nested directory orphan protection).
    /// When empty, automatically falls back to `global_cfg.tasks`.
    pub all_output_dirs: Vec<String>,
    /// Optional cooperative cancellation signal (`true` = cancelled).
    pub cancel: Option<watch::Receiver<bool>>,
    /// Optional explicit account key (e.g. `uid:12345`) for baseline persistence; defaults to `driver.account_name()`.
    pub account_key: Option<String>,
    /// Optional explicit baseline key override; defaults to `task.name`.
    pub baseline_task_key: Option<String>,
}

impl StrmRunOptions {
    fn is_cancelled(&self) -> bool {
        self.cancel.as_ref().is_some_and(|rx| *rx.borrow())
    }
}

#[derive(Clone)]
pub struct StrmGenerator {
    store: Store,
    events: EventBus,
    http: reqwest::Client,
    write_concurrency: usize,
    skip_existing_override: Option<bool>,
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
            skip_existing_override: None,
        }
    }

    pub fn with_concurrency(mut self, concurrency: usize) -> Self {
        self.write_concurrency = concurrency.max(1);
        self
    }

    /// Explicitly override per-task `task.mode` (`skip`/`overwrite`).
    /// When unset (default), [`StrmTaskConfig::is_skip_mode`] governs whether existing `.strm`
    /// files are skipped or overwritten.
    pub fn with_skip_existing(mut self, skip_existing: bool) -> Self {
        self.skip_existing_override = Some(skip_existing);
        self
    }

    /// Resolve an effective non-zero binding generation by querying SQLite's global high-water
    /// mark whenever `requested <= 0`.
    pub async fn resolve_binding_generation(&self, requested: i64) -> i64 {
        if requested > 0 {
            return requested;
        }
        self.store
            .get_binding_generation_high_water()
            .await
            .unwrap_or(1)
            .max(1)
    }

    fn effective_skip_existing(&self, task: &StrmTaskConfig) -> bool {
        self.skip_existing_override
            .unwrap_or_else(|| task.is_skip_mode())
    }

    /// Execute a full flat-tree STRM generation run for one task.
    pub async fn run_task(
        &self,
        driver: Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        task: &StrmTaskConfig,
        binding_generation: i64,
    ) -> Result<StrmRunReport> {
        self.run_task_with_options(
            driver,
            global_cfg,
            task,
            binding_generation,
            StrmRunOptions::default(),
        )
        .await
    }

    /// Execute a full flat-tree STRM generation run with shared/nested directory orphan guards,
    /// cooperative cancellation, and optional multi-account baseline scoping.
    pub async fn run_task_with_options(
        &self,
        driver: Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        task: &StrmTaskConfig,
        binding_generation: i64,
        opts: StrmRunOptions,
    ) -> Result<StrmRunReport> {
        let effective_gen = self.resolve_binding_generation(binding_generation).await;
        let mut report = StrmRunReport {
            task_name: task.name.clone(),
            ..Default::default()
        };

        let record_id = self
            .store
            .create_strm_task_record(&task.name, effective_gen)
            .await?;

        if opts.is_cancelled() {
            let _ = self
                .store
                .finish_strm_task_record(record_id, "cancelled", 0, 0, "cancelled before start")
                .await;
            return Err(HexError::Other("STRM task cancelled".into()));
        }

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
        let output_dir_str = effective_output_dir(task, global_cfg);
        let output_root = PathBuf::from(&output_dir_str);
        fs::create_dir_all(&output_root).await?;

        // 1. Batch-cache path -> pick_code mappings in SQLite with real binding_generation
        let mut pickcode_pairs = Vec::with_capacity(files.len());
        for f in &files {
            if !f.is_dir && !f.pick_code.is_empty() && !f.path.is_empty() {
                pickcode_pairs.push((normalize_cloud_path(&f.path), f.pick_code.clone()));
            }
        }
        if !pickcode_pairs.is_empty() {
            report.pickcodes_cached = self
                .store
                .upsert_path_pickcodes_batch(&pickcode_pairs, effective_gen)
                .await?;
        }

        // 2. Partition into STRM targets and optional metadata sidecars, and build incremental index
        let mut expected_strm_paths = HashSet::new();
        let mut strm_jobs: Vec<(PathBuf, String)> = Vec::new();
        let mut meta_jobs: Vec<(VfsFile, PathBuf)> = Vec::new();
        let mut file_map: HashMap<String, BaselineFileEntry> = HashMap::with_capacity(files.len());

        for mut f in files {
            if !f.path.is_empty() {
                f.path = normalize_cloud_path(&f.path);
            }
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

            if is_media {
                match resolve_strm_output_path(&output_root, &f.path, &root_path, task.strip_prefix)
                {
                    Ok(Some((_rel, out_path))) => {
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
                    }
                    Ok(None) => {}
                    Err(e) => report.errors.push(format!("unsafe strm path {}: {e}", f.path)),
                }
            } else if task.download_metadata && meta_exts.contains(&ext) {
                match resolve_sidecar_output_path(
                    &output_root,
                    &f.path,
                    &root_path,
                    task.strip_prefix,
                ) {
                    Ok(Some((_rel, out_path))) => {
                        meta_jobs.push((f, out_path));
                    }
                    Ok(None) => {}
                    Err(e) => report
                        .errors
                        .push(format!("unsafe sidecar path {}: {e}", f.path)),
                }
            }
        }

        if opts.is_cancelled() {
            let _ = self
                .store
                .finish_strm_task_record(
                    record_id,
                    "cancelled",
                    report.total_remote_files as i64,
                    0,
                    "cancelled before writing strm",
                )
                .await;
            return Err(HexError::Other("STRM task cancelled".into()));
        }

        // 3. Concurrent bounded atomic STRM writes respecting task.mode (skip vs overwrite)
        let skip_existing = self.effective_skip_existing(task);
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

        // 4. Optional metadata sidecar downloads:
        //    - Non-115 drivers: bounded concurrency (4 workers) without 115's 1 QPS cap
        //    - 115 drivers: paced at <= 1 QPS with Background priority
        if task.download_metadata && !meta_jobs.is_empty() && !opts.is_cancelled() {
            let is_115 = matches!(driver.kind(), VfsKind::P115 | VfsKind::P115Open);
            if !is_115 && meta_jobs.len() > 1 {
                let mut pending_meta = Vec::new();
                for (file, out_path) in meta_jobs {
                    if let Ok(meta) = fs::metadata(&out_path).await
                        && meta.is_file()
                        && meta.len() > 0
                    {
                        report.metadata_skipped += 1;
                        continue;
                    }
                    pending_meta.push((file, out_path));
                }
                let dl_results: Vec<std::result::Result<(), String>> = stream::iter(pending_meta)
                    .map(|(file, out_path)| {
                        let this = self.clone();
                        let drv = driver.clone();
                        async move {
                            this.download_sidecar(&drv, &file, &out_path)
                                .await
                                .map_err(|e| format!("sidecar {}: {e}", file.path))
                        }
                    })
                    .buffer_unordered(NON_115_SIDECAR_CONCURRENCY)
                    .collect()
                    .await;
                for res in dl_results {
                    match res {
                        Ok(()) => report.metadata_downloaded += 1,
                        Err(e) => report.errors.push(e),
                    }
                }
            } else {
                let mut last_dl_at: Option<tokio::time::Instant> = None;
                for (file, out_path) in meta_jobs {
                    if opts.is_cancelled() {
                        break;
                    }
                    if let Ok(meta) = fs::metadata(&out_path).await
                        && meta.is_file()
                        && meta.len() > 0
                    {
                        report.metadata_skipped += 1;
                        continue;
                    }
                    if is_115
                        && let Some(prev) = last_dl_at
                    {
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
        }

        // 5. Safe orphan cleanup with multi-layer circuit breaker + multi-task shared/nested guards:
        //    - Shared output_dir guard: if >= 2 configured tasks share the same output_dir, skip deletion
        //    - Nested output_dir guard: exclude subdirectories owned by sibling tasks
        //    - Generation fencing: if binding_generation advanced mid-run, skip deletion
        //    - Never clean when scan had errors, was cancelled, or remote returned zero files
        //    - Coverage guard: require >= 80% retention on non-trivial libraries (>= 5 files)
        //    - Per-run hard cap: refuse automatic deletion if > 50 orphans in a single pass
        //    - Symlink escape guard: canonicalize and confirm every target stays strictly inside output_root
        if task.clean_orphans && !opts.is_cancelled() {
            let configured_dirs = collect_configured_output_dirs(global_cfg, &opts.all_output_dirs);
            let (is_shared_dir, excluded_nested) =
                collect_excluded_nested_roots(&output_root, &configured_dirs);

            let latest_gen = self
                .store
                .get_binding_generation_high_water()
                .await
                .unwrap_or(effective_gen);
            let gen_changed = binding_generation <= 0 && latest_gen > effective_gen;

            if is_shared_dir || gen_changed {
                let existing_strms =
                    collect_local_strm_files_excluding(&output_root, &excluded_nested).await?;
                let has_orphans = existing_strms
                    .iter()
                    .any(|p| !expected_strm_paths.contains(p));
                if has_orphans || is_shared_dir {
                    report.orphan_guard_triggered = true;
                    warn!(
                        task = %task.name,
                        shared_dir = is_shared_dir,
                        gen_changed,
                        output_dir = %output_root.display(),
                        "orphan deletion guard triggered (shared output_dir or generation fence)"
                    );
                }
            } else {
                let existing_strms =
                    collect_local_strm_files_excluding(&output_root, &excluded_nested).await?;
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
                    let scan_unhealthy =
                        !report.errors.is_empty() || report.total_remote_files == 0;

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
                        let canon_excluded: Vec<PathBuf> = excluded_nested
                            .iter()
                            .map(|p| std::fs::canonicalize(p).unwrap_or_else(|_| p.clone()))
                            .collect();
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
                            if canon_excluded.iter().any(|ex| canon_p.starts_with(ex)) {
                                warn!(path = %p.display(), "skipping orphan owned by nested sibling task");
                                continue;
                            }
                            if fs::remove_file(&canon_p).await.is_ok() {
                                report.orphans_deleted += 1;
                            }
                        }
                    }
                }
            }
        }

        let processed = (report.strm_written + report.strm_unchanged) as i64;
        let baseline_key = opts
            .baseline_task_key
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(task.name.trim());
        let account_key = opts
            .account_key
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| driver.account_name());

        if !baseline_key.is_empty() && !opts.is_cancelled() {
            let now_ts = chrono::Utc::now().timestamp();
            let snapshot = BaselineSnapshot {
                task_key: baseline_key.to_owned(),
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
                account_key,
                &output_dir_str,
                effective_gen,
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
            format!(
                "{} errors (first: {})",
                report.errors.len(),
                report.errors[0]
            )
        };
        let final_status = if opts.is_cancelled() {
            "cancelled"
        } else {
            "completed"
        };
        self.store
            .finish_strm_task_record(
                record_id,
                final_status,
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
            generation = effective_gen,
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

        let effective_gen = self.resolve_binding_generation(binding_generation).await;
        let norm_path = normalize_cloud_path(&file.path);
        if !file.pick_code.is_empty() {
            let _ = self
                .store
                .upsert_path_pickcodes_batch(
                    &[(norm_path.clone(), file.pick_code.clone())],
                    effective_gen,
                )
                .await?;
        }

        let output_root = PathBuf::from(effective_output_dir(task, global_cfg));
        fs::create_dir_all(&output_root).await?;
        let root_path = normalize_cloud_path(&task.path);
        let Some((_rel, out_path)) =
            resolve_strm_output_path(&output_root, &norm_path, &root_path, task.strip_prefix)?
        else {
            return Ok(false);
        };
        let mut normalized_file = file.clone();
        normalized_file.path = norm_path;
        let content = render_strm_content(&normalized_file, global_cfg, task);
        let skip_existing = self.effective_skip_existing(task);
        write_strm_with_mode(&out_path, &content, skip_existing)
            .await
            .map_err(HexError::Other)
    }

    /// Download a single metadata sidecar file (e.g. `.nfo`, `.srt`, `.jpg`) atomically.
    /// Returns `Ok(true)` if downloaded, `Ok(false)` if skipped (existing non-empty or not metadata).
    pub async fn download_single_sidecar(
        &self,
        driver: &Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        task: &StrmTaskConfig,
        file: &VfsFile,
    ) -> Result<bool> {
        if !task.download_metadata
            || file.is_dir
            || file.name.trim().is_empty()
            || file.path.trim().is_empty()
        {
            return Ok(false);
        }
        let meta_exts = build_ext_set(&global_cfg.metadata_exts);
        let ext = Path::new(&file.name)
            .extension()
            .and_then(|e| e.to_str())
            .map(|e| format!(".{}", e.to_ascii_lowercase()))
            .unwrap_or_default();
        if !meta_exts.contains(&ext) {
            return Ok(false);
        }

        let output_root = PathBuf::from(effective_output_dir(task, global_cfg));
        fs::create_dir_all(&output_root).await?;
        let root_path = normalize_cloud_path(&task.path);
        let norm_path = normalize_cloud_path(&file.path);
        let Some((_rel, out_path)) =
            resolve_sidecar_output_path(&output_root, &norm_path, &root_path, task.strip_prefix)?
        else {
            return Ok(false);
        };
        if let Ok(meta) = fs::metadata(&out_path).await
            && meta.is_file()
            && meta.len() > 0
        {
            return Ok(false);
        }
        let mut normalized_file = file.clone();
        normalized_file.path = norm_path;
        self.download_sidecar(driver, &normalized_file, &out_path)
            .await?;
        Ok(true)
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
        let root_path = normalize_cloud_path(&task.path);
        let Some((_rel, out_path)) =
            resolve_strm_output_path(&output_root, cloud_path, &root_path, task.strip_prefix)?
        else {
            return Ok(false);
        };
        remove_confined_file(&output_root, &out_path).await
    }

    /// Safely remove a single sidecar file corresponding to `cloud_path`.
    pub async fn remove_single_sidecar(
        &self,
        global_cfg: &StrmConfig,
        task: &StrmTaskConfig,
        cloud_path: &str,
    ) -> Result<bool> {
        let output_root = PathBuf::from(effective_output_dir(task, global_cfg));
        if !fs::try_exists(&output_root).await.unwrap_or(false) {
            return Ok(false);
        }
        let root_path = normalize_cloud_path(&task.path);
        let Some((_rel, out_path)) =
            resolve_sidecar_output_path(&output_root, cloud_path, &root_path, task.strip_prefix)?
        else {
            return Ok(false);
        };
        remove_confined_file(&output_root, &out_path).await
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
        let effective_gen = self.resolve_binding_generation(binding_generation).await;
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
            let Some(norm) = remap_entry_path_to_root(raw, &root_path) else {
                continue;
            };
            if norm.is_empty() || !seen.insert(norm.clone()) {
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
                        report
                            .errors
                            .push(format!("resolve parent {parent_path}: {e}"));
                        continue;
                    }
                }
            };

            let mut file = match driver.search_file_in_dir(&dir_id, file_name).await {
                Ok(Some(f)) => f,
                Ok(None) => {
                    report
                        .errors
                        .push(format!("targeted file not found: {norm}"));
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
                .apply_single_file(global_cfg, task, &file, effective_gen)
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
                &effective_output_dir(task, global_cfg),
                effective_gen,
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
        let download_key = resolve_sidecar_download_key(driver, file).await?;
        let info = driver
            .resolve_download_with_priority(
                &download_key,
                SIDECAR_USER_AGENT,
                RequestPriority::Background,
            )
            .await?;

        let bytes = if let Some(local_src) = info.url.strip_prefix("file://") {
            fs::read(local_src).await?
        } else {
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
            req.send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?
                .error_for_status()
                .map_err(|e| HexError::upstream(e.to_string()))?
                .bytes()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?
                .to_vec()
        };

        write_bytes_atomic(out_path, &bytes).await
    }
}

async fn resolve_sidecar_download_key(
    driver: &Arc<dyn StorageDriver>,
    file: &VfsFile,
) -> Result<String> {
    if !file.pick_code.trim().is_empty() {
        return Ok(file.pick_code.trim().to_owned());
    }
    match driver.kind() {
        VfsKind::P115 | VfsKind::P115Open => {
            if !file.parent_id.trim().is_empty()
                && !file.name.trim().is_empty()
                && let Ok(Some(found)) = driver
                    .search_file_in_dir(&file.parent_id, &file.name)
                    .await
                && !found.pick_code.trim().is_empty()
            {
                return Ok(found.pick_code.trim().to_owned());
            }
            Err(HexError::InvalidInput(
                "missing pick_code for 115 sidecar".into(),
            ))
        }
        // Path-based drivers resolve downloads directly by cloud path.
        VfsKind::OpenList | VfsKind::WebDav | VfsKind::Local => {
            if !file.path.trim().is_empty() {
                Ok(normalize_cloud_path(&file.path))
            } else if !file.id.trim().is_empty() {
                Ok(file.id.trim().to_owned())
            } else {
                Err(HexError::InvalidInput(
                    "missing path/id for non-115 sidecar".into(),
                ))
            }
        }
        // ID-based non-115 cloud drivers (123pan, Alipan, Cloud189, Guangya) accept file_id or path.
        VfsKind::Pan123 | VfsKind::Alipan | VfsKind::Cloud189 | VfsKind::Guangya => {
            if !file.id.trim().is_empty() {
                Ok(file.id.trim().to_owned())
            } else if !file.path.trim().is_empty() {
                Ok(normalize_cloud_path(&file.path))
            } else {
                Err(HexError::InvalidInput(
                    "missing file_id/path for non-115 sidecar".into(),
                ))
            }
        }
    }
}

fn effective_output_dir(task: &StrmTaskConfig, global_cfg: &StrmConfig) -> String {
    if !task.output_dir.trim().is_empty() {
        task.output_dir.trim().to_owned()
    } else {
        global_cfg.output_dir.trim().to_owned()
    }
}

fn is_video_only_ext_set(exts: &HashSet<String>) -> bool {
    const VIDEO_EXTS: &[&str] = &[
        ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".flv", ".webm", ".m2ts", ".ts", ".rmvb", ".rm",
        ".m4v", ".mpg", ".mpeg", ".vob", ".3gp", ".asf", ".ogm", ".divx",
    ];
    !exts.is_empty() && exts.iter().all(|e| VIDEO_EXTS.contains(&e.as_str()))
}

/// Resolve the redirect host URL, appending `:{redirect_port}` when the host omits an explicit
/// port (matching Go's `RedirectHostForPort` / `StandardSTRMHostForPort`).
pub fn effective_redirect_host(redirect_host: &str, redirect_port: u16) -> String {
    let trimmed = redirect_host.trim().trim_end_matches('/');
    if trimmed.is_empty() {
        return String::new();
    }
    let (scheme, rest) = if let Some(r) = trimmed.strip_prefix("https://") {
        ("https://", r)
    } else if let Some(r) = trimmed.strip_prefix("http://") {
        ("http://", r)
    } else {
        ("http://", trimmed)
    };

    let (authority, path_suffix) = match rest.find('/') {
        Some(idx) => (&rest[..idx], &rest[idx..]),
        None => (rest, ""),
    };
    if authority.is_empty() {
        return String::new();
    }

    let has_port = if let Some(bracket_end) = authority.find(']') {
        authority[bracket_end + 1..].starts_with(':')
    } else if let Some((_h, p)) = authority.rsplit_once(':') {
        !p.is_empty() && p.bytes().all(|b| b.is_ascii_digit())
    } else {
        false
    };

    if has_port || redirect_port == 0 {
        format!("{scheme}{authority}{path_suffix}")
    } else {
        format!("{scheme}{authority}:{redirect_port}{path_suffix}")
    }
}

/// Render `.strm` file URL content aligned with Go's `internal/strm/generator.go`:
/// - Non-115 custom storage: `{host}/strm/api/302?storage={storage}&path={encoded_path}`
/// - 115 + `pickcode` format: `{host}/strm/api/302?pickcode={pc}&path={encoded_path}`
/// - 115 + `path` format (or empty pick_code): `{host}/strm/api/302?path={encoded_path}`
pub fn render_strm_content(
    file: &VfsFile,
    global_cfg: &StrmConfig,
    task: &StrmTaskConfig,
) -> String {
    let host = effective_redirect_host(&global_cfg.redirect_host, task.effective_redirect_port());
    let norm_path = normalize_cloud_path(&file.path);
    let encoded_path = urlencoding::encode(&norm_path);

    let storage_type = task.storage_type.trim();
    let is_custom_storage = !storage_type.is_empty()
        && !storage_type.eq_ignore_ascii_case("115")
        && !storage_type.eq_ignore_ascii_case("115open");

    if is_custom_storage {
        let storage = if !task.storage_name.trim().is_empty() {
            task.storage_name.trim()
        } else {
            storage_type
        };
        let storage_enc = urlencoding::encode(storage);
        return if host.is_empty() {
            format!("/strm/api/302?storage={storage_enc}&path={encoded_path}")
        } else {
            format!("{host}/strm/api/302?storage={storage_enc}&path={encoded_path}")
        };
    }

    if task.effective_strm_format() == "pickcode" && !file.pick_code.trim().is_empty() {
        let pc_enc = urlencoding::encode(file.pick_code.trim());
        return if host.is_empty() {
            format!("/strm/api/302?pickcode={pc_enc}&path={encoded_path}")
        } else {
            format!("{host}/strm/api/302?pickcode={pc_enc}&path={encoded_path}")
        };
    }

    if host.is_empty() {
        format!("/strm/api/302?path={encoded_path}")
    } else {
        format!("{host}/strm/api/302?path={encoded_path}")
    }
}

pub fn replace_ext_with_strm(rel_path: &str) -> String {
    let trimmed = rel_path.trim_start_matches('/');
    match trimmed.rsplit_once('.') {
        Some((stem, _)) if !stem.ends_with('/') => format!("{stem}.strm"),
        _ => format!("{trimmed}.strm"),
    }
}

/// Resolve the local output path for a `.strm` file using Go's `pkg/strmpath` rules:
/// 1. Strip `task_root` prefix first, then `strip_prefix` levels (`relative_strm_path`)
/// 2. Replace extension with `.strm` and shorten every >240B segment with `~<sha1_10>` (`expected_strm_rel_path`)
/// 3. Confine strictly within `output_root`
pub fn resolve_strm_output_path(
    output_root: &Path,
    cloud_path: &str,
    task_root: &str,
    strip_prefix: usize,
) -> Result<Option<(String, PathBuf)>> {
    let rel = expected_strm_rel_path(cloud_path, task_root, strip_prefix)?;
    if rel.is_empty() {
        return Ok(None);
    }
    let full = join_confined_rel_path(output_root, &rel)?;
    Ok(Some((rel, full)))
}

/// Resolve the local output path for a metadata sidecar file (`.nfo`, `.srt`, `.jpg`, etc.).
pub fn resolve_sidecar_output_path(
    output_root: &Path,
    cloud_path: &str,
    task_root: &str,
    strip_prefix: usize,
) -> Result<Option<(String, PathBuf)>> {
    let rel = relative_strm_path(cloud_path, task_root, strip_prefix);
    if rel.is_empty() {
        return Ok(None);
    }
    let shortened = shorten_output_rel_path(&rel);
    if shortened.is_empty() {
        return Ok(None);
    }
    let full = join_confined_rel_path(output_root, &shortened)?;
    Ok(Some((shortened, full)))
}

fn join_confined_rel_path(root: &Path, rel: &str) -> Result<PathBuf> {
    let mut out = root.to_path_buf();
    let mut pushed = 0usize;
    for comp in Path::new(rel).components() {
        match comp {
            Component::Normal(seg) => {
                out.push(seg);
                pushed += 1;
            }
            Component::CurDir => {}
            Component::ParentDir | Component::RootDir | Component::Prefix(_) => {
                return Err(HexError::InvalidInput(format!(
                    "refusing unsafe output relative path: {rel}"
                )));
            }
        }
    }
    if pushed == 0 {
        return Err(HexError::InvalidInput("empty output path".into()));
    }
    Ok(out)
}

fn remap_entry_path_to_root(entry_path: &str, root_path: &str) -> Option<String> {
    let norm = normalize_cloud_path(entry_path);
    let root = normalize_cloud_path(root_path);
    if norm.is_empty() {
        return None;
    }
    if root == "/" || norm == root || norm.starts_with(&format!("{root}/")) {
        return Some(norm);
    }
    let root_parts: Vec<&str> = root
        .trim_start_matches('/')
        .split('/')
        .filter(|s| !s.is_empty())
        .collect();
    let entry_parts: Vec<&str> = norm
        .trim_start_matches('/')
        .split('/')
        .filter(|s| !s.is_empty())
        .collect();
    for i in 1..root_parts.len() {
        let suffix = &root_parts[i..];
        if suffix.len() >= entry_parts.len() {
            continue;
        }
        if suffix
            .iter()
            .zip(entry_parts.iter())
            .all(|(a, b)| a.eq_ignore_ascii_case(b))
        {
            let prefix = root_parts[..i].join("/");
            return Some(normalize_cloud_path(&format!("/{prefix}{norm}")));
        }
    }
    None
}

/// Atomically write `bytes` to `path` via a unique sibling `.tmp` file in the same directory
/// followed by `rename`.
pub async fn write_bytes_atomic(path: &Path, bytes: &[u8]) -> Result<()> {
    let parent = path.parent().unwrap_or_else(|| Path::new("."));
    fs::create_dir_all(parent).await?;
    let file_name = path
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or("hexgate");
    let seq = ATOMIC_TMP_SEQ.fetch_add(1, Ordering::Relaxed);
    let pid = std::process::id();
    let tmp_name = format!(".{file_name}.{pid}.{seq}.tmp");
    let tmp_path = parent.join(tmp_name);
    if let Err(e) = fs::write(&tmp_path, bytes).await {
        let _ = fs::remove_file(&tmp_path).await;
        return Err(e.into());
    }
    if let Err(e) = fs::rename(&tmp_path, path).await {
        let _ = fs::remove_file(&tmp_path).await;
        return Err(e.into());
    }
    Ok(())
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
        && existing == content
    {
        return Ok(false);
    }
    write_bytes_atomic(path, content.as_bytes())
        .await
        .map_err(|e| format!("atomic write {}: {e}", path.display()))?;
    Ok(true)
}

async fn remove_confined_file(output_root: &Path, out_path: &Path) -> Result<bool> {
    let Ok(meta) = fs::symlink_metadata(out_path).await else {
        return Ok(false);
    };
    if !meta.file_type().is_file() {
        return Ok(false);
    }
    let canon_root = std::fs::canonicalize(output_root).unwrap_or_else(|_| output_root.to_path_buf());
    let Ok(canon_p) = std::fs::canonicalize(out_path) else {
        return Ok(false);
    };
    if !canon_p.starts_with(&canon_root) || canon_p == canon_root {
        warn!(path = %out_path.display(), "refusing to remove file outside output_root");
        return Ok(false);
    }
    fs::remove_file(&canon_p).await?;
    Ok(true)
}

fn collect_configured_output_dirs(global_cfg: &StrmConfig, explicit: &[String]) -> Vec<String> {
    if !explicit.is_empty() {
        return explicit
            .iter()
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty())
            .collect();
    }
    global_cfg
        .tasks
        .iter()
        .map(|t| effective_output_dir(t, global_cfg))
        .filter(|s| !s.is_empty())
        .collect()
}

fn normalize_dir_for_compare(p: &Path) -> PathBuf {
    std::fs::canonicalize(p).unwrap_or_else(|_| {
        let mut out = PathBuf::new();
        for comp in p.components() {
            match comp {
                Component::CurDir => {}
                Component::ParentDir => {
                    out.pop();
                }
                other => out.push(other),
            }
        }
        out
    })
}

/// Detect whether `output_root` is shared by multiple STRM tasks (`>= 2` identical entries in
/// `all_output_dirs`) and compute all strictly nested sibling task output roots to exclude from
/// orphan cleanup (matching Go `strmOutputTaskCount` + `nestedCleanupRoots`).
pub fn collect_excluded_nested_roots(
    output_root: &Path,
    all_output_dirs: &[String],
) -> (bool, Vec<PathBuf>) {
    let norm_self = normalize_dir_for_compare(output_root);
    let mut same_count = 0usize;
    let mut nested = Vec::new();
    let mut seen_nested = HashSet::new();

    for raw in all_output_dirs {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            continue;
        }
        let cand = normalize_dir_for_compare(Path::new(trimmed));
        if cand == norm_self {
            same_count += 1;
        } else if cand.starts_with(&norm_self) && seen_nested.insert(cand.clone()) {
            nested.push(cand);
        }
    }
    nested.sort();
    (same_count > 1, nested)
}

async fn collect_local_strm_files_excluding(
    root: &Path,
    excluded_roots: &[PathBuf],
) -> Result<Vec<PathBuf>> {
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
                    let norm_p = normalize_dir_for_compare(&p);
                    if excluded_roots.iter().any(|ex| norm_p == *ex || norm_p.starts_with(ex)) {
                        continue;
                    }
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
    use async_trait::async_trait;
    use hexgate_core::{BehaviorEvent, DownloadInfo, SpaceInfo, UploadOutcome, VfsKind};
    use hexgate_db::Database;
    use std::collections::HashMap;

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

    #[test]
    fn renders_pickcode_path_and_custom_storage_strm_urls_with_redirect_port() {
        let global_no_port = StrmConfig {
            redirect_host: "http://192.168.1.10".into(),
            ..Default::default()
        };
        let file = VfsFile {
            id: "1".into(),
            name: "Inception (2010).mkv".into(),
            path: "/Media/Movies/Inception (2010).mkv".into(),
            pick_code: "pc_inc123".into(),
            ..Default::default()
        };

        // 1. pickcode format appends redirect_port when host omits port & preserves remote path
        let task_pc = StrmTaskConfig {
            strm_format: "pickcode".into(),
            redirect_port: 2077,
            ..Default::default()
        };
        assert_eq!(
            render_strm_content(&file, &global_no_port, &task_pc),
            "http://192.168.1.10:2077/strm/api/302?pickcode=pc_inc123&path=%2FMedia%2FMovies%2FInception%20%282010%29.mkv"
        );

        // 2. host with explicit port preserves its own port
        let global_with_port = StrmConfig {
            redirect_host: "http://127.0.0.1:2084".into(),
            ..Default::default()
        };
        assert_eq!(
            render_strm_content(&file, &global_with_port, &task_pc),
            "http://127.0.0.1:2084/strm/api/302?pickcode=pc_inc123&path=%2FMedia%2FMovies%2FInception%20%282010%29.mkv"
        );

        // 3. path format matches Go internal/strm `/strm/api/302?path=...`
        let task_path = StrmTaskConfig {
            strm_format: "path".into(),
            ..Default::default()
        };
        assert_eq!(
            render_strm_content(&file, &global_no_port, &task_path),
            "http://192.168.1.10:2083/strm/api/302?path=%2FMedia%2FMovies%2FInception%20%282010%29.mkv"
        );

        // 4. non-115 custom storage includes storage parameter
        let task_webdav = StrmTaskConfig {
            storage_type: "webdav".into(),
            storage_name: "nas-dav".into(),
            ..Default::default()
        };
        assert_eq!(
            render_strm_content(&file, &global_no_port, &task_webdav),
            "http://192.168.1.10:2083/strm/api/302?storage=nas-dav&path=%2FMedia%2FMovies%2FInception%20%282010%29.mkv"
        );
    }

    #[tokio::test]
    async fn generates_strm_skips_unchanged_respects_mode_and_cleans_orphans() {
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
        // Strips task.path ("/Media") first -> "Movies/Inception (2010).mkv" (strip_prefix=0)
        let mut task = StrmTaskConfig {
            name: "movies".into(),
            path: "/Media".into(),
            mode: "skip".into(),
            output_dir: tmp.path().to_string_lossy().into_owned(),
            strip_prefix: 0,
            strm_format: "pickcode".into(),
            storage_name: "115".into(),
            storage_type: "115".into(),
            download_metadata: false,
            enabled: true,
            clean_orphans: true,
            ..Default::default()
        };

        // Create an orphan strm file
        let orphan = tmp.path().join("Movies/Old.strm");
        tokio::fs::create_dir_all(orphan.parent().unwrap())
            .await
            .unwrap();
        tokio::fs::write(&orphan, "old").await.unwrap();

        // Passing 0 auto-resolves real binding_generation from DB high-water mark (>= 1)
        let r1 = generator.run_task(driver.clone(), &global, &task, 0).await.unwrap();
        assert_eq!(r1.strm_written, 1);
        assert_eq!(r1.orphans_deleted, 1);
        assert_eq!(r1.pickcodes_cached, 1);
        assert_eq!(r1.observed_files.len(), 1);
        assert_eq!(r1.observed_files[0].pick_code, "pc_inc123");
        assert!(!orphan.exists());

        let snap_meta = crate::baseline::load_baseline_snapshot_with_meta(&db.store(), "movies")
            .await
            .unwrap()
            .unwrap();
        assert_eq!(snap_meta.binding_generation, 1);
        assert_eq!(snap_meta.snapshot.files.len(), 1);

        let expected = tmp.path().join("Movies/Inception (2010).strm");
        let content = tokio::fs::read_to_string(&expected).await.unwrap();
        assert_eq!(
            content,
            "http://127.0.0.1:2084/strm/api/302?pickcode=pc_inc123&path=%2FMedia%2FMovies%2FInception%20%282010%29.mkv"
        );

        // Second run skips unchanged file
        let r2 = generator.run_task(driver.clone(), &global, &task, 0).await.unwrap();
        assert_eq!(r2.strm_written, 0);
        assert_eq!(r2.strm_unchanged, 1);

        // task.mode = "skip" preserves manually customized strm content
        tokio::fs::write(&expected, "custom-url").await.unwrap();
        let r3 = generator.run_task(driver.clone(), &global, &task, 0).await.unwrap();
        assert_eq!(r3.strm_written, 0);
        assert_eq!(r3.strm_unchanged, 1);
        assert_eq!(tokio::fs::read_to_string(&expected).await.unwrap(), "custom-url");

        // task.mode = "overwrite" overwrites customized strm content back to generated URL
        task.mode = "overwrite".into();
        let r4 = generator.run_task(driver, &global, &task, 0).await.unwrap();
        assert_eq!(r4.strm_written, 1);
        assert_eq!(tokio::fs::read_to_string(&expected).await.unwrap(), content);
    }

    #[tokio::test]
    async fn strips_task_root_then_strip_prefix_and_shortens_overlong_names() {
        let db = Database::open_in_memory().await.unwrap();
        let generator = StrmGenerator::new(db.store().clone(), EventBus::new(16));
        let tmp = tempfile::tempdir().unwrap();

        let long_name = format!("{}Episode01.mkv", "王牌部队".repeat(30));
        let driver = Arc::new(MockDriver {
            files: vec![VfsFile {
                id: "10".into(),
                parent_id: "100".into(),
                name: long_name.clone(),
                path: format!("/Media/Shows/Sub/{long_name}"),
                size: 5000,
                is_dir: false,
                pick_code: "pc_long".into(),
                ..Default::default()
            }],
        });
        let task = StrmTaskConfig {
            name: "shows".into(),
            path: "/Media/Shows".into(),
            strip_prefix: 1, // strips "Sub" AFTER stripping "/Media/Shows"
            output_dir: tmp.path().to_string_lossy().into_owned(),
            ..Default::default()
        };
        let rep = generator
            .run_task(driver, &StrmConfig::default(), &task, 1)
            .await
            .unwrap();
        assert_eq!(rep.strm_written, 1);

        let expected_rel =
            expected_strm_rel_path(&format!("/Media/Shows/Sub/{long_name}"), "/Media/Shows", 1)
                .unwrap();
        assert!(!expected_rel.contains('/'), "Sub should have been stripped");
        assert!(expected_rel.len() <= hexgate_core::MAX_OUTPUT_NAME_BYTES);
        assert!(expected_rel.ends_with(".strm"));
        assert!(tmp.path().join(&expected_rel).exists());
    }

    #[tokio::test]
    async fn protects_nested_and_shared_output_directories_during_orphan_cleanup() {
        let db = Database::open_in_memory().await.unwrap();
        let generator = StrmGenerator::new(db.store().clone(), EventBus::new(16));
        let tmp = tempfile::tempdir().unwrap();
        let root_dir = tmp.path().join("strm");
        let nested_dir = root_dir.join("Anime");
        tokio::fs::create_dir_all(&nested_dir).await.unwrap();

        // Sibling task's file inside nested_dir MUST be protected, while parent's own orphan is deleted.
        let sibling_strm = nested_dir.join("Evangelion.strm");
        let own_orphan = root_dir.join("Stale.strm");
        tokio::fs::write(&sibling_strm, "keep-sibling").await.unwrap();
        tokio::fs::write(&own_orphan, "delete-me").await.unwrap();

        let driver = Arc::new(MockDriver {
            files: vec![VfsFile {
                id: "1".into(),
                parent_id: "100".into(),
                name: "Matrix.mkv".into(),
                path: "/Movies/Matrix.mkv".into(),
                size: 1000,
                is_dir: false,
                pick_code: "pc1".into(),
                ..Default::default()
            }],
        });

        let task_parent = StrmTaskConfig {
            name: "movies".into(),
            path: "/Movies".into(),
            output_dir: root_dir.to_string_lossy().into_owned(),
            clean_orphans: true,
            ..Default::default()
        };
        let task_nested = StrmTaskConfig {
            name: "anime".into(),
            path: "/Anime".into(),
            output_dir: nested_dir.to_string_lossy().into_owned(),
            clean_orphans: true,
            ..Default::default()
        };
        let global = StrmConfig {
            tasks: vec![task_parent.clone(), task_nested],
            ..Default::default()
        };

        let rep = generator
            .run_task(driver.clone(), &global, &task_parent, 1)
            .await
            .unwrap();
        assert_eq!(rep.orphans_deleted, 1);
        assert!(!own_orphan.exists(), "own orphan should be deleted");
        assert!(sibling_strm.exists(), "nested sibling strm must be protected");

        // Shared output_dir (2 tasks pointing to same root_dir) blocks automatic orphan deletion
        let shared_orphan = root_dir.join("SharedSibling.strm");
        tokio::fs::write(&shared_orphan, "keep-shared").await.unwrap();
        let global_shared = StrmConfig {
            tasks: vec![
                task_parent.clone(),
                StrmTaskConfig {
                    name: "other-movies".into(),
                    path: "/OtherMovies".into(),
                    output_dir: root_dir.to_string_lossy().into_owned(),
                    ..Default::default()
                },
            ],
            ..Default::default()
        };
        let rep_shared = generator
            .run_task(driver, &global_shared, &task_parent, 1)
            .await
            .unwrap();
        assert!(rep_shared.orphan_guard_triggered);
        assert_eq!(rep_shared.orphans_deleted, 0);
        assert!(shared_orphan.exists(), "shared output_dir orphan must not be deleted");
    }

    #[tokio::test]
    async fn sidecar_download_sends_matching_user_agent_header_and_supports_non_115_without_pickcode() {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let captured_header_ua = Arc::new(std::sync::Mutex::new(String::new()));
        let captured_header_ua_srv = captured_header_ua.clone();

        tokio::spawn(async move {
            while let Ok((mut sock, _)) = listener.accept().await {
                let ua_slot = captured_header_ua_srv.clone();
                tokio::spawn(async move {
                    let mut buf = vec![0u8; 4096];
                    if let Ok(n) = sock.read(&mut buf).await {
                        let req = String::from_utf8_lossy(&buf[..n]);
                        for line in req.lines() {
                            if let Some((k, v)) = line.split_once(':')
                                && k.trim().eq_ignore_ascii_case("user-agent")
                            {
                                *ua_slot.lock().unwrap() = v.trim().to_owned();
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
                });
            }
        });

        struct SidecarDriver {
            kind: VfsKind,
            files: Vec<VfsFile>,
            cdn_url: String,
            resolved_key: Arc<std::sync::Mutex<String>>,
            resolved_ua: Arc<std::sync::Mutex<String>>,
        }

        #[async_trait]
        impl StorageDriver for SidecarDriver {
            fn kind(&self) -> VfsKind {
                self.kind
            }
            fn account_name(&self) -> &str {
                "sidecar-drv"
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
            async fn resolve_download(&self, key: &str, ua: &str) -> Result<DownloadInfo> {
                *self.resolved_key.lock().unwrap() = key.to_owned();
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
        let resolved_key = Arc::new(std::sync::Mutex::new(String::new()));
        let resolved_ua = Arc::new(std::sync::Mutex::new(String::new()));

        // Case 1: 115 sidecar download uses pick_code and matching UA
        let driver_115 = Arc::new(SidecarDriver {
            kind: VfsKind::P115,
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
            resolved_key: resolved_key.clone(),
            resolved_ua: resolved_ua.clone(),
        });
        let global = StrmConfig::default();
        let task = StrmTaskConfig {
            name: "movies-meta".into(),
            path: "/Media".into(),
            mode: "skip".into(),
            output_dir: tmp.path().to_string_lossy().into_owned(),
            strip_prefix: 0,
            strm_format: "path".into(),
            storage_name: "115".into(),
            storage_type: "115".into(),
            download_metadata: true,
            enabled: true,
            clean_orphans: false,
            ..Default::default()
        };

        let rep = generator.run_task(driver_115, &global, &task, 1).await.unwrap();
        assert_eq!(rep.metadata_downloaded, 1);
        assert!(rep.errors.is_empty());
        assert_eq!(*resolved_key.lock().unwrap(), "pc_nfo");
        assert_eq!(*resolved_ua.lock().unwrap(), "Hexgate-Rust/1.0");
        assert_eq!(*captured_header_ua.lock().unwrap(), "Hexgate-Rust/1.0");

        let nfo_path = tmp.path().join("Movies/Inception (2010).nfo");
        assert_eq!(
            tokio::fs::read_to_string(&nfo_path).await.unwrap(),
            "<movie><title>Inception</title></movie>"
        );

        // Case 2: Non-115 driver (WebDAV) with empty pick_code downloads via file.path
        let tmp_dav = tempfile::tempdir().unwrap();
        let driver_dav = Arc::new(SidecarDriver {
            kind: VfsKind::WebDav,
            files: vec![VfsFile {
                id: "dav_id_9".into(),
                parent_id: "100".into(),
                name: "Dune.srt".into(),
                path: "/Media/SciFi/Dune.srt".into(),
                size: 39,
                is_dir: false,
                pick_code: String::new(),
                ..Default::default()
            }],
            cdn_url: format!("http://{addr}/dune.srt"),
            resolved_key: resolved_key.clone(),
            resolved_ua: resolved_ua.clone(),
        });
        let task_dav = StrmTaskConfig {
            name: "dav-meta".into(),
            path: "/Media".into(),
            output_dir: tmp_dav.path().to_string_lossy().into_owned(),
            storage_type: "webdav".into(),
            storage_name: "nas".into(),
            download_metadata: true,
            ..Default::default()
        };
        let rep_dav = generator
            .run_task(driver_dav, &global, &task_dav, 1)
            .await
            .unwrap();
        assert_eq!(rep_dav.metadata_downloaded, 1);
        assert!(rep_dav.errors.is_empty());
        assert_eq!(*resolved_key.lock().unwrap(), "/Media/SciFi/Dune.srt");
        assert!(tmp_dav.path().join("SciFi/Dune.srt").exists());

        // Case 3: ID-based non-115 driver (Pan123) with empty pick_code downloads via file.id
        let tmp_123 = tempfile::tempdir().unwrap();
        let driver_123 = Arc::new(SidecarDriver {
            kind: VfsKind::Pan123,
            files: vec![VfsFile {
                id: "pan123_fid_42".into(),
                parent_id: "100".into(),
                name: "Poster.jpg".into(),
                path: "/Media/SciFi/Poster.jpg".into(),
                size: 39,
                is_dir: false,
                pick_code: String::new(),
                ..Default::default()
            }],
            cdn_url: format!("http://{addr}/poster.jpg"),
            resolved_key: resolved_key.clone(),
            resolved_ua: resolved_ua.clone(),
        });
        let task_123 = StrmTaskConfig {
            name: "pan123-meta".into(),
            path: "/Media".into(),
            output_dir: tmp_123.path().to_string_lossy().into_owned(),
            storage_type: "123pan".into(),
            storage_name: "my123".into(),
            download_metadata: true,
            ..Default::default()
        };
        let rep_123 = generator
            .run_task(driver_123, &global, &task_123, 1)
            .await
            .unwrap();
        assert_eq!(rep_123.metadata_downloaded, 1);
        assert_eq!(*resolved_key.lock().unwrap(), "pan123_fid_42");
        assert!(tmp_123.path().join("SciFi/Poster.jpg").exists());
    }
}
