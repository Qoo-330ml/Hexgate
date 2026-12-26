//! Shared application state powering both standalone `hexgate-rs` and in-process Lux embedding.

use std::path::{Path, PathBuf};
use std::sync::Arc;

use dashmap::DashMap;
use hexgate_core::budget::AccountBudgetRegistry;
use hexgate_core::config::{NotificationChannelConfig, PluginInstanceConfig};
use hexgate_core::{EventBus, HexError, HexgateConfig, Result, StorageDriver};
use hexgate_db::{Database, LogBatcher, Store};
use hexgate_drivers::{
    AlipanDriver, Cloud189Driver, DriverRegistry, GuangyaDriver, LocalFsDriver, OpenListDriver,
    Pan123Driver, WebDavDriver,
};
use hexgate_p115::{Open115Client, Pan115Client, Pool115, PoolConfig, PoolEntryConfig, QRCodeSession};
use hexgate_services::{NotificationChannel, NotificationMessage, ServicesHub};
use hexgate_sources::{
    AnimeRssSource, Dian115Source, DownloaderClient, PanSouSource, PtTorznabSource,
    QBittorrentClient, ResourceSource, TgChannelSource, TransmissionClient,
};
use hexgate_strm::{IncrementalSyncer, MediaServerNotifier, StrmGenerator};
use hexgate_subscription::SubscriptionEngine;
use hexgate_upload::UploadQueue;
use parking_lot::RwLock;
use rand::rngs::OsRng;
use rand::RngCore;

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
    qr_pan_client: Arc<RwLock<(String, Option<Pan115Client>)>>,
    open_anon_client: Open115Client,
    jwt_secret: Arc<RwLock<String>>,
}

