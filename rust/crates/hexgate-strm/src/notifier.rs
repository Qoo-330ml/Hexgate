use std::collections::{BTreeSet, HashSet};
use std::future::Future;
use std::path::{Component, Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use hexgate_core::{EmbyConfig, HexError, LuxIntegrationConfig, Result};
use notify::event::ModifyKind;
use notify::{Event, EventKind, RecommendedWatcher, RecursiveMode, Watcher};
use tokio::sync::{mpsc, watch};
use tokio::task::JoinHandle;
use tracing::{debug, info, warn};

const EMBY_UPDATE_CHUNK_SIZE: usize = 100;
pub const DEFAULT_EMBY_WATCHER_DEBOUNCE_MS: u64 = 400;
pub const DEFAULT_EMBY_WATCHER_MAX_BATCH: usize = 100;

/// Emby `/emby/Library/Media/Updated` event kind.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum EmbyUpdateType {
    Created,
    Modified,
    Deleted,
}

impl EmbyUpdateType {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::Created => "Created",
            Self::Modified => "Modified",
            Self::Deleted => "Deleted",
        }
    }
}

/// Normalize a filesystem path lexically (cleaning `.` and `..` without hitting disk)
/// so container prefix mapping works identically on macOS/Linux/Docker paths.
fn normalize_lexical_path(raw: &str) -> String {
    let trimmed = raw.trim().replace('\\', "/");
    if trimmed.is_empty() {
        return String::new();
    }
    let is_abs = trimmed.starts_with('/');
    let mut parts: Vec<&str> = Vec::new();
    for comp in Path::new(&trimmed).components() {
        match comp {
            Component::RootDir => {}
            Component::CurDir => {}
            Component::ParentDir => {
                if !parts.is_empty() && *parts.last().unwrap() != ".." {
                    parts.pop();
                } else if !is_abs {
                    parts.push("..");
                }
            }
            Component::Normal(s) => {
                if let Some(st) = s.to_str()
                    && !st.is_empty()
                {
                    parts.push(st);
                }
            }
            Component::Prefix(_) => {}
        }
    }
    if is_abs {
        if parts.is_empty() {
            "/".to_owned()
        } else {
            format!("/{}", parts.join("/"))
        }
    } else if parts.is_empty() {
        ".".to_owned()
    } else {
        parts.join("/")
    }
}

/// Replace container path prefix `from_root` with `to_root` (matching Go `mapPath`).
/// Leaves paths outside `from_root` unchanged.
pub fn map_strm_path(path: &str, from_root: &str, to_root: &str) -> String {
    let clean_path = normalize_lexical_path(path);
    let clean_from = normalize_lexical_path(from_root);
    let clean_to = normalize_lexical_path(to_root);
    if clean_path.is_empty()
        || clean_from.is_empty()
        || clean_from == "."
        || clean_to.is_empty()
        || clean_to == "."
    {
        return clean_path;
    }

    let rel = if clean_path == clean_from {
        Some(String::new())
    } else if clean_from == "/" {
        clean_path.strip_prefix('/').map(str::to_owned)
    } else {
        clean_path
            .strip_prefix(&format!("{clean_from}/"))
            .map(str::to_owned)
    };

    let Some(rel) = rel else {
        return clean_path;
    };

    if rel.is_empty() {
        clean_to
    } else if clean_to == "/" {
        format!("/{rel}")
    } else {
        format!("{clean_to}/{rel}")
    }
}

/// Map a Hexgate-side local STRM path to the path visible inside Emby container.
pub fn map_hexgate_path_to_emby(cfg: &EmbyConfig, path: &str) -> String {
    map_strm_path(path, &cfg.hexgate_strm_path, &cfg.emby_strm_path)
}

/// Map an Emby-side STRM path back to Hexgate's local filesystem path.
pub fn map_emby_path_to_hexgate(cfg: &EmbyConfig, path: &str) -> String {
    map_strm_path(path, &cfg.emby_strm_path, &cfg.hexgate_strm_path)
}

