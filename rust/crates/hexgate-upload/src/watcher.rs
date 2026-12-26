use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::future::Future;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime};

use hexgate_core::{
    normalize_dir_rule_list, normalize_ext_list, HexError, Result, StorageDriver, UploadTaskConfig,
};
use notify::{Event, EventKind, RecommendedWatcher, RecursiveMode, Watcher};
use tokio::sync::{mpsc, watch};
use tokio::task::JoinHandle;
use tracing::{debug, info, warn};

use crate::manifest::is_manifest_file;
use crate::queue::{UploadFilterRules, UploadQueue, UploadRunOptions};

/// Default quiet debounce period before triggering watched uploads (aligned with Go 10s coalesce).
pub const DEFAULT_WATCH_DEBOUNCE: Duration = Duration::from_secs(10);
/// Default secondary size/mtime verification interval after debounce settles.
pub const DEFAULT_STABILITY_PROBE: Duration = Duration::from_millis(500);
const DEFAULT_POLL_TICK: Duration = Duration::from_millis(200);

#[derive(Debug, Clone)]
struct PendingFileState {
    last_event_at: Instant,
    checking: bool,
    dirty_during_check: bool,
}

/// Filesystem watcher with race-free, non-blocking per-path debounce and `(size, mtime)` stability
/// verification. If a file continues receiving writes while stability is checked, it is re-armed
/// instead of being dropped.
pub struct DirectoryWatcher {
    _watcher: RecommendedWatcher,
    stop_tx: watch::Sender<bool>,
}

impl DirectoryWatcher {
    pub fn watch(
        dir: impl AsRef<Path>,
        stability_delay: Duration,
    ) -> Result<(Self, mpsc::Receiver<PathBuf>)> {
        let (raw_tx, mut raw_rx) = mpsc::channel::<PathBuf>(1024);
        let (ready_tx, ready_rx) = mpsc::channel::<PathBuf>(1024);
        let (stop_tx, mut stop_rx) = watch::channel(false);

        let mut watcher = notify::recommended_watcher(move |res: notify::Result<Event>| {
            if let Ok(event) = res
                && matches!(event.kind, EventKind::Create(_) | EventKind::Modify(_))
            {
                for p in event.paths {
                    if !is_manifest_file(&p) {
                        let _ = raw_tx.try_send(p);
                    }
                }
            }
        })
        .map_err(|e| HexError::Other(format!("create fs watcher failed: {e}")))?;

        watcher
            .watch(dir.as_ref(), RecursiveMode::Recursive)
            .map_err(|e| HexError::Other(format!("watch dir failed: {e}")))?;

        let pending: Arc<Mutex<HashMap<PathBuf, PendingFileState>>> =
            Arc::new(Mutex::new(HashMap::new()));
        let poll_interval = (stability_delay / 4).clamp(Duration::from_millis(25), DEFAULT_POLL_TICK);
        let probe_delay = (stability_delay / 2).clamp(Duration::from_millis(20), DEFAULT_STABILITY_PROBE);

        tokio::spawn(async move {
            let mut ticker = tokio::time::interval(poll_interval);
            ticker.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);

            loop {
                tokio::select! {
                    biased;
                    changed = stop_rx.changed() => {
                        if changed.is_err() || *stop_rx.borrow() {
                            break;
                        }
                    }
                    maybe_path = raw_rx.recv() => {
                        let Some(path) = maybe_path else {
                            break;
                        };
                        let now = Instant::now();
                        let mut guard = pending.lock().unwrap_or_else(|e| e.into_inner());
                        match guard.get_mut(&path) {
                            Some(st) => {
                                st.last_event_at = now;
                                if st.checking {
                                    st.dirty_during_check = true;
                                }
                            }
                            None => {
                                guard.insert(path, PendingFileState {
                                    last_event_at: now,
                                    checking: false,
                                    dirty_during_check: false,
                                });
                            }
                        }
                    }
                    _ = ticker.tick() => {
                        let now = Instant::now();
                        let ready_to_probe: Vec<PathBuf> = {
                            let mut guard = pending.lock().unwrap_or_else(|e| e.into_inner());
                            let mut list = Vec::new();
                            for (p, st) in guard.iter_mut() {
                                if !st.checking && now.saturating_duration_since(st.last_event_at) >= stability_delay {
                                    st.checking = true;
                                    st.dirty_during_check = false;
                                    list.push(p.clone());
                                }
                            }
                            list
                        };

                        for path in ready_to_probe {
                            let pending_ref = pending.clone();
                            let ready_tx_ref = ready_tx.clone();
                            tokio::spawn(async move {
                                let outcome = verify_file_stable(&path, probe_delay).await;
                                let should_emit = {
                                    let mut guard = pending_ref.lock().unwrap_or_else(|e| e.into_inner());
                                    match outcome {
                                        StabilityOutcome::Stable => {
                                            if let Some(st) = guard.get_mut(&path) {
                                                if st.dirty_during_check {
                                                    // A new write arrived during the probe: re-arm instead of emitting stale state.
                                                    st.checking = false;
                                                    st.dirty_during_check = false;
                                                    st.last_event_at = Instant::now();
                                                    false
                                                } else {
                                                    guard.remove(&path);
                                                    true
                                                }
                                            } else {
                                                false
                                            }
                                        }
                                        StabilityOutcome::StillChanging => {
                                            // Re-arm rather than dropping the file!
                                            if let Some(st) = guard.get_mut(&path) {
                                                st.checking = false;
                                                st.dirty_during_check = false;
                                                st.last_event_at = Instant::now();
                                            }
                                            false
                                        }
                                        StabilityOutcome::GoneOrNotFile => {
                                            guard.remove(&path);
                                            false
                                        }
                                    }
                                };
                                if should_emit {
                                    let _ = ready_tx_ref.send(path).await;
                                }
                            });
                        }
                    }
                }
            }
        });

