//! Shared application state powering both standalone `hexgate-rs` and in-process Lux embedding.

use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{Duration, Instant};

use dashmap::DashMap;
use hexgate_core::budget::AccountBudgetRegistry;
use hexgate_core::config::{
    compute_config_revision_bytes, NotificationChannelConfig, PluginInstanceConfig,
};
use hexgate_core::{EventBus, HexError, HexgateConfig, Result, StorageDriver};
use hexgate_db::{Database, LogBatcher, Store, SystemLogEntry, SystemLogHook};
use hexgate_drivers::{
    AlipanConfig, AlipanDriver, Cloud189Config, Cloud189DriveType, Cloud189Driver,
    DriverRegistry, DualDriver115, GuangyaConfig, GuangyaDriver, LocalFsDriver, OpenListConfig,
    OpenListDriver, Pan123Config, Pan123Driver, WebDavConfig, WebDavDriver,
};
use hexgate_organizer::{DoubanClient, TmdbClient};
use hexgate_p115::{
    account_binding_fingerprint, Open115Client, Pan115Client, Pool115, QRCodeSession,
};
use hexgate_services::{
    NotificationChannel, NotificationMessage, NotificationService, RichNotificationMessage,
    ServicesHub,
};
use hexgate_sources::{
    AnimeRssConfig, AnimeRssSource, AnimeSite, Dian115Config, Dian115Source, DownloaderClient,
    PanSouConfig, PanSouSource, PtKeepaliveEngine, PtSource, PtSourceConfig, PtTorznabSource,
    QBittorrentClient, ResourceSource, TgChannelConfig, TgChannelSource, TransmissionClient,
};
use hexgate_strm::{IncrementalSyncer, MediaServerNotifier, StrmGenerator};
use hexgate_subscription::SubscriptionEngine;
use hexgate_upload::{TaskRuntimeRegistry, UploadQueue};
use parking_lot::RwLock;
use rand::rngs::OsRng;
use rand::RngCore;
use serde_json::{json, Value};
use tokio::sync::watch;
use tracing::{info, warn};

use crate::auth::{EmbyTokenCacheEntry, PublicRateLimiter};
use crate::redirect302::{CdnOutboundGuard, DeviceReadSlotGuard};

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
    // Stage 3A runtime components exposed for 3.1 route & scheduler waves
    pub runtime_tasks: TaskRuntimeRegistry,
    pub shutdown_tx: watch::Sender<bool>,
    pub pt_keepalive: Arc<PtKeepaliveEngine>,
    pub rate_limiter: Arc<PublicRateLimiter>,
    pub cdn_guard: Arc<CdnOutboundGuard>,
    pub read_slot_guard: Arc<DeviceReadSlotGuard>,
    // Internal runtime caches & shared HTTP clients
    pub(crate) emby_token_cache: Arc<DashMap<String, EmbyTokenCacheEntry>>,
    pub(crate) emby_source_cache: Arc<DashMap<String, (String, Instant)>>,
    pub(crate) emby_item_user_cache: Arc<DashMap<String, (String, Instant)>>,
    pub(crate) plugin_stream_modes: Arc<DashMap<String, String>>,
    pub(crate) proxy_http: reqwest::Client,
    pub(crate) cdn_http: reqwest::Client,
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