/// Group local `.strm` file paths by their parent directory (or keep directories as-is),
/// map through `hexgate_strm_path -> emby_strm_path`, and deduplicate while preserving order.
pub fn map_and_group_emby_paths(
    cfg: &EmbyConfig,
    local_paths: &[String],
    group_by_parent_dir: bool,
) -> Vec<String> {
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for raw in local_paths {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            continue;
        }
        let target = if group_by_parent_dir && is_strm_path_str(trimmed) {
            Path::new(trimmed)
                .parent()
                .map(|p| p.to_string_lossy().into_owned())
                .filter(|s| !s.is_empty())
                .unwrap_or_else(|| trimmed.to_owned())
        } else {
            trimmed.to_owned()
        };
        let mapped = map_hexgate_path_to_emby(cfg, &target);
        if !mapped.is_empty() && seen.insert(mapped.clone()) {
            out.push(mapped);
        }
    }
    out
}

fn is_strm_path_str(p: &str) -> bool {
    Path::new(p)
        .extension()
        .and_then(|e| e.to_str())
        .is_some_and(|e| e.eq_ignore_ascii_case("strm"))
}

fn is_strm_path(p: &Path) -> bool {
    p.extension()
        .and_then(|e| e.to_str())
        .is_some_and(|e| e.eq_ignore_ascii_case("strm"))
}

#[derive(Debug, Clone)]
struct EmbyTargetServer {
    name: String,
    base_url: String,
    api_key: String,
    is_primary: bool,
}

fn collect_emby_targets(cfg: &EmbyConfig) -> Vec<EmbyTargetServer> {
    let mut targets = Vec::new();
    if !cfg.url.trim().is_empty() && !cfg.api_key.trim().is_empty() {
        targets.push(EmbyTargetServer {
            name: "primary".into(),
            base_url: cfg.url.trim().trim_end_matches('/').to_owned(),
            api_key: cfg.api_key.trim().to_owned(),
            is_primary: true,
        });
    }
    for extra in &cfg.additional_servers {
        if !extra.enabled || extra.url.trim().is_empty() || extra.api_key.trim().is_empty() {
            continue;
        }
        let name = if extra.name.trim().is_empty() {
            extra.url.trim().to_owned()
        } else {
            extra.name.trim().to_owned()
        };
        targets.push(EmbyTargetServer {
            name,
            base_url: extra.url.trim().trim_end_matches('/').to_owned(),
            api_key: extra.api_key.trim().to_owned(),
            is_primary: false,
        });
    }
    targets
}

/// Triggers Lux or Emby incremental library refresh right after STRM generation or deletion.
#[derive(Clone)]
pub struct MediaServerNotifier {
    http: reqwest::Client,
}

