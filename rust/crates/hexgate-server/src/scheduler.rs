//! Unified Tokio background scheduler:
//! - Periodic 115 incremental life-event STRM sync (+ automatic Lux / Emby library refresh)
//! - Periodic active subscription source search & delivery sweep
//! - Due pending-deletion recycle bin purge
//! - Stale playback session GC

use std::collections::BTreeSet;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{Duration, Instant};

use hexgate_sources::{ResourceSource, SearchQuery};
use hexgate_strm::StrmRunReport;
use hexgate_subscription::QualityPreference;
use hexgate_upload::DirectoryWatcher;
use tokio::task::JoinHandle;
use tracing::{debug, info, warn};

use crate::routes::emby_segments::poll_emby_sessions_once;
use crate::routes::organizer_sub::execute_subscription_dispatch;
use crate::state::AppState;

/// Trigger best-effort Lux / Emby library notifications whenever STRM files were written or pruned.
pub(crate) async fn notify_media_servers_if_changed(state: &AppState, reports: &[StrmRunReport]) {
    let changed_tasks: BTreeSet<&str> = reports
        .iter()
        .filter(|r| r.strm_written > 0 || r.orphans_deleted > 0)
        .map(|r| r.task_name.as_str())
        .collect();
    if changed_tasks.is_empty() {
        return;
    }
    let (lux_cfg, emby_cfg, changed_dirs) = {
        let cfg = state.config.read();
        let dirs: Vec<String> = cfg
            .strm
            .tasks
            .iter()
            .filter(|t| changed_tasks.contains(t.name.as_str()) && !t.output_dir.trim().is_empty())
            .map(|t| t.output_dir.clone())
            .collect();
        (cfg.lux.clone(), cfg.emby.clone(), dirs)
    };
    if lux_cfg.enabled
        && let Err(e) = state.notifier.notify_lux(&lux_cfg, None).await
    {
        warn!(error = %e, "failed to notify Lux after incremental STRM sync");
    }
    if !emby_cfg.url.is_empty()
        && !emby_cfg.api_key.is_empty()
        && let Err(e) = state.notifier.notify_emby_paths(&emby_cfg, &changed_dirs).await
    {
        warn!(error = %e, "failed to notify Emby after incremental STRM sync");
    }
}

/// Poll registered resource sources for all active subscriptions with missing gaps and dispatch winners.
pub(crate) async fn run_subscription_sweep(state: &AppState) -> usize {
    if !state.config.read().subscription.enabled || state.sources.is_empty() {
        return 0;
    }
    let subs = match state.store.list_subscriptions().await {
        Ok(rows) => rows,
        Err(e) => {
            warn!(error = %e, "subscription sweep failed to list subscriptions");
            return 0;
        }
    };
    let sources: Vec<Arc<dyn ResourceSource>> =
        state.sources.iter().map(|e| e.value().clone()).collect();
    let pref = QualityPreference::default();
    let mut total_delivered = 0usize;

    for sub in subs.into_iter().filter(|s| s.status == "active") {
        let gaps = match state.subscription.compute_gaps(sub.id).await {
            Ok(g) if !g.is_empty() => g,
            _ => continue,
        };
        let Ok(Some(media)) = state.store.get_media_item(sub.media_item_id).await else {
            continue;
        };
        // Collect all distinct seasons that have gaps so an incomplete S01 never starves S02+.
        let distinct_seasons: Vec<Option<i32>> = {
            let seasons: BTreeSet<i32> = gaps
                .iter()
                .filter_map(|g| (g.season_number > 0).then_some(g.season_number as i32))
                .collect();
            if seasons.is_empty() {
                vec![None]
            } else {
                seasons.into_iter().map(Some).collect()
            }
        };

        let mut candidates = Vec::new();
        for season in distinct_seasons {
            let query = SearchQuery {
                keyword: media.title.clone(),
                tmdb_id: (media.tmdb_id > 0).then_some(media.tmdb_id),
                imdb_id: (!media.imdb_id.trim().is_empty()).then_some(media.imdb_id.clone()),
                media_type: media.kind.clone(),
                season,
                episode: None,
            };
            for src in &sources {
                match src.search(&query).await {
                    Ok(mut found) => candidates.append(&mut found),
                    Err(e) => {
                        warn!(source = src.id(), ?season, error = %e, "subscription source search failed");
                    }
                }
            }
        }
        if candidates.is_empty() {
            continue;
        }
        match execute_subscription_dispatch(state, sub.id, media.tmdb_id, &candidates, &pref).await
        {
            Ok(outcome) => {
                total_delivered += outcome.delivered_count;
                if outcome.delivered_count > 0 || outcome.failed_count > 0 {
                    info!(
                        subscription_id = sub.id,
                        delivered = outcome.delivered_count,
                        failed = outcome.failed_count,
                        "subscription sweep dispatched candidates"
                    );
                }
            }
            Err(e) => warn!(subscription_id = sub.id, error = %e, "subscription sweep dispatch failed"),
        }
    }
    total_delivered
}

