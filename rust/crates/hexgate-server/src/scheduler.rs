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

use std::collections::{BTreeMap, BTreeSet, HashMap, HashSet};
use std::future::Future;
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use chrono::{DateTime, Duration as ChronoDuration, Local, Utc};
use dashmap::DashMap;
use hexgate_core::{
    normalize_cloud_path, CronSchedule, DownloaderPathMapping, HexError, HexgateConfig,
    OrganizerTaskConfig, PluginInstanceConfig, PtCookieSyncConfig, Result, StorageDriver,
    StrmConfig, StrmTaskConfig, UploadTaskConfig, VfsKind, DEFAULT_TRANSFER_INBOX_DIR,
};
use hexgate_db::{
    binding_scope_for_strm_task, MediaPipelineJobRow, PendingDeletionRow, ResourceCandidateRow,
    ShareTransferSnapshotRow,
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
    cookiesync, ArrivalCoalescer, ArrivalItem, HexPoolGatewayClient, HexPoolTunnelClient,
    MediaSegmentBackfillWorker, NotificationMessage, ResourceMetadata, RichNotificationMessage,
};
use hexgate_sources::{
    AddTorrentOptions, DownloaderClient, PtSource, PtSourceConfig, ResourceSource, SearchQuery,
};
use hexgate_strm::{
    load_baseline_snapshot_with_meta, resolve_account_key, resolve_strm_output_path,
    scoped_baseline_task_key, AccountSyncTarget, EmbyStrmWatcher, EmbyStrmWatcherConfig,
    StrmRunOptions, StrmRunReport,
};
use hexgate_subscription::orchestrator::DEFAULT_STUCK_DELIVERY_MINS;
use hexgate_subscription::{
    extract_115_share_code, sync_schedule_obligations, LandingCheckResult, OfflinePoller,
    OfflineTaskState, OfflineTaskStatus, PartFollowupOptions, PinnedShareWatcher,
    PipelineJobInspection, PostDeliveryOrchestrator, PtDeliveryBackend, PtStageUploadOutcome,
    PtStageUploadRequest, PtTorrentFile, PtTorrentStatus, QualityPreference, ShareCacheManager,
    ShareFileEntry, ShareListFetchStatus, ShareListFetcher, ShareTransferBackend,
    ShareTransferOutcome, ShareTransferRequest, WashCleanupBackend, WashDeletionRequest,
};
use hexgate_upload::{TaskKind, UploadRunOptions, UploadWatcherConfig, UploadWatcherController};
use serde_json::{json, Value};
use tokio::sync::watch;
use tokio::task::JoinHandle;
use tracing::{debug, info, warn};

use crate::routes::organizer_sub::execute_subscription_dispatch;
use crate::state::{AppState, SchedulerBridge};

type BoxFuture<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;

const SCHEDULER_META_USER_KEY: &str = "__scheduler_meta__";
const DEFAULT_SHUTDOWN_DRAIN_TIMEOUT: Duration = Duration::from_secs(10);
const CRON_DAILY_SIGNIN: &str = "0 8 * * *";
const CRON_EMBY_SHADOW_INC: &str = "*/30 * * * *";
const CRON_EMBY_SHADOW_FULL: &str = "20 4 * * *";
const CRON_DAILY_CLEANUP: &str = "30 3 * * *";
const CRON_DAILY_PT_KEEPALIVE: &str = "15 9 * * *";
const CRON_DELAYED_DELETIONS: &str = "@every 5m";
const CRON_HEXPOOL_SYNC: &str = "@every 30m";
const PURGE_BATCH_CHUNK: usize = 50;
const DOWNLOAD_COMPLETE_HEXGATE_TAG: &str = "Hexgate";
const DOWNLOAD_COMPLETE_RECENT_WINDOW_SECS: i64 = 15 * 60;
const DOWNLOAD_COMPLETE_STATE_TTL: Duration = Duration::from_secs(48 * 3600);

/// RAII guard ensuring an organizer cancellation token is always cleared from `AppState`.
struct OrganizerCancelGuard {
    state: AppState,
    task_index: usize,
}

impl Drop for OrganizerCancelGuard {
    fn drop(&mut self) {
        self.state.finish_organizer_cancel_token(self.task_index);
    }
}

/// RAII guard running a cleanup closure when a background worker loop exits.
struct RunningFlagGuard<F: FnOnce()> {
    on_drop: Option<F>,
}

impl<F: FnOnce()> RunningFlagGuard<F> {
    fn new(on_drop: F) -> Self {
        Self {
            on_drop: Some(on_drop),
        }
    }
}

impl<F: FnOnce()> Drop for RunningFlagGuard<F> {
    fn drop(&mut self) {
        if let Some(f) = self.on_drop.take() {
            f();
        }
    }
}

#[derive(Debug, Clone, Default)]
struct JobRuntimeState {
    running: bool,
    last_run: Option<String>,
}

/// Thread-safe live state registry tracking `running` & `last_run` across all scheduled jobs.
#[derive(Clone, Default)]
struct SchedulerJobRegistry {
    jobs: Arc<DashMap<String, JobRuntimeState>>,
}

impl SchedulerJobRegistry {
    fn new() -> Self {
        Self::default()
    }

    fn begin(&self, id: &str) -> SchedulerJobRunGuard {
        let key = id.to_owned();
        let mut entry = self.jobs.entry(key.clone()).or_default();
        entry.running = true;
        SchedulerJobRunGuard {
            registry: self.clone(),
            id: key,
        }
    }

    fn finish(&self, id: &str) {
        let mut entry = self.jobs.entry(id.to_owned()).or_default();
        entry.running = false;
        entry.last_run = Some(Utc::now().to_rfc3339());
    }

    fn snapshot(&self, id: &str) -> JobRuntimeState {
        self.jobs
            .get(id)
            .map(|e| e.value().clone())
            .unwrap_or_default()
    }
}

struct SchedulerJobRunGuard {
    registry: SchedulerJobRegistry,
    id: String,
}

impl Drop for SchedulerJobRunGuard {
    fn drop(&mut self) {
        self.registry.finish(&self.id);
    }
}

fn compute_next_run_iso(cron_expr: &str, enabled: bool) -> Option<String> {
    if !enabled {
        return None;
    }
    let trimmed = cron_expr.trim();
    if trimmed.is_empty() || trimmed.eq_ignore_ascii_case("watch") {
        return None;
    }
    CronSchedule::parse(trimmed)
        .ok()
        .and_then(|sched| sched.next_after(Utc::now()))
        .map(|dt| dt.to_rfc3339())
}

fn any_guest_cleanup_enabled(cfg: &HexgateConfig) -> bool {
    cfg.cookies.guest_cleanup_enabled
        || cfg
            .cookies
            .guest_cookies
            .iter()
            .any(|g| g.enabled && g.guest_cleanup_enabled)
}

/// Live `SchedulerBridge` registered into `AppState` so `/api/tasks/scheduler` and
/// `/api/tasks/scheduler/{id}/run` inspect and trigger real scheduled jobs (P0 #24).
struct ServerSchedulerBridge {
    state: AppState,
    registry: SchedulerJobRegistry,
    cancel_rx: watch::Receiver<bool>,
    arrival_coalescer: ArrivalCoalescer,
}

impl ServerSchedulerBridge {
    #[allow(clippy::too_many_arguments)]
    fn build_job_descriptor(
        &self,
        id: &str,
        name: impl Into<String>,
        category: &str,
        cron: &str,
        enabled: bool,
        extra_running: bool,
        description: impl Into<String>,
    ) -> Value {
        let rt = self.registry.snapshot(id);
        let running = rt.running || extra_running;
        let next_run = compute_next_run_iso(cron, enabled);
        json!({
            "id": id,
            "name": name.into(),
            "category": category,
            "cron": cron,
            "enabled": enabled,
            "running": running,
            "last_run": rt.last_run,
            "next_run": next_run,
            "next_at": next_run,
            "description": description.into(),
        })
    }
}

impl SchedulerBridge for ServerSchedulerBridge {
    fn list_jobs(&self) -> Vec<Value> {
        let cfg = self.state.config_snapshot();
        let emby_configured =
            !cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty();
        let sub_cron = format!(
            "@every {}m",
            cfg.subscription.check_interval_minutes.max(1)
        );
        let sub_enabled =
            cfg.subscription.enabled && cfg.subscription.effective_scheduler_enabled();
        let has_pt_site = cfg
            .plugins
            .instances
            .iter()
            .any(|i| i.enabled && i.plugin_type.trim().eq_ignore_ascii_case("pt"));
        let cookiecloud_cfg = effective_cookiecloud_config(&cfg);
        let cookiecloud_cron = format!(
            "@every {}m",
            cookiecloud_cfg
                .as_ref()
                .map(|c| c.effective_cookiecloud_interval_min())
                .unwrap_or(60)
        );
        let delayed_enabled =
            cfg.emby.delayed_delete_enabled || cfg.emby.delete_remote_115_enabled;
        let hexpool_enabled = cfg.hexpool.enabled
            && !cfg.hexpool.pool_url.trim().is_empty()
            && !cfg.hexpool.node_token.trim().is_empty();

        let mut jobs = vec![
            self.build_job_descriptor(
                "db_cleanup",
                "每日数据库清理",
                "system",
                CRON_DAILY_CLEANUP,
                true,
                false,
                "清理过期日志、历史记录与分享缓存并优化 SQLite 索引",
            ),
            self.build_job_descriptor(
                "115_signin",
                "115 自动签到",
                "115",
                CRON_DAILY_SIGNIN,
                cfg.cookies.sign_in_enabled,
                false,
                "按 UID 去重对已启用的 115 Cookie 账号执行每日自动签到",
            ),
            self.build_job_descriptor(
                "guest_cleanup",
                "115 访客水位清理",
                "115",
                CRON_DAILY_CLEANUP,
                any_guest_cleanup_enabled(&cfg),
                false,
                "按高低水位自动回收 115 访客账号临时转存与同播目录空间",
            ),
            self.build_job_descriptor(
                "emby_shadow_sync",
                "Emby 影子库同步",
                "emby",
                CRON_EMBY_SHADOW_INC,
                emby_configured,
                false,
                "定时同步 Emby 在库电影与剧集影子索引供订阅去重与追剧校验",
            ),
            self.build_job_descriptor(
                "subscription_sweep",
                "追剧订阅巡检",
                "subscription",
                &sub_cron,
                sub_enabled,
                false,
                "对账 Emby 影子库、恢复卡死投递、巡检固定分享并检索分发缺失剧集",
            ),
            self.build_job_descriptor(
                "pt_keepalive",
                "PT 站点保活",
                "pt",
                CRON_DAILY_PT_KEEPALIVE,
                has_pt_site,
                false,
                "对启用网页保活的 PT 站点低频保活，并仅在 auto_checkin 开启时签到",
            ),
            self.build_job_descriptor(
                "cookie_sync",
                "CookieCloud 同步",
                "pt",
                &cookiecloud_cron,
                cookiecloud_cfg.is_some(),
                false,
                "定期从 CookieCloud 拉取最新 Cookie 并热更新到 PT 插件实例",
            ),
            self.build_job_descriptor(
                "delayed_deletions",
                "延迟删片回收清理",
                "filemanager",
                CRON_DELAYED_DELETIONS,
                delayed_enabled,
                false,
                "按安全熔断护栏清理到期云端回收队列并联动刷新缓存与 Emby",
            ),
            self.build_job_descriptor(
                "hexpool_sync",
                "HexPool 共享索引同步",
                "hexpool",
                CRON_HEXPOOL_SYNC,
                hexpool_enabled,
                false,
                "将本地已发布 HexPool 资源元数据同步至联邦共享网关",
            ),
        ];

        for (idx, task) in cfg.strm.tasks.iter().enumerate() {
            let id = format!("strm:{idx}");
            let label = if task.name.trim().is_empty() {
                format!("STRM #{}", idx + 1)
            } else {
                format!("STRM: {}", task.name.trim())
            };
            let enabled = task.enabled && task.schedule && !task.cron_expr.trim().is_empty();
            let running = self.state.runtime_tasks.is_running(&id);
            jobs.push(self.build_job_descriptor(
                &id,
                label,
                "strm",
                task.cron_expr.trim(),
                enabled,
                running,
                format!("定时 STRM 同步（{}）", task.path.trim()),
            ));
        }

        for (idx, task) in cfg.organizer.tasks.iter().enumerate() {
            let id = format!("organizer:{idx}");
            let rt_id = format!("organize:{idx}");
            let label = if task.name.trim().is_empty() {
                format!("识别整理 #{}", idx + 1)
            } else {
                format!("识别整理: {}", task.name.trim())
            };
            let enabled = task.enabled && task.schedule && !task.cron_expr.trim().is_empty();
            let running = self.state.runtime_tasks.is_running(&rt_id);
            jobs.push(self.build_job_descriptor(
                &id,
                label,
                "organizer",
                task.cron_expr.trim(),
                enabled,
                running,
                format!(
                    "定时{}整理（{}）",
                    if task.task_type.trim().eq_ignore_ascii_case("local") {
                        "本地"
                    } else {
                        "云盘"
                    },
                    task.source_path.trim()
                ),
            ));
        }

        for (idx, task) in cfg.upload.tasks.iter().enumerate() {
            let id = format!("upload:{idx}");
            let label = if task.name.trim().is_empty() {
                format!("上传任务 #{}", idx + 1)
            } else {
                format!("上传任务: {}", task.name.trim())
            };
            let cron_str = task
                .extra
                .get("cron_expr")
                .and_then(|v| v.as_str())
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .unwrap_or(if task.watch { "watch" } else { "" });
            let enabled = task.enabled && (task.watch || !cron_str.is_empty());
            let running = self.state.runtime_tasks.is_running(&id);
            jobs.push(self.build_job_descriptor(
                &id,
                label,
                "upload",
                cron_str,
                enabled,
                running,
                format!(
                    "上传 {} -> {}",
                    task.local_dir.trim(),
                    task.remote_dir.trim()
                ),
            ));
        }

        jobs
    }