impl MediaServerNotifier {
    pub fn new() -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(15))
            .build()
            .unwrap_or_default();
        Self { http }
    }

    pub async fn notify_lux(
        &self,
        cfg: &LuxIntegrationConfig,
        library_id: Option<&str>,
    ) -> Result<()> {
        if !cfg.enabled || cfg.url.trim().is_empty() {
            return Ok(());
        }
        let base = cfg.url.trim_end_matches('/');
        let url = match library_id {
            Some(id) if !id.is_empty() => format!("{base}/api/libraries/{id}/scan"),
            _ => format!("{base}/api/libraries/scan"),
        };
        let mut req = self.http.post(&url);
        if !cfg.api_token.trim().is_empty() {
            req = req.bearer_auth(cfg.api_token.trim());
        }
        let resp = req
            .send()
            .await
            .map_err(|e| HexError::Network(format!("lux scan notify failed: {e}")))?;
        if resp.status().is_success() {
            info!(url = %url, "triggered Lux library scan");
            Ok(())
        } else {
            let status = resp.status();
            warn!(url = %url, status = %status, "Lux scan trigger returned non-2xx");
            Err(HexError::upstream(format!("Lux scan HTTP {status}")))
        }
    }

    pub async fn notify_emby(&self, cfg: &EmbyConfig) -> Result<()> {
        self.notify_emby_paths(cfg, &[]).await
    }

    /// Prefer targeted Emby incremental path updates (`POST /emby/Library/Media/Updated`)
    /// with `hexgate_strm_path -> emby_strm_path` prefix mapping and fanout to enabled
    /// `additional_servers`; falls back to full library refresh when no paths are given.
    pub async fn notify_emby_paths(&self, cfg: &EmbyConfig, paths: &[String]) -> Result<()> {
        self.notify_emby_updates(cfg, paths, EmbyUpdateType::Created)
            .await
    }

    /// Send typed (`Created` / `Modified` / `Deleted`) incremental updates to primary Emby and
    /// all enabled `additional_servers`.
    /// - For `Created` / `Modified`, `.strm` file paths are grouped by parent directory to minimize Emby scans.
    /// - For `Deleted`, exact mapped `.strm` paths are sent so Emby removes the deleted entries.
    pub async fn notify_emby_updates(
        &self,
        cfg: &EmbyConfig,
        local_paths: &[String],
        update_type: EmbyUpdateType,
    ) -> Result<()> {
        let targets = collect_emby_targets(cfg);
        if targets.is_empty() {
            return Ok(());
        }

        let group_by_dir = !matches!(update_type, EmbyUpdateType::Deleted);
        let mapped = map_and_group_emby_paths(cfg, local_paths, group_by_dir);
        let updates: Vec<serde_json::Value> = mapped
            .into_iter()
            .map(|p| {
                serde_json::json!({
                    "Path": p,
                    "UpdateType": update_type.as_str(),
                })
            })
            .collect();

        self.dispatch_emby_updates(&targets, &updates).await
    }

    /// Send both `Created` (grouped by parent directory) and `Deleted` (exact mapped paths)
    /// updates in a single batch to primary Emby and all enabled `additional_servers`.
    pub async fn notify_emby_grouped(
        &self,
        cfg: &EmbyConfig,
        created_local_paths: &[String],
        deleted_local_paths: &[String],
    ) -> Result<()> {
        let targets = collect_emby_targets(cfg);
        if targets.is_empty() {
            return Ok(());
        }

        let mut updates = Vec::new();
        for p in map_and_group_emby_paths(cfg, created_local_paths, true) {
            updates.push(serde_json::json!({
                "Path": p,
                "UpdateType": EmbyUpdateType::Created.as_str(),
            }));
        }
        for p in map_and_group_emby_paths(cfg, deleted_local_paths, false) {
            updates.push(serde_json::json!({
                "Path": p,
                "UpdateType": EmbyUpdateType::Deleted.as_str(),
            }));
        }

        if updates.is_empty() {
            return Ok(());
        }

        self.dispatch_emby_updates(&targets, &updates).await
    }

    async fn dispatch_emby_updates(
        &self,
        targets: &[EmbyTargetServer],
        updates: &[serde_json::Value],
    ) -> Result<()> {
        let mut primary_err: Option<HexError> = None;
        for target in targets {
            let res = self.send_emby_target(target, updates).await;
            if let Err(err) = res {
                if target.is_primary {
                    primary_err = Some(err);
                } else {
                    warn!(
                        server = %target.name,
                        error = %err,
                        "failed to notify additional Emby server"
                    );
                }
            }
        }
        if let Some(err) = primary_err {
            return Err(err);
        }
        Ok(())
    }

    async fn send_emby_target(
        &self,
        target: &EmbyTargetServer,
        updates: &[serde_json::Value],
    ) -> Result<()> {
        let key = urlencoding::encode(&target.api_key);

        if !updates.is_empty() {
            let url = format!("{}/emby/Library/Media/Updated?api_key={key}", target.base_url);
            let mut need_full_refresh_fallback = false;
            for chunk in updates.chunks(EMBY_UPDATE_CHUNK_SIZE) {
                let resp = self
                    .http
                    .post(&url)
                    .json(&serde_json::json!({ "Updates": chunk }))
                    .send()
                    .await
                    .map_err(|e| {
                        HexError::Network(format!(
                            "emby incremental update failed ({}): {e}",
                            target.name
                        ))
                    })?;
                if resp.status().is_success() {
                    continue;
                }
                if resp.status() == reqwest::StatusCode::NOT_FOUND {
                    // Compatible servers (e.g. Lux) may return 404 for library root updates;
                    // fall back to full library refresh once.
                    need_full_refresh_fallback = true;
                    break;
                }
                return Err(HexError::upstream(format!(
                    "Emby update ({}) HTTP {}",
                    target.name,
                    resp.status()
                )));
            }
            if !need_full_refresh_fallback {
                info!(
                    server = %target.name,
                    count = updates.len(),
                    "triggered Emby incremental path refresh"
                );
                return Ok(());
            }
        }

        let url = format!("{}/emby/Library/Refresh?api_key={key}", target.base_url);
        let resp = self
            .http
            .post(&url)
            .send()
            .await
            .map_err(|e| {
                HexError::Network(format!("emby refresh failed ({}): {e}", target.name))
            })?;
        if resp.status().is_success() {
            info!(server = %target.name, "triggered Emby library refresh");
            Ok(())
        } else {
            Err(HexError::upstream(format!(
                "Emby refresh ({}) HTTP {}",
                target.name,
                resp.status()
            )))
        }
    }
}

