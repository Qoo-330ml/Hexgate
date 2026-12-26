//! Shared application state powering both standalone `hexgate-rs` and in-process Lux embedding.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::future::Future;
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use dashmap::DashMap;
use hexgate_core::budget::AccountBudgetRegistry;
use hexgate_core::config::{
    compute_config_revision_bytes, NotificationChannelConfig, PluginInstanceConfig,
};
use hexgate_core::hexlog::{
    parse_hexlog_payload, HexLogEvent, HexLogFact, HEXLOG_SCHEMA_VERSION,
};
use hexgate_core::{
    normalize_cloud_path, EventBus, HexError, HexgateConfig, Result, StorageDriver, UploadOutcome,
    VfsKind,
};
use hexgate_db::{
    binding_scope_for_account, binding_scope_for_strm_task, build_log_anomaly_fingerprint,
    Database, LogBatcher, Store, SystemLogEntry, SystemLogHook, BINDING_GENERATION_GLOBAL_SCOPE,
};
use hexgate_drivers::{
    AlipanConfig, AlipanDriver, Cloud189Config, Cloud189Driver, DriverRegistry, DualDriver115,
    GuangyaConfig, GuangyaDriver, LocalFsDriver, OpenListConfig, OpenListDriver, Pan123Config,
    Pan123Driver, WebDavConfig, WebDavDriver,
};
use hexgate_organizer::{DoubanClient, OrganizeRunOptions, OrganizerEngine, TmdbClient};
use hexgate_p115::{
    account_binding_fingerprint, cookie_binding_fingerprint, open115_binding_fingerprint,
    Open115Client, Pan115Client, Pool115, QRCodeSession,
};
use hexgate_services::{
    canonical_notification_event, is_notification_event_enabled, GraceWorker, NotificationChannel,
    NotificationMessage, NotificationService, PaymentReconciler, RichNotificationMessage,
    ServicesHub,
};
use hexgate_sources::{
    AnimeRssConfig, AnimeRssSource, AnimeSite, Dian115Config, Dian115Source, DownloaderClient,
    PanSouConfig, PanSouSource, PtKeepaliveEngine, PtSource, PtSourceConfig, PtTorznabSource,
    QBittorrentClient, ResourceSource, TgChannelConfig, TgChannelSource, TransmissionClient,
};
use hexgate_strm::{
    resolve_strm_output_path, IncrementalSyncer, MediaServerNotifier, StrmGenerator, StrmRunOptions,
};
use hexgate_subscription::SubscriptionEngine;
use hexgate_upload::{
    PostUploadEvent, PostUploadHook, RapidUploadProber, TaskRuntimeRegistry, UploadQueue,
};
use parking_lot::RwLock;
use rand::rngs::OsRng;
use rand::RngCore;
use serde_json::{json, Value};
use tokio::sync::watch;
use tracing::{info, warn};

use crate::auth::{EmbyTokenCacheEntry, PublicRateLimiter};
use crate::redirect302::{CdnOutboundGuard, DeviceReadSlotGuard};

const PT_PAYLOAD_TOKEN_TTL: Duration = Duration::from_secs(30 * 60);
const PT_PAYLOAD_TOKEN_MAX_ENTRIES: usize = 4096;
const PT_PAYLOAD_TOKEN_PREFIX: &str = "hexgate-payload://";

/// Bridge trait registered by `scheduler.rs` so REST routes (`/api/tasks/scheduler`,
/// `/api/tasks/scheduler/{id}/run`) can inspect and trigger live scheduled jobs without circular coupling.
pub trait SchedulerBridge: Send + Sync {
    fn list_jobs(&self) -> Vec<Value>;
    fn trigger_job<'a>(
        &'a self,
        id: &'a str,
    ) -> Pin<Box<dyn Future<Output = Result<Value>> + Send + 'a>>;
}

#[derive(Clone)]
pub struct AppState {
    pub config_path: PathBuf,
    pub config: Arc<RwLock<HexgateConfig>>,
    pub db: Database,
    pub store: Store,
    pub logs: LogBatcher,
    pub events: EventBus,
    pub budgets: AccountBudgetRegistry,
    pub pool115: Pool115,
    pub drivers: DriverRegistry,
    pub strm: StrmGenerator,
    pub incremental: IncrementalSyncer,
    pub notifier: MediaServerNotifier,
    pub upload: UploadQueue,
    pub subscription: SubscriptionEngine,
    pub services: ServicesHub,
    pub sources: Arc<DashMap<String, Arc<dyn ResourceSource>>>,
    pub downloaders: Arc<DashMap<String, Arc<dyn DownloaderClient>>>,
    pub qr_sessions: Arc<DashMap<String, QRCodeSession>>,
    // Stage 3A & 4A runtime components exposed for route & scheduler waves
    pub runtime_tasks: TaskRuntimeRegistry,
    pub shutdown_tx: watch::Sender<bool>,
    pub pt_keepalive: Arc<PtKeepaliveEngine>,
    pub rate_limiter: Arc<PublicRateLimiter>,
    pub cdn_guard: Arc<CdnOutboundGuard>,
    pub read_slot_guard: Arc<DeviceReadSlotGuard>,
    pub grace_worker: Arc<GraceWorker>,
    pub payment_reconciler: Arc<PaymentReconciler>,
    pub organizer_cancels: Arc<DashMap<usize, Arc<AtomicBool>>>,
    pub pt_payload_tokens: Arc<DashMap<String, (String, Instant)>>,
    pub scheduler_bridge: Arc<RwLock<Option<Arc<dyn SchedulerBridge>>>>,
    // Internal runtime caches & shared HTTP clients
    pub(crate) emby_token_cache: Arc<DashMap<String, EmbyTokenCacheEntry>>,
    pub(crate) emby_source_cache: Arc<DashMap<String, (String, Instant)>>,
    pub(crate) emby_item_user_cache: Arc<DashMap<String, (String, Instant)>>,
    pub(crate) emby_host_dns_cache: Arc<DashMap<String, (Vec<std::net::IpAddr>, Instant)>>,
    pub(crate) plugin_stream_modes: Arc<DashMap<String, String>>,
    pub(crate) proxy_http: reqwest::Client,
    pub(crate) cdn_http: reqwest::Client,
    pub cdn_http_insecure: reqwest::Client,
    tmdb_client: Arc<RwLock<Option<Arc<TmdbClient>>>>,
    douban_client: Arc<RwLock<Option<Arc<DoubanClient>>>>,
    reconcile_binding_lock: Arc<tokio::sync::Mutex<()>>,
    qr_pan_client: Arc<RwLock<(String, Option<Pan115Client>)>>,
    open_anon_client: Open115Client,
    jwt_secret: Arc<RwLock<String>>,
    strm_sign_secret: Arc<RwLock<String>>,
}

fn resolve_or_persist_secret_file(
    config_path: &Path,
    env_key: Option<&str>,
    configured: &str,
    file_name: &str,
) -> Result<String> {
    if let Some(env_name) = env_key
        && let Ok(env_secret) = std::env::var(env_name)
    {
        let trimmed = env_secret.trim();
        if !trimmed.is_empty() {
            return Ok(trimmed.to_owned());
        }
    }
    let trimmed_cfg = configured.trim();
    if !trimmed_cfg.is_empty() {
        return Ok(trimmed_cfg.to_owned());
    }

    let secret_dir = config_path
        .parent()
        .filter(|p| !p.as_os_str().is_empty())
        .unwrap_or_else(|| Path::new("."));
    let secret_file = secret_dir.join(file_name);
    if let Ok(existing) = std::fs::read_to_string(&secret_file) {
        let trimmed = existing.trim();
        if trimmed.len() >= 16 {
            return Ok(trimmed.to_owned());
        }
    }

    let mut bytes = [0u8; 32];
    OsRng.fill_bytes(&mut bytes);
    let generated = hex::encode(bytes);
    let _ = std::fs::create_dir_all(secret_dir);
    if std::fs::write(&secret_file, format!("{generated}\n")).is_ok() {
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = std::fs::set_permissions(&secret_file, std::fs::Permissions::from_mode(0o600));
        }
    }
    Ok(generated)
}

fn should_notify_system_log(entry: &SystemLogEntry) -> bool {
    let level = entry.level.trim().to_ascii_lowercase();
    // Match Go `shouldNotifySystemLogWithMetadata`: forward `error` and `success` events only
    // (never spam minor `warn`/`info`/`debug` logs).
    if level != "error" && level != "success" {
        return false;
    }

    if let Some(payload) = parse_hexlog_payload(&entry.metadata) {
        match payload.action.as_str() {
            "config.saved"
            | "server.started"
            | "organizer.download_triggered"
            | "license.verified" => return false,
            "emby.shadow_sync"
                if payload.data_i64("saved") == 0 && payload.data_i64("stale") == 0 =>
            {
                return false;
            }
            _ => {}
        }
    }

    let category = entry.category.trim().to_ascii_lowercase();
    let msg = entry.message.trim();
    if (category == "config" || category == "system") && msg.starts_with("配置已保存") {
        return false;
    }
    if category == "organizer" && msg.starts_with("下载完成，已触发本地整理") {
        return false;
    }
    if (category == "server" || category == "system") && msg.starts_with("管理服务器启动") {
        return false;
    }
    if category == "license" && msg.starts_with("云端激活码验证通过") {
        return false;
    }
    true
}

fn notification_event_for_system_log(entry: &SystemLogEntry) -> String {
    if let Some(payload) = parse_hexlog_payload(&entry.metadata)
        && !payload.action.trim().is_empty()
    {
        let from_action = canonical_notification_event(&payload.action);
        if !from_action.is_empty() {
            return from_action;
        }
    }
    canonical_notification_event(&entry.category)
}