fn resolve_or_persist_jwt_secret(config_path: &Path, configured: &str) -> Result<String> {
    if let Ok(env_secret) = std::env::var("JWT_SECRET") {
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
    let secret_file = secret_dir.join(".jwt_secret");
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

impl AppState {
    pub async fn initialize(config_path: PathBuf, db: Database) -> Result<Self> {
        let cfg = HexgateConfig::load_or_default(&config_path)?;
        let jwt_secret = resolve_or_persist_jwt_secret(&config_path, &cfg.server.jwt_secret)?;

        let store = db.store();
        let logs = LogBatcher::spawn(store.clone());
        let events = EventBus::new(1024);
        let budgets = AccountBudgetRegistry::new();
        let pool115 = Pool115::new(budgets.clone());
        let drivers = DriverRegistry::new();

        let strm = StrmGenerator::new(store.clone(), events.clone());
        let incremental = IncrementalSyncer::new(store.clone(), Arc::new(strm.clone()));
        let notifier = MediaServerNotifier::new();
        let upload = UploadQueue::new(store.clone(), events.clone(), cfg.upload.concurrency.max(1));
        let subscription = SubscriptionEngine::new(store.clone());
        let services = ServicesHub::new(store.clone(), pool115.clone(), drivers.clone());
        let open_anon_client = Open115Client::new("", "")?;

        let state = Self {
            config_path,
            config: Arc::new(RwLock::new(cfg)),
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
            qr_pan_client: Arc::new(RwLock::new((String::new(), None))),
            open_anon_client,
            jwt_secret: Arc::new(RwLock::new(jwt_secret)),
        };

        state.sync_runtime_from_config()?;
        Ok(state)
    }

    pub fn jwt_secret(&self) -> String {
        self.jwt_secret.read().clone()
    }

    /// Hot-reload 115 pool and primary storage driver registrations from current config.
    pub fn sync_runtime_from_config(&self) -> Result<usize> {
        let cfg = self.config.read().clone();
        let mut entries = Vec::new();
        for acc in &cfg.cookies.main_cookies {
            entries.push(PoolEntryConfig {
                name: acc.name.clone(),
                cookie: acc.cookie.clone(),
                enabled: acc.enabled,
                is_guest: false,
                daily_budget: acc.daily_budget,
            });
        }
        for acc in &cfg.cookies.guest_cookies {
            entries.push(PoolEntryConfig {
                name: acc.name.clone(),
                cookie: acc.cookie.clone(),
                enabled: acc.enabled,
                is_guest: true,
                daily_budget: acc.daily_budget,
            });
        }

        let proxy = (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone());
        let pool_cfg = PoolConfig {
            cache_ttl_secs: cfg.cookies.cache_ttl,
            sticky_ttl_secs: cfg.cookies.sticky_ttl,
            api_qps: cfg.cookies.qps,
            download_qps: cfg.cookies.download_qps,
            proxy,
            coplay_copy_enabled: cfg.cookies.coplay_copy_enabled,
            coplay_copy_dir: cfg.cookies.coplay_copy_dir.clone(),
            coplay_session_ttl_secs: cfg.cookies.coplay_session_ttl,
            transfer_mode: cfg.cookies.transfer_mode.clone(),
            instant_transfer_dir: cfg.cookies.instant_transfer_dir.clone(),
            entries,
        };

        let active = self.pool115.sync_config(&pool_cfg)?;

        self.drivers.clear();
        self.sources.clear();
        self.downloaders.clear();

        if let Some(primary) = self.pool115.primary_driver() {
            self.drivers.register("115", primary);
        }

        // Always register local media directory as a convenient "local" driver if path is set.
        if !cfg.server.media_dir.trim().is_empty() {
            let local = LocalFsDriver::new("local", &cfg.server.media_dir);
            self.drivers.register("local", Arc::new(local));
        }

        // Register all enabled plugin instances (multi-cloud storage drivers, resource sources, downloaders).
        for inst in cfg.plugins.instances.iter().filter(|i| i.enabled) {
            self.register_plugin_instance(inst);
        }

        Ok(active)
    }

    fn register_plugin_instance(&self, inst: &PluginInstanceConfig) {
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
                .and_then(|v| v.as_str())
                .unwrap_or("")
                .trim()
                .to_owned()
        };

        // 1. Storage drivers
        let maybe_driver: Option<Arc<dyn StorageDriver>> = match kind.as_str() {
            "webdav" if !inst.base_url.trim().is_empty() => Some(Arc::new(WebDavDriver::new(
                id,
                &inst.base_url,
                &inst.username,
                &inst.password,
            ))),
            "alipan" | "aliyun" => Some(Arc::new(AlipanDriver::new(
                id,
                extra_str("drive_id"),
                &inst.token,
                extra_str("refresh_token"),
                extra_str("oauth_token_url"),
            ))),
            "123pan" | "pan123" => Some(Arc::new(Pan123Driver::new(
                id,
                extra_str("client_id"),
                extra_str("client_secret"),
                &inst.token,
            ))),
            "cloud189" | "189" => {
                let cookie = if !inst.token.trim().is_empty() {
                    inst.token.clone()
                } else {
                    extra_str("cookie")
                };
                Some(Arc::new(Cloud189Driver::new(id, cookie)))
            }
            "openlist" | "alist" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(OpenListDriver::new(
                    id,
                    &inst.base_url,
                    &inst.username,
                    &inst.password,
                    &inst.token,
                )))
            }
            "guangya" | "guangyapan" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(GuangyaDriver::new(id, &inst.base_url, &inst.token)))
            }
            "local" | "localfs" => {
                let root = if !inst.base_url.trim().is_empty() {
                    inst.base_url.trim().to_owned()
                } else {
                    extra_str("root_dir")
                };
                (!root.is_empty()).then(|| Arc::new(LocalFsDriver::new(id, root)) as Arc<dyn StorageDriver>)
            }
            _ => None,
        };
        if let Some(drv) = maybe_driver {
            self.drivers.register(id, drv.clone());
            let alias = inst.name.trim();
            if !alias.is_empty() && alias != id {
                self.drivers.register(alias, drv);
            }
            return;
        }

        // 2. Resource sources
        let maybe_source: Option<Arc<dyn ResourceSource>> = match kind.as_str() {
            "pansou" if !inst.base_url.trim().is_empty() => Some(Arc::new(PanSouSource::new(
                id,
                &inst.base_url,
                &inst.token,
            ))),
            "dian115" | "nullbr" if !inst.base_url.trim().is_empty() => {
                let api_key = if !inst.token.trim().is_empty() {
                    inst.token.clone()
                } else {
                    extra_str("api_key")
                };
                Some(Arc::new(Dian115Source::new(
                    id,
                    &inst.base_url,
                    extra_str("app_id"),
                    api_key,
                )))
            }
            "tg" | "telegram" => {
                let mut channels: Vec<String> = inst
                    .extra
                    .get("channels")
                    .and_then(|v| v.as_sequence())
                    .map(|seq| {
                        seq.iter()
                            .filter_map(|v| v.as_str().map(str::to_owned))
                            .collect()
                    })
                    .unwrap_or_default();
                if channels.is_empty() {
                    let csv = extra_str("channels");
                    if !csv.is_empty() {
                        channels = csv
                            .split(',')
                            .map(|s| s.trim().to_owned())
                            .filter(|s| !s.is_empty())
                            .collect();
                    }
                }
                (!channels.is_empty())
                    .then(|| Arc::new(TgChannelSource::new(id, channels)) as Arc<dyn ResourceSource>)
            }
            "anime" | "rss" | "mikan" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(AnimeRssSource::new(id, &inst.base_url)))
            }
            "pt" | "torznab" if !inst.base_url.trim().is_empty() => {
                let api_key = if !inst.token.trim().is_empty() {
                    inst.token.clone()
                } else {
                    extra_str("api_key")
                };
                Some(Arc::new(PtTorznabSource::new(
                    id,
                    &inst.base_url,
                    api_key,
                    extra_str("cookie"),
                )))
            }
            _ => None,
        };
        if let Some(src) = maybe_source {
            self.sources.insert(id.to_owned(), src);
            return;
        }

        // 3. Downloaders
        let maybe_dl: Option<Arc<dyn DownloaderClient>> = match kind.as_str() {
            "qbittorrent" | "qb" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(QBittorrentClient::new(
                    id,
                    &inst.base_url,
                    &inst.username,
                    &inst.password,
                )))
            }
            "transmission" | "tr" if !inst.base_url.trim().is_empty() => {
                Some(Arc::new(TransmissionClient::new(
                    id,
                    &inst.base_url,
                    &inst.username,
                    &inst.password,
                )))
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

    /// Send a notification to all enabled configured channels. Returns `(delivered_count, errors)`.
    pub async fn notify_configured_channels(
        &self,
        msg: &NotificationMessage,
    ) -> (usize, Vec<String>) {
        let channels: Vec<(String, NotificationChannel)> = {
            let cfg = self.config.read();
            cfg.notifications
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
                .collect()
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
        (delivered, errors)
    }

    pub fn save_config(&self, next: HexgateConfig) -> Result<()> {
        next.save_to_file(&self.config_path)?;
        if !next.server.jwt_secret.trim().is_empty() {
            *self.jwt_secret.write() = next.server.jwt_secret.trim().to_owned();
        }
        *self.config.write() = next;
        self.sync_runtime_from_config()?;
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