impl Default for MediaServerNotifier {
    fn default() -> Self {
        Self::new()
    }
}

/// Configuration for [`EmbyStrmWatcher`].
#[derive(Debug, Clone)]
pub struct EmbyStrmWatcherConfig {
    pub debounce: Duration,
    pub max_batch: usize,
}

impl Default for EmbyStrmWatcherConfig {
    fn default() -> Self {
        Self {
            debounce: Duration::from_millis(DEFAULT_EMBY_WATCHER_DEBOUNCE_MS),
            max_batch: DEFAULT_EMBY_WATCHER_MAX_BATCH,
        }
    }
}

/// Batched STRM filesystem events emitted after debounce.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct EmbyStrmChangeBatch {
    pub created: Vec<String>,
    pub deleted: Vec<String>,
}

impl EmbyStrmChangeBatch {
    pub fn is_empty(&self) -> bool {
        self.created.is_empty() && self.deleted.is_empty()
    }
}

#[derive(Debug, Clone)]
enum RawStrmEvent {
    Created(PathBuf),
    Deleted(PathBuf),
}

/// Filesystem watcher for STRM output directories that debounces create/delete/rename events
/// and triggers Emby incremental updates (`Created` / `Deleted`) with cooperative cancellation
/// and runtime directory hot-reload.
pub struct EmbyStrmWatcher {
    watcher: Arc<Mutex<RecommendedWatcher>>,
    watched_dirs: Arc<Mutex<BTreeSet<PathBuf>>>,
    stop_tx: watch::Sender<bool>,
    task: Mutex<Option<JoinHandle<()>>>,
}

