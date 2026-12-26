use std::path::Path;
use std::sync::Arc;

use hexgate_core::{
    build_ext_set, BehaviorEvent, Result, StorageDriver, StrmConfig, StrmTaskConfig, VfsFile,
};
use hexgate_db::Store;
use serde::{Deserialize, Serialize};
use tracing::{info, warn};

use crate::baseline::{
    load_baseline_snapshot, save_baseline_snapshot, BaselineFileEntry, ObservedFile,
};
use crate::generator::{StrmGenerator, StrmRunReport};

const INCREMENTAL_PAGE_LIMIT: usize = 500;
const INCREMENTAL_MAX_PAGES: usize = 10;

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct IncrementalReport {
    pub account_key: String,
    pub polled_events: usize,
    pub new_events: usize,
    pub ignored_events: usize,
    pub triggered_full_fallback: bool,
    pub incremental_applied: usize,
    pub strm_reports: Vec<StrmRunReport>,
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

fn is_media_name(name: &str, strm_exts: &std::collections::HashSet<String>) -> bool {
    Path::new(name)
        .extension()
        .and_then(|e| e.to_str())
        .map(|e| format!(".{}", e.to_ascii_lowercase()))
        .is_some_and(|ext| strm_exts.contains(&ext))
}

/// True incremental 115 `/behavior/detail` syncer matching Go `IncrementalSync`:
/// - Skips polling completely when no enabled STRM tasks exist (0 API calls)
/// - First boot (`cursor == ""`): calls `list_changes(0, 1)` ONLY to seed the cursor (0 full scans!)
/// - Subsequent ticks: paginates up to 10 pages x 500 events until reaching the previous cursor
/// - Applies file create/move/rename/delete events in-memory against each task's persisted
///   `BaselineSnapshot` (`dir_map` + `file_map`) with **zero extra 115 API calls**, falling back
///   to targeted `run_task()` ONLY for a specific task whose directory was moved/deleted/extracted,
///   whose baseline is missing/expired (>7 days), or when >5000 events caused truncation.
#[derive(Clone)]
pub struct IncrementalSyncer {
    store: Store,
    generator: Arc<StrmGenerator>,
}

impl IncrementalSyncer {
    pub fn new(store: Store, generator: Arc<StrmGenerator>) -> Self {
        Self { store, generator }
    }

    pub async fn poll_and_sync(
        &self,
        account_key: &str,
        binding_generation: i64,
        driver: Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        tasks: &[StrmTaskConfig],
    ) -> Result<IncrementalReport> {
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
                            binding_generation,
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
                .upsert_life_event_state(account_key, binding_generation, &seed_cursor, 0, "")
                .await?;
            info!(
                account = account_key,
                cursor = %seed_cursor,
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
                            binding_generation,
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
                .upsert_life_event_state(account_key, binding_generation, &newest_cursor, 0, "")
                .await?;
            return Ok(report);
        }

        // Apply events chronologically (oldest -> newest) so mkdir -> upload -> rename -> delete compose.
        unprocessed_relevant.sort_by_key(|(_, ev)| (ev.update_time, ev.id));

        let strm_exts = build_ext_set(&global_cfg.strm_exts);
        let now_unix = chrono::Utc::now().timestamp();

        for task in enabled_tasks {
            let loaded_snap = load_baseline_snapshot(&self.store, &task.name).await?;
            let can_apply_incrementally = !truncated
                && loaded_snap
                    .as_ref()
                    .is_some_and(|s| s.is_valid_for_incremental(now_unix));

            let mut needs_full_rescan = !can_apply_incrementally;
            if let Some(mut snap) = loaded_snap
                && can_apply_incrementally
            {
                let mut snap_dirty = false;
                let mut task_report = StrmRunReport {
                    task_name: task.name.clone(),
                    ..Default::default()
                };

                for (_, ev) in &unprocessed_relevant {
                    match ev.event_type {
                        // Directory creation
                        17 | 18 => {
                            if let Some(parent_path) = snap.dir_map.get(&ev.parent_id).cloned()
                                && !ev.file_id.is_empty()
                                && !ev.file_name.is_empty()
                            {
                                snap.dir_map.insert(
                                    ev.file_id.clone(),
                                    join_cloud_path(&parent_path, &ev.file_name),
                                );
                                snap_dirty = true;
                            }
                        }
                        // File additions (offline done, upload, share receive, copy)
                        1 | 2 | 14 | 23 => {
                            if let Some(parent_path) = snap.dir_map.get(&ev.parent_id).cloned()
                                && !ev.file_name.is_empty()
                            {
                                let full_path = join_cloud_path(&parent_path, &ev.file_name);
                                let is_media = is_media_name(&ev.file_name, &strm_exts);
                                let mut pick_code = ev.pick_code.clone();
                                if is_media
                                    && pick_code.is_empty()
                                    && task.strm_format.eq_ignore_ascii_case("pickcode")
                                    && let Ok(Some(found)) = driver
                                        .search_file_in_dir(&ev.parent_id, &ev.file_name)
                                        .await
                                {
                                    pick_code = found.pick_code;
                                }
                                if is_media {
                                    let vf = VfsFile {
                                        id: ev.file_id.clone(),
                                        parent_id: ev.parent_id.clone(),
                                        name: ev.file_name.clone(),
                                        path: full_path.clone(),
                                        sha1: ev.sha1.clone(),
                                        pick_code: pick_code.clone(),
                                        is_dir: false,
                                        ..Default::default()
                                    };
                                    match self
                                        .generator
                                        .apply_single_file(
                                            global_cfg,
                                            task,
                                            &vf,
                                            binding_generation,
                                        )
                                        .await
                                    {
                                        Ok(true) => {
                                            task_report.strm_written += 1;
                                            report.incremental_applied += 1;
                                        }
                                        Ok(false) => task_report.strm_unchanged += 1,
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
                                        size: 0,
                                        sha1: ev.sha1.clone(),
                                        pick_code: pick_code.clone(),
                                    };
                                    snap.files.retain(|x| x.path != obs.path);
                                    snap.files.push(obs.clone());
                                    task_report.observed_files.push(obs);
                                }
                                if !ev.file_id.is_empty() {
                                    snap.file_map.insert(
                                        ev.file_id.clone(),
                                        BaselineFileEntry {
                                            path: full_path,
                                            pick_code,
                                            name: ev.file_name.clone(),
                                            size: 0,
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
                                if old.is_media
                                    && self
                                        .generator
                                        .remove_single_file(task, &old.path)
                                        .await
                                        .unwrap_or(false)
                                {
                                    task_report.orphans_deleted += 1;
                                    report.incremental_applied += 1;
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
                                    let is_media = is_media_name(&file_name, &strm_exts);
                                    if is_media {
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
                                        if self
                                            .generator
                                            .apply_single_file(
                                                global_cfg,
                                                task,
                                                &vf,
                                                binding_generation,
                                            )
                                            .await
                                            .unwrap_or(false)
                                        {
                                            task_report.strm_written += 1;
                                            report.incremental_applied += 1;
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
                            } else if let Some(parent_path) = new_parent
                                && !ev.file_name.is_empty()
                            {
                                // File moved into scope from outside this task tree
                                let full_path = join_cloud_path(&parent_path, &ev.file_name);
                                let is_media = is_media_name(&ev.file_name, &strm_exts);
                                let mut pick_code = ev.pick_code.clone();
                                if is_media
                                    && pick_code.is_empty()
                                    && task.strm_format.eq_ignore_ascii_case("pickcode")
                                    && let Ok(Some(found)) = driver
                                        .search_file_in_dir(&ev.parent_id, &ev.file_name)
                                        .await
                                {
                                    pick_code = found.pick_code;
                                }
                                if is_media {
                                    let vf = VfsFile {
                                        id: ev.file_id.clone(),
                                        parent_id: ev.parent_id.clone(),
                                        name: ev.file_name.clone(),
                                        path: full_path.clone(),
                                        sha1: ev.sha1.clone(),
                                        pick_code: pick_code.clone(),
                                        is_dir: false,
                                        ..Default::default()
                                    };
                                    if self
                                        .generator
                                        .apply_single_file(
                                            global_cfg,
                                            task,
                                            &vf,
                                            binding_generation,
                                        )
                                        .await
                                        .unwrap_or(false)
                                    {
                                        task_report.strm_written += 1;
                                        report.incremental_applied += 1;
                                    }
                                    let obs = ObservedFile {
                                        file_id: ev.file_id.clone(),
                                        path: full_path.clone(),
                                        name: ev.file_name.clone(),
                                        size: 0,
                                        sha1: ev.sha1.clone(),
                                        pick_code: pick_code.clone(),
                                    };
                                    snap.files.retain(|x| x.path != obs.path);
                                    snap.files.push(obs.clone());
                                    task_report.observed_files.push(obs);
                                }
                                if !ev.file_id.is_empty() {
                                    snap.file_map.insert(
                                        ev.file_id.clone(),
                                        BaselineFileEntry {
                                            path: full_path,
                                            pick_code,
                                            name: ev.file_name.clone(),
                                            size: 0,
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
                                if old.is_media
                                    && self
                                        .generator
                                        .remove_single_file(task, &old.path)
                                        .await
                                        .unwrap_or(false)
                                {
                                    task_report.orphans_deleted += 1;
                                    report.incremental_applied += 1;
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
                                    let is_media = is_media_name(&ev.file_name, &strm_exts);
                                    if is_media {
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
                                        if self
                                            .generator
                                            .apply_single_file(
                                                global_cfg,
                                                task,
                                                &vf,
                                                binding_generation,
                                            )
                                            .await
                                            .unwrap_or(false)
                                        {
                                            task_report.strm_written += 1;
                                            report.incremental_applied += 1;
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
                                if old.is_media
                                    && self
                                        .generator
                                        .remove_single_file(task, &old.path)
                                        .await
                                        .unwrap_or(false)
                                {
                                    task_report.orphans_deleted += 1;
                                    report.incremental_applied += 1;
                                }
                                snap.files.retain(|x| x.path != old.path);
                            } else if let Some(parent_path) = snap.dir_map.get(&ev.parent_id)
                                && !ev.file_name.is_empty()
                                && is_media_name(&ev.file_name, &strm_exts)
                            {
                                let full_path = join_cloud_path(parent_path, &ev.file_name);
                                if self
                                    .generator
                                    .remove_single_file(task, &full_path)
                                    .await
                                    .unwrap_or(false)
                                {
                                    task_report.orphans_deleted += 1;
                                    report.incremental_applied += 1;
                                }
                                snap.files.retain(|x| x.path != full_path);
                                snap_dirty = true;
                            }
                        }
                        // Extract / Recycle restore into monitored dir -> targeted full rescan
                        7 | 19 | 20 if snap.dir_map.contains_key(&ev.parent_id) => {
                            needs_full_rescan = true;
                            break;
                        }
                        _ => {}
                    }
                }

                if !needs_full_rescan {
                    if snap_dirty {
                        snap.cursor = newest_cursor.clone();
                        if let Err(e) = save_baseline_snapshot(
                            &self.store,
                            driver.account_name(),
                            &task.output_dir,
                            binding_generation,
                            &snap.root_dir_id,
                            &snap,
                        )
                        .await
                        {
                            warn!(task = %task.name, error = %e, "failed to save incremental STRM baseline");
                        }
                    }
                    if task_report.strm_written > 0 || task_report.orphans_deleted > 0 {
                        report.strm_reports.push(task_report);
                    }
                }
            }

            if needs_full_rescan {
                report.triggered_full_fallback = true;
                match self
                    .generator
                    .run_task(driver.clone(), global_cfg, task, binding_generation)
                    .await
                {
                    Ok(r) => report.strm_reports.push(r),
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
                                binding_generation,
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
                binding_generation,
                &newest_cursor,
                report.new_events as i64,
                "",
            )
            .await?;

        info!(
            account = account_key,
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

    use super::*;

    struct MockIncrementalDriver {
        events: Mutex<Vec<BehaviorEvent>>,
        scan_calls: AtomicUsize,
        last_list_changes_limit: AtomicUsize,
        scanned_roots: Mutex<Vec<String>>,
    }

    #[async_trait]
    impl StorageDriver for MockIncrementalDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "mock-115"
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
        async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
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
            scan_calls: AtomicUsize::new(0),
            last_list_changes_limit: AtomicUsize::new(0),
            scanned_roots: Mutex::new(Vec::new()),
        });

        let rep = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &StrmConfig::default(), &tasks)
            .await
            .unwrap();
        assert_eq!(driver.last_list_changes_limit.load(Ordering::SeqCst), 1);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        assert!(!rep.triggered_full_fallback);
        let state = store.get_life_event_state("acct1").await.unwrap().unwrap();
        assert_eq!(state.cursor, "id:9001");
    }

    #[tokio::test]
    async fn applies_file_add_rename_delete_incrementally_with_zero_tree_scans() {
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
                strip_prefix: 1,
                enabled: true,
                ..Default::default()
            },
            StrmTaskConfig {
                name: "tv".into(),
                path: "/TV".into(),
                output_dir: out_tv.path().to_string_lossy().into_owned(),
                strip_prefix: 1,
                enabled: true,
                ..Default::default()
            },
        ];
        let cfg = StrmConfig::default();

        let driver = Arc::new(MockIncrementalDriver {
            events: Mutex::new(vec![]),
            scan_calls: AtomicUsize::new(0),
            last_list_changes_limit: AtomicUsize::new(0),
            scanned_roots: Mutex::new(Vec::new()),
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

        // 2. Upload new movie in /Movies (cid-1) -> writes .strm + caches pickcode with 0 tree scans!
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 102,
            event_type: 2,
            file_id: "f2".into(),
            parent_id: "cid-1".into(),
            file_name: "Arrival (2016).mkv".into(),
            pick_code: "pc_arrival".into(),
            update_time: 1_700_000_002,
            ..Default::default()
        }];
        let r2 = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        assert!(!r2.triggered_full_fallback);
        assert_eq!(r2.incremental_applied, 1);
        assert!(out_movies.path().join("Arrival (2016).strm").exists());
        assert_eq!(
            store
                .get_pickcode_by_path("/Movies/Arrival (2016).mkv", 1)
                .await
                .unwrap()
                .as_deref(),
            Some("pc_arrival")
        );

        // 3. Rename + Delete applied incrementally with 0 tree scans!
        *driver.events.lock().unwrap() = vec![
            BehaviorEvent {
                id: 103,
                event_type: 24,
                file_id: "f2".into(),
                parent_id: "cid-1".into(),
                file_name: "Arrival (2016) 4K.mkv".into(),
                update_time: 1_700_000_003,
                ..Default::default()
            },
        ];
        let _ = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        assert!(!out_movies.path().join("Arrival (2016).strm").exists());
        assert!(out_movies.path().join("Arrival (2016) 4K.strm").exists());

        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 104,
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
            id: 105,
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
        assert_eq!(*driver.scanned_roots.lock().unwrap(), vec!["/Movies".to_owned()]);
    }
}
