//! Shared application state powering both standalone `hexgate-rs` and in-process Lux embedding.

use std::path::{Path, PathBuf};
use std::sync::Arc;

use dashmap::DashMap;
use hexgate_core::budget::AccountBudgetRegistry;
use hexgate_core::{EventBus, HexError, HexgateConfig, Result};
use hexgate_db::{Database, LogBatcher, Store};
use hexgate_drivers::DriverRegistry;
use hexgate_p115::{Pool115, PoolConfig, PoolEntryConfig};
use hexgate_services::ServicesHub;
use hexgate_sources::{DownloaderClient, ResourceSource};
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
        if let Some(primary) = self.pool115.primary_driver() {
            self.drivers.register("115", primary);
        }

        // Always register local media directory as a convenient "local" driver if path exists.
        if !cfg.server.media_dir.trim().is_empty() {
            let local = hexgate_drivers::LocalFsDriver::new("local", &cfg.server.media_dir);
            self.drivers.register("local", Arc::new(local));
        }

        Ok(active)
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
}
