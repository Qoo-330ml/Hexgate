use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;

use hexgate_core::{
    build_ext_set, normalize_cloud_path, BehaviorEvent, Result, StorageDriver, StrmConfig,
    StrmTaskConfig, VfsFile,
};
use hexgate_db::Store;
use serde::{Deserialize, Serialize};
use tracing::{info, warn};

use crate::baseline::{
    load_baseline_snapshot_with_meta, save_baseline_snapshot, BaselineFileEntry, LoadedBaseline,
    ObservedFile,
};
use crate::generator::{
    effective_cache_driver_name, effective_output_dir, resolve_effective_task_for_driver,
    vfs_file_to_remote_cache_row, StrmGeneratedEntry, StrmGenerator, StrmRunOptions, StrmRunReport,
};

const INCREMENTAL_PAGE_LIMIT: usize = 500;
const INCREMENTAL_MAX_PAGES: usize = 10;

/// Target account descriptor for multi-account incremental STRM synchronization.
#[derive(Clone)]
pub struct AccountSyncTarget {
    /// Canonical account identifier (e.g. `CookieAccount::quota_key()` such as `"uid:12345"` or
    /// account name), used to isolate life-event cursors and baselines per 115 account.
    pub account_key: String,
    /// Configured storage/account display name matching `StrmTaskConfig::storage_name`.
    pub account_name: String,
    /// Storage driver backing this account.
    pub driver: Arc<dyn StorageDriver>,
    /// Optional explicit binding generation; `<= 0` resolves from SQLite's high-water mark.
    pub binding_generation: i64,
    /// When `true`, tasks with empty or `"115"` `storage_name` are routed to this account.
    pub is_default: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct IncrementalReport {
    pub account_key: String,
    pub polled_events: usize,
    pub new_events: usize,
    pub ignored_events: usize,
    pub triggered_full_fallback: bool,
    pub incremental_applied: usize,
    pub strm_reports: Vec<StrmRunReport>,
    #[serde(default)]
    pub added_entries: Vec<StrmGeneratedEntry>,
    #[serde(default)]
    pub removed_paths: Vec<String>,
}

/// Alias for [`IncrementalReport`] for caller ergonomics.
pub type IncrementalStrmReport = IncrementalReport;

fn record_incremental_added_entry(report: &mut StrmRunReport, entry: StrmGeneratedEntry) {
    report.removed_paths.retain(|p| p != &entry.strm_path);
    report.added_entries.retain(|e| e.strm_path != entry.strm_path);
    report.added_entries.push(entry);
}

fn record_incremental_removed_path(report: &mut StrmRunReport, strm_path: String) {
    report.added_entries.retain(|e| e.strm_path != strm_path);
    if !report.removed_paths.contains(&strm_path) {
        report.removed_paths.push(strm_path);
    }
}

fn build_generated_entry(
    strm_path: String,
    vf: &VfsFile,
    driver_name: &str,
    task: &StrmTaskConfig,
) -> StrmGeneratedEntry {
    StrmGeneratedEntry {
        strm_path,
        remote_path: vf.path.clone(),
        pick_code: vf.pick_code.clone(),
        file_id: vf.id.clone(),
        file_name: vf.name.clone(),
        file_size: vf.size,
        sha1: vf.sha1.clone(),
        driver_name: driver_name.to_owned(),
        media_type: task.media_type.trim().to_owned(),
    }
}

/// Returns `true` if a 115 `/behavior/detail` `event_type` represents a file/directory mutation
/// that can affect STRM generation (upload, copy, move, share receive, mkdir, rename, extract,
/// offline download completion, delete). Includes 23 (copy) and 24 (rename). Non-mutation events
/// (e.g. playback, browse, star) are ignored so they do not trigger redundant STRM updates.
pub fn is_strm_relevant_event_type(event_type: i32) -> bool {
    matches!(
        event_type,
        1 | 2 | 5 | 6 | 7 | 14 | 17 | 18 | 19 | 20 | 22 | 23 | 24
    )
}

/// Build an account-scoped baseline key so multiple 115 accounts never collide even when two
/// tasks share the same name.
pub fn scoped_baseline_task_key(account_key: &str, task_name: &str) -> String {
    let acct = account_key.trim();
    let name = task_name.trim();
    if acct.is_empty() {
        name.to_owned()
    } else {
        format!("{acct}::{name}")
    }
}

/// Normalize a local STRM output directory path for stable baseline identity comparisons
/// (matching Go `filepath.Clean(strings.TrimSpace(outputDir))`).
pub fn normalize_baseline_output_dir(raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return String::new();
    }
    let replaced = trimmed.replace('\\', "/");
    let is_abs = replaced.starts_with('/');
    let mut parts: Vec<&str> = Vec::new();
    for seg in replaced.split('/') {
        match seg {
            "" | "." => {}
            ".." => {
                if parts.last().is_some_and(|&p| p != "..") {
                    parts.pop();
                } else if !is_abs {
                    parts.push("..");
                }
            }
            other => parts.push(other),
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

/// Build a path-isolated baseline key combining account, task name, normalized `root_path`,
/// and normalized `output_dir` so empty/duplicate task names or edited paths never collide.
pub fn scoped_baseline_task_key_for_task(
    account_key: &str,
    task_name: &str,
    root_path: &str,
    output_dir: &str,
) -> String {
    let acct = account_key.trim();
    let name = task_name.trim();
    let norm_root = normalize_cloud_path(root_path);
    let norm_out = normalize_baseline_output_dir(output_dir);
    format!("{acct}::{name}::{norm_root}::{norm_out}")
}

fn baseline_matches_task_paths(
    loaded: &LoadedBaseline,
    expected_root_path: &str,
    expected_output_dir: &str,
) -> bool {
    let loaded_root_raw = loaded.snapshot.root_path.trim();
    if loaded_root_raw.is_empty() {
        return false;
    }
    let loaded_root = normalize_cloud_path(loaded_root_raw);
    let expected_root = normalize_cloud_path(expected_root_path);
    if loaded_root != expected_root {
        return false;
    }
    let loaded_out = normalize_baseline_output_dir(&loaded.output_dir);
    let expected_out = normalize_baseline_output_dir(expected_output_dir);
    loaded_out == expected_out
}

/// Resolve the effective account key from caller input and driver identity (never falls back to
/// hardcoded `"primary"` when the driver exposes a real account name).
pub fn resolve_account_key(requested: &str, driver: &dyn StorageDriver) -> String {
    let trimmed = requested.trim();
    if !trimmed.is_empty() {
        return trimmed.to_owned();
    }
    let drv = driver.account_name().trim();
    if !drv.is_empty() {
        drv.to_owned()
    } else {
        "default".to_owned()
    }
}

#[derive(Debug, Clone, Copy)]
enum CursorKind {
    Empty,
    EventId(i64),
    LegacyTimestamp(i64),
}

fn parse_cursor(raw: &str) -> CursorKind {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return CursorKind::Empty;
    }
    if let Some(rest) = trimmed.strip_prefix("id:")
        && let Ok(id) = rest.parse::<i64>()
        && id > 0
    {
        return CursorKind::EventId(id);
    }
    if let Ok(ts) = trimmed.parse::<i64>()
        && ts > 0
    {
        return CursorKind::LegacyTimestamp(ts);
    }
    CursorKind::Empty
}

fn join_cloud_path(dir_path: &str, name: &str) -> String {
    let trimmed = dir_path.trim_end_matches('/');
    if trimmed.is_empty() || trimmed == "/" {
        format!("/{}", name.trim_start_matches('/'))
    } else {
        format!("{trimmed}/{}", name.trim_start_matches('/'))
    }
}

fn parent_cloud_path(path: &str) -> Option<String> {
    let trimmed = path.trim_end_matches('/');
    let (parent, _) = trimmed.rsplit_once('/')?;
    if parent.is_empty() {
        Some("/".to_owned())
    } else {
        Some(parent.to_owned())
    }
}

fn matches_ext_set(name: &str, exts: &std::collections::HashSet<String>) -> bool {
    Path::new(name)
        .extension()
        .and_then(|e| e.to_str())
        .map(|e| format!(".{}", e.to_ascii_lowercase()))
        .is_some_and(|ext| exts.contains(&ext))
}

fn task_belongs_to_account(task: &StrmTaskConfig, target: &AccountSyncTarget) -> bool {
    let stype = task.storage_type.trim();
    if !stype.is_empty()
        && !stype.eq_ignore_ascii_case("115")
        && !stype.eq_ignore_ascii_case("115open")
    {
        return false;
    }
    let sname = task.storage_name.trim();
    if sname.is_empty() || sname.eq_ignore_ascii_case("115") {
        return target.is_default;
    }
    sname.eq_ignore_ascii_case(target.account_name.trim())
        || sname.eq_ignore_ascii_case(target.account_key.trim())
        || sname.eq_ignore_ascii_case(target.driver.account_name().trim())
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum BaselineKeyScope {
    Legacy,
    Scoped,
    PathIsolated,
}

/// True incremental 115 `/behavior/detail` syncer matching Go `IncrementalSync`:
/// - Skips polling completely when no enabled STRM tasks exist (0 API calls)
/// - First boot (`cursor == ""`): calls `list_changes(0, 1)` ONLY to seed the cursor (0 full scans!)
/// - Subsequent ticks: paginates up to 10 pages x 500 events until reaching the previous cursor
/// - Applies file create/move/rename/delete events (including incremental sidecar downloads!) in-memory
///   against each task's persisted `BaselineSnapshot` (`dir_map` + `file_map`) with **zero extra 115
///   API calls**, falling back to targeted `run_task()` ONLY when a directory was moved/deleted/extracted,
///   when the baseline is missing/expired (>7 days)/generation-fenced, or when >5000 events truncated.
/// - Supports multi-account independent cursor and baseline tracking via [`AccountSyncTarget`].
#[derive(Clone)]
pub struct IncrementalSyncer {
    store: Store,
    generator: Arc<StrmGenerator>,
}

impl IncrementalSyncer {
    pub fn new(store: Store, generator: Arc<StrmGenerator>) -> Self {
        Self { store, generator }
    }

    /// Poll and incrementally synchronize all configured accounts independently, tracking each
    /// account's life-event cursor and baseline under its own `account_key`.
    pub async fn poll_and_sync_multi_accounts(
        &self,
        accounts: &[AccountSyncTarget],
        global_cfg: &StrmConfig,
        tasks: &[StrmTaskConfig],
    ) -> Result<Vec<IncrementalReport>> {
        let mut reports = Vec::with_capacity(accounts.len());
        for acct in accounts {
            let scoped_tasks: Vec<StrmTaskConfig> = tasks
                .iter()
                .filter(|t| t.enabled && task_belongs_to_account(t, acct))
                .cloned()
                .collect();
            if scoped_tasks.is_empty() {
                continue;
            }
            let rep = self
                .poll_and_sync_inner(
                    &resolve_account_key(&acct.account_key, acct.driver.as_ref()),
                    acct.binding_generation,
                    acct.driver.clone(),
                    global_cfg,
                    &scoped_tasks,
                    true,
                )
                .await?;
            reports.push(rep);
        }
        Ok(reports)
    }

    /// Poll and incrementally synchronize one account descriptor.
    pub async fn poll_and_sync_account(
        &self,
        account: &AccountSyncTarget,
        global_cfg: &StrmConfig,
        tasks: &[StrmTaskConfig],
    ) -> Result<IncrementalReport> {
        let scoped_tasks: Vec<StrmTaskConfig> = tasks
            .iter()
            .filter(|t| t.enabled && task_belongs_to_account(t, account))
            .cloned()
            .collect();
        self.poll_and_sync_inner(
            &resolve_account_key(&account.account_key, account.driver.as_ref()),
            account.binding_generation,
            account.driver.clone(),
            global_cfg,
            &scoped_tasks,
            true,
        )
        .await
    }

    pub async fn poll_and_sync(
        &self,
        account_key: &str,
        binding_generation: i64,
        driver: Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        tasks: &[StrmTaskConfig],
    ) -> Result<IncrementalReport> {
        let resolved_key = resolve_account_key(account_key, driver.as_ref());
        self.poll_and_sync_inner(
            &resolved_key,
            binding_generation,
            driver,
            global_cfg,
            tasks,
            false,
        )
        .await
    }

    async fn load_task_baseline(
        &self,
        account_key: &str,
        driver_account_name: &str,
        task: &StrmTaskConfig,
        output_dir: &str,
        key_scope: BaselineKeyScope,
    ) -> Result<(String, Option<LoadedBaseline>)> {
        let trimmed_name = task.name.trim();
        let root_path = task.path.as_str();
        let path_key =
            scoped_baseline_task_key_for_task(account_key, trimmed_name, root_path, output_dir);
        let force_path_key =
            key_scope == BaselineKeyScope::PathIsolated || trimmed_name.is_empty();

        // 1. Always check the path-isolated key first.
        if let Some(loaded) = load_baseline_snapshot_with_meta(&self.store, &path_key).await? {
            if baseline_matches_task_paths(&loaded, root_path, output_dir) {
                return Ok((path_key, Some(loaded)));
            }
            warn!(
                task = trimmed_name,
                account = account_key,
                stored_root = %loaded.snapshot.root_path,
                current_root = %normalize_cloud_path(root_path),
                stored_output_dir = %loaded.output_dir,
                current_output_dir = %normalize_baseline_output_dir(output_dir),
                "STRM task root_path/output_dir changed; invalidating stale baseline"
            );
            let _ = self.store.delete_strm_baseline(&path_key).await;
            return Ok((path_key, None));
        }

        // When task name is empty or duplicated across tasks with different paths,
        // NEVER fall back to shared name-only keys to avoid cross-task baseline collision.
        if force_path_key {
            return Ok((path_key, None));
        }

        let use_scoped_key = key_scope == BaselineKeyScope::Scoped;
        let scoped_key = scoped_baseline_task_key(account_key, trimmed_name);
        if let Some(loaded) = load_baseline_snapshot_with_meta(&self.store, &scoped_key).await? {
            if baseline_matches_task_paths(&loaded, root_path, output_dir) {
                return Ok((scoped_key, Some(loaded)));
            }
            warn!(
                task = trimmed_name,
                account = account_key,
                stored_root = %loaded.snapshot.root_path,
                current_root = %normalize_cloud_path(root_path),
                stored_output_dir = %loaded.output_dir,
                current_output_dir = %normalize_baseline_output_dir(output_dir),
                "STRM task root_path/output_dir changed; invalidating stale scoped baseline"
            );
            let _ = self.store.delete_strm_baseline(&scoped_key).await;
            return Ok((scoped_key, None));
        }

        if let Some(loaded) = load_baseline_snapshot_with_meta(&self.store, trimmed_name).await? {
            let stored_acct = loaded.account_key.trim();
            let compatible = stored_acct.is_empty()
                || stored_acct.eq_ignore_ascii_case(account_key)
                || stored_acct.eq_ignore_ascii_case(driver_account_name);
            if compatible {
                let save_key = if use_scoped_key {
                    scoped_key
                } else {
                    trimmed_name.to_owned()
                };
                if baseline_matches_task_paths(&loaded, root_path, output_dir) {
                    return Ok((save_key, Some(loaded)));
                }
                warn!(
                    task = trimmed_name,
                    account = account_key,
                    stored_root = %loaded.snapshot.root_path,
                    current_root = %normalize_cloud_path(root_path),
                    stored_output_dir = %loaded.output_dir,
                    current_output_dir = %normalize_baseline_output_dir(output_dir),
                    "STRM task root_path/output_dir changed; invalidating stale legacy baseline"
                );
                let _ = self.store.delete_strm_baseline(trimmed_name).await;
                return Ok((save_key, None));
            }
        }

        let target_key = if use_scoped_key {
            scoped_key
        } else {
            trimmed_name.to_owned()
        };
        Ok((target_key, None))
    }

    async fn poll_and_sync_inner(
        &self,
        account_key: &str,
        binding_generation: i64,
        driver: Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        tasks: &[StrmTaskConfig],
        use_scoped_baseline_key: bool,
    ) -> Result<IncrementalReport> {
        let effective_gen = self
            .generator
            .resolve_binding_generation(binding_generation)
            .await;

        let mut report = IncrementalReport {
            account_key: account_key.to_owned(),
            ..Default::default()
        };

        let enabled_tasks: Vec<&StrmTaskConfig> = tasks.iter().filter(|t| t.enabled).collect();
        if enabled_tasks.is_empty() {
            return Ok(report);
        }

        let prev_cursor_raw = self
            .store
            .get_life_event_state(account_key)
            .await?
            .map(|s| s.cursor)
            .unwrap_or_default();
        let prev_cursor = parse_cursor(&prev_cursor_raw);

        // First boot: seed cursor with 1 minimal record and return without triggering full scans.
        if matches!(prev_cursor, CursorKind::Empty) {
            let seed_events = match driver.list_changes(0, 1).await {
                Ok(ev) => ev,
                Err(e) => {
                    let _ = self
                        .store
                        .upsert_life_event_state(
                            account_key,
                            effective_gen,
                            &prev_cursor_raw,
                            0,
                            &e.to_string(),
                        )
                        .await;
                    return Err(e);
                }
            };
            report.polled_events = seed_events.len();
            let seed_cursor = if let Some(first) = seed_events.first() {
                if first.id > 0 {
                    format!("id:{}", first.id)
                } else if first.update_time > 0 {
                    first.update_time.to_string()
                } else {
                    chrono::Utc::now().timestamp().to_string()
                }
            } else {
                chrono::Utc::now().timestamp().to_string()
            };
            self.store
                .upsert_life_event_state(account_key, effective_gen, &seed_cursor, 0, "")
                .await?;
            info!(
                account = account_key,
                cursor = %seed_cursor,
                generation = effective_gen,
                "seeded incremental 115 life-event cursor on first run (no full scan)"
            );
            return Ok(report);
        }

        // Paginate up to INCREMENTAL_MAX_PAGES x INCREMENTAL_PAGE_LIMIT until reaching prev_cursor.
        let mut all_events: Vec<BehaviorEvent> = Vec::new();
        let mut reached_prev_cursor = false;
        let mut truncated = false;

        for page in 0..INCREMENTAL_MAX_PAGES {
            let offset = page * INCREMENTAL_PAGE_LIMIT;
            let batch = match driver.list_changes(offset, INCREMENTAL_PAGE_LIMIT).await {
                Ok(ev) => ev,
                Err(e) => {
                    let _ = self
                        .store
                        .upsert_life_event_state(
                            account_key,
                            effective_gen,
                            &prev_cursor_raw,
                            0,
                            &e.to_string(),
                        )
                        .await;
                    return Err(e);
                }
            };
            let batch_len = batch.len();
            report.polled_events += batch_len;
            if batch_len == 0 {
                reached_prev_cursor = true;
                break;
            }
            for ev in batch {
                let is_old = match prev_cursor {
                    CursorKind::EventId(last_id) => ev.id > 0 && ev.id <= last_id,
                    CursorKind::LegacyTimestamp(last_ts) => ev.update_time < last_ts,
                    CursorKind::Empty => false,
                };
                if is_old {
                    reached_prev_cursor = true;
                    break;
                }
                all_events.push(ev);
            }
            if reached_prev_cursor || batch_len < INCREMENTAL_PAGE_LIMIT {
                reached_prev_cursor = true;
                break;
            }
        }
        if !reached_prev_cursor {
            truncated = true;
            warn!(
                account = account_key,
                polled = report.polled_events,
                "115 life-event pagination reached max pages; scheduling baseline rebuild"
            );
        }

        let mut newest_id: i64 = match prev_cursor {
            CursorKind::EventId(id) => id,
            _ => 0,
        };
        let mut newest_ts: i64 = match prev_cursor {
            CursorKind::LegacyTimestamp(ts) => ts,
            _ => 0,
        };
        let mut ignored_count = 0_usize;
        let mut pending_relevant: Vec<(String, BehaviorEvent)> = Vec::new();

        for ev in all_events {
            if ev.id > newest_id {
                newest_id = ev.id;
            }
            if ev.update_time > newest_ts {
                newest_ts = ev.update_time;
            }
            let ev_id = if ev.id > 0 {
                ev.id.to_string()
            } else {
                format!("{}:{}:{}", ev.update_time, ev.event_type, ev.file_id)
            };
            if is_strm_relevant_event_type(ev.event_type) {
                pending_relevant.push((ev_id, ev));
            } else {
                let is_new = self
                    .store
                    .mark_life_event_processed(
                        account_key,
                        &ev_id,
                        &ev.event_type.to_string(),
                        &ev.file_id,
                        &ev.file_name,
                    )
                    .await?;
                if is_new {
                    ignored_count += 1;
                }
            }
        }

        let mut unprocessed_relevant: Vec<(String, BehaviorEvent)> = Vec::new();
        for (ev_id, ev) in pending_relevant {
            let is_new = self
                .store
                .mark_life_event_processed(
                    account_key,
                    &ev_id,
                    &ev.event_type.to_string(),
                    &ev.file_id,
                    &ev.file_name,
                )
                .await?;
            if is_new {
                unprocessed_relevant.push((ev_id, ev));
            }
        }

        let newest_cursor = if newest_id > 0 {
            format!("id:{newest_id}")
        } else if newest_ts > 0 {
            newest_ts.to_string()
        } else {
            prev_cursor_raw.clone()
        };

        report.new_events = unprocessed_relevant.len();
        report.ignored_events = ignored_count;

        if unprocessed_relevant.is_empty() && !truncated {
            self.store
                .upsert_life_event_state(account_key, effective_gen, &newest_cursor, 0, "")
                .await?;
            return Ok(report);
        }

        // Apply events chronologically (oldest -> newest) so mkdir -> upload -> rename -> delete compose.
        unprocessed_relevant.sort_by_key(|(_, ev)| (ev.update_time, ev.id));

        let strm_exts = build_ext_set(&global_cfg.strm_exts);
        let meta_exts = build_ext_set(&global_cfg.metadata_exts);
        let now_unix = chrono::Utc::now().timestamp();
        let all_output_dirs: Vec<String> = global_cfg
            .tasks
            .iter()
            .map(|t| effective_output_dir(t, global_cfg))
            .filter(|s| !s.is_empty())
            .collect();

        let mut task_name_counts: HashMap<String, usize> = HashMap::new();
        for t in &enabled_tasks {
            let n = t.name.trim();
            if !n.is_empty() {
                *task_name_counts.entry(n.to_owned()).or_insert(0) += 1;
            }
        }
        for t in &global_cfg.tasks {
            let n = t.name.trim();
            if !n.is_empty() {
                let global_count = global_cfg
                    .tasks
                    .iter()
                    .filter(|other| other.name.trim() == n)
                    .count();
                let entry = task_name_counts.entry(n.to_owned()).or_insert(0);
                if global_count > *entry {
                    *entry = global_count;
                }
            }
        }

        for task in enabled_tasks {
            let effective_task = resolve_effective_task_for_driver(task, driver.as_ref());
            let task = &effective_task;
            let eff_output_dir = effective_output_dir(task, global_cfg);
            let isolate_by_paths = task.name.trim().is_empty()
                || task_name_counts
                    .get(task.name.trim())
                    .copied()
                    .unwrap_or(0)
                    > 1;
            let key_scope = if isolate_by_paths {
                BaselineKeyScope::PathIsolated
            } else if use_scoped_baseline_key {
                BaselineKeyScope::Scoped
            } else {
                BaselineKeyScope::Legacy
            };
            let (baseline_key, loaded_meta) = self
                .load_task_baseline(
                    account_key,
                    driver.account_name(),
                    task,
                    &eff_output_dir,
                    key_scope,
                )
                .await?;

            // Binding generation fence: if persisted baseline belongs to an older generation,
            // invalidate it and fall back to full scan.
            let generation_matches = loaded_meta.as_ref().is_some_and(|m| {
                m.binding_generation <= 0 || m.binding_generation == effective_gen
            });
            let loaded_snap = if generation_matches {
                loaded_meta.map(|m| m.snapshot)
            } else {
                if let Some(stale) = loaded_meta {
                    warn!(
                        task = %task.name,
                        account = account_key,
                        old_gen = stale.binding_generation,
                        new_gen = effective_gen,
                        "binding_generation changed; invalidating stale STRM baseline"
                    );
                    let _ = self.store.delete_strm_baseline(&baseline_key).await;
                }
                None
            };

            let can_apply_incrementally = !truncated
                && loaded_snap
                    .as_ref()
                    .is_some_and(|s| s.is_valid_for_incremental(now_unix));

            let mut needs_full_rescan = !can_apply_incrementally;
            if let Some(mut snap) = loaded_snap
                && can_apply_incrementally
            {
                let mut snap_dirty = false;
                let cache_driver_name = effective_cache_driver_name(task, Some(driver.as_ref()));
                let mut task_report = StrmRunReport {
                    task_name: task.name.clone(),
                    ..Default::default()
                };

                for (_, ev) in &unprocessed_relevant {
                    match ev.event_type {
                        // Directory creation (empty new dir)
                        17 => {
                            if let Some(parent_path) = snap.dir_map.get(&ev.parent_id).cloned()
                                && !ev.file_id.is_empty()
                                && !ev.file_name.is_empty()
                            {
                                let dir_path = join_cloud_path(&parent_path, &ev.file_name);
                                let vf = VfsFile {
                                    id: ev.file_id.clone(),
                                    parent_id: ev.parent_id.clone(),
                                    name: ev.file_name.clone(),
                                    path: dir_path.clone(),
                                    is_dir: true,
                                    ..Default::default()
                                };
                                if let Some(row) =
                                    vfs_file_to_remote_cache_row(&cache_driver_name, &vf)
                                {
                                    let _ = self.store.upsert_remote_file(&row).await;
                                }
                                snap.dir_map.insert(ev.file_id.clone(), dir_path);
                                snap_dirty = true;
                            }
                        }
                        // Directory copy (18): copied folder may already contain nested media files.
                        // Match Go `behavior.go:128` (`sha1 == ""` -> dir) and trigger supplement rescan.
                        18 => {
                            if snap.dir_map.contains_key(&ev.parent_id)
                                || snap.dir_map.contains_key(&ev.file_id)
                            {
                                if ev.sha1.trim().is_empty() {
                                    needs_full_rescan = true;
                                    break;
                                }
                                if let Some(parent_path) = snap.dir_map.get(&ev.parent_id).cloned()
                                    && !ev.file_id.is_empty()
                                    && !ev.file_name.is_empty()
                                {
                                    let dir_path = join_cloud_path(&parent_path, &ev.file_name);
                                    snap.dir_map.insert(ev.file_id.clone(), dir_path);
                                    snap_dirty = true;
                                }
                            }
                        }
                        // File additions (offline done, upload, share receive, copy)
                        1 | 2 | 14 | 23 => {
                            // For share transfer (14) and copy (23), empty `sha1` indicates a
                            // transferred/copied directory (Go `behavior.go:128`); trigger full
                            // supplement scan so all media files inside the folder generate `.strm`.
                            if matches!(ev.event_type, 14 | 23)
                                && ev.sha1.trim().is_empty()
                                && (snap.dir_map.contains_key(&ev.parent_id)
                                    || snap.dir_map.contains_key(&ev.file_id))
                            {
                                needs_full_rescan = true;
                                break;
                            }
                            if let Some(parent_path) = snap.dir_map.get(&ev.parent_id).cloned()
                                && !ev.file_name.is_empty()
                            {
                                let full_path = join_cloud_path(&parent_path, &ev.file_name);
                                let is_media = matches_ext_set(&ev.file_name, &strm_exts);
                                let is_meta =
                                    !is_media && matches_ext_set(&ev.file_name, &meta_exts);
                                let mut pick_code = ev.pick_code.clone();
                                let mut size = 0_i64;
                                if (is_media || (task.download_metadata && is_meta))
                                    && pick_code.is_empty()
                                    && (task.effective_strm_format() == "pickcode" || is_meta)
                                    && let Ok(Some(found)) = driver
                                        .search_file_in_dir(&ev.parent_id, &ev.file_name)
                                        .await
                                {
                                    pick_code = found.pick_code;
                                    size = found.size;
                                }
                                let vf = VfsFile {
                                    id: ev.file_id.clone(),
                                    parent_id: ev.parent_id.clone(),
                                    name: ev.file_name.clone(),
                                    path: full_path.clone(),
                                    size,
                                    sha1: ev.sha1.clone(),
                                    pick_code: pick_code.clone(),
                                    is_dir: false,
                                    ..Default::default()
                                };
                                if let Some(row) =
                                    vfs_file_to_remote_cache_row(&cache_driver_name, &vf)
                                    && self.store.upsert_remote_file(&row).await.is_ok()
                                {
                                    task_report.remote_files_cached += 1;
                                }
                                if is_media {
                                    let sys_host = self.generator.system_host();
                                    match self
                                        .generator
                                        .apply_single_file_with_path(
                                            global_cfg,
                                            task,
                                            &vf,
                                            effective_gen,
                                            &sys_host,
                                            0,
                                        )
                                        .await
                                    {
                                        Ok(Some(out_path)) => {
                                            task_report.strm_written += 1;
                                            report.incremental_applied += 1;
                                            record_incremental_added_entry(
                                                &mut task_report,
                                                build_generated_entry(
                                                    out_path.to_string_lossy().into_owned(),
                                                    &vf,
                                                    &cache_driver_name,
                                                    task,
                                                ),
                                            );
                                        }
                                        Ok(None) => task_report.strm_unchanged += 1,
                                        Err(e) => {
                                            task_report
                                                .errors
                                                .push(format!("apply {full_path}: {e}"));
                                        }
                                    }
                                    if !pick_code.is_empty() {
                                        task_report.pickcodes_cached += 1;
                                    }
                                    let obs = ObservedFile {
                                        file_id: ev.file_id.clone(),
                                        path: full_path.clone(),
                                        name: ev.file_name.clone(),
                                        size,
                                        sha1: ev.sha1.clone(),
                                        pick_code: pick_code.clone(),
                                    };
                                    snap.files.retain(|x| x.path != obs.path);
                                    snap.files.push(obs.clone());
                                    task_report.observed_files.push(obs);
                                } else if task.download_metadata && is_meta {
                                    match self
                                        .generator
                                        .download_single_sidecar(&driver, global_cfg, task, &vf)
                                        .await
                                    {
                                        Ok(true) => {
                                            task_report.metadata_downloaded += 1;
                                            report.incremental_applied += 1;
                                        }
                                        Ok(false) => task_report.metadata_skipped += 1,
                                        Err(e) => {
                                            task_report
                                                .errors
                                                .push(format!("sidecar {full_path}: {e}"));
                                        }
                                    }
                                }
                                if !ev.file_id.is_empty() {
                                    snap.file_map.insert(
                                        ev.file_id.clone(),
                                        BaselineFileEntry {
                                            path: full_path,
                                            pick_code,
                                            name: ev.file_name.clone(),
                                            size,
                                            sha1: ev.sha1.clone(),
                                            is_media,
                                        },
                                    );
                                }
                                snap_dirty = true;
                            }
                        }
                        // Move
                        5 | 6 => {
                            if snap.dir_map.contains_key(&ev.file_id) {
                                needs_full_rescan = true;
                                break;
                            }
                            let old_entry = snap.file_map.remove(&ev.file_id);
                            let new_parent = snap.dir_map.get(&ev.parent_id).cloned();
                            if let Some(old) = old_entry {
                                snap_dirty = true;
                                let _ = self
                                    .store
                                    .delete_remote_file_by_path(&cache_driver_name, &old.path)
                                    .await;
                                if old.is_media {
                                    if let Ok(Some(removed_path)) = self
                                        .generator
                                        .remove_single_file_with_path(global_cfg, task, &old.path)
                                        .await
                                    {
                                        task_report.orphans_deleted += 1;
                                        report.incremental_applied += 1;
                                        record_incremental_removed_path(
                                            &mut task_report,
                                            removed_path.to_string_lossy().into_owned(),
                                        );
                                    }
                                } else if task.download_metadata
                                    && matches_ext_set(&old.name, &meta_exts)
                                {
                                    let _ = self
                                        .generator
                                        .remove_single_sidecar(global_cfg, task, &old.path)
                                        .await;
                                }
                                snap.files.retain(|x| x.path != old.path);
                                if let Some(parent_path) = new_parent {
                                    let file_name = if ev.file_name.is_empty() {
                                        old.name.clone()
                                    } else {
                                        ev.file_name.clone()
                                    };
                                    let full_path = join_cloud_path(&parent_path, &file_name);
                                    let pick_code = if ev.pick_code.is_empty() {
                                        old.pick_code.clone()
                                    } else {
                                        ev.pick_code.clone()
                                    };
                                    let is_media = matches_ext_set(&file_name, &strm_exts);
                                    let is_meta =
                                        !is_media && matches_ext_set(&file_name, &meta_exts);
                                    let vf = VfsFile {
                                        id: ev.file_id.clone(),
                                        parent_id: ev.parent_id.clone(),
                                        name: file_name.clone(),
                                        path: full_path.clone(),
                                        size: old.size,
                                        sha1: old.sha1.clone(),
                                        pick_code: pick_code.clone(),
                                        is_dir: false,
                                        ..Default::default()
                                    };
                                    if let Some(row) =
                                        vfs_file_to_remote_cache_row(&cache_driver_name, &vf)
                                        && self.store.upsert_remote_file(&row).await.is_ok()
                                    {
                                        task_report.remote_files_cached += 1;
                                    }
                                    if is_media {
                                        let sys_host = self.generator.system_host();
                                        if let Ok(Some(out_path)) = self
                                            .generator
                                            .apply_single_file_with_path(
                                                global_cfg,
                                                task,
                                                &vf,
                                                effective_gen,
                                                &sys_host,
                                                0,
                                            )
                                            .await
                                        {
                                            task_report.strm_written += 1;
                                            report.incremental_applied += 1;
                                            record_incremental_added_entry(
                                                &mut task_report,
                                                build_generated_entry(
                                                    out_path.to_string_lossy().into_owned(),
                                                    &vf,
                                                    &cache_driver_name,
                                                    task,
                                                ),
                                            );
                                        }
                                        let obs = ObservedFile {
                                            file_id: ev.file_id.clone(),
                                            path: full_path.clone(),
                                            name: file_name.clone(),
                                            size: old.size,
                                            sha1: old.sha1.clone(),
                                            pick_code: pick_code.clone(),
                                        };
                                        snap.files.push(obs.clone());
                                        task_report.observed_files.push(obs);
                                    } else if task.download_metadata && is_meta {
                                        match self
                                            .generator
                                            .download_single_sidecar(&driver, global_cfg, task, &vf)
                                            .await
                                        {
                                            Ok(true) => {
                                                task_report.metadata_downloaded += 1;
                                                report.incremental_applied += 1;
                                            }
                                            Ok(false) => task_report.metadata_skipped += 1,
                                            Err(e) => {
                                                task_report
                                                    .errors
                                                    .push(format!("sidecar {full_path}: {e}"));
                                            }
                                        }
                                    }
                                    snap.file_map.insert(
                                        ev.file_id.clone(),
                                        BaselineFileEntry {
                                            path: full_path,
                                            pick_code,
                                            name: file_name,
                                            size: old.size,
                                            sha1: old.sha1,
                                            is_media,
                                        },
                                    );
                                }
                            } else if let Some(parent_path) = new_parent {
                                // Empty `sha1` on external move-in indicates a moved directory
                                // (Go `behavior.go:128`); trigger supplement scan so nested files
                                // generate `.strm` instead of being ignored as a single file.
                                if ev.sha1.trim().is_empty() {
                                    needs_full_rescan = true;
                                    break;
                                }
                                if ev.file_name.is_empty() {
                                    continue;
                                }
                                // File moved into scope from outside this task tree
                                let full_path = join_cloud_path(&parent_path, &ev.file_name);
                                let is_media = matches_ext_set(&ev.file_name, &strm_exts);
                                let is_meta =
                                    !is_media && matches_ext_set(&ev.file_name, &meta_exts);
                                let mut pick_code = ev.pick_code.clone();
                                let mut size = 0_i64;
                                if (is_media || (task.download_metadata && is_meta))
                                    && pick_code.is_empty()
                                    && (task.effective_strm_format() == "pickcode" || is_meta)
                                    && let Ok(Some(found)) = driver
                                        .search_file_in_dir(&ev.parent_id, &ev.file_name)
                                        .await
                                {
                                    pick_code = found.pick_code;
                                    size = found.size;
                                }
                                let vf = VfsFile {
                                    id: ev.file_id.clone(),
                                    parent_id: ev.parent_id.clone(),
                                    name: ev.file_name.clone(),
                                    path: full_path.clone(),
                                    size,
                                    sha1: ev.sha1.clone(),
                                    pick_code: pick_code.clone(),
                                    is_dir: false,
                                    ..Default::default()
                                };
                                if let Some(row) =
                                    vfs_file_to_remote_cache_row(&cache_driver_name, &vf)
                                    && self.store.upsert_remote_file(&row).await.is_ok()
                                {
                                    task_report.remote_files_cached += 1;
                                }
                                if is_media {
                                    let sys_host = self.generator.system_host();
                                    if let Ok(Some(out_path)) = self
                                        .generator
                                        .apply_single_file_with_path(
                                            global_cfg,
                                            task,
                                            &vf,
                                            effective_gen,
                                            &sys_host,
                                            0,
                                        )
                                        .await
                                    {
                                        task_report.strm_written += 1;
                                        report.incremental_applied += 1;
                                        record_incremental_added_entry(
                                            &mut task_report,
                                            build_generated_entry(
                                                out_path.to_string_lossy().into_owned(),
                                                &vf,
                                                &cache_driver_name,
                                                task,
                                            ),
                                        );
                                    }
                                    let obs = ObservedFile {
                                        file_id: ev.file_id.clone(),
                                        path: full_path.clone(),
                                        name: ev.file_name.clone(),
                                        size,
                                        sha1: ev.sha1.clone(),
                                        pick_code: pick_code.clone(),
                                    };
                                    snap.files.retain(|x| x.path != obs.path);
                                    snap.files.push(obs.clone());
                                    task_report.observed_files.push(obs);
                                } else if task.download_metadata && is_meta {
                                    match self
                                        .generator
                                        .download_single_sidecar(&driver, global_cfg, task, &vf)
                                        .await
                                    {
                                        Ok(true) => {
                                            task_report.metadata_downloaded += 1;
                                            report.incremental_applied += 1;
                                        }
                                        Ok(false) => task_report.metadata_skipped += 1,
                                        Err(e) => {
                                            task_report
                                                .errors
                                                .push(format!("sidecar {full_path}: {e}"));
                                        }
                                    }
                                }
                                if !ev.file_id.is_empty() {
                                    snap.file_map.insert(
                                        ev.file_id.clone(),
                                        BaselineFileEntry {
                                            path: full_path,
                                            pick_code,
                                            name: ev.file_name.clone(),
                                            size,
                                            sha1: ev.sha1.clone(),
                                            is_media,
                                        },
                                    );
                                }
                                snap_dirty = true;
                            }
                        }
                        // Rename
                        24 => {
                            if snap.dir_map.contains_key(&ev.file_id) {
                                needs_full_rescan = true;
                                break;
                            }
                            if let Some(old) = snap.file_map.remove(&ev.file_id) {
                                snap_dirty = true;
                                let _ = self
                                    .store
                                    .delete_remote_file_by_path(&cache_driver_name, &old.path)
                                    .await;
                                if old.is_media {
                                    if let Ok(Some(removed_path)) = self
                                        .generator
                                        .remove_single_file_with_path(global_cfg, task, &old.path)
                                        .await
                                    {
                                        task_report.orphans_deleted += 1;
                                        report.incremental_applied += 1;
                                        record_incremental_removed_path(
                                            &mut task_report,
                                            removed_path.to_string_lossy().into_owned(),
                                        );
                                    }
                                } else if task.download_metadata
                                    && matches_ext_set(&old.name, &meta_exts)
                                {
                                    let _ = self
                                        .generator
                                        .remove_single_sidecar(global_cfg, task, &old.path)
                                        .await;
                                }
                                snap.files.retain(|x| x.path != old.path);
                                let parent_path = snap
                                    .dir_map
                                    .get(&ev.parent_id)
                                    .cloned()
                                    .or_else(|| parent_cloud_path(&old.path));
                                if let Some(parent_path) = parent_path
                                    && !ev.file_name.is_empty()
                                {
                                    let full_path = join_cloud_path(&parent_path, &ev.file_name);
                                    let pick_code = if ev.pick_code.is_empty() {
                                        old.pick_code.clone()
                                    } else {
                                        ev.pick_code.clone()
                                    };
                                    let is_media = matches_ext_set(&ev.file_name, &strm_exts);
                                    let is_meta =
                                        !is_media && matches_ext_set(&ev.file_name, &meta_exts);
                                    let vf = VfsFile {
                                        id: ev.file_id.clone(),
                                        parent_id: ev.parent_id.clone(),
                                        name: ev.file_name.clone(),
                                        path: full_path.clone(),
                                        size: old.size,
                                        sha1: old.sha1.clone(),
                                        pick_code: pick_code.clone(),
                                        is_dir: false,
                                        ..Default::default()
                                    };
                                    if let Some(row) =
                                        vfs_file_to_remote_cache_row(&cache_driver_name, &vf)
                                        && self.store.upsert_remote_file(&row).await.is_ok()
                                    {
                                        task_report.remote_files_cached += 1;
                                    }
                                    if is_media {
                                        let sys_host = self.generator.system_host();
                                        if let Ok(Some(out_path)) = self
                                            .generator
                                            .apply_single_file_with_path(
                                                global_cfg,
                                                task,
                                                &vf,
                                                effective_gen,
                                                &sys_host,
                                                0,
                                            )
                                            .await
                                        {
                                            task_report.strm_written += 1;
                                            report.incremental_applied += 1;
                                            record_incremental_added_entry(
                                                &mut task_report,
                                                build_generated_entry(
                                                    out_path.to_string_lossy().into_owned(),
                                                    &vf,
                                                    &cache_driver_name,
                                                    task,
                                                ),
                                            );
                                        }
                                        let obs = ObservedFile {
                                            file_id: ev.file_id.clone(),
                                            path: full_path.clone(),
                                            name: ev.file_name.clone(),
                                            size: old.size,
                                            sha1: old.sha1.clone(),
                                            pick_code: pick_code.clone(),
                                        };
                                        snap.files.push(obs.clone());
                                        task_report.observed_files.push(obs);
                                    } else if task.download_metadata && is_meta {
                                        match self
                                            .generator
                                            .download_single_sidecar(&driver, global_cfg, task, &vf)
                                            .await
                                        {
                                            Ok(true) => {
                                                task_report.metadata_downloaded += 1;
                                                report.incremental_applied += 1;
                                            }
                                            Ok(false) => task_report.metadata_skipped += 1,
                                            Err(e) => {
                                                task_report
                                                    .errors
                                                    .push(format!("sidecar {full_path}: {e}"));
                                            }
                                        }
                                    }
                                    snap.file_map.insert(
                                        ev.file_id.clone(),
                                        BaselineFileEntry {
                                            path: full_path,
                                            pick_code,
                                            name: ev.file_name.clone(),
                                            size: old.size,
                                            sha1: old.sha1,
                                            is_media,
                                        },
                                    );
                                }
                            }
                        }
                        // Delete
                        22 => {
                            if snap.dir_map.contains_key(&ev.file_id) {
                                needs_full_rescan = true;
                                break;
                            }
                            if let Some(old) = snap.file_map.remove(&ev.file_id) {
                                snap_dirty = true;
                                let _ = self
                                    .store
                                    .delete_remote_file_by_path(&cache_driver_name, &old.path)
                                    .await;
                                if old.is_media {
                                    if let Ok(Some(removed_path)) = self
                                        .generator
                                        .remove_single_file_with_path(global_cfg, task, &old.path)
                                        .await
                                    {
                                        task_report.orphans_deleted += 1;
                                        report.incremental_applied += 1;
                                        record_incremental_removed_path(
                                            &mut task_report,
                                            removed_path.to_string_lossy().into_owned(),
                                        );
                                    }
                                } else if task.download_metadata
                                    && matches_ext_set(&old.name, &meta_exts)
                                {
                                    let _ = self
                                        .generator
                                        .remove_single_sidecar(global_cfg, task, &old.path)
                                        .await;
                                }
                                snap.files.retain(|x| x.path != old.path);
                            } else if let Some(parent_path) = snap.dir_map.get(&ev.parent_id)
                                && !ev.file_name.is_empty()
                            {
                                let full_path = join_cloud_path(parent_path, &ev.file_name);
                                let _ = self
                                    .store
                                    .delete_remote_file_by_path(&cache_driver_name, &full_path)
                                    .await;
                                if matches_ext_set(&ev.file_name, &strm_exts) {
                                    if let Ok(Some(removed_path)) = self
                                        .generator
                                        .remove_single_file_with_path(
                                            global_cfg,
                                            task,
                                            &full_path,
                                        )
                                        .await
                                    {
                                        task_report.orphans_deleted += 1;
                                        report.incremental_applied += 1;
                                        record_incremental_removed_path(
                                            &mut task_report,
                                            removed_path.to_string_lossy().into_owned(),
                                        );
                                    }
                                    snap.files.retain(|x| x.path != full_path);
                                    snap_dirty = true;
                                } else if task.download_metadata
                                    && matches_ext_set(&ev.file_name, &meta_exts)
                                {
                                    let _ = self
                                        .generator
                                        .remove_single_sidecar(global_cfg, task, &full_path)
                                        .await;
                                    snap_dirty = true;
                                }
                            }
                        }
                        // Extract / Recycle restore / Directory rename (including root self-rename)
                        // affecting monitored dir -> targeted full rescan
                        7 | 19 | 20
                            if snap.dir_map.contains_key(&ev.parent_id)
                                || snap.dir_map.contains_key(&ev.file_id) =>
                        {
                            needs_full_rescan = true;
                            break;
                        }
                        _ => {}
                    }
                }

                if !needs_full_rescan {
                    if snap_dirty {
                        snap.task_key = baseline_key.clone();
                        snap.cursor = newest_cursor.clone();
                        let baseline_output_dir = effective_output_dir(task, global_cfg);
                        if let Err(e) = save_baseline_snapshot(
                            &self.store,
                            account_key,
                            &baseline_output_dir,
                            effective_gen,
                            &snap.root_dir_id,
                            &snap,
                        )
                        .await
                        {
                            warn!(task = %task.name, error = %e, "failed to save incremental STRM baseline");
                        }
                    }
                    if task_report.strm_written > 0
                        || task_report.orphans_deleted > 0
                        || task_report.metadata_downloaded > 0
                    {
                        report
                            .added_entries
                            .extend(task_report.added_entries.iter().cloned());
                        report
                            .removed_paths
                            .extend(task_report.removed_paths.iter().cloned());
                        report.strm_reports.push(task_report);
                    }
                }
            }

            if needs_full_rescan {
                report.triggered_full_fallback = true;
                let run_opts = StrmRunOptions {
                    all_output_dirs: all_output_dirs.clone(),
                    cancel: None,
                    account_key: Some(account_key.to_owned()),
                    baseline_task_key: Some(baseline_key.clone()),
                    system_host: self.generator.system_host(),
                    redirect_port: 0,
                };
                match self
                    .generator
                    .run_task_with_options(
                        driver.clone(),
                        global_cfg,
                        task,
                        effective_gen,
                        run_opts,
                    )
                    .await
                {
                    Ok(r) => {
                        report.added_entries.extend(r.added_entries.iter().cloned());
                        report.removed_paths.extend(r.removed_paths.iter().cloned());
                        report.strm_reports.push(r);
                    }
                    Err(e) => {
                        let rollback_ids: Vec<String> = unprocessed_relevant
                            .iter()
                            .map(|(ev_id, _)| ev_id.clone())
                            .collect();
                        let _ = self
                            .store
                            .unmark_life_events_processed(account_key, &rollback_ids)
                            .await;
                        let _ = self
                            .store
                            .upsert_life_event_state(
                                account_key,
                                effective_gen,
                                &prev_cursor_raw,
                                0,
                                &e.to_string(),
                            )
                            .await;
                        return Err(e);
                    }
                }
            }
        }

        self.store
            .upsert_life_event_state(
                account_key,
                effective_gen,
                &newest_cursor,
                report.new_events as i64,
                "",
            )
            .await?;

        info!(
            account = account_key,
            generation = effective_gen,
            new_events = report.new_events,
            ignored_events = report.ignored_events,
            incremental_applied = report.incremental_applied,
            full_fallback = report.triggered_full_fallback,
            tasks = report.strm_reports.len(),
            "incremental STRM sync cycle complete"
        );
        Ok(report)
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;
    use std::path::Path;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Mutex;

    use async_trait::async_trait;
    use hexgate_core::{
        BehaviorEvent, DownloadInfo, EventBus, HexError, SpaceInfo, UploadOutcome, VfsFile, VfsKind,
    };
    use hexgate_db::Database;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    use super::*;

    struct MockIncrementalDriver {
        account_name: String,
        events: Mutex<Vec<BehaviorEvent>>,
        scan_calls: AtomicUsize,
        last_list_changes_limit: AtomicUsize,
        scanned_roots: Mutex<Vec<String>>,
        download_url: Option<String>,
    }

    impl MockIncrementalDriver {
        fn new(account_name: &str) -> Self {
            Self {
                account_name: account_name.to_owned(),
                events: Mutex::new(vec![]),
                scan_calls: AtomicUsize::new(0),
                last_list_changes_limit: AtomicUsize::new(0),
                scanned_roots: Mutex::new(Vec::new()),
                download_url: None,
            }
        }
    }

    #[async_trait]
    impl StorageDriver for MockIncrementalDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            &self.account_name
        }
        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            let id = if path == "/TV" { "cid-tv" } else { "cid-1" };
            Ok(VfsFile {
                id: id.into(),
                name: path.trim_start_matches('/').into(),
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
            dir_id: &str,
            root_path: &str,
            _file_type: Option<u8>,
        ) -> Result<Vec<VfsFile>> {
            self.scan_calls.fetch_add(1, Ordering::SeqCst);
            self.scanned_roots.lock().unwrap().push(root_path.to_owned());
            Ok(vec![VfsFile {
                id: format!("f1-{dir_id}"),
                parent_id: dir_id.to_owned(),
                name: "Demo.mkv".into(),
                path: format!("{root_path}/Demo.mkv"),
                size: 1024,
                is_dir: false,
                pick_code: "pc1".into(),
                ..Default::default()
            }])
        }
        async fn resolve_download(&self, pc: &str, _ua: &str) -> Result<DownloadInfo> {
            if let Some(ref url) = self.download_url {
                return Ok(DownloadInfo {
                    url: url.clone(),
                    pick_code: pc.to_owned(),
                    ..Default::default()
                });
            }
            Err(HexError::Unsupported("unused".into()))
        }
        async fn mkdir(&self, _parent_id: &str, _name: &str) -> Result<String> {
            Ok("d1".into())
        }
        async fn move_files(&self, _dst: &str, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn batch_rename(&self, _renames: &HashMap<String, String>) -> Result<()> {
            Ok(())
        }
        async fn delete_files(&self, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn upload_file(&self, _p: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
            Err(HexError::Unsupported("unused".into()))
        }
        async fn list_changes(&self, offset: usize, limit: usize) -> Result<Vec<BehaviorEvent>> {
            self.last_list_changes_limit.store(limit, Ordering::SeqCst);
            let all = self.events.lock().unwrap().clone();
            Ok(all.into_iter().skip(offset).take(limit).collect())
        }
        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
    }

    #[tokio::test]
    async fn first_boot_seeds_cursor_with_limit_1_and_zero_full_scans() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
        let syncer = IncrementalSyncer::new(store.clone(), generator);

        let out_dir = tempfile::tempdir().unwrap();
        let tasks = vec![StrmTaskConfig {
            name: "movies".into(),
            path: "/Movies".into(),
            output_dir: out_dir.path().to_string_lossy().into_owned(),
            enabled: true,
            ..Default::default()
        }];
        let driver = Arc::new(MockIncrementalDriver {
            events: Mutex::new(vec![BehaviorEvent {
                id: 9001,
                event_type: 2,
                file_id: "f9".into(),
                file_name: "Initial.mkv".into(),
                update_time: 1_700_000_000,
                ..Default::default()
            }]),
            ..MockIncrementalDriver::new("mock-115")
        });

        let rep = syncer
            .poll_and_sync("acct1", 0, driver.clone(), &StrmConfig::default(), &tasks)
            .await
            .unwrap();
        assert_eq!(driver.last_list_changes_limit.load(Ordering::SeqCst), 1);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        assert!(!rep.triggered_full_fallback);
        let state = store.get_life_event_state("acct1").await.unwrap().unwrap();
        assert_eq!(state.cursor, "id:9001");
        assert_eq!(state.binding_generation, 1);
    }

    #[tokio::test]
    async fn applies_file_add_rename_delete_and_sidecar_incrementally_with_zero_tree_scans() {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            while let Ok((mut sock, _)) = listener.accept().await {
                tokio::spawn(async move {
                    let mut buf = vec![0u8; 1024];
                    let _ = sock.read(&mut buf).await;
                    let body = b"1\n00:00:01,000 --> 00:00:02,000\nHello\n";
                    let resp = format!(
                        "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        body.len()
                    );
                    let _ = sock.write_all(resp.as_bytes()).await;
                    let _ = sock.write_all(body).await;
                });
            }
        });

        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
        let syncer = IncrementalSyncer::new(store.clone(), generator.clone());

        let out_movies = tempfile::tempdir().unwrap();
        let out_tv = tempfile::tempdir().unwrap();
        let tasks = vec![
            StrmTaskConfig {
                name: "movies".into(),
                path: "/Movies".into(),
                output_dir: out_movies.path().to_string_lossy().into_owned(),
                strip_prefix: 0,
                download_metadata: true,
                enabled: true,
                ..Default::default()
            },
            StrmTaskConfig {
                name: "tv".into(),
                path: "/TV".into(),
                output_dir: out_tv.path().to_string_lossy().into_owned(),
                strip_prefix: 0,
                enabled: true,
                ..Default::default()
            },
        ];
        let cfg = StrmConfig::default();

        let driver = Arc::new(MockIncrementalDriver {
            download_url: Some(format!("http://{addr}/sub.srt")),
            ..MockIncrementalDriver::new("mock-115")
        });

        // Build initial baselines via run_task once for each task
        for t in &tasks {
            generator.run_task(driver.clone(), &cfg, t, 1).await.unwrap();
        }
        driver.scan_calls.store(0, Ordering::SeqCst);
        driver.scanned_roots.lock().unwrap().clear();

        store
            .upsert_life_event_state("acct1", 1, "id:100", 0, "")
            .await
            .unwrap();

        // 1. Non-mutation event -> 0 scans
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 101,
            event_type: 8,
            file_id: "f1".into(),
            parent_id: "cid-1".into(),
            file_name: "Demo.mkv".into(),
            update_time: 1_700_000_001,
            ..Default::default()
        }];
        let r1 = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert_eq!(r1.new_events, 0);
        assert_eq!(r1.ignored_events, 1);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);