fn build_anomaly_notification_hook(
    config: Arc<RwLock<HexgateConfig>>,
    notifications: NotificationService,
) -> SystemLogHook {
    Arc::new(move |entry: SystemLogEntry, _created_at: String| {
        let config = config.clone();
        let notifications = notifications.clone();
        Box::pin(async move {
            if !should_notify_system_log(&entry) {
                return;
            }
            let level = entry.level.trim().to_ascii_lowercase();
            let event_name = notification_event_for_system_log(&entry);
            let (enabled, go_cfg, rust_channels) = {
                let cfg = config.read();
                (
                    cfg.notifications_enabled(),
                    cfg.notification.clone(),
                    cfg.notifications.channels.clone(),
                )
            };
            if !enabled {
                return;
            }

            let go_allowed =
                go_cfg.enabled && is_notification_event_enabled(&go_cfg, &event_name);
            let has_rust_channels = rust_channels.iter().any(|c| c.enabled);
            if !go_allowed && !has_rust_channels {
                return;
            }

            let action = parse_hexlog_payload(&entry.metadata)
                .map(|p| p.action)
                .unwrap_or_default();
            let fingerprint =
                build_log_anomaly_fingerprint(&entry.category, &action, &entry.message);

            let prefix = if level == "success" { "✅" } else { "❌" };
            let title = format!("{prefix} [Hexgate · {}]", entry.category);
            let mut body = entry.message.clone();

            // Apply 10-minute anomaly throttling strictly to `error` events so `success`
            // completions (media_arrival, organize, STRM, subscriptions) are never dropped.
            if level == "error" {
                let decision = match notifications
                    .evaluate_anomaly_throttle(&fingerprint, &entry.category, &title, 600)
                    .await
                {
                    Ok(d) => d,
                    Err(_) => return,
                };
                if !decision.allow {
                    return;
                }
                if decision.suppressed_before > 0 {
                    body = format!(
                        "{}\n（冷却期内已自动折叠 {} 条同类异常告警）",
                        body, decision.suppressed_before
                    );
                }
            }

            if go_allowed {
                let rich = RichNotificationMessage {
                    title: title.clone(),
                    content: body.clone(),
                    ..Default::default()
                };
                let _ = notifications
                    .send_go_config(&go_cfg, Some(&event_name), &rich)
                    .await;
            }

            if has_rust_channels {
                let legacy_msg = NotificationMessage {
                    title,
                    body,
                    throttle_key: (level == "error").then_some(fingerprint),
                    throttle_secs: if level == "error" { 600 } else { 0 },
                };
                for ch_cfg in rust_channels.iter().filter(|c| c.enabled) {
                    if let Some(ch) = AppState::build_notification_channel(ch_cfg) {
                        let _ = notifications.send(&ch, &legacy_msg).await;
                    }
                }
            }
        })
    })
}

/// Real 115 rapid-upload prober backed by `Pool115` / `Driver115` (P0 #31).
struct Server115RapidProber {
    pool115: Pool115,
}

impl Server115RapidProber {
    async fn probe_with_driver(
        driver: Option<Arc<hexgate_p115::Driver115>>,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
        sha1: &str,
    ) -> Result<Option<UploadOutcome>> {
        let Some(d115) = driver else {
            return Ok(None);
        };
        let file_size = tokio::fs::metadata(local_path)
            .await
            .map_err(|e| HexError::Other(format!("stat local file for rapid probe failed: {e}")))?
            .len();

        let sha1_upper = {
            let trimmed = sha1.trim();
            if !trimmed.is_empty() {
                trimmed.to_ascii_uppercase()
            } else {
                let path_owned = local_path.to_path_buf();
                tokio::task::spawn_blocking(move || {
                    let mut f = std::fs::File::open(&path_owned)?;
                    hexgate_p115::crypto::digest::compute_digest(&mut f).map(|d| d.quick_id)
                })
                .await
                .map_err(|e| HexError::Other(format!("rapid probe digest join error: {e}")))??
            }
        };

        let mut sign_key = String::new();
        let mut sign_val = String::new();
        for attempt in 0..5 {
            let init = d115
                .rapid_upload_single(
                    file_size,
                    remote_name,
                    remote_dir_id,
                    &sha1_upper,
                    &sign_key,
                    &sign_val,
                )
                .await?;
            match init.status {
                2 => {
                    return Ok(Some(UploadOutcome {
                        rapid: true,
                        file_name: remote_name.to_owned(),
                        file_size: file_size as i64,
                        sha1: sha1_upper,
                        remote_dir_id: remote_dir_id.to_owned(),
                        pick_code: (!init.pick_code.is_empty()).then_some(init.pick_code),
                    }));
                }
                7 => {
                    if attempt == 4 || init.sign_check.trim().is_empty() {
                        return Ok(None);
                    }
                    let path_owned = local_path.to_path_buf();
                    let range_spec = init.sign_check.clone();
                    let computed = tokio::task::spawn_blocking(move || {
                        let mut f = std::fs::File::open(&path_owned)?;
                        hexgate_p115::crypto::digest::compute_range_sha1(&mut f, &range_spec)
                    })
                    .await
                    .map_err(|e| {
                        HexError::Other(format!("rapid probe range sha1 join error: {e}"))
                    })??;
                    sign_key = init.sign_key;
                    sign_val = computed;
                }
                _ => return Ok(None),
            }
        }
        Ok(None)
    }
}

impl RapidUploadProber for Server115RapidProber {
    fn supports_driver(&self, driver: &dyn StorageDriver) -> bool {
        matches!(driver.kind(), VfsKind::P115 | VfsKind::P115Open)
    }

    fn try_rapid_upload<'life0, 'life1, 'life2, 'life3, 'life4, 'life5, 'async_trait>(
        &'life0 self,
        local_path: &'life1 Path,
        remote_dir_id: &'life2 str,
        remote_name: &'life3 str,
        sha1: &'life4 str,
        _ed2k: &'life5 str,
    ) -> Pin<Box<dyn Future<Output = Result<Option<UploadOutcome>>> + Send + 'async_trait>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        'life3: 'async_trait,
        'life4: 'async_trait,
        'life5: 'async_trait,
        Self: 'async_trait,
    {
        let driver = self.pool115.primary_driver();
        Box::pin(async move {
            Self::probe_with_driver(driver, local_path, remote_dir_id, remote_name, sha1).await
        })
    }

    fn try_rapid_upload_for_driver<
        'life0,
        'life1,
        'life2,
        'life3,
        'life4,
        'life5,
        'life6,
        'async_trait,
    >(
        &'life0 self,
        driver: &'life1 dyn StorageDriver,
        local_path: &'life2 Path,
        remote_dir_id: &'life3 str,
        remote_name: &'life4 str,
        sha1: &'life5 str,
        _ed2k: &'life6 str,
    ) -> Pin<Box<dyn Future<Output = Result<Option<UploadOutcome>>> + Send + 'async_trait>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        'life3: 'async_trait,
        'life4: 'async_trait,
        'life5: 'async_trait,
        'life6: 'async_trait,
        Self: 'async_trait,
    {
        let supported = self.supports_driver(driver);
        let resolved_driver = if supported {
            self.pool115
                .driver_by_name(driver.account_name())
                .or_else(|| self.pool115.primary_driver())
        } else {
            None
        };
        Box::pin(async move {
            if !supported {
                return Ok(None);
            }
            Self::probe_with_driver(
                resolved_driver,
                local_path,
                remote_dir_id,
                remote_name,
                sha1,
            )
            .await
        })
    }
}

/// Real post-upload hook triggering optional organizer + targeted STRM refresh + Emby/Lux notify (P0 #31).
/// Holds individual handles (NOT `AppState`) to avoid `AppState -> UploadQueue -> Hook -> AppState` Arc cycles.
struct ServerPostUploadHook {
    config: Arc<RwLock<HexgateConfig>>,
    store: Store,
    logs: LogBatcher,
    events: EventBus,
    pool115: Pool115,
    drivers: DriverRegistry,
    strm: StrmGenerator,
    notifier: MediaServerNotifier,
    tmdb_client: Arc<RwLock<Option<Arc<TmdbClient>>>>,
    douban_client: Arc<RwLock<Option<Arc<DoubanClient>>>>,
}

impl ServerPostUploadHook {
    fn resolve_driver(&self, preferred: &str, storage_type: &str) -> Option<Arc<dyn StorageDriver>> {
        let pref = preferred.trim();
        if !pref.is_empty() {
            if let Some(d) = self.drivers.get(pref) {
                return Some(d);
            }
            if let Some(d115) = self.pool115.driver_by_name(pref) {
                return Some(d115 as Arc<dyn StorageDriver>);
            }
        }
        let st = storage_type.trim();
        if !st.is_empty()
            && let Some(d) = self.drivers.get(st)
        {
            return Some(d);
        }
        self.drivers
            .default_115()
            .or_else(|| self.pool115.primary_driver().map(|d| d as Arc<dyn StorageDriver>))
    }

    fn is_115_driver_name(&self, name: &str) -> bool {
        let trimmed = name.trim();
        trimmed.is_empty()
            || trimmed.eq_ignore_ascii_case("115")
            || trimmed.eq_ignore_ascii_case("p115")
            || trimmed.eq_ignore_ascii_case("dual115")
            || self.pool115.driver_by_name(trimmed).is_some()
    }

    fn path_under_root(path: &str, root: &str) -> bool {
        let norm_path = normalize_cloud_path(path);
        let norm_root = normalize_cloud_path(root);
        if norm_root == "/" {
            return true;
        }
        norm_path == norm_root || norm_path.starts_with(&format!("{norm_root}/"))
    }
}