        Ok((
            Self {
                _watcher: watcher,
                stop_tx,
            },
            ready_rx,
        ))
    }

    pub fn stop(&self) {
        let _ = self.stop_tx.send(true);
    }
}

impl Drop for DirectoryWatcher {
    fn drop(&mut self) {
        let _ = self.stop_tx.send(true);
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum StabilityOutcome {
    Stable,
    StillChanging,
    GoneOrNotFile,
}

async fn verify_file_stable(path: &Path, probe_delay: Duration) -> StabilityOutcome {
    let meta1 = match tokio::fs::metadata(path).await {
        Ok(m) if m.is_file() => m,
        _ => return StabilityOutcome::GoneOrNotFile,
    };
    let size1 = meta1.len();
    let mtime1: Option<SystemTime> = meta1.modified().ok();
    if !probe_delay.is_zero() {
        tokio::time::sleep(probe_delay).await;
    }
    let meta2 = match tokio::fs::metadata(path).await {
        Ok(m) if m.is_file() => m,
        _ => return StabilityOutcome::GoneOrNotFile,
    };
    let size2 = meta2.len();
    let mtime2: Option<SystemTime> = meta2.modified().ok();
    if size1 == size2 && mtime1 == mtime2 && size2 > 0 {
        debug!(path = %path.display(), size = size2, "watched file stabilized (size & mtime matched)");
        StabilityOutcome::Stable
    } else {
        debug!(
            path = %path.display(),
            size1,
            size2,
            "watched file still changing (size/mtime changed), re-arming"
        );
        StabilityOutcome::StillChanging
    }
}

/// Configuration for [`UploadWatcherController`].
#[derive(Debug, Clone)]
pub struct UploadWatcherConfig {
    /// Quiet debounce window before checking file stability and emitting a batch (default: 10s).
    pub debounce: Duration,
    /// Secondary `(size, mtime)` verification window (default: 500ms).
    pub stability_probe: Duration,
    /// Global upload ignore filter rules.
    pub filters: UploadFilterRules,
}

impl Default for UploadWatcherConfig {
    fn default() -> Self {
        Self {
            debounce: DEFAULT_WATCH_DEBOUNCE,
            stability_probe: DEFAULT_STABILITY_PROBE,
            filters: UploadFilterRules::default(),
        }
    }
}

/// Stabilized, debounced upload batch emitted by [`UploadWatcherController`] for a specific task.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WatchTriggerBatch {
    pub task_index: usize,
    pub task_name: String,
    pub generate_strm: bool,
    /// Target STRM task index (`>= 0` explicit task, `-1` auto-match by remote path).
    pub strm_task_index: i64,
    pub paths: Vec<PathBuf>,
}

impl WatchTriggerBatch {
    /// Return explicit STRM task index if `strm_task_index >= 0`, or `None` for `-1` (auto-match).
    pub fn explicit_strm_task_index(&self) -> Option<usize> {
        usize::try_from(self.strm_task_index).ok()
    }
}

#[derive(Debug, Clone)]
struct WatchedTaskSpec {
    index: usize,
    name: String,
    generate_strm: bool,
    strm_task_index: i64,
    config: UploadTaskConfig,
    root_dir: PathBuf,
    canon_root: PathBuf,
    include_exts: HashSet<String>,
    exclude_exts: HashSet<String>,
    exclude_dir_names: HashSet<String>,
    exclude_dir_prefixes: Vec<String>,
}

impl WatchedTaskSpec {
    fn from_config(index: usize, task: &UploadTaskConfig) -> Option<Self> {
        if !task.enabled || !task.watch || task.local_dir.trim().is_empty() {
            return None;
        }
        let root_dir = PathBuf::from(task.local_dir.trim());
        if !root_dir.is_dir() {
            return None;
        }
        let canon_root = std::fs::canonicalize(&root_dir).unwrap_or_else(|_| root_dir.clone());
        let include_exts: HashSet<String> = normalize_ext_list(&task.include_exts)
            .into_iter()
            .collect();
        let exclude_exts: HashSet<String> = normalize_ext_list(&task.exclude_exts)
            .into_iter()
            .collect();
        let mut exclude_dir_names = HashSet::new();
        let mut exclude_dir_prefixes = Vec::new();
        for rule in normalize_dir_rule_list(&task.exclude_dirs) {
            let lower = rule.to_ascii_lowercase();
            if lower.contains('/') {
                exclude_dir_prefixes.push(lower);
            } else {
                exclude_dir_names.insert(lower);
            }
        }
        Some(Self {
            index,
            name: task.name.clone(),
            generate_strm: task.generate_strm,
            strm_task_index: task.strm_task_index,
            config: task.clone(),
            root_dir,
            canon_root,
            include_exts,
            exclude_exts,
            exclude_dir_names,
            exclude_dir_prefixes,
        })
    }

