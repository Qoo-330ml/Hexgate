//! Unified cooperatively-cancelled Tokio background scheduler & full-lifecycle worker supervisor.
//!
//! Responsibilities:
//! 1. **Unified Cron Scheduler** (`hexgate_core::cron::CronSchedule`, minute-precise & deduped):
//!    - Scheduled STRM tasks (`StrmGenerator::run_task_with_options`, guarded by `TaskRuntimeRegistry`)
//!    - Scheduled Organizer tasks (cloud `OrganizerEngine` & local `LocalOrganizer`)
//!    - Daily `08:00` 115 Cookie auto sign-in (UID-deduped, logged & alerted on error)
//!    - Emby shadow library sync (startup delayed once + every 30m incremental + daily `04:20` full)
//!    - CookieCloud periodic PT cookie sync (optimistically persisted & hot-reloaded)
//!    - PT low-frequency keepalive & check-in (`PtKeepaliveEngine`, strict `manual_only` guardrail)
//!    - Daily 24h SQLite 14-table cleanup (`Store::run_cleanup`) + 115 guest watermark cleanup
//! 2. **P0-16 Closed-Loop `MediaPipelineJob` Consumer + Crash Recovery**:
//!    - Startup recovery (`mark_interrupted_transfers_needs_review` + `list_recoverable_media_pipelines`)
//!    - 4-stage pipeline execution: Organize (`LockedMediaContext` + 3-coord `EpisodePlan` + `CategoryPolicy`)
//!      -> Targeted STRM refresh (`apply_targeted_paths`, NEVER full-drive scan)
//!      -> Emby incremental notification (`notify_emby_grouped` with container path mapping) + Lux
//!      -> Arrival coalesced notification (`ArrivalCoalescer`) + SSE (`strm`/`emby`/`dashboard`) + system logs
//! 3. **115 Multi-Account Incremental Life-Events + Hot-Reloadable Local Watchers**:
//!    - Wave 5 minimal-request `IncrementalSyncer::poll_and_sync_multi_accounts`
//!    - Hot-reloadable `UploadWatcherController` & `EmbyStrmWatcher` driven by `"config"` SSE events
//! 4. **Subscription Engine + Post-Delivery Orchestrator + Standalone Downloader Auto-Organize**:
//!    - Real `OfflinePoller`, `PtDeliveryBackend`, `WashCleanupBackend`, `ShareListFetcher`, `ShareTransferBackend`
//!    - 4-step `PostDeliveryOrchestrator`, due subscription search + schedule obligations, `PinnedShareWatcher`
//!    - Non-subscription completed downloader monitor -> automatic organize / upload pipeline handoff
//! 5. **Domain Service Background Workers**:
//!    - `EmbyMonitorService::poll_sessions_once` (+ risk alerts & stale session GC)
//!    - `GraceWorker` (hourly grace pass + expired coupon refunds)
//!    - `PaymentReconciler` (query-before-expire, lost-callback recovery, failed grant backoff retries)
//!    - `MediaSegmentBackfillWorker` (startup stale recovery + periodic `drain_once`)
//!    - `HexPoolTunnelClient` (config-reactive `wss://` federated reverse tunnel)
//!    - Delayed `pending_deletions` executor respecting `auto_delete_batch_limit_files/gb` guardrails

use std::collections::{BTreeSet, HashMap, HashSet};
use std::future::Future;
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use chrono::{DateTime, Duration as ChronoDuration, Local, Utc};
use hexgate_core::{
    normalize_cloud_path, CronSchedule, DownloaderPathMapping, HexError, HexgateConfig,
    OrganizerTaskConfig, PluginInstanceConfig, PtCookieSyncConfig, Result, StorageDriver,
    StrmConfig, StrmTaskConfig, UploadTaskConfig, DEFAULT_TRANSFER_INBOX_DIR,
};
use hexgate_db::{
    MediaPipelineJobRow, PendingDeletionRow, ResourceCandidateRow, ShareTransferSnapshotRow,
};
use hexgate_organizer::{
    normalized_media_type, LocalOrganizer, LocalOrganizerOptions, LockedMediaContext, MediaHint,
    MediaIdentityMode, MediaOrigin, OrganizeRunOptions, OrganizerEngine,
    MEDIA_ERROR_CONTEXT_INVALID, MEDIA_ERROR_EPISODE_PARSE, MEDIA_ERROR_IDENTITY,
    MEDIA_ERROR_TMDB_CONFLICT, MEDIA_ERROR_TYPE_CONFLICT,
};
use hexgate_p115::{Driver115, GuestCleanupConfig, GuestCleanupService};
use hexgate_services::notification::build_coalesced_arrival_messages;
use hexgate_services::{
    cookiesync, ArrivalCoalescer, ArrivalItem, GraceWorker, HexPoolTunnelClient,
    MediaSegmentBackfillWorker, NotificationMessage, PaymentReconciler, RichNotificationMessage,
};
use hexgate_sources::{
    AddTorrentOptions, DownloaderClient, PtSource, PtSourceConfig, ResourceSource, SearchQuery,
};
use hexgate_strm::{
    resolve_strm_output_path, AccountSyncTarget, EmbyStrmWatcher, EmbyStrmWatcherConfig,
    StrmRunOptions, StrmRunReport,
};
use hexgate_subscription::orchestrator::DEFAULT_STUCK_DELIVERY_MINS;
use hexgate_subscription::{
    extract_115_share_code, sync_schedule_obligations, LandingCheckResult, OfflinePoller,
    OfflineTaskState, OfflineTaskStatus, PinnedShareWatcher, PipelineJobInspection,
    PostDeliveryOrchestrator, PtDeliveryBackend, PtStageUploadOutcome, PtStageUploadRequest,
    PtTorrentFile, PtTorrentStatus, QualityPreference, ShareCacheManager, ShareFileEntry,
    ShareListFetchStatus, ShareListFetcher, ShareTransferBackend, ShareTransferOutcome,
    ShareTransferRequest, WashCleanupBackend, WashDeletionRequest,
};
use hexgate_upload::{TaskKind, UploadRunOptions, UploadWatcherConfig, UploadWatcherController};
use serde_json::json;
use tokio::sync::watch;
use tokio::task::JoinHandle;
use tracing::{debug, info, warn};

use crate::routes::organizer_sub::execute_subscription_dispatch;
use crate::state::AppState;

type BoxFuture<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;

const SCHEDULER_META_USER_KEY: &str = "__scheduler_meta__";
const DEFAULT_SHUTDOWN_DRAIN_TIMEOUT: Duration = Duration::from_secs(10);
const CRON_DAILY_SIGNIN: &str = "0 8 * * *";
const CRON_EMBY_SHADOW_INC: &str = "*/30 * * * *";
const CRON_EMBY_SHADOW_FULL: &str = "20 4 * * *";
const CRON_DAILY_CLEANUP: &str = "30 3 * * *";
const CRON_DAILY_PT_KEEPALIVE: &str = "15 9 * * *";

// =============================================================================
// 1. Cooperative Scheduler Lifecycle Handle
// =============================================================================

/// Handle owning all cooperatively-cancelled background workers, watchers, and coalescers.
///
/// Both [`SchedulerHandle::abort`] (retained for compatibility with `lib.rs`) and [`Drop`]
/// signal cooperative shutdown via watch channels rather than hard-aborting Tokio tasks, so
/// active SQLite write transactions and file operations converge cleanly.
pub struct SchedulerHandle {
    cancel_tx: watch::Sender<bool>,
    tasks: Mutex<Vec<JoinHandle<()>>>,
    upload_watcher: Arc<Mutex<Option<UploadWatcherController>>>,
    emby_watcher: Arc<Mutex<Option<EmbyStrmWatcher>>>,
    arrival_coalescer: ArrivalCoalescer,
}

impl SchedulerHandle {
    /// Signal cooperative cancellation to all background workers without tearing active writes.
    pub fn cancel(&self) {
        let _ = self.cancel_tx.send(true);
    }

    /// Backward-compatible alias called by `lib.rs::run_server_with_shutdown`.
    /// Performs cooperative cancellation (never hard `.abort()` on worker tasks).
    pub fn abort(&self) {
        self.cancel();
    }

    /// Number of top-level background worker tasks managed by this scheduler.
    pub fn task_count(&self) -> usize {
        self.tasks
            .lock()
            .map(|guard| guard.len())
            .unwrap_or_default()
    }

    /// Return `true` when every top-level worker task has exited.
    pub fn is_finished(&self) -> bool {
        self.tasks
            .lock()
            .map(|guard| guard.iter().all(JoinHandle::is_finished))
            .unwrap_or(true)
    }

    /// Cooperatively stop all workers & watchers and await clean convergence within 10 seconds.
    pub async fn shutdown(self) {
        let _ = self
            .shutdown_with_timeout(DEFAULT_SHUTDOWN_DRAIN_TIMEOUT)
            .await;
    }

    /// Cooperatively stop all workers & watchers and await clean convergence up to `timeout`.
    /// Returns `true` if every worker converged before the deadline.
    pub async fn shutdown_with_timeout(self, timeout: Duration) -> bool {
        self.cancel();
        self.arrival_coalescer.flush_now();

        let upload_w = self
            .upload_watcher
            .lock()
            .ok()
            .and_then(|mut g| g.take());
        let emby_w = self
            .emby_watcher
            .lock()
            .ok()
            .and_then(|mut g| g.take());
        let handles: Vec<JoinHandle<()>> = self
            .tasks
            .lock()
            .map(|mut g| std::mem::take(&mut *g))
            .unwrap_or_default();

        let drain = async {
            if let Some(w) = upload_w {
                w.stop().await;
            }
            if let Some(w) = emby_w {
                w.stop().await;
            }
            for handle in handles {
                let _ = handle.await;
            }
        };

        tokio::time::timeout(timeout, drain).await.is_ok()
    }
}

impl Drop for SchedulerHandle {
    fn drop(&mut self) {
        // Pure cooperative cancellation — never call JoinHandle::abort() in Drop.
        let _ = self.cancel_tx.send(true);
    }
}

/// Wait until a watch receiver transitions to `true` (or its sender drops).
async fn wait_cancel(rx: &mut watch::Receiver<bool>) {
    if *rx.borrow() {
        return;
    }
    while rx.changed().await.is_ok() {
        if *rx.borrow() {
            return;
        }
    }
}

/// Sleep for `dur` or return `true` immediately if `cancel_rx` fires.
async fn sleep_or_cancel(dur: Duration, cancel_rx: &mut watch::Receiver<bool>) -> bool {
    if *cancel_rx.borrow() {
        return true;
    }
    tokio::select! {
        biased;
        _ = wait_cancel(cancel_rx) => true,
        _ = tokio::time::sleep(dur) => false,
    }
}

/// Spawn the unified background scheduler with full Go-parity workers and cooperative shutdown.
pub fn spawn_scheduler(state: AppState) -> SchedulerHandle {
    let (local_cancel_tx, mut local_cancel_rx) = watch::channel(false);
    let (combined_cancel_tx, combined_cancel_rx) = watch::channel(false);
    let mut state_shutdown_rx = state.shutdown_rx();

    let arrival_coalescer = build_arrival_coalescer(state.clone());
    let upload_watcher_slot: Arc<Mutex<Option<UploadWatcherController>>> =
        Arc::new(Mutex::new(None));
    let emby_watcher_slot: Arc<Mutex<Option<EmbyStrmWatcher>>> = Arc::new(Mutex::new(None));

    // Start hot-reloadable filesystem watchers immediately so local edits are observed.
    start_upload_watcher(&state, &upload_watcher_slot, &arrival_coalescer);
    start_emby_strm_watcher(&state, &emby_watcher_slot);

    let mut tasks: Vec<JoinHandle<()>> = Vec::new();

    // 0. Shutdown fan-in bridge: combines `state.shutdown_rx()` and `SchedulerHandle::cancel()`.
    {
        let runtime_tasks = state.runtime_tasks.clone();
        let tx = combined_cancel_tx.clone();
        tasks.push(tokio::spawn(async move {
            tokio::select! {
                _ = wait_cancel(&mut state_shutdown_rx) => {}
                _ = wait_cancel(&mut local_cancel_rx) => {}
            }
            let _ = tx.send(true);
            let _ = runtime_tasks.cancel_kind(TaskKind::Strm);
            let _ = runtime_tasks.cancel_kind(TaskKind::Organize);
            let _ = runtime_tasks.cancel_kind(TaskKind::Upload);
        }));
    }

    // 1. Config hot-reload watcher: refreshes UploadWatcherController & EmbyStrmWatcher on `"config"` SSE.
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        let uw = upload_watcher_slot.clone();
        let ew = emby_watcher_slot.clone();
        tasks.push(tokio::spawn(run_config_reload_loop(st, rx, uw, ew)));
    }

    // 2. Unified Cron scheduler (STRM, Organizer, 08:00 115 Sign-in, Emby Shadow, CookieCloud, PT Keepalive, 24h Cleanup).
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        let coalescer = arrival_coalescer.clone();
        tasks.push(tokio::spawn(run_cron_scheduler_loop(st, rx, coalescer)));
    }

    // 3. Startup recovery + MediaPipelineJob P0-16 4-stage consumer loop.
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        let coalescer = arrival_coalescer.clone();
        tasks.push(tokio::spawn(run_media_pipeline_loop(st, rx, coalescer)));
    }

    // 4. 115 Multi-Account Incremental Life-Events loop (Wave 5 minimal-request guarded).
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        tasks.push(tokio::spawn(run_incremental_life_events_loop(st, rx)));
    }

    // 5. Subscription Engine + PostDeliveryOrchestrator + PinnedShareWatcher + Standalone Downloader loop.
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        tasks.push(tokio::spawn(run_subscription_and_delivery_loop(st, rx)));
    }

    // 6. Emby Monitor + MediaSegmentBackfillWorker + CoPlay/Sticky/Coupon/Delayed-Deletion Maintenance loop.
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        tasks.push(tokio::spawn(run_emby_and_maintenance_loop(st, rx)));
    }

    // 7. Economy GraceWorker + PaymentReconciler loop.
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        tasks.push(tokio::spawn(run_economy_and_payment_loop(st, rx)));
    }

    // 8. HexPool federated `wss://` reverse tunnel supervisor (config-reactive).
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        tasks.push(tokio::spawn(run_hexpool_tunnel_supervisor(st, rx)));
    }

    SchedulerHandle {
        cancel_tx: local_cancel_tx,
        tasks: Mutex::new(tasks),
        upload_watcher: upload_watcher_slot,
        emby_watcher: emby_watcher_slot,
        arrival_coalescer,
    }
}

/// Backward-compatible entrypoint re-exported by `hexgate_server::lib`.
pub fn spawn_background_scheduler(state: AppState) -> SchedulerHandle {
    spawn_scheduler(state)
}

// =============================================================================
// 2. Arrival Coalescer & Media Server Notification Helpers
// =============================================================================

fn build_arrival_coalescer(state: AppState) -> ArrivalCoalescer {
    ArrivalCoalescer::new(
        Duration::from_secs(5),
        Duration::from_secs(15),
        move |rich: RichNotificationMessage| {
            let st = state.clone();
            if let Ok(handle) = tokio::runtime::Handle::try_current() {
                handle.spawn(async move {
                    deliver_rich_notification(&st, Some("media_arrival"), &rich).await;
                });
            }
        },
    )
}

async fn deliver_rich_notification(
    state: &AppState,
    event_name: Option<&str>,
    rich: &RichNotificationMessage,
) {
    let (go_cfg, rust_channels_enabled) = {
        let cfg = state.config.read();
        (
            cfg.notification.clone(),
            cfg.notifications.enabled && cfg.notifications.channels.iter().any(|c| c.enabled),
        )
    };
    if go_cfg.enabled
        && let Err(e) = state
            .services
            .notifications
            .send_go_config(&go_cfg, event_name, rich)
            .await
    {
        warn!(error = %e, "failed to send Go rich notification");
    }
    if rust_channels_enabled {
        let msg = NotificationMessage {
            title: rich.title.clone(),
            body: rich.content.clone(),
            throttle_key: None,
            throttle_secs: 0,
        };
        let _ = state.notify_configured_channels(&msg).await;
    }
}

fn effective_strm_output_dir(task: &StrmTaskConfig, global_cfg: &StrmConfig) -> String {
    let task_dir = task.output_dir.trim();
    if !task_dir.is_empty() {
        task_dir.to_owned()
    } else if !global_cfg.output_dir.trim().is_empty() {
        global_cfg.output_dir.trim().to_owned()
    } else {
        "./data/strm".to_owned()
    }
}

/// Collect exact local `.strm` output paths from a `StrmRunReport` and its task config.
fn collect_local_strm_paths_for_report(
    global_cfg: &StrmConfig,
    task: &StrmTaskConfig,
    report: &StrmRunReport,
) -> Vec<String> {
    let output_root = PathBuf::from(effective_strm_output_dir(task, global_cfg));
    let root_path = normalize_cloud_path(&task.path);
    let mut out = Vec::new();
    let mut seen = HashSet::new();
    for obs in &report.observed_files {
        if let Ok(Some((_, local_path))) =
            resolve_strm_output_path(&output_root, &obs.path, &root_path, task.strip_prefix)
        {
            let s = local_path.to_string_lossy().into_owned();
            if seen.insert(s.clone()) {
                out.push(s);
            }
        }
    }
    out
}

/// Trigger best-effort Lux / Emby library notifications whenever STRM files were written or pruned.
pub(crate) async fn notify_media_servers_if_changed(state: &AppState, reports: &[StrmRunReport]) {
    let changed_reports: Vec<&StrmRunReport> = reports
        .iter()
        .filter(|r| r.strm_written > 0 || r.orphans_deleted > 0)
        .collect();
    if changed_reports.is_empty() {
        return;
    }

    let (lux_cfg, emby_cfg, strm_cfg) = {
        let cfg = state.config.read();
        (cfg.lux.clone(), cfg.emby.clone(), cfg.strm.clone())
    };

    let mut created_local_paths = Vec::new();
    let mut fallback_dirs = BTreeSet::new();
    for rep in &changed_reports {
        if let Some(task) = strm_cfg
            .tasks
            .iter()
            .find(|t| t.name == rep.task_name)
        {
            let local_strms = collect_local_strm_paths_for_report(&strm_cfg, task, rep);
            if !local_strms.is_empty() {
                created_local_paths.extend(local_strms);
            } else {
                let out_dir = effective_strm_output_dir(task, &strm_cfg);
                if !out_dir.trim().is_empty() {
                    fallback_dirs.insert(out_dir);
                }
            }
        }
    }
    for dir in fallback_dirs {
        created_local_paths.push(dir);
    }

    if lux_cfg.enabled
        && let Err(e) = state.notifier.notify_lux(&lux_cfg, None).await
    {
        warn!(error = %e, "failed to notify Lux after STRM update");
    }

    let has_emby = (!emby_cfg.url.trim().is_empty() && !emby_cfg.api_key.trim().is_empty())
        || emby_cfg
            .additional_servers
            .iter()
            .any(|s| s.enabled && !s.url.trim().is_empty() && !s.api_key.trim().is_empty());
    if has_emby {
        let notify_res = if !created_local_paths.is_empty() {
            state
                .notifier
                .notify_emby_grouped(&emby_cfg, &created_local_paths, &[])
                .await
        } else {
            state.notifier.notify_emby(&emby_cfg).await
        };
        if let Err(e) = notify_res {
            warn!(error = %e, "failed to notify Emby after STRM update");
        }
    }
}

