use std::collections::HashSet;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use futures_util::stream::{self, StreamExt};
use hexgate_core::{
    build_ext_set, normalize_cloud_path, safe_output_path, strip_path_prefix, EventBus, HexError,
    Result, StorageDriver, StrmConfig, StrmTaskConfig, VfsFile,
};
use hexgate_db::Store;
use serde::{Deserialize, Serialize};
use tokio::fs;
use tracing::{info, warn};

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
    pub errors: Vec<String>,
}

#[derive(Clone)]
pub struct StrmGenerator {
    store: Store,
    events: EventBus,
    http: reqwest::Client,
    write_concurrency: usize,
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
        }
    }

    pub fn with_concurrency(mut self, concurrency: usize) -> Self {
        self.write_concurrency = concurrency.max(1);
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

        // Optimization: when metadata download is disabled, ask 115 server to filter video-only (type=4)
        let file_type = if task.download_metadata { None } else { Some(4) };
        let files = match driver.list_flat_tree(&root_dir.id, &root_path, file_type).await {
            Ok(f) => f,
            Err(e) => {
                let msg = format!("list_flat_tree {root_path} failed: {e}");
                let _ = self
                    .store
                    .finish_strm_task_record(record_id, "failed", 0, 0, &msg)
                    .await;
                return Err(e);
            }
        };

        report.total_remote_files = files.len();
        let strm_exts = build_ext_set(&global_cfg.strm_exts);
        let meta_exts = build_ext_set(&global_cfg.metadata_exts);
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

        // 2. Partition into STRM targets and optional metadata sidecars
        let mut expected_strm_paths = HashSet::new();
        let mut strm_jobs: Vec<(PathBuf, String)> = Vec::new();
        let mut meta_jobs: Vec<(VfsFile, PathBuf)> = Vec::new();

        for f in files {
            if f.is_dir {
                continue;
            }
            let ext = Path::new(&f.name)
                .extension()
                .and_then(|e| e.to_str())
                .map(|e| format!(".{}", e.to_ascii_lowercase()))
                .unwrap_or_default();

            let stripped = strip_path_prefix(&f.path, task.strip_prefix);
            if strm_exts.contains(&ext) {
                let out_path = safe_output_path(&output_root, &stripped, Some(".strm"));
                let content = render_strm_content(&f, global_cfg, task);
                expected_strm_paths.insert(out_path.clone());
                strm_jobs.push((out_path, content));
            } else if task.download_metadata && meta_exts.contains(&ext) {
                let out_path = safe_output_path(&output_root, &stripped, None);
                meta_jobs.push((f, out_path));
            }
        }

        // 3. Concurrent bounded STRM writes (skip unchanged files to avoid SSD churn)
        let write_results: Vec<std::result::Result<bool, String>> = stream::iter(strm_jobs)
            .map(|(path, content)| async move { write_strm_if_changed(&path, &content).await })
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

        // 4. Optional metadata downloads (low concurrency to respect 115 download QPS)
        if task.download_metadata && !meta_jobs.is_empty() {
            for (file, out_path) in meta_jobs {
                if let Ok(meta) = fs::metadata(&out_path).await {
                    if meta.len() as i64 == file.size && file.size > 0 {
                        report.metadata_skipped += 1;
                        continue;
                    }
                }
                match self.download_sidecar(&driver, &file, &out_path).await {
                    Ok(()) => report.metadata_downloaded += 1,
                    Err(e) => report.errors.push(format!("sidecar {}: {e}", file.path)),
                }
            }
        }

        // 5. Safe orphan cleanup with deletion circuit breaker
        if task.clean_orphans {
            let existing_strms = collect_local_strm_files(&output_root).await?;
            let orphans: Vec<PathBuf> = existing_strms
                .iter()
                .filter(|p| !expected_strm_paths.contains(*p))
                .cloned()
                .collect();

            // Safety guard: refuse bulk deletion if >50% of a non-trivial library would vanish
            if existing_strms.len() >= 10
                && !orphans.is_empty()
                && (orphans.len() * 2 > existing_strms.len())
            {
                report.orphan_guard_triggered = true;
                warn!(
                    task = %task.name,
                    existing = existing_strms.len(),
                    orphans = orphans.len(),
                    "orphan deletion guard triggered (>50% removal), skipping deletion"
                );
            } else {
                for p in orphans {
                    if fs::remove_file(&p).await.is_ok() {
                        report.orphans_deleted += 1;
                    }
                }
            }
        }

        let processed = (report.strm_written + report.strm_unchanged) as i64;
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

    async fn download_sidecar(
        &self,
        driver: &Arc<dyn StorageDriver>,
        file: &VfsFile,
        out_path: &Path,
    ) -> Result<()> {
        if file.pick_code.is_empty() {
            return Err(HexError::InvalidInput("missing pick_code for sidecar".into()));
        }
        let info = driver
            .resolve_download(&file.pick_code, "Hexgate-Rust/1.0")
            .await?;
        let mut req = self.http.get(&info.url);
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

async fn write_strm_if_changed(path: &Path, content: &str) -> std::result::Result<bool, String> {
    if let Ok(existing) = fs::read_to_string(path).await {
        if existing == content {
            return Ok(false);
        }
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
        assert!(!orphan.exists());

        let expected = tmp.path().join("Movies/Inception (2010).strm");
        let content = tokio::fs::read_to_string(&expected).await.unwrap();
        assert_eq!(
            content,
            "http://127.0.0.1:2084/d/115/Media/Movies/Inception%20%282010%29.mkv"
        );

        // Second run skips unchanged file
        let r2 = generator.run_task(driver, &global, &task, 1).await.unwrap();
        assert_eq!(r2.strm_written, 0);
        assert_eq!(r2.strm_unchanged, 1);
    }
}