    fn matches_path(&self, path: &Path, global_filters: &UploadFilterRules) -> bool {
        if is_manifest_file(path) || global_filters.should_ignore_file(path) {
            return false;
        }
        let canon_or_raw = std::fs::canonicalize(path).unwrap_or_else(|_| path.to_path_buf());
        let rel = match canon_or_raw
            .strip_prefix(&self.canon_root)
            .or_else(|_| path.strip_prefix(&self.root_dir))
        {
            Ok(r) => r,
            Err(_) => return false,
        };
        if let Some(parent) = rel.parent() {
            let parent_slash = parent.to_string_lossy().replace('\\', "/");
            let trimmed = parent_slash.trim_matches('/').to_ascii_lowercase();
            if !trimmed.is_empty() {
                for seg in trimmed.split('/') {
                    if self.exclude_dir_names.contains(seg) {
                        return false;
                    }
                }
                for prefix in &self.exclude_dir_prefixes {
                    if trimmed == *prefix || trimmed.starts_with(&format!("{prefix}/")) {
                        return false;
                    }
                }
            }
        }
        let ext = path
            .extension()
            .and_then(|e| e.to_str())
            .map(|e| format!(".{}", e.to_ascii_lowercase()))
            .unwrap_or_default();
        if self.exclude_exts.contains(&ext) {
            return false;
        }
        if !self.include_exts.is_empty() && !self.include_exts.contains(&ext) {
            return false;
        }
        true
    }
}

/// Multi-task upload directory watcher controller supporting:
/// - 10s quiet debounce (configurable)
/// - Race-free `(size, mtime)` stability verification (re-arms instead of dropping active writes)
/// - Runtime hot-reload of task lists (`reload_tasks`) without recreating the controller
/// - Graceful cooperative shutdown (`stop().await`)
pub struct UploadWatcherController {
    watcher: Arc<Mutex<RecommendedWatcher>>,
    watched_dirs: Arc<Mutex<BTreeSet<PathBuf>>>,
    tasks: Arc<Mutex<Vec<WatchedTaskSpec>>>,
    stop_tx: watch::Sender<bool>,
    running: Arc<Mutex<bool>>,
    bg_task: Mutex<Option<JoinHandle<()>>>,
}

impl UploadWatcherController {
    /// Start watching all enabled tasks with `watch == true`, emitting stabilized batches on `rx`.
    pub fn start(
        tasks: Vec<UploadTaskConfig>,
        config: UploadWatcherConfig,
    ) -> Result<(Self, mpsc::Receiver<WatchTriggerBatch>)> {
        let (raw_tx, mut raw_rx) = mpsc::channel::<PathBuf>(2048);
        let (batch_tx, batch_rx) = mpsc::channel::<WatchTriggerBatch>(256);
        let (stop_tx, mut stop_rx) = watch::channel(false);

        let watcher = notify::recommended_watcher(move |res: notify::Result<Event>| {
            if let Ok(event) = res
                && matches!(event.kind, EventKind::Create(_) | EventKind::Modify(_))
            {
                for p in event.paths {
                    if !is_manifest_file(&p) {
                        let _ = raw_tx.try_send(p);
                    }
                }
            }
        })
        .map_err(|e| HexError::Other(format!("create upload watcher failed: {e}")))?;

        let watcher = Arc::new(Mutex::new(watcher));
        let watched_dirs = Arc::new(Mutex::new(BTreeSet::new()));
        let task_specs = Arc::new(Mutex::new(Vec::new()));
        let running = Arc::new(Mutex::new(true));

        let controller = Self {
            watcher: watcher.clone(),
            watched_dirs: watched_dirs.clone(),
            tasks: task_specs.clone(),
            stop_tx,
            running: running.clone(),
            bg_task: Mutex::new(None),
        };
        controller.reload_tasks(tasks)?;

        let debounce = config.debounce;
        let probe_delay = config.stability_probe;
        let filters = Arc::new(config.filters);
        let poll_interval = (debounce / 4).clamp(Duration::from_millis(25), DEFAULT_POLL_TICK);

        let pending: Arc<Mutex<HashMap<PathBuf, PendingFileState>>> =
            Arc::new(Mutex::new(HashMap::new()));
        let (stable_tx, mut stable_rx) = mpsc::channel::<PathBuf>(2048);

        let handle = tokio::spawn(async move {
            let mut ticker = tokio::time::interval(poll_interval);
            ticker.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);

            loop {
                tokio::select! {
                    biased;
                    changed = stop_rx.changed() => {
                        if changed.is_err() || *stop_rx.borrow() {
                            break;
                        }
                    }
                    maybe_path = raw_rx.recv() => {
                        let Some(path) = maybe_path else {
                            break;
                        };
                        let now = Instant::now();
                        let mut guard = pending.lock().unwrap_or_else(|e| e.into_inner());
                        match guard.get_mut(&path) {
                            Some(st) => {
                                st.last_event_at = now;
                                if st.checking {
                                    st.dirty_during_check = true;
                                }
                            }
                            None => {
                                guard.insert(path, PendingFileState {
                                    last_event_at: now,
                                    checking: false,
                                    dirty_during_check: false,
                                });
                            }
                        }
                    }
                    Some(first_stable) = stable_rx.recv() => {
                        let mut stabilized = vec![first_stable];
                        while let Ok(more) = stable_rx.try_recv() {
                            stabilized.push(more);
                        }
                        let specs = task_specs.lock().unwrap_or_else(|e| e.into_inner()).clone();
                        let mut grouped: BTreeMap<usize, (String, bool, i64, BTreeSet<PathBuf>)> =
                            BTreeMap::new();
                        for p in stabilized {
                            for spec in &specs {
                                if spec.matches_path(&p, &filters) {
                                    grouped
                                        .entry(spec.index)
                                        .or_insert_with(|| {
                                            (
                                                spec.name.clone(),
                                                spec.generate_strm,
                                                spec.strm_task_index,
                                                BTreeSet::new(),
                                            )
                                        })
                                        .3
                                        .insert(p.clone());
                                }
                            }
                        }
                        for (task_index, (task_name, generate_strm, strm_task_index, set)) in
                            grouped
                        {
                            let paths: Vec<PathBuf> = set.into_iter().collect();
                            if !paths.is_empty() {
                                let _ = batch_tx
                                    .send(WatchTriggerBatch {
                                        task_index,
                                        task_name,
                                        generate_strm,
                                        strm_task_index,
                                        paths,
                                    })
                                    .await;
                            }
                        }
                    }
                    _ = ticker.tick() => {
                        let now = Instant::now();
                        let ready_to_probe: Vec<PathBuf> = {
                            let mut guard = pending.lock().unwrap_or_else(|e| e.into_inner());
                            let mut list = Vec::new();
                            for (p, st) in guard.iter_mut() {
                                if !st.checking && now.saturating_duration_since(st.last_event_at) >= debounce {
                                    st.checking = true;
                                    st.dirty_during_check = false;
                                    list.push(p.clone());
                                }
                            }
                            list
                        };

                        for path in ready_to_probe {
                            let pending_ref = pending.clone();
                            let stable_tx_ref = stable_tx.clone();
                            tokio::spawn(async move {
                                let outcome = verify_file_stable(&path, probe_delay).await;
                                let should_emit = {
                                    let mut guard = pending_ref.lock().unwrap_or_else(|e| e.into_inner());
                                    match outcome {
                                        StabilityOutcome::Stable => {
                                            if let Some(st) = guard.get_mut(&path) {
                                                if st.dirty_during_check {
                                                    st.checking = false;
                                                    st.dirty_during_check = false;
                                                    st.last_event_at = Instant::now();
                                                    false
                                                } else {
                                                    guard.remove(&path);
                                                    true
                                                }
                                            } else {
                                                false
                                            }
                                        }
                                        StabilityOutcome::StillChanging => {
                                            if let Some(st) = guard.get_mut(&path) {
                                                st.checking = false;
                                                st.dirty_during_check = false;
                                                st.last_event_at = Instant::now();
                                            }
                                            false
                                        }
                                        StabilityOutcome::GoneOrNotFile => {
                                            guard.remove(&path);
                                            false
                                        }
                                    }
                                };
                                if should_emit {
                                    let _ = stable_tx_ref.send(path).await;
                                }
                            });
                        }
                    }
                }
            }

            *running.lock().unwrap_or_else(|e| e.into_inner()) = false;
            debug!("UploadWatcherController event loop stopped cleanly");
        });