// =============================================================================
// 3. Cron Deduplication Tracker & Unified Cron Scheduler Loop
// =============================================================================

/// Minute-bucket deduplication tracker preventing duplicate Cron triggers within the same minute.
#[derive(Debug, Default)]
pub(crate) struct CronFireTracker {
    last_fired_minute: HashMap<String, i64>,
}

impl CronFireTracker {
    pub(crate) fn new() -> Self {
        Self::default()
    }

    /// Evaluate `schedule` at `now` (minute granularity) and return `true` at most once per minute bucket.
    pub(crate) fn should_fire<Tz: chrono::TimeZone>(
        &mut self,
        job_key: &str,
        schedule: &CronSchedule,
        now: &DateTime<Tz>,
    ) -> bool {
        if !schedule.matches_minute(now) {
            return false;
        }
        let minute_bucket = now.timestamp().div_euclid(60);
        if self.last_fired_minute.get(job_key) == Some(&minute_bucket) {
            return false;
        }
        self.last_fired_minute
            .insert(job_key.to_owned(), minute_bucket);
        if self.last_fired_minute.len() > 512 {
            let cutoff = minute_bucket - 120;
            self.last_fired_minute.retain(|_, &mut b| b >= cutoff);
        }
        true
    }
}

fn resolve_storage_driver(
    state: &AppState,
    preferred_name: &str,
    storage_type: &str,
) -> Option<Arc<dyn StorageDriver>> {
    let pref = preferred_name.trim();
    if !pref.is_empty() {
        if let Some(d) = state.drivers.get(pref) {
            return Some(d);
        }
        if let Some(d115) = state.pool115.driver_by_name(pref) {
            return Some(d115 as Arc<dyn StorageDriver>);
        }
    }
    let stype = storage_type.trim();
    if !stype.is_empty()
        && let Some(d) = state.drivers.get(stype)
    {
        return Some(d);
    }
    state
        .drivers
        .default_115()
        .or_else(|| state.pool115.primary_driver().map(|d| d as Arc<dyn StorageDriver>))
}

async fn run_cron_scheduler_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
    arrival_coalescer: ArrivalCoalescer,
) {
    let mut tracker = CronFireTracker::new();
    let signin_sched = CronSchedule::parse(CRON_DAILY_SIGNIN).ok();
    let shadow_inc_sched = CronSchedule::parse(CRON_EMBY_SHADOW_INC).ok();
    let shadow_full_sched = CronSchedule::parse(CRON_EMBY_SHADOW_FULL).ok();
    let cleanup_sched = CronSchedule::parse(CRON_DAILY_CLEANUP).ok();
    let pt_keepalive_sched = CronSchedule::parse(CRON_DAILY_PT_KEEPALIVE).ok();

    let mut last_cookiecloud_sync: Option<Instant> = None;
    let mut startup_shadow_done = false;
    let boot_at = Instant::now();

    // Check every 15s so we never miss a 1-minute Cron window while deduping per minute bucket.
    let mut tick = tokio::time::interval(Duration::from_secs(15));
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    tick.tick().await;

    loop {
        tokio::select! {
            biased;
            _ = wait_cancel(&mut cancel_rx) => {
                debug!("unified cron scheduler exited cleanly");
                break;
            }
            _ = tick.tick() => {
                let now_local = Local::now();
                let cfg = state.config_snapshot();

                // 0. Delayed startup Emby shadow sync once (30s after boot)
                if !startup_shadow_done && boot_at.elapsed() >= Duration::from_secs(30) {
                    startup_shadow_done = true;
                    if !cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty() {
                        let st = state.clone();
                        tokio::spawn(async move {
                            run_emby_shadow_sync(&st, false, "startup").await;
                        });
                    }
                }

                // 1. Scheduled STRM tasks (`cfg.strm.tasks`)
                for (idx, task) in cfg.strm.tasks.iter().enumerate() {
                    if !task.enabled || !task.schedule || task.cron_expr.trim().is_empty() {
                        continue;
                    }
                    let Ok(sched) = CronSchedule::parse(&task.cron_expr) else {
                        warn!(task = %task.name, cron = %task.cron_expr, "invalid STRM task cron expression");
                        continue;
                    };
                    let key = format!("strm:{idx}:{}", task.name);
                    if tracker.should_fire(&key, &sched, &now_local) {
                        spawn_scheduled_strm_task(
                            state.clone(),
                            idx,
                            task.clone(),
                            cfg.strm.clone(),
                            cancel_rx.clone(),
                        );
                    }
                }

                // 2. Scheduled Organizer tasks (`cfg.organizer.tasks`, cloud & local)
                for (idx, task) in cfg.organizer.tasks.iter().enumerate() {
                    if !task.enabled || !task.schedule || task.cron_expr.trim().is_empty() {
                        continue;
                    }
                    let Ok(sched) = CronSchedule::parse(&task.cron_expr) else {
                        warn!(task = %task.name, cron = %task.cron_expr, "invalid organizer task cron expression");
                        continue;
                    };
                    let key = format!("organizer:{idx}:{}", task.name);
                    if tracker.should_fire(&key, &sched, &now_local) {
                        spawn_scheduled_organizer_task(
                            state.clone(),
                            idx,
                            task.clone(),
                            cfg.clone(),
                            arrival_coalescer.clone(),
                        );
                    }
                }

                // 3. Daily 08:00 115 Cookie auto sign-in
                if cfg.cookies.sign_in_enabled
                    && let Some(ref sched) = signin_sched
                    && tracker.should_fire("p115:daily_sign_in", sched, &now_local)
                {
                    let st = state.clone();
                    tokio::spawn(async move {
                        run_daily_115_sign_in(&st).await;
                    });
                }

                // 4. Emby shadow library sync (daily 04:20 full, every 30m incremental)
                if !cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty() {
                    if let Some(ref sched) = shadow_full_sched
                        && tracker.should_fire("emby:shadow_full", sched, &now_local)
                    {
                        let st = state.clone();
                        tokio::spawn(async move {
                            run_emby_shadow_sync(&st, true, "daily_0420").await;
                        });
                    } else if let Some(ref sched) = shadow_inc_sched
                        && tracker.should_fire("emby:shadow_inc", sched, &now_local)
                    {
                        let st = state.clone();
                        tokio::spawn(async move {
                            run_emby_shadow_sync(&st, false, "periodic_30m").await;
                        });
                    }
                }

                // 5. CookieCloud periodic PT cookie sync
                if let Some(sync_cfg) = effective_cookiecloud_config(&cfg) {
                    let interval = Duration::from_secs(sync_cfg.effective_cookiecloud_interval_min() * 60);
                    let due = last_cookiecloud_sync
                        .map(|t| t.elapsed() >= interval)
                        .unwrap_or_else(|| boot_at.elapsed() >= Duration::from_secs(60));
                    if due {
                        last_cookiecloud_sync = Some(Instant::now());
                        let st = state.clone();
                        tokio::spawn(async move {
                            run_cookiecloud_sync_once(&st).await;
                        });
                    }
                }

                // 6. PT low-frequency keepalive & check-in (strictly respects `manual_only` guardrail)
                if let Some(ref sched) = pt_keepalive_sched
                    && tracker.should_fire("pt:daily_keepalive", sched, &now_local)
                {
                    let st = state.clone();
                    tokio::spawn(async move {
                        run_pt_keepalive_sweep(&st).await;
                    });
                }

                // 7. 24h SQLite 14-table cleanup + share cache prune + 115 guest watermark cleanup
                if let Some(ref sched) = cleanup_sched
                    && tracker.should_fire("system:daily_cleanup", sched, &now_local)
                {
                    let st = state.clone();
                    tokio::spawn(async move {
                        run_daily_maintenance_cleanup(&st).await;
                    });
                }
            }
        }
    }
}

fn spawn_scheduled_strm_task(
    state: AppState,
    idx: usize,
    task: StrmTaskConfig,
    strm_cfg: StrmConfig,
    mut shutdown_rx: watch::Receiver<bool>,
) {
    let task_id = format!("strm:{idx}");
    let display_name = if task.name.trim().is_empty() {
        format!("STRM #{idx}")
    } else {
        task.name.clone()
    };
    let handle = match state
        .runtime_tasks
        .start(&task_id, TaskKind::Strm, &display_name, Some(idx))
    {
        Ok(h) => h,
        Err(_) => {
            debug!(task_id = %task_id, "skipping scheduled STRM task: already running");
            return;
        }
    };

    tokio::spawn(async move {
        let Some(driver) = resolve_storage_driver(&state, &task.storage_name, &task.storage_type)
        else {
            let msg = format!(
                "定时 STRM 任务「{}」跳过：存储驱动不可用 ({}/{})",
                display_name, task.storage_name, task.storage_type
            );
            handle.fail(&msg);
            state.emit_system_log("warn", "strm", msg, None);
            return;
        };

        let all_output_dirs: Vec<String> = strm_cfg
            .tasks
            .iter()
            .map(|t| effective_strm_output_dir(t, &strm_cfg))
            .collect();

        // Bridge global shutdown into per-task cancellation (cooperatively ended via `done_tx`)
        let (merged_tx, merged_rx) = watch::channel(handle.is_cancelled() || *shutdown_rx.borrow());
        let (done_tx, done_rx) = tokio::sync::oneshot::channel::<()>();
        let mut task_cancel = handle.cancel_token();
        let bridge_handle = tokio::spawn(async move {
            tokio::select! {
                _ = done_rx => {}
                _ = task_cancel.cancelled() => { let _ = merged_tx.send(true); }
                _ = wait_cancel(&mut shutdown_rx) => { let _ = merged_tx.send(true); }
            }
        });

        let opts = StrmRunOptions {
            all_output_dirs,
            cancel: Some(merged_rx),
            account_key: Some(driver.account_name().to_owned()),
            baseline_task_key: None,
        };

        let res = state
            .strm
            .run_task_with_options(driver, &strm_cfg, &task, 0, opts)
            .await;
        let _ = done_tx.send(());
        let _ = bridge_handle.await;

        match res {
            Ok(report) => {
                let summary = format!(
                    "定时 STRM 任务「{}」完成：写入 {}、未变 {}、清理孤儿 {}",
                    display_name,
                    report.strm_written,
                    report.strm_unchanged,
                    report.orphans_deleted
                );
                handle.complete(&summary);
                notify_media_servers_if_changed(&state, std::slice::from_ref(&report)).await;
                state.emit_topic_event(
                    "strm",
                    json!({
                        "task_index": idx,
                        "task_name": display_name,
                        "strm_written": report.strm_written,
                        "orphans_deleted": report.orphans_deleted,
                        "scheduled": true,
                    }),
                );
                state.emit_system_log("info", "strm", summary, None);
            }
            Err(e) => {
                if handle.is_cancelled() {
                    handle.mark_cancelled("定时 STRM 任务已取消");
                } else {
                    let msg = format!("定时 STRM 任务「{}」失败: {}", display_name, e);
                    handle.fail(&msg);
                    state.emit_system_log("error", "strm", msg, None);
                }
            }
        }
    });
}

fn spawn_scheduled_organizer_task(
    state: AppState,
    idx: usize,
    task: OrganizerTaskConfig,
    cfg: HexgateConfig,
    arrival_coalescer: ArrivalCoalescer,
) {
    let task_id = format!("organize:{idx}");
    let display_name = if task.name.trim().is_empty() {
        format!("Organizer #{idx}")
    } else {
        task.name.clone()
    };
    let handle = match state
        .runtime_tasks
        .start(&task_id, TaskKind::Organize, &display_name, Some(idx))
    {
        Ok(h) => h,
        Err(_) => {
            debug!(task_id = %task_id, "skipping scheduled organizer task: already running");
            return;
        }
    };

    tokio::spawn(async move {
        if task.task_type.trim().eq_ignore_ascii_case("local") {
            let local_org = LocalOrganizer::new(
                state.store.clone(),
                state.events.clone(),
                Arc::new(state.tmdb_client()),
                Arc::new(state.douban_client()),
            );
            let opts = LocalOrganizerOptions::default();
            match local_org
                .run_task(idx, &task, &cfg.movie, &cfg.tv, None, &opts)
                .await
            {
                Ok(rep) => {
                    let summary = format!(
                        "定时本地整理「{}」完成：成功 {}、跳过 {}、待人工复核 {}、失败 {}",
                        display_name, rep.succeeded, rep.skipped, rep.needs_review, rep.failed
                    );
                    handle.complete(&summary);
                    if rep.succeeded > 0 {
                        let arrivals: Vec<ArrivalItem> = rep
                            .items
                            .iter()
                            .filter(|i| i.status == "success" || i.status == "succeeded")
                            .map(|i| {
                                let name = i
                                    .target_path
                                    .file_name()
                                    .and_then(|s| s.to_str())
                                    .unwrap_or(&display_name)
                                    .to_owned();
                                ArrivalItem {
                                    key: format!("local:{display_name}:{name}"),
                                    title: name,
                                    media_type: i.media_type.clone(),
                                    ..Default::default()
                                }
                            })
                            .collect();
                        arrival_coalescer.add(&arrivals);
                        state.emit_topic_event(
                            "dashboard",
                            json!({
                                "organizer_task": display_name,
                                "succeeded": rep.succeeded,
                                "local": true,
                            }),
                        );
                    }
                    state.emit_system_log("info", "organizer", summary, None);
                }
                Err(e) => {
                    let msg = format!("定时本地整理「{}」失败: {}", display_name, e);
                    handle.fail(&msg);
                    state.emit_system_log("error", "organizer", msg, None);
                }
            }
            return;
        }

        // Cloud organizer task
        let Some(driver) = resolve_storage_driver(&state, &task.driver_name, "115") else {
            let msg = format!("定时整理任务「{}」跳过：无可用云盘存储驱动", display_name);
            handle.fail(&msg);
            state.emit_system_log("warn", "organizer", msg, None);
            return;
        };
        let engine = OrganizerEngine::new(
            state.store.clone(),
            state.events.clone(),
            cfg.organizer.clone(),
        )
        .with_policies(cfg.movie.clone(), cfg.tv.clone())
        .with_tmdb_client(Arc::new(state.tmdb_client()))
        .with_douban_client(Arc::new(state.douban_client()));

        let run_opts = OrganizeRunOptions {
            task_index: idx as i64,
            task_config: Some(task.clone()),
            movie_policy: Some(cfg.movie.clone()),
            tv_policy: Some(cfg.tv.clone()),
            hint: None,
            plan_key: None,
            overwrite_existing: false,
            enable_move_root: true,
            min_video_size_mb: task.min_video_size_mb,
        };

        match engine
            .organize_with_options(driver, &display_name, &task.source_path, task.dry_run, run_opts)
            .await
        {
            Ok(rep) => {
                let summary = format!(
                    "定时整理任务「{}」完成：成功 {}、跳过 {}、待人工复核 {}、失败 {}",
                    display_name, rep.succeeded, rep.skipped, rep.needs_review, rep.failed
                );
                handle.complete(&summary);

                if !rep.dry_run && rep.succeeded > 0 {
                    let arrivals = build_arrivals_from_organize_report(&rep);
                    arrival_coalescer.add(&arrivals);
                    if task.auto_generate_strm && !rep.strm_paths.is_empty() {
                        let strm_indexes = vec![task.strm_task_index];
                        let (reports, local_strms) = run_targeted_strm_for_paths(
                            &state,
                            &strm_indexes,
                            &rep.strm_paths,
                        )
                        .await;
                        notify_emby_and_lux_targeted(&state, &local_strms, &reports).await;
                    }
                    state.emit_topic_event(
                        "dashboard",
                        json!({
                            "organizer_task": display_name,
                            "succeeded": rep.succeeded,
                            "strm_paths": rep.strm_paths.len(),
                        }),
                    );
                }
                state.emit_system_log("info", "organizer", summary, None);
            }
            Err(e) => {
                let msg = format!("定时整理任务「{}」失败: {}", display_name, e);
                handle.fail(&msg);
                state.emit_system_log("error", "organizer", msg, None);
            }
        }
    });
}

/// Execute daily 08:00 115 automatic points sign-in across enabled Cookie accounts (deduped by UID).
pub(crate) async fn run_daily_115_sign_in(state: &AppState) {
    let cookies_cfg = state.config.read().cookies.clone();
    if !cookies_cfg.sign_in_enabled {
        return;
    }

    let mut seen_uid = HashSet::new();
    let mut targets: Vec<(String, String, Arc<Driver115>)> = Vec::new();

    for acct in cookies_cfg
        .main_cookies
        .iter()
        .chain(cookies_cfg.guest_cookies.iter())
        .filter(|a| a.enabled && !a.cookie.trim().is_empty())
    {
        let qk = acct.quota_key();
        if !seen_uid.insert(qk.clone()) {
            continue;
        }
        let drv = (!acct.name.trim().is_empty())
            .then(|| state.pool115.driver_by_name(acct.name.trim()))
            .flatten()
            .or_else(|| state.pool115.primary_driver());
        if let Some(driver) = drv {
            let label = if acct.name.trim().is_empty() {
                qk.clone()
            } else {
                acct.name.trim().to_owned()
            };
            targets.push((label, qk, driver));
        }
    }

    for (label, qk, driver) in targets {
        match driver.points_sign_in().await {
            Ok(val) => {
                state.emit_system_log(
                    "info",
                    "115",
                    format!("115 账号「{label}」每日自动签到完成"),
                    Some(json!({
                        "action": "p115.daily_sign_in",
                        "account": label,
                        "quota_key": qk,
                        "result": val,
                    })),
                );
            }
            Err(e) => {
                let msg = format!("115 账号「{label}」每日自动签到失败: {e}");
                state.emit_system_log(
                    "error",
                    "115",
                    msg.clone(),
                    Some(json!({
                        "action": "p115.daily_sign_in",
                        "account": label,
                        "quota_key": qk,
                        "error": e.to_string(),
                    })),
                );
                let alert = NotificationMessage {
                    title: format!("115 自动签到异常：{label}"),
                    body: msg,
                    throttle_key: Some(format!("p115_signin_fail:{qk}")),
                    throttle_secs: 3600,
                };
                let _ = state.notify_configured_channels(&alert).await;
            }
        }
    }
}

async fn run_emby_shadow_sync(state: &AppState, full: bool, trigger: &str) {
    match state.services.monitor.sync_emby_shadow_episodes(full).await {
        Ok(sum) => {
            if sum.episodes_upserted > 0 || sum.stale_deleted > 0 || full {
                state.emit_system_log(
                    "info",
                    "emby",
                    format!(
                        "Emby 影子库同步完成（{trigger}，full={}）：剧集 {} 部、更新 {} 集、清理失效 {} 集",
                        sum.full, sum.series_count, sum.episodes_upserted, sum.stale_deleted
                    ),
                    Some(json!(sum)),
                );
                state.emit_topic_event("emby", json!({ "shadow_sync": sum }));
            }
        }
        Err(e) => {
            warn!(trigger, full, error = %e, "Emby shadow library sync failed");
        }
    }
}