impl PostUploadHook for ServerPostUploadHook {
    fn on_upload_completed<'life0, 'async_trait>(
        &'life0 self,
        event: PostUploadEvent,
    ) -> Pin<Box<dyn Future<Output = ()> + Send + 'async_trait>>
    where
        'life0: 'async_trait,
        Self: 'async_trait,
    {
        Box::pin(async move {
            let mut cloud_paths: Vec<String> = event
                .uploaded_files
                .iter()
                .filter(|f| !f.skipped_existing && !f.remote_path.trim().is_empty())
                .map(|f| normalize_cloud_path(&f.remote_path))
                .collect();
            if cloud_paths.is_empty() {
                return;
            }

            let cfg = self.config.read().clone();

            // 1. Optional post-upload organizer linkage (when configured via upload task extra fields)
            if let Some(upload_task) = cfg.upload.tasks.get(event.task_index) {
                let auto_org = upload_task
                    .extra
                    .get("auto_organize")
                    .or_else(|| upload_task.extra.get("organize_after_upload"))
                    .and_then(|v| v.as_bool())
                    .unwrap_or(false);
                let org_idx = upload_task
                    .extra
                    .get("organizer_task_index")
                    .and_then(|v| v.as_i64())
                    .and_then(|i| usize::try_from(i).ok());

                if (auto_org || org_idx.is_some())
                    && let Some(driver) = self.resolve_driver(&event.driver_name, "115")
                {
                    let selected_org = org_idx
                        .and_then(|i| cfg.organizer.tasks.get(i).cloned())
                        .or_else(|| {
                            cfg.organizer
                                .tasks
                                .iter()
                                .find(|t| {
                                    t.enabled
                                        && !t.source_path.trim().is_empty()
                                        && Self::path_under_root(&event.remote_dir, &t.source_path)
                                })
                                .cloned()
                        });
                    if let Some(org_task) = selected_org {
                        let proxy = (!cfg.system.proxy.trim().is_empty())
                            .then_some(cfg.system.proxy.as_str());
                        let tmdb = self
                            .tmdb_client
                            .read()
                            .clone()
                            .unwrap_or_else(|| {
                                Arc::new(TmdbClient::with_options(
                                    &cfg.organizer.tmdb_api_key,
                                    &cfg.organizer.tmdb_language,
                                    &cfg.organizer.region,
                                    proxy,
                                ))
                            });
                        let douban = self
                            .douban_client
                            .read()
                            .clone()
                            .unwrap_or_else(|| Arc::new(DoubanClient::with_proxy(proxy)));
                        let engine = OrganizerEngine::new(
                            self.store.clone(),
                            self.events.clone(),
                            cfg.organizer.clone(),
                        )
                        .with_tmdb_client(tmdb)
                        .with_douban_client(douban);
                        let only_paths: HashSet<String> = cloud_paths.iter().cloned().collect();
                        let run_opts = OrganizeRunOptions {
                            task_index: org_idx.map(|i| i as i64).unwrap_or(-1),
                            task_config: Some(org_task.clone()),
                            only_source_paths: Some(only_paths),
                            ..Default::default()
                        };
                        let source_dir = if !event.remote_dir.trim().is_empty() {
                            normalize_cloud_path(&event.remote_dir)
                        } else {
                            normalize_cloud_path(&org_task.source_path)
                        };
                        match engine
                            .organize_with_options(
                                driver,
                                &org_task.name,
                                &source_dir,
                                false,
                                run_opts,
                            )
                            .await
                        {
                            Ok(rep) => {
                                if !rep.strm_paths.is_empty() {
                                    cloud_paths = rep
                                        .strm_paths
                                        .into_iter()
                                        .map(|p| normalize_cloud_path(&p))
                                        .collect();
                                }
                            }
                            Err(e) => {
                                warn!(
                                    task = %event.task_name,
                                    error = %e,
                                    "post-upload organizer trigger failed"
                                );
                            }
                        }
                    }
                }
            }

            // 2. Targeted STRM generation + Emby/Lux library refresh
            if !event.generate_strm {
                return;
            }

            let target_tasks: Vec<(usize, hexgate_core::StrmTaskConfig)> =
                if let Some(idx) = event.explicit_strm_task_index() {
                    cfg.strm
                        .tasks
                        .get(idx)
                        .filter(|t| !t.path.trim().is_empty())
                        .cloned()
                        .map(|t| vec![(idx, t)])
                        .unwrap_or_default()
                } else {
                    let event_is_115 = self.is_115_driver_name(&event.driver_name);
                    let remote_root = normalize_cloud_path(&event.remote_dir);
                    cfg.strm
                        .tasks
                        .iter()
                        .enumerate()
                        .filter(|(_, t)| {
                            if !t.enabled || t.path.trim().is_empty() {
                                return false;
                            }
                            let task_drv = if !t.storage_name.trim().is_empty() {
                                t.storage_name.trim()
                            } else {
                                t.storage_type.trim()
                            };
                            let driver_matches = if event_is_115 && self.is_115_driver_name(task_drv)
                            {
                                true
                            } else {
                                task_drv.eq_ignore_ascii_case(event.driver_name.trim())
                            };
                            if !driver_matches {
                                return false;
                            }
                            Self::path_under_root(&remote_root, &t.path)
                                || cloud_paths
                                    .iter()
                                    .any(|p| Self::path_under_root(p, &t.path))
                        })
                        .map(|(i, t)| (i, t.clone()))
                        .collect()
                };

            if target_tasks.is_empty() {
                return;
            }

            let mut total_written = 0usize;
            let mut local_strm_paths = Vec::new();
            let mut seen_local = HashSet::new();

            for (idx, task) in target_tasks {
                let preferred_drv = if !task.storage_name.trim().is_empty() {
                    task.storage_name.as_str()
                } else {
                    event.driver_name.as_str()
                };
                let Some(driver) = self.resolve_driver(preferred_drv, &task.storage_type) else {
                    warn!(
                        strm_task = %task.name,
                        driver = %preferred_drv,
                        "post-upload STRM hook skipped: storage driver unavailable"
                    );
                    continue;
                };
                let scope = binding_scope_for_strm_task(idx);
                let binding_gen = self
                    .store
                    .get_binding_generation(&scope)
                    .await
                    .unwrap_or(1);
                let opts = StrmRunOptions::default().with_system_host(cfg.system.host.clone());
                match self
                    .strm
                    .apply_targeted_paths_with_options(
                        driver,
                        &cfg.strm,
                        &task,
                        &cloud_paths,
                        binding_gen,
                        opts,
                    )
                    .await
                {
                    Ok(report) => {
                        total_written += report.strm_written;
                        let out_dir = if !task.output_dir.trim().is_empty() {
                            task.output_dir.trim()
                        } else if !cfg.strm.output_dir.trim().is_empty() {
                            cfg.strm.output_dir.trim()
                        } else {
                            "./data/strm"
                        };
                        let output_root = PathBuf::from(out_dir);
                        let task_root = normalize_cloud_path(&task.path);
                        for obs in &report.observed_files {
                            if let Ok(Some((_, local_p))) = resolve_strm_output_path(
                                &output_root,
                                &obs.path,
                                &task_root,
                                task.strip_prefix,
                            ) {
                                let s = local_p.to_string_lossy().into_owned();
                                if seen_local.insert(s.clone()) {
                                    local_strm_paths.push(s);
                                }
                            }
                        }
                    }
                    Err(e) => {
                        warn!(
                            strm_task = %task.name,
                            error = %e,
                            "post-upload targeted STRM generation failed"
                        );
                    }
                }
            }

            if total_written > 0 {
                if cfg.lux.enabled {
                    let _ = self.notifier.notify_lux(&cfg.lux, None).await;
                }
                let has_emby = (!cfg.emby.url.trim().is_empty()
                    && !cfg.emby.api_key.trim().is_empty())
                    || cfg.emby.additional_servers.iter().any(|s| {
                        s.enabled && !s.url.trim().is_empty() && !s.api_key.trim().is_empty()
                    });
                if has_emby {
                    let _ = if !local_strm_paths.is_empty() {
                        self.notifier
                            .notify_emby_grouped(&cfg.emby, &local_strm_paths, &[])
                            .await
                    } else {
                        self.notifier.notify_emby(&cfg.emby).await
                    };
                }
                let ev = HexLogEvent::new("info", "strm", "upload.post_strm")
                    .narrative(format!(
                        "上传任务「{}」完成后已自动刷新 {} 个 STRM 文件",
                        event.task_name, total_written
                    ))
                    .metric("STRM 写入", format!("{total_written} 个"))
                    .data("task_name", json!(event.task_name))
                    .data("strm_written", json!(total_written));
                self.logs.push_system_log(SystemLogEntry {
                    level: ev.level().to_owned(),
                    category: ev.category().to_owned(),
                    message: ev.message().to_owned(),
                    metadata: ev.metadata_json(),
                });
                self.events.publish(
                    "strm",
                    json!({
                        "origin": "upload_hook",
                        "task_name": event.task_name,
                        "strm_written": total_written,
                    }),
                );
            }
        })
    }
}

fn related_topics_for_log_category(category: &str) -> &'static [&'static str] {
    match category.trim().to_ascii_lowercase().as_str() {
        "subscription" | "subscriptions" | "pt" | "source" => &["subscriptions", "dashboard"],
        "organizer" | "transfer" | "share_transfer" | "upload" | "download" => {
            &["downloads", "dashboard"]
        }
        "strm" => &["strm", "dashboard"],
        "emby" | "playback" | "playback_route" => &["emby", "playback", "dashboard"],
        "config" => &["config", "dashboard"],
        _ => &[],
    }
}