        *controller.bg_task.lock().unwrap_or_else(|e| e.into_inner()) = Some(handle);
        Ok((controller, batch_rx))
    }

    /// Convenience helper that starts [`UploadWatcherController`] and dispatches every stabilized
    /// batch to an async handler closure until [`Self::stop`] is called.
    pub fn start_with_handler<F, Fut>(
        tasks: Vec<UploadTaskConfig>,
        config: UploadWatcherConfig,
        handler: F,
    ) -> Result<Self>
    where
        F: Fn(WatchTriggerBatch) -> Fut + Send + Sync + 'static,
        Fut: Future<Output = ()> + Send + 'static,
    {
        let (controller, mut rx) = Self::start(tasks, config)?;
        let handler = Arc::new(handler);
        let mut stop_rx = controller.stop_tx.subscribe();
        tokio::spawn(async move {
            loop {
                tokio::select! {
                    biased;
                    changed = stop_rx.changed() => {
                        if changed.is_err() || *stop_rx.borrow() {
                            break;
                        }
                    }
                    maybe_batch = rx.recv() => {
                        let Some(batch) = maybe_batch else {
                            break;
                        };
                        (handler)(batch).await;
                    }
                }
            }
        });
        Ok(controller)
    }

    /// Start watching `tasks` and automatically enqueue stabilized file batches into `queue` with
    /// each task's real `task_index` and `strm_task_index: i64` (supporting `-1` auto-match),
    /// ensuring `RapidUploadProber`, per-task progress tracking, and `PostUploadHook`s all fire.
    pub fn start_with_queue<R>(
        tasks: Vec<UploadTaskConfig>,
        config: UploadWatcherConfig,
        queue: UploadQueue,
        resolve_driver: R,
    ) -> Result<Self>
    where
        R: Fn(&UploadTaskConfig) -> Option<Arc<dyn StorageDriver>> + Send + Sync + 'static,
    {
        let (controller, mut rx) = Self::start(tasks, config)?;
        let specs_ref = controller.tasks.clone();
        let resolve_driver = Arc::new(resolve_driver);
        let mut stop_rx = controller.stop_tx.subscribe();
        tokio::spawn(async move {
            loop {
                tokio::select! {
                    biased;
                    changed = stop_rx.changed() => {
                        if changed.is_err() || *stop_rx.borrow() {
                            break;
                        }
                    }
                    maybe_batch = rx.recv() => {
                        let Some(batch) = maybe_batch else {
                            break;
                        };
                        let task_opt = {
                            let specs = specs_ref.lock().unwrap_or_else(|e| e.into_inner());
                            specs
                                .iter()
                                .find(|s| s.index == batch.task_index)
                                .or_else(|| specs.iter().find(|s| s.name == batch.task_name))
                                .map(|s| s.config.clone())
                        };
                        let Some(task) = task_opt else {
                            continue;
                        };
                        let Some(driver) = (resolve_driver)(&task) else {
                            warn!(
                                task_index = batch.task_index,
                                task = %task.name,
                                "upload watcher triggered but driver resolver returned None"
                            );
                            continue;
                        };
                        let opts = UploadRunOptions::default().with_task_index(batch.task_index);
                        if let Err(e) = queue
                            .run_task_for_paths_with_options(driver, &task, &batch.paths, 0, opts)
                            .await
                        {
                            warn!(
                                task_index = batch.task_index,
                                task = %task.name,
                                error = %e,
                                "watched upload batch execution failed"
                            );
                        }
                    }
                }
            }
        });
        Ok(controller)
    }