        // 2. Upload new movie + subtitle in /Movies -> writes .strm AND downloads .srt with 0 tree scans!
        *driver.events.lock().unwrap() = vec![
            BehaviorEvent {
                id: 102,
                event_type: 2,
                file_id: "f2".into(),
                parent_id: "cid-1".into(),
                file_name: "Arrival (2016).mkv".into(),
                pick_code: "pc_arrival".into(),
                update_time: 1_700_000_002,
                ..Default::default()
            },
            BehaviorEvent {
                id: 1020,
                event_type: 2,
                file_id: "f2_sub".into(),
                parent_id: "cid-1".into(),
                file_name: "Arrival (2016).srt".into(),
                pick_code: "pc_arrival_srt".into(),
                update_time: 1_700_000_002,
                ..Default::default()
            },
        ];
        let r2 = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        assert!(!r2.triggered_full_fallback);
        assert_eq!(r2.incremental_applied, 2);
        assert!(out_movies.path().join("Arrival (2016).strm").exists());
        assert!(out_movies.path().join("Arrival (2016).srt").exists());
        assert_eq!(
            store
                .get_pickcode_by_path("/Movies/Arrival (2016).mkv", 1)
                .await
                .unwrap()
                .as_deref(),
            Some("pc_arrival")
        );

        // 3. Rename + Delete applied incrementally with 0 tree scans!
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 1030,
            event_type: 24,
            file_id: "f2".into(),
            parent_id: "cid-1".into(),
            file_name: "Arrival (2016) 4K.mkv".into(),
            update_time: 1_700_000_003,
            ..Default::default()
        }];
        let _ = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        assert!(!out_movies.path().join("Arrival (2016).strm").exists());
        assert!(out_movies.path().join("Arrival (2016) 4K.strm").exists());

        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 1040,
            event_type: 22,
            file_id: "f2".into(),
            parent_id: "cid-1".into(),
            file_name: "Arrival (2016) 4K.mkv".into(),
            update_time: 1_700_000_004,
            ..Default::default()
        }];
        let _ = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        assert!(!out_movies.path().join("Arrival (2016) 4K.strm").exists());

        // 4. Directory delete inside /Movies triggers targeted scan ONLY for /Movies, NOT /TV!
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 1050,
            event_type: 22,
            file_id: "cid-1".into(),
            parent_id: "0".into(),
            file_name: "Movies".into(),
            update_time: 1_700_000_005,
            ..Default::default()
        }];
        let r4 = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert!(r4.triggered_full_fallback);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 1);
        assert_eq!(
            *driver.scanned_roots.lock().unwrap(),
            vec!["/Movies".to_owned()]
        );
    }

    #[tokio::test]
    async fn tracks_cursors_and_baselines_independently_across_multiple_accounts() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
        let syncer = IncrementalSyncer::new(store.clone(), generator);

        let out_a = tempfile::tempdir().unwrap();
        let out_b = tempfile::tempdir().unwrap();

        let drv_a = Arc::new(MockIncrementalDriver {
            events: Mutex::new(vec![BehaviorEvent {
                id: 500,
                event_type: 2,
                file_id: "fa".into(),
                file_name: "A.mkv".into(),
                update_time: 1_700_000_500,
                ..Default::default()
            }]),
            ..MockIncrementalDriver::new("acct_a")
        });
        let drv_b = Arc::new(MockIncrementalDriver {
            events: Mutex::new(vec![BehaviorEvent {
                id: 800,
                event_type: 2,
                file_id: "fb".into(),
                file_name: "B.mkv".into(),
                update_time: 1_700_000_800,
                ..Default::default()
            }]),
            ..MockIncrementalDriver::new("acct_b")
        });

        let tasks = vec![
            StrmTaskConfig {
                name: "shared-name".into(),
                path: "/Movies".into(),
                output_dir: out_a.path().to_string_lossy().into_owned(),
                storage_name: "acct_a".into(),
                enabled: true,
                ..Default::default()
            },
            StrmTaskConfig {
                name: "shared-name".into(),
                path: "/Movies".into(),
                output_dir: out_b.path().to_string_lossy().into_owned(),
                storage_name: "acct_b".into(),
                enabled: true,
                ..Default::default()
            },
        ];

        let targets = vec![
            AccountSyncTarget {
                account_key: "uid:10001".into(),
                account_name: "acct_a".into(),
                driver: drv_a.clone(),
                binding_generation: 0,
                is_default: true,
            },
            AccountSyncTarget {
                account_key: "uid:20002".into(),
                account_name: "acct_b".into(),
                driver: drv_b.clone(),
                binding_generation: 0,
                is_default: false,
            },
        ];

        let reps = syncer
            .poll_and_sync_multi_accounts(&targets, &StrmConfig::default(), &tasks)
            .await
            .unwrap();
        assert_eq!(reps.len(), 2);
        assert_eq!(reps[0].account_key, "uid:10001");
        assert_eq!(reps[1].account_key, "uid:20002");

        let st_a = store
            .get_life_event_state("uid:10001")
            .await
            .unwrap()
            .unwrap();
        let st_b = store
            .get_life_event_state("uid:20002")
            .await
            .unwrap()
            .unwrap();
        assert_eq!(st_a.cursor, "id:500");
        assert_eq!(st_b.cursor, "id:800");
    }

    #[tokio::test]
    async fn binding_generation_bump_invalidates_stale_baseline_and_triggers_rebuild() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
        let syncer = IncrementalSyncer::new(store.clone(), generator.clone());

        let out_dir = tempfile::tempdir().unwrap();
        let task = StrmTaskConfig {
            name: "movies".into(),
            path: "/Movies".into(),
            output_dir: out_dir.path().to_string_lossy().into_owned(),
            enabled: true,
            ..Default::default()
        };
        let cfg = StrmConfig::default();
        let driver = Arc::new(MockIncrementalDriver::new("acct1"));

        // Seed baseline at generation 1
        generator
            .run_task(driver.clone(), &cfg, &task, 1)
            .await
            .unwrap();
        driver.scan_calls.store(0, Ordering::SeqCst);
        store
            .upsert_life_event_state("acct1", 1, "id:10", 0, "")
            .await
            .unwrap();

        // Bump global binding_generation high-water mark to 2 via account fingerprint change
        let _ = store
            .ensure_and_check_binding_generation("115:main", "fp_v1", "/Movies", "init")
            .await
            .unwrap();
        let (new_gen, bumped) = store
            .ensure_and_check_binding_generation("115:main", "fp_v2", "/Movies", "rebind")
            .await
            .unwrap();
        assert!(bumped);
        assert_eq!(new_gen, 2);

        // Emit an event; passing binding_generation=0 resolves high-water=2, fences gen=1 baseline -> full rebuild!
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 11,
            event_type: 2,
            file_id: "f_new".into(),
            parent_id: "cid-1".into(),
            file_name: "NewMovie.mkv".into(),
            pick_code: "pc_new".into(),
            update_time: 1_700_000_011,
            ..Default::default()
        }];
        let rep = syncer
            .poll_and_sync("acct1", 0, driver.clone(), &cfg, &[task])
            .await
            .unwrap();
        assert!(rep.triggered_full_fallback);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 1);

        let refreshed = load_baseline_snapshot_with_meta(&store, "movies")
            .await
            .unwrap()
            .unwrap();
        assert_eq!(refreshed.binding_generation, 2);
    }

    #[tokio::test]
    async fn incremental_events_sync_remote_file_cache_on_add_rename_and_delete() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(
            StrmGenerator::new(store.clone(), EventBus::new(16)).with_system_host("192.168.1.99"),
        );
        let syncer = IncrementalSyncer::new(store.clone(), generator.clone());

        let out_dir = tempfile::tempdir().unwrap();
        let task = StrmTaskConfig {
            name: "movies".into(),
            path: "/Movies".into(),
            output_dir: out_dir.path().to_string_lossy().into_owned(),
            storage_name: "acct1".into(),
            enabled: true,
            ..Default::default()
        };
        let cfg = StrmConfig::default();
        let driver = Arc::new(MockIncrementalDriver::new("acct1"));

        // Baseline scan populates Demo.mkv in remote_file_cache
        generator
            .run_task(driver.clone(), &cfg, &task, 1)
            .await
            .unwrap();
        assert!(store
            .get_remote_file_by_path("acct1", "/Movies/Demo.mkv")
            .await
            .unwrap()
            .is_some());

        store
            .upsert_life_event_state("acct1", 1, "id:100", 0, "")
            .await
            .unwrap();

        // Add -> Rename -> Delete incrementally
        *driver.events.lock().unwrap() = vec![
            BehaviorEvent {
                id: 101,
                event_type: 2,
                file_id: "fid_inc_1".into(),
                parent_id: "cid-1".into(),
                file_name: "Arrival.mkv".into(),
                pick_code: "pc_arr".into(),
                sha1: "112233".into(),
                update_time: 1_700_000_101,
            },
            BehaviorEvent {
                id: 102,
                event_type: 24,
                file_id: "fid_inc_1".into(),
                parent_id: "cid-1".into(),
                file_name: "Arrival (2016).mkv".into(),
                pick_code: "pc_arr".into(),
                sha1: "112233".into(),
                update_time: 1_700_000_102,
            },
            BehaviorEvent {
                id: 103,
                event_type: 22,
                file_id: "f1-cid-1".into(),
                parent_id: "cid-1".into(),
                file_name: "Demo.mkv".into(),
                update_time: 1_700_000_103,
                ..Default::default()
            },
        ];

        let rep = syncer
            .poll_and_sync("acct1", 1, driver, &cfg, &[task])
            .await
            .unwrap();
        assert!(!rep.triggered_full_fallback);

        // Old name removed from cache, renamed path cached with real file_id, deleted file evicted
        assert!(store
            .get_remote_file_by_path("acct1", "/Movies/Arrival.mkv")
            .await
            .unwrap()
            .is_none());
        let renamed_row = store
            .get_remote_file_by_path("acct1", "/Movies/Arrival (2016).mkv")
            .await
            .unwrap()
            .expect("renamed file should be present in remote_file_cache");
        assert_eq!(renamed_row.file_id, "fid_inc_1");
        assert_eq!(renamed_row.pick_code, "pc_arr");
        assert!(store
            .get_remote_file_by_path("acct1", "/Movies/Demo.mkv")
            .await
            .unwrap()
            .is_none());

        // Generated incremental STRM used generator's fallback system_host!
        let strm_content = tokio::fs::read_to_string(out_dir.path().join("Arrival (2016).strm"))
            .await
            .unwrap();
        assert!(strm_content.starts_with("http://192.168.1.99:2083/strm/api/302?"));

        // IncrementalReport and inner StrmRunReport both carry accurate added_entries & removed_paths
        assert_eq!(rep.added_entries.len(), 1);
        assert_eq!(rep.added_entries[0].file_id, "fid_inc_1");
        assert_eq!(rep.added_entries[0].file_name, "Arrival (2016).mkv");
        assert_eq!(rep.added_entries[0].remote_path, "/Movies/Arrival (2016).mkv");
        assert_eq!(rep.added_entries[0].pick_code, "pc_arr");
        assert_eq!(rep.added_entries[0].sha1, "112233");
        assert_eq!(rep.added_entries[0].driver_name, "acct1");
        assert!(rep.added_entries[0]
            .strm_path
            .ends_with("Arrival (2016).strm"));
        assert!(rep
            .removed_paths
            .iter()
            .any(|p| p.ends_with("Demo.strm")));
        assert!(rep
            .removed_paths
            .iter()
            .any(|p| p.ends_with("Arrival.strm")));
        assert!(!rep
            .removed_paths
            .iter()
            .any(|p| p.ends_with("Arrival (2016).strm")));
        assert_eq!(rep.strm_reports[0].added_entries, rep.added_entries);
        assert_eq!(rep.strm_reports[0].removed_paths, rep.removed_paths);
    }

    #[tokio::test]
    async fn empty_sha1_move_copy_transfer_folder_events_trigger_targeted_supplement_scan() {
        for (idx, event_type) in [5_i32, 6, 14, 18, 23].into_iter().enumerate() {
            let db = Database::open_in_memory().await.unwrap();
            let store = db.store();
            let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
            let syncer = IncrementalSyncer::new(store.clone(), generator.clone());

            let out_movies = tempfile::tempdir().unwrap();
            let out_tv = tempfile::tempdir().unwrap();
            let tasks = vec![
                StrmTaskConfig {
                    name: "movies".into(),
                    path: "/Movies".into(),
                    output_dir: out_movies.path().to_string_lossy().into_owned(),
                    enabled: true,
                    ..Default::default()
                },
                StrmTaskConfig {
                    name: "tv".into(),
                    path: "/TV".into(),
                    output_dir: out_tv.path().to_string_lossy().into_owned(),
                    enabled: true,
                    ..Default::default()
                },
            ];
            let cfg = StrmConfig::default();
            let driver = Arc::new(MockIncrementalDriver::new("acct1"));

            for t in &tasks {
                generator.run_task(driver.clone(), &cfg, t, 1).await.unwrap();
            }
            driver.scan_calls.store(0, Ordering::SeqCst);
            driver.scanned_roots.lock().unwrap().clear();

            store
                .upsert_life_event_state("acct1", 1, "id:100", 0, "")
                .await
                .unwrap();

            // External directory (empty sha1) moved/transferred/copied into /Movies (cid-1)
            *driver.events.lock().unwrap() = vec![BehaviorEvent {
                id: 200 + idx as i64,
                event_type,
                file_id: format!("ext_dir_{event_type}"),
                parent_id: "cid-1".into(),
                file_name: "NewShowFolder".into(),
                sha1: String::new(),
                update_time: 1_700_000_200 + idx as i64,
                ..Default::default()
            }];

            let rep = syncer
                .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
                .await
                .unwrap();
            assert!(
                rep.triggered_full_fallback,
                "event_type {event_type} with empty sha1 must trigger supplement full scan"
            );
            assert_eq!(
                driver.scan_calls.load(Ordering::SeqCst),
                1,
                "event_type {event_type} should only scan affected /Movies task"
            );
            assert_eq!(
                *driver.scanned_roots.lock().unwrap(),
                vec!["/Movies".to_owned()]
            );

            // Contrast: non-empty sha1 for file events (5, 6, 14, 23) stays incremental (0 scans)
            if event_type != 18 {
                driver.scan_calls.store(0, Ordering::SeqCst);
                *driver.events.lock().unwrap() = vec![BehaviorEvent {
                    id: 300 + idx as i64,
                    event_type,
                    file_id: format!("ext_file_{event_type}"),
                    parent_id: "cid-1".into(),
                    file_name: format!("SingleFile_{event_type}.mkv"),
                    pick_code: format!("pc_single_{event_type}"),
                    sha1: "AABBCCDDEEFF00112233445566778899AABBCCDD".into(),
                    update_time: 1_700_000_300 + idx as i64,
                }];
                let rep_file = syncer
                    .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
                    .await
                    .unwrap();
                assert!(
                    !rep_file.triggered_full_fallback,
                    "event_type {event_type} with non-empty sha1 should stay incremental"
                );
                assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
                assert!(
                    out_movies
                        .path()
                        .join(format!("SingleFile_{event_type}.strm"))
                        .exists()
                );
            }
        }
    }

    #[tokio::test]
    async fn root_dir_self_rename_event_20_triggers_targeted_rescan_and_saves_effective_output_dir() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
        let syncer = IncrementalSyncer::new(store.clone(), generator.clone());

        let global_out = tempfile::tempdir().unwrap();
        let tv_out = tempfile::tempdir().unwrap();
        let global_out_str = global_out.path().to_string_lossy().into_owned();
        let cfg = StrmConfig {
            output_dir: global_out_str.clone(),
            ..Default::default()
        };
        // Task leaves `output_dir` empty so it inherits `global_cfg.output_dir`
        let tasks = vec![
            StrmTaskConfig {
                name: "movies".into(),
                path: "/Movies".into(),
                output_dir: String::new(),
                enabled: true,
                ..Default::default()
            },
            StrmTaskConfig {
                name: "tv".into(),
                path: "/TV".into(),
                output_dir: tv_out.path().to_string_lossy().into_owned(),
                enabled: true,
                ..Default::default()
            },
        ];
        let driver = Arc::new(MockIncrementalDriver::new("acct1"));

        for t in &tasks {
            generator.run_task(driver.clone(), &cfg, t, 1).await.unwrap();
        }
        driver.scan_calls.store(0, Ordering::SeqCst);
        driver.scanned_roots.lock().unwrap().clear();
        store
            .upsert_life_event_state("acct1", 1, "id:100", 0, "")
            .await
            .unwrap();

        // 1. Incremental file add persists baseline with effective_output_dir (not empty task.output_dir)
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 101,
            event_type: 2,
            file_id: "f_eff".into(),
            parent_id: "cid-1".into(),
            file_name: "Effective.mkv".into(),
            pick_code: "pc_eff".into(),
            sha1: "112233".into(),
            update_time: 1_700_000_101,
        }];
        let r_inc = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert!(!r_inc.triggered_full_fallback);
        let row = store
            .get_strm_baseline("movies")
            .await
            .unwrap()
            .expect("baseline row must exist");
        assert_eq!(row.output_dir, global_out_str);

        // 2. Root dir self-rename (event_type = 20): parent_id is "0" (outside dir_map),
        //    only file_id ("cid-1") is in dir_map -> must trigger targeted full rescan for /Movies only!
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 102,
            event_type: 20,
            file_id: "cid-1".into(),
            parent_id: "0".into(),
            file_name: "MoviesRenamed".into(),
            sha1: String::new(),
            update_time: 1_700_000_102,
            ..Default::default()
        }];
        let r_ren = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert!(r_ren.triggered_full_fallback);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 1);
        assert_eq!(
            *driver.scanned_roots.lock().unwrap(),
            vec!["/Movies".to_owned()]
        );
    }

    #[tokio::test]
    async fn baseline_invalidated_when_root_path_or_output_dir_changes() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
        let syncer = IncrementalSyncer::new(store.clone(), generator.clone());

        let out_a = tempfile::tempdir().unwrap();
        let out_b = tempfile::tempdir().unwrap();
        let cfg = StrmConfig::default();
        let driver = Arc::new(MockIncrementalDriver::new("acct1"));

        let task_v1 = StrmTaskConfig {
            name: "movies".into(),
            path: "/Movies".into(),
            output_dir: out_a.path().to_string_lossy().into_owned(),
            enabled: true,
            ..Default::default()
        };
        generator
            .run_task(driver.clone(), &cfg, &task_v1, 1)
            .await
            .unwrap();
        driver.scan_calls.store(0, Ordering::SeqCst);
        driver.scanned_roots.lock().unwrap().clear();
        store
            .upsert_life_event_state("acct1", 1, "id:10", 0, "")
            .await
            .unwrap();

        // 1. Edit task.path (/Movies -> /Movies4K): stale baseline must be rejected -> full rescan!
        let task_v2 = StrmTaskConfig {
            path: "/Movies4K".into(),
            ..task_v1.clone()
        };
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 11,
            event_type: 2,
            file_id: "f_4k".into(),
            parent_id: "cid-other".into(),
            file_name: "Dune4K.mkv".into(),
            pick_code: "pc_4k".into(),
            update_time: 1_700_000_011,
            ..Default::default()
        }];
        let rep_root = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, std::slice::from_ref(&task_v2))
            .await
            .unwrap();
        assert!(
            rep_root.triggered_full_fallback,
            "changing root_path must invalidate baseline and trigger full rescan"
        );
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 1);
        assert_eq!(
            *driver.scanned_roots.lock().unwrap(),
            vec!["/Movies4K".to_owned()]
        );

        // 2. Edit task.output_dir (out_a -> out_b): stale baseline must be rejected -> full rescan!
        driver.scan_calls.store(0, Ordering::SeqCst);
        driver.scanned_roots.lock().unwrap().clear();
        let task_v3 = StrmTaskConfig {
            output_dir: out_b.path().to_string_lossy().into_owned(),
            ..task_v2
        };
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 12,
            event_type: 2,
            file_id: "f_4k_2".into(),
            parent_id: "cid-other".into(),
            file_name: "BladeRunner.mkv".into(),
            pick_code: "pc_br".into(),
            update_time: 1_700_000_012,
            ..Default::default()
        }];
        let rep_out = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &[task_v3])
            .await
            .unwrap();
        assert!(
            rep_out.triggered_full_fallback,
            "changing output_dir must invalidate baseline and trigger full rescan"
        );
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 1);
        assert!(
            out_b.path().join("Demo.strm").exists(),
            "full rescan must populate the new output_dir"
        );
    }

    #[tokio::test]
    async fn duplicate_and_empty_task_names_have_isolated_baselines_by_paths() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
        let syncer = IncrementalSyncer::new(store.clone(), generator.clone());

        let out_a = tempfile::tempdir().unwrap();
        let out_b = tempfile::tempdir().unwrap();
        let cfg = StrmConfig::default();
        let driver = Arc::new(MockIncrementalDriver::new("acct1"));

        // Two tasks with duplicate name "shared" and different root_path + output_dir
        let tasks = vec![
            StrmTaskConfig {
                name: "shared".into(),
                path: "/Movies".into(),
                output_dir: out_a.path().to_string_lossy().into_owned(),
                enabled: true,
                ..Default::default()
            },
            StrmTaskConfig {
                name: "shared".into(),
                path: "/TV".into(),
                output_dir: out_b.path().to_string_lossy().into_owned(),
                enabled: true,
                ..Default::default()
            },
        ];

        store
            .upsert_life_event_state("acct1", 1, "id:10", 0, "")
            .await
            .unwrap();
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 11,
            event_type: 2,
            file_id: "f_init".into(),
            parent_id: "cid-1".into(),
            file_name: "Init.mkv".into(),
            pick_code: "pc_init".into(),
            update_time: 1_700_000_011,
            ..Default::default()
        }];

        // First sync builds separate isolated baselines for both tasks
        let rep1 = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert!(rep1.triggered_full_fallback);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 2);

        let key_a = scoped_baseline_task_key_for_task(
            "acct1",
            "shared",
            "/Movies",
            &out_a.path().to_string_lossy(),
        );
        let key_b = scoped_baseline_task_key_for_task(
            "acct1",
            "shared",
            "/TV",
            &out_b.path().to_string_lossy(),
        );
        assert_ne!(key_a, key_b);
        assert!(load_baseline_snapshot_with_meta(&store, &key_a)
            .await
            .unwrap()
            .is_some());
        assert!(load_baseline_snapshot_with_meta(&store, &key_b)
            .await
            .unwrap()
            .is_some());

        // Subsequent incremental event uses BOTH isolated baselines with ZERO full rescans!
        driver.scan_calls.store(0, Ordering::SeqCst);
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 12,
            event_type: 2,
            file_id: "f_inc".into(),
            parent_id: "cid-1".into(),
            file_name: "Episode01.mkv".into(),
            pick_code: "pc_ep1".into(),
            update_time: 1_700_000_012,
            ..Default::default()
        }];
        let rep2 = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert!(
            !rep2.triggered_full_fallback,
            "duplicate-named tasks must not overwrite each other's baselines"
        );
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        assert!(out_a.path().join("Episode01.strm").exists());
        assert!(!out_b.path().join("Episode01.strm").exists());

        // Empty-name task also persists and reuses an isolated baseline cleanly
        let out_empty = tempfile::tempdir().unwrap();
        let unnamed = vec![StrmTaskConfig {
            name: String::new(),
            path: "/Anime".into(),
            output_dir: out_empty.path().to_string_lossy().into_owned(),
            enabled: true,
            ..Default::default()
        }];
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 13,
            event_type: 2,
            file_id: "f_an1".into(),
            parent_id: "cid-99".into(),
            file_name: "Anime01.mkv".into(),
            pick_code: "pc_an1".into(),
            update_time: 1_700_000_013,
            ..Default::default()
        }];
        let rep_empty = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &unnamed)
            .await
            .unwrap();
        assert!(rep_empty.triggered_full_fallback);
        let key_empty = scoped_baseline_task_key_for_task(
            "acct1",
            "",
            "/Anime",
            &out_empty.path().to_string_lossy(),
        );
        assert!(load_baseline_snapshot_with_meta(&store, &key_empty)
            .await
            .unwrap()
            .is_some());
    }
}