impl AppState {
    pub async fn initialize(config_path: PathBuf, db: Database) -> Result<Self> {
        let cfg = HexgateConfig::load_or_default(&config_path)?;
        let jwt_secret = resolve_or_persist_secret_file(
            &config_path,
            Some("JWT_SECRET"),
            &cfg.server.jwt_secret,
            ".jwt_secret",
        )?;
        let strm_sign_secret = resolve_or_persist_secret_file(
            &config_path,
            Some("HEXGATE_STRM_SIGN_SECRET"),
            "",
            ".strm_sign_secret",
        )?;

        let config_arc = Arc::new(RwLock::new(cfg.clone()));
        let store = db.store();
        let events = EventBus::new(1024);
        let budgets = AccountBudgetRegistry::new();
        let pool115 = Pool115::new(budgets.clone());
        let drivers = DriverRegistry::new();

        let mut services = ServicesHub::new(store.clone(), pool115.clone(), drivers.clone());
        if !cfg.emby.url.trim().is_empty() {
            services.segments = services.segments.with_emby_config(cfg.emby.clone());
        }

        // Spawn LogBatcher with anomaly-notification hook (automatically attaches flusher to `store`).
        let log_hook =
            build_anomaly_notification_hook(config_arc.clone(), services.notifications.clone());
        let logs = LogBatcher::spawn_with_hook(store.clone(), Some(log_hook));

        let runtime_tasks = TaskRuntimeRegistry::new();
        let (shutdown_tx, _shutdown_rx) = watch::channel(false);

        let strm = StrmGenerator::new(store.clone(), events.clone());
        strm.set_system_host(cfg.system.host.clone());
        let incremental = IncrementalSyncer::new(store.clone(), Arc::new(strm.clone()));
        let notifier = MediaServerNotifier::new();
        let upload = UploadQueue::new(store.clone(), events.clone(), cfg.upload.concurrency.max(1))
            .with_runtime_registry(runtime_tasks.clone());
        let subscription = SubscriptionEngine::new(store.clone());
        let open_anon_client = Open115Client::new("", "")?;

        // P0 #2: Disable automatic gzip decompression on reverse-proxy & CDN streaming clients so
        // compressed upstream bodies pass through transparently without Content-Length corruption.
        let proxy_http = reqwest::Client::builder()
            .no_gzip()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .connect_timeout(Duration::from_secs(10))
            .pool_max_idle_per_host(32)
            .build()
            .unwrap_or_default();
        let cdn_http = reqwest::Client::builder()
            .no_gzip()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .connect_timeout(Duration::from_secs(15))
            .pool_max_idle_per_host(32)
            .build()
            .unwrap_or_default();
        let cdn_http_insecure = reqwest::Client::builder()
            .no_gzip()
            .danger_accept_invalid_certs(true)
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .connect_timeout(Duration::from_secs(15))
            .pool_max_idle_per_host(32)
            .build()
            .unwrap_or_default();

        let tmdb_client_cache: Arc<RwLock<Option<Arc<TmdbClient>>>> = Arc::new(RwLock::new(None));
        let douban_client_cache: Arc<RwLock<Option<Arc<DoubanClient>>>> =
            Arc::new(RwLock::new(None));

        // P0 #31: Attach real 115 rapid-upload prober and post-upload STRM/Organizer/Emby hook.
        upload.set_rapid_prober(Some(Arc::new(Server115RapidProber {
            pool115: pool115.clone(),
        })));
        upload.add_post_upload_hook(Arc::new(ServerPostUploadHook {
            config: config_arc.clone(),
            store: store.clone(),
            logs: logs.clone(),
            events: events.clone(),
            pool115: pool115.clone(),
            drivers: drivers.clone(),
            strm: strm.clone(),
            notifier: notifier.clone(),
            tmdb_client: tmdb_client_cache.clone(),
            douban_client: douban_client_cache.clone(),
        }));

        let grace_worker = Arc::new(GraceWorker::new(
            services.economy.clone(),
            Duration::from_secs(3600),
        ));
        let payment_reconciler = Arc::new(PaymentReconciler::new(services.payment.clone()));

        // Wire 115 cookie failure hook -> structured hexlog.v1 + SSE + anomaly notification
        {
            let hook_logs = logs.clone();
            let hook_events = events.clone();
            pool115.set_cookie_failure_hook(Some(Arc::new(move |acct: &str, reason: &str| {
                let message = format!("115 账号「{acct}」Cookie 失效，已触发保护性停用: {reason}");
                let ev = HexLogEvent::new("error", "115", "p115.cookie_failure")
                    .narrative(&message)
                    .group(
                        "账号",
                        [
                            HexLogFact::text("名称", acct),
                            HexLogFact::text("原因", reason),
                        ],
                    )
                    .data("account", json!(acct))
                    .data("reason", json!(reason));
                let meta = ev.metadata_value().unwrap_or(Value::Null);
                hook_logs.push_system_log(SystemLogEntry {
                    level: "error".into(),
                    category: "115".into(),
                    message: message.clone(),
                    metadata: ev.metadata_json(),
                });
                hook_events.publish(
                    "logs",
                    json!({
                        "level": "error",
                        "category": "115",
                        "message": message,
                        "metadata": meta,
                    }),
                );
                hook_events.publish("dashboard", json!({ "cookie_failure": acct }));
            })));
        }

        let state = Self {
            config_path,
            config: config_arc,
            db,
            store,
            logs,
            events,
            budgets,
            pool115,
            drivers,
            strm,
            incremental,
            notifier,
            upload,
            subscription,
            services,
            sources: Arc::new(DashMap::new()),
            downloaders: Arc::new(DashMap::new()),
            qr_sessions: Arc::new(DashMap::new()),
            runtime_tasks,
            shutdown_tx,
            pt_keepalive: Arc::new(PtKeepaliveEngine::new()),
            rate_limiter: Arc::new(PublicRateLimiter::new()),
            cdn_guard: Arc::new(CdnOutboundGuard::default()),
            read_slot_guard: Arc::new(DeviceReadSlotGuard::new(cfg.cookies.max_read_slots)),
            grace_worker,
            payment_reconciler,
            organizer_cancels: Arc::new(DashMap::new()),
            pt_payload_tokens: Arc::new(DashMap::new()),
            scheduler_bridge: Arc::new(RwLock::new(None)),
            emby_token_cache: Arc::new(DashMap::new()),
            emby_source_cache: Arc::new(DashMap::new()),
            emby_item_user_cache: Arc::new(DashMap::new()),
            emby_host_dns_cache: Arc::new(DashMap::new()),
            plugin_stream_modes: Arc::new(DashMap::new()),
            proxy_http,
            cdn_http,
            cdn_http_insecure,
            tmdb_client: tmdb_client_cache,
            douban_client: douban_client_cache,
            reconcile_binding_lock: Arc::new(tokio::sync::Mutex::new(())),
            qr_pan_client: Arc::new(RwLock::new((String::new(), None))),
            open_anon_client,
            jwt_secret: Arc::new(RwLock::new(jwt_secret)),
            strm_sign_secret: Arc::new(RwLock::new(strm_sign_secret)),
        };

        state.sync_runtime_from_config()?;
        // Synchronously finish async HexPool config sync during async initialization
        state.services.hexpool.update_config(cfg.hexpool.clone()).await;

        // Reconcile all 115 account & STRM task binding generations on startup
        let _ = state
            .reconcile_all_115_binding_generations(&cfg, "startup_reconcile")
            .await;

        Ok(state)
    }

    pub fn jwt_secret(&self) -> String {
        self.jwt_secret.read().clone()
    }

    pub fn strm_sign_secret(&self) -> String {
        self.strm_sign_secret.read().clone()
    }

    pub fn strm_sign_secret_bytes(&self) -> Vec<u8> {
        self.strm_sign_secret.read().as_bytes().to_vec()
    }

    /// Subscribe to the server graceful-shutdown watch channel (for SSE, WebSockets, and background workers).
    pub fn shutdown_rx(&self) -> watch::Receiver<bool> {
        self.shutdown_tx.subscribe()
    }

    /// Return the resolved data directory (parent of `config_path`, or `./data`).
    pub fn data_dir(&self) -> PathBuf {
        self.config_path
            .parent()
            .filter(|p| !p.as_os_str().is_empty())
            .map(Path::to_path_buf)
            .unwrap_or_else(|| PathBuf::from("./data"))
    }

    /// Write a system log entry to `LogBatcher` with `hexgate.log.v1` structured JSON metadata
    /// and immediately broadcast on flat SSE `"logs"` + related domain topics.
    pub fn emit_system_log(
        &self,
        level: &str,
        category: &str,
        message: impl Into<String>,
        metadata: Option<Value>,
    ) {
        let msg = message.into();
        let structured_meta = match metadata {
            Some(val)
                if val
                    .get("schema")
                    .and_then(Value::as_str)
                    .is_some_and(|s| s == HEXLOG_SCHEMA_VERSION) =>
            {
                Some(val)
            }
            Some(Value::Object(map)) => {
                let action = map
                    .get("action")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .map(str::to_owned)
                    .unwrap_or_else(|| {
                        format!(
                            "{}.{}",
                            category.trim().to_ascii_lowercase(),
                            level.trim().to_ascii_lowercase()
                        )
                    });
                let mut ev = HexLogEvent::new(level, category, action).narrative(&msg);
                for (k, v) in map {
                    if k != "action" && k != "schema" && !v.is_null() {
                        ev = ev.data(k, v);
                    }
                }
                ev.metadata_value()
            }
            Some(other) if !other.is_null() => {
                let action = format!(
                    "{}.{}",
                    category.trim().to_ascii_lowercase(),
                    level.trim().to_ascii_lowercase()
                );
                HexLogEvent::new(level, category, action)
                    .narrative(&msg)
                    .data("detail", other)
                    .metadata_value()
            }
            _ => {
                let action = format!(
                    "{}.{}",
                    category.trim().to_ascii_lowercase(),
                    level.trim().to_ascii_lowercase()
                );
                HexLogEvent::new(level, category, action)
                    .narrative(&msg)
                    .metadata_value()
            }
        };

        let meta_str = structured_meta
            .as_ref()
            .map(|v| v.to_string())
            .unwrap_or_default();
        self.logs.push_system_log(SystemLogEntry {
            level: level.to_owned(),
            category: category.to_owned(),
            message: msg.clone(),
            metadata: meta_str,
        });
        let payload = json!({
            "level": level,
            "category": category,
            "message": msg,
            "metadata": structured_meta.unwrap_or(Value::Null),
        });
        self.emit_topic_event("logs", payload.clone());
        for related in related_topics_for_log_category(category) {
            self.emit_topic_event(related, payload.clone());
        }
    }

    /// Emit a rich pre-built `hexgate.log.v1` structured narrative event.
    pub fn emit_hexlog(&self, event: &HexLogEvent) {
        if event.message().trim().is_empty() {
            return;
        }
        self.emit_system_log(
            event.level(),
            event.category(),
            event.message().to_owned(),
            event.metadata_value(),
        );
    }

    /// Broadcast an SSE domain event using Go-compatible flat topic names
    /// (`"dashboard"`, `"playback"`, `"emby"`, `"strm"`, `"config"`, `"subscriptions"`,
    /// `"downloads"`, `"preferences"`, `"logs"`).
    pub fn emit_topic_event(&self, topic: &str, payload: Value) {
        let norm = topic.trim().to_ascii_lowercase();
        if norm.is_empty() {
            return;
        }
        self.events.publish(norm, payload);
    }

    /// Clone the current in-memory configuration snapshot without holding the `RwLock` read guard.
    pub fn config_snapshot(&self) -> HexgateConfig {
        self.config.read().clone()
    }

    /// Return the current on-disk SHA-256 config revision matching `HexgateConfig::save_to_file_if_match`.
    pub fn config_revision(&self) -> String {
        match std::fs::read(&self.config_path) {
            Ok(bytes) => compute_config_revision_bytes(&bytes),
            Err(_) => compute_config_revision_bytes(&[]),
        }
    }

    /// Optimistically locked atomic config persistence using Stage 1A `flock` + `save_to_file_if_match`,
    /// followed by live runtime reload and `"config"` SSE notification.
    pub fn persist_config(
        &self,
        expected_rev: Option<&str>,
        mut new_cfg: HexgateConfig,
    ) -> Result<String> {
        new_cfg.normalize_legacy_fields();
        let new_rev = new_cfg.save_to_file_if_match(&self.config_path, expected_rev)?;
        if !new_cfg.server.jwt_secret.trim().is_empty() {
            *self.jwt_secret.write() = new_cfg.server.jwt_secret.trim().to_owned();
        }
        let old_cfg = self.config.read().clone();
        *self.config.write() = new_cfg.clone();
        self.sync_runtime_from_config()?;
        self.emit_topic_event("config", json!({ "revision": new_rev }));
        // Trigger async post-save reconciliation in background when running under Tokio
        // (callers that need completion before returning may also await `after_config_saved`).
        if let Ok(handle) = tokio::runtime::Handle::try_current() {
            let st = self.clone();
            handle.spawn(async move {
                let _ = st
                    .reconcile_all_115_binding_generations(&new_cfg, "config_saved")
                    .await;
                let _ = old_cfg;
            });
        }
        Ok(new_rev)
    }

    /// Register or replace the live background `SchedulerBridge` (called by `scheduler.rs` on startup).
    pub fn set_scheduler_bridge(&self, bridge: Arc<dyn SchedulerBridge>) {
        *self.scheduler_bridge.write() = Some(bridge);
    }

    /// Obtain the active `SchedulerBridge` if background scheduling is running.
    pub fn scheduler_bridge(&self) -> Option<Arc<dyn SchedulerBridge>> {
        self.scheduler_bridge.read().clone()
    }

    /// Start (or replace) a cooperative cancellation flag for a running organizer task.
    pub fn start_organizer_cancel_token(&self, task_index: usize) -> Arc<AtomicBool> {
        let token = Arc::new(AtomicBool::new(false));
        self.organizer_cancels.insert(task_index, token.clone());
        token
    }

    /// Signal cancellation for a running organizer task. Returns `true` if a live token existed.
    pub fn cancel_organizer_task(&self, task_index: usize) -> bool {
        if let Some(entry) = self.organizer_cancels.get(&task_index) {
            entry.value().store(true, Ordering::SeqCst);
            true
        } else {
            false
        }
    }

    /// Clean up the cancellation token once an organizer task finishes.
    pub fn finish_organizer_cancel_token(&self, task_index: usize) {
        self.organizer_cancels.remove(&task_index);
    }

