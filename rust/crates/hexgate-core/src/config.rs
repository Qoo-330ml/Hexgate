use std::path::Path;

use serde::{Deserialize, Serialize};

use crate::error::{HexError, Result};

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct HexgateConfig {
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
    pub server: ServerConfig,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ServerConfig {
    #[serde(default = "default_listen_addr")]
    pub listen_addr: String,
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
pub struct StrmConfig {
    #[serde(default = "default_strm_exts")]
    pub strm_exts: Vec<String>,
    #[serde(default = "default_metadata_exts")]
    pub metadata_exts: Vec<String>,
    #[serde(default)]
    pub redirect_host: String,
    #[serde(default)]
    pub tasks: Vec<StrmTaskConfig>,
}

impl Default for StrmConfig {
    fn default() -> Self {
        Self {
            strm_exts: default_strm_exts(),
            metadata_exts: default_metadata_exts(),
            redirect_host: String::new(),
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

impl HexgateConfig {
    pub fn load_from_file(path: impl AsRef<Path>) -> Result<Self> {
        let path = path.as_ref();
        let raw = std::fs::read_to_string(path).map_err(|e| {
            HexError::Config(format!("failed to read config {}: {e}", path.display()))
        })?;
        serde_yaml_ng::from_str(&raw).map_err(|e| {
            HexError::Config(format!("failed to parse YAML {}: {e}", path.display()))
        })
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
        if let Some(parent) = path.parent() {
            std::fs::create_dir_all(parent)?;
        }
        let yaml = serde_yaml_ng::to_string(self)
            .map_err(|e| HexError::Config(format!("failed to serialize config: {e}")))?;
        let tmp = path.with_extension("yaml.tmp");
        std::fs::write(&tmp, yaml)?;
        std::fs::rename(&tmp, path)?;
        Ok(())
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
}
