use std::collections::BTreeMap;
use std::path::Path;

use serde::{Deserialize, Serialize};

use crate::error::{HexError, Result};

pub const MASKED_SECRET_SENTINEL: &str = "********";

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct AdminConfig {
    #[serde(default)]
    pub user: String,
    #[serde(default)]
    pub password: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct HexgateConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub admin: Option<AdminConfig>,
    #[serde(default)]
    pub cookies: CookiesConfig,
    #[serde(default)]
    pub open_platform: OpenPlatformConfig,
    #[serde(default)]
    pub system: SystemConfig,
    #[serde(default)]
    pub emby: EmbyConfig,
    #[serde(default)]
    pub lux: LuxIntegrationConfig,
    #[serde(default)]
    pub strm: StrmConfig,
    #[serde(default)]
    pub upload: UploadConfig,
    #[serde(default)]
    pub organizer: OrganizerConfig,
    #[serde(default)]
    pub subscription: SubscriptionConfig,
    #[serde(default)]
    pub plugins: PluginsConfig,
    #[serde(default)]
    pub notifications: NotificationsConfig,
    #[serde(default)]
    pub emby_monitor: EmbyMonitorConfig,
    #[serde(default)]
    pub pt_cookie_sync: PtCookieSyncConfig,
    #[serde(default)]
    pub server: ServerConfig,
    /// Preserve unknown YAML sections (e.g., legacy Go config sections) across saves.
    #[serde(flatten)]
    pub extra: BTreeMap<String, serde_yaml_ng::Value>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ServerConfig {
    #[serde(default = "default_listen_addr")]
    pub listen_addr: String,
    /// Optional secondary 302 playback listener (e.g. `0.0.0.0:2083` for legacy Go STRM compatibility).
    #[serde(default)]
    pub playback_listen_addr: String,
    #[serde(default = "default_data_dir")]
    pub data_dir: String,
    #[serde(default = "default_strm_dir")]
    pub strm_dir: String,
    #[serde(default = "default_media_dir")]
    pub media_dir: String,
    #[serde(default = "default_admin_username")]
    pub admin_username: String,
    #[serde(default = "default_admin_password")]
    pub admin_password: String,
    #[serde(default)]
    pub jwt_secret: String,
}

impl Default for ServerConfig {
    fn default() -> Self {
        Self {
            listen_addr: default_listen_addr(),
            playback_listen_addr: String::new(),
            data_dir: default_data_dir(),
            strm_dir: default_strm_dir(),
            media_dir: default_media_dir(),
            admin_username: default_admin_username(),
            admin_password: default_admin_password(),
            jwt_secret: String::new(),
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CookiesConfig {
    #[serde(default = "default_cache_ttl")]
    pub cache_ttl: u64,
    #[serde(default = "default_sticky_ttl")]
    pub sticky_ttl: u64,
    #[serde(default = "default_qps")]
    pub qps: f64,
    #[serde(default = "default_download_qps")]
    pub download_qps: f64,
    #[serde(default = "default_true")]
    pub sign_in_enabled: bool,
    #[serde(default = "default_transfer_mode")]
    pub transfer_mode: String,
    #[serde(default = "default_instant_transfer_dir")]
    pub instant_transfer_dir: String,
    #[serde(default)]
    pub coplay_copy_enabled: bool,
    #[serde(default = "default_coplay_copy_dir")]
    pub coplay_copy_dir: String,
    #[serde(default = "default_sticky_ttl")]
    pub coplay_session_ttl: u64,
    #[serde(default)]
    pub main_cookies: Vec<CookieAccount>,
    #[serde(default)]
    pub guest_cookies: Vec<CookieAccount>,
}

impl Default for CookiesConfig {
    fn default() -> Self {
        Self {
            cache_ttl: default_cache_ttl(),
            sticky_ttl: default_sticky_ttl(),
            qps: default_qps(),
            download_qps: default_download_qps(),
            sign_in_enabled: true,
            transfer_mode: default_transfer_mode(),
            instant_transfer_dir: default_instant_transfer_dir(),
            coplay_copy_enabled: false,
            coplay_copy_dir: default_coplay_copy_dir(),
            coplay_session_ttl: default_sticky_ttl(),
            main_cookies: Vec::new(),
            guest_cookies: Vec::new(),
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct CookieAccount {
    #[serde(default)]
    pub name: String,
    #[serde(default = "default_true")]
    pub enabled: bool,
    #[serde(default)]
    pub cookie: String,
    #[serde(default)]
    pub daily_budget: u64,
}

impl CookieAccount {
    /// Extract canonical UID-based quota key from cookie string (`UID=12345_A1_...`).
    pub fn quota_key(&self) -> String {
        if let Some(uid) = extract_cookie_field(&self.cookie, "UID")
            && let Some(user_id) = parse_user_id_from_uid(&uid) {
                return format!("uid:{user_id}");
            }
        let trimmed = self.name.trim();
        if trimmed.is_empty() {
            "_default".to_owned()
        } else {
            trimmed.to_owned()
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenPlatformConfig {
    #[serde(default = "default_open_client_id")]
    pub client_id: String,
    #[serde(default)]
    pub accounts: Vec<OpenPlatformAccount>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenPlatformAccount {
    #[serde(default)]
    pub name: String,
    #[serde(default = "default_true")]
    pub enabled: bool,
    #[serde(default)]
    pub refresh_token: String,
    #[serde(default)]
    pub access_token: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SystemConfig {
    #[serde(default)]
    pub host: String,
    #[serde(default)]
    pub public_host: String,
    #[serde(default)]
    pub proxy: String,
    #[serde(default)]
    pub trusted_proxies: Vec<String>,
    #[serde(default)]
    pub webhook_api_key: String,
    #[serde(default)]
    pub payment_secret: String,
}

impl SystemConfig {
    /// Return the configured payment callback signing secret (prefers dedicated `payment_secret`,
    /// falls back to `webhook_api_key`, returns `""` when unconfigured so callbacks fail closed).
    pub fn effective_payment_secret(&self) -> &str {
        let p = self.payment_secret.trim();
        if !p.is_empty() {
            return p;
        }
        self.webhook_api_key.trim()
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct EmbyConfig {
    #[serde(default)]
    pub url: String,
    #[serde(default)]
    pub api_key: String,
    #[serde(default = "default_strm_dir")]
    pub hexgate_strm_path: String,
    #[serde(default = "default_strm_dir")]
    pub emby_strm_path: String,
    #[serde(default = "default_true")]
    pub playback_preheat_enabled: bool,
    #[serde(default)]
    pub delete_sync_enabled: bool,
    #[serde(default)]
    pub delete_remote_115_enabled: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct LuxIntegrationConfig {
    #[serde(default)]
    pub enabled: bool,
    #[serde(default = "default_lux_url")]
    pub url: String,
    #[serde(default)]
    pub api_token: String,
    #[serde(default = "default_true")]
    pub trigger_incremental_scan: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct StrmLifeEventsConfig {
    #[serde(default)]
    pub enabled: bool,
    #[serde(default = "default_life_events_poll_secs")]
    pub poll_interval_seconds: u64,
}

impl Default for StrmLifeEventsConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            poll_interval_seconds: default_life_events_poll_secs(),
        }
    }
}

impl StrmLifeEventsConfig {
    pub fn effective_poll_interval_secs(&self) -> u64 {
        let raw = if self.poll_interval_seconds == 0 {
            default_life_events_poll_secs()
        } else {
            self.poll_interval_seconds
        };
        raw.clamp(60, 86_400)
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct StrmConfig {
    #[serde(default = "default_strm_exts")]
    pub strm_exts: Vec<String>,
    #[serde(default = "default_metadata_exts")]
    pub metadata_exts: Vec<String>,
    #[serde(default)]
    pub redirect_host: String,
    #[serde(default)]
    pub life_events: StrmLifeEventsConfig,
    #[serde(default)]
    pub tasks: Vec<StrmTaskConfig>,
}

impl Default for StrmConfig {
    fn default() -> Self {
        Self {
            strm_exts: default_strm_exts(),
            metadata_exts: default_metadata_exts(),
            redirect_host: String::new(),
            life_events: StrmLifeEventsConfig::default(),
            tasks: Vec::new(),
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct StrmTaskConfig {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub path: String,
    #[serde(default = "default_strm_mode")]
    pub mode: String,
    #[serde(default = "default_strm_dir")]
    pub output_dir: String,
    #[serde(default)]
    pub strip_prefix: usize,
    #[serde(default = "default_strm_format")]
    pub strm_format: String,
    #[serde(default)]
    pub storage_name: String,
    #[serde(default = "default_storage_type")]
    pub storage_type: String,
    #[serde(default)]
    pub download_metadata: bool,
    #[serde(default = "default_true")]
    pub enabled: bool,
    #[serde(default)]
    pub clean_orphans: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct UploadConfig {
    #[serde(default = "default_upload_concurrency")]
    pub concurrency: usize,
    #[serde(default = "default_true")]
    pub rapid_first: bool,
    #[serde(default)]
    pub delete_after_upload: bool,
    #[serde(default)]
    pub tasks: Vec<UploadTaskConfig>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct UploadTaskConfig {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub local_dir: String,
    #[serde(default)]
    pub remote_dir: String,
    #[serde(default)]
    pub account_name: String,
    #[serde(default = "default_true")]
    pub enabled: bool,
    #[serde(default)]
    pub watch: bool,
    #[serde(default)]
    pub delete_after_upload: bool,
    #[serde(default)]
    pub min_size_mb: u64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OrganizerConfig {
    #[serde(default)]
    pub tmdb_api_key: String,
    #[serde(default = "default_tmdb_language")]
    pub tmdb_language: String,
    #[serde(default = "default_movie_template")]
    pub movie_template: String,
    #[serde(default = "default_tv_template")]
    pub tv_template: String,
    #[serde(default)]
    pub movie_target_dir: String,
    #[serde(default)]
    pub tv_target_dir: String,
    #[serde(default)]
    pub anime_target_dir: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SubscriptionConfig {
    #[serde(default = "default_true")]
    pub enabled: bool,
    #[serde(default = "default_sub_interval_minutes")]
    pub check_interval_minutes: u64,
    #[serde(default)]
    pub default_save_dir: String,
    #[serde(default)]
    pub auto_organize: bool,
    #[serde(default)]
    pub auto_strm: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct PluginsConfig {
    #[serde(default)]
    pub instances: Vec<PluginInstanceConfig>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct PluginInstanceConfig {
    #[serde(default)]
    pub id: String,
    #[serde(default, rename = "type", alias = "plugin_id", alias = "kind")]
    pub plugin_type: String,
    #[serde(default)]
    pub category: String,
    #[serde(default)]
    pub name: String,
    #[serde(default = "default_true")]
    pub enabled: bool,
    #[serde(default)]
    pub base_url: String,
    #[serde(default)]
    pub username: String,
    #[serde(default)]
    pub password: String,
    #[serde(default)]
    pub token: String,
    /// Plugin-specific settings (e.g., `drive_id`, `refresh_token`, `client_id`, `channels`, `save_path`).
    #[serde(default)]
    pub extra: BTreeMap<String, serde_yaml_ng::Value>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct NotificationsConfig {
    #[serde(default)]
    pub enabled: bool,
    #[serde(default)]
    pub channels: Vec<NotificationChannelConfig>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct NotificationChannelConfig {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub name: String,
    /// `telegram` | `bark` | `server_chan` | `ding_talk` | `we_com` | `webhook`
    #[serde(default, alias = "type")]
    pub kind: String,
    #[serde(default = "default_true")]
    pub enabled: bool,
    #[serde(default)]
    pub bot_token: String,
    #[serde(default)]
    pub chat_id: String,
    #[serde(default)]
    pub endpoint: String,
    #[serde(default)]
    pub send_key: String,
    #[serde(default)]
    pub webhook_url: String,
    #[serde(default)]
    pub url: String,
    #[serde(default)]
    pub secret: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct EmbyMonitorConfig {
    #[serde(default)]
    pub enabled: bool,
    #[serde(default = "default_emby_poll_secs")]
    pub poll_interval_seconds: u64,
    #[serde(default = "default_max_concurrent_ips")]
    pub max_concurrent_ips: usize,
    /// `alert` | `kick` | `ban`
    #[serde(default = "default_monitor_action")]
    pub action: String,
}

impl Default for EmbyMonitorConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            poll_interval_seconds: default_emby_poll_secs(),
            max_concurrent_ips: default_max_concurrent_ips(),
            action: default_monitor_action(),
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PtCookieSyncConfig {
    #[serde(default)]
    pub cookiecloud_enabled: bool,
    #[serde(default)]
    pub cookiecloud_url: String,
    #[serde(default)]
    pub cookiecloud_uuid: String,
    #[serde(default)]
    pub cookiecloud_password: String,
    #[serde(default = "default_cookiecloud_interval_min")]
    pub cookiecloud_interval_min: u64,
    #[serde(default)]
    pub cookiecloud_auto_create: bool,
}

impl Default for PtCookieSyncConfig {
    fn default() -> Self {
        Self {
            cookiecloud_enabled: false,
            cookiecloud_url: String::new(),
            cookiecloud_uuid: String::new(),
            cookiecloud_password: String::new(),
            cookiecloud_interval_min: default_cookiecloud_interval_min(),
            cookiecloud_auto_create: false,
        }
    }
}

impl HexgateConfig {
    /// Normalize legacy Go top-level `admin: { user, password }` into `server.admin_*` fields.
    pub fn normalize_legacy_fields(&mut self) {
        if let Some(admin) = &self.admin {
            if !admin.user.trim().is_empty()
                && (self.server.admin_username.trim().is_empty()
                    || self.server.admin_username == default_admin_username())
            {
                self.server.admin_username = admin.user.trim().to_owned();
            }
            if !admin.password.trim().is_empty()
                && (self.server.admin_password.trim().is_empty()
                    || self.server.admin_password == default_admin_password())
            {
                self.server.admin_password = admin.password.clone();
            }
        }
    }

    /// Return a sanitized copy safe for `GET /api/config` responses without leaking raw secrets.
    pub fn masked_for_api(&self) -> Self {
        let mut out = self.clone();
        mask_if_nonempty(&mut out.server.admin_password);
        mask_if_nonempty(&mut out.server.jwt_secret);
        if let Some(admin) = &mut out.admin {
            mask_if_nonempty(&mut admin.password);
        }
        mask_if_nonempty(&mut out.system.webhook_api_key);
        mask_if_nonempty(&mut out.system.payment_secret);
        mask_if_nonempty(&mut out.emby.api_key);
        mask_if_nonempty(&mut out.lux.api_token);
        mask_if_nonempty(&mut out.organizer.tmdb_api_key);
        for acc in &mut out.cookies.main_cookies {
            mask_if_nonempty(&mut acc.cookie);
        }
        for acc in &mut out.cookies.guest_cookies {
            mask_if_nonempty(&mut acc.cookie);
        }
        for acc in &mut out.open_platform.accounts {
            mask_if_nonempty(&mut acc.refresh_token);
            mask_if_nonempty(&mut acc.access_token);
        }
        for inst in &mut out.plugins.instances {
            mask_if_nonempty(&mut inst.password);
            mask_if_nonempty(&mut inst.token);
            for (k, v) in &mut inst.extra {
                if is_secret_key_name(k)
                    && let Some(s) = v.as_str()
                    && !s.trim().is_empty()
                {
                    *v = serde_yaml_ng::Value::String(MASKED_SECRET_SENTINEL.to_owned());
                }
            }
        }
        for ch in &mut out.notifications.channels {
            mask_if_nonempty(&mut ch.bot_token);
            mask_if_nonempty(&mut ch.send_key);
            mask_if_nonempty(&mut ch.webhook_url);
            mask_if_nonempty(&mut ch.secret);
            mask_if_nonempty(&mut ch.endpoint);
        }
        mask_if_nonempty(&mut out.pt_cookie_sync.cookiecloud_password);
        out
    }

    /// Restore any masked (`"********"`) or unchanged blank secret fields from `existing`
    /// so saving via `PUT /api/config` never wipes credentials or legacy YAML sections.
    pub fn merge_secrets_from(&mut self, existing: &Self) {
        self.normalize_legacy_fields();
        restore_secret(&mut self.server.admin_password, &existing.server.admin_password);
        restore_secret(&mut self.server.jwt_secret, &existing.server.jwt_secret);
        if let Some(admin) = &mut self.admin {
            if let Some(old_admin) = &existing.admin {
                restore_secret(&mut admin.password, &old_admin.password);
            } else {
                restore_secret(&mut admin.password, &existing.server.admin_password);
            }
            if !admin.password.trim().is_empty() && admin.password != MASKED_SECRET_SENTINEL {
                self.server.admin_password = admin.password.clone();
            }
        }
        restore_secret(&mut self.system.webhook_api_key, &existing.system.webhook_api_key);
        restore_secret(&mut self.system.payment_secret, &existing.system.payment_secret);
        restore_secret(&mut self.emby.api_key, &existing.emby.api_key);
        restore_secret(&mut self.lux.api_token, &existing.lux.api_token);
        restore_secret(&mut self.organizer.tmdb_api_key, &existing.organizer.tmdb_api_key);

        for acc in &mut self.cookies.main_cookies {
            if is_masked_or_empty(&acc.cookie)
                && let Some(old) = existing
                    .cookies
                    .main_cookies
                    .iter()
                    .find(|o| o.name == acc.name)
            {
                acc.cookie = old.cookie.clone();
            }
        }
        for acc in &mut self.cookies.guest_cookies {
            if is_masked_or_empty(&acc.cookie)
                && let Some(old) = existing
                    .cookies
                    .guest_cookies
                    .iter()
                    .find(|o| o.name == acc.name)
            {
                acc.cookie = old.cookie.clone();
            }
        }
        for acc in &mut self.open_platform.accounts {
            if let Some(old) = existing
                .open_platform
                .accounts
                .iter()
                .find(|o| o.name == acc.name)
            {
                restore_secret(&mut acc.refresh_token, &old.refresh_token);
                restore_secret(&mut acc.access_token, &old.access_token);
            }
        }
        for inst in &mut self.plugins.instances {
            if let Some(old) = existing
                .plugins
                .instances
                .iter()
                .find(|o| !inst.id.is_empty() && o.id == inst.id)
            {
                restore_secret(&mut inst.password, &old.password);
                restore_secret(&mut inst.token, &old.token);
                for (k, v) in &mut inst.extra {
                    if is_secret_key_name(k)
                        && v.as_str().is_some_and(is_masked_or_empty)
                        && let Some(old_val) = old.extra.get(k)
                    {
                        *v = old_val.clone();
                    }
                }
            }
        }
        for ch in &mut self.notifications.channels {
            if let Some(old) = existing.notifications.channels.iter().find(|o| {
                (!ch.id.is_empty() && o.id == ch.id)
                    || (!ch.name.is_empty() && o.name == ch.name && o.kind == ch.kind)
            }) {
                restore_secret(&mut ch.bot_token, &old.bot_token);
                restore_secret(&mut ch.send_key, &old.send_key);
                restore_secret(&mut ch.webhook_url, &old.webhook_url);
                restore_secret(&mut ch.secret, &old.secret);
                restore_secret(&mut ch.endpoint, &old.endpoint);
            }
        }
        restore_secret(
            &mut self.pt_cookie_sync.cookiecloud_password,
            &existing.pt_cookie_sync.cookiecloud_password,
        );
        // Preserve unknown legacy YAML sections not sent back by the frontend.
        for (k, v) in &existing.extra {
            self.extra.entry(k.clone()).or_insert_with(|| v.clone());
        }
    }

    pub fn load_from_file(path: impl AsRef<Path>) -> Result<Self> {
        let path = path.as_ref();
        let raw = std::fs::read_to_string(path).map_err(|e| {
            HexError::Config(format!("failed to read config {}: {e}", path.display()))
        })?;
        let mut cfg: Self = serde_yaml_ng::from_str(&raw).map_err(|e| {
            HexError::Config(format!("failed to parse YAML {}: {e}", path.display()))
        })?;
        cfg.normalize_legacy_fields();
        Ok(cfg)
    }

    pub fn load_or_default(path: impl AsRef<Path>) -> Result<Self> {
        let path = path.as_ref();
        if !path.exists() {
            return Ok(Self::default());
        }
        Self::load_from_file(path)
    }

    pub fn save_to_file(&self, path: impl AsRef<Path>) -> Result<()> {
        let path = path.as_ref();
        let parent = path
            .parent()
            .filter(|p| !p.as_os_str().is_empty())
            .unwrap_or_else(|| Path::new("."));
        std::fs::create_dir_all(parent)?;
        let yaml = serde_yaml_ng::to_string(self)
            .map_err(|e| HexError::Config(format!("failed to serialize config: {e}")))?;
        let file_name = path
            .file_name()
            .and_then(|s| s.to_str())
            .unwrap_or("config.yaml");
        let tmp = parent.join(format!(
            ".{file_name}.tmp.{}",
            uuid::Uuid::now_v7().simple()
        ));
        std::fs::write(&tmp, yaml)?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let _ = std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600));
        }
        std::fs::rename(&tmp, path)?;
        Ok(())
    }
}

fn is_secret_key_name(key: &str) -> bool {
    let lower = key.to_ascii_lowercase();
    lower.contains("secret")
        || lower.contains("password")
        || lower.contains("token")
        || lower.contains("cookie")
        || lower.contains("api_key")
        || lower.contains("apikey")
}

fn mask_if_nonempty(slot: &mut String) {
    if !slot.trim().is_empty() {
        *slot = MASKED_SECRET_SENTINEL.to_owned();
    }
}

fn is_masked_or_empty(s: &str) -> bool {
    let t = s.trim();
    t.is_empty() || t == MASKED_SECRET_SENTINEL
}

fn restore_secret(next: &mut String, old: &str) {
    if is_masked_or_empty(next) && !old.trim().is_empty() {
        *next = old.to_owned();
    }
}

pub fn extract_cookie_field(cookie: &str, key: &str) -> Option<String> {
    for part in cookie.split(';') {
        let mut iter = part.trim().splitn(2, '=');
        let k = iter.next()?.trim();
        let v = iter.next()?.trim();
        if k.eq_ignore_ascii_case(key) && !v.is_empty() {
            return Some(v.to_owned());
        }
    }
    None
}

/// Extract numeric 115 user ID prefix from Cookie UID (e.g., `"123456_A1_..."` -> `123456`).
pub fn parse_user_id_from_uid(uid: &str) -> Option<i64> {
    let trimmed = uid.trim();
    if trimmed.is_empty() {
        return None;
    }
    let prefix = trimmed.split('_').next().unwrap_or(trimmed).trim();
    prefix.parse::<i64>().ok().filter(|&id| id > 0)
}

/// Extract terminal/device ssoent segment from Cookie UID (e.g., `"123456_A1_..."` -> `"A1"`).
pub fn parse_sso_ent_from_uid(uid: &str) -> Option<String> {
    let mut parts = uid.trim().split('_');
    let _ = parts.next()?;
    let seg = parts.next()?.trim();
    if seg.is_empty() {
        None
    } else {
        Some(seg.to_ascii_uppercase())
    }
}

fn default_true() -> bool {
    true
}
fn default_listen_addr() -> String {
    "0.0.0.0:2084".to_owned()
}
fn default_data_dir() -> String {
    "/data".to_owned()
}
fn default_strm_dir() -> String {
    "/strm".to_owned()
}
fn default_media_dir() -> String {
    "/media".to_owned()
}
fn default_admin_username() -> String {
    "admin".to_owned()
}
fn default_admin_password() -> String {
    "admin123".to_owned()
}
fn default_cache_ttl() -> u64 {
    1800
}
fn default_sticky_ttl() -> u64 {
    14400
}
fn default_qps() -> f64 {
    0.8
}
fn default_download_qps() -> f64 {
    1.0
}
fn default_transfer_mode() -> String {
    "off".to_owned()
}
fn default_instant_transfer_dir() -> String {
    "/Hexgate".to_owned()
}
fn default_coplay_copy_dir() -> String {
    "同播复制缓存".to_owned()
}
fn default_open_client_id() -> String {
    "100195135".to_owned()
}
fn default_lux_url() -> String {
    "http://127.0.0.1:8097".to_owned()
}
fn default_strm_mode() -> String {
    "url".to_owned()
}
fn default_life_events_poll_secs() -> u64 {
    1800
}
fn default_strm_format() -> String {
    "path".to_owned()
}
fn default_storage_type() -> String {
    "115".to_owned()
}
fn default_upload_concurrency() -> usize {
    2
}
fn default_tmdb_language() -> String {
    "zh-CN".to_owned()
}
fn default_movie_template() -> String {
    "{title} ({year})/{title} ({year}){ext}".to_owned()
}
fn default_tv_template() -> String {
    "{title} ({year})/Season {season:02}/{title} S{season:02}E{episode:02}{ext}".to_owned()
}
fn default_sub_interval_minutes() -> u64 {
    30
}
fn default_emby_poll_secs() -> u64 {
    30
}
fn default_max_concurrent_ips() -> usize {
    3
}
fn default_monitor_action() -> String {
    "alert".to_owned()
}
fn default_cookiecloud_interval_min() -> u64 {
    60
}
fn default_strm_exts() -> Vec<String> {
    [
        ".mkv", ".mp4", ".avi", ".mov", ".wmv", ".webm", ".m4v", ".ts", ".m2ts", ".iso", ".mp3",
        ".flac", ".wav", ".aac", ".ogg", ".wma", ".m4a", ".ape", ".opus", ".alac", ".dsf", ".dff",
    ]
    .into_iter()
    .map(str::to_owned)
    .collect()
}
fn default_metadata_exts() -> Vec<String> {
    [
        ".ass", ".srt", ".ssa", ".sub", ".idx", ".vtt", ".nfo", ".jpg", ".jpeg", ".png",
    ]
    .into_iter()
    .map(str::to_owned)
    .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_uid_and_sso_ent() {
        assert_eq!(parse_user_id_from_uid("987654_A1_1700000000"), Some(987654));
        assert_eq!(
            parse_sso_ent_from_uid("987654_a1_1700000000").as_deref(),
            Some("A1")
        );
        assert_eq!(parse_user_id_from_uid(""), None);
    }

    #[test]
    fn parses_cookie_account_quota_key() {
        let acc = CookieAccount {
            name: "main".into(),
            enabled: true,
            cookie: "CID=abc; UID=123456_A1_999; SEID=xyz".into(),
            daily_budget: 0,
        };
        assert_eq!(acc.quota_key(), "uid:123456");
    }

    #[test]
    fn loads_legacy_go_admin_preserves_extra_and_masks_secrets() {
        let raw = r#"
admin:
  user: superadmin
  password: secret-go-password
emby:
  url: http://127.0.0.1:8096
  api_key: emby-secret-key
legacy_section:
  keep_me: true
"#;
        let mut cfg: HexgateConfig = serde_yaml_ng::from_str(raw).unwrap();
        cfg.normalize_legacy_fields();
        assert_eq!(cfg.server.admin_username, "superadmin");
        assert_eq!(cfg.server.admin_password, "secret-go-password");
        assert!(cfg.extra.contains_key("legacy_section"));

        let masked = cfg.masked_for_api();
        assert_eq!(masked.server.admin_password, MASKED_SECRET_SENTINEL);
        assert_eq!(masked.emby.api_key, MASKED_SECRET_SENTINEL);

        let mut edited = masked.clone();
        edited.emby.url = "http://10.0.0.2:8096".into();
        edited.extra.clear();
        edited.merge_secrets_from(&cfg);
        assert_eq!(edited.server.admin_password, "secret-go-password");
        assert_eq!(edited.emby.api_key, "emby-secret-key");
        assert_eq!(edited.emby.url, "http://10.0.0.2:8096");
        assert!(edited.extra.contains_key("legacy_section"));
    }
}