    /// Mint an ephemeral server-side PT payload token (`hexgate-payload://<random_hex>`, 30-min TTL,
    /// bounded to 4096 entries) so PT passkey download URLs are never leaked to browser clients.
    pub fn issue_payload_token(&self, real_download_url: String) -> String {
        let trimmed = real_download_url.trim().to_owned();
        if trimmed.is_empty() {
            return String::new();
        }
        let now = Instant::now();
        if self.pt_payload_tokens.len() >= PT_PAYLOAD_TOKEN_MAX_ENTRIES {
            self.pt_payload_tokens.retain(|_, (_, exp)| now < *exp);
            if self.pt_payload_tokens.len() >= PT_PAYLOAD_TOKEN_MAX_ENTRIES {
                let to_drop: Vec<String> = self
                    .pt_payload_tokens
                    .iter()
                    .take((PT_PAYLOAD_TOKEN_MAX_ENTRIES / 2).max(1))
                    .map(|e| e.key().clone())
                    .collect();
                for k in to_drop {
                    self.pt_payload_tokens.remove(&k);
                }
            }
        }
        let mut buf = [0u8; 16];
        OsRng.fill_bytes(&mut buf);
        let token = format!("{PT_PAYLOAD_TOKEN_PREFIX}{}", hex::encode(buf));
        self.pt_payload_tokens
            .insert(token.clone(), (trimmed, now + PT_PAYLOAD_TOKEN_TTL));
        token
    }

    /// Resolve a previously minted PT payload token back to its real download URL if unexpired.
    pub fn resolve_payload_token(&self, token: &str) -> Option<String> {
        let key = token.trim();
        if key.is_empty() {
            return None;
        }
        let lookup_key = if key.starts_with(PT_PAYLOAD_TOKEN_PREFIX)
            || self.pt_payload_tokens.contains_key(key)
        {
            key.to_owned()
        } else {
            format!("{PT_PAYLOAD_TOKEN_PREFIX}{key}")
        };
        let now = Instant::now();
        if let Some(entry) = self.pt_payload_tokens.get(&lookup_key)
            && now < entry.value().1
        {
            return Some(entry.value().0.clone());
        }
        self.pt_payload_tokens.remove(&lookup_key);
        None
    }