    fn trigger_job<'a>(
        &'a self,
        id: &'a str,
    ) -> Pin<Box<dyn Future<Output = Result<Value>> + Send + 'a>> {
        let state = self.state.clone();
        let registry = self.registry.clone();
        let cancel_rx = self.cancel_rx.clone();
        let arrival_coalescer = self.arrival_coalescer.clone();
        let job_id = id.trim().to_owned();

        Box::pin(async move {
            match job_id.as_str() {
                "db_cleanup" => {
                    let _guard = registry.begin("db_cleanup");
                    let (total_deleted, share_lists, share_skips) =
                        run_db_and_share_cache_cleanup(&state).await?;
                    Ok(json!({
                        "ok": true,
                        "id": "db_cleanup",
                        "triggered": true,
                        "total_deleted": total_deleted,
                        "share_lists_pruned": share_lists,
                        "share_skips_pruned": share_skips,
                    }))
                }
                "115_signin" => {
                    let _guard = registry.begin("115_signin");
                    let (attempted, succeeded, failed) =
                        run_115_sign_in_inner(&state, true).await;
                    Ok(json!({
                        "ok": true,
                        "id": "115_signin",
                        "triggered": true,
                        "attempted": attempted,
                        "succeeded": succeeded,
                        "failed": failed,
                    }))
                }
                "guest_cleanup" => {
                    let _guard = registry.begin("guest_cleanup");
                    let rep = run_guest_watermark_cleanup(&state, true).await;
                    Ok(json!({
                        "ok": true,
                        "id": "guest_cleanup",
                        "triggered": true,
                        "report": rep,
                    }))
                }
                "emby_shadow_sync" | "emby_shadow_sync_full" => {
                    let full = job_id == "emby_shadow_sync_full";
                    let _guard = registry.begin("emby_shadow_sync");
                    let summary = run_emby_shadow_sync(&state, full, "manual").await;
                    Ok(json!({
                        "ok": true,
                        "id": job_id,
                        "triggered": true,
                        "full": full,
                        "summary": summary,
                    }))
                }
                "subscription_sweep" => {
                    let _guard = registry.begin("subscription_sweep");
                    run_post_delivery_cycle(&state).await;
                    let delivered = run_subscription_sweep(&state).await;
                    Ok(json!({
                        "ok": true,
                        "id": "subscription_sweep",
                        "triggered": true,
                        "delivered": delivered,
                    }))
                }
                "pt_keepalive" => {
                    let _guard = registry.begin("pt_keepalive");
                    let (keepalive_runs, checkin_runs) = run_pt_keepalive_sweep(&state).await;
                    Ok(json!({
                        "ok": true,
                        "id": "pt_keepalive",
                        "triggered": true,
                        "keepalive_runs": keepalive_runs,
                        "checkin_runs": checkin_runs,
                    }))
                }
                "cookie_sync" => {
                    let _guard = registry.begin("cookie_sync");
                    let synced = run_cookiecloud_sync_once(&state).await;
                    Ok(json!({
                        "ok": true,
                        "id": "cookie_sync",
                        "triggered": true,
                        "synced": synced,
                    }))
                }
                "delayed_deletions" => {
                    let _guard = registry.begin("delayed_deletions");
                    let purged = run_delayed_pending_deletions_once(&state).await?;
                    Ok(json!({
                        "ok": true,
                        "id": "delayed_deletions",
                        "triggered": true,
                        "purged": purged,
                    }))
                }
                "hexpool_sync" => {
                    let _guard = registry.begin("hexpool_sync");
                    let summary = run_hexpool_sync_once(&state).await?;
                    Ok(json!({
                        "ok": true,
                        "id": "hexpool_sync",
                        "triggered": true,
                        "summary": summary,
                    }))
                }
                other => {
                    if let Some(rest) = other.strip_prefix("strm:") {
                        let idx: usize = rest.parse().map_err(|_| {
                            HexError::NotFound(format!("invalid STRM scheduler job id: {other}"))
                        })?;
                        let cfg = state.config_snapshot();
                        let task = cfg.strm.tasks.get(idx).cloned().ok_or_else(|| {
                            HexError::NotFound(format!("STRM task #{idx} not found"))
                        })?;
                        let started = spawn_scheduled_strm_task_inner(
                            state.clone(),
                            idx,
                            task.clone(),
                            cfg.strm.clone(),
                            cfg.system.host.clone(),
                            cancel_rx.clone(),
                            Some(registry.clone()),
                            false,
                        );
                        return Ok(json!({
                            "ok": true,
                            "id": other,
                            "task_index": idx,
                            "task_name": task.name,
                            "triggered": started,
                            "already_running": !started,
                        }));
                    }
                    if let Some(rest) = other
                        .strip_prefix("organizer:")
                        .or_else(|| other.strip_prefix("organize:"))
                    {
                        let idx: usize = rest.parse().map_err(|_| {
                            HexError::NotFound(format!(
                                "invalid organizer scheduler job id: {other}"
                            ))
                        })?;
                        let cfg = state.config_snapshot();
                        let task = cfg.organizer.tasks.get(idx).cloned().ok_or_else(|| {
                            HexError::NotFound(format!("organizer task #{idx} not found"))
                        })?;
                        let started = spawn_scheduled_organizer_task_inner(
                            state.clone(),
                            idx,
                            task.clone(),
                            cfg,
                            arrival_coalescer.clone(),
                            Some(registry.clone()),
                        );
                        return Ok(json!({
                            "ok": true,
                            "id": format!("organizer:{idx}"),
                            "task_index": idx,
                            "task_name": task.name,
                            "triggered": started,
                            "already_running": !started,
                        }));
                    }
                    if let Some(rest) = other.strip_prefix("upload:") {
                        let idx: usize = rest.parse().map_err(|_| {
                            HexError::NotFound(format!("invalid upload scheduler job id: {other}"))
                        })?;
                        let cfg = state.config_snapshot();
                        let task = cfg.upload.tasks.get(idx).cloned().ok_or_else(|| {
                            HexError::NotFound(format!("upload task #{idx} not found"))
                        })?;
                        let started = spawn_scheduled_upload_task(
                            state.clone(),
                            idx,
                            task.clone(),
                            Some(registry.clone()),
                        );
                        return Ok(json!({
                            "ok": true,
                            "id": other,
                            "task_index": idx,
                            "task_name": task.name,
                            "triggered": started,
                            "already_running": !started,
                        }));
                    }
                    Err(HexError::NotFound(format!(
                        "unknown scheduler job id: {other}"
                    )))
                }
            }
        })
    }
}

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

    let job_registry = SchedulerJobRegistry::new();
    let arrival_coalescer = build_arrival_coalescer(state.clone());
    let upload_watcher_slot: Arc<Mutex<Option<UploadWatcherController>>> =
        Arc::new(Mutex::new(None));
    let emby_watcher_slot: Arc<Mutex<Option<EmbyStrmWatcher>>> = Arc::new(Mutex::new(None));

    // Mark live service loops active synchronously before spawning so status endpoints never race on boot;
    // each worker owns a `RunningFlagGuard` that resets its flag to `false` on shutdown.
    state.services.monitor.set_running(true);
    state.grace_worker.set_running(true);
    state.payment_reconciler.set_running(true);

    // Register live SchedulerBridge so `/api/tasks/scheduler` and `/api/tasks/scheduler/{id}/run`
    // can inspect and trigger built-in and dynamic scheduled jobs (P0 #24).
    state.set_scheduler_bridge(Arc::new(ServerSchedulerBridge {
        state: state.clone(),
        registry: job_registry.clone(),
        cancel_rx: combined_cancel_rx.clone(),
        arrival_coalescer: arrival_coalescer.clone(),
    }));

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
        let reg = job_registry.clone();
        tasks.push(tokio::spawn(run_cron_scheduler_loop(st, rx, coalescer, reg)));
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
        let reg = job_registry.clone();
        tasks.push(tokio::spawn(run_subscription_and_delivery_loop(st, rx, reg)));
    }

    // 6. Emby Monitor + MediaSegmentBackfillWorker + CoPlay/Sticky/Coupon/Delayed-Deletion Maintenance loop.
    {
        let st = state.clone();
        let rx = combined_cancel_rx.clone();
        let reg = job_registry.clone();
        tasks.push(tokio::spawn(run_emby_and_maintenance_loop(st, rx, reg)));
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
    registry: SchedulerJobRegistry,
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
                        let reg = registry.clone();
                        tokio::spawn(async move {
                            let _guard = reg.begin("emby_shadow_sync");
                            let _ = run_emby_shadow_sync(&st, false, "startup").await;
                        });
                    }
                }

                // 1. Scheduled STRM tasks (`cfg.strm.tasks`) — runs incremental mode when valid baseline exists (P0 #7.3)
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
                        spawn_scheduled_strm_task_inner(
                            state.clone(),
                            idx,
                            task.clone(),
                            cfg.strm.clone(),
                            cfg.system.host.clone(),
                            cancel_rx.clone(),
                            Some(registry.clone()),
                            false,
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
                        spawn_scheduled_organizer_task_inner(
                            state.clone(),
                            idx,
                            task.clone(),
                            cfg.clone(),
                            arrival_coalescer.clone(),
                            Some(registry.clone()),
                        );
                    }
                }

                // 3. Daily 08:00 115 Cookie auto sign-in
                if cfg.cookies.sign_in_enabled
                    && let Some(ref sched) = signin_sched
                    && tracker.should_fire("p115:daily_sign_in", sched, &now_local)
                {
                    let st = state.clone();
                    let reg = registry.clone();
                    tokio::spawn(async move {
                        let _guard = reg.begin("115_signin");
                        run_daily_115_sign_in(&st).await;
                    });
                }

                // 4. Emby shadow library sync (daily 04:20 full, every 30m incremental)
                if !cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty() {
                    if let Some(ref sched) = shadow_full_sched
                        && tracker.should_fire("emby:shadow_full", sched, &now_local)
                    {
                        let st = state.clone();
                        let reg = registry.clone();
                        tokio::spawn(async move {
                            let _guard = reg.begin("emby_shadow_sync");
                            let _ = run_emby_shadow_sync(&st, true, "daily_0420").await;
                        });
                    } else if let Some(ref sched) = shadow_inc_sched
                        && tracker.should_fire("emby:shadow_inc", sched, &now_local)
                    {
                        let st = state.clone();
                        let reg = registry.clone();
                        tokio::spawn(async move {
                            let _guard = reg.begin("emby_shadow_sync");
                            let _ = run_emby_shadow_sync(&st, false, "periodic_30m").await;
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
                        let reg = registry.clone();
                        tokio::spawn(async move {
                            let _guard = reg.begin("cookie_sync");
                            let _ = run_cookiecloud_sync_once(&st).await;
                        });
                    }
                }

                // 6. PT low-frequency keepalive & check-in (strictly respects `manual_only` & `auto_checkin` guardrails)
                if let Some(ref sched) = pt_keepalive_sched
                    && tracker.should_fire("pt:daily_keepalive", sched, &now_local)
                {
                    let st = state.clone();
                    let reg = registry.clone();
                    tokio::spawn(async move {
                        let _guard = reg.begin("pt_keepalive");
                        let _ = run_pt_keepalive_sweep(&st).await;
                    });
                }

                // 7. 24h SQLite 14-table cleanup + share cache prune + 115 guest watermark cleanup
                if let Some(ref sched) = cleanup_sched
                    && tracker.should_fire("system:daily_cleanup", sched, &now_local)
                {
                    let st = state.clone();
                    let reg = registry.clone();
                    tokio::spawn(async move {
                        let _guard_db = reg.begin("db_cleanup");
                        let _guard_guest = reg.begin("guest_cleanup");
                        run_daily_maintenance_cleanup(&st).await;
                    });
                }
            }
        }
    }
}

fn resolve_strm_account_key(
    state: &AppState,
    task: &StrmTaskConfig,
    driver: &dyn StorageDriver,
) -> String {
    if matches!(driver.kind(), VfsKind::P115 | VfsKind::P115Open) {
        let cookies_cfg = state.config.read().cookies.clone();
        let target_name = task.storage_name.trim();
        let matched = if !target_name.is_empty() && !target_name.eq_ignore_ascii_case("115") {
            cookies_cfg
                .main_cookies
                .iter()
                .find(|a| a.enabled && a.name.trim().eq_ignore_ascii_case(target_name))
        } else {
            cookies_cfg
                .main_cookies
                .iter()
                .find(|a| a.enabled && !a.cookie.trim().is_empty())
        };
        if let Some(acct) = matched {
            let qk = acct.quota_key();
            if !qk.trim().is_empty() {
                return qk;
            }
        }
    }
    resolve_account_key("", driver)
}