    /// Hot-reload the active upload task list at runtime, registering newly added directories and
    /// unwatching removed or disabled task directories without restarting the event loop.
    pub fn reload_tasks(&self, tasks: Vec<UploadTaskConfig>) -> Result<()> {
        let mut specs = Vec::new();
        let mut desired_dirs = BTreeSet::new();
        for (idx, task) in tasks.iter().enumerate() {
            if let Some(spec) = WatchedTaskSpec::from_config(idx, task) {
                desired_dirs.insert(spec.root_dir.clone());
                specs.push(spec);
            } else if task.enabled && task.watch && !task.local_dir.trim().is_empty() {
                warn!(
                    task = %task.name,
                    dir = %task.local_dir,
                    "skipping upload watcher reload for non-existent directory"
                );
            }
        }

        {
            let mut w = self.watcher.lock().unwrap_or_else(|e| e.into_inner());
            let mut cur = self.watched_dirs.lock().unwrap_or_else(|e| e.into_inner());

            let to_remove: Vec<PathBuf> = cur.difference(&desired_dirs).cloned().collect();
            for old in to_remove {
                if let Err(e) = w.unwatch(&old) {
                    warn!(dir = %old.display(), error = %e, "failed to unwatch removed upload dir");
                }
                cur.remove(&old);
            }

            let to_add: Vec<PathBuf> = desired_dirs.difference(&cur).cloned().collect();
            for new_dir in to_add {
                w.watch(&new_dir, RecursiveMode::Recursive).map_err(|e| {
                    HexError::Other(format!("watch upload dir {} failed: {e}", new_dir.display()))
                })?;
                info!(dir = %new_dir.display(), "registered upload watch directory");
                cur.insert(new_dir);
            }
        }

        *self.tasks.lock().unwrap_or_else(|e| e.into_inner()) = specs;
        Ok(())
    }