impl EmbyStrmWatcher {
    /// Start watching `dirs` and invoke `on_batch` for every debounced batch of `.strm` changes.
    pub fn start_with_callback<F, Fut>(
        dirs: &[PathBuf],
        config: EmbyStrmWatcherConfig,
        on_batch: F,
    ) -> Result<Self>
    where
        F: Fn(EmbyStrmChangeBatch) -> Fut + Send + Sync + 'static,
        Fut: Future<Output = ()> + Send + 'static,
    {
        let (raw_tx, mut raw_rx) = mpsc::channel::<RawStrmEvent>(1024);
        let (stop_tx, mut stop_rx) = watch::channel(false);

        let watcher = notify::recommended_watcher(move |res: notify::Result<Event>| {
            let Ok(event) = res else {
                return;
            };
            match event.kind {
                EventKind::Create(_) => {
                    for p in event.paths {
                        if is_strm_path(&p) {
                            let _ = raw_tx.try_send(RawStrmEvent::Created(p));
                        }
                    }
                }
                EventKind::Remove(_) => {
                    for p in event.paths {
                        if is_strm_path(&p) {
                            let _ = raw_tx.try_send(RawStrmEvent::Deleted(p));
                        }
                    }
                }
                EventKind::Modify(ModifyKind::Name(_)) => {
                    for p in event.paths {
                        if !is_strm_path(&p) {
                            continue;
                        }
                        // On rename events, existence on disk disambiguates destination vs source.
                        if p.exists() {
                            let _ = raw_tx.try_send(RawStrmEvent::Created(p));
                        } else {
                            let _ = raw_tx.try_send(RawStrmEvent::Deleted(p));
                        }
                    }
                }
                _ => {}
            }
        })
        .map_err(|e| HexError::Other(format!("create Emby STRM watcher failed: {e}")))?;

        let watcher = Arc::new(Mutex::new(watcher));
        let watched_dirs = Arc::new(Mutex::new(BTreeSet::new()));
        let instance = Self {
            watcher: watcher.clone(),
            watched_dirs: watched_dirs.clone(),
            stop_tx,
            task: Mutex::new(None),
        };
        instance.update_dirs(dirs)?;

        let debounce = if config.debounce.is_zero() {
            Duration::from_millis(DEFAULT_EMBY_WATCHER_DEBOUNCE_MS)
        } else {
            config.debounce
        };
        let max_batch = config.max_batch.max(1);
        let callback = Arc::new(on_batch);

        let handle = tokio::spawn(async move {
            let mut pending_created: BTreeSet<String> = BTreeSet::new();
            let mut pending_deleted: BTreeSet<String> = BTreeSet::new();
            let mut flush_deadline: Option<tokio::time::Instant> = None;

            loop {
                let current_deadline = flush_deadline;
                let sleep_fut = async move {
                    match current_deadline {
                        Some(dl) => tokio::time::sleep_until(dl).await,
                        None => std::future::pending::<()>().await,
                    }
                };
                tokio::pin!(sleep_fut);

                tokio::select! {
                    biased;
                    changed = stop_rx.changed() => {
                        if changed.is_err() || *stop_rx.borrow() {
                            let batch = drain_batch(&mut pending_created, &mut pending_deleted);
                            if !batch.is_empty() {
                                (callback)(batch).await;
                            }
                            break;
                        }
                    }
                    _ = &mut sleep_fut => {
                        flush_deadline = None;
                        let batch = drain_batch(&mut pending_created, &mut pending_deleted);
                        if !batch.is_empty() {
                            (callback)(batch).await;
                        }
                    }
                    maybe_ev = raw_rx.recv() => {
                        let Some(ev) = maybe_ev else {
                            let batch = drain_batch(&mut pending_created, &mut pending_deleted);
                            if !batch.is_empty() {
                                (callback)(batch).await;
                            }
                            break;
                        };
                        match ev {
                            RawStrmEvent::Created(p) => {
                                let s = p.to_string_lossy().into_owned();
                                pending_deleted.remove(&s);
                                pending_created.insert(s);
                            }
                            RawStrmEvent::Deleted(p) => {
                                let s = p.to_string_lossy().into_owned();
                                pending_created.remove(&s);
                                pending_deleted.insert(s);
                            }
                        }
                        if pending_created.len() + pending_deleted.len() >= max_batch {
                            flush_deadline = None;
                            let batch = drain_batch(&mut pending_created, &mut pending_deleted);
                            if !batch.is_empty() {
                                (callback)(batch).await;
                            }
                        } else {
                            flush_deadline = Some(tokio::time::Instant::now() + debounce);
                        }
                    }
                }
            }
            debug!("EmbyStrmWatcher event loop exited cleanly");
        });

        *instance.task.lock().unwrap_or_else(|e| e.into_inner()) = Some(handle);
        Ok(instance)
    }

    /// Start watching `dirs` and automatically invoke [`MediaServerNotifier::notify_emby_grouped`]
    /// using the provided `emby_cfg_provider` closure (supports live config reloads).
    pub fn start_with_notifier<P>(
        dirs: &[PathBuf],
        notifier: MediaServerNotifier,
        emby_cfg_provider: P,
        config: EmbyStrmWatcherConfig,
    ) -> Result<Self>
    where
        P: Fn() -> EmbyConfig + Send + Sync + 'static,
    {
        let provider = Arc::new(emby_cfg_provider);
        Self::start_with_callback(dirs, config, move |batch| {
            let notifier = notifier.clone();
            let provider = provider.clone();
            async move {
                let cfg = (provider)();
                if let Err(err) = notifier
                    .notify_emby_grouped(&cfg, &batch.created, &batch.deleted)
                    .await
                {
                    warn!(error = %err, "EmbyStrmWatcher failed to notify Emby");
                }
            }
        })
    }