    /// Return a shared cached `Arc<TmdbClient>` when `organizer.tmdb_api_key` is configured,
    /// reusing the existing client whenever `TmdbClient::matches_config` holds and rebuilding on change.
    pub fn shared_tmdb_client(&self) -> Option<Arc<TmdbClient>> {
        let (api_key, lang, region, proxy) = {
            let cfg = self.config.read();
            let proxy = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());
            (
                cfg.organizer.tmdb_api_key.trim().to_owned(),
                cfg.organizer.tmdb_language.clone(),
                cfg.organizer.region.clone(),
                proxy,
            )
        };
        if api_key.is_empty() {
            *self.tmdb_client.write() = None;
            return None;
        }
        {
            let guard = self.tmdb_client.read();
            if let Some(ref cached) = *guard
                && cached.matches_config(&api_key, &lang, &region, proxy.as_deref())
            {
                return Some(cached.clone());
            }
        }
        let built = Arc::new(TmdbClient::with_options(
            &api_key,
            &lang,
            &region,
            proxy.as_deref(),
        ));
        *self.tmdb_client.write() = Some(built.clone());
        Some(built)
    }

    /// Return a shared cached `Arc<DoubanClient>`, reusing the existing client whenever
    /// `DoubanClient::matches_config` holds and rebuilding only when `system.proxy` changes.
    pub fn shared_douban_client(&self) -> Arc<DoubanClient> {
        let proxy = {
            let cfg = self.config.read();
            (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone())
        };
        {
            let guard = self.douban_client.read();
            if let Some(ref cached) = *guard
                && cached.matches_config(proxy.as_deref())
            {
                return cached.clone();
            }
        }
        let built = Arc::new(DoubanClient::with_proxy(proxy.as_deref()));
        *self.douban_client.write() = Some(built.clone());
        built
    }

    /// Refresh or evict cached TMDB / Douban clients when configuration changes.
    pub fn refresh_metadata_clients(&self) {
        let _ = self.shared_tmdb_client();
        let _ = self.shared_douban_client();
    }

    /// Build a configured `TmdbClient` honoring `organizer.tmdb_api_key`, `tmdb_language`, `region`, and `system.proxy`.
    pub fn tmdb_client(&self) -> TmdbClient {
        let cfg = self.config.read();
        let proxy = (!cfg.system.proxy.trim().is_empty()).then_some(cfg.system.proxy.as_str());
        TmdbClient::with_options(
            &cfg.organizer.tmdb_api_key,
            &cfg.organizer.tmdb_language,
            &cfg.organizer.region,
            proxy,
        )
    }

    /// Build a configured `DoubanClient` honoring `system.proxy`.
    pub fn douban_client(&self) -> DoubanClient {
        let cfg = self.config.read();
        let proxy = (!cfg.system.proxy.trim().is_empty()).then_some(cfg.system.proxy.as_str());
        DoubanClient::with_proxy(proxy)
    }

    /// Reconcile binding generations across `"115:global"`, every configured 115 main/guest/open/plugin
    /// account (`115:account:<name>`), and every STRM task (`strm:task:<idx>`).
    ///
    /// Whenever any binding fingerprint or STRM root path changes:
    /// - Evicts stale `path_pickcode` rows before the new generation
    /// - Resets incremental life-event cursors for bumped scopes/accounts
    /// - Clears `pool115` direct-link cache
    pub async fn reconcile_all_115_binding_generations(
        &self,
        cfg: &HexgateConfig,
        reason: &str,
    ) -> Vec<(String, i64)> {
        let _guard = self.reconcile_binding_lock.lock().await;
        let mut account_fps: BTreeMap<String, String> = BTreeMap::new();

        for inst in &cfg.plugins.instances {
            if !inst.enabled {
                continue;
            }
            let kind = inst.plugin_type.trim().to_ascii_lowercase();
            if kind != "115" && kind != "p115" {
                continue;
            }
            let name = if !inst.name.trim().is_empty() {
                inst.name.trim().to_owned()
            } else {
                inst.id.trim().to_owned()
            };
            if name.is_empty() {
                continue;
            }
            let raw_cookie = if !inst.token.trim().is_empty() {
                inst.token.trim().to_owned()
            } else {
                inst.extra
                    .get("cookie")
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .trim()
                    .to_owned()
            };
            let fp = cookie_binding_fingerprint(&raw_cookie);
            if !fp.is_empty() {
                account_fps.entry(name).or_insert(fp);
            }
        }

        let mut first_main_fp = String::new();
        for (idx, acct) in cfg.cookies.main_cookies.iter().enumerate() {
            if !acct.enabled || acct.cookie.trim().is_empty() {
                continue;
            }
            let fp = account_binding_fingerprint(acct);
            if fp.is_empty() {
                continue;
            }
            if first_main_fp.is_empty() {
                first_main_fp = fp.clone();
            }
            let name = if acct.name.trim().is_empty() {
                format!("主账号 #{}", idx + 1)
            } else {
                acct.name.trim().to_owned()
            };
            account_fps.entry(name).or_insert(fp);
        }

        for (idx, acct) in cfg.cookies.guest_cookies.iter().enumerate() {
            if !acct.enabled || acct.cookie.trim().is_empty() {
                continue;
            }
            let fp = account_binding_fingerprint(acct);
            if fp.is_empty() {
                continue;
            }
            let name = if acct.name.trim().is_empty() {
                format!("游客账号 #{}", idx + 1)
            } else {
                acct.name.trim().to_owned()
            };
            account_fps.entry(name).or_insert(fp);
        }

        for (idx, acc) in cfg.open_platform.accounts.iter().enumerate() {
            if !acc.enabled
                || (acc.refresh_token.trim().is_empty() && acc.access_token.trim().is_empty())
            {
                continue;
            }
            let fp = open115_binding_fingerprint(&acc.access_token, &acc.refresh_token);
            if fp.is_empty() {
                continue;
            }
            let name = if acc.name.trim().is_empty() {
                format!("Open115 #{}", idx + 1)
            } else {
                acc.name.trim().to_owned()
            };
            account_fps.entry(name).or_insert(fp);
        }

        let mut bumped: Vec<(String, i64)> = Vec::new();
        let mut bumped_driver_names: HashMap<String, i64> = HashMap::new();

        // 1. Reconcile global 115 scope (`115:global`)
        if !first_main_fp.is_empty()
            && let Ok((new_gen, did_bump)) = self
                .store
                .ensure_and_check_binding_generation(
                    BINDING_GENERATION_GLOBAL_SCOPE,
                    &first_main_fp,
                    "/",
                    reason,
                )
                .await
            && did_bump
        {
            bumped.push((BINDING_GENERATION_GLOBAL_SCOPE.to_owned(), new_gen));
        }

        // 2. Reconcile every configured 115 account scope (`115:account:<name>`)
        for (name, fp) in &account_fps {
            let scope = binding_scope_for_account(name);
            if let Ok((new_gen, did_bump)) = self
                .store
                .ensure_and_check_binding_generation(&scope, fp, "", reason)
                .await
                && did_bump
            {
                bumped.push((scope, new_gen));
                bumped_driver_names.insert(name.clone(), new_gen);
            }
        }

        // 3. Reconcile every STRM task scope (`strm:task:<idx>`)
        for (idx, task) in cfg.strm.tasks.iter().enumerate() {
            let scope = binding_scope_for_strm_task(idx);
            let drv = task.storage_name.trim();
            let fp = if !drv.is_empty() {
                account_fps.get(drv).cloned().unwrap_or_default()
            } else {
                first_main_fp.clone()
            };
            if let Ok((new_gen, did_bump)) = self
                .store
                .ensure_and_check_binding_generation(&scope, &fp, task.path.trim(), reason)
                .await
                && did_bump
            {
                bumped.push((scope, new_gen));
                if !drv.is_empty() {
                    bumped_driver_names
                        .entry(drv.to_owned())
                        .and_modify(|prev| *prev = (*prev).max(new_gen))
                        .or_insert(new_gen);
                }
            }
        }

        if !bumped.is_empty() {
            let max_bumped = bumped.iter().map(|(_, g)| *g).max().unwrap_or(1);
            let high_water = self
                .store
                .get_binding_generation_high_water()
                .await
                .unwrap_or(max_bumped)
                .max(max_bumped);

            let _ = self
                .store
                .delete_path_pickcode_before_generation(high_water)
                .await;
            for (scope, new_gen) in &bumped {
                let _ = self
                    .store
                    .reset_cursor_for_generation(scope, *new_gen)
                    .await;
            }
            for (drv_name, new_gen) in &bumped_driver_names {
                let _ = self
                    .store
                    .reset_cursor_for_generation(drv_name, *new_gen)
                    .await;
            }
            self.pool115.clear_direct_cache();

            let scopes_text = bumped
                .iter()
                .map(|(s, _)| s.as_str())
                .collect::<Vec<_>>()
                .join("、");
            info!(
                high_water,
                scopes = %scopes_text,
                reason,
                "115 binding generation bumped; purged stale pickcode/direct caches and reset life-event cursors"
            );
            let ev = HexLogEvent::new("warn", "115", "115.binding_generation_bumped")
                .narrative(format!(
                    "检测到 115 账号或绑定目录变更，已推进绑定代际号至 #{high_water} 并作废旧缓存"
                ))
                .group(
                    "代际隔离",
                    [
                        HexLogFact::mono("全局高水位", format!("#{high_water}")),
                        HexLogFact::text("受影响绑定", scopes_text),
                    ],
                )
                .data("high_water", json!(high_water))
                .data("reason", json!(reason));
            self.emit_hexlog(&ev);
            self.emit_topic_event(
                "strm",
                json!({ "binding_generation": high_water, "reason": reason }),
            );
            self.emit_topic_event(
                "playback",
                json!({ "binding_generation": high_water, "reason": reason }),
            );
        }

        bumped
    }

    /// Drain newly auto-disabled 115 accounts from `Pool115` and atomically persist `enabled = false`
    /// into `config.yaml` for permanent (`!ev.temporary`) failures (P0 #17).
    pub async fn persist_disabled_115_accounts(&self) -> usize {
        let events = self.pool115.drain_disabled_accounts();
        let permanent: Vec<_> = events.into_iter().filter(|ev| !ev.temporary).collect();
        if permanent.is_empty() {
            return 0;
        }

        let mut next_cfg = self.config.read().clone();
        let mut disabled_events = Vec::new();

        for ev in permanent {
            let target = ev.account_name.trim();
            if target.is_empty() {
                continue;
            }
            let mut matched = false;
            for (idx, acct) in next_cfg.cookies.main_cookies.iter_mut().enumerate() {
                if !acct.enabled {
                    continue;
                }
                let slot_matches = acct.name.trim().eq_ignore_ascii_case(target)
                    || (acct.name.trim().is_empty()
                        && (format!("admin#{}", idx + 1).eq_ignore_ascii_case(target)
                            || format!("main-{}", idx + 1).eq_ignore_ascii_case(target)
                            || format!("主账号 #{}", idx + 1).eq_ignore_ascii_case(target)));
                if slot_matches {
                    acct.enabled = false;
                    matched = true;
                    break;
                }
            }
            if !matched {
                for (idx, acct) in next_cfg.cookies.guest_cookies.iter_mut().enumerate() {
                    if !acct.enabled {
                        continue;
                    }
                    let slot_matches = acct.name.trim().eq_ignore_ascii_case(target)
                        || (acct.name.trim().is_empty()
                            && (format!("guest#{}", idx + 1).eq_ignore_ascii_case(target)
                                || format!("guest-{}", idx + 1).eq_ignore_ascii_case(target)
                                || format!("游客账号 #{}", idx + 1).eq_ignore_ascii_case(target)));
                    if slot_matches {
                        acct.enabled = false;
                        matched = true;
                        break;
                    }
                }
            }
            if !matched {
                for inst in &mut next_cfg.plugins.instances {
                    if !inst.enabled {
                        continue;
                    }
                    let kind = inst.plugin_type.trim().to_ascii_lowercase();
                    if (kind == "115" || kind == "p115")
                        && (inst.name.trim().eq_ignore_ascii_case(target)
                            || inst.id.trim().eq_ignore_ascii_case(target))
                    {
                        inst.enabled = false;
                        matched = true;
                        break;
                    }
                }
            }
            if matched {
                disabled_events.push(ev);
            }
        }

        if disabled_events.is_empty() {
            return 0;
        }

        if let Err(e) = self.persist_config(None, next_cfg) {
            warn!(error = %e, "failed to persist auto-disabled 115 accounts to config.yaml");
            return 0;
        }

        for ev in &disabled_events {
            let log_ev = HexLogEvent::new("warn", "115", "115.cookie_auto_disabled")
                .narrative(format!(
                    "已自动禁用并持久化失效的 115 Cookie 账号「{}」（原因：{}）",
                    ev.account_name, ev.reason
                ))
                .group(
                    "账号",
                    [
                        HexLogFact::text("名称", &ev.account_name),
                        HexLogFact::text("禁用原因", &ev.reason),
                    ],
                )
                .data("account", json!(ev.account_name))
                .data("reason", json!(ev.reason));
            self.emit_hexlog(&log_ev);
        }

        disabled_events.len()
    }

    /// Complete post-config-save runtime synchronization (P0 #15, #17, #21):
    /// updates STRM system host, Emby/MediaSegments config (clearing when URL is blank),
    /// 115 pool + daily_budget + DriverRegistry (via Stage 2B `from_plugin_instance` + TLS flags),
    /// binding generations, cached TMDB/Douban clients, HexPool, Payment, Economy & Emby watchers.
    pub async fn after_config_saved(&self, old_cfg: &HexgateConfig, new_cfg: &HexgateConfig) {
        self.strm.set_system_host(new_cfg.system.host.clone());
        if new_cfg.emby.url.trim().is_empty() {
            self.services.segments.clear_emby_config();
        } else {
            self.services.segments.update_emby_config(new_cfg.emby.clone());
        }

        if let Err(e) = self.sync_runtime_from_config() {
            warn!(error = %e, "sync_runtime_from_config failed during after_config_saved");
        }

        self.services
            .hexpool
            .update_config(new_cfg.hexpool.clone())
            .await;

        let _ = self
            .reconcile_all_115_binding_generations(new_cfg, "config_saved")
            .await;

        if old_cfg.organizer.tmdb_api_key != new_cfg.organizer.tmdb_api_key
            || old_cfg.organizer.tmdb_language != new_cfg.organizer.tmdb_language
            || old_cfg.organizer.region != new_cfg.organizer.region
            || old_cfg.system.proxy != new_cfg.system.proxy
        {
            self.refresh_metadata_clients();
        }

        if old_cfg.emby.url != new_cfg.emby.url {
            self.emby_host_dns_cache.clear();
        }

        // Notify watchers (`EmbyStrmWatcher`, `UploadWatcherController`) of updated config
        self.emit_topic_event("config", json!({ "reloaded": true }));
    }

    /// Look up the configured `stream_mode` (`"proxy"`, `"redirect"`, `"auto"`) for a registered storage name.
    pub fn storage_stream_mode(&self, storage: &str) -> Option<String> {
        self.plugin_stream_modes
            .get(storage.trim())
            .map(|v| v.value().clone())
    }

    /// Hot-reload 115 pool, storage drivers, resource sources, downloaders, and domain services from config.
    pub fn sync_runtime_from_config(&self) -> Result<usize> {
        let cfg = self.config.read().clone();
        let proxy = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());

        // 1. Sync 115 Cookie pool with full Stage 2A Go V2 4-tier routing policy & daily_budget
        let active = self
            .pool115
            .sync_cookies_config(&cfg.cookies, proxy.as_deref())?;

        // Keep STRM generator system host & playback guards / metadata clients synchronized
        self.strm.set_system_host(cfg.system.host.clone());
        self.read_slot_guard.set_max_slots(cfg.cookies.max_read_slots);
        self.services.playbackstate.configure_detail_preheat(
            cfg.emby.detail_preheat_enabled,
            cfg.emby.effective_detail_preheat_debounce_ms(),
        );
        self.refresh_metadata_clients();

        self.drivers.clear();
        self.sources.clear();
        self.downloaders.clear();
        self.plugin_stream_modes.clear();

        // 2. Register 115 storage driver: assemble DualDriver115 when Open Platform account + Cookie exist
        if let Some(primary) = self.pool115.primary_driver() {
            let open_client_opt = cfg
                .open_platform
                .accounts
                .iter()
                .find(|a| {
                    a.enabled
                        && (!a.access_token.trim().is_empty() || !a.refresh_token.trim().is_empty())
                })
                .and_then(|acc| {
                    Open115Client::new(&acc.access_token, &acc.refresh_token)
                        .ok()
                        .map(|c| Arc::new(c.with_client_id(&cfg.open_platform.client_id)))
                });
            if let Some(open_client) = open_client_opt {
                let dual = DualDriver115::new(primary, Some(open_client));
                self.drivers.register("115", Arc::new(dual));
            } else {
                self.drivers.register("115", primary);
            }
        }

        // 3. Always register local media directory as "local" driver if configured
        if !cfg.server.media_dir.trim().is_empty() {
            let local = LocalFsDriver::new("local", &cfg.server.media_dir);
            self.drivers.register("local", Arc::new(local));
        }

        // 4. Register all enabled plugin instances (6 cloud drivers, 5 sources, 2 downloaders)
        let state_dir = self.data_dir().join("plugins").join("state");
        for inst in cfg.plugins.instances.iter().filter(|i| i.enabled) {
            self.register_plugin_instance(inst, &state_dir, proxy.as_deref());
        }

        // 5. Sync configuration across ServicesHub domain services
        self.sync_services_from_config(&cfg, proxy.as_deref());

        Ok(active)
    }

    fn sync_services_from_config(&self, cfg: &HexgateConfig, proxy: Option<&str>) {
        // Payment
        let master_secret = std::env::var("HEXGATE_ENCRYPT_KEY")
            .ok()
            .filter(|s| !s.trim().is_empty())
            .unwrap_or_else(|| self.jwt_secret());
        let notify_base = if !cfg.payment.xorpay.notify_base_url.trim().is_empty() {
            cfg.payment.xorpay.notify_base_url.trim().to_owned()
        } else if !cfg.system.public_host.trim().is_empty() {
            cfg.system.public_host.trim().to_owned()
        } else {
            cfg.system.host.trim().to_owned()
        };
        if let Err(e) = self.services.payment.configure(
            cfg.payment.clone(),
            Some(cfg.emby.clone()),
            notify_base,
            master_secret.as_bytes(),
        ) {
            warn!(error = %e, "payment service configure skipped");
        }

        // Economy
        self.services.economy.configure_emby(cfg.emby.clone());

        // Emby Monitor
        self.services
            .monitor
            .update_monitor_config(cfg.emby_monitor.clone());
        self.services
            .monitor
            .update_emby_config(Some(cfg.emby.clone()));

        // IP Location
        self.services
            .iplocation
            .update_config(cfg.ip_location.clone());

        // Media Segments (clear Emby config if URL removed, else hot-reload)
        if cfg.emby.url.trim().is_empty() {
            self.services.segments.clear_emby_config();
        } else {
            self.services.segments.update_emby_config(cfg.emby.clone());
        }
        self.services
            .segments
            .update_config(cfg.emby.media_segments.clone(), proxy);

        // File Manager local roots
        if let Err(e) = self
            .services
            .filemanager
            .set_local_roots(&cfg.file_manager.local_roots)
        {
            warn!(error = %e, "filemanager local roots update skipped");
        }

        // HexPool (async update spawned cleanly when a Tokio runtime is active)
        if let Ok(handle) = tokio::runtime::Handle::try_current() {
            let hexpool = self.services.hexpool.clone();
            let hp_cfg = cfg.hexpool.clone();
            handle.spawn(async move {
                hexpool.update_config(hp_cfg).await;
            });
        }
    }

    fn register_plugin_instance(
        &self,
        inst: &PluginInstanceConfig,
        state_dir: &Path,
        global_proxy: Option<&str>,
    ) {
        let id = if inst.id.trim().is_empty() {
            inst.name.trim()
        } else {
            inst.id.trim()
        };
        if id.is_empty() {
            return;
        }
        let kind = inst.plugin_type.trim().to_ascii_lowercase();

        let extra_str = |key: &str| -> String {
            inst.extra
                .get(key)
                .and_then(|v| {
                    v.as_str()
                        .map(str::to_owned)
                        .or_else(|| v.as_i64().map(|n| n.to_string()))
                })
                .unwrap_or_default()
                .trim()
                .to_owned()
        };
        let extra_bool = |key: &str, default: bool| -> bool {
            inst.extra
                .get(key)
                .and_then(|v| {
                    v.as_bool().or_else(|| {
                        v.as_str().map(|s| {
                            matches!(s.trim().to_ascii_lowercase().as_str(), "true" | "1" | "yes")
                        })
                    })
                })
                .unwrap_or(default)
        };
        let extra_u64 = |key: &str, default: u64| -> u64 {
            inst.extra
                .get(key)
                .and_then(|v| {
                    v.as_u64()
                        .or_else(|| v.as_i64().and_then(|n| u64::try_from(n).ok()))
                        .or_else(|| v.as_str().and_then(|s| s.trim().parse().ok()))
                })
                .unwrap_or(default)
        };
        let extra_i32 = |key: &str, default: i32| -> i32 {
            inst.extra
                .get(key)
                .and_then(|v| {
                    v.as_i64()
                        .and_then(|n| i32::try_from(n).ok())
                        .or_else(|| v.as_str().and_then(|s| s.trim().parse().ok()))
                })
                .unwrap_or(default)
        };
        let extra_vec_str = |key: &str| -> Vec<String> {
            match inst.extra.get(key) {
                Some(v) if v.is_sequence() => v
                    .as_sequence()
                    .map(|seq| {
                        seq.iter()
                            .filter_map(|item| item.as_str().map(|s| s.trim().to_owned()))
                            .filter(|s| !s.is_empty())
                            .collect()
                    })
                    .unwrap_or_default(),
                Some(v) => v
                    .as_str()
                    .unwrap_or("")
                    .split([',', '\n', '\r'])
                    .map(|s| s.trim().to_owned())
                    .filter(|s| !s.is_empty())
                    .collect(),
                None => Vec::new(),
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

        // 1. Storage drivers (all 6 cloud drivers built via Stage 2B `::from_plugin_instance(...)`
        //    so `extra.access_token`, `root_path`, and `insecure_tls` are consistently honored).
        let effective_insecure_tls = inst.insecure_tls || extra_bool("insecure_tls", false);
        let mode = inst.stream_mode.trim().to_ascii_lowercase();
        let alias = inst.name.trim();

        match kind.as_str() {
            "webdav" if !inst.base_url.trim().is_empty() => {
                let drv = Arc::new(WebDavDriver::new_with_config(
                    WebDavConfig::from_plugin_instance(inst),
                ));
                if !mode.is_empty() {
                    self.plugin_stream_modes.insert(id.to_owned(), mode.clone());
                }
                self.drivers.register_webdav(id, drv.clone());
                if !alias.is_empty() && alias != id {
                    self.drivers.register_webdav(alias, drv);
                    if !mode.is_empty() {
                        self.plugin_stream_modes.insert(alias.to_owned(), mode);
                    }
                }
                return;
            }
            "openlist" | "alist" if !inst.base_url.trim().is_empty() => {
                let drv = Arc::new(OpenListDriver::new_with_config(
                    OpenListConfig::from_plugin_instance(inst),
                ));
                if !mode.is_empty() {
                    self.plugin_stream_modes.insert(id.to_owned(), mode.clone());
                }
                self.drivers.register_openlist(id, drv.clone());
                if !alias.is_empty() && alias != id {
                    self.drivers.register_openlist(alias, drv);
                    if !mode.is_empty() {
                        self.plugin_stream_modes.insert(alias.to_owned(), mode);
                    }
                }
                return;
            }
            _ => {}
        }

        let maybe_driver: Option<Arc<dyn StorageDriver>> = match kind.as_str() {
            "alipan" | "aliyun" => Some(Arc::new(AlipanDriver::new_with_config(
                AlipanConfig::from_plugin_instance(inst, Some(state_dir.to_path_buf())),
            ))),
            "123pan" | "pan123" => Some(Arc::new(Pan123Driver::new_with_config(
                Pan123Config::from_plugin_instance(inst, Some(state_dir.to_path_buf())),
            ))),
            "cloud189" | "189" => Some(Arc::new(Cloud189Driver::new_with_config(
                Cloud189Config::from_plugin_instance(inst, Some(state_dir.to_path_buf())),
            ))),
            "guangya" | "guangyapan" => Some(Arc::new(GuangyaDriver::new_with_config(
                GuangyaConfig::from_plugin_instance(inst, Some(state_dir.to_path_buf())),
            ))),
            "local" | "localfs" => {
                let root = if !inst.base_url.trim().is_empty() {
                    inst.base_url.trim().to_owned()
                } else {
                    extra_str("root_dir")
                };
                (!root.is_empty())
                    .then(|| Arc::new(LocalFsDriver::new(id, root)) as Arc<dyn StorageDriver>)
            }
            _ => None,
        };
        if let Some(drv) = maybe_driver {
            if !mode.is_empty() {
                self.plugin_stream_modes.insert(id.to_owned(), mode.clone());
            }
            self.drivers
                .register_with_tls(id, drv.clone(), effective_insecure_tls);
            if !alias.is_empty() && alias != id {
                self.drivers
                    .register_with_tls(alias, drv, effective_insecure_tls);
                if !mode.is_empty() {
                    self.plugin_stream_modes.insert(alias.to_owned(), mode);
                }
            }
            return;
        }

        // 2. Resource sources (all 5 sources via `from_config`)
        let maybe_source: Option<Arc<dyn ResourceSource>> = match kind.as_str() {
            "pansou" if !inst.base_url.trim().is_empty() => {
                let cfg = PanSouConfig {
                    id: id.to_owned(),
                    base_url: inst.base_url.clone(),
                    token: inst.token.clone(),
                    cloud_types: extra_vec_str("cloud_types"),
                    feed_keywords: extra_vec_str("feed_keywords"),
                    proxy_url: effective_proxy.clone(),
                    insecure_tls: inst.insecure_tls,
                    timeout_sec: extra_u64("timeout_sec", 20),
                };
                match PanSouSource::from_config(cfg) {
                    Ok(src) => Some(Arc::new(src)),
                    Err(e) => {
                        warn!(id, error = %e, "failed to initialize PanSouSource from_config");
                        None
                    }
                }
            }
            "dian115" | "nullbr" => {
                let token = if !inst.token.trim().is_empty() {
                    inst.token.clone()
                } else {
                    extra_str("api_key")
                };
                let mut cfg = Dian115Config {
                    id: id.to_owned(),
                    email: if !inst.username.trim().is_empty() {
                        inst.username.clone()
                    } else {
                        extra_str("email")
                    },
                    password: if !inst.password.trim().is_empty() {
                        inst.password.clone()
                    } else {
                        extra_str("password")
                    },
                    token,
                    accounts_text: extra_str("accounts_text"),
                    turnstile_solver_url: extra_str("turnstile_solver_url"),
                    turnstile_solver_key: extra_str("turnstile_solver_key"),
                    turnstile_timeout_sec: extra_u64("turnstile_timeout_sec", 45),
                    proxy_url: effective_proxy.clone(),
                    insecure_tls: inst.insecure_tls,
                    auto_unlock_paid: extra_bool("auto_unlock_paid", false),
                    max_unlock_cost_per_item: extra_i32("max_unlock_cost_per_item", 10),
                    daily_point_budget: extra_i32("daily_point_budget", 30),
                    min_points_reserve: extra_i32("min_points_reserve", 10),
                    daily_unlock_reserve: extra_i32("daily_unlock_reserve", 0),
                    include_offline: extra_bool("include_offline", true),
                    signin_mode: {
                        let m = extra_str("signin_mode");
                        if m.is_empty() {
                            "auto".to_owned()
                        } else {
                            m
                        }
                    },
                    max_unlocks_per_min: extra_u64("max_unlocks_per_min", 6) as usize,
                    state_dir: Some(state_dir.to_path_buf()),
                    ..Default::default()
                };
                if !inst.base_url.trim().is_empty() {
                    cfg.base_url = inst.base_url.clone();
                }
                match Dian115Source::from_config(cfg) {
                    Ok(src) => Some(Arc::new(src)),
                    Err(e) => {
                        warn!(id, error = %e, "failed to initialize Dian115Source from_config");
                        None
                    }
                }
            }
            "tg" | "telegram" => {
                let cfg = TgChannelConfig {
                    id: id.to_owned(),
                    channels: extra_vec_str("channels"),
                    channel_preset: extra_str("channel_preset"),
                    base_url: inst.base_url.clone(),
                    cloud_types: extra_vec_str("cloud_types"),
                    search_pages: extra_u64("search_pages", 2) as usize,
                    concurrency: extra_u64("concurrency", 4) as usize,
                    proxy_url: effective_proxy.clone(),
                    insecure_tls: inst.insecure_tls,
                    timeout_sec: extra_u64("timeout_sec", 20),
                    state_dir: Some(state_dir.to_path_buf()),
                };
                match TgChannelSource::from_config(cfg) {
                    Ok(src) => Some(Arc::new(src)),
                    Err(e) => {
                        warn!(id, error = %e, "failed to initialize TgChannelSource from_config");
                        None
                    }
                }
            }
            "anime" | "rss" | "mikan" | "nyaa" | "dmhy" => {
                let site_hint = {
                    let s = extra_str("site");
                    if !s.is_empty() {
                        s
                    } else if matches!(kind.as_str(), "mikan" | "nyaa" | "dmhy") {
                        kind.clone()
                    } else if inst.base_url.to_ascii_lowercase().contains("nyaa") {
                        "nyaa".to_owned()
                    } else if inst.base_url.to_ascii_lowercase().contains("dmhy") {
                        "dmhy".to_owned()
                    } else {
                        "mikan".to_owned()
                    }
                };
                let cfg = AnimeRssConfig {
                    id: id.to_owned(),
                    site: AnimeSite::parse_str(&site_hint),
                    base_url: inst.base_url.clone(),
                    custom_rss_url: extra_str("custom_rss_url"),
                    subgroups: extra_vec_str("subgroups"),
                    exclude_keywords: extra_vec_str("exclude_keywords"),
                    nyaa_category: extra_str("nyaa_category"),
                    nyaa_filter: extra_str("nyaa_filter"),
                    proxy_url: effective_proxy.clone(),
                    insecure_tls: inst.insecure_tls,
                    timeout_sec: extra_u64("timeout_sec", 20),
                };
                match AnimeRssSource::from_config(cfg) {
                    Ok(src) => Some(Arc::new(src)),
                    Err(e) => {
                        warn!(id, error = %e, "failed to initialize AnimeRssSource from_config");
                        None
                    }
                }
            }
            "pt" | "torznab" => {
                let token = if !inst.token.trim().is_empty() {
                    inst.token.clone()
                } else {
                    let cookie = extra_str("cookie");
                    if !cookie.is_empty() {
                        cookie
                    } else {
                        extra_str("api_key")
                    }
                };
                let driver_hint = {
                    let d = extra_str("driver");
                    if !d.is_empty() {
                        d
                    } else if kind == "torznab" {
                        "torznab".to_owned()
                    } else {
                        String::new()
                    }
                };
                let cfg = PtSourceConfig {
                    id: id.to_owned(),
                    site_id: {
                        let s = extra_str("site_id");
                        if !s.is_empty() { s } else { id.to_owned() }
                    },
                    driver: driver_hint,
                    base_url: inst.base_url.clone(),
                    api_url: extra_str("api_url"),
                    token: token.clone(),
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
                match PtSource::from_config(cfg) {
                    Ok(src) => Some(Arc::new(src)),
                    Err(e) => {
                        if !inst.base_url.trim().is_empty() {
                            warn!(
                                id,
                                error = %e,
                                "PtSource::from_config failed; falling back to legacy PtTorznabSource"
                            );
                            Some(Arc::new(PtTorznabSource::new(
                                id,
                                &inst.base_url,
                                token,
                                extra_str("cookie"),
                            )))
                        } else {
                            warn!(id, error = %e, "failed to initialize PtSource from_config");
                            None
                        }
                    }
                }
            }
            _ => None,
        };
        if let Some(src) = maybe_source {
            self.sources.insert(id.to_owned(), src);
            return;
        }

        // 3. Downloaders (qBittorrent / Transmission with defaults & insecure_tls)
        let maybe_dl: Option<Arc<dyn DownloaderClient>> = match kind.as_str() {
            "qbittorrent" | "qb" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(
                    QBittorrentClient::new(id, &inst.base_url, &inst.username, &inst.password)
                        .with_defaults(
                            extra_str("default_save_path"),
                            extra_str("default_category"),
                            inst.insecure_tls,
                        ),
                ))
            }
            "transmission" | "tr" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(
                    TransmissionClient::new(id, &inst.base_url, &inst.username, &inst.password)
                        .with_defaults(extra_str("default_save_path"), inst.insecure_tls),
                ))
            }
            _ => None,
        };
        if let Some(dl) = maybe_dl {
            self.downloaders.insert(id.to_owned(), dl);
        }
    }

    /// Convert a configured notification channel into a runtime `NotificationChannel`.
    pub fn build_notification_channel(
        cfg: &NotificationChannelConfig,
    ) -> Option<NotificationChannel> {
        match cfg.kind.trim().to_ascii_lowercase().as_str() {
            "telegram" | "tg"
                if !cfg.bot_token.trim().is_empty() && !cfg.chat_id.trim().is_empty() =>
            {
                Some(NotificationChannel::Telegram {
                    bot_token: cfg.bot_token.trim().to_owned(),
                    chat_id: cfg.chat_id.trim().to_owned(),
                })
            }
            "bark" if !cfg.endpoint.trim().is_empty() => Some(NotificationChannel::Bark {
                endpoint: cfg.endpoint.trim().to_owned(),
            }),
            "server_chan" | "serverchan" if !cfg.send_key.trim().is_empty() => {
                Some(NotificationChannel::ServerChan {
                    send_key: cfg.send_key.trim().to_owned(),
                })
            }
            "ding_talk" | "dingtalk" if !cfg.webhook_url.trim().is_empty() => {
                Some(NotificationChannel::DingTalk {
                    webhook_url: cfg.webhook_url.trim().to_owned(),
                })
            }
            "we_com" | "wecom" if !cfg.webhook_url.trim().is_empty() => {
                Some(NotificationChannel::WeCom {
                    webhook_url: cfg.webhook_url.trim().to_owned(),
                })
            }
            "webhook" => {
                let target = if !cfg.url.trim().is_empty() {
                    cfg.url.trim()
                } else {
                    cfg.webhook_url.trim()
                };
                (!target.is_empty()).then(|| NotificationChannel::Webhook {
                    url: target.to_owned(),
                    secret: (!cfg.secret.trim().is_empty()).then(|| cfg.secret.trim().to_owned()),
                })
            }
            _ => None,
        }
    }

    /// Send a notification to all enabled configured channels (both Rust `notifications` and Go `notification`).
    pub async fn notify_configured_channels(
        &self,
        msg: &NotificationMessage,
    ) -> (usize, Vec<String>) {
        let (go_cfg, channels) = {
            let cfg = self.config.read();
            let list: Vec<(String, NotificationChannel)> = cfg
                .notifications
                .channels
                .iter()
                .filter(|c| c.enabled)
                .filter_map(|c| {
                    let ch = Self::build_notification_channel(c)?;
                    let label = if !c.name.is_empty() {
                        c.name.clone()
                    } else if !c.id.is_empty() {
                        c.id.clone()
                    } else {
                        c.kind.clone()
                    };
                    Some((label, ch))
                })
                .collect();
            (cfg.notification.clone(), list)
        };

        let mut delivered = 0usize;
        let mut errors = Vec::new();
        for (label, ch) in channels {
            match self.services.notifications.send(&ch, msg).await {
                Ok(true) => delivered += 1,
                Ok(false) => {} // throttled
                Err(e) => errors.push(format!("{label}: {e}")),
            }
        }
        if go_cfg.enabled {
            let rich = RichNotificationMessage::from(msg);
            match self
                .services
                .notifications
                .send_go_config(&go_cfg, None, &rich)
                .await
            {
                Ok(n) => delivered += n,
                Err(e) => errors.push(format!("go_notification: {e}")),
            }
        }
        (delivered, errors)
    }

    pub fn save_config(&self, next: HexgateConfig) -> Result<()> {
        let _ = self.persist_config(None, next)?;
        Ok(())
    }

    pub fn primary_115_or_err(&self) -> Result<Arc<hexgate_p115::Driver115>> {
        self.pool115
            .primary_driver()
            .ok_or_else(|| HexError::NotFound("no enabled 115 account configured".into()))
    }

    /// Reuse a single `Pan115Client` (and its underlying HTTP/TLS connection pool) across QR
    /// login/status/poll routes, rebuilding only when `system.proxy` changes.
    pub fn shared_qr_pan_client(&self) -> Result<Pan115Client> {
        let proxy = self.config.read().system.proxy.trim().to_owned();
        {
            let guard = self.qr_pan_client.read();
            if guard.0 == proxy
                && let Some(ref client) = guard.1
            {
                return Ok(client.clone());
            }
        }
        let built = Pan115Client::new((!proxy.is_empty()).then_some(proxy.as_str()))?;
        let mut guard = self.qr_pan_client.write();
        *guard = (proxy, Some(built.clone()));
        Ok(built)
    }

    /// Reuse the shared anonymous `Open115Client` HTTP pool for OpenAPI QR & authorize flows.
    pub fn open_anon_client(&self) -> Open115Client {
        self.open_anon_client.clone()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn notification_log_filter_allows_success_and_error_and_drops_warn_or_noisy_events() {
        let mk = |level: &str, cat: &str, msg: &str, meta: &str| SystemLogEntry {
            level: level.into(),
            category: cat.into(),
            message: msg.into(),
            metadata: meta.into(),
        };
        assert!(should_notify_system_log(&mk("error", "115", "cookie failed", "")));
        assert!(should_notify_system_log(&mk("success", "organizer", "整理完成", "")));
        assert!(!should_notify_system_log(&mk("warn", "strm", "minor warn", "")));
        assert!(!should_notify_system_log(&mk("info", "strm", "info log", "")));
        assert!(!should_notify_system_log(&mk("success", "config", "配置已保存", "")));

        let shadow_zero = HexLogEvent::new("success", "emby", "emby.shadow_sync")
            .narrative("shadow sync")
            .data("saved", json!(0))
            .data("stale", json!(0))
            .metadata_json();
        assert!(!should_notify_system_log(&mk(
            "success",
            "emby",
            "shadow sync",
            &shadow_zero
        )));

        let shadow_changed = HexLogEvent::new("success", "emby", "emby.shadow_sync")
            .narrative("shadow sync")
            .data("saved", json!(3))
            .data("stale", json!(0))
            .metadata_json();
        assert!(should_notify_system_log(&mk(
            "success",
            "emby",
            "shadow sync",
            &shadow_changed
        )));
    }

    #[tokio::test]
    async fn app_state_payload_tokens_organizer_cancels_and_cached_metadata_clients() {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();

        // PT payload tokens
        let tok = state.issue_payload_token("https://pt.example.com/download.php?passkey=secret".into());
        assert!(tok.starts_with(PT_PAYLOAD_TOKEN_PREFIX));
        assert_eq!(
            state.resolve_payload_token(&tok).as_deref(),
            Some("https://pt.example.com/download.php?passkey=secret")
        );
        assert!(state.resolve_payload_token("missing-token").is_none());

        // Organizer cancel tokens
        let c0 = state.start_organizer_cancel_token(0);
        assert!(!c0.load(Ordering::SeqCst));
        assert!(state.cancel_organizer_task(0));
        assert!(c0.load(Ordering::SeqCst));
        assert!(!state.cancel_organizer_task(99));
        state.finish_organizer_cancel_token(0);
        assert!(!state.cancel_organizer_task(0));

        // Shared cached TMDB & Douban clients
        assert!(state.shared_tmdb_client().is_none());
        let d1 = state.shared_douban_client();
        let d2 = state.shared_douban_client();
        assert!(Arc::ptr_eq(&d1, &d2));

        state.config.write().organizer.tmdb_api_key = "key-1".into();
        let t1 = state.shared_tmdb_client().unwrap();
        let t2 = state.shared_tmdb_client().unwrap();
        assert!(Arc::ptr_eq(&t1, &t2));

        state.config.write().organizer.tmdb_api_key = "key-2".into();
        let t3 = state.shared_tmdb_client().unwrap();
        assert!(!Arc::ptr_eq(&t1, &t3));
    }
}