    pub fn watched_dirs(&self) -> Vec<PathBuf> {
        self.watched_dirs
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .iter()
            .cloned()
            .collect()
    }

    pub fn is_running(&self) -> bool {
        *self.running.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// Gracefully stop the watcher loop and await clean shutdown.
    pub async fn stop(&self) {
        let _ = self.stop_tx.send(true);
        let handle = self.bg_task.lock().unwrap_or_else(|e| e.into_inner()).take();
        if let Some(h) = handle {
            let _ = h.await;
        }
        *self.running.lock().unwrap_or_else(|e| e.into_inner()) = false;
    }
}

impl Drop for UploadWatcherController {
    fn drop(&mut self) {
        let _ = self.stop_tx.send(true);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn watcher_stabilizes_multiple_files_concurrently_without_serial_blocking() {
        let dir = tempfile::tempdir().unwrap();
        let (watcher, mut rx) =
            DirectoryWatcher::watch(dir.path(), Duration::from_millis(200)).unwrap();

        let start = Instant::now();
        tokio::fs::write(dir.path().join("a.mkv"), b"video-a")
            .await
            .unwrap();
        tokio::fs::write(dir.path().join("b.mkv"), b"video-b")
            .await
            .unwrap();

        let mut seen = HashSet::new();
        let deadline = tokio::time::sleep(Duration::from_secs(3));
        tokio::pin!(deadline);
        while seen.len() < 2 {
            tokio::select! {
                Some(p) = rx.recv() => {
                    if let Some(name) = p.file_name().and_then(|n| n.to_str()) {
                        seen.insert(name.to_owned());
                    }
                }
                _ = &mut deadline => break,
            }
        }
        assert!(seen.contains("a.mkv"));
        assert!(seen.contains("b.mkv"));
        assert!(start.elapsed() < Duration::from_secs(2));
        watcher.stop();
    }

    #[tokio::test]
    async fn watcher_rearms_active_writes_without_dropping_file() {
        let dir = tempfile::tempdir().unwrap();
        let (watcher, mut rx) =
            DirectoryWatcher::watch(dir.path(), Duration::from_millis(120)).unwrap();

        let target = dir.path().join("growing.mkv");
        tokio::fs::write(&target, b"chunk1").await.unwrap();
        tokio::time::sleep(Duration::from_millis(60)).await;
        tokio::fs::write(&target, b"chunk1-chunk2").await.unwrap();
        tokio::time::sleep(Duration::from_millis(60)).await;
        tokio::fs::write(&target, b"chunk1-chunk2-final")
            .await
            .unwrap();

        let got = tokio::time::timeout(Duration::from_secs(3), rx.recv())
            .await
            .expect("must not drop file that changed during debounce")
            .expect("channel should remain open");
        assert!(got.ends_with("growing.mkv"));
        assert_eq!(
            tokio::fs::read(&target).await.unwrap(),
            b"chunk1-chunk2-final"
        );
        watcher.stop();
    }

    #[tokio::test]
    async fn controller_supports_hot_reload_filters_and_graceful_stop() {
        let dir_a = tempfile::tempdir().unwrap();
        let dir_b = tempfile::tempdir().unwrap();

        let cfg = UploadWatcherConfig {
            debounce: Duration::from_millis(120),
            stability_probe: Duration::from_millis(50),
            filters: UploadFilterRules::default(),
        };

        let task_a = UploadTaskConfig {
            name: "task-a".into(),
            local_dir: dir_a.path().to_string_lossy().into_owned(),
            remote_dir: "/A".into(),
            enabled: true,
            watch: true,
            include_exts: vec![".mkv".into()],
            exclude_dirs: vec!["ignored_sub".into()],
            ..Default::default()
        };
        let (controller, mut rx) = UploadWatcherController::start(vec![task_a], cfg).unwrap();
        assert!(controller.is_running());
        assert_eq!(controller.watched_dirs().len(), 1);

        // Excluded dir and excluded extension must NOT trigger
        tokio::fs::create_dir_all(dir_a.path().join("ignored_sub"))
            .await
            .unwrap();
        tokio::fs::write(dir_a.path().join("ignored_sub/skip.mkv"), b"no")
            .await
            .unwrap();
        tokio::fs::write(dir_a.path().join("readme.txt"), b"no")
            .await
            .unwrap();

        // Hot-reload to watch dir_b instead of dir_a!
        let task_b = UploadTaskConfig {
            name: "task-b".into(),
            local_dir: dir_b.path().to_string_lossy().into_owned(),
            remote_dir: "/B".into(),
            enabled: true,
            watch: true,
            ..Default::default()
        };
        controller.reload_tasks(vec![task_b]).unwrap();
        let dirs = controller.watched_dirs();
        assert_eq!(dirs.len(), 1);
        assert_eq!(dirs[0], dir_b.path());

        tokio::fs::write(dir_b.path().join("fresh.mkv"), b"video-data")
            .await
            .unwrap();

        let batch = tokio::time::timeout(Duration::from_secs(3), rx.recv())
            .await
            .expect("expected hot-reloaded watch trigger")
            .expect("channel open");
        assert_eq!(batch.task_name, "task-b");
        assert_eq!(batch.task_index, 0);
        assert_eq!(batch.strm_task_index, -1);
        assert_eq!(batch.explicit_strm_task_index(), None);
        assert!(batch.paths.iter().any(|p| p.ends_with("fresh.mkv")));

        controller.stop().await;
        assert!(!controller.is_running());
    }

    #[tokio::test]
    async fn watcher_start_with_queue_preserves_real_task_index_auto_strm_and_fires_post_hook() {
        use async_trait::async_trait;
        use hexgate_core::{
            BehaviorEvent, DownloadInfo, EventBus, SpaceInfo, UploadOutcome, VfsFile, VfsKind,
        };
        use hexgate_db::Database;

        use crate::queue::{PostUploadEvent, PostUploadHook};

        struct HookSink(Arc<Mutex<Vec<PostUploadEvent>>>);
        #[async_trait]
        impl PostUploadHook for HookSink {
            async fn on_upload_completed(&self, event: PostUploadEvent) {
                self.0.lock().unwrap().push(event);
            }
        }

        struct SimpleDriver;
        #[async_trait]
        impl StorageDriver for SimpleDriver {
            fn kind(&self) -> VfsKind {
                VfsKind::P115
            }
            fn account_name(&self) -> &str {
                "watch-drv"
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
            async fn list_flat_tree(
                &self,
                _d: &str,
                _r: &str,
                _t: Option<u8>,
            ) -> Result<Vec<VfsFile>> {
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
                let len = tokio::fs::metadata(local_path).await?.len() as i64;
                Ok(UploadOutcome {
                    rapid: false,
                    file_name: remote_name.to_owned(),
                    file_size: len,
                    sha1: String::new(),
                    remote_dir_id: remote_dir_id.to_owned(),
                    pick_code: Some("pc_w".into()),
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
        let sink = Arc::new(Mutex::new(Vec::new()));
        let queue = UploadQueue::new(db.store().clone(), EventBus::new(16), 2)
            .with_post_upload_hook(Arc::new(HookSink(sink.clone())));

        let dir_inactive = tempfile::tempdir().unwrap();
        let dir_active = tempfile::tempdir().unwrap();

        let tasks = vec![
            UploadTaskConfig {
                name: "disabled-task-0".into(),
                local_dir: dir_inactive.path().to_string_lossy().into_owned(),
                remote_dir: "/Disabled".into(),
                enabled: false,
                watch: false,
                ..Default::default()
            },
            UploadTaskConfig {
                name: "watched-task-1".into(),
                local_dir: dir_active.path().to_string_lossy().into_owned(),
                remote_dir: "/Watched".into(),
                enabled: true,
                watch: true,
                generate_strm: true,
                strm_task_index: -1,
                ..Default::default()
            },
        ];

        let cfg = UploadWatcherConfig {
            debounce: Duration::from_millis(120),
            stability_probe: Duration::from_millis(50),
            filters: UploadFilterRules::default(),
        };
        let drv: Arc<dyn StorageDriver> = Arc::new(SimpleDriver);
        let controller = UploadWatcherController::start_with_queue(
            tasks,
            cfg,
            queue.clone(),
            move |_| Some(drv.clone()),
        )
        .unwrap();

        tokio::fs::write(dir_active.path().join("dropped.mkv"), b"watched-video")
            .await
            .unwrap();

        let mut received = None;
        for _ in 0..40 {
            if let Some(ev) = sink.lock().unwrap().first().cloned() {
                received = Some(ev);
                break;
            }
            tokio::time::sleep(Duration::from_millis(50)).await;
        }

        let ev = received.expect("watcher should trigger upload and PostUploadHook");
        assert_eq!(ev.task_index, 1, "must pass real upload task index (1), not 0");
        assert_eq!(ev.task_name, "watched-task-1");
        assert!(ev.generate_strm);
        assert_eq!(ev.strm_task_index, -1);
        assert_eq!(ev.explicit_strm_task_index(), None);
        assert_eq!(ev.uploaded_files.len(), 1);

        let prog = queue
            .task_progress(1)
            .expect("progress must be keyed by real task_index=1");
        assert_eq!(prog.task_index, 1);
        assert_eq!(prog.uploaded_files, 1);
        assert!(!prog.running);

        controller.stop().await;
    }
}