fn effective_cookiecloud_config(cfg: &HexgateConfig) -> Option<PtCookieSyncConfig> {
    if let Some(ref sub_sync) = cfg.subscription.pt_cookie_sync
        && sub_sync.cookiecloud_enabled
        && !sub_sync.cookiecloud_url.trim().is_empty()
        && !sub_sync.cookiecloud_uuid.trim().is_empty()
    {
        return Some(sub_sync.clone());
    }
    if cfg.pt_cookie_sync.cookiecloud_enabled
        && !cfg.pt_cookie_sync.cookiecloud_url.trim().is_empty()
        && !cfg.pt_cookie_sync.cookiecloud_uuid.trim().is_empty()
    {
        return Some(cfg.pt_cookie_sync.clone());
    }
    None
}

async fn run_cookiecloud_sync_once(state: &AppState) {
    let (sync_cfg, proxy) = {
        let cfg = state.config.read();
        let Some(sc) = effective_cookiecloud_config(&cfg) else {
            return;
        };
        let p = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());
        (sc, p)
    };

    let payload = match cookiesync::fetch_cookiecloud(
        &sync_cfg.cookiecloud_url,
        &sync_cfg.cookiecloud_uuid,
        &sync_cfg.cookiecloud_password,
        proxy.as_deref(),
    )
    .await
    {
        Ok(p) => p,
        Err(e) => {
            state.emit_system_log(
                "warn",
                "pt",
                format!("CookieCloud 定时拉取失败: {e}"),
                None,
            );
            return;
        }
    };

    let ua = (!sync_cfg.cookiecloud_user_agent.trim().is_empty())
        .then_some(sync_cfg.cookiecloud_user_agent.as_str());

    // Optimistically locked persist with 1 retry on concurrent config edit.
    for attempt in 0..2 {
        let rev = state.config_revision();
        let mut next_cfg = state.config_snapshot();
        let report = cookiesync::sync_cookies_to_pt_instances(
            &mut next_cfg.plugins.instances,
            &payload,
            sync_cfg.cookiecloud_auto_create,
            ua,
            None,
        );
        if report.updated == 0 && report.created == 0 {
            debug!("CookieCloud periodic sync found no PT cookie updates");
            return;
        }
        match state.persist_config(Some(&rev), next_cfg) {
            Ok(_) => {
                state.emit_system_log(
                    "info",
                    "pt",
                    format!(
                        "CookieCloud 同步完成：更新 {} 个 PT 实例、自动创建 {} 个（站点：{}）",
                        report.updated,
                        report.created,
                        report.matched_sites.join(", ")
                    ),
                    Some(json!(report)),
                );
                state.emit_topic_event("subscriptions", json!({ "cookiecloud_sync": report }));
                return;
            }
            Err(e) if attempt == 0 => {
                debug!(error = %e, "CookieCloud persist_config hit revision conflict; retrying once");
            }
            Err(e) => {
                state.emit_system_log(
                    "error",
                    "pt",
                    format!("CookieCloud 同步落盘失败: {e}"),
                    None,
                );
                return;
            }
        }
    }
}

fn build_pt_source_from_instance(
    inst: &PluginInstanceConfig,
    state_dir: &Path,
    global_proxy: Option<&str>,
) -> Option<PtSource> {
    if !inst.enabled || !inst.plugin_type.trim().eq_ignore_ascii_case("pt") {
        return None;
    }
    let extra_str = |key: &str| -> String {
        inst.extra
            .get(key)
            .and_then(|v| v.as_str().map(str::to_owned))
            .unwrap_or_default()
            .trim()
            .to_owned()
    };
    let extra_bool = |key: &str, default: bool| -> bool {
        inst.extra
            .get(key)
            .and_then(|v| v.as_bool())
            .unwrap_or(default)
    };

    let id = if inst.id.trim().is_empty() {
        inst.name.trim()
    } else {
        inst.id.trim()
    };
    if id.is_empty() {
        return None;
    }
    let token = if !inst.token.trim().is_empty() {
        inst.token.clone()
    } else {
        let c = extra_str("cookie");
        if !c.is_empty() {
            c
        } else {
            extra_str("api_key")
        }
    };
    let effective_proxy = {
        let p = extra_str("proxy_url");
        if !p.is_empty() {
            p
        } else {
            let p2 = extra_str("proxy");
            if !p2.is_empty() {
                p2
            } else {
                global_proxy.unwrap_or("").to_owned()
            }
        }
    };
    let cfg = PtSourceConfig {
        id: id.to_owned(),
        site_id: {
            let s = extra_str("site_id");
            if !s.is_empty() { s } else { id.to_owned() }
        },
        driver: extra_str("driver"),
        base_url: inst.base_url.clone(),
        api_url: extra_str("api_url"),
        token,
        passkey: extra_str("passkey"),
        rss_url: extra_str("rss_url"),
        feed_mode: extra_str("feed_mode"),
        auto_confirm_announcement: extra_bool("auto_confirm_announcement", true),
        user_agent: extra_str("user_agent"),
        proxy_url: effective_proxy,
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state_dir.to_path_buf()),
        site_config_yaml: extra_str("site_config_yaml"),
    };
    PtSource::from_config(cfg).ok()
}

async fn run_pt_keepalive_sweep(state: &AppState) {
    let (instances, proxy) = {
        let cfg = state.config.read();
        let p = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());
        (cfg.plugins.instances.clone(), p)
    };
    let state_dir = state.data_dir().join("plugins").join("state");

    for inst in instances
        .iter()
        .filter(|i| i.enabled && i.plugin_type.trim().eq_ignore_ascii_case("pt"))
    {
        let Some(pt_src) = build_pt_source_from_instance(inst, &state_dir, proxy.as_deref()) else {
            continue;
        };
        let keepalive_res = state.pt_keepalive.run_keepalive(&pt_src).await;
        if keepalive_res.skipped {
            debug!(
                site = %keepalive_res.site_id,
                mode = %keepalive_res.mode,
                "PT keepalive skipped by guardrail"
            );
            continue;
        }
        if !keepalive_res.ok {
            state.emit_system_log(
                "warn",
                "pt",
                format!(
                    "PT 站点「{}」保活失败（{}）：{}",
                    keepalive_res.site_id, keepalive_res.status, keepalive_res.message
                ),
                Some(json!(keepalive_res)),
            );
            continue;
        }
        state.emit_system_log(
            "info",
            "pt",
            format!("PT 站点「{}」保活完成：{}", keepalive_res.site_id, keepalive_res.message),
            Some(json!(keepalive_res)),
        );

        // Execute optional attendance check-in only when supported and NOT `manual_only`.
        if keepalive_res.checkin_supported
            && !keepalive_res.mode.eq_ignore_ascii_case("manual_only")
        {
            let checkin_res = state.pt_keepalive.run_checkin(&pt_src).await;
            let level = if checkin_res.ok { "info" } else { "warn" };
            state.emit_system_log(
                level,
                "pt",
                format!(
                    "PT 站点「{}」自动签到（{}）：{}",
                    checkin_res.site_id, checkin_res.status, checkin_res.message
                ),
                Some(json!(checkin_res)),
            );
        }
    }
}

async fn run_daily_maintenance_cleanup(state: &AppState) {
    // 1. 14-table batched SQLite historical cleanup + PRAGMA optimize
    match state.store.run_cleanup().await {
        Ok(report) => {
            state.emit_system_log(
                "info",
                "system",
                format!("每日数据库清理完成：共清理 {} 条历史记录", report.total_deleted),
                Some(json!(report)),
            );
        }
        Err(e) => {
            state.emit_system_log("error", "system", format!("每日数据库清理失败: {e}"), None);
        }
    }

    // 2. Prune expired 7-day share list caches & share skips
    let share_cache = ShareCacheManager::new(state.store.clone());
    if let Ok((lists, skips)) = share_cache.prune_expired().await
        && (lists > 0 || skips > 0)
    {
        debug!(lists, skips, "pruned expired subscription share caches");
    }

    // 3. 115 Guest high/low watermark cleanup
    let cookies_cfg = state.config.read().cookies.clone();
    let any_guest_enabled = cookies_cfg.guest_cleanup_enabled
        || cookies_cfg
            .guest_cookies
            .iter()
            .any(|g| g.enabled && g.guest_cleanup_enabled);
    if any_guest_enabled {
        let mut cleanup_dirs = Vec::new();
        if !cookies_cfg.instant_transfer_dir.trim().is_empty() {
            cleanup_dirs.push(normalize_cloud_path(&cookies_cfg.instant_transfer_dir));
        }
        if !cookies_cfg.coplay_copy_dir.trim().is_empty() {
            let coplay_dir = normalize_cloud_path(&cookies_cfg.coplay_copy_dir);
            if !cleanup_dirs.contains(&coplay_dir) {
                cleanup_dirs.push(coplay_dir);
            }
        }
        let base_cfg = GuestCleanupConfig {
            enabled: cookies_cfg.guest_cleanup_enabled,
            high_watermark_pct: cookies_cfg.guest_cleanup_high_pct.clamp(2, 100),
            low_watermark_pct: cookies_cfg.guest_cleanup_low_pct.clamp(1, 99),
            cleanup_dirs,
            ..GuestCleanupConfig::default()
        };
        let svc = GuestCleanupService::new();
        let rep = svc.cleanup_pool(&state.pool115, &base_cfg).await;
        if rep.accounts_checked > 0 {
            let level = if rep.accounts.iter().any(|a| a.error.is_some()) {
                "warn"
            } else {
                "info"
            };
            state.emit_system_log(
                level,
                "115",
                format!(
                    "115 访客水位清理完成：检查 {} 个账号、触发 {} 个、清理 {} 个文件（{} 字节）",
                    rep.accounts_checked,
                    rep.accounts_triggered,
                    rep.total_deleted_files,
                    rep.total_deleted_bytes
                ),
                Some(json!(rep)),
            );
        }
    }
}

// =============================================================================
// 4. P0-16 Closed-Loop `MediaPipelineJob` Consumer & Startup Recovery
// =============================================================================

/// Recover interrupted `media_pipeline_jobs` on startup:
/// - In-flight `transfer` jobs are escalated to `needs_review` (`TRANSFER_INTERRUPTED`)
/// - Interrupted `organize` / `strm` jobs stuck in `running` are re-queued to `pending`
pub(crate) async fn recover_media_pipelines_on_startup(state: &AppState) -> (u64, usize) {
    let interrupted_transfers = match state.store.mark_interrupted_transfers_needs_review().await {
        Ok(n) => {
            if n > 0 {
                state.emit_system_log(
                    "warn",
                    "organizer",
                    format!("启动恢复：发现 {n} 个重启前中断的转存任务，已置为 needs_review 待人工确认"),
                    None,
                );
            }
            n
        }
        Err(e) => {
            warn!(error = %e, "startup mark_interrupted_transfers_needs_review failed");
            0
        }
    };

    let mut requeued = 0usize;
    match state.store.list_recoverable_media_pipelines().await {
        Ok(jobs) => {
            for job in jobs {
                if job.status.eq_ignore_ascii_case("running") {
                    if job.stage.eq_ignore_ascii_case("organize") && job.snapshot_id > 0 {
                        let _ = state
                            .store
                            .reset_share_transfer_snapshot_for_retry(job.snapshot_id)
                            .await;
                    }
                    if state
                        .store
                        .update_media_pipeline_job_state(
                            job.id,
                            &job.stage,
                            "pending",
                            "服务重启后自动恢复继续执行",
                            false,
                        )
                        .await
                        .is_ok()
                    {
                        requeued += 1;
                    }
                }
            }
            if requeued > 0 {
                state.emit_system_log(
                    "info",
                    "organizer",
                    format!("启动恢复：已重新入队 {requeued} 个中断的媒体流水线任务"),
                    None,
                );
            }
        }
        Err(e) => {
            warn!(error = %e, "startup list_recoverable_media_pipelines failed");
        }
    }
    (interrupted_transfers, requeued)
}

async fn run_media_pipeline_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
    arrival_coalescer: ArrivalCoalescer,
) {
    let _ = recover_media_pipelines_on_startup(&state).await;

    let mut tick = tokio::time::interval(Duration::from_secs(10));
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    tick.tick().await;

    loop {
        tokio::select! {
            biased;
            _ = wait_cancel(&mut cancel_rx) => {
                debug!("media pipeline consumer exited cleanly");
                break;
            }
            _ = tick.tick() => {
                let processed =
                    process_queued_media_pipelines_with_coalescer(&state, Some(&arrival_coalescer))
                        .await;
                if processed > 0 {
                    debug!(processed, "media pipeline consumer processed jobs");
                }
            }
        }
    }
}

fn build_locked_context_from_pipeline_job(job: &MediaPipelineJobRow) -> LockedMediaContext {
    let origin = match job.origin.trim().to_ascii_lowercase().as_str() {
        "subscription" => MediaOrigin::Subscription,
        "media_request" => MediaOrigin::MediaRequest,
        "external_api" | "share_transfer" | "downloader" => MediaOrigin::ExternalApi,
        _ => MediaOrigin::Manual,
    };
    let mt = normalized_media_type(&job.media_type);
    let is_locked = (job.identity_mode.trim().eq_ignore_ascii_case("locked")
        || job.identity_mode.trim().eq_ignore_ascii_case("tmdb"))
        && job.tmdb_id > 0
        && !mt.is_empty();

    LockedMediaContext {
        version: 1,
        mode: if is_locked {
            MediaIdentityMode::Locked
        } else {
            MediaIdentityMode::Infer
        },
        origin,
        correlation_id: job.correlation_id.clone(),
        subscription_id: job.subscription_id,
        media_request_id: job.media_request_id,
        media_type: mt.to_owned(),
        tmdb_id: job.tmdb_id,
        canonical_title: job.canonical_title.clone(),
        original_title: job.original_title.clone(),
        year: (job.media_year > 0).then_some(job.media_year as i32),
        season_number: job.season_number.map(|s| s as i32),
        start_episode_number: job.start_episode_number as i32,
        total_episode_count: job.total_episode_count as i32,
    }
}

fn is_locked_review_error(err_msg: &str) -> bool {
    err_msg.contains(MEDIA_ERROR_CONTEXT_INVALID)
        || err_msg.contains(MEDIA_ERROR_TYPE_CONFLICT)
        || err_msg.contains(MEDIA_ERROR_TMDB_CONFLICT)
        || err_msg.contains(MEDIA_ERROR_EPISODE_PARSE)
        || err_msg.contains(MEDIA_ERROR_IDENTITY)
}

fn build_arrivals_from_organize_report(
    rep: &hexgate_organizer::OrganizeRunReport,
) -> Vec<ArrivalItem> {
    let mut items = Vec::new();
    for it in &rep.items {
        if it.needs_review {
            continue;
        }
        let title = it
            .tmdb
            .as_ref()
            .map(|m| m.title.clone())
            .filter(|s| !s.trim().is_empty())
            .unwrap_or_else(|| {
                if !it.parsed.title.trim().is_empty() {
                    it.parsed.title.clone()
                } else {
                    it.target_name.clone()
                }
            });
        let episode = match (it.parsed.season, it.parsed.episode) {
            (Some(s), Some(e)) => format!("S{s:02}E{e:02}"),
            _ => String::new(),
        };
        let media_type = if it.parsed.episode.is_some() {
            "tv".to_owned()
        } else {
            "movie".to_owned()
        };
        let key = it
            .tmdb
            .as_ref()
            .map(|m| format!("{}:{}", media_type, m.tmdb_id))
            .unwrap_or_else(|| format!("{media_type}:{title}"));
        items.push(ArrivalItem {
            key,
            title,
            media_type,
            episode,
            image: String::new(),
            link: String::new(),
        });
    }
    items
}

/// Run targeted per-path STRM generation ONLY (NEVER triggers full cloud tree rescan!).
async fn run_targeted_strm_for_paths(
    state: &AppState,
    requested_indexes: &[usize],
    organized_paths: &[String],
) -> (Vec<StrmRunReport>, Vec<String>) {
    if organized_paths.is_empty() {
        return (Vec::new(), Vec::new());
    }

    let strm_cfg = state.config.read().strm.clone();
    let mut target_indexes: Vec<usize> = requested_indexes
        .iter()
        .copied()
        .filter(|&i| strm_cfg.tasks.get(i).is_some_and(|t| t.enabled))
        .collect();

    // Auto-match enabled STRM tasks covering organized target paths when indexes are omitted.
    if target_indexes.is_empty() {
        for (idx, t) in strm_cfg.tasks.iter().enumerate() {
            if !t.enabled {
                continue;
            }
            let root = normalize_cloud_path(&t.path);
            let matches_any = organized_paths.iter().any(|p| {
                let norm = normalize_cloud_path(p);
                root == "/" || norm == root || norm.starts_with(&format!("{root}/"))
            });
            if matches_any {
                target_indexes.push(idx);
            }
        }
    }

    target_indexes.sort_unstable();
    target_indexes.dedup();

    let mut reports = Vec::new();
    let mut created_local_strms = Vec::new();
    let mut seen_local = HashSet::new();

    for idx in target_indexes {
        let Some(task) = strm_cfg.tasks.get(idx) else {
            continue;
        };
        let Some(driver) = resolve_storage_driver(state, &task.storage_name, &task.storage_type)
        else {
            warn!(task = %task.name, "targeted STRM skipped: storage driver unavailable");
            continue;
        };
        match state
            .strm
            .apply_targeted_paths(driver, &strm_cfg, task, organized_paths, 0)
            .await
        {
            Ok(rep) => {
                for local in collect_local_strm_paths_for_report(&strm_cfg, task, &rep) {
                    if seen_local.insert(local.clone()) {
                        created_local_strms.push(local);
                    }
                }
                reports.push(rep);
            }
            Err(e) => {
                warn!(task = %task.name, error = %e, "targeted STRM generation failed");
            }
        }
    }

    (reports, created_local_strms)
}

async fn notify_emby_and_lux_targeted(
    state: &AppState,
    created_local_strms: &[String],
    reports: &[StrmRunReport],
) {
    let (lux_cfg, emby_cfg) = {
        let cfg = state.config.read();
        (cfg.lux.clone(), cfg.emby.clone())
    };
    let has_emby = (!emby_cfg.url.trim().is_empty() && !emby_cfg.api_key.trim().is_empty())
        || emby_cfg
            .additional_servers
            .iter()
            .any(|s| s.enabled && !s.url.trim().is_empty() && !s.api_key.trim().is_empty());

    if !created_local_strms.is_empty() {
        if has_emby
            && let Err(e) = state
                .notifier
                .notify_emby_grouped(&emby_cfg, created_local_strms, &[])
                .await
        {
            warn!(error = %e, "failed to notify Emby via notify_emby_grouped");
        }
        if lux_cfg.enabled
            && let Err(e) = state.notifier.notify_lux(&lux_cfg, None).await
        {
            warn!(error = %e, "failed to notify Lux after targeted STRM update");
        }
    } else {
        notify_media_servers_if_changed(state, reports).await;
    }
}

/// Consume `pending` / `queued` `media_pipeline_jobs` through the complete P0-16 4-stage pipeline:
/// 1. Organize (`OrganizerEngine::organize_with_options` or `LocalOrganizer::run_task`)
/// 2. Targeted STRM generation (`StrmGenerator::apply_targeted_paths`, never full-drive scan)
/// 3. Emby incremental notification (`MediaServerNotifier::notify_emby_grouped`) + Lux
/// 4. Coalesced arrival notification + SSE (`strm` / `emby` / `dashboard`) + system logs
pub async fn process_queued_media_pipelines(state: &AppState) -> usize {
    process_queued_media_pipelines_with_coalescer(state, None).await
}