    /// Hot-reload the watched STRM output directories without restarting the watcher loop.
    pub fn update_dirs(&self, dirs: &[PathBuf]) -> Result<()> {
        let mut desired: BTreeSet<PathBuf> = BTreeSet::new();
        for d in dirs {
            if d.is_dir() {
                desired.insert(d.clone());
            }
        }
        let mut w = self.watcher.lock().unwrap_or_else(|e| e.into_inner());
        let mut current = self.watched_dirs.lock().unwrap_or_else(|e| e.into_inner());

        let to_remove: Vec<PathBuf> = current.difference(&desired).cloned().collect();
        for old in to_remove {
            let _ = w.unwatch(&old);
            current.remove(&old);
        }
        let to_add: Vec<PathBuf> = desired.difference(&current).cloned().collect();
        for new_dir in to_add {
            w.watch(&new_dir, RecursiveMode::Recursive).map_err(|e| {
                HexError::Other(format!("watch STRM dir {} failed: {e}", new_dir.display()))
            })?;
            current.insert(new_dir);
        }
        Ok(())
    }

    /// List currently watched directories.
    pub fn watched_dirs(&self) -> Vec<PathBuf> {
        self.watched_dirs
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .iter()
            .cloned()
            .collect()
    }

    /// Signal cooperative cancellation and await clean background task termination.
    pub async fn stop(&self) {
        let _ = self.stop_tx.send(true);
        let handle = self.task.lock().unwrap_or_else(|e| e.into_inner()).take();
        if let Some(h) = handle {
            let _ = h.await;
        }
    }
}

impl Drop for EmbyStrmWatcher {
    fn drop(&mut self) {
        let _ = self.stop_tx.send(true);
    }
}