/// Consume queued `media_pipeline_jobs` in the background (runs configured STRM tasks + notifies media servers).
pub(crate) async fn process_queued_media_pipelines(state: &AppState) -> usize {
    let jobs = match state.store.list_media_pipeline_jobs(50).await {
        Ok(rows) => rows,
        Err(e) => {
            warn!(error = %e, "media pipeline consumer failed to list jobs");
            return 0;
        }
    };
    let queued: Vec<_> = jobs
        .into_iter()
        .filter(|j| j.status == "queued")
        .take(5)
        .collect();
    let mut processed = 0usize;

    for job in queued {
        if let Err(e) = state
            .store
            .update_media_pipeline_job_state(job.id, "processing", "running", "", true)
            .await
        {
            warn!(job_id = job.id, error = %e, "failed to claim media pipeline job");
            continue;
        }

        let mut error_msg: Option<String> = None;
        let mut reports: Vec<StrmRunReport> = Vec::new();
        if job.auto_generate_strm {
            let indexes: Vec<usize> =
                serde_json::from_str(&job.strm_task_indexes_json).unwrap_or_default();
            let organized_paths = state
                .store
                .list_succeeded_organizer_paths_by_pipeline(job.id)
                .await
                .unwrap_or_default();
            let (strm_cfg, tasks) = {
                let cfg = state.config.read();
                (cfg.strm.clone(), cfg.strm.tasks.clone())
            };
            for idx in indexes {
                let Some(task) = tasks.get(idx) else {
                    continue;
                };
                if !task.enabled {
                    continue;
                }
                let driver = (!task.storage_name.trim().is_empty())
                    .then(|| state.drivers.get(task.storage_name.trim()))
                    .flatten()
                    .or_else(|| state.drivers.get(&task.storage_type))
                    .or_else(|| state.pool115.primary_driver().map(|d| d as Arc<_>));
                let Some(driver) = driver else {
                    error_msg = Some(format!("storage driver not available: {}", task.storage_type));
                    break;
                };
                // Prefer targeted per-path STRM generation when organized paths are known
                // instead of rescanning the entire cloud library tree.
                let strm_res = if !organized_paths.is_empty() {
                    state
                        .strm
                        .apply_targeted_paths(driver, &strm_cfg, task, &organized_paths, 1)
                        .await
                } else {
                    state.strm.run_task(driver, &strm_cfg, task, 1).await
                };
                match strm_res {
                    Ok(rep) => reports.push(rep),
                    Err(e) => {
                        error_msg = Some(e.to_string());
                        break;
                    }
                }
            }
        }

        if let Some(err) = error_msg {
            let _ = state
                .store
                .update_media_pipeline_job_state(job.id, "failed", "failed", &err, false)
                .await;
        } else {
            notify_media_servers_if_changed(state, &reports).await;
            let _ = state
                .store
                .update_media_pipeline_job_state(job.id, "completed", "done", "", false)
                .await;
        }
        processed += 1;
    }
    processed
}

/// Spawn `DirectoryWatcher` loops for all enabled upload tasks with `watch == true` and existing `local_dir`.
fn spawn_upload_directory_watchers(state: &AppState) {
    let tasks = state.config.read().upload.tasks.clone();
    for task in tasks
        .into_iter()
        .filter(|t| t.enabled && t.watch && !t.local_dir.trim().is_empty())
    {
        if !Path::new(&task.local_dir).is_dir() {
            warn!(task = %task.name, dir = %task.local_dir, "skipping upload watcher: directory does not exist");
            continue;
        }
        match DirectoryWatcher::watch(&task.local_dir, Duration::from_secs(5)) {
            Ok((watcher, mut rx)) => {
                info!(task = %task.name, dir = %task.local_dir, "started upload directory watcher");
                let st = state.clone();
                let task_name = task.name.clone();
                tokio::spawn(async move {
                    let _keep_alive = watcher;
                    while let Some(first_path) = rx.recv().await {
                        // Coalesce burst of stabilized paths over a 2-second quiet window and
                        // upload ONLY those settled paths instead of re-walking the entire directory.
                        let mut batch: BTreeSet<PathBuf> = BTreeSet::new();
                        batch.insert(first_path);
                        while let Ok(Some(next_path)) =
                            tokio::time::timeout(Duration::from_secs(2), rx.recv()).await
                        {
                            batch.insert(next_path);
                        }
                        let paths: Vec<PathBuf> = batch.into_iter().collect();
                        let driver = (!task.account_name.trim().is_empty())
                            .then(|| st.drivers.get(task.account_name.trim()))
                            .flatten()
                            .or_else(|| st.drivers.default_115())
                            .or_else(|| st.pool115.primary_driver().map(|d| d as Arc<_>));
                        let Some(driver) = driver else {
                            warn!(task = %task_name, "upload watcher triggered but no storage driver active");
                            continue;
                        };
                        if let Err(e) = st
                            .upload
                            .run_task_for_paths(driver, &task, &paths, 0)
                            .await
                        {
                            warn!(task = %task_name, error = %e, "watched upload batch failed");
                        }
                    }
                });
            }
            Err(e) => {
                warn!(task = %task.name, dir = %task.local_dir, error = %e, "failed to start upload directory watcher");
            }
        }
    }
}