async fn process_queued_media_pipelines_with_coalescer(
    state: &AppState,
    coalescer: Option<&ArrivalCoalescer>,
) -> usize {
    let mut pending_jobs = match state
        .store
        .query_media_pipeline_jobs(Some("pending"), None, 50, 0)
        .await
    {
        Ok((rows, _)) => rows,
        Err(e) => {
            warn!(error = %e, "media pipeline consumer failed to list pending/queued jobs");
            return 0;
        }
    };
    // FIFO by ID ascending
    pending_jobs.sort_by_key(|j| j.id);
    pending_jobs.truncate(5);

    let mut processed = 0usize;
    for job in pending_jobs {
        execute_single_media_pipeline_job(state, &job, coalescer).await;
        processed += 1;
    }
    processed
}

async fn execute_single_media_pipeline_job(
    state: &AppState,
    job: &MediaPipelineJobRow,
    coalescer: Option<&ArrivalCoalescer>,
) {
    let cfg = state.config_snapshot();
    let mut organized_paths: Vec<String> = Vec::new();
    let mut arrival_items: Vec<ArrivalItem> = Vec::new();

    let snapshot = if job.snapshot_id > 0 {
        state
            .store
            .get_share_transfer_snapshot(job.snapshot_id)
            .await
            .ok()
            .flatten()
    } else {
        None
    };

    let resolved_task_idx: i64 = if job.organizer_task_index >= 0
        && cfg
            .organizer
            .tasks
            .get(job.organizer_task_index as usize)
            .is_some()
    {
        job.organizer_task_index
    } else if let Some(ref snap) = snapshot
        && snap.task_index >= 0
        && cfg.organizer.tasks.get(snap.task_index as usize).is_some()
    {
        snap.task_index
    } else {
        job.organizer_task_index
    };
    let task_opt: Option<&OrganizerTaskConfig> = (resolved_task_idx >= 0)
        .then(|| cfg.organizer.tasks.get(resolved_task_idx as usize))
        .flatten();

    // -------------------------------------------------------------------------
    // Stage 1: Real Organize Stage (fixes P0-16!)
    // -------------------------------------------------------------------------
    let need_organize = job.auto_organize && !job.stage.trim().eq_ignore_ascii_case("strm");
    if need_organize && (task_opt.is_some() || snapshot.is_some()) {
        if let Err(e) = state
            .store
            .update_media_pipeline_job_state(job.id, "organize", "running", "", true)
            .await
        {
            warn!(job_id = job.id, error = %e, "failed to claim pipeline job for organize");
            return;
        }

        let locked_ctx = build_locked_context_from_pipeline_job(job);
        let source_dir = snapshot
            .as_ref()
            .map(|s| s.save_path.trim().to_owned())
            .filter(|s| !s.is_empty())
            .or_else(|| {
                task_opt
                    .map(|t| t.source_path.trim().to_owned())
                    .filter(|s| !s.is_empty())
            })
            .unwrap_or_else(|| {
                let st = cfg.organizer.share_transfer.save_path.trim();
                if st.is_empty() {
                    DEFAULT_TRANSFER_INBOX_DIR.to_owned()
                } else {
                    st.to_owned()
                }
            });

        let hint = MediaHint {
            context: locked_ctx,
            snapshot_id: job.snapshot_id,
            pipeline_job_id: job.id,
            plan_key: String::new(),
            overwrite_existing: job.overwrite_existing,
            source_path_override: source_dir.clone(),
        };

        let is_local_task = task_opt.is_some_and(|t| t.task_type.trim().eq_ignore_ascii_case("local"));
        if is_local_task {
            let task = task_opt.expect("checked is_some");
            let local_org = LocalOrganizer::new(
                state.store.clone(),
                state.events.clone(),
                Arc::new(state.tmdb_client()),
                Arc::new(state.douban_client()),
            );
            let opts = LocalOrganizerOptions {
                overwrite_existing: job.overwrite_existing,
                ..LocalOrganizerOptions::default()
            };
            match local_org
                .run_task(
                    resolved_task_idx.max(0) as usize,
                    task,
                    &cfg.movie,
                    &cfg.tv,
                    Some(&hint),
                    &opts,
                )
                .await
            {
                Ok(rep) => {
                    if rep.needs_review > 0 && rep.succeeded == 0 {
                        let msg = format!(
                            "本地整理产生 {} 项待人工复核，已挂起流水线 #{}",
                            rep.needs_review, job.id
                        );
                        let _ = state
                            .store
                            .update_media_pipeline_job_state(
                                job.id,
                                "organize",
                                "needs_review",
                                &msg,
                                false,
                            )
                            .await;
                        state.emit_system_log("warn", "organizer", msg, None);
                        return;
                    }
                    if rep.failed > 0 && rep.succeeded == 0 {
                        let err = rep.errors.join("; ");
                        let _ = state
                            .store
                            .update_media_pipeline_job_state(
                                job.id,
                                "organize",
                                "failed",
                                &err,
                                false,
                            )
                            .await;
                        state.emit_system_log(
                            "error",
                            "organizer",
                            format!("媒体流水线 #{} 本地整理失败: {err}", job.id),
                            None,
                        );
                        return;
                    }
                    organized_paths.extend(rep.strm_paths);
                    for it in rep
                        .items
                        .iter()
                        .filter(|i| i.status == "success" || i.status == "succeeded")
                    {
                        let title = if !job.canonical_title.trim().is_empty() {
                            job.canonical_title.clone()
                        } else {
                            it.target_path
                                .file_name()
                                .and_then(|s| s.to_str())
                                .unwrap_or("media")
                                .to_owned()
                        };
                        arrival_items.push(ArrivalItem {
                            key: format!("{}:{}", job.media_type, job.tmdb_id),
                            title,
                            media_type: it.media_type.clone(),
                            ..Default::default()
                        });
                    }
                }
                Err(e) => {
                    let err_msg = e.to_string();
                    let next_status = if is_locked_review_error(&err_msg) {
                        "needs_review"
                    } else {
                        "failed"
                    };
                    let _ = state
                        .store
                        .update_media_pipeline_job_state(
                            job.id,
                            "organize",
                            next_status,
                            &err_msg,
                            false,
                        )
                        .await;
                    state.emit_system_log(
                        "error",
                        "organizer",
                        format!("媒体流水线 #{} 本地整理异常 ({next_status}): {err_msg}", job.id),
                        None,
                    );
                    return;
                }
            }
        } else {
            let driver_name = task_opt.map(|t| t.driver_name.as_str()).unwrap_or("");
            let Some(driver) = resolve_storage_driver(state, driver_name, "115") else {
                let err = "organizer storage driver not available".to_owned();
                if job.snapshot_id > 0 {
                    let _ = state
                        .store
                        .fail_share_transfer_snapshot(job.snapshot_id)
                        .await;
                }
                let _ = state
                    .store
                    .update_media_pipeline_job_state(job.id, "organize", "failed", &err, false)
                    .await;
                state.emit_system_log(
                    "error",
                    "organizer",
                    format!("媒体流水线 #{} 整理失败: {err}", job.id),
                    None,
                );
                return;
            };

            let task_name = task_opt
                .map(|t| t.name.clone())
                .filter(|s| !s.trim().is_empty())
                .unwrap_or_else(|| format!("pipeline-{}", job.id));
            let task_dry_run = task_opt.is_some_and(|t| t.dry_run);
            let min_mb = task_opt.map(|t| t.min_video_size_mb).unwrap_or(0);

            let engine = OrganizerEngine::new(
                state.store.clone(),
                state.events.clone(),
                cfg.organizer.clone(),
            )
            .with_policies(cfg.movie.clone(), cfg.tv.clone())
            .with_tmdb_client(Arc::new(state.tmdb_client()))
            .with_douban_client(Arc::new(state.douban_client()));

            let run_opts = OrganizeRunOptions {
                task_index: resolved_task_idx,
                task_config: task_opt.cloned(),
                movie_policy: Some(cfg.movie.clone()),
                tv_policy: Some(cfg.tv.clone()),
                hint: Some(hint),
                plan_key: None,
                overwrite_existing: job.overwrite_existing,
                enable_move_root: true,
                min_video_size_mb: min_mb,
            };

            match engine
                .organize_with_options(driver, &task_name, &source_dir, task_dry_run, run_opts)
                .await
            {
                Ok(rep) => {
                    if rep.needs_review > 0 && rep.succeeded == 0 {
                        let msg = format!(
                            "整理阶段产生 {} 项待人工复核，流水线 #{} 暂停等待确认",
                            rep.needs_review, job.id
                        );
                        let _ = state
                            .store
                            .update_media_pipeline_job_state(
                                job.id,
                                "organize",
                                "needs_review",
                                &msg,
                                false,
                            )
                            .await;
                        state.emit_system_log("warn", "organizer", msg, None);
                        state.emit_topic_event(
                            "dashboard",
                            json!({ "pipeline_job_id": job.id, "status": "needs_review" }),
                        );
                        return;
                    }
                    if rep.failed > 0 && rep.succeeded == 0 {
                        let err = rep.errors.join("; ");
                        if job.snapshot_id > 0 {
                            let _ = state
                                .store
                                .fail_share_transfer_snapshot(job.snapshot_id)
                                .await;
                        }
                        let _ = state
                            .store
                            .update_media_pipeline_job_state(
                                job.id,
                                "organize",
                                "failed",
                                &err,
                                false,
                            )
                            .await;
                        state.emit_system_log(
                            "error",
                            "organizer",
                            format!("媒体流水线 #{} 整理失败: {err}", job.id),
                            None,
                        );
                        return;
                    }
                    if job.snapshot_id > 0 {
                        let _ = state
                            .store
                            .complete_share_transfer_snapshot(
                                job.snapshot_id,
                                "",
                                rep.skipped as i64,
                                0,
                            )
                            .await;
                    }
                    organized_paths.extend(rep.strm_paths.clone());
                    arrival_items.extend(build_arrivals_from_organize_report(&rep));
                }
                Err(e) => {
                    let err_msg = e.to_string();
                    let next_status = if is_locked_review_error(&err_msg) {
                        "needs_review"
                    } else {
                        "failed"
                    };
                    if job.snapshot_id > 0 && next_status == "failed" {
                        let _ = state
                            .store
                            .fail_share_transfer_snapshot(job.snapshot_id)
                            .await;
                    }
                    let _ = state
                        .store
                        .update_media_pipeline_job_state(
                            job.id,
                            "organize",
                            next_status,
                            &err_msg,
                            false,
                        )
                        .await;
                    state.emit_system_log(
                        "error",
                        "organizer",
                        format!("媒体流水线 #{} 整理异常 ({next_status}): {err_msg}", job.id),
                        None,
                    );
                    state.emit_topic_event(
                        "dashboard",
                        json!({ "pipeline_job_id": job.id, "status": next_status }),
                    );
                    return;
                }
            }
        }
    } else if let Err(e) = state
        .store
        .update_media_pipeline_job_state(job.id, "strm", "running", "", true)
        .await
    {
        warn!(job_id = job.id, error = %e, "failed to claim pipeline job");
        return;
    }

    // -------------------------------------------------------------------------
    // Stage 2: Targeted STRM Refresh (strictly NO full-drive scan!)
    // -------------------------------------------------------------------------
    let db_organized_paths = state
        .store
        .list_succeeded_organizer_paths_by_pipeline(job.id)
        .await
        .unwrap_or_default();
    let mut seen_paths = HashSet::new();
    let mut merged_paths = Vec::new();
    for p in organized_paths.into_iter().chain(db_organized_paths) {
        let norm = normalize_cloud_path(&p);
        if !norm.is_empty() && norm != "/" && seen_paths.insert(norm.clone()) {
            merged_paths.push(norm);
        }
    }

    let mut strm_reports = Vec::new();
    let mut created_local_strms = Vec::new();
    if job.auto_generate_strm {
        let _ = state
            .store
            .update_media_pipeline_job_state(job.id, "strm", "running", "", false)
            .await;

        let mut indexes: Vec<usize> =
            serde_json::from_str(&job.strm_task_indexes_json).unwrap_or_default();
        if indexes.is_empty()
            && let Some(t) = task_opt
            && t.auto_generate_strm
        {
            indexes.push(t.strm_task_index);
        }

        if !merged_paths.is_empty() {
            let (reps, local_strms) =
                run_targeted_strm_for_paths(state, &indexes, &merged_paths).await;
            strm_reports = reps;
            created_local_strms = local_strms;
        }
    }

    // -------------------------------------------------------------------------
    // Stage 3: Emby Incremental Notification (container path mapping) + Lux
    // -------------------------------------------------------------------------
    notify_emby_and_lux_targeted(state, &created_local_strms, &strm_reports).await;

    // -------------------------------------------------------------------------
    // Stage 4: Coalesced Arrival Notification + SSE + System Logs + Done
    // -------------------------------------------------------------------------
    let total_strm_written: usize = strm_reports.iter().map(|r| r.strm_written).sum();
    if arrival_items.is_empty() && (!merged_paths.is_empty() || total_strm_written > 0) {
        let title = if !job.canonical_title.trim().is_empty() {
            job.canonical_title.clone()
        } else {
            format!("流水线 #{}", job.id)
        };
        arrival_items.push(ArrivalItem {
            key: format!("{}:{}", job.media_type, job.tmdb_id),
            title,
            media_type: job.media_type.clone(),
            ..Default::default()
        });
    }

    if !arrival_items.is_empty() {
        if let Some(c) = coalescer {
            c.add(&arrival_items);
        } else {
            for rich in build_coalesced_arrival_messages(&arrival_items) {
                deliver_rich_notification(state, Some("media_arrival"), &rich).await;
            }
        }
    }

    let _ = state
        .store
        .update_media_pipeline_job_state(job.id, "completed", "done", "", false)
        .await;

    state.emit_topic_event(
        "strm",
        json!({
            "pipeline_job_id": job.id,
            "strm_written": total_strm_written,
            "local_paths": created_local_strms,
        }),
    );
    state.emit_topic_event(
        "emby",
        json!({
            "pipeline_job_id": job.id,
            "notified_paths": created_local_strms.len(),
        }),
    );
    state.emit_topic_event(
        "dashboard",
        json!({
            "pipeline_job_id": job.id,
            "status": "done",
            "title": job.canonical_title,
            "organized_count": merged_paths.len(),
            "strm_written": total_strm_written,
        }),
    );
    state.emit_system_log(
        "info",
        "organizer",
        format!(
            "媒体流水线 #{} ({}) 执行完成：整理 {} 个文件、定向生成 {} 个 STRM",
            job.id,
            job.canonical_title,
            merged_paths.len(),
            total_strm_written
        ),
        Some(json!({
            "pipeline_job_id": job.id,
            "organized_paths": merged_paths,
            "strm_written": total_strm_written,
        })),
    );
}

// =============================================================================
// 5. 115 Multi-Account Incremental Life-Events & Hot-Reloadable Watchers
// =============================================================================

fn collect_multi_account_sync_targets(state: &AppState) -> Vec<AccountSyncTarget> {
    let cookies_cfg = state.config.read().cookies.clone();
    let mut targets = Vec::new();
    let mut seen_keys = HashSet::new();

    for (idx, acct) in cookies_cfg
        .main_cookies
        .iter()
        .filter(|a| a.enabled && !a.cookie.trim().is_empty())
        .enumerate()
    {
        let account_key = acct.quota_key();
        if !seen_keys.insert(account_key.clone()) {
            continue;
        }
        let drv = (!acct.name.trim().is_empty())
            .then(|| state.pool115.driver_by_name(acct.name.trim()))
            .flatten()
            .or_else(|| (idx == 0).then(|| state.pool115.primary_driver()).flatten());
        if let Some(driver) = drv {
            let account_name = if acct.name.trim().is_empty() {
                driver.account_name().to_owned()
            } else {
                acct.name.trim().to_owned()
            };
            targets.push(AccountSyncTarget {
                account_key,
                account_name,
                driver: driver as Arc<dyn StorageDriver>,
                binding_generation: 0,
                is_default: targets.is_empty(),
            });
        }
    }

    if targets.is_empty()
        && let Some(primary) = state.pool115.primary_driver()
    {
        targets.push(AccountSyncTarget {
            account_key: primary.quota_key().to_owned(),
            account_name: primary.account_name().to_owned(),
            driver: primary as Arc<dyn StorageDriver>,
            binding_generation: 0,
            is_default: true,
        });
    }
    targets
}

async fn run_incremental_life_events_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
) {
    let mut last_poll = Instant::now();
    let mut backoff_until: Option<Instant> = None;

    let mut tick = tokio::time::interval(Duration::from_secs(30));
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    tick.tick().await;

    loop {
        tokio::select! {
            biased;
            _ = wait_cancel(&mut cancel_rx) => {
                debug!("115 incremental life-events loop exited cleanly");
                break;
            }
            _ = tick.tick() => {
                if backoff_until.is_some_and(|until| Instant::now() < until) {
                    continue;
                }
                let (life_enabled, poll_secs, err_backoff_secs, strm_cfg, tasks) = {
                    let cfg = state.config.read();
                    (
                        cfg.strm.life_events.enabled,
                        cfg.strm.life_events.effective_poll_interval_secs(),
                        cfg.strm.life_events.effective_error_backoff_secs(),
                        cfg.strm.clone(),
                        cfg.strm.tasks.clone(),
                    )
                };
                // Wave 5 minimal-request principle: 0 calls when disabled or no enabled tasks.
                if !life_enabled || !tasks.iter().any(|t| t.enabled) {
                    continue;
                }
                if last_poll.elapsed() < Duration::from_secs(poll_secs) {
                    continue;
                }
                let targets = collect_multi_account_sync_targets(&state);
                if targets.is_empty() {
                    continue;
                }
                last_poll = Instant::now();

                match state
                    .incremental
                    .poll_and_sync_multi_accounts(&targets, &strm_cfg, &tasks)
                    .await
                {
                    Ok(reports) => {
                        backoff_until = None;
                        let mut all_strm_reports = Vec::new();
                        let mut total_new_events = 0usize;
                        for rep in reports {
                            total_new_events += rep.new_events;
                            all_strm_reports.extend(rep.strm_reports);
                        }
                        if total_new_events > 0 {
                            debug!(total_new_events, "115 multi-account incremental sync processed events");
                            state.emit_topic_event(
                                "strm",
                                json!({ "incremental_events": total_new_events }),
                            );
                        }
                        notify_media_servers_if_changed(&state, &all_strm_reports).await;
                    }
                    Err(e) => {
                        warn!(error = %e, backoff_secs = err_backoff_secs, "115 multi-account incremental sync failed");
                        backoff_until = Some(Instant::now() + Duration::from_secs(err_backoff_secs));
                    }
                }
            }
        }
    }
}