/// Execute one scheduled STRM task run:
/// - When `!force_full` and a fresh, generation-matching incremental baseline exists on a 115 driver,
///   runs incremental STRM sync via `IncrementalSyncer::poll_and_sync_account` (0 full-tree scans).
/// - Otherwise falls back cleanly to `StrmGenerator::run_task_with_options`, always passing `system_host`.
///
/// Returns `(StrmRunReport, used_incremental)`.
pub(crate) async fn execute_scheduled_strm_task(
    state: &AppState,
    idx: usize,
    task: &StrmTaskConfig,
    strm_cfg: &StrmConfig,
    system_host: &str,
    force_full: bool,
    cancel_rx: watch::Receiver<bool>,
) -> Result<(StrmRunReport, bool)> {
    let driver = resolve_storage_driver(state, &task.storage_name, &task.storage_type).ok_or_else(
        || {
            HexError::NotFound(format!(
                "storage driver unavailable ({}/{})",
                task.storage_name, task.storage_type
            ))
        },
    )?;

    let scope = binding_scope_for_strm_task(idx);
    let scoped_gen = state.store.get_binding_generation(&scope).await.unwrap_or(0);
    let effective_gen = state.strm.resolve_binding_generation(scoped_gen).await;
    let eff_system_host = if !system_host.trim().is_empty() {
        system_host.trim().to_owned()
    } else {
        state.config.read().system.host.clone()
    };
    state.strm.set_system_host(eff_system_host.clone());

    let account_key = resolve_strm_account_key(state, task, driver.as_ref());
    let scoped_key = scoped_baseline_task_key(&account_key, &task.name);

    let task_force_full = force_full
        || task
            .extra
            .get("force_full")
            .and_then(|v| v.as_bool())
            .unwrap_or(false);

    // P0 #7.3: Prefer incremental STRM sync when a fresh, generation-matching baseline exists.
    if !task_force_full && matches!(driver.kind(), VfsKind::P115 | VfsKind::P115Open) {
        let now_unix = Utc::now().timestamp();
        let baseline_opt = match load_baseline_snapshot_with_meta(&state.store, &scoped_key).await {
            Ok(Some(b)) => Some(b),
            _ => load_baseline_snapshot_with_meta(&state.store, &task.name)
                .await
                .ok()
                .flatten()
                .filter(|b| {
                    let stored = b.account_key.trim();
                    stored.is_empty()
                        || stored.eq_ignore_ascii_case(&account_key)
                        || stored.eq_ignore_ascii_case(driver.account_name())
                }),
        };

        if let Some(loaded) = baseline_opt {
            let gen_ok =
                loaded.binding_generation <= 0 || loaded.binding_generation == effective_gen;
            if gen_ok && loaded.snapshot.is_valid_for_incremental(now_unix) {
                // Ensure life-event cursor is initialized from baseline so incremental poll runs immediately.
                let has_cursor = state
                    .store
                    .get_life_event_state(&account_key)
                    .await
                    .ok()
                    .flatten()
                    .is_some_and(|s| !s.cursor.trim().is_empty());
                if !has_cursor {
                    let seed_cursor = if !loaded.snapshot.cursor.trim().is_empty() {
                        loaded.snapshot.cursor.trim().to_owned()
                    } else if loaded.snapshot.captured_at > 0 {
                        loaded.snapshot.captured_at.to_string()
                    } else {
                        now_unix.to_string()
                    };
                    let _ = state
                        .store
                        .upsert_life_event_state(&account_key, effective_gen, &seed_cursor, 0, "")
                        .await;
                }

                let target_account_name = if !task.storage_name.trim().is_empty() {
                    task.storage_name.trim().to_owned()
                } else {
                    driver.account_name().to_owned()
                };
                let target = AccountSyncTarget {
                    account_key: account_key.clone(),
                    account_name: target_account_name,
                    driver: driver.clone(),
                    binding_generation: effective_gen,
                    is_default: true,
                };
                match state
                    .incremental
                    .poll_and_sync_account(&target, strm_cfg, std::slice::from_ref(task))
                    .await
                {
                    Ok(inc_report) => {
                        let mut combined = StrmRunReport {
                            task_name: task.name.clone(),
                            ..Default::default()
                        };
                        for rep in inc_report.strm_reports {
                            combined.total_remote_files += rep.total_remote_files;
                            combined.strm_written += rep.strm_written;
                            combined.strm_unchanged += rep.strm_unchanged;
                            combined.metadata_downloaded += rep.metadata_downloaded;
                            combined.metadata_skipped += rep.metadata_skipped;
                            combined.orphans_deleted += rep.orphans_deleted;
                            combined.orphan_guard_triggered |= rep.orphan_guard_triggered;
                            combined.pickcodes_cached += rep.pickcodes_cached;
                            combined.remote_files_cached += rep.remote_files_cached;
                            combined.observed_files.extend(rep.observed_files);
                            combined.errors.extend(rep.errors);
                        }
                        return Ok((combined, !inc_report.triggered_full_fallback));
                    }
                    Err(e) => {
                        if e.is_rate_limited_or_risk() || e.is_auth() {
                            return Err(e);
                        }
                        warn!(
                            task = %task.name,
                            error = %e,
                            "scheduled incremental STRM sync failed; falling back to full scan"
                        );
                    }
                }
            }
        }
    }

    let all_output_dirs: Vec<String> = strm_cfg
        .tasks
        .iter()
        .map(|t| effective_strm_output_dir(t, strm_cfg))
        .collect();

    let opts = StrmRunOptions {
        all_output_dirs,
        cancel: Some(cancel_rx),
        account_key: Some(account_key.clone()),
        baseline_task_key: Some(scoped_key),
        system_host: eff_system_host,
        redirect_port: 0,
    };

    let report = state
        .strm
        .run_task_with_options(driver.clone(), strm_cfg, task, effective_gen, opts)
        .await?;

    // Seed life-event cursor after initial full scan so subsequent scheduled runs stay incremental.
    if matches!(driver.kind(), VfsKind::P115 | VfsKind::P115Open) {
        let has_cursor = state
            .store
            .get_life_event_state(&account_key)
            .await
            .ok()
            .flatten()
            .is_some_and(|s| !s.cursor.trim().is_empty());
        if !has_cursor {
            let seed_cursor = match driver.list_changes(0, 1).await {
                Ok(ev) if !ev.is_empty() && ev[0].id > 0 => format!("id:{}", ev[0].id),
                Ok(ev) if !ev.is_empty() && ev[0].update_time > 0 => ev[0].update_time.to_string(),
                _ => Utc::now().timestamp().to_string(),
            };
            let _ = state
                .store
                .upsert_life_event_state(&account_key, effective_gen, &seed_cursor, 0, "")
                .await;
        }
    }

    Ok((report, false))
}