fn drain_batch(
    created: &mut BTreeSet<String>,
    deleted: &mut BTreeSet<String>,
) -> EmbyStrmChangeBatch {
    EmbyStrmChangeBatch {
        created: std::mem::take(created).into_iter().collect(),
        deleted: std::mem::take(deleted).into_iter().collect(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use hexgate_core::EmbyAdditionalServerConfig;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[test]
    fn maps_container_paths_bidirectionally() {
        let cfg = EmbyConfig {
            hexgate_strm_path: "/app/data/strm".into(),
            emby_strm_path: "/media/strm".into(),
            ..Default::default()
        };
        assert_eq!(
            map_hexgate_path_to_emby(&cfg, "/app/data/strm/Movies/Dune.strm"),
            "/media/strm/Movies/Dune.strm"
        );
        assert_eq!(
            map_hexgate_path_to_emby(&cfg, "/app/data/strm"),
            "/media/strm"
        );
        assert_eq!(
            map_emby_path_to_hexgate(&cfg, "/media/strm/Movies/Dune.strm"),
            "/app/data/strm/Movies/Dune.strm"
        );
        // Unrelated path remains untouched
        assert_eq!(
            map_hexgate_path_to_emby(&cfg, "/other/path/file.strm"),
            "/other/path/file.strm"
        );
        // Grouping by parent dir deduplicates multiple .strm files in the same folder
        let grouped = map_and_group_emby_paths(
            &cfg,
            &[
                "/app/data/strm/TV/Show/S01E01.strm".into(),
                "/app/data/strm/TV/Show/S01E02.strm".into(),
            ],
            true,
        );
        assert_eq!(grouped, vec!["/media/strm/TV/Show".to_owned()]);
    }

    async fn spawn_capture_server() -> (String, Arc<Mutex<Vec<String>>>) {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let bodies = Arc::new(Mutex::new(Vec::new()));
        let bodies_srv = bodies.clone();
        tokio::spawn(async move {
            while let Ok((mut sock, _)) = listener.accept().await {
                let bodies_inner = bodies_srv.clone();
                tokio::spawn(async move {
                    let mut raw = Vec::new();
                    let mut chunk = [0u8; 4096];
                    let mut expected_total: Option<usize> = None;
                    while let Ok(n) = sock.read(&mut chunk).await {
                        if n == 0 {
                            break;
                        }
                        raw.extend_from_slice(&chunk[..n]);
                        if expected_total.is_none()
                            && let Some(hdr_end) = raw.windows(4).position(|w| w == b"\r\n\r\n")
                        {
                            let header_str = String::from_utf8_lossy(&raw[..hdr_end]);
                            let content_len = header_str
                                .lines()
                                .find_map(|l| {
                                    let (k, v) = l.split_once(':')?;
                                    if k.trim().eq_ignore_ascii_case("content-length") {
                                        v.trim().parse::<usize>().ok()
                                    } else {
                                        None
                                    }
                                })
                                .unwrap_or(0);
                            expected_total = Some(hdr_end + 4 + content_len);
                        }
                        if let Some(total) = expected_total
                            && raw.len() >= total
                        {
                            break;
                        }
                    }
                    let req = String::from_utf8_lossy(&raw).into_owned();
                    bodies_inner.lock().unwrap().push(req);
                    let resp =
                        "HTTP/1.1 204 No Content\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
                    let _ = sock.write_all(resp.as_bytes()).await;
                });
            }
        });
        (format!("http://{addr}"), bodies)
    }

    #[tokio::test]
    async fn notifies_primary_and_additional_emby_servers_with_mapped_paths() {
        let (primary_url, primary_reqs) = spawn_capture_server().await;
        let (extra_url, extra_reqs) = spawn_capture_server().await;

        let cfg = EmbyConfig {
            url: primary_url,
            api_key: "primary-key".into(),
            hexgate_strm_path: "/hexgate/strm".into(),
            emby_strm_path: "/emby/strm".into(),
            additional_servers: vec![
                EmbyAdditionalServerConfig {
                    name: "backup-emby".into(),
                    enabled: true,
                    url: extra_url,
                    api_key: "extra-key".into(),
                    ..Default::default()
                },
                EmbyAdditionalServerConfig {
                    name: "disabled-emby".into(),
                    enabled: false,
                    url: "http://127.0.0.1:1".into(),
                    api_key: "never".into(),
                    ..Default::default()
                },
            ],
            ..Default::default()
        };

        let notifier = MediaServerNotifier::new();
        notifier
            .notify_emby_grouped(
                &cfg,
                &[
                    "/hexgate/strm/Movies/A.strm".into(),
                    "/hexgate/strm/Movies/B.strm".into(),
                ],
                &["/hexgate/strm/Movies/Old.strm".into()],
            )
            .await
            .unwrap();

        let p_reqs = primary_reqs.lock().unwrap().clone();
        let e_reqs = extra_reqs.lock().unwrap().clone();
        assert_eq!(p_reqs.len(), 1);
        assert_eq!(e_reqs.len(), 1);
        for req in [&p_reqs[0], &e_reqs[0]] {
            assert!(req.contains("/emby/Library/Media/Updated?api_key="));
            assert!(req.contains("\"/emby/strm/Movies\""));
            assert!(req.contains("\"Created\""));
            assert!(req.contains("\"/emby/strm/Movies/Old.strm\""));
            assert!(req.contains("\"Deleted\""));
        }
    }

    #[tokio::test]
    async fn emby_strm_watcher_debounces_create_rename_and_delete_events() {
        let dir = tempfile::tempdir().unwrap();
        let (tx, mut rx) = mpsc::channel::<EmbyStrmChangeBatch>(16);

        let watcher = EmbyStrmWatcher::start_with_callback(
            &[dir.path().to_path_buf()],
            EmbyStrmWatcherConfig {
                debounce: Duration::from_millis(120),
                max_batch: 50,
            },
            move |batch| {
                let tx = tx.clone();
                async move {
                    let _ = tx.send(batch).await;
                }
            },
        )
        .unwrap();

        let f1 = dir.path().join("Movie1.strm");
        let f2 = dir.path().join("Movie2.strm");
        tokio::fs::write(&f1, "http://127.0.0.1:2083/strm/api/302?pickcode=1")
            .await
            .unwrap();
        tokio::time::sleep(Duration::from_millis(300)).await;

        let mut seen_created = false;
        while let Ok(batch) = rx.try_recv() {
            if batch.created.iter().any(|p| p.ends_with("Movie1.strm")) {
                seen_created = true;
            }
        }
        assert!(seen_created, "expected Movie1.strm creation event");

        // Rename Movie1.strm -> Movie2.strm, then delete Movie2.strm
        tokio::fs::rename(&f1, &f2).await.unwrap();
        tokio::time::sleep(Duration::from_millis(300)).await;
        tokio::fs::remove_file(&f2).await.unwrap();
        tokio::time::sleep(Duration::from_millis(300)).await;

        let mut seen_deleted = false;
        while let Ok(batch) = rx.try_recv() {
            if batch.deleted.iter().any(|p| p.ends_with("Movie2.strm")) {
                seen_deleted = true;
            }
        }
        assert!(seen_deleted, "expected Movie2.strm deletion event");

        watcher.stop().await;
    }
}