fn start_upload_watcher(
    state: &AppState,
    slot: &Arc<Mutex<Option<UploadWatcherController>>>,
    arrival_coalescer: &ArrivalCoalescer,
) {
    let tasks = state.config.read().upload.tasks.clone();
    let st = state.clone();
    let coalescer = arrival_coalescer.clone();
    match UploadWatcherController::start_with_handler(
        tasks,
        UploadWatcherConfig::default(),
        move |batch| {
            let st = st.clone();
            let coalescer = coalescer.clone();
            async move {
                let task_opt = {
                    let cfg = st.config.read();
                    cfg.upload
                        .tasks
                        .get(batch.task_index)
                        .cloned()
                        .or_else(|| {
                            cfg.upload
                                .tasks
                                .iter()
                                .find(|t| t.name == batch.task_name)
                                .cloned()
                        })
                };
                let Some(task) = task_opt else {
                    return;
                };
                if !task.enabled {
                    return;
                }
                let Some(driver) = resolve_storage_driver(&st, &task.account_name, "115") else {
                    warn!(task = %task.name, "upload watcher triggered but no storage driver active");
                    return;
                };
                match st
                    .upload
                    .run_task_for_paths_with_options(
                        driver,
                        &task,
                        &batch.paths,
                        0,
                        UploadRunOptions::default(),
                    )
                    .await
                {
                    Ok(sum) => {
                        let uploaded = sum.uploaded_rapid + sum.uploaded_oss;
                        if uploaded > 0 {
                            st.emit_system_log(
                                "info",
                                "upload",
                                format!(
                                    "监控上传任务「{}」完成：秒传 {}、直传 {}、跳过 {}",
                                    task.name, sum.uploaded_rapid, sum.uploaded_oss, sum.skipped_existing
                                ),
                                Some(json!(sum)),
                            );
                            st.emit_topic_event(
                                "downloads",
                                json!({ "upload_task": task.name, "uploaded": uploaded }),
                            );
                            if task.generate_strm {
                                let local_root = Path::new(task.local_dir.trim());
                                let remote_root = normalize_cloud_path(&task.remote_dir);
                                let remote_paths: Vec<String> = batch
                                    .paths
                                    .iter()
                                    .filter_map(|p| p.strip_prefix(local_root).ok())
                                    .map(|rel| {
                                        let rel_s = rel.to_string_lossy().replace('\\', "/");
                                        if remote_root == "/" {
                                            format!("/{rel_s}")
                                        } else {
                                            format!("{remote_root}/{rel_s}")
                                        }
                                    })
                                    .collect();
                                if !remote_paths.is_empty() {
                                    let (reps, local_strms) = run_targeted_strm_for_paths(
                                        &st,
                                        &[task.strm_task_index],
                                        &remote_paths,
                                    )
                                    .await;
                                    notify_emby_and_lux_targeted(&st, &local_strms, &reps).await;
                                }
                            }
                            let arrivals: Vec<ArrivalItem> = batch
                                .paths
                                .iter()
                                .filter_map(|p| {
                                    let name = p.file_name()?.to_str()?.trim().to_owned();
                                    (!name.is_empty()).then(|| ArrivalItem {
                                        key: format!("upload:{}:{name}", task.name),
                                        title: name,
                                        media_type: "upload".into(),
                                        ..Default::default()
                                    })
                                })
                                .collect();
                            if !arrivals.is_empty() {
                                coalescer.add(&arrivals);
                            }
                        }
                    }
                    Err(e) => {
                        warn!(task = %task.name, error = %e, "watched upload batch failed");
                    }
                }
            }
        },
    ) {
        Ok(controller) => {
            if let Ok(mut guard) = slot.lock() {
                *guard = Some(controller);
            }
        }
        Err(e) => {
            warn!(error = %e, "failed to start UploadWatcherController");
        }
    }
}

fn collect_strm_watch_dirs(cfg: &HexgateConfig) -> Vec<PathBuf> {
    let mut dirs = BTreeSet::new();
    let mut push_if_dir = |raw: &str| {
        let t = raw.trim();
        if !t.is_empty() {
            let p = PathBuf::from(t);
            if p.is_dir() {
                dirs.insert(p);
            }
        }
    };
    push_if_dir(&cfg.emby.hexgate_strm_path);
    push_if_dir(&cfg.strm.output_dir);
    for t in cfg.strm.tasks.iter().filter(|t| t.enabled) {
        push_if_dir(&t.output_dir);
    }
    dirs.into_iter().collect()
}

fn start_emby_strm_watcher(
    state: &AppState,
    slot: &Arc<Mutex<Option<EmbyStrmWatcher>>>,
) {
    let dirs = {
        let cfg = state.config.read();
        collect_strm_watch_dirs(&cfg)
    };
    let cfg_lock = state.config.clone();
    match EmbyStrmWatcher::start_with_notifier(
        &dirs,
        state.notifier.clone(),
        move || cfg_lock.read().emby.clone(),
        EmbyStrmWatcherConfig::default(),
    ) {
        Ok(watcher) => {
            if let Ok(mut guard) = slot.lock() {
                *guard = Some(watcher);
            }
        }
        Err(e) => {
            warn!(error = %e, "failed to start EmbyStrmWatcher");
        }
    }
}

async fn run_config_reload_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
    upload_watcher: Arc<Mutex<Option<UploadWatcherController>>>,
    emby_watcher: Arc<Mutex<Option<EmbyStrmWatcher>>>,
) {
    let mut rx = state.events.subscribe();
    loop {
        tokio::select! {
            biased;
            _ = wait_cancel(&mut cancel_rx) => {
                debug!("config hot-reload watcher exited cleanly");
                break;
            }
            ev = rx.recv() => {
                match ev {
                    Ok(server_ev) if server_ev.topic.eq_ignore_ascii_case("config") => {
                        let cfg = state.config_snapshot();
                        if let Ok(guard) = upload_watcher.lock()
                            && let Some(ref ctrl) = *guard
                            && let Err(e) = ctrl.reload_tasks(cfg.upload.tasks.clone())
                        {
                            warn!(error = %e, "failed to hot-reload UploadWatcherController tasks");
                        }
                        if let Ok(guard) = emby_watcher.lock()
                            && let Some(ref w) = *guard
                            && let Err(e) = w.update_dirs(&collect_strm_watch_dirs(&cfg))
                        {
                            warn!(error = %e, "failed to hot-reload EmbyStrmWatcher dirs");
                        }
                    }
                    Err(tokio::sync::broadcast::error::RecvError::Closed) => break,
                    _ => {}
                }
            }
        }
    }
}

// =============================================================================
// 6. Subscription Engine, Post-Delivery Orchestrator Adapters & Downloader Monitor
// =============================================================================

/// Map a downloader's container path to a local filesystem path using longest-prefix matching.
pub(crate) fn map_downloader_remote_path(
    downloader_id: &str,
    remote_path: &str,
    mappings: &[DownloaderPathMapping],
) -> String {
    let cleaned = remote_path.trim().replace('\\', "/");
    if cleaned.is_empty() {
        return String::new();
    }
    let dl = downloader_id.trim();
    let mut candidates: Vec<&DownloaderPathMapping> = mappings
        .iter()
        .filter(|m| {
            !m.remote_prefix.trim().is_empty()
                && !m.local_prefix.trim().is_empty()
                && (m.downloader_id.trim().is_empty()
                    || m.downloader_id.trim().eq_ignore_ascii_case(dl))
        })
        .collect();
    candidates.sort_by(|a, b| {
        b.remote_prefix
            .trim()
            .len()
            .cmp(&a.remote_prefix.trim().len())
    });

    for m in candidates {
        let r_pref = m.remote_prefix.trim().replace('\\', "/");
        let r_trim = r_pref.trim_end_matches('/');
        let l_pref = m.local_prefix.trim().replace('\\', "/");
        let l_trim = l_pref.trim_end_matches('/');
        if cleaned == r_trim {
            return l_trim.to_owned();
        }
        if let Some(rest) = cleaned.strip_prefix(&format!("{r_trim}/")) {
            return format!("{l_trim}/{rest}");
        }
    }
    cleaned
}

fn resolve_downloader(state: &AppState, downloader_id: &str) -> Option<Arc<dyn DownloaderClient>> {
    let id = downloader_id.trim();
    if !id.is_empty()
        && let Some(dl) = state.downloaders.get(id)
    {
        return Some(dl.value().clone());
    }
    let def_id = state.config.read().subscription.default_downloader_id.clone();
    if !def_id.trim().is_empty()
        && let Some(dl) = state.downloaders.get(def_id.trim())
    {
        return Some(dl.value().clone());
    }
    state.downloaders.iter().next().map(|e| e.value().clone())
}

/// Real `OfflinePoller` bridging `Pool115` / `StorageDriver` / `Store`.
struct ServerOfflinePoller {
    state: AppState,
}

impl OfflinePoller for ServerOfflinePoller {
    fn check_cloud_offline<'life0, 'life1, 'life2, 'life3, 'async_trait>(
        &'life0 self,
        storage_id: &'life1 str,
        task_id: &'life2 str,
        remote_path: &'life3 str,
    ) -> BoxFuture<'async_trait, Result<OfflineTaskStatus>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        'life3: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let storage_id = storage_id.trim().to_owned();
        let task_id = task_id.trim().to_owned();
        let remote_path = remote_path.trim().to_owned();

        Box::pin(async move {
            let driver115 = (!storage_id.is_empty())
                .then(|| state.pool115.driver_by_name(&storage_id))
                .flatten()
                .or_else(|| state.pool115.primary_driver());

            if let Some(drv) = driver115 {
                for page in 1..=3u64 {
                    let list = drv.offline_list(page).await?;
                    if let Some(found) = list.tasks.iter().find(|t| {
                        (!task_id.is_empty() && t.info_hash.eq_ignore_ascii_case(&task_id))
                            || (!task_id.is_empty() && t.url == task_id)
                    }) {
                        let st = if found.status == 2 || found.percent_done >= 100.0 {
                            OfflineTaskState::Completed
                        } else if found.status < 0 {
                            OfflineTaskState::Failed
                        } else {
                            OfflineTaskState::Running
                        };
                        return Ok(OfflineTaskStatus {
                            state: st,
                            item_name: found.name.clone(),
                            message: if found.status < 0 {
                                format!("115 offline task failed (status={})", found.status)
                            } else {
                                String::new()
                            },
                        });
                    }
                    if page as i64 >= list.page_count.max(1) {
                        break;
                    }
                }
            }

            // Fallback: check if files already landed at `remote_path`
            if !remote_path.is_empty()
                && let Some(drv) = resolve_storage_driver(&state, &storage_id, "115")
                && let Ok(dir) = drv.get_dir_by_path(&remote_path).await
                && let Ok(entries) = drv.list_dir(&dir.id).await
                && !entries.is_empty()
            {
                return Ok(OfflineTaskStatus {
                    state: OfflineTaskState::Completed,
                    item_name: dir.name,
                    message: String::new(),
                });
            }

            Ok(OfflineTaskStatus {
                state: OfflineTaskState::Running,
                item_name: String::new(),
                message: String::new(),
            })
        })
    }

    fn prepare_offline_snapshot<'life0, 'life1, 'life2, 'life3, 'life4, 'async_trait>(
        &'life0 self,
        _storage_id: &'life1 str,
        task_id: &'life2 str,
        item_name: &'life3 str,
        _locked_ctx: &'life4 LockedMediaContext,
    ) -> BoxFuture<'async_trait, Result<i64>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        'life3: 'async_trait,
        'life4: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let task_id = task_id.to_owned();
        let item_name = item_name.trim().to_owned();

        Box::pin(async move {
            let save_path = {
                let cfg = state.config.read();
                let sp = cfg.organizer.share_transfer.save_path.trim();
                if sp.is_empty() {
                    DEFAULT_TRANSFER_INBOX_DIR.to_owned()
                } else {
                    normalize_cloud_path(sp)
                }
            };
            let top_level_json = if item_name.is_empty() {
                "[]".to_owned()
            } else {
                serde_json::to_string(&[item_name]).unwrap_or_else(|_| "[]".to_owned())
            };
            let snap = ShareTransferSnapshotRow {
                share_code: format!("offline:{task_id}"),
                save_path,
                task_index: 0,
                top_level_json,
                files_json: "[]".into(),
                status: "pending".into(),
                ..Default::default()
            };
            state.store.create_share_transfer_snapshot(&snap).await
        })
    }
}

/// Real `PtDeliveryBackend` bridging `state.downloaders`, `state.upload`, `state.drivers`, and `state.store`.
struct ServerPtDeliveryBackend {
    state: AppState,
}

impl PtDeliveryBackend for ServerPtDeliveryBackend {
    fn get_torrent<'life0, 'life1, 'life2, 'async_trait>(
        &'life0 self,
        downloader_id: &'life1 str,
        info_hash: &'life2 str,
        include_files: bool,
    ) -> BoxFuture<'async_trait, Result<Option<PtTorrentStatus>>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let downloader_id = downloader_id.to_owned();
        let info_hash = info_hash.to_owned();

        Box::pin(async move {
            let Some(dl) = resolve_downloader(&state, &downloader_id) else {
                return Ok(None);
            };
            let Some(task) = dl
                .get_task_detail(&info_hash, include_files, false, false)
                .await?
            else {
                return Ok(None);
            };
            let hash = if !task.info_hash.trim().is_empty() {
                task.info_hash.clone()
            } else {
                task.hash.clone()
            };
            let root_name = if !task.root_name.trim().is_empty() {
                task.root_name.clone()
            } else {
                task.name.clone()
            };
            let downloaded_bytes = if task.downloaded_bytes > 0 {
                task.downloaded_bytes
            } else {
                task.downloaded
            };
            let download_speed = if task.download_speed > 0 {
                task.download_speed
            } else {
                task.dlspeed
            };
            let files: Vec<PtTorrentFile> = task
                .files
                .into_iter()
                .map(|f| PtTorrentFile {
                    index: f.index as i64,
                    name: f.name,
                    size: f.size,
                    selected: f.selected,
                    progress: f.progress,
                })
                .collect();
            Ok(Some(PtTorrentStatus {
                info_hash: hash,
                state: task.state,
                progress: task.progress,
                downloaded_bytes,
                download_speed,
                seeding_time_sec: task.seeding_time_sec,
                ratio: task.ratio,
                save_path: task.save_path,
                root_name,
                files,
            }))
        })
    }

    fn add_trial_torrent<'life0, 'life1, 'life2, 'life3, 'async_trait>(
        &'life0 self,
        downloader_id: &'life1 str,
        candidate: &'life2 ResourceCandidateRow,
        selected_files: &'life3 [i64],
    ) -> BoxFuture<'async_trait, Result<String>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        'life3: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let downloader_id = downloader_id.to_owned();
        let download_url = candidate.download_url.clone();
        let fallback_hash = candidate.info_hash.clone();
        let selected: Vec<usize> = selected_files
            .iter()
            .filter_map(|&i| usize::try_from(i).ok())
            .collect();

        Box::pin(async move {
            let dl = resolve_downloader(&state, &downloader_id).ok_or_else(|| {
                HexError::NotFound(format!("downloader not found: {downloader_id}"))
            })?;
            let save_dir = state.config.read().subscription.default_save_dir.clone();
            let opts = AddTorrentOptions {
                save_path: (!save_dir.trim().is_empty()).then_some(save_dir),
                ..Default::default()
            };
            let sub_res = dl.add_url_with_options(&download_url, &opts).await?;
            let hash = if !sub_res.info_hash.trim().is_empty() {
                sub_res.info_hash
            } else {
                fallback_hash
            };
            if !selected.is_empty() && !hash.trim().is_empty() {
                let _ = dl.set_file_selection(&hash, &selected).await;
            }
            Ok(hash)
        })
    }

    fn delete_tasks<'life0, 'life1, 'life2, 'async_trait>(
        &'life0 self,
        downloader_id: &'life1 str,
        hashes: &'life2 [String],
        delete_files: bool,
    ) -> BoxFuture<'async_trait, Result<()>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let downloader_id = downloader_id.to_owned();
        let hashes = hashes.to_vec();

        Box::pin(async move {
            let dl = resolve_downloader(&state, &downloader_id).ok_or_else(|| {
                HexError::NotFound(format!("downloader not found: {downloader_id}"))
            })?;
            dl.delete(&hashes, delete_files).await
        })
    }

    fn check_local_landing_dir<'life0, 'life1, 'life2, 'async_trait>(
        &'life0 self,
        downloader_id: &'life1 str,
        save_path: &'life2 str,
    ) -> BoxFuture<'async_trait, Result<LandingCheckResult>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let downloader_id = downloader_id.to_owned();
        let save_path = save_path.to_owned();

        Box::pin(async move {
            let mappings = state.config.read().subscription.downloader_path_mappings.clone();
            let mapped = map_downloader_remote_path(&downloader_id, &save_path, &mappings);
            let p = Path::new(&mapped);
            if mapped.is_empty() || !p.is_dir() {
                return Ok(LandingCheckResult {
                    readable: false,
                    local_dir: mapped,
                    reason: format!("下载目录不存在或未挂载映射: {save_path}"),
                });
            }
            match std::fs::read_dir(p) {
                Ok(_) => Ok(LandingCheckResult {
                    readable: true,
                    local_dir: mapped,
                    reason: String::new(),
                }),
                Err(e) => Ok(LandingCheckResult {
                    readable: false,
                    local_dir: mapped,
                    reason: format!("下载目录不可读: {e}"),
                }),
            }
        })
    }

    fn stage_and_upload<'life0, 'life1, 'async_trait>(
        &'life0 self,
        req: &'life1 PtStageUploadRequest,
    ) -> BoxFuture<'async_trait, Result<PtStageUploadOutcome>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let req = req.clone();

        Box::pin(async move {
            let (mappings, inbox_dir) = {
                let cfg = state.config.read();
                let sp = cfg.organizer.share_transfer.save_path.trim();
                let inbox = if sp.is_empty() {
                    DEFAULT_TRANSFER_INBOX_DIR.to_owned()
                } else {
                    normalize_cloud_path(sp)
                };
                (cfg.subscription.downloader_path_mappings.clone(), inbox)
            };

            let local_save_root =
                PathBuf::from(map_downloader_remote_path(&req.downloader_id, &req.save_path, &mappings));
            if !local_save_root.is_dir() {
                return Err(HexError::NotFound(format!(
                    "local landing dir not found: {}",
                    local_save_root.display()
                )));
            }

            let stage_base = if !req.stage_dir.trim().is_empty() {
                PathBuf::from(req.stage_dir.trim())
            } else {
                state.data_dir().join("pt_staging")
            };
            let stage_folder_name = format!("pt_attempt_{}", req.attempt_id);
            let stage_root = stage_base.join(&stage_folder_name);
            tokio::fs::create_dir_all(&stage_root).await?;

            let selected_set: HashSet<i64> = req.selected_file_indexes.iter().copied().collect();
            let target_files: Vec<&PtTorrentFile> = if selected_set.is_empty() {
                req.files.iter().filter(|f| f.selected).collect()
            } else {
                req.files
                    .iter()
                    .filter(|f| selected_set.contains(&f.index))
                    .collect()
            };

            let mut staged_paths = Vec::new();
            let mut used_hardlink = false;
            for f in target_files {
                let rel = f.name.trim().trim_start_matches(['/', '\\']);
                if rel.is_empty() || rel.contains("..") {
                    continue;
                }
                let src = local_save_root.join(rel);
                if !src.is_file() {
                    continue;
                }
                let dst = stage_root.join(rel);
                if let Some(parent) = dst.parent() {
                    tokio::fs::create_dir_all(parent).await?;
                }
                if dst.exists() {
                    let _ = tokio::fs::remove_file(&dst).await;
                }
                match std::fs::hard_link(&src, &dst) {
                    Ok(()) => used_hardlink = true,
                    Err(_) => {
                        tokio::fs::copy(&src, &dst).await?;
                    }
                }
                staged_paths.push(dst);
            }

            if staged_paths.is_empty() {
                return Err(HexError::NotFound(format!(
                    "no staged media files found under {}",
                    local_save_root.display()
                )));
            }

            let driver = resolve_storage_driver(&state, &req.storage_id, "115")
                .ok_or_else(|| HexError::NotFound(format!("storage not found: {}", req.storage_id)))?;
            let remote_dir = if inbox_dir == "/" {
                format!("/{stage_folder_name}")
            } else {
                format!("{inbox_dir}/{stage_folder_name}")
            };

            let upload_task = UploadTaskConfig {
                name: format!("pt_stage_{}", req.attempt_id),
                local_dir: stage_root.to_string_lossy().into_owned(),
                remote_dir: remote_dir.clone(),
                account_name: req.storage_id.clone(),
                enabled: true,
                rapid_upload: true,
                ..Default::default()
            };

            let summary = state
                .upload
                .run_task_for_paths(driver, &upload_task, &staged_paths, 0)
                .await?;
            if summary.failed > 0 && summary.uploaded_rapid + summary.uploaded_oss == 0 {
                return Err(HexError::Other(format!(
                    "PT stage upload failed: {}",
                    summary.errors.join("; ")
                )));
            }

            let snap = ShareTransferSnapshotRow {
                share_code: format!("pt_stage:{}", req.attempt_id),
                save_path: inbox_dir.clone(),
                task_index: 0,
                top_level_json: serde_json::to_string(&[stage_folder_name])
                    .unwrap_or_else(|_| "[]".into()),
                files_json: "[]".into(),
                status: "pending".into(),
                ..Default::default()
            };
            let snapshot_id = state.store.create_share_transfer_snapshot(&snap).await?;

            if req.cleanup_staging {
                let _ = tokio::fs::remove_dir_all(&stage_root).await;
            }

            Ok(PtStageUploadOutcome {
                remote_path: remote_dir,
                snapshot_id,
                staged_file_count: staged_paths.len(),
                used_hardlink,
            })
        })
    }
}