#[allow(clippy::too_many_arguments)]
fn spawn_scheduled_strm_task_inner(
    state: AppState,
    idx: usize,
    task: StrmTaskConfig,
    strm_cfg: StrmConfig,
    system_host: String,
    mut shutdown_rx: watch::Receiver<bool>,
    registry: Option<SchedulerJobRegistry>,
    force_full: bool,
) -> bool {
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
            return false;
        }
    };

    tokio::spawn(async move {
        let _reg_guard = registry.as_ref().map(|r| r.begin(&task_id));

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

        let res = execute_scheduled_strm_task(
            &state,
            idx,
            &task,
            &strm_cfg,
            &system_host,
            force_full,
            merged_rx,
        )
        .await;
        let _ = done_tx.send(());
        let _ = bridge_handle.await;

        match res {
            Ok((report, used_incremental)) => {
                let mode_label = if used_incremental { "增量" } else { "全量" };
                let summary = format!(
                    "定时 STRM 任务「{}」({mode_label})完成：写入 {}、未变 {}、清理孤儿 {}",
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
                        "incremental": used_incremental,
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
    true
}

fn spawn_scheduled_organizer_task_inner(
    state: AppState,
    idx: usize,
    task: OrganizerTaskConfig,
    cfg: HexgateConfig,
    arrival_coalescer: ArrivalCoalescer,
    registry: Option<SchedulerJobRegistry>,
) -> bool {
    let task_id = format!("organize:{idx}");
    let reg_id = format!("organizer:{idx}");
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
            return false;
        }
    };

    tokio::spawn(async move {
        let _reg_guard = registry.as_ref().map(|r| r.begin(&reg_id));
        let cancel_token = state.start_organizer_cancel_token(idx);
        let _cancel_guard = OrganizerCancelGuard {
            state: state.clone(),
            task_index: idx,
        };

        // Bridge `TaskRuntimeRegistry` cancellation into the organizer `AtomicBool` token.
        let (done_tx, done_rx) = tokio::sync::oneshot::channel::<()>();
        let mut rt_cancel = handle.cancel_token();
        let cancel_for_bridge = cancel_token.clone();
        let bridge_handle = tokio::spawn(async move {
            tokio::select! {
                _ = done_rx => {}
                _ = rt_cancel.cancelled() => {
                    cancel_for_bridge.store(true, Ordering::SeqCst);
                }
            }
        });

        let tmdb_client = state
            .shared_tmdb_client()
            .unwrap_or_else(|| Arc::new(state.tmdb_client()));
        let douban_client = state.shared_douban_client();

        if task.task_type.trim().eq_ignore_ascii_case("local") {
            let local_org = LocalOrganizer::new(
                state.store.clone(),
                state.events.clone(),
                tmdb_client,
                douban_client,
            );
            let opts = LocalOrganizerOptions {
                cancel: Some(cancel_token.clone()),
                ..LocalOrganizerOptions::default()
            };
            let run_res = local_org
                .run_task(idx, &task, &cfg.movie, &cfg.tv, None, &opts)
                .await;
            let _ = done_tx.send(());
            let _ = bridge_handle.await;

            match run_res {
                Ok(rep) => {
                    if rep.cancelled || cancel_token.load(Ordering::Acquire) {
                        handle.mark_cancelled("定时本地整理任务已取消");
                        state.emit_system_log(
                            "warn",
                            "organizer",
                            format!("定时本地整理「{}」已取消", display_name),
                            None,
                        );
                        return;
                    }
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
            let _ = done_tx.send(());
            let _ = bridge_handle.await;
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
        .with_tmdb_client(tmdb_client)
        .with_douban_client(douban_client);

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
            cancel: Some(cancel_token.clone()),
            ..Default::default()
        };

        let run_res = engine
            .organize_with_options(
                driver,
                &display_name,
                &task.source_path,
                task.dry_run,
                run_opts,
            )
            .await;
        let _ = done_tx.send(());
        let _ = bridge_handle.await;

        match run_res {
            Ok(rep) => {
                if rep.cancelled || cancel_token.load(Ordering::Acquire) {
                    handle.mark_cancelled("定时整理任务已取消");
                    state.emit_system_log(
                        "warn",
                        "organizer",
                        format!("定时整理任务「{}」已取消", display_name),
                        None,
                    );
                    return;
                }
                let summary = format!(
                    "定时整理任务「{}」完成：成功 {}、跳过 {}、待人工复核 {}、失败 {}",
                    display_name, rep.succeeded, rep.skipped, rep.needs_review, rep.failed
                );
                handle.complete(&summary);

                if !rep.dry_run && rep.succeeded > 0 {
                    let arrivals = build_arrivals_from_organize_report(&rep);
                    arrival_coalescer.add(&arrivals);
                    if task.auto_generate_strm && !rep.strm_paths.is_empty() {
                        let strm_indexes = [task.strm_task_index];
                        let (reports, local_strms) = run_targeted_strm_for_paths(
                            &state,
                            &strm_indexes,
                            &task.driver_name,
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
    true
}

fn spawn_scheduled_upload_task(
    state: AppState,
    idx: usize,
    task: UploadTaskConfig,
    registry: Option<SchedulerJobRegistry>,
) -> bool {
    let task_id = format!("upload:{idx}");
    let display_name = if task.name.trim().is_empty() {
        format!("Upload #{idx}")
    } else {
        task.name.clone()
    };
    let handle = match state
        .runtime_tasks
        .start(&task_id, TaskKind::Upload, &display_name, Some(idx))
    {
        Ok(h) => h,
        Err(_) => {
            debug!(task_id = %task_id, "skipping upload task trigger: already running");
            return false;
        }
    };

    tokio::spawn(async move {
        let _reg_guard = registry.as_ref().map(|r| r.begin(&task_id));
        let drv_name = task.effective_driver_name();
        let Some(driver) = resolve_storage_driver(&state, drv_name, "115") else {
            let msg = format!("上传任务「{}」跳过：无可用存储驱动", display_name);
            handle.fail(&msg);
            state.emit_system_log("warn", "upload", msg, None);
            return;
        };
        let opts = UploadRunOptions {
            task_index: Some(idx),
            ..UploadRunOptions::default()
        };
        match state
            .upload
            .run_task_with_options(driver, &task, 0, opts)
            .await
        {
            Ok(sum) => {
                let summary = format!(
                    "上传任务「{}」完成：秒传 {}、直传 {}、跳过 {}、失败 {}",
                    display_name,
                    sum.uploaded_rapid,
                    sum.uploaded_oss,
                    sum.skipped_existing,
                    sum.failed
                );
                handle.complete(&summary);
                state.emit_system_log("info", "upload", summary, Some(json!(sum)));
                state.emit_topic_event(
                    "downloads",
                    json!({
                        "upload_task": display_name,
                        "uploaded": sum.uploaded_rapid + sum.uploaded_oss,
                    }),
                );
            }
            Err(e) => {
                let msg = format!("上传任务「{}」失败: {e}", display_name);
                handle.fail(&msg);
                state.emit_system_log("error", "upload", msg, None);
            }
        }
    });
    true
}

/// Execute daily 08:00 115 automatic points sign-in across enabled Cookie accounts (deduped by UID).
pub(crate) async fn run_daily_115_sign_in(state: &AppState) {
    let _ = run_115_sign_in_inner(state, false).await;
}

async fn run_115_sign_in_inner(state: &AppState, force: bool) -> (usize, usize, usize) {
    let cookies_cfg = state.config.read().cookies.clone();
    if !force && !cookies_cfg.sign_in_enabled {
        return (0, 0, 0);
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

    let attempted = targets.len();
    let mut succeeded = 0usize;
    let mut failed = 0usize;

    for (label, qk, driver) in targets {
        match driver.points_sign_in().await {
            Ok(val) => {
                succeeded += 1;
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
                failed += 1;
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
    (attempted, succeeded, failed)
}

async fn run_emby_shadow_sync(state: &AppState, full: bool, trigger: &str) -> Value {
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
            json!(sum)
        }
        Err(e) => {
            warn!(trigger, full, error = %e, "Emby shadow library sync failed");
            json!({ "error": e.to_string(), "full": full })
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

async fn run_cookiecloud_sync_once(state: &AppState) -> bool {
    let (sync_cfg, proxy) = {
        let cfg = state.config.read();
        let Some(sc) = effective_cookiecloud_config(&cfg) else {
            return false;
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
            return false;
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
            return true;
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
                return true;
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
                return false;
            }
        }
    }
    false
}

fn plugin_extra_bool(inst: &PluginInstanceConfig, key: &str, default: bool) -> bool {
    inst.extra
        .get(key)
        .and_then(|v| {
            v.as_bool()
                .or_else(|| v.as_i64().map(|n| n != 0))
                .or_else(|| match v.as_str()?.trim().to_ascii_lowercase().as_str() {
                    "true" | "1" | "yes" | "on" => Some(true),
                    "false" | "0" | "no" | "off" => Some(false),
                    _ => None,
                })
        })
        .unwrap_or(default)
}

/// Evaluate whether scheduled PT keepalive should run for `inst` (`keepalive_enabled` defaults true,
/// while `manual_only` sites are strictly excluded).
pub(crate) fn should_run_pt_keepalive(inst: &PluginInstanceConfig, mode: &str) -> bool {
    if mode.trim().eq_ignore_ascii_case("manual_only") {
        return false;
    }
    plugin_extra_bool(inst, "keepalive_enabled", true)
}

/// Evaluate whether scheduled PT auto check-in should run for `inst` (P0 #28):
/// `auto_checkin` defaults to `false`, and `manual_only` or unsupported sites are strictly excluded.
pub(crate) fn should_run_pt_auto_checkin(
    inst: &PluginInstanceConfig,
    checkin_supported: bool,
    mode: &str,
) -> bool {
    if !checkin_supported || mode.trim().eq_ignore_ascii_case("manual_only") {
        return false;
    }
    plugin_extra_bool(inst, "auto_checkin", false)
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
        auto_confirm_announcement: plugin_extra_bool(inst, "auto_confirm_announcement", true),
        user_agent: extra_str("user_agent"),
        proxy_url: effective_proxy,
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state_dir.to_path_buf()),
        site_config_yaml: extra_str("site_config_yaml"),
    };
    PtSource::from_config(cfg).ok()
}

pub(crate) async fn run_pt_keepalive_sweep(state: &AppState) -> (usize, usize) {
    let (instances, proxy) = {
        let cfg = state.config.read();
        let p = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());
        (cfg.plugins.instances.clone(), p)
    };
    let state_dir = state.data_dir().join("plugins").join("state");
    let mut keepalive_runs = 0usize;
    let mut checkin_runs = 0usize;

    for inst in instances
        .iter()
        .filter(|i| i.enabled && i.plugin_type.trim().eq_ignore_ascii_case("pt"))
    {
        let Some(pt_src) = build_pt_source_from_instance(inst, &state_dir, proxy.as_deref()) else {
            continue;
        };
        let preset_mode = pt_src.preset().effective_keepalive_mode();
        let preset_checkin_supported = pt_src.preset().supports_checkin();
        let want_keepalive = should_run_pt_keepalive(inst, preset_mode);
        let want_checkin = should_run_pt_auto_checkin(inst, preset_checkin_supported, preset_mode);

        if !want_keepalive && !want_checkin {
            debug!(
                site = %pt_src.preset().id,
                mode = %preset_mode,
                "PT site skipped: both keepalive_enabled and auto_checkin disabled or manual_only"
            );
            continue;
        }

        let mut checkin_allowed_after_keepalive = want_checkin;
        if want_keepalive {
            let keepalive_res = state.pt_keepalive.run_keepalive(&pt_src).await;
            if keepalive_res.skipped {
                debug!(
                    site = %keepalive_res.site_id,
                    mode = %keepalive_res.mode,
                    "PT keepalive skipped by guardrail"
                );
                continue;
            }
            keepalive_runs += 1;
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
                format!(
                    "PT 站点「{}」保活完成：{}",
                    keepalive_res.site_id, keepalive_res.message
                ),
                Some(json!(keepalive_res)),
            );
            checkin_allowed_after_keepalive = should_run_pt_auto_checkin(
                inst,
                keepalive_res.checkin_supported,
                &keepalive_res.mode,
            );
        }

        // P0 #28: Execute attendance check-in ONLY when `auto_checkin == true`, supported, and NOT `manual_only`.
        if checkin_allowed_after_keepalive {
            let checkin_res = state.pt_keepalive.run_checkin(&pt_src).await;
            checkin_runs += 1;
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
    (keepalive_runs, checkin_runs)
}

async fn run_db_and_share_cache_cleanup(state: &AppState) -> Result<(u64, u64, u64)> {
    let report = state.store.run_cleanup().await?;
    state.emit_system_log(
        "info",
        "system",
        format!("每日数据库清理完成：共清理 {} 条历史记录", report.total_deleted),
        Some(json!(report)),
    );

    let share_cache = ShareCacheManager::new(state.store.clone());
    let (lists, skips) = share_cache.prune_expired().await.unwrap_or((0, 0));
    if lists > 0 || skips > 0 {
        debug!(lists, skips, "pruned expired subscription share caches");
    }
    Ok((report.total_deleted, lists, skips))
}

async fn run_guest_watermark_cleanup(state: &AppState, force: bool) -> Value {
    let cookies_cfg = state.config.read().cookies.clone();
    let any_guest_enabled = cookies_cfg.guest_cleanup_enabled
        || cookies_cfg
            .guest_cookies
            .iter()
            .any(|g| g.enabled && g.guest_cleanup_enabled);
    if !force && !any_guest_enabled {
        return json!({ "skipped": true, "accounts_checked": 0 });
    }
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
        enabled: force || cookies_cfg.guest_cleanup_enabled,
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
    json!(rep)
}

async fn run_hexpool_sync_once(state: &AppState) -> Result<Value> {
    let enabled_rows = state.services.hexpool.browse_published("", 500).await?;
    let hp_cfg = state.config.read().hexpool.clone();
    if hp_cfg.pool_url.trim().is_empty() || hp_cfg.node_token.trim().is_empty() {
        return Ok(json!({
            "published": enabled_rows.len(),
            "remote_synced": false,
            "message": "gateway not configured; local index ready",
        }));
    }
    let gateway = HexPoolGatewayClient::from_config(&hp_cfg);
    let meta: Vec<ResourceMetadata> = enabled_rows.iter().map(ResourceMetadata::from).collect();
    let resp = gateway.publish_batch(&meta).await?;
    state.emit_system_log(
        "info",
        "hexpool",
        format!(
            "HexPool 共享索引同步完成：本地 {} 条、远端更新 {}、跳过 {}",
            enabled_rows.len(),
            resp.upserted,
            resp.skipped
        ),
        Some(json!({
            "published": enabled_rows.len(),
            "upserted": resp.upserted,
            "skipped": resp.skipped,
        })),
    );
    Ok(json!({
        "published": enabled_rows.len(),
        "remote_synced": true,
        "upserted": resp.upserted,
        "skipped": resp.skipped,
    }))
}

async fn run_daily_maintenance_cleanup(state: &AppState) {
    if let Err(e) = run_db_and_share_cache_cleanup(state).await {
        state.emit_system_log("error", "system", format!("每日数据库清理失败: {e}"), None);
    }
    let _ = run_guest_watermark_cleanup(state, false).await;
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

fn is_115_driver_name(state: &AppState, name: &str) -> bool {
    let trimmed = name.trim();
    trimmed.is_empty()
        || trimmed.eq_ignore_ascii_case("115")
        || trimmed.eq_ignore_ascii_case("p115")
        || trimmed.eq_ignore_ascii_case("dual115")
        || state.pool115.driver_by_name(trimmed).is_some()
}

fn strm_task_matches_driver(state: &AppState, task: &StrmTaskConfig, driver_hint: &str) -> bool {
    let hint = driver_hint.trim();
    let task_drv = if !task.storage_name.trim().is_empty() {
        task.storage_name.trim()
    } else {
        task.storage_type.trim()
    };
    let hint_is_generic_115 = hint.is_empty()
        || hint.eq_ignore_ascii_case("115")
        || hint.eq_ignore_ascii_case("p115")
        || hint.eq_ignore_ascii_case("dual115");
    let task_is_generic_115 = task_drv.is_empty()
        || task_drv.eq_ignore_ascii_case("115")
        || task_drv.eq_ignore_ascii_case("p115")
        || task_drv.eq_ignore_ascii_case("dual115");

    if hint_is_generic_115 {
        return is_115_driver_name(state, task_drv);
    }
    if task_is_generic_115 {
        return is_115_driver_name(state, hint);
    }
    task_drv.eq_ignore_ascii_case(hint)
}

fn path_under_cloud_root(path: &str, root: &str) -> bool {
    let norm_path = normalize_cloud_path(path);
    let norm_root = normalize_cloud_path(root);
    if norm_root == "/" {
        return true;
    }
    norm_path == norm_root || norm_path.starts_with(&format!("{norm_root}/"))
}

/// Resolve matching STRM task indices for targeted post-organize / post-upload refresh.
/// - Non-negative indices (`>= 0`) explicitly select those enabled STRM tasks.
/// - Empty or negative (`-1`) indices auto-match by driver name + remote path prefix,
///   falling back to all enabled STRM tasks on the matching driver when none exact-match.
pub(crate) fn resolve_matching_strm_task_indexes(
    state: &AppState,
    strm_cfg: &StrmConfig,
    requested_indexes: &[i64],
    driver_hint: &str,
    remote_paths: &[String],
) -> Vec<usize> {
    let mut target_indexes: Vec<usize> = requested_indexes
        .iter()
        .filter_map(|&i| usize::try_from(i).ok())
        .filter(|&i| strm_cfg.tasks.get(i).is_some_and(|t| t.enabled && !t.path.trim().is_empty()))
        .collect();

    let wants_auto = requested_indexes.is_empty() || requested_indexes.iter().any(|&i| i < 0);
    if wants_auto && target_indexes.is_empty() {
        // 1. Prefer exact driver + remote path prefix matches
        let mut driver_matched_all: Vec<usize> = Vec::new();
        for (idx, t) in strm_cfg.tasks.iter().enumerate() {
            if !t.enabled || t.path.trim().is_empty() {
                continue;
            }
            if !strm_task_matches_driver(state, t, driver_hint) {
                continue;
            }
            driver_matched_all.push(idx);
            let matches_any = remote_paths
                .iter()
                .any(|p| path_under_cloud_root(p, &t.path));
            if matches_any {
                target_indexes.push(idx);
            }
        }
        // 2. Fall back to all enabled STRM tasks on the matching driver if no prefix exact-matched
        if target_indexes.is_empty() {
            target_indexes.extend(driver_matched_all);
        }
        // 3. Last resort when driver_hint is empty and non-115 tasks match path prefix
        if target_indexes.is_empty() && driver_hint.trim().is_empty() {
            for (idx, t) in strm_cfg.tasks.iter().enumerate() {
                if !t.enabled || t.path.trim().is_empty() {
                    continue;
                }
                if remote_paths.iter().any(|p| path_under_cloud_root(p, &t.path)) {
                    target_indexes.push(idx);
                }
            }
        }
    }

    target_indexes.sort_unstable();
    target_indexes.dedup();
    target_indexes
}

/// Run targeted per-path STRM generation ONLY (NEVER triggers full cloud tree rescan!).
async fn run_targeted_strm_for_paths(
    state: &AppState,
    requested_indexes: &[i64],
    driver_hint: &str,
    organized_paths: &[String],
) -> (Vec<StrmRunReport>, Vec<String>) {
    if organized_paths.is_empty() {
        return (Vec::new(), Vec::new());
    }

    let (strm_cfg, system_host) = {
        let cfg = state.config.read();
        (cfg.strm.clone(), cfg.system.host.clone())
    };
    let target_indexes = resolve_matching_strm_task_indexes(
        state,
        &strm_cfg,
        requested_indexes,
        driver_hint,
        organized_paths,
    );

    let mut reports = Vec::new();
    let mut created_local_strms = Vec::new();
    let mut seen_local = HashSet::new();

    for idx in target_indexes {
        let Some(task) = strm_cfg.tasks.get(idx) else {
            continue;
        };
        let preferred_drv = if !task.storage_name.trim().is_empty() {
            task.storage_name.as_str()
        } else {
            driver_hint
        };
        let Some(driver) = resolve_storage_driver(state, preferred_drv, &task.storage_type) else {
            warn!(task = %task.name, "targeted STRM skipped: storage driver unavailable");
            continue;
        };
        let scope = binding_scope_for_strm_task(idx);
        let binding_gen = state.store.get_binding_generation(&scope).await.unwrap_or(0);
        let opts = StrmRunOptions {
            system_host: system_host.clone(),
            redirect_port: 0,
            ..Default::default()
        };
        match state
            .strm
            .apply_targeted_paths_with_options(
                driver,
                &strm_cfg,
                task,
                organized_paths,
                binding_gen,
                opts,
            )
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

        let (cancel_token, _cancel_guard) = if resolved_task_idx >= 0 {
            let tidx = resolved_task_idx as usize;
            (
                state.start_organizer_cancel_token(tidx),
                Some(OrganizerCancelGuard {
                    state: state.clone(),
                    task_index: tidx,
                }),
            )
        } else {
            (Arc::new(AtomicBool::new(false)), None)
        };
        let tmdb_client = state
            .shared_tmdb_client()
            .unwrap_or_else(|| Arc::new(state.tmdb_client()));
        let douban_client = state.shared_douban_client();

        let is_local_task = task_opt.is_some_and(|t| t.task_type.trim().eq_ignore_ascii_case("local"));
        if is_local_task {
            let task = task_opt.expect("checked is_some");
            let local_org = LocalOrganizer::new(
                state.store.clone(),
                state.events.clone(),
                tmdb_client,
                douban_client,
            );
            let opts = LocalOrganizerOptions {
                overwrite_existing: job.overwrite_existing,
                cancel: Some(cancel_token.clone()),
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
                    if rep.cancelled || cancel_token.load(Ordering::Acquire) {
                        let _ = state
                            .store
                            .update_media_pipeline_job_state(
                                job.id,
                                "organize",
                                "cancelled",
                                "整理任务已取消",
                                false,
                            )
                            .await;
                        return;
                    }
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
            .with_tmdb_client(tmdb_client)
            .with_douban_client(douban_client);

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
                cancel: Some(cancel_token.clone()),
                ..Default::default()
            };

            match engine
                .organize_with_options(driver, &task_name, &source_dir, task_dry_run, run_opts)
                .await
            {
                Ok(rep) => {
                    if rep.cancelled || cancel_token.load(Ordering::Acquire) {
                        let _ = state
                            .store
                            .update_media_pipeline_job_state(
                                job.id,
                                "organize",
                                "cancelled",
                                "整理任务已取消",
                                false,
                            )
                            .await;
                        return;
                    }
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

        let mut indexes: Vec<i64> =
            serde_json::from_str(&job.strm_task_indexes_json).unwrap_or_default();
        if indexes.is_empty()
            && let Some(t) = task_opt
            && t.auto_generate_strm
        {
            indexes.push(t.strm_task_index);
        }

        if !merged_paths.is_empty() {
            let driver_hint = task_opt.map(|t| t.driver_name.as_str()).unwrap_or("");
            let (reps, local_strms) =
                run_targeted_strm_for_paths(state, &indexes, driver_hint, &merged_paths).await;
            strm_reports = reps;
            created_local_strms = local_strms;
        }
    }

    // -------------------------------------------------------------------------
    // Stage 3: Emby Incremental Notification (container path mapping) + Lux
    // -------------------------------------------------------------------------
    notify_emby_and_lux_targeted(state, &created_local_strms, &strm_reports).await;

    // -------------------------------------------------------------------------
    // Stage 4: Coalesced Arrival Notification + SSE + System Logs + Succeeded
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

    // P0 #7.10: Use Go-compatible terminal status `"succeeded"` (legacy `"done"` still recognized in recovery/status checks).
    let _ = state
        .store
        .update_media_pipeline_job_state(job.id, "completed", "succeeded", "", false)
        .await;

    // When a subscription-linked pipeline job finishes, reconcile the subscription with Emby shadow & organizer records.
    if job.subscription_id > 0
        && let Err(e) = state
            .subscription
            .reconcile_subscription_with_shadow(job.subscription_id)
            .await
    {
        warn!(
            subscription_id = job.subscription_id,
            pipeline_job_id = job.id,
            error = %e,
            "post-pipeline reconcile_subscription_with_shadow failed"
        );
    }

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
            "status": "succeeded",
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
                                        task.effective_driver_name(),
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
            let (cached_file_id, size_bytes) = cached
                .map(|c| (c.file_id, c.size))
                .unwrap_or_else(|| (String::new(), 0));
            let remote_file_id = if !req.old_remote_file_id.trim().is_empty() {
                req.old_remote_file_id.trim().to_owned()
            } else {
                cached_file_id
            };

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
///
/// Closed-loop flow (P0 #30):
/// 1. Recover genuinely stuck deliveries (`PostDeliveryOrchestrator::recover_stuck_deliveries`,
///    protecting active attempts and non-terminal pipeline jobs).
/// 2. Sweep pinned cloud shares across active subscriptions (`PinnedShareWatcher::watch_all_active_subscriptions`).
/// 3. Reconcile each due subscription against Emby shadow library (`reconcile_subscription_with_shadow`,
///    covering both movies and TV via `StoreEmbyShadowLookup`) BEFORE evaluating gaps/candidates.
/// 4. Scan multi-part follow-up windows and dispatch source candidates via `execute_subscription_dispatch`.
pub(crate) async fn run_subscription_sweep(state: &AppState) -> usize {
    let sub_cfg = state.config.read().subscription.clone();
    if !sub_cfg.enabled {
        return 0;
    }

    let now = Utc::now();

    // 1. Recover genuinely stuck deliveries (safe against active attempts & non-terminal pipelines).
    let orchestrator = PostDeliveryOrchestrator::new(state.store.clone(), sub_cfg.clone());
    match orchestrator
        .recover_stuck_deliveries(DEFAULT_STUCK_DELIVERY_MINS, now)
        .await
    {
        Ok(rep)
            if rep.expired_claims_released > 0
                || rep.stuck_attempts_recovered > 0
                || rep.orphaned_grabbed_recovered > 0 =>
        {
            state.emit_system_log(
                "warn",
                "subscription",
                format!(
                    "订阅巡检卡死恢复：释放过期占坑 {}、回收卡死尝试 {}、重置孤儿单元 {}",
                    rep.expired_claims_released,
                    rep.stuck_attempts_recovered,
                    rep.orphaned_grabbed_recovered
                ),
                Some(json!(rep)),
            );
        }
        Ok(_) => {}
        Err(e) => warn!(error = %e, "subscription sweep recover_stuck_deliveries failed"),
    }

    // 2. Progress pinned cloud shares across all active subscriptions.
    let watcher = PinnedShareWatcher::new(state.store.clone());
    let fetcher = ServerShareListFetcher {
        state: state.clone(),
    };
    let transfer = ServerShareTransferBackend {
        state: state.clone(),
    };
    match watcher
        .watch_all_active_subscriptions(&fetcher, &transfer, false, now)
        .await
    {
        Ok(reports) => {
            for rep in reports
                .into_iter()
                .filter(|r| r.transferred_units > 0 || r.expired_shares > 0)
            {
                state.emit_system_log(
                    "info",
                    "subscription",
                    format!(
                        "订阅 #{} 固定分享追踪：转存 {} 单元、失效 {} 条",
                        rep.subscription_id, rep.transferred_units, rep.expired_shares
                    ),
                    Some(json!(rep)),
                );
                state.emit_topic_event("subscriptions", json!({ "pinned_share_watch": rep }));
            }
        }
        Err(e) => warn!(error = %e, "subscription sweep watch_all_active_subscriptions failed"),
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
    let part_opts = PartFollowupOptions::default();
    let mut total_delivered = 0usize;

    for sub in subs.into_iter().filter(|s| s.status == "active") {
        if !due_ids.is_empty() && !due_ids.contains(&sub.id) {
            continue;
        }

        // 3. Reconcile against Emby shadow (movies & TV via StoreEmbyShadowLookup) BEFORE gap/candidate eval.
        if let Err(e) = state
            .subscription
            .reconcile_subscription_with_shadow(sub.id)
            .await
        {
            warn!(
                subscription_id = sub.id,
                error = %e,
                "subscription sweep reconcile_subscription_with_shadow failed"
            );
        }

        // Check variety/multi-part follow-up plans for already-fulfilled units with open windows.
        if let Ok(plans) = watcher
            .scan_part_followup_for_subscription(sub.id, &[], &part_opts, now)
            .await
            && !plans.is_empty()
        {
            debug!(
                subscription_id = sub.id,
                part_plans = plans.len(),
                "subscription sweep detected pending multi-part follow-up candidates"
            );
            state.emit_topic_event(
                "subscriptions",
                json!({
                    "subscription_id": sub.id,
                    "part_followup_plans": plans.len(),
                }),
            );
        }

        if sources.is_empty() {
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
    let watcher = PinnedShareWatcher::new(state.store.clone());
    let fetcher = ServerShareListFetcher {
        state: state.clone(),
    };
    let transfer = ServerShareTransferBackend {
        state: state.clone(),
    };
    let now = Utc::now();

    match watcher
        .watch_all_active_subscriptions(&fetcher, &transfer, false, now)
        .await
    {
        Ok(reports) => {
            let part_opts = PartFollowupOptions::default();
            for rep in reports {
                if rep.transferred_units > 0 || rep.expired_shares > 0 {
                    state.emit_system_log(
                        "info",
                        "subscription",
                        format!(
                            "订阅 #{} 固定分享追踪：转存 {} 单元、失效 {} 条",
                            rep.subscription_id, rep.transferred_units, rep.expired_shares
                        ),
                        Some(json!(rep)),
                    );
                    state.emit_topic_event("subscriptions", json!({ "pinned_share_watch": rep }));
                }
                if let Ok(plans) = watcher
                    .scan_part_followup_for_subscription(rep.subscription_id, &[], &part_opts, now)
                    .await
                    && !plans.is_empty()
                {
                    state.emit_topic_event(
                        "subscriptions",
                        json!({
                            "subscription_id": rep.subscription_id,
                            "part_followup_plans": plans.len(),
                        }),
                    );
                }
            }
        }
        Err(e) => {
            warn!(error = %e, "pinned share watch_all_active_subscriptions failed");
        }
    }
}

#[derive(Debug, Clone)]
struct DownloadWatchState {
    incomplete: bool,
    handled: bool,
    last_seen: Instant,
}

/// In-memory state-transition tracker matching Go `downloadCompleteOrganizerMonitor`:
/// prevents historical already-completed torrents from firing en masse at startup while ensuring
/// every `incomplete -> complete` transition (or freshly completed Hexgate-tagged torrent) triggers once.
#[derive(Debug, Default)]
pub(crate) struct DownloaderCompletionTracker {
    states: HashMap<String, DownloadWatchState>,
}

impl DownloaderCompletionTracker {
    pub(crate) fn new() -> Self {
        Self::default()
    }

    pub(crate) fn observe(
        &mut self,
        key: &str,
        completed: bool,
        completed_recently: bool,
        now: Instant,
    ) -> bool {
        if let Some(st) = self.states.get_mut(key) {
            st.last_seen = now;
            if st.handled {
                return false;
            }
            if !completed {
                st.incomplete = true;
                return false;
            }
            // Transitioned from incomplete -> complete (or previously seen complete but unhandled)
            return true;
        }
        if !completed {
            self.states.insert(
                key.to_owned(),
                DownloadWatchState {
                    incomplete: true,
                    handled: false,
                    last_seen: now,
                },
            );
            return false;
        }
        // First observation and already complete: trigger only if recently completed so boot
        // does not endlessly re-organize historical seeding torrents.
        if completed_recently {
            self.states.insert(
                key.to_owned(),
                DownloadWatchState {
                    incomplete: false,
                    handled: false,
                    last_seen: now,
                },
            );
            true
        } else {
            self.states.insert(
                key.to_owned(),
                DownloadWatchState {
                    incomplete: false,
                    handled: true,
                    last_seen: now,
                },
            );
            false
        }
    }

    pub(crate) fn mark_handled(&mut self, key: &str, now: Instant) {
        self.states.insert(
            key.to_owned(),
            DownloadWatchState {
                incomplete: false,
                handled: true,
                last_seen: now,
            },
        );
    }

    pub(crate) fn prune(&mut self, dl_prefix: &str, live_keys: &HashSet<String>, now: Instant) {
        let prefix = format!("{}:", dl_prefix.trim().to_ascii_lowercase());
        self.states.retain(|k, st| {
            if k.starts_with(&prefix) && !live_keys.contains(k) {
                return false;
            }
            now.saturating_duration_since(st.last_seen) < DOWNLOAD_COMPLETE_STATE_TTL
        });
    }
}

fn torrent_has_hexgate_tag(tags: &[String], category: &str) -> bool {
    if category
        .trim()
        .eq_ignore_ascii_case(DOWNLOAD_COMPLETE_HEXGATE_TAG)
    {
        return true;
    }
    tags.iter().any(|t| {
        t.split(',')
            .any(|seg| seg.trim().eq_ignore_ascii_case(DOWNLOAD_COMPLETE_HEXGATE_TAG))
    })
}

fn match_local_organizer_task_for_paths<'a>(
    cfg: &'a HexgateConfig,
    mapped_content_path: &str,
    mapped_save_path: &str,
) -> Option<(usize, &'a OrganizerTaskConfig)> {
    let candidates = [mapped_content_path.trim(), mapped_save_path.trim()];
    for (idx, task) in cfg.organizer.tasks.iter().enumerate() {
        if !task.enabled || !task.task_type.trim().eq_ignore_ascii_case("local") {
            continue;
        }
        let sp = task.source_path.trim().replace('\\', "/");
        let sp = sp.trim_end_matches('/');
        if sp.is_empty() {
            continue;
        }
        for cand in candidates {
            if cand.is_empty() {
                continue;
            }
            let c_norm = cand.replace('\\', "/");
            let c_trim = c_norm.trim_end_matches('/');
            if c_trim == sp || c_trim.starts_with(&format!("{sp}/")) {
                return Some((idx, task));
            }
        }
    }
    None
}

/// Monitor standalone (non-subscription) completed downloader tasks and hand them off to
/// matching local organizer tasks via `MediaPipelineJob` automatically (P0 #7.11).
///
/// Honors `"Hexgate"` tag/category WITHOUT requiring `subscription.auto_organize` to be enabled,
/// while still supporting untagged completed torrents when `subscription.auto_organize` is `true`,
/// and protects against duplicate re-organization via state-transition tracking + persisted markers.
pub(crate) async fn poll_standalone_completed_downloads_with_tracker(
    state: &AppState,
    tracker: &mut DownloaderCompletionTracker,
) -> usize {
    let cfg = state.config_snapshot();
    if state.downloaders.is_empty() {
        return 0;
    }
    let has_local_org_task = cfg.organizer.tasks.iter().any(|t| {
        t.enabled
            && t.task_type.trim().eq_ignore_ascii_case("local")
            && !t.source_path.trim().is_empty()
    });
    if !has_local_org_task {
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
    let now_inst = Instant::now();
    let now_unix = Utc::now().timestamp();
    let mut handed_off = 0usize;

    for (dl_id, dl) in downloaders {
        let Ok(tasks) = dl.list_tasks().await else {
            continue;
        };
        let dl_id_lower = dl_id.trim().to_ascii_lowercase();
        let mut live_keys = HashSet::new();

        for task in tasks {
            let raw_hash = if !task.info_hash.trim().is_empty() {
                task.info_hash.trim()
            } else {
                task.hash.trim()
            };
            let hash_lower = raw_hash.to_ascii_lowercase();
            if hash_lower.is_empty() || sub_owned_hashes.contains(&hash_lower) {
                continue;
            }

            let is_hexgate_tagged = torrent_has_hexgate_tag(&task.tags, &task.category);
            if !is_hexgate_tagged && !cfg.subscription.auto_organize {
                continue;
            }

            let watch_key = format!("{dl_id_lower}:{hash_lower}");
            live_keys.insert(watch_key.clone());

            let completed = task.progress >= 0.999
                || task.state.eq_ignore_ascii_case("seeding")
                || task.state.eq_ignore_ascii_case("completed");
            let completed_recently = task.completed_at > 0
                && now_unix.saturating_sub(task.completed_at) <= DOWNLOAD_COMPLETE_RECENT_WINDOW_SECS;

            if !tracker.observe(&watch_key, completed, completed_recently, now_inst) {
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
                tracker.mark_handled(&watch_key, now_inst);
                continue;
            }

            let mapped_save = map_downloader_remote_path(&dl_id, &task.save_path, mappings);
            let mapped_content = map_downloader_remote_path(&dl_id, &task.content_path, mappings);
            let valid_local = (!mapped_content.is_empty() && Path::new(&mapped_content).exists())
                || (!mapped_save.is_empty() && Path::new(&mapped_save).is_dir());
            if !valid_local {
                continue;
            }

            let Some((org_idx, org_task)) =
                match_local_organizer_task_for_paths(&cfg, &mapped_content, &mapped_save)
            else {
                continue;
            };

            let strm_json = if org_task.auto_generate_strm {
                serde_json::to_string(&[org_task.strm_task_index]).unwrap_or_else(|_| "[]".into())
            } else {
                "[]".into()
            };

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
                strm_task_indexes_json: strm_json,
                auto_organize: true,
                auto_generate_strm: org_task.auto_generate_strm || cfg.subscription.auto_strm,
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
                tracker.mark_handled(&watch_key, now_inst);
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
                        "下载任务「{}」完成，已自动投递整理流水线 #{}",
                        task.name, job_id
                    ),
                    None,
                );
                handed_off += 1;
            }
        }

        tracker.prune(&dl_id_lower, &live_keys, now_inst);
    }
    handed_off
}

async fn run_subscription_and_delivery_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
    registry: SchedulerJobRegistry,
) {
    let mut last_sub_sweep = Instant::now();
    let mut last_share_watch = Instant::now();
    let mut dl_tracker = DownloaderCompletionTracker::new();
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

                // 2. Standalone / Hexgate-tagged completed download auto-organize monitor
                let standalone =
                    poll_standalone_completed_downloads_with_tracker(&state, &mut dl_tracker).await;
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
                    let _guard = registry.begin("subscription_sweep");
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

fn is_emby_delete_source(source: &str) -> bool {
    let s = source.trim().to_ascii_lowercase();
    s == "emby" || s.starts_with("emby_") || s.starts_with("emby-")
}

fn resolve_local_strm_paths_for_deletion(
    strm_cfg: &StrmConfig,
    driver_name: &str,
    remote_path: &str,
    explicit_local_path: &str,
) -> Vec<PathBuf> {
    let mut out = Vec::new();
    let mut seen = HashSet::new();
    let mut push_unique = |p: PathBuf| {
        let key = p.to_string_lossy().into_owned();
        if !key.trim().is_empty() && seen.insert(key) {
            out.push(p);
        }
    };

    for part in explicit_local_path.split('|') {
        let trimmed = part.trim();
        if !trimmed.is_empty() {
            push_unique(PathBuf::from(trimmed));
        }
    }

    let norm_remote = normalize_cloud_path(remote_path);
    if !norm_remote.is_empty() && norm_remote != "/" {
        for task in &strm_cfg.tasks {
            if !driver_name.trim().is_empty()
                && !task.storage_name.trim().is_empty()
                && !task.storage_name.trim().eq_ignore_ascii_case(driver_name.trim())
            {
                continue;
            }
            let out_dir = effective_strm_output_dir(task, strm_cfg);
            if out_dir.trim().is_empty() {
                continue;
            }
            let root = normalize_cloud_path(&task.path);
            if path_under_cloud_root(&norm_remote, &root) {
                if let Ok(Some((_, local_p))) = resolve_strm_output_path(
                    Path::new(&out_dir),
                    &norm_remote,
                    &root,
                    task.strip_prefix,
                ) {
                    push_unique(local_p);
                }
                if root != "/"
                    && let Ok(Some((_, full_local_p))) =
                        resolve_strm_output_path(Path::new(&out_dir), &norm_remote, "/", 0)
                {
                    push_unique(full_local_p);
                }
            }
        }
    }

    out
}

/// Clean local `.strm` files, `path_pickcode`, `remote_file_cache`, and 115 direct cache for one purged deletion row.
/// Returns removed local `.strm` paths so the caller can batch Emby incremental delete notifications.
async fn cleanup_caches_and_strm_for_purged_deletion(
    state: &AppState,
    cfg: &HexgateConfig,
    item: &PendingDeletionRow,
    cached_pick_code: Option<&str>,
) -> Vec<String> {
    let norm_path = normalize_cloud_path(&item.remote_path);

    // 1. Clean `path_pickcode` by BOTH path and pick_code, and evict 115 direct-link cache.
    if !norm_path.is_empty() && norm_path != "/" {
        let _ = state.store.delete_path_pickcode_by_path(&norm_path).await;
        if let Some(trimmed) = norm_path.strip_prefix('/')
            && !trimmed.is_empty()
        {
            let _ = state.store.delete_path_pickcode_by_path(trimmed).await;
        }
    }
    if let Some(pc) = cached_pick_code.map(str::trim).filter(|s| !s.is_empty()) {
        let _ = state.store.delete_path_pickcode_by_pick_code(pc).await;
        let _ = state.pool115.evict_direct_cache_by_pickcode(pc);
    }

    // 2. Clean `remote_file_cache` by BOTH path and remote_file_id.
    if !norm_path.is_empty() && norm_path != "/" {
        let _ = state
            .store
            .delete_remote_file_by_path(&item.driver_name, &norm_path)
            .await;
    }
    if !item.remote_file_id.trim().is_empty() {
        let _ = state
            .store
            .delete_remote_file_by_remote_id(&item.driver_name, item.remote_file_id.trim())
            .await;
    }

    // 3. Remove associated local `.strm` (or explicitly targeted local) files.
    let candidates = resolve_local_strm_paths_for_deletion(
        &cfg.strm,
        &item.driver_name,
        &item.remote_path,
        &item.local_path,
    );
    let mut removed_strms = Vec::new();
    for path in candidates {
        let is_strm = path
            .extension()
            .and_then(|s| s.to_str())
            .is_some_and(|e| e.eq_ignore_ascii_case("strm"));
        let is_explicit = !item.local_path.trim().is_empty()
            && item
                .local_path
                .split('|')
                .any(|p| Path::new(p.trim()) == path.as_path());
        if !is_strm && !is_explicit {
            continue;
        }
        match tokio::fs::remove_file(&path).await {
            Ok(()) => {
                if is_strm {
                    removed_strms.push(path.to_string_lossy().into_owned());
                }
            }
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
            Err(e) => {
                warn!(path = %path.display(), error = %e, "failed to remove local file during delayed purge");
            }
        }
    }

    removed_strms
}

/// Execute delayed pending deletions strictly honoring `delete_remote_115_enabled` and user-configured
/// `auto_delete_batch_limit_files` & `auto_delete_batch_limit_gb` circuit breakers (P0 #12).
pub(crate) async fn run_delayed_pending_deletions_once(state: &AppState) -> Result<usize> {
    let cfg = state.config_snapshot();
    let limit_files = cfg.emby.effective_batch_limit_files();
    let limit_gb = cfg.emby.effective_batch_limit_gb();
    let max_bytes = limit_gb.saturating_mul(1024 * 1024 * 1024);

    // Query un-truncated due totals BEFORE fetching batches so SQL `LIMIT` can NEVER hide an excess batch!
    let (total_due_files, total_due_bytes) = state.store.summarize_due_pending_deletions().await?;
    if total_due_files <= 0 {
        return Ok(0);
    }

    // Fetch up to 10,000 due items (capped by Store) to filter by config switch accurately.
    let fetched = state
        .store
        .list_due_pending_deletions(total_due_files.min(10_000))
        .await?;
    if fetched.is_empty() {
        return Ok(0);
    }

    // Honor `emby.delete_remote_115_enabled` for Emby delete-sync cloud items; do NOT hardcode
    // `"subscription_wash"` so filemanager/manual/upgrade/wash/emby sources all work properly.
    let mut eligible = Vec::with_capacity(fetched.len());
    let mut skipped_by_switch = 0usize;
    for row in fetched {
        if is_emby_delete_source(&row.source)
            && !row.remote_file_id.trim().is_empty()
            && !cfg.emby.delete_remote_115_enabled
        {
            skipped_by_switch += 1;
            continue;
        }
        eligible.push(row);
    }
    if eligible.is_empty() {
        return Ok(0);
    }

    let (effective_files, effective_bytes): (usize, u64) = if skipped_by_switch == 0 {
        (total_due_files as usize, total_due_bytes.max(0) as u64)
    } else {
        let bytes: u64 = eligible.iter().map(|r| r.size_bytes.max(0) as u64).sum();
        (eligible.len(), bytes)
    };

    if effective_files > limit_files {
        let msg = format!(
            "延迟删片安全熔断：本批 {} 个待删文件超过单批上限 {} 个，已中止自动清理",
            effective_files, limit_files
        );
        state.emit_system_log("error", "filemanager", msg.clone(), None);
        let alert = NotificationMessage {
            title: "Hexgate 延迟删片触发安全熔断".into(),
            body: msg.clone(),
            throttle_key: Some("pending_deletion_guard_files".into()),
            throttle_secs: 3600,
        };
        let _ = state.notify_configured_channels(&alert).await;
        return Err(HexError::InvalidInput(msg));
    }

    if max_bytes > 0 && effective_bytes > max_bytes {
        let msg = format!(
            "延迟删片安全熔断：本批 {} 个待删文件总计 {:.2} GB，超过上限 {} GB，已中止自动清理",
            effective_files,
            effective_bytes as f64 / (1024.0 * 1024.0 * 1024.0),
            limit_gb
        );
        state.emit_system_log("error", "filemanager", msg.clone(), None);
        let alert = NotificationMessage {
            title: "Hexgate 延迟删片触发安全熔断".into(),
            body: msg.clone(),
            throttle_key: Some("pending_deletion_guard".into()),
            throttle_secs: 3600,
        };
        let _ = state.notify_configured_channels(&alert).await;
        return Err(HexError::InvalidInput(msg));
    }

    // Group eligible rows into local-only vs cloud batches per driver.
    let mut grouped: BTreeMap<String, Vec<PendingDeletionRow>> = BTreeMap::new();
    let mut local_only: Vec<PendingDeletionRow> = Vec::new();
    for item in eligible {
        if item.remote_file_id.trim().is_empty() {
            local_only.push(item);
        } else {
            grouped
                .entry(item.driver_name.clone())
                .or_default()
                .push(item);
        }
    }

    let mut purged = 0usize;
    let mut all_removed_strms: Vec<String> = Vec::new();
    let mut seen_removed: HashSet<String> = HashSet::new();
    let mut push_removed = |paths: Vec<String>| {
        for p in paths {
            if seen_removed.insert(p.clone()) {
                all_removed_strms.push(p);
            }
        }
    };

    for item in local_only {
        let norm_path = normalize_cloud_path(&item.remote_path);
        let pick_code = lookup_cached_pickcode_for_deletion(state, &item.driver_name, &norm_path).await;
        let _ = state
            .store
            .update_pending_deletion_status(item.id, "purged", "")
            .await;
        let removed = cleanup_caches_and_strm_for_purged_deletion(
            state,
            &cfg,
            &item,
            pick_code.as_deref(),
        )
        .await;
        push_removed(removed);
        purged += 1;
    }

    for (driver_name, rows) in grouped {
        let Some(driver) = resolve_storage_driver(state, &driver_name, "115") else {
            let err_msg = format!("storage driver unavailable for delayed purge: {driver_name}");
            for item in rows {
                let _ = state
                    .store
                    .update_pending_deletion_status(item.id, "failed", &err_msg)
                    .await;
            }
            continue;
        };

        let mut aborted_driver = false;
        for chunk in rows.chunks(PURGE_BATCH_CHUNK) {
            if aborted_driver {
                for item in chunk {
                    let _ = state
                        .store
                        .update_pending_deletion_status(
                            item.id,
                            "failed",
                            "aborted after upstream auth/rate-limit error",
                        )
                        .await;
                }
                continue;
            }

            // Capture cached pick_codes BEFORE deleting so both path & pick_code caches get evicted.
            let mut chunk_pickcodes = Vec::with_capacity(chunk.len());
            for item in chunk {
                let norm_path = normalize_cloud_path(&item.remote_path);
                let pc =
                    lookup_cached_pickcode_for_deletion(state, &item.driver_name, &norm_path).await;
                chunk_pickcodes.push(pc);
            }

            let file_ids: Vec<String> = chunk
                .iter()
                .map(|r| r.remote_file_id.trim().to_owned())
                .collect();

            match driver.delete_files(&file_ids).await {
                Ok(()) => {
                    for (item, pc) in chunk.iter().zip(chunk_pickcodes.iter()) {
                        let _ = state
                            .store
                            .update_pending_deletion_status(item.id, "purged", "")
                            .await;
                        let removed = cleanup_caches_and_strm_for_purged_deletion(
                            state,
                            &cfg,
                            item,
                            pc.as_deref(),
                        )
                        .await;
                        push_removed(removed);
                        purged += 1;
                    }
                }
                Err(e) => {
                    let msg = e.to_string();
                    if e.is_rate_limited_or_risk() || e.is_auth() {
                        warn!(
                            driver = %driver_name,
                            error = %msg,
                            "aborting remaining delayed deletions after rate-limit/risk/auth error"
                        );
                        for item in chunk {
                            let _ = state
                                .store
                                .update_pending_deletion_status(item.id, "failed", &msg)
                                .await;
                        }
                        aborted_driver = true;
                        continue;
                    }
                    // Item-level fallback for non-fatal partial failures (e.g. one invalid file_id).
                    for (idx, (item, pc)) in chunk.iter().zip(chunk_pickcodes.iter()).enumerate() {
                        let fid = item.remote_file_id.trim().to_owned();
                        match driver.delete_files(std::slice::from_ref(&fid)).await {
                            Ok(()) => {
                                let _ = state
                                    .store
                                    .update_pending_deletion_status(item.id, "purged", "")
                                    .await;
                                let removed = cleanup_caches_and_strm_for_purged_deletion(
                                    state,
                                    &cfg,
                                    item,
                                    pc.as_deref(),
                                )
                                .await;
                                push_removed(removed);
                                purged += 1;
                            }
                            Err(item_err) => {
                                let imsg = item_err.to_string();
                                let _ = state
                                    .store
                                    .update_pending_deletion_status(item.id, "failed", &imsg)
                                    .await;
                                if item_err.is_rate_limited_or_risk() || item_err.is_auth() {
                                    for rem in &chunk[idx + 1..] {
                                        let _ = state
                                            .store
                                            .update_pending_deletion_status(
                                                rem.id, "failed", &imsg,
                                            )
                                            .await;
                                    }
                                    aborted_driver = true;
                                    break;
                                }
                            }
                        }
                    }
                }
            }
        }
    }

    if !all_removed_strms.is_empty() {
        let has_emby = (!cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty())
            || cfg
                .emby
                .additional_servers
                .iter()
                .any(|s| s.enabled && !s.url.trim().is_empty() && !s.api_key.trim().is_empty());
        if has_emby
            && let Err(e) = state
                .notifier
                .notify_emby_grouped(&cfg.emby, &[], &all_removed_strms)
                .await
        {
            warn!(error = %e, "failed to notify Emby of removed STRM files after delayed purge");
        }
    }

    if purged > 0 {
        state.emit_system_log(
            "info",
            "filemanager",
            format!(
                "延迟删片队列执行完成：安全清理 {purged} 个到期文件（联动移除 {} 个 STRM）",
                all_removed_strms.len()
            ),
            Some(json!({
                "purged": purged,
                "removed_strms": all_removed_strms.len(),
            })),
        );
        state.emit_topic_event(
            "dashboard",
            json!({
                "purged_deletions": purged,
                "removed_strms": all_removed_strms.len(),
            }),
        );
    }
    Ok(purged)
}

async fn lookup_cached_pickcode_for_deletion(
    state: &AppState,
    driver_name: &str,
    norm_path: &str,
) -> Option<String> {
    if norm_path.is_empty() || norm_path == "/" {
        return None;
    }
    if let Ok(Some(row)) = state
        .store
        .get_remote_file_by_path(driver_name, norm_path)
        .await
        && !row.pick_code.trim().is_empty()
    {
        return Some(row.pick_code);
    }
    state
        .store
        .get_pickcode_by_path(norm_path, 0)
        .await
        .ok()
        .flatten()
        .filter(|s| !s.trim().is_empty())
}

async fn run_emby_and_maintenance_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
    registry: SchedulerJobRegistry,
) {
    // Mark live EmbyMonitorService as running while this worker loop is active (reset on exit).
    state.services.monitor.set_running(true);
    let monitor_for_drop = state.services.monitor.clone();
    let _monitor_running_guard = RunningFlagGuard::new(move || {
        monitor_for_drop.set_running(false);
    });

    let segment_worker = MediaSegmentBackfillWorker::new(state.services.segments.clone());
    if let Ok(recovered) = segment_worker.recover_stale(600).await
        && recovered > 0
    {
        info!(recovered, "recovered stale segment backfill jobs on startup");
    }

    let mut tick_fast = tokio::time::interval(Duration::from_secs(10));
    tick_fast.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    tick_fast.tick().await;

    let boot_at = Instant::now();
    let mut last_emby_poll = Instant::now();
    let mut last_segment_drain = Instant::now();
    let mut last_disabled_persist = Instant::now();
    let mut last_guest_vip_sync: Option<Instant> = None;
    let mut last_session_gc = Instant::now();
    let mut last_coplay_gc = Instant::now();
    let mut last_purge = Instant::now();
    let mut last_hexpool_sync = Instant::now();

    loop {
        tokio::select! {
            biased;
            _ = wait_cancel(&mut cancel_rx) => {
                debug!("emby monitor & maintenance loop exited cleanly");
                break;
            }
            _ = tick_fast.tick() => {
                // 1. Emby Monitor live session poll (`EmbyMonitorService::poll_sessions_once` uses
                //    `format_episode_display_title`, `record_playback_all`, and rich session snapshots)
                let (emby_enabled, poll_secs, emby_configured, segments_enabled, hexpool_enabled) = {
                    let cfg = state.config.read();
                    (
                        cfg.emby_monitor.enabled,
                        cfg.emby_monitor.poll_interval_seconds.max(10),
                        !cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty(),
                        cfg.emby.media_segments.enabled,
                        cfg.hexpool.enabled
                            && !cfg.hexpool.pool_url.trim().is_empty()
                            && !cfg.hexpool.node_token.trim().is_empty(),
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

                // 2. Persist auto-disabled 115 cookie accounts to `config.yaml` every 30s (P0 #17)
                if last_disabled_persist.elapsed() >= Duration::from_secs(30) {
                    last_disabled_persist = Instant::now();
                    let persisted = state.persist_disabled_115_accounts().await;
                    if persisted > 0 {
                        info!(persisted, "persisted auto-disabled 115 cookie accounts to config.yaml");
                    }
                }

                // 3. Sync real 115 guest VIP expiry timestamps shortly after boot (20s) + every 6h
                let guest_vip_due = match last_guest_vip_sync {
                    None => boot_at.elapsed() >= Duration::from_secs(20),
                    Some(prev) => prev.elapsed() >= Duration::from_secs(6 * 3600),
                };
                if guest_vip_due {
                    last_guest_vip_sync = Some(Instant::now());
                    let synced = state.pool115.sync_guest_vip_statuses().await;
                    if synced > 0 {
                        debug!(synced, "synced 115 guest account VIP expiry statuses");
                    }
                }

                // 4. MediaSegmentBackfillWorker periodic drain (every 30s)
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

                // 5. Stale playback session & sticky cache GC (every 60s)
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

                // 6. Expired CoPlay copies cleanup (every 5 minutes)
                if last_coplay_gc.elapsed() >= Duration::from_secs(300) {
                    last_coplay_gc = Instant::now();
                    let cleaned = state.pool115.clean_expired_coplay_copies().await;
                    if cleaned > 0 {
                        debug!(cleaned, "gc cleaned expired CoPlay copy files");
                    }
                }

                // 7. Delayed pending deletions queue executor (every 5 minutes)
                if last_purge.elapsed() >= Duration::from_secs(300) {
                    last_purge = Instant::now();
                    let _guard = registry.begin("delayed_deletions");
                    if let Err(e) = run_delayed_pending_deletions_once(&state).await {
                        warn!(error = %e, "delayed pending deletion pass aborted/failed");
                    }
                }

                // 8. Periodic HexPool published index sync (every 30 minutes when enabled)
                if hexpool_enabled && last_hexpool_sync.elapsed() >= Duration::from_secs(1800) {
                    last_hexpool_sync = Instant::now();
                    let _guard = registry.begin("hexpool_sync");
                    if let Err(e) = run_hexpool_sync_once(&state).await {
                        debug!(error = %e, "periodic HexPool publish sync failed");
                    }
                }
            }
        }
    }
    state.services.monitor.set_running(false);
}

async fn run_economy_and_payment_loop(
    state: AppState,
    mut cancel_rx: watch::Receiver<bool>,
) {
    // Wire live shared `state.grace_worker` and `state.payment_reconciler` (NOT disconnected local copies!)
    let grace_worker = state.grace_worker.clone();
    let payment_reconciler = state.payment_reconciler.clone();
    grace_worker.set_running(true);
    payment_reconciler.set_running(true);
    let gw_for_drop = grace_worker.clone();
    let pr_for_drop = payment_reconciler.clone();
    let _running_guard = RunningFlagGuard::new(move || {
        gw_for_drop.set_running(false);
        pr_for_drop.set_running(false);
    });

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
        changes: Mutex<Vec<BehaviorEvent>>,
        deleted_ids: Mutex<Vec<String>>,
        next_id: AtomicUsize,
        full_tree_scans: AtomicUsize,
    }

    impl InMemoryCloudDriver {
        fn new(initial_files: Vec<VfsFile>) -> Self {
            let mut dirs = HashMap::new();
            dirs.insert("/".into(), "0".into());
            dirs.insert("/Inbox".into(), "d_inbox".into());
            dirs.insert("/TV".into(), "d_tv".into());
            dirs.insert("/Movies".into(), "d_movies".into());
            let mut map = HashMap::new();
            for f in initial_files {
                map.insert(f.id.clone(), f);
            }
            Self {
                files: Mutex::new(map),
                dirs: Mutex::new(dirs),
                changes: Mutex::new(Vec::new()),
                deleted_ids: Mutex::new(Vec::new()),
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
            let mut del = self.deleted_ids.lock().unwrap();
            for fid in file_ids {
                files.remove(fid);
                del.push(fid.clone());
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

        async fn list_changes(&self, offset: usize, limit: usize) -> Result<Vec<BehaviorEvent>> {
            let events = self.changes.lock().unwrap();
            Ok(events.iter().skip(offset).take(limit).cloned().collect())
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
            cfg.system.host = "192.168.50.10".into();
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

        // 1. Verify pipeline reached terminal completed/succeeded (Go parity P0 #7.10)
        let final_job = state
            .store
            .get_media_pipeline_job(job_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(final_job.status, "succeeded");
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
        let strm_content = std::fs::read_to_string(&strm_files[0]).unwrap();
        assert!(
            strm_content.contains("192.168.50.10"),
            "targeted STRM must inherit config.system.host, got: {strm_content}"
        );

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
        assert_eq!(insp.status, "succeeded");
        assert!(insp.used_organizer);
        assert_eq!(insp.organized_files.len(), 1);
        assert_eq!(insp.organized_files[0].0, 2);
        assert_eq!(insp.organized_files[0].1, 5);

        let del_id = wash
            .enqueue_wash_deletion(&WashDeletionRequest {
                storage_id: "115".into(),
                old_remote_path: "/TV/Severance (2022)/Season 02/Severance - S02E05 - 1080p.mkv".into(),
                old_remote_file_id: "fid_old_1080p".into(),
                new_remote_path: records[0].current_path.clone(),
                reason: "washed to 2160p".into(),
            })
            .await
            .unwrap();
        assert!(del_id > 0);
        let del_row = state.store.get_pending_deletion(del_id).await.unwrap().unwrap();
        assert_eq!(del_row.remote_file_id, "fid_old_1080p");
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

    #[tokio::test]
    async fn scheduler_bridge_lists_all_jobs_triggers_and_wires_live_worker_flags() {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();

        {
            let mut cfg = state.config.write();
            cfg.strm.tasks.push(StrmTaskConfig {
                name: "Movies STRM".into(),
                path: "/Movies".into(),
                schedule: true,
                cron_expr: "0 */2 * * *".into(),
                enabled: true,
                ..Default::default()
            });
            cfg.organizer.tasks.push(OrganizerTaskConfig {
                name: "Auto Org".into(),
                source_path: "/Inbox".into(),
                schedule: true,
                cron_expr: "30 * * * *".into(),
                enabled: true,
                ..Default::default()
            });
            cfg.upload.tasks.push(UploadTaskConfig {
                name: "Watch Upload".into(),
                local_dir: dir.path().to_string_lossy().into_owned(),
                remote_dir: "/Uploads".into(),
                watch: true,
                enabled: true,
                ..Default::default()
            });
        }

        let handle = spawn_scheduler(state.clone());
        tokio::time::sleep(Duration::from_millis(50)).await;

        // Live worker running flags must reflect active loops
        assert!(state.grace_worker.status().running);
        assert!(state.payment_reconciler.status().running);
        assert!(state.services.monitor.is_running());

        let bridge = state
            .scheduler_bridge()
            .expect("spawn_scheduler must register SchedulerBridge");
        let jobs = bridge.list_jobs();
        let ids: HashSet<String> = jobs
            .iter()
            .filter_map(|j| j.get("id").and_then(Value::as_str).map(str::to_owned))
            .collect();
        for expected in [
            "db_cleanup",
            "115_signin",
            "guest_cleanup",
            "emby_shadow_sync",
            "subscription_sweep",
            "pt_keepalive",
            "cookie_sync",
            "delayed_deletions",
            "hexpool_sync",
            "strm:0",
            "organizer:0",
            "upload:0",
        ] {
            assert!(ids.contains(expected), "missing scheduler job id: {expected}");
        }
        for job in &jobs {
            for field in [
                "id",
                "name",
                "category",
                "cron",
                "enabled",
                "running",
                "last_run",
                "next_run",
                "description",
            ] {
                assert!(job.get(field).is_some(), "job missing field {field}: {job}");
            }
        }

        // Trigger a built-in job and verify last_run is populated
        let res = bridge.trigger_job("db_cleanup").await.unwrap();
        assert_eq!(res["ok"], true);
        let jobs_after = bridge.list_jobs();
        let db_job = jobs_after
            .iter()
            .find(|j| j["id"] == "db_cleanup")
            .unwrap();
        assert!(db_job["last_run"].is_string());

        // Unknown job ID must return HexError::NotFound
        let err = bridge.trigger_job("does_not_exist").await.unwrap_err();
        assert!(matches!(err, HexError::NotFound(_)));

        // Shutdown must cleanly clear all live running flags
        assert!(handle.shutdown_with_timeout(Duration::from_secs(5)).await);
        assert!(!state.grace_worker.status().running);
        assert!(!state.payment_reconciler.status().running);
        assert!(!state.services.monitor.is_running());
    }

    #[tokio::test]
    async fn deletion_guard_enforces_file_count_breaker_switch_and_cleans_caches() {
        let dir = tempfile::tempdir().unwrap();
        let strm_out = dir.path().join("strm_del");
        std::fs::create_dir_all(&strm_out).unwrap();
        let strm_file = strm_out.join("Old.strm");
        std::fs::write(&strm_file, "http://127.0.0.1:2083/d/pc_old").unwrap();

        let (emby_url, emby_reqs) = spawn_emby_update_capture_server().await;
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();

        let mock_driver = Arc::new(InMemoryCloudDriver::new(vec![VfsFile {
            id: "fid_1".into(),
            parent_id: "d_movies".into(),
            name: "Old.mkv".into(),
            path: "/Movies/Old.mkv".into(),
            size: 1024,
            pick_code: "pc_old".into(),
            ..Default::default()
        }]));
        state.drivers.register("115", mock_driver.clone());

        {
            let mut cfg = state.config.write();
            cfg.emby.url = emby_url;
            cfg.emby.api_key = "k".into();
            cfg.emby.hexgate_strm_path = strm_out.to_string_lossy().into_owned();
            cfg.emby.emby_strm_path = "/container/strm".into();
            cfg.emby.auto_delete_batch_limit_files = 3;
            cfg.emby.delete_remote_115_enabled = false;
            cfg.strm.tasks = vec![StrmTaskConfig {
                name: "movies".into(),
                path: "/Movies".into(),
                output_dir: strm_out.to_string_lossy().into_owned(),
                storage_name: "115".into(),
                enabled: true,
                ..Default::default()
            }];
        }

        let past = (Utc::now() - ChronoDuration::hours(2)).to_rfc3339();
        // 1. Insert 4 due filemanager rows (> limit_files=3) -> circuit breaker must trip with 0 deletes!
        let mut ids = Vec::new();
        for i in 0..4 {
            let id = state
                .store
                .enqueue_pending_deletion(&PendingDeletionRow {
                    id: 0,
                    source: "filemanager".into(),
                    driver_name: "115".into(),
                    remote_file_id: format!("fid_excess_{i}"),
                    remote_path: format!("/Movies/Excess_{i}.mkv"),
                    local_path: String::new(),
                    size_bytes: 1024,
                    reason: "excess".into(),
                    status: "pending".into(),
                    purge_after: past.clone(),
                    error_message: String::new(),
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await
                .unwrap();
            ids.push(id);
        }
        let err = run_delayed_pending_deletions_once(&state)
            .await
            .expect_err("4 due files must trip limit_files=3 circuit breaker (not hidden by SQL LIMIT)");
        assert!(err.to_string().contains("安全熔断"));
        assert!(mock_driver.deleted_ids.lock().unwrap().is_empty());

        // Restore those 4 excess items
        for id in ids {
            state
                .store
                .update_pending_deletion_status(id, "restored", "")
                .await
                .unwrap();
        }

        // 2. Enqueue emby_delete item + seed path_pickcode & remote_file_cache
        state
            .store
            .upsert_path_pickcodes_batch(&[("/Movies/Old.mkv".into(), "pc_old".into())], 1)
            .await
            .unwrap();
        state
            .store
            .upsert_remote_files_batch(&[hexgate_db::RemoteFileCacheRow {
                driver_name: "115".into(),
                file_id: "fid_1".into(),
                parent_id: "d_movies".into(),
                path: "/Movies/Old.mkv".into(),
                name: "Old.mkv".into(),
                is_dir: false,
                size: 1024,
                sha1: String::new(),
                pick_code: "pc_old".into(),
                ..Default::default()
            }])
            .await
            .unwrap();
        state
            .store
            .enqueue_pending_deletion(&PendingDeletionRow {
                id: 0,
                source: "emby_delete".into(),
                driver_name: "115".into(),
                remote_file_id: "fid_1".into(),
                remote_path: "/Movies/Old.mkv".into(),
                local_path: String::new(),
                size_bytes: 1024,
                reason: "emby delete".into(),
                status: "pending".into(),
                purge_after: past,
                error_message: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        // With delete_remote_115_enabled == false, emby_delete cloud item is NOT purged!
        assert_eq!(run_delayed_pending_deletions_once(&state).await.unwrap(), 0);
        assert!(mock_driver.deleted_ids.lock().unwrap().is_empty());
        assert!(strm_file.exists());

        // Enable delete_remote_115_enabled -> purges cloud file, cleans caches + local .strm + notifies Emby!
        state.config.write().emby.delete_remote_115_enabled = true;
        assert_eq!(run_delayed_pending_deletions_once(&state).await.unwrap(), 1);
        assert_eq!(*mock_driver.deleted_ids.lock().unwrap(), vec!["fid_1"]);
        assert!(!strm_file.exists());
        assert!(
            state
                .store
                .get_pickcode_by_path("/Movies/Old.mkv", 0)
                .await
                .unwrap()
                .is_none()
        );
        assert!(
            state
                .store
                .get_remote_file_by_path("115", "/Movies/Old.mkv")
                .await
                .unwrap()
                .is_none()
        );
        let reqs = emby_reqs.lock().unwrap().clone();
        assert_eq!(reqs.len(), 1);
        assert!(reqs[0].contains("Deleted"));
    }

    #[tokio::test]
    async fn strm_task_index_auto_match_and_scheduled_incremental_mode() {
        let dir = tempfile::tempdir().unwrap();
        let strm_out = dir.path().join("strm_inc");
        std::fs::create_dir_all(&strm_out).unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();

        let mock_driver = Arc::new(InMemoryCloudDriver::new(vec![VfsFile {
            id: "f_m1".into(),
            parent_id: "d_movies".into(),
            name: "Dune.2021.mkv".into(),
            path: "/Movies/Dune.2021.mkv".into(),
            size: 1024 * 1024,
            is_dir: false,
            pick_code: "pc_dune".into(),
            sha1: "SHA1DUNE".into(),
            ..Default::default()
        }]));
        state.drivers.register("115", mock_driver.clone());

        {
            let mut cfg = state.config.write();
            cfg.system.host = "192.168.1.99".into();
            cfg.strm.tasks = vec![
                StrmTaskConfig {
                    name: "Movies".into(),
                    path: "/Movies".into(),
                    output_dir: strm_out.to_string_lossy().into_owned(),
                    storage_name: "115".into(),
                    storage_type: "115".into(),
                    enabled: true,
                    schedule: true,
                    cron_expr: "0 * * * *".into(),
                    ..Default::default()
                },
                StrmTaskConfig {
                    name: "TV".into(),
                    path: "/TV".into(),
                    output_dir: strm_out.to_string_lossy().into_owned(),
                    storage_name: "115".into(),
                    storage_type: "115".into(),
                    enabled: true,
                    ..Default::default()
                },
            ];
        }

        // 1. Test strm_task_index == -1 auto-match (exact prefix match + fallback to all matching driver)
        let strm_cfg = state.config.read().strm.clone();
        assert_eq!(
            resolve_matching_strm_task_indexes(
                &state,
                &strm_cfg,
                &[-1],
                "115",
                &["/TV/Show/S01E01.mkv".into()]
            ),
            vec![1]
        );
        assert_eq!(
            resolve_matching_strm_task_indexes(
                &state,
                &strm_cfg,
                &[-1],
                "115",
                &["/Other/Clip.mkv".into()]
            ),
            vec![0, 1]
        );

        // 2. First scheduled STRM run (no baseline): full scan + system_host written + baseline & cursor saved
        let task = strm_cfg.tasks[0].clone();
        let (_tx, rx) = watch::channel(false);
        let (rep1, used_inc1) = execute_scheduled_strm_task(
            &state,
            0,
            &task,
            &strm_cfg,
            "192.168.1.99",
            false,
            rx.clone(),
        )
        .await
        .unwrap();
        assert!(!used_inc1);
        assert_eq!(rep1.strm_written, 1);
        assert_eq!(mock_driver.full_tree_scans.load(Ordering::SeqCst), 1);
        let first_strm = std::fs::read_to_string(strm_out.join("Dune.2021.strm")).unwrap();
        assert!(first_strm.contains("http://192.168.1.99:2083"));

        // 3. Push a new 115 life-event and run scheduled STRM again -> MUST run incremental (0 new full scans!)
        let now_ts = Utc::now().timestamp() + 10;
        mock_driver.changes.lock().unwrap().push(BehaviorEvent {
            id: 5001,
            event_type: 1, // upload
            file_id: "f_m2".into(),
            parent_id: "d_movies".into(),
            file_name: "Arrival.2016.mkv".into(),
            pick_code: "pc_arrival".into(),
            sha1: "SHA1ARR".into(),
            update_time: now_ts,
        });

        let (rep2, used_inc2) =
            execute_scheduled_strm_task(&state, 0, &task, &strm_cfg, "192.168.1.99", false, rx)
                .await
                .unwrap();
        assert!(used_inc2, "second scheduled run with valid baseline must run incrementally");
        assert_eq!(
            mock_driver.full_tree_scans.load(Ordering::SeqCst),
            1,
            "incremental scheduled STRM must perform 0 additional full tree scans"
        );
        assert_eq!(rep2.strm_written, 1);
        let second_strm = std::fs::read_to_string(strm_out.join("Arrival.2016.strm")).unwrap();
        assert!(second_strm.contains("http://192.168.1.99:2083"));
    }

    #[tokio::test]
    async fn pt_auto_checkin_guard_and_downloader_hexgate_tag_transition() {
        // 1. PT keepalive auto_checkin guardrail (P0 #28)
        let mut pt_inst = PluginInstanceConfig {
            id: "pt-demo".into(),
            name: "DemoPT".into(),
            plugin_type: "pt".into(),
            enabled: true,
            ..Default::default()
        };
        // Default (omitted): auto_checkin is FALSE
        assert!(!should_run_pt_auto_checkin(&pt_inst, true, "web_visit"));
        assert!(should_run_pt_keepalive(&pt_inst, "web_visit"));
        // Explicit auto_checkin: false
        pt_inst
            .extra
            .insert("auto_checkin".into(), serde_yaml_ng::Value::Bool(false));
        assert!(!should_run_pt_auto_checkin(&pt_inst, true, "web_visit"));
        // Explicit auto_checkin: true on web_visit + supported -> TRUE
        pt_inst
            .extra
            .insert("auto_checkin".into(), serde_yaml_ng::Value::Bool(true));
        assert!(should_run_pt_auto_checkin(&pt_inst, true, "web_visit"));
        // Even with auto_checkin: true, manual_only or unsupported -> FALSE
        assert!(!should_run_pt_auto_checkin(&pt_inst, true, "manual_only"));
        assert!(!should_run_pt_auto_checkin(&pt_inst, false, "web_visit"));

        // 2. Downloader completion poller triggers on Hexgate-tagged torrent transition even when subscription.auto_organize == false
        struct MockDl {
            tasks: Mutex<Vec<hexgate_sources::DownloaderTask>>,
        }
        #[async_trait]
        impl DownloaderClient for MockDl {
            fn id(&self) -> &str {
                "qb-test"
            }
            fn kind(&self) -> &str {
                "qbittorrent"
            }
            async fn list_tasks(&self) -> Result<Vec<hexgate_sources::DownloaderTask>> {
                Ok(self.tasks.lock().unwrap().clone())
            }
            async fn add_url(
                &self,
                _url: &str,
                _save_path: Option<&str>,
                _category: Option<&str>,
            ) -> Result<()> {
                Ok(())
            }
            async fn pause(&self, _hashes: &[String]) -> Result<()> {
                Ok(())
            }
            async fn resume(&self, _hashes: &[String]) -> Result<()> {
                Ok(())
            }
            async fn delete(&self, _hashes: &[String], _delete_files: bool) -> Result<()> {
                Ok(())
            }
        }

        let dir = tempfile::tempdir().unwrap();
        let dl_dir = dir.path().join("downloads");
        std::fs::create_dir_all(&dl_dir).unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        {
            let mut cfg = state.config.write();
            cfg.subscription.auto_organize = false; // Explicitly FALSE!
            cfg.organizer.tasks = vec![OrganizerTaskConfig {
                name: "local-dl".into(),
                enabled: true,
                task_type: "local".into(),
                source_path: dl_dir.to_string_lossy().into_owned(),
                auto_generate_strm: false,
                ..Default::default()
            }];
        }

        let dl = Arc::new(MockDl {
            tasks: Mutex::new(vec![hexgate_sources::DownloaderTask {
                hash: "abc123".into(),
                info_hash: "abc123".into(),
                name: "Dune.Part.Two.2024".into(),
                state: "downloading".into(),
                progress: 0.5,
                save_path: dl_dir.to_string_lossy().into_owned(),
                tags: vec!["Hexgate".into()],
                ..Default::default()
            }]),
        });
        state.downloaders.insert("qb-test".into(), dl.clone());

        let mut tracker = DownloaderCompletionTracker::new();
        // Poll 1: downloading -> observed as incomplete, 0 jobs created
        assert_eq!(
            poll_standalone_completed_downloads_with_tracker(&state, &mut tracker).await,
            0
        );
        // Transition to completed!
        {
            let mut guard = dl.tasks.lock().unwrap();
            guard[0].state = "completed".into();
            guard[0].progress = 1.0;
        }
        // Poll 2: incomplete -> complete triggers exactly 1 MediaPipelineJob even though subscription.auto_organize == false!
        assert_eq!(
            poll_standalone_completed_downloads_with_tracker(&state, &mut tracker).await,
            1
        );
        // Poll 3: already handled -> MUST NOT re-organize endlessly!
        assert_eq!(
            poll_standalone_completed_downloads_with_tracker(&state, &mut tracker).await,
            0
        );
    }
}