fn build_anomaly_notification_hook(
    config: Arc<RwLock<HexgateConfig>>,
    notifications: NotificationService,
) -> SystemLogHook {
    Arc::new(move |entry: SystemLogEntry, _created_at: String| {
        let config = config.clone();
        let notifications = notifications.clone();
        Box::pin(async move {
            let level = entry.level.trim().to_ascii_lowercase();
            if level != "error" && level != "warn" {
                return;
            }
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

            let title = format!("[Hexgate · {}] {}", entry.category, level.to_uppercase());
            let fingerprint = format!(
                "syslog:{}:{}:{}",
                level,
                entry.category,
                entry.message.chars().take(96).collect::<String>()
            );
            let decision = match notifications
                .evaluate_anomaly_throttle(&fingerprint, &entry.category, &entry.message, 600)
                .await
            {
                Ok(d) => d,
                Err(_) => return,
            };
            if !decision.allow {
                return;
            }

            let body = if decision.suppressed_before > 0 {
                format!(
                    "{}\n（此前已抑制 {} 条同类告警）",
                    entry.message, decision.suppressed_before
                )
            } else {
                entry.message.clone()
            };

            if go_cfg.enabled {
                let rich = RichNotificationMessage {
                    title: title.clone(),
                    content: body.clone(),
                    ..Default::default()
                };
                let _ = notifications
                    .send_go_config(&go_cfg, Some(&entry.category), &rich)
                    .await;
            }

            let legacy_msg = NotificationMessage {
                title,
                body,
                throttle_key: Some(fingerprint),
                throttle_secs: 600,
            };
            for ch_cfg in rust_channels.iter().filter(|c| c.enabled) {
                if let Some(ch) = AppState::build_notification_channel(ch_cfg) {
                    let _ = notifications.send(&ch, &legacy_msg).await;
                }
            }
        })
    })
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
        services.segments = services.segments.with_emby_config(cfg.emby.clone());

        // Spawn LogBatcher with anomaly-notification hook (automatically attaches flusher to `store`).
        let log_hook =
            build_anomaly_notification_hook(config_arc.clone(), services.notifications.clone());
        let logs = LogBatcher::spawn_with_hook(store.clone(), Some(log_hook));

        let runtime_tasks = TaskRuntimeRegistry::new();
        let (shutdown_tx, _shutdown_rx) = watch::channel(false);

        let strm = StrmGenerator::new(store.clone(), events.clone());
        let incremental = IncrementalSyncer::new(store.clone(), Arc::new(strm.clone()));
        let notifier = MediaServerNotifier::new();
        let upload = UploadQueue::new(store.clone(), events.clone(), cfg.upload.concurrency.max(1))
            .with_runtime_registry(runtime_tasks.clone());
        let subscription = SubscriptionEngine::new(store.clone());
        let open_anon_client = Open115Client::new("", "")?;

        let proxy_http = reqwest::Client::builder()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .connect_timeout(Duration::from_secs(10))
            .pool_max_idle_per_host(32)
            .build()
            .unwrap_or_default();
        let cdn_http = reqwest::Client::builder()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .connect_timeout(Duration::from_secs(15))
            .pool_max_idle_per_host(32)
            .build()
            .unwrap_or_default();

        // Wire 115 cookie failure hook -> system_logs + SSE + anomaly notification
        {
            let hook_logs = logs.clone();
            let hook_events = events.clone();
            pool115.set_cookie_failure_hook(Some(Arc::new(move |acct: &str, reason: &str| {
                let message = format!("115 账号「{acct}」Cookie 失效，已触发保护性停用: {reason}");
                let meta = json!({
                    "action": "p115.cookie_failure",
                    "account": acct,
                    "reason": reason,
                });
                hook_logs.push_system_log(SystemLogEntry {
                    level: "error".into(),
                    category: "115".into(),
                    message: message.clone(),
                    metadata: meta.to_string(),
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
            emby_token_cache: Arc::new(DashMap::new()),
            emby_source_cache: Arc::new(DashMap::new()),
            emby_item_user_cache: Arc::new(DashMap::new()),
            plugin_stream_modes: Arc::new(DashMap::new()),
            proxy_http,
            cdn_http,
            qr_pan_client: Arc::new(RwLock::new((String::new(), None))),
            open_anon_client,
            jwt_secret: Arc::new(RwLock::new(jwt_secret)),
            strm_sign_secret: Arc::new(RwLock::new(strm_sign_secret)),
        };

        state.sync_runtime_from_config()?;
        // Synchronously finish async HexPool config sync during async initialization
        state.services.hexpool.update_config(cfg.hexpool.clone()).await;

        // Reconcile 115 account binding generation if a primary cookie is configured
        if let Some(first_main) = cfg
            .cookies
            .main_cookies
            .iter()
            .find(|c| c.enabled && !c.cookie.trim().is_empty())
        {
            let fp = account_binding_fingerprint(first_main);
            if !fp.is_empty()
                && let Ok((generation, bumped)) = state
                    .store
                    .ensure_and_check_binding_generation(
                        hexgate_db::BINDING_GENERATION_GLOBAL_SCOPE,
                        &fp,
                        "/",
                        "startup_reconcile",
                    )
                    .await
                && bumped
            {
                info!(
                    generation = generation,
                    fingerprint = %fp,
                    "115 account binding fingerprint changed; bumped binding generation"
                );
            }
        }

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

    /// Write a system log entry to `LogBatcher` and immediately broadcast on flat SSE `"logs"` topic.
    pub fn emit_system_log(
        &self,
        level: &str,
        category: &str,
        message: impl Into<String>,
        metadata: Option<Value>,
    ) {
        let msg = message.into();
        let meta_str = metadata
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
            "metadata": metadata.unwrap_or(Value::Null),
        });
        self.emit_topic_event("logs", payload.clone());
        for related in related_topics_for_log_category(category) {
            self.emit_topic_event(related, payload.clone());
        }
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
        *self.config.write() = new_cfg;
        self.sync_runtime_from_config()?;
        self.emit_topic_event("config", json!({ "revision": new_rev }));
        Ok(new_rev)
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

        // 1. Sync 115 Cookie pool with full Stage 2A Go V2 4-tier routing policy
        let active = self
            .pool115
            .sync_cookies_config(&cfg.cookies, proxy.as_deref())?;

        // Update playback guards & detail preheat settings
        self.read_slot_guard.set_max_slots(cfg.cookies.max_read_slots);
        self.services.playbackstate.configure_detail_preheat(
            cfg.emby.detail_preheat_enabled,
            cfg.emby.effective_detail_preheat_debounce_ms(),
        );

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

        // Media Segments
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
        let display_name = if inst.name.trim().is_empty() {
            id.to_owned()
        } else {
            inst.name.trim().to_owned()
        };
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

        let root_path = if inst.root_path.trim().is_empty() {
            let from_extra = extra_str("root_path");
            if from_extra.is_empty() {
                "/".to_owned()
            } else {
                from_extra
            }
        } else {
            inst.root_path.trim().to_owned()
        };

        // 1. Storage drivers (all 6 real cloud drivers via `new_with_config`)
        let maybe_driver: Option<Arc<dyn StorageDriver>> = match kind.as_str() {
            "webdav" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(WebDavDriver::new_with_config(WebDavConfig {
                    name: display_name.clone(),
                    base_url: inst.base_url.clone(),
                    root_path: root_path.clone(),
                    username: inst.username.clone(),
                    password: inst.password.clone(),
                    token: inst.token.clone(),
                    stream_mode: inst.stream_mode.clone(),
                    insecure_tls: inst.insecure_tls,
                })))
            }
            "openlist" | "alist" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(OpenListDriver::new_with_config(OpenListConfig {
                    name: display_name.clone(),
                    base_url: inst.base_url.clone(),
                    root_path: root_path.clone(),
                    username: inst.username.clone(),
                    password: inst.password.clone(),
                    token: inst.token.clone(),
                    stream_mode: inst.stream_mode.clone(),
                    insecure_tls: inst.insecure_tls,
                })))
            }
            "alipan" | "aliyun" => {
                let mut cfg = AlipanConfig {
                    id: id.to_owned(),
                    name: display_name.clone(),
                    drive_id: extra_str("drive_id"),
                    drive_type: {
                        let dt = extra_str("drive_type");
                        if dt.is_empty() {
                            "resource".to_owned()
                        } else {
                            dt
                        }
                    },
                    root_path: root_path.clone(),
                    root_folder_id: extra_str("root_folder_id"),
                    access_token: inst.token.clone(),
                    refresh_token: extra_str("refresh_token"),
                    use_online_api: extra_bool("use_online_api", true),
                    alipan_type: {
                        let at = extra_str("alipan_type");
                        if at.is_empty() {
                            "default".to_owned()
                        } else {
                            at
                        }
                    },
                    client_id: extra_str("client_id"),
                    client_secret: extra_str("client_secret"),
                    remove_way: {
                        let rw = extra_str("remove_way");
                        if rw.is_empty() {
                            "trash".to_owned()
                        } else {
                            rw
                        }
                    },
                    rapid_upload: extra_bool("rapid_upload", true),
                    stream_mode: inst.stream_mode.clone(),
                    insecure_tls: inst.insecure_tls,
                    state_dir: Some(state_dir.to_path_buf()),
                    legacy_oauth_token_url: extra_str("oauth_token_url"),
                    ..Default::default()
                };
                if !inst.base_url.trim().is_empty() {
                    cfg.base_url = inst.base_url.clone();
                }
                let api_addr = extra_str("api_url_address");
                if !api_addr.is_empty() {
                    cfg.api_url_address = api_addr;
                }
                Some(Arc::new(AlipanDriver::new_with_config(cfg)))
            }
            "123pan" | "pan123" => {
                let mut cfg = Pan123Config {
                    id: id.to_owned(),
                    name: display_name.clone(),
                    client_id: extra_str("client_id"),
                    client_secret: extra_str("client_secret"),
                    access_token: inst.token.clone(),
                    root_path: root_path.clone(),
                    root_folder_id: extra_str("root_folder_id"),
                    use_direct_link: extra_bool("use_direct_link", false),
                    stream_mode: inst.stream_mode.clone(),
                    insecure_tls: inst.insecure_tls,
                    state_dir: Some(state_dir.to_path_buf()),
                    ..Default::default()
                };
                if !inst.base_url.trim().is_empty() {
                    cfg.base_url = inst.base_url.clone();
                }
                Some(Arc::new(Pan123Driver::new_with_config(cfg)))
            }
            "cloud189" | "189" => {
                let raw_token = inst.token.trim().to_owned();
                let cookie_extra = extra_str("cookie");
                let looks_like_cookie = (raw_token.contains('=') && raw_token.contains(';'))
                    || raw_token.contains("COOKIE_LOGIN_USER=");
                let (access_token, legacy_cookie) = if looks_like_cookie {
                    (String::new(), raw_token)
                } else {
                    (raw_token, cookie_extra)
                };
                let mut cfg = Cloud189Config {
                    id: id.to_owned(),
                    name: display_name.clone(),
                    access_token,
                    refresh_token: extra_str("refresh_token"),
                    legacy_cookie,
                    drive_type: Cloud189DriveType::parse(&extra_str("drive_type")),
                    family_id: extra_str("family_id"),
                    root_path: root_path.clone(),
                    root_folder_id: extra_str("root_folder_id"),
                    stream_mode: inst.stream_mode.clone(),
                    insecure_tls: inst.insecure_tls,
                    state_dir: Some(state_dir.to_path_buf()),
                    ..Default::default()
                };
                if !inst.base_url.trim().is_empty() {
                    cfg.web_url = inst.base_url.clone();
                }
                Some(Arc::new(Cloud189Driver::new_with_config(cfg)))
            }
            "guangya" | "guangyapan" => {
                let mut cfg = GuangyaConfig {
                    id: id.to_owned(),
                    name: display_name.clone(),
                    access_token: inst.token.clone(),
                    refresh_token: extra_str("refresh_token"),
                    device_id: extra_str("device_id"),
                    root_path: root_path.clone(),
                    root_folder_id: extra_str("root_folder_id"),
                    stream_mode: inst.stream_mode.clone(),
                    insecure_tls: inst.insecure_tls,
                    state_dir: Some(state_dir.to_path_buf()),
                    ..Default::default()
                };
                if !inst.base_url.trim().is_empty() {
                    cfg.api_base = inst.base_url.clone();
                }
                let account_base = extra_str("account_base");
                if !account_base.is_empty() {
                    cfg.account_base = account_base;
                }
                Some(Arc::new(GuangyaDriver::new_with_config(cfg)))
            }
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
            let mode = inst.stream_mode.trim().to_ascii_lowercase();
            if !mode.is_empty() {
                self.plugin_stream_modes.insert(id.to_owned(), mode.clone());
            }
            self.drivers.register(id, drv.clone());
            let alias = inst.name.trim();
            if !alias.is_empty() && alias != id {
                self.drivers.register(alias, drv);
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