/// Real `WashCleanupBackend` bridging `organizer_records` & `pending_deletions`.
pub(crate) struct ServerWashCleanupBackend {
    pub(crate) state: AppState,
}

impl WashCleanupBackend for ServerWashCleanupBackend {
    fn inspect_pipeline_job<'life0, 'async_trait>(
        &'life0 self,
        pipeline_job_id: i64,
    ) -> BoxFuture<'async_trait, Result<PipelineJobInspection>>
    where
        'life0: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        Box::pin(async move {
            let Some(job) = state.store.get_media_pipeline_job(pipeline_job_id).await? else {
                return Ok(PipelineJobInspection {
                    status: "failed".into(),
                    used_organizer: false,
                    organized_files: Vec::new(),
                    error_message: format!("pipeline job #{pipeline_job_id} not found"),
                });
            };
            let records = state
                .store
                .list_succeeded_organizer_records_by_pipeline(pipeline_job_id)
                .await
                .unwrap_or_default();
            let organized_files: Vec<(i64, i64, String)> = records
                .into_iter()
                .filter(|r| !r.current_path.trim().is_empty())
                .map(|r| (r.season, r.episode, r.current_path))
                .collect();
            Ok(PipelineJobInspection {
                status: job.status,
                used_organizer: job.auto_organize,
                organized_files,
                error_message: job.error_message,
            })
        })
    }

    fn enqueue_wash_deletion<'life0, 'life1, 'async_trait>(
        &'life0 self,
        req: &'life1 WashDeletionRequest,
    ) -> BoxFuture<'async_trait, Result<i64>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let req = req.clone();
        Box::pin(async move {
            let delay_hours = state.config.read().emby.effective_delayed_delete_hours() as i64;
            let purge_after = (Utc::now() + ChronoDuration::hours(delay_hours.max(1))).to_rfc3339();

            let storage = if req.storage_id.trim().is_empty() {
                "115".to_owned()
            } else {
                req.storage_id.trim().to_owned()
            };
            let norm_path = normalize_cloud_path(&req.old_remote_path);
            let cached = state
                .store
                .get_remote_file_by_path(&storage, &norm_path)
                .await
                .ok()
                .flatten();
            let (remote_file_id, size_bytes) = cached
                .map(|c| (c.file_id, c.size))
                .unwrap_or_else(|| (String::new(), 0));

            let row = PendingDeletionRow {
                id: 0,
                source: "subscription_wash".into(),
                driver_name: storage,
                remote_file_id,
                remote_path: norm_path,
                local_path: String::new(),
                size_bytes,
                reason: req.reason,
                status: "pending".into(),
                purge_after,
                error_message: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            };
            state.store.enqueue_pending_deletion(&row).await
        })
    }
}

/// Real `ShareListFetcher` for `PinnedShareWatcher`.
struct ServerShareListFetcher {
    state: AppState,
}

impl ShareListFetcher for ServerShareListFetcher {
    fn list_share_files<'life0, 'life1, 'life2, 'life3, 'async_trait>(
        &'life0 self,
        storage_id: &'life1 str,
        share_url: &'life2 str,
        receive_code: &'life3 str,
    ) -> BoxFuture<'async_trait, Result<ShareListFetchStatus>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        'life3: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let storage_id = storage_id.to_owned();
        let share_url = share_url.to_owned();
        let receive_code = receive_code.to_owned();

        Box::pin(async move {
            let Some(share_code) = extract_115_share_code(&share_url) else {
                return Ok(ShareListFetchStatus::TransientError(format!(
                    "unsupported share url: {share_url}"
                )));
            };
            let drv115 = (!storage_id.trim().is_empty())
                .then(|| state.pool115.driver_by_name(storage_id.trim()))
                .flatten()
                .or_else(|| state.pool115.primary_driver());
            let files_res = if let Some(d115) = drv115 {
                d115.list_share_files_recursive(&share_code, &receive_code, 4)
                    .await
            } else if let Some(drv) = resolve_storage_driver(&state, &storage_id, "115") {
                drv.list_share_files(&share_code, &receive_code, "0").await
            } else {
                return Ok(ShareListFetchStatus::TransientError(
                    "no storage driver available for pinned share".into(),
                ));
            };

            match files_res {
                Ok(files) => {
                    let entries = files
                        .into_iter()
                        .map(|f| ShareFileEntry {
                            id: f.id,
                            name: f.name,
                            path: f.path,
                            size: f.size,
                            is_dir: f.is_dir,
                        })
                        .collect();
                    Ok(ShareListFetchStatus::Ok {
                        title: share_code,
                        entries,
                    })
                }
                Err(HexError::NotFound(_)) => Ok(ShareListFetchStatus::Expired),
                Err(HexError::RiskBlocked(_)) => Ok(ShareListFetchStatus::Banned),
                Err(e) => {
                    let lower = e.to_string().to_ascii_lowercase();
                    if lower.contains("expired") || lower.contains("失效") || lower.contains("取消") {
                        Ok(ShareListFetchStatus::Expired)
                    } else if lower.contains("violat") || lower.contains("违规") || lower.contains("封禁")
                    {
                        Ok(ShareListFetchStatus::Banned)
                    } else {
                        Ok(ShareListFetchStatus::TransientError(e.to_string()))
                    }
                }
            }
        })
    }
}

/// Real `ShareTransferBackend` for `PinnedShareWatcher`.
struct ServerShareTransferBackend {
    state: AppState,
}

impl ShareTransferBackend for ServerShareTransferBackend {
    fn transfer_share<'life0, 'life1, 'async_trait>(
        &'life0 self,
        req: &'life1 ShareTransferRequest,
    ) -> BoxFuture<'async_trait, Result<ShareTransferOutcome>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let req = req.clone();
        Box::pin(async move {
            let share_code = extract_115_share_code(&req.share_url).ok_or_else(|| {
                HexError::InvalidInput(format!("invalid 115 share url: {}", req.share_url))
            })?;
            let driver = resolve_storage_driver(&state, &req.storage_id, "115")
                .ok_or_else(|| HexError::NotFound("no storage driver available".into()))?;
            let save_path = {
                let cfg = state.config.read();
                let sp = cfg.organizer.share_transfer.save_path.trim();
                if sp.is_empty() {
                    DEFAULT_TRANSFER_INBOX_DIR.to_owned()
                } else {
                    normalize_cloud_path(sp)
                }
            };
            let target_dir = driver.get_dir_by_path(&save_path).await?;
            let file_ids_opt = (!req.file_ids.is_empty()).then_some(req.file_ids.as_slice());
            driver
                .receive_share_selective(&share_code, &req.receive_code, &target_dir.id, file_ids_opt)
                .await?;

            let snap = ShareTransferSnapshotRow {
                share_code: share_code.clone(),
                receive_code: req.receive_code.clone(),
                save_path: save_path.clone(),
                task_index: 0,
                top_level_json: serde_json::to_string(&req.file_names)
                    .unwrap_or_else(|_| "[]".into()),
                files_json: "[]".into(),
                status: "pending".into(),
                ..Default::default()
            };
            let snapshot_id = state.store.create_share_transfer_snapshot(&snap).await?;

            let sub = state.store.get_subscription(req.subscription_id).await?;
            let org_idx = sub
                .as_ref()
                .and_then(|s| s.organizer_task_index)
                .unwrap_or(0);
            let strm_json = sub
                .as_ref()
                .map(|s| s.strm_task_indexes_json.clone())
                .filter(|s| !s.trim().is_empty())
                .unwrap_or_else(|| "[]".into());

            let job_id = state
                .store
                .create_media_pipeline_job(&MediaPipelineJobRow {
                    id: 0,
                    correlation_id: format!("pinned-{}-{}", req.subscription_id, share_code),
                    identity_mode: if req.tmdb_id > 0 { "locked" } else { "infer" }.into(),
                    origin: "subscription".into(),
                    subscription_id: req.subscription_id,
                    media_request_id: 0,
                    media_type: req.media_type.clone(),
                    tmdb_id: req.tmdb_id,
                    canonical_title: req.canonical_title.clone(),
                    original_title: req.canonical_title.clone(),
                    media_year: 0,
                    season_number: None,
                    start_episode_number: 0,
                    total_episode_count: req.file_ids.len().max(1) as i64,
                    organizer_task_index: org_idx,
                    strm_task_indexes_json: strm_json,
                    auto_organize: true,
                    auto_generate_strm: true,
                    overwrite_existing: false,
                    snapshot_id,
                    stage: "organize".into(),
                    status: "pending".into(),
                    error_code: String::new(),
                    error_message: String::new(),
                    attempts: 0,
                    last_attempt_at: None,
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await?;

            Ok(ShareTransferOutcome {
                remote_path: save_path,
                pipeline_job_id: Some(job_id),
                transferred_files: req.file_ids.len(),
            })
        })
    }
}