pub fn spawn_background_scheduler(state: AppState) -> JoinHandle<()> {
    spawn_upload_directory_watchers(&state);

    tokio::spawn(async move {
        let mut tick_fast = tokio::time::interval(Duration::from_secs(15));
        let mut tick_gc = tokio::time::interval(Duration::from_secs(60));
        let mut tick_incremental = tokio::time::interval(Duration::from_secs(60));
        let mut tick_purge = tokio::time::interval(Duration::from_secs(600));
        let mut last_sub_sweep = Instant::now();
        let mut last_emby_poll = Instant::now();
        let mut last_incremental_poll = Instant::now();
        let mut last_coplay_gc = Instant::now();

        // Skip immediate startup ticks to keep boot fast and minimal-request friendly.
        tick_fast.tick().await;
        tick_gc.tick().await;
        tick_incremental.tick().await;
        tick_purge.tick().await;

        loop {
            tokio::select! {
                _ = tick_fast.tick() => {
                    let processed = process_queued_media_pipelines(&state).await;
                    if processed > 0 {
                        debug!(processed, "background consumer processed media pipeline jobs");
                    }
                    let (emby_enabled, poll_secs) = {
                        let cfg = state.config.read();
                        (
                            cfg.emby_monitor.enabled,
                            cfg.emby_monitor.poll_interval_seconds.max(10),
                        )
                    };
                    if emby_enabled && last_emby_poll.elapsed() >= Duration::from_secs(poll_secs) {
                        last_emby_poll = Instant::now();
                        let active = poll_emby_sessions_once(&state).await;
                        if active > 0 {
                            debug!(active, "Emby /Sessions poll refreshed active sessions");
                        }
                    }
                }
                _ = tick_gc.tick() => {
                    let evicted = state.services.monitor.gc_stale_sessions();
                    if evicted > 0 {
                        debug!(evicted, "gc evicted stale playback sessions");
                    }
                    if last_coplay_gc.elapsed() >= Duration::from_secs(300) {
                        last_coplay_gc = Instant::now();
                        let cleaned = state.pool115.clean_expired_coplay_copies().await;
                        if cleaned > 0 {
                            debug!(cleaned, "gc cleaned expired CoPlay copy files");
                        }
                    }
                    if let Ok(expired_orders) = state.services.payment.expire_unpaid_orders(100).await
                        && expired_orders > 0
                    {
                        debug!(expired_orders, "expired unpaid payment orders and released holds");
                    }
                    if let Ok(refunded_coupons) = state.services.economy.refund_expired_coupons(100).await
                        && refunded_coupons > 0
                    {
                        debug!(refunded_coupons, "refunded expired user red packets");
                    }
                    let (sub_enabled, interval_mins) = {
                        let cfg = state.config.read();
                        (cfg.subscription.enabled, cfg.subscription.check_interval_minutes.max(1))
                    };
                    if sub_enabled
                        && last_sub_sweep.elapsed() >= Duration::from_secs(interval_mins * 60)
                    {
                        last_sub_sweep = Instant::now();
                        let delivered = run_subscription_sweep(&state).await;
                        if delivered > 0 {
                            debug!(delivered, "periodic subscription sweep delivered episodes");
                        }
                    }
                }
                _ = tick_incremental.tick() => {
                    let (life_enabled, poll_secs, strm_cfg, tasks) = {
                        let cfg = state.config.read();
                        (
                            cfg.strm.life_events.enabled,
                            cfg.strm.life_events.effective_poll_interval_secs(),
                            cfg.strm.clone(),
                            cfg.strm.tasks.clone(),
                        )
                    };
                    let has_enabled_task = tasks.iter().any(|t| t.enabled);
                    if life_enabled
                        && has_enabled_task
                        && last_incremental_poll.elapsed() >= Duration::from_secs(poll_secs)
                        && let Some(driver) = state.pool115.primary_driver()
                    {
                        last_incremental_poll = Instant::now();
                        match state
                            .incremental
                            .poll_and_sync("primary", 1, driver, &strm_cfg, &tasks)
                            .await
                        {
                            Ok(rep) => {
                                if rep.new_events > 0 {
                                    debug!(
                                        events = rep.new_events,
                                        ignored = rep.ignored_events,
                                        "incremental 115 sync processed events"
                                    );
                                }
                                notify_media_servers_if_changed(&state, &rep.strm_reports).await;
                            }
                            Err(e) => warn!(error = %e, "incremental 115 sync tick failed"),
                        }
                    }
                }
                _ = tick_purge.tick() => {
                    if let Ok(purged) = state.services.filemanager.purge_due_deletions(100).await
                        && purged > 0 {
                            debug!(purged, "purged due pending deletions");
                        }
                }
            }
        }
    })
}