/// Poll registered resource sources for due active subscriptions with missing gaps and dispatch winners.
pub(crate) async fn run_subscription_sweep(state: &AppState) -> usize {
    let sub_cfg = state.config.read().subscription.clone();
    if !sub_cfg.enabled || state.sources.is_empty() {
        return 0;
    }

    let due_ids: HashSet<i64> = state
        .store
        .list_due_subscription_ids(100)
        .await
        .unwrap_or_default()
        .into_iter()
        .collect();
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
    let now = Utc::now();
    let mut total_delivered = 0usize;

    for sub in subs.into_iter().filter(|s| s.status == "active") {
        if !due_ids.is_empty() && !due_ids.contains(&sub.id) {
            continue;
        }
        let gaps = match state.subscription.compute_gaps(sub.id).await {
            Ok(g) if !g.is_empty() => g,
            _ => continue,
        };
        let Ok(Some(media)) = state.store.get_media_item(sub.media_item_id).await else {
            continue;
        };

        // Keep schedule obligations / movie release phases up to date.
        if let Ok(wanted) = state.store.list_wanted_items(sub.id).await {
            let seasons = state
                .store
                .list_media_seasons(media.id)
                .await
                .unwrap_or_default();
            let _ = sync_schedule_obligations(
                &state.store,
                &sub,
                &media,
                &seasons,
                &wanted,
                i64::from(sub_cfg.movie_release_grace_days),
                now,
            )
            .await;
        }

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

async fn run_post_delivery_cycle(state: &AppState) {
    let sub_cfg = state.config.read().subscription.clone();
    if !sub_cfg.enabled || !sub_cfg.effective_scheduler_enabled() {
        return;
    }

    let orchestrator = PostDeliveryOrchestrator::new(state.store.clone(), sub_cfg);
    let offline_poller = ServerOfflinePoller {
        state: state.clone(),
    };
    let pt_backend = ServerPtDeliveryBackend {
        state: state.clone(),
    };
    let wash_backend = ServerWashCleanupBackend {
        state: state.clone(),
    };
    let now = Utc::now();

    let mut any_activity = false;

    match orchestrator
        .poll_cloud_offline_attempts(&offline_poller, now)
        .await
    {
        Ok(rep) => {
            if rep.completed > 0 || rep.timed_out_or_failed > 0 {
                any_activity = true;
                state.emit_system_log(
                    "info",
                    "subscription",
                    format!(
                        "离线投递轮询：检查 {}、完成 {}（新建整理流水线 {}）、超时/失败 {}",
                        rep.checked,
                        rep.completed,
                        rep.pipeline_jobs_created.len(),
                        rep.timed_out_or_failed
                    ),
                    Some(json!(rep)),
                );
            }
        }
        Err(e) => warn!(error = %e, "PostDeliveryOrchestrator::poll_cloud_offline_attempts failed"),
    }

    match orchestrator.poll_pt_attempts(&pt_backend, now).await {
        Ok(rep) => {
            if rep.staged_uploaded > 0
                || rep.seed_cleaned > 0
                || rep.trial_started > 0
                || rep.stalled_fallback > 0
            {
                any_activity = true;
                state.emit_system_log(
                    "info",
                    "subscription",
                    format!(
                        "PT 投递闭环：检查 {}、转存上传 {}、试下 {}、卡死换源 {}、做种清理 {}",
                        rep.checked_attempts,
                        rep.staged_uploaded,
                        rep.trial_started,
                        rep.stalled_fallback,
                        rep.seed_cleaned
                    ),
                    Some(json!(rep)),
                );
            }
        }
        Err(e) => warn!(error = %e, "PostDeliveryOrchestrator::poll_pt_attempts failed"),
    }

    match orchestrator.poll_organizing_wanted(&wash_backend, now).await {
        Ok(rep) => {
            if rep.fulfilled > 0 || rep.wash_deletions_enqueued > 0 || rep.wash_reverted > 0 {
                any_activity = true;
                state.emit_system_log(
                    "info",
                    "subscription",
                    format!(
                        "整理回执巡检：达标 {}、洗版回收入队 {}、洗版无损回退 {}",
                        rep.fulfilled, rep.wash_deletions_enqueued, rep.wash_reverted
                    ),
                    Some(json!(rep)),
                );
            }
        }
        Err(e) => warn!(error = %e, "PostDeliveryOrchestrator::poll_organizing_wanted failed"),
    }

    match orchestrator
        .recover_stuck_deliveries(DEFAULT_STUCK_DELIVERY_MINS, now)
        .await
    {
        Ok(rep) => {
            if rep.expired_claims_released > 0
                || rep.stuck_attempts_recovered > 0
                || rep.orphaned_grabbed_recovered > 0
            {
                any_activity = true;
                state.emit_system_log(
                    "warn",
                    "subscription",
                    format!(
                        "卡死投递恢复：释放过期占坑 {}、回收卡死尝试 {}、重置孤儿单元 {}",
                        rep.expired_claims_released,
                        rep.stuck_attempts_recovered,
                        rep.orphaned_grabbed_recovered
                    ),
                    Some(json!(rep)),
                );
            }
        }
        Err(e) => warn!(error = %e, "PostDeliveryOrchestrator::recover_stuck_deliveries failed"),
    }

    if any_activity {
        state.emit_topic_event("subscriptions", json!({ "post_delivery_tick": true }));
    }
}

async fn run_pinned_share_watch_sweep(state: &AppState) {
    let sub_cfg = state.config.read().subscription.clone();
    if !sub_cfg.enabled || !sub_cfg.effective_scheduler_enabled() {
        return;
    }
    let Ok(subs) = state.store.list_subscriptions().await else {
        return;
    };
    let watcher = PinnedShareWatcher::new(state.store.clone());
    let fetcher = ServerShareListFetcher {
        state: state.clone(),
    };
    let transfer = ServerShareTransferBackend {
        state: state.clone(),
    };
    let now = Utc::now();

    for sub in subs.into_iter().filter(|s| s.status == "active") {
        match watcher
            .watch_subscription_pinned_shares(sub.id, &fetcher, &transfer, false, now)
            .await
        {
            Ok(rep) if rep.transferred_units > 0 || rep.expired_shares > 0 => {
                state.emit_system_log(
                    "info",
                    "subscription",
                    format!(
                        "订阅 #{} 固定分享追踪：转存 {} 单元、失效 {} 条",
                        sub.id, rep.transferred_units, rep.expired_shares
                    ),
                    Some(json!(rep)),
                );
                state.emit_topic_event("subscriptions", json!({ "pinned_share_watch": rep }));
            }
            Ok(_) => {}
            Err(e) => {
                warn!(subscription_id = sub.id, error = %e, "pinned share watch failed");
            }
        }
    }
}

/// Monitor standalone (non-subscription) completed downloader tasks and hand them off to
/// matching local organizer tasks or cloud upload + `MediaPipelineJob` automatically.
async fn poll_standalone_completed_downloads(state: &AppState) -> usize {
    let cfg = state.config_snapshot();
    if !cfg.subscription.auto_organize || state.downloaders.is_empty() {
        return 0;
    }

    // Collect all info_hashes owned by active/recent subscription PT attempts so we never steal them.
    let sub_owned_hashes: HashSet<String> = state
        .store
        .list_attempts_by_statuses(
            Some("pt_upload"),
            &[
                "submitting",
                "active",
                "trial",
                "replacement_pending",
                "uploading",
                "cleanup_pending",
                "imported",
            ],
        )
        .await
        .unwrap_or_default()
        .into_iter()
        .map(|a| a.info_hash.trim().to_ascii_lowercase())
        .filter(|h| !h.is_empty())
        .collect();

    let downloaders: Vec<(String, Arc<dyn DownloaderClient>)> = state
        .downloaders
        .iter()
        .map(|e| (e.key().clone(), e.value().clone()))
        .collect();
    let mappings = &cfg.subscription.downloader_path_mappings;
    let mut handed_off = 0usize;

    for (dl_id, dl) in downloaders {
        let Ok(tasks) = dl.list_tasks().await else {
            continue;
        };
        for task in tasks {
            let completed = task.progress >= 0.9999
                || task.state.eq_ignore_ascii_case("seeding")
                || task.state.eq_ignore_ascii_case("completed");
            if !completed {
                continue;
            }
            let raw_hash = if !task.info_hash.trim().is_empty() {
                task.info_hash.trim()
            } else {
                task.hash.trim()
            };
            let hash_lower = raw_hash.to_ascii_lowercase();
            if hash_lower.is_empty() || sub_owned_hashes.contains(&hash_lower) {
                continue;
            }
            let pref_key = format!("standalone_dl_handled:{dl_id}:{hash_lower}");
            if state
                .store
                .get_user_preference(SCHEDULER_META_USER_KEY, &pref_key)
                .await
                .ok()
                .flatten()
                .is_some()
            {
                continue;
            }

            let mapped_local = map_downloader_remote_path(&dl_id, &task.save_path, mappings);
            if mapped_local.is_empty() || !Path::new(&mapped_local).is_dir() {
                continue;
            }

            // Prefer a matching local organizer task whose source_path covers `mapped_local`.
            let matching_local_idx = cfg.organizer.tasks.iter().enumerate().find_map(|(i, t)| {
                if !t.enabled || !t.task_type.trim().eq_ignore_ascii_case("local") {
                    return None;
                }
                let sp = t.source_path.trim().trim_end_matches('/');
                (!sp.is_empty() && (mapped_local == sp || mapped_local.starts_with(&format!("{sp}/"))))
                    .then_some(i)
            });

            if let Some(org_idx) = matching_local_idx {
                let job = MediaPipelineJobRow {
                    id: 0,
                    correlation_id: format!("dl-{dl_id}-{hash_lower}"),
                    identity_mode: "infer".into(),
                    origin: "downloader".into(),
                    subscription_id: 0,
                    media_request_id: 0,
                    media_type: String::new(),
                    tmdb_id: 0,
                    canonical_title: task.name.clone(),
                    original_title: task.name.clone(),
                    media_year: 0,
                    season_number: None,
                    start_episode_number: 0,
                    total_episode_count: 1,
                    organizer_task_index: org_idx as i64,
                    strm_task_indexes_json: "[]".into(),
                    auto_organize: true,
                    auto_generate_strm: cfg.subscription.auto_strm,
                    overwrite_existing: false,
                    snapshot_id: 0,
                    stage: "organize".into(),
                    status: "pending".into(),
                    error_code: String::new(),
                    error_message: String::new(),
                    attempts: 0,
                    last_attempt_at: None,
                    created_at: String::new(),
                    updated_at: String::new(),
                };
                if let Ok(job_id) = state.store.create_media_pipeline_job(&job).await {
                    let _ = state
                        .store
                        .put_user_preference(
                            SCHEDULER_META_USER_KEY,
                            &pref_key,
                            &json!({ "pipeline_job_id": job_id, "name": task.name }).to_string(),
                        )
                        .await;
                    state.emit_system_log(
                        "info",
                        "download",
                        format!(
                            "独立下载任务「{}」完成，已自动投递整理流水线 #{}",
                            task.name, job_id
                        ),
                        None,
                    );
                    handed_off += 1;
                }
            }
        }
    }
    handed_off
}

async fn run_subscription_and_delivery_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
) {
    let mut last_sub_sweep = Instant::now();
    let mut last_share_watch = Instant::now();
    let mut tick = tokio::time::interval(Duration::from_secs(60));
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    tick.tick().await;

    loop {
        tokio::select! {
            biased;
            _ = wait_cancel(&mut cancel_rx) => {
                debug!("subscription & post-delivery loop exited cleanly");
                break;
            }
            _ = tick.tick() => {
                // 1. Post-delivery 4-step closed loop
                run_post_delivery_cycle(&state).await;

                // 2. Standalone completed download auto-organize monitor
                let standalone = poll_standalone_completed_downloads(&state).await;
                if standalone > 0 {
                    debug!(standalone, "handed off completed standalone downloads to pipeline");
                }

                let (sub_enabled, sched_enabled, sweep_mins, share_watch_mins) = {
                    let cfg = state.config.read();
                    (
                        cfg.subscription.enabled,
                        cfg.subscription.effective_scheduler_enabled(),
                        cfg.subscription.check_interval_minutes.max(1),
                        if cfg.subscription.share_watch_interval_minutes > 0 {
                            cfg.subscription.share_watch_interval_minutes
                        } else {
                            30
                        },
                    )
                };

                if !sub_enabled || !sched_enabled {
                    continue;
                }

                // 3. Pinned share watcher sweep
                if last_share_watch.elapsed() >= Duration::from_secs(share_watch_mins * 60) {
                    last_share_watch = Instant::now();
                    run_pinned_share_watch_sweep(&state).await;
                }

                // 4. Periodic active subscription search & dispatch sweep
                if last_sub_sweep.elapsed() >= Duration::from_secs(sweep_mins * 60) {
                    last_sub_sweep = Instant::now();
                    let delivered = run_subscription_sweep(&state).await;
                    if delivered > 0 {
                        debug!(delivered, "periodic subscription sweep delivered candidates");
                    }
                }
            }
        }
    }
}

// =============================================================================
// 7. Domain Service Workers: Emby Monitor, Segment Backfill, Delayed Deletions,
//    GraceWorker, PaymentReconciler, and HexPool Reverse Tunnel
// =============================================================================

/// Execute delayed pending deletions strictly honoring `auto_delete_batch_limit_files` & `_gb`.
pub(crate) async fn run_delayed_pending_deletions_once(state: &AppState) -> Result<usize> {
    let (limit_files, limit_gb) = {
        let cfg = state.config.read();
        (
            cfg.emby.effective_batch_limit_files(),
            cfg.emby.effective_batch_limit_gb(),
        )
    };
    let due = state
        .store
        .list_due_pending_deletions(limit_files as i64)
        .await?;
    if due.is_empty() {
        return Ok(0);
    }

    let max_bytes = limit_gb.saturating_mul(1024 * 1024 * 1024);
    let total_bytes: u64 = due.iter().map(|r| r.size_bytes.max(0) as u64).sum();
    if max_bytes > 0 && total_bytes > max_bytes {
        let msg = format!(
            "延迟删片安全熔断：本批 {} 个待删文件总计 {:.2} GB，超过上限 {} GB，已中止自动清理",
            due.len(),
            total_bytes as f64 / (1024.0 * 1024.0 * 1024.0),
            limit_gb
        );
        state.emit_system_log("warn", "filemanager", msg.clone(), None);
        let alert = NotificationMessage {
            title: "Hexgate 延迟删片触发安全熔断".into(),
            body: msg.clone(),
            throttle_key: Some("pending_deletion_guard".into()),
            throttle_secs: 3600,
        };
        let _ = state.notify_configured_channels(&alert).await;
        return Err(HexError::InvalidInput(msg));
    }

    let purged = state
        .services
        .filemanager
        .purge_due_deletions(limit_files as i64)
        .await?;
    if purged > 0 {
        state.emit_system_log(
            "info",
            "filemanager",
            format!("延迟删片队列执行完成：安全清理 {purged} 个到期文件"),
            None,
        );
        state.emit_topic_event("dashboard", json!({ "purged_deletions": purged }));
    }
    Ok(purged)
}

async fn run_emby_and_maintenance_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
) {
    let segment_worker = MediaSegmentBackfillWorker::new(state.services.segments.clone());
    if let Ok(recovered) = segment_worker.recover_stale(600).await
        && recovered > 0
    {
        info!(recovered, "recovered stale segment backfill jobs on startup");
    }

    let mut tick_fast = tokio::time::interval(Duration::from_secs(10));
    tick_fast.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    tick_fast.tick().await;

    let mut last_emby_poll = Instant::now();
    let mut last_segment_drain = Instant::now();
    let mut last_session_gc = Instant::now();
    let mut last_coplay_gc = Instant::now();
    let mut last_purge = Instant::now();

    loop {
        tokio::select! {
            biased;
            _ = wait_cancel(&mut cancel_rx) => {
                debug!("emby monitor & maintenance loop exited cleanly");
                break;
            }
            _ = tick_fast.tick() => {
                // 1. Emby Monitor live session poll (`EmbyMonitorService::poll_sessions_once`)
                let (emby_enabled, poll_secs, emby_configured, segments_enabled) = {
                    let cfg = state.config.read();
                    (
                        cfg.emby_monitor.enabled,
                        cfg.emby_monitor.poll_interval_seconds.max(10),
                        !cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty(),
                        cfg.emby.media_segments.enabled,
                    )
                };
                if emby_enabled
                    && emby_configured
                    && last_emby_poll.elapsed() >= Duration::from_secs(poll_secs)
                {
                    last_emby_poll = Instant::now();
                    match state.services.monitor.poll_sessions_once().await {
                        Ok(summary) => {
                            for alert in &summary.alerts {
                                let msg = NotificationMessage {
                                    title: format!(
                                        "Emby 风控告警：{} ({})",
                                        alert.user_name, alert.risk_type
                                    ),
                                    body: alert.detail.clone(),
                                    throttle_key: Some(format!(
                                        "emby_risk:{}:{}",
                                        alert.user_id, alert.risk_type
                                    )),
                                    throttle_secs: 300,
                                };
                                let _ = state.notify_configured_channels(&msg).await;
                                state.emit_system_log(
                                    "warn",
                                    "emby",
                                    format!("Emby 风控告警：{}", alert.detail),
                                    Some(json!(alert)),
                                );
                                state.emit_topic_event("emby", json!({ "risk_alert": alert }));
                            }
                            if summary.live_sessions > 0 || summary.ended_sessions > 0 {
                                state.emit_topic_event(
                                    "playback",
                                    json!({
                                        "live_sessions": summary.live_sessions,
                                        "ended_sessions": summary.ended_sessions,
                                    }),
                                );
                            }
                        }
                        Err(e) => {
                            debug!(error = %e, "EmbyMonitorService::poll_sessions_once skipped/failed");
                        }
                    }
                }

                // 2. MediaSegmentBackfillWorker periodic drain (every 30s)
                if segments_enabled && last_segment_drain.elapsed() >= Duration::from_secs(30) {
                    last_segment_drain = Instant::now();
                    match segment_worker.drain_once(5).await {
                        Ok(outcomes) if !outcomes.is_empty() => {
                            let saved: usize = outcomes.iter().map(|o| o.saved_segments).sum();
                            if saved > 0 {
                                state.emit_topic_event(
                                    "emby",
                                    json!({
                                        "segments_backfilled": saved,
                                        "items": outcomes.len(),
                                    }),
                                );
                            }
                        }
                        Ok(_) => {}
                        Err(e) => {
                            debug!(error = %e, "MediaSegmentBackfillWorker::drain_once failed");
                        }
                    }
                }

                // 3. Stale playback session & sticky cache GC (every 60s)
                if last_session_gc.elapsed() >= Duration::from_secs(60) {
                    last_session_gc = Instant::now();
                    let evicted = state.services.monitor.gc_stale_sessions();
                    if evicted > 0 {
                        debug!(evicted, "gc evicted stale playback sessions");
                    }
                    let sticky_evicted = state.pool115.clean_expired_sticky();
                    if sticky_evicted > 0 {
                        debug!(sticky_evicted, "gc evicted expired sticky routes");
                    }
                    if let Ok(refunded) = state.services.economy.refund_expired_coupons(100).await
                        && refunded > 0
                    {
                        debug!(refunded, "refunded expired user red packets");
                    }
                }

                // 4. Expired CoPlay copies cleanup (every 5 minutes)
                if last_coplay_gc.elapsed() >= Duration::from_secs(300) {
                    last_coplay_gc = Instant::now();
                    let cleaned = state.pool115.clean_expired_coplay_copies().await;
                    if cleaned > 0 {
                        debug!(cleaned, "gc cleaned expired CoPlay copy files");
                    }
                }

                // 5. Delayed pending deletions queue executor (every 5 minutes)
                if last_purge.elapsed() >= Duration::from_secs(300) {
                    last_purge = Instant::now();
                    if let Err(e) = run_delayed_pending_deletions_once(&state).await {
                        warn!(error = %e, "delayed pending deletion pass aborted/failed");
                    }
                }
            }
        }
    }
}

async fn run_economy_and_payment_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
) {
    let grace_worker = GraceWorker::new(state.services.economy.clone(), Duration::from_secs(3600));
    let payment_reconciler = PaymentReconciler::new(state.services.payment.clone());

    let mut last_grace = Instant::now();
    let mut last_reconcile = Instant::now();
    let mut tick = tokio::time::interval(Duration::from_secs(15));
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    tick.tick().await;

    loop {
        tokio::select! {
            biased;
            _ = wait_cancel(&mut cancel_rx) => {
                debug!("economy grace & payment reconciler loop exited cleanly");
                break;
            }
            _ = tick.tick() => {
                // 1. Hourly Economy GraceWorker pass (deductions, 25d warning, 30d disablement, temp perk revoke)
                if last_grace.elapsed() >= Duration::from_secs(3600) {
                    last_grace = Instant::now();
                    match grace_worker.run_now().await {
                        Ok(sum) => {
                            if sum.grace_deducted > 0
                                || sum.grace_warned > 0
                                || sum.auto_banned > 0
                                || sum.temp_perks_reverted > 0
                            {
                                state.emit_system_log(
                                    "info",
                                    "economy",
                                    format!(
                                        "宽限期巡检完成：扣费 {}、25天警告 {}、30天禁号 {}、回收临时特权 {}",
                                        sum.grace_deducted,
                                        sum.grace_warned,
                                        sum.auto_banned,
                                        sum.temp_perks_reverted
                                    ),
                                    Some(json!(sum)),
                                );
                            }
                        }
                        Err(e) => warn!(error = %e, "GraceWorker hourly pass failed"),
                    }
                }

                // 2. PaymentReconciler periodic pass (query-before-expire, lost callback recovery, failed grant retries)
                let (pay_enabled, interval_secs) = {
                    let cfg = state.config.read();
                    let secs = if cfg.payment.query_interval_seconds > 0 {
                        cfg.payment.query_interval_seconds.clamp(15, 3600)
                    } else {
                        cfg.payment.xorpay.effective_query_interval_seconds()
                    };
                    (cfg.payment.enabled, secs)
                };
                if last_reconcile.elapsed() >= Duration::from_secs(interval_secs) {
                    last_reconcile = Instant::now();
                    if pay_enabled {
                        match payment_reconciler.run_once().await {
                            Ok(sum) => {
                                if sum.paid_recovered > 0
                                    || sum.grants_retried > 0
                                    || sum.expired_closed > 0
                                    || sum.fee_errors > 0
                                {
                                    state.emit_system_log(
                                        "info",
                                        "payment",
                                        format!(
                                            "支付对账完成：补单 {}、重试发放 {}、关单 {}、金额异常 {}",
                                            sum.paid_recovered,
                                            sum.grants_retried,
                                            sum.expired_closed,
                                            sum.fee_errors
                                        ),
                                        Some(json!(sum)),
                                    );
                                }
                            }
                            Err(e) => warn!(error = %e, "PaymentReconciler pass failed"),
                        }
                    } else if let Ok(expired) = state.services.payment.expire_unpaid_orders(100).await
                        && expired > 0
                    {
                        debug!(expired, "expired unpaid payment orders while payment disabled");
                    }
                }
            }
        }
    }
}

async fn run_hexpool_tunnel_supervisor(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
) {
    let mut cfg_events = state.events.subscribe();

    loop {
        if *cancel_rx.borrow() {
            break;
        }
        let hp = state.config.read().hexpool.clone();
        let active_target = (hp.enabled
            && !hp.pool_url.trim().is_empty()
            && !hp.node_token.trim().is_empty())
        .then(|| (hp.pool_url.trim().to_owned(), hp.node_token.trim().to_owned()));

        let Some((pool_url, node_token)) = active_target else {
            // Park quietly with 0 network traffic until shutdown or config change.
            tokio::select! {
                biased;
                _ = wait_cancel(&mut cancel_rx) => break,
                ev = cfg_events.recv() => {
                    match ev {
                        Ok(e) if e.topic.eq_ignore_ascii_case("config") => continue,
                        Err(tokio::sync::broadcast::error::RecvError::Closed) => break,
                        _ => continue,
                    }
                }
            }
        };

        let tunnel = match HexPoolTunnelClient::new(
            state.services.hexpool.clone(),
            &pool_url,
            node_token.clone(),
        ) {
            Ok(t) => t,
            Err(e) => {
                warn!(error = %e, "invalid HexPool tunnel configuration; waiting for config update");
                if sleep_or_cancel(Duration::from_secs(30), &mut cancel_rx).await {
                    break;
                }
                continue;
            }
        };

        let (child_tx, child_rx) = watch::channel(false);
        let mut tunnel_task = tokio::spawn(async move {
            tunnel.run_with_reconnect(child_rx).await;
        });

        let should_exit = loop {
            tokio::select! {
                biased;
                _ = wait_cancel(&mut cancel_rx) => {
                    let _ = child_tx.send(true);
                    let _ = tokio::time::timeout(Duration::from_secs(5), &mut tunnel_task).await;
                    break true;
                }
                _ = &mut tunnel_task => {
                    break *cancel_rx.borrow();
                }
                ev = cfg_events.recv() => {
                    if let Ok(e) = ev
                        && e.topic.eq_ignore_ascii_case("config")
                    {
                        let next_hp = state.config.read().hexpool.clone();
                        let changed = !next_hp.enabled
                            || next_hp.pool_url.trim() != pool_url
                            || next_hp.node_token.trim() != node_token;
                        if changed {
                            let _ = child_tx.send(true);
                            let _ = tokio::time::timeout(Duration::from_secs(5), &mut tunnel_task).await;
                            break false;
                        }
                    }
                }
            }
        };

        if should_exit {
            break;
        }
    }
    debug!("HexPool tunnel supervisor exited cleanly");
}

// =============================================================================
// 8. Unit Tests (Cron, Cooperative Cancellation, P0-16 Pipeline, Recovery, Guards)
// =============================================================================

#[cfg(test)]
mod tests {
    use super::*;
    use async_trait::async_trait;
    use chrono::TimeZone;
    use hexgate_core::{
        BehaviorEvent, DownloadInfo, SpaceInfo, UploadOutcome, VfsFile, VfsKind,
    };
    use hexgate_db::{Database, DownloadEpisodePlanRow};
    use std::sync::atomic::{AtomicUsize, Ordering};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[test]
    fn cron_fire_tracker_matches_and_deduplicates_within_same_minute() {
        let mut tracker = CronFireTracker::new();
        let sched_0800 = CronSchedule::parse(CRON_DAILY_SIGNIN).unwrap();
        let sched_0420 = CronSchedule::parse(CRON_EMBY_SHADOW_FULL).unwrap();
        let sched_30m = CronSchedule::parse(CRON_EMBY_SHADOW_INC).unwrap();

        let t1 = Utc.with_ymd_and_hms(2026, 6, 15, 8, 0, 5).unwrap();
        let t1_again = Utc.with_ymd_and_hms(2026, 6, 15, 8, 0, 42).unwrap();
        let t2 = Utc.with_ymd_and_hms(2026, 6, 15, 8, 1, 0).unwrap();
        let t_next_day = Utc.with_ymd_and_hms(2026, 6, 16, 8, 0, 1).unwrap();

        assert!(tracker.should_fire("signin", &sched_0800, &t1));
        assert!(!tracker.should_fire("signin", &sched_0800, &t1_again));
        assert!(!tracker.should_fire("signin", &sched_0800, &t2));
        assert!(tracker.should_fire("signin", &sched_0800, &t_next_day));

        let t0420 = Utc.with_ymd_and_hms(2026, 6, 15, 4, 20, 10).unwrap();
        assert!(tracker.should_fire("shadow_full", &sched_0420, &t0420));
        assert!(!tracker.should_fire("shadow_full", &sched_0420, &t0420));

        let t0430 = Utc.with_ymd_and_hms(2026, 6, 15, 4, 30, 3).unwrap();
        assert!(tracker.should_fire("shadow_inc", &sched_30m, &t0430));
        assert!(!tracker.should_fire("shadow_inc", &sched_30m, &t0430));
    }

    #[tokio::test]
    async fn scheduler_handle_cooperative_shutdown_converges_cleanly_without_abort() {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();

        let handle = spawn_scheduler(state.clone());
        assert!(handle.task_count() >= 8);
        assert!(!handle.is_finished());

        let converged = handle
            .shutdown_with_timeout(Duration::from_secs(5))
            .await;
        assert!(converged, "all scheduler tasks must converge cooperatively");

        // Also test shutdown via state.shutdown_tx + handle.abort() compatibility path
        let handle2 = spawn_background_scheduler(state.clone());
        let _ = state.shutdown_tx.send(true);
        handle2.abort();
        let converged2 = handle2
            .shutdown_with_timeout(Duration::from_secs(5))
            .await;
        assert!(converged2, "shutdown_tx + abort() compatibility path must converge");
    }

    #[tokio::test]
    async fn media_pipeline_startup_recovery_handles_interrupted_transfers_and_running_jobs() {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();

        let snap_id = state
            .store
            .create_share_transfer_snapshot(&ShareTransferSnapshotRow {
                share_code: "sw_rec".into(),
                save_path: "/Inbox".into(),
                task_index: 0,
                top_level_json: r#"["Show"]"#.into(),
                files_json: "[]".into(),
                status: "processing".into(),
                ..Default::default()
            })
            .await
            .unwrap();

        let mk_job = |stage: &str, status: &str, snapshot_id: i64| MediaPipelineJobRow {
            id: 0,
            correlation_id: format!("rec-{stage}"),
            identity_mode: "locked".into(),
            origin: "subscription".into(),
            subscription_id: 1,
            media_request_id: 0,
            media_type: "tv".into(),
            tmdb_id: 95396,
            canonical_title: "Severance".into(),
            original_title: "Severance".into(),
            media_year: 2022,
            season_number: Some(2),
            start_episode_number: 1,
            total_episode_count: 1,
            organizer_task_index: 0,
            strm_task_indexes_json: "[0]".into(),
            auto_organize: true,
            auto_generate_strm: true,
            overwrite_existing: false,
            snapshot_id,
            stage: stage.into(),
            status: status.into(),
            error_code: String::new(),
            error_message: String::new(),
            attempts: 1,
            last_attempt_at: None,
            created_at: String::new(),
            updated_at: String::new(),
        };

        let transfer_id = state
            .store
            .create_media_pipeline_job(&mk_job("transfer", "running", 0))
            .await
            .unwrap();
        let organize_id = state
            .store
            .create_media_pipeline_job(&mk_job("organize", "running", snap_id))
            .await
            .unwrap();
        let strm_id = state
            .store
            .create_media_pipeline_job(&mk_job("strm", "running", 0))
            .await
            .unwrap();

        let (interrupted, requeued) = recover_media_pipelines_on_startup(&state).await;
        assert_eq!(interrupted, 1);
        assert_eq!(requeued, 2);

        let j_tr = state
            .store
            .get_media_pipeline_job(transfer_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(j_tr.status, "needs_review");
        assert_eq!(j_tr.error_code, "TRANSFER_INTERRUPTED");

        let j_org = state
            .store
            .get_media_pipeline_job(organize_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(j_org.stage, "organize");
        assert_eq!(j_org.status, "pending");

        let snap_after = state
            .store
            .get_share_transfer_snapshot(snap_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(snap_after.status, "pending");

        let j_strm = state
            .store
            .get_media_pipeline_job(strm_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(j_strm.stage, "strm");
        assert_eq!(j_strm.status, "pending");
    }

    struct InMemoryCloudDriver {
        files: Mutex<HashMap<String, VfsFile>>,
        dirs: Mutex<HashMap<String, String>>,
        next_id: AtomicUsize,
        full_tree_scans: AtomicUsize,
    }

    impl InMemoryCloudDriver {
        fn new(initial_files: Vec<VfsFile>) -> Self {
            let mut dirs = HashMap::new();
            dirs.insert("/".into(), "0".into());
            dirs.insert("/Inbox".into(), "d_inbox".into());
            dirs.insert("/TV".into(), "d_tv".into());
            let mut map = HashMap::new();
            for f in initial_files {
                map.insert(f.id.clone(), f);
            }
            Self {
                files: Mutex::new(map),
                dirs: Mutex::new(dirs),
                next_id: AtomicUsize::new(100),
                full_tree_scans: AtomicUsize::new(0),
            }
        }

        fn dir_path_for_id(&self, id: &str) -> String {
            self.dirs
                .lock()
                .unwrap()
                .iter()
                .find_map(|(p, did)| (did == id).then(|| p.clone()))
                .unwrap_or_else(|| "/".into())
        }
    }

    #[async_trait]
    impl StorageDriver for InMemoryCloudDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }

        fn account_name(&self) -> &str {
            "mock115"
        }

        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            let norm = normalize_cloud_path(path);
            let dirs = self.dirs.lock().unwrap();
            let Some(id) = dirs.get(&norm) else {
                return Err(HexError::NotFound(format!("dir not found: {norm}")));
            };
            Ok(VfsFile {
                id: id.clone(),
                name: Path::new(&norm)
                    .file_name()
                    .and_then(|s| s.to_str())
                    .unwrap_or("/")
                    .to_owned(),
                path: norm,
                is_dir: true,
                ..Default::default()
            })
        }

        async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
            let files = self.files.lock().unwrap();
            Ok(files
                .values()
                .filter(|f| f.parent_id == dir_id)
                .cloned()
                .collect())
        }

        async fn list_flat_tree(
            &self,
            dir_id: &str,
            root_path: &str,
            _file_type: Option<u8>,
        ) -> Result<Vec<VfsFile>> {
            self.full_tree_scans.fetch_add(1, Ordering::SeqCst);
            let norm = normalize_cloud_path(root_path);
            let files = self.files.lock().unwrap();
            Ok(files
                .values()
                .filter(|f| {
                    f.parent_id == dir_id
                        || f.path == norm
                        || f.path.starts_with(&format!("{norm}/"))
                })
                .cloned()
                .collect())
        }

        async fn resolve_download(&self, _pick_code: &str, _user_agent: &str) -> Result<DownloadInfo> {
            Err(HexError::Unsupported("not needed".into()))
        }

        async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
            let parent_path = self.dir_path_for_id(parent_id);
            let full = if parent_path == "/" {
                format!("/{name}")
            } else {
                format!("{parent_path}/{name}")
            };
            let mut dirs = self.dirs.lock().unwrap();
            if let Some(existing) = dirs.get(&full) {
                return Ok(existing.clone());
            }
            let id = format!("d_{}", self.next_id.fetch_add(1, Ordering::SeqCst));
            dirs.insert(full, id.clone());
            Ok(id)
        }

        async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
            let dst_path = self.dir_path_for_id(dst_dir_id);
            let mut files = self.files.lock().unwrap();
            for fid in file_ids {
                if let Some(f) = files.get_mut(fid) {
                    f.parent_id = dst_dir_id.to_owned();
                    f.path = if dst_path == "/" {
                        format!("/{}", f.name)
                    } else {
                        format!("{dst_path}/{}", f.name)
                    };
                }
            }
            Ok(())
        }

        async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
            let mut files = self.files.lock().unwrap();
            for (fid, new_name) in renames {
                if let Some(f) = files.get_mut(fid) {
                    f.name = new_name.clone();
                    let parent = Path::new(&f.path)
                        .parent()
                        .map(|p| normalize_cloud_path(&p.to_string_lossy()))
                        .unwrap_or_else(|| "/".into());
                    f.path = if parent == "/" {
                        format!("/{new_name}")
                    } else {
                        format!("{parent}/{new_name}")
                    };
                }
            }
            Ok(())
        }

        async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
            let mut files = self.files.lock().unwrap();
            for fid in file_ids {
                files.remove(fid);
            }
            Ok(())
        }

        async fn upload_file(
            &self,
            _local_path: &Path,
            _remote_dir_id: &str,
            _remote_name: &str,
        ) -> Result<UploadOutcome> {
            Err(HexError::Unsupported("not needed".into()))
        }

        async fn list_changes(&self, _offset: usize, _limit: usize) -> Result<Vec<BehaviorEvent>> {
            Ok(Vec::new())
        }

        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
    }

    async fn spawn_emby_update_capture_server() -> (String, Arc<Mutex<Vec<String>>>) {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let captured = Arc::new(Mutex::new(Vec::new()));
        let cap_srv = captured.clone();
        tokio::spawn(async move {
            while let Ok((mut sock, _)) = listener.accept().await {
                let cap_inner = cap_srv.clone();
                tokio::spawn(async move {
                    let mut buf = Vec::new();
                    let mut tmp = [0u8; 4096];
                    let mut expected: Option<usize> = None;
                    while let Ok(n) = sock.read(&mut tmp).await {
                        if n == 0 {
                            break;
                        }
                        buf.extend_from_slice(&tmp[..n]);
                        if expected.is_none()
                            && let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n")
                        {
                            let hdr = String::from_utf8_lossy(&buf[..pos]);
                            let cl = hdr
                                .lines()
                                .find_map(|l| {
                                    let (k, v) = l.split_once(':')?;
                                    k.trim()
                                        .eq_ignore_ascii_case("content-length")
                                        .then(|| v.trim().parse::<usize>().ok())
                                        .flatten()
                                })
                                .unwrap_or(0);
                            expected = Some(pos + 4 + cl);
                        }
                        if expected.is_some_and(|t| buf.len() >= t) {
                            break;
                        }
                    }
                    cap_inner
                        .lock()
                        .unwrap()
                        .push(String::from_utf8_lossy(&buf).into_owned());
                    let _ = sock
                        .write_all(
                            b"HTTP/1.1 204 No Content\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
                        )
                        .await;
                });
            }
        });
        (format!("http://{addr}"), captured)
    }

    #[tokio::test]
    async fn media_pipeline_p0_16_runs_full_four_stage_organize_targeted_strm_emby_sse_loop() {
        let dir = tempfile::tempdir().unwrap();
        let strm_out = dir.path().join("strm_out");
        std::fs::create_dir_all(&strm_out).unwrap();
        let (emby_url, emby_reqs) = spawn_emby_update_capture_server().await;

        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();

        let mock_driver = Arc::new(InMemoryCloudDriver::new(vec![VfsFile {
            id: "f_ep1".into(),
            parent_id: "d_inbox".into(),
            name: "Severance.S02E01.2160p.WEB-DL.mkv".into(),
            path: "/Inbox/Severance.S02E01.2160p.WEB-DL.mkv".into(),
            size: 200 * 1024 * 1024,
            is_dir: false,
            pick_code: "pc_sev_s02e01".into(),
            sha1: "AABBCC112233".into(),
            ..Default::default()
        }]));
        state.drivers.register("115", mock_driver.clone());

        {
            let mut cfg = state.config.write();
            cfg.emby.url = emby_url;
            cfg.emby.api_key = "test-emby-key".into();
            cfg.emby.hexgate_strm_path = strm_out.to_string_lossy().into_owned();
            cfg.emby.emby_strm_path = "/container/strm".into();
            cfg.organizer.tasks = vec![OrganizerTaskConfig {
                name: "cloud-org".into(),
                enabled: true,
                task_type: "cloud".into(),
                source_path: "/Inbox".into(),
                movie_dest_path: "/Movies".into(),
                tv_dest_path: "/TV".into(),
                driver_name: "115".into(),
                auto_generate_strm: true,
                strm_task_index: 0,
                ..Default::default()
            }];
            cfg.strm.tasks = vec![StrmTaskConfig {
                name: "tv-strm".into(),
                path: "/TV".into(),
                output_dir: strm_out.to_string_lossy().into_owned(),
                storage_name: "115".into(),
                storage_type: "115".into(),
                enabled: true,
                ..Default::default()
            }];
        }

        let job_id = state
            .store
            .create_media_pipeline_job(&MediaPipelineJobRow {
                id: 0,
                correlation_id: "p0-16-test".into(),
                identity_mode: "locked".into(),
                origin: "subscription".into(),
                subscription_id: 7,
                media_request_id: 0,
                media_type: "tv".into(),
                tmdb_id: 95396,
                canonical_title: "Severance".into(),
                original_title: "Severance".into(),
                media_year: 2022,
                season_number: Some(2),
                start_episode_number: 1,
                total_episode_count: 10,
                organizer_task_index: 0,
                strm_task_indexes_json: "[0]".into(),
                auto_organize: true,
                auto_generate_strm: true,
                overwrite_existing: false,
                snapshot_id: 0,
                stage: "organize".into(),
                status: "pending".into(),
                error_code: String::new(),
                error_message: String::new(),
                attempts: 0,
                last_attempt_at: None,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        // Seed 3-coordinate EpisodePlan overriding library episode to S02E05
        state
            .store
            .upsert_episode_plan(&DownloadEpisodePlanRow {
                id: 0,
                plan_key: "plan-p016".into(),
                subscription_id: Some(7),
                attempt_id: None,
                pipeline_job_id: Some(job_id),
                organizer_record_id: None,
                tmdb_id: 95396,
                media_type: "tv".into(),
                media_title: "Severance".into(),
                file_index: 0,
                file_path: "/Inbox/Severance.S02E01.2160p.WEB-DL.mkv".into(),
                file_size: 200 * 1024 * 1024,
                source_season: 2,
                source_episode: 1,
                library_season: 2,
                library_episode: 5,
                canonical_season: 2,
                canonical_episode: 5,
                selected: true,
                organize_status: "pending".into(),
                target_path: String::new(),
                split_package_detected: false,
                split_package_reason: String::new(),
                note: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        let mut sse_rx = state.events.subscribe();
        let consumed = process_queued_media_pipelines(&state).await;
        assert_eq!(consumed, 1);

        // 1. Verify pipeline reached terminal completed/done
        let final_job = state
            .store
            .get_media_pipeline_job(job_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(final_job.status, "done");
        assert_eq!(final_job.stage, "completed");

        // 2. Verify Stage 1 actually organized the file & persisted organizer_records using 3-coord S02E05!
        let records = state
            .store
            .list_succeeded_organizer_records_by_pipeline(job_id)
            .await
            .unwrap();
        assert_eq!(records.len(), 1);
        assert_eq!(records[0].season, 2);
        assert_eq!(records[0].episode, 5);
        assert!(records[0].current_path.contains("S02E05"));

        // 3. Verify Stage 2 generated targeted .strm ONLY (1 scan for Inbox organize, 0 scans for /TV STRM!)
        assert_eq!(
            mock_driver.full_tree_scans.load(Ordering::SeqCst),
            1,
            "STRM stage must NOT trigger full-drive list_flat_tree rescan"
        );
        let mut strm_files = Vec::new();
        fn collect_strms(dir: &Path, out: &mut Vec<PathBuf>) {
            if let Ok(rd) = std::fs::read_dir(dir) {
                for ent in rd.flatten() {
                    let p = ent.path();
                    if p.is_dir() {
                        collect_strms(&p, out);
                    } else if p.extension().and_then(|s| s.to_str()) == Some("strm") {
                        out.push(p);
                    }
                }
            }
        }
        collect_strms(&strm_out, &mut strm_files);
        assert_eq!(strm_files.len(), 1);
        assert!(strm_files[0].to_string_lossy().contains("S02E05"));

        // 4. Verify Stage 3 sent container-mapped Emby /Library/Media/Updated notification
        let reqs = emby_reqs.lock().unwrap().clone();
        assert_eq!(reqs.len(), 1);
        assert!(reqs[0].contains("/emby/Library/Media/Updated"));
        assert!(reqs[0].contains("/container/strm"));

        // 5. Verify Stage 4 emitted strm / emby / dashboard SSE topics
        let mut topics = HashSet::new();
        while let Ok(ev) = sse_rx.try_recv() {
            topics.insert(ev.topic);
        }
        assert!(topics.contains("strm"));
        assert!(topics.contains("emby"));
        assert!(topics.contains("dashboard"));

        // 6. Verify ServerWashCleanupBackend inspects pipeline & enqueues wash deletion cleanly
        let wash = ServerWashCleanupBackend {
            state: state.clone(),
        };
        let insp = wash.inspect_pipeline_job(job_id).await.unwrap();
        assert_eq!(insp.status, "done");
        assert!(insp.used_organizer);
        assert_eq!(insp.organized_files.len(), 1);
        assert_eq!(insp.organized_files[0].0, 2);
        assert_eq!(insp.organized_files[0].1, 5);

        let del_id = wash
            .enqueue_wash_deletion(&WashDeletionRequest {
                storage_id: "115".into(),
                old_remote_path: "/TV/Severance (2022)/Season 02/Severance - S02E05 - 1080p.mkv".into(),
                new_remote_path: records[0].current_path.clone(),
                reason: "washed to 2160p".into(),
            })
            .await
            .unwrap();
        assert!(del_id > 0);
    }

    #[tokio::test]
    async fn downloader_path_mapping_and_delayed_deletion_batch_limit_guard() {
        let mappings = vec![
            DownloaderPathMapping {
                downloader_id: "qb1".into(),
                remote_prefix: "/downloads".into(),
                local_prefix: "/mnt/host/dl".into(),
                ..Default::default()
            },
            DownloaderPathMapping {
                downloader_id: "qb1".into(),
                remote_prefix: "/downloads/tv".into(),
                local_prefix: "/mnt/host/tv_dl".into(),
                ..Default::default()
            },
        ];
        // Longest prefix wins
        assert_eq!(
            map_downloader_remote_path("qb1", "/downloads/tv/Show/ep1.mkv", &mappings),
            "/mnt/host/tv_dl/Show/ep1.mkv"
        );
        assert_eq!(
            map_downloader_remote_path("qb1", "/downloads/movies/a.mkv", &mappings),
            "/mnt/host/dl/movies/a.mkv"
        );

        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        state.config.write().emby.auto_delete_batch_limit_gb = 1;

        let past = (Utc::now() - ChronoDuration::hours(2)).to_rfc3339();
        state
            .store
            .enqueue_pending_deletion(&PendingDeletionRow {
                id: 0,
                source: "test".into(),
                driver_name: "115".into(),
                remote_file_id: "fid_big".into(),
                remote_path: "/Movies/Big.mkv".into(),
                local_path: String::new(),
                size_bytes: 2 * 1024 * 1024 * 1024, // 2 GB > 1 GB limit
                reason: "test guard".into(),
                status: "pending".into(),
                purge_after: past,
                error_message: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        let err = run_delayed_pending_deletions_once(&state)
            .await
            .expect_err("batch exceeding auto_delete_batch_limit_gb must trigger safety guard");
        assert!(err.to_string().contains("安全熔断"));
    }
}
