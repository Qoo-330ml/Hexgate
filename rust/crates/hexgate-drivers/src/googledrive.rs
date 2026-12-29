//! Native Google Drive API v3 storage driver supporting:
//! - Dual authentication: OAuth2 (self-hosted Client ID/Secret or online renew API) & Service Account (single JSON or rotating directory for Shared Drives)
//! - Dual playback delivery:
//!   1. `local_proxy`: Hexgate local streaming proxy with `Authorization: Bearer` header (`requires_proxy_headers() == true`)
//!   2. `edge_302`: HTTP 302 redirect to a stateless edge proxy (Cloudflare Worker or standalone VPS proxy) using AES-256-GCM sealed tickets (`sealed_ticket`) or HMAC-SHA256 signed file IDs (`signed_id`)
//! - Full VFS operations: `list_dir`, `get_dir_by_path`, `search_file_in_dir`, `list_flat_tree`,
//!   `mkdir`, `move_files`, `copy_files`, `batch_rename`, `delete_files`, resumable `upload_file`,
//!   incremental `list_changes`, `space_info`, and `account_info`.

use std::collections::{HashMap, VecDeque};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, RwLock};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use aes_gcm::aead::{Aead, KeyInit};
use aes_gcm::{Aes256Gcm, Nonce};
use async_trait::async_trait;
use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use chrono::{DateTime, Utc};
use hexgate_core::{
    BehaviorEvent, DownloadInfo, HexError, PluginInstanceConfig, Result, SpaceInfo, StorageDriver,
    UploadOutcome, VfsFile, VfsKind, normalize_cloud_path,
};
use hmac::{Hmac, Mac};
use jsonwebtoken::{Algorithm, EncodingKey, Header as JwtHeader};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest as _, Sha256};

use crate::util::{
    TtlMap, build_http_client_with_proxy, extra_map_json, guess_mime_type, hash_file_sha1_hex,
    json_param_bool, json_param_str, load_json_state_migrating, parse_flexible_datetime,
    query_escape, random_bytes, resolve_driver_state_paths, resolve_plugin_access_token,
    resolve_plugin_proxy_url, resolve_plugin_root_path, save_json_state, stream_file_range_body,
    validate_entry_name,
};

pub const DEFAULT_GD_API_BASE: &str = "https://www.googleapis.com";
pub const DEFAULT_GD_OAUTH_AUTH_URL: &str = "https://accounts.google.com/o/oauth2/v2/auth";
pub const DEFAULT_GD_OAUTH_TOKEN_URL: &str = "https://oauth2.googleapis.com/token";
pub const DEFAULT_GD_ONLINE_API: &str = "https://api.oplist.org/googleui/renewapi";
pub const DEFAULT_GD_SCOPE: &str = "https://www.googleapis.com/auth/drive";

pub const GD_AUTH_FLOW_ID: &str = "oauth";
pub const GD_AUTH_FLOW_KIND: &str = "oauth";

const GD_FOLDER_MIME: &str = "application/vnd.google-apps.folder";
const GD_SHORTCUT_MIME: &str = "application/vnd.google-apps.shortcut";
const GD_ENTRY_CACHE_TTL: Duration = Duration::from_secs(120);
const GD_DEFAULT_TICKET_TTL_SEC: u64 = 1800;
const GD_MIN_TICKET_TTL_SEC: u64 = 60;
const GD_MAX_TICKET_TTL_SEC: u64 = 3300;
const GD_DEFAULT_CHUNK_SIZE_MB: u64 = 16;
const GD_EDGE_KEY_PREFIX: &[u8] = b"hexgate-gd-edge-v1:";

const GD_FILE_FIELDS: &str = "id,name,mimeType,size,parents,modifiedTime,createdTime,thumbnailLink,sha1Checksum,md5Checksum,trashed,shortcutDetails(targetId,targetMimeType)";
const GD_LIST_FIELDS: &str = "nextPageToken,files(id,name,mimeType,size,parents,modifiedTime,createdTime,thumbnailLink,sha1Checksum,md5Checksum,trashed,shortcutDetails(targetId,targetMimeType))";

type HmacSha256 = Hmac<Sha256>;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum GoogleDriveAuthMode {
    OAuth2,
    ServiceAccount,
}

impl GoogleDriveAuthMode {
    pub fn parse(raw: &str) -> Self {
        match raw.trim().to_ascii_lowercase().as_str() {
            "service_account" | "sa" | "serviceaccount" => Self::ServiceAccount,
            _ => Self::OAuth2,
        }
    }

    pub fn as_str(&self) -> &'static str {
        match self {
            Self::OAuth2 => "oauth2",
            Self::ServiceAccount => "service_account",
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum GoogleDriveDeliveryMode {
    LocalProxy,
    Edge302,
}

impl GoogleDriveDeliveryMode {
    pub fn parse(raw: &str) -> Self {
        match raw.trim().to_ascii_lowercase().as_str() {
            "edge_302" | "edge" | "302" | "redirect" => Self::Edge302,
            _ => Self::LocalProxy,
        }
    }

    pub fn as_str(&self) -> &'static str {
        match self {
            Self::LocalProxy => "local_proxy",
            Self::Edge302 => "edge_302",
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum GoogleDriveEdgeTokenMode {
    SealedTicket,
    SignedId,
}

impl GoogleDriveEdgeTokenMode {
    pub fn parse(raw: &str) -> Self {
        match raw.trim().to_ascii_lowercase().as_str() {
            "signed_id" | "hmac" | "signed" => Self::SignedId,
            _ => Self::SealedTicket,
        }
    }

    pub fn as_str(&self) -> &'static str {
        match self {
            Self::SealedTicket => "sealed_ticket",
            Self::SignedId => "signed_id",
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct GoogleDriveTokenState {
    pub access_token: String,
    pub refresh_token: String,
    #[serde(default)]
    pub expires_at_unix: i64,
    #[serde(default)]
    pub changes_page_token: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct GoogleDriveAccountInfo {
    pub display_name: String,
    pub email_address: String,
    pub auth_mode: String,
    pub delivery_mode: String,
    pub edge_token_mode: String,
    pub edge_proxy_url: String,
    pub root_folder_id: String,
    pub total_bytes: u64,
    pub used_bytes: u64,
    pub free_bytes: u64,
    pub used_in_trash_bytes: u64,
}

/// Encrypted payload sealed inside an edge 302 playback ticket (`sealed_ticket` mode).
/// Shared wire contract between Hexgate (`googledrive.rs`), Cloudflare Worker (`worker.js`),
/// and the standalone lightweight edge proxy server (`hexgate-gd-edge`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct EdgeTicketPayload {
    pub v: u8,
    pub fid: String,
    pub tok: String,
    pub exp: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(default)]
    pub abuse: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub api: String,
}

/// Derive a 32-byte AES-256 key deterministically from `secret` using SHA-256.
pub fn derive_edge_aes_key(secret: &str) -> [u8; 32] {
    let mut hasher = Sha256::new();
    hasher.update(GD_EDGE_KEY_PREFIX);
    hasher.update(secret.as_bytes());
    let digest = hasher.finalize();
    let mut key = [0u8; 32];
    key.copy_from_slice(&digest);
    key
}

/// Encrypt and base64url-encode an [`EdgeTicketPayload`] using AES-256-GCM.
/// Wire format: `base64url_no_pad(nonce_12_bytes || ciphertext_with_16_byte_tag)`.
pub fn seal_edge_ticket(secret: &str, payload: &EdgeTicketPayload) -> Result<String> {
    if secret.trim().is_empty() {
        return Err(HexError::InvalidInput(
            "edge_proxy_secret cannot be empty when sealing edge ticket".into(),
        ));
    }
    let key = derive_edge_aes_key(secret.trim());
    let cipher = Aes256Gcm::new_from_slice(&key)
        .map_err(|e| HexError::Other(format!("init AES-256-GCM cipher failed: {e}")))?;
    let nonce_bytes = random_bytes::<12>();
    let nonce = Nonce::from_slice(&nonce_bytes);
    let plaintext = serde_json::to_vec(payload)
        .map_err(|e| HexError::Other(format!("serialize edge ticket failed: {e}")))?;
    let ciphertext = cipher
        .encrypt(nonce, plaintext.as_ref())
        .map_err(|e| HexError::Other(format!("encrypt edge ticket failed: {e}")))?;
    let mut combined = Vec::with_capacity(12 + ciphertext.len());
    combined.extend_from_slice(&nonce_bytes);
    combined.extend_from_slice(&ciphertext);
    Ok(URL_SAFE_NO_PAD.encode(combined))
}

/// Decrypt and parse an [`EdgeTicketPayload`] produced by [`seal_edge_ticket`].
pub fn open_edge_ticket(secret: &str, ticket: &str) -> Result<EdgeTicketPayload> {
    if secret.trim().is_empty() {
        return Err(HexError::InvalidInput(
            "edge_proxy_secret cannot be empty".into(),
        ));
    }
    let raw = URL_SAFE_NO_PAD
        .decode(ticket.trim())
        .map_err(|e| HexError::InvalidInput(format!("invalid edge ticket encoding: {e}")))?;
    if raw.len() < 12 + 16 {
        return Err(HexError::InvalidInput("edge ticket too short".into()));
    }
    let (nonce_bytes, ct) = raw.split_at(12);
    let key = derive_edge_aes_key(secret.trim());
    let cipher = Aes256Gcm::new_from_slice(&key)
        .map_err(|e| HexError::Other(format!("init AES-256-GCM cipher failed: {e}")))?;
    let plaintext = cipher
        .decrypt(Nonce::from_slice(nonce_bytes), ct)
        .map_err(|_| HexError::Auth("edge ticket decryption failed (invalid secret or tampered)".into()))?;
    let payload: EdgeTicketPayload = serde_json::from_slice(&plaintext)
        .map_err(|e| HexError::InvalidInput(format!("invalid edge ticket payload: {e}")))?;
    if payload.v != 1 {
        return Err(HexError::InvalidInput(format!(
            "unsupported edge ticket version: {}",
            payload.v
        )));
    }
    Ok(payload)
}

/// Compute lowercase hex HMAC-SHA256 signature for `signed_id` edge 302 mode.
pub fn sign_edge_file_id(secret: &str, file_id: &str, exp: i64, acknowledge_abuse: bool) -> String {
    let mut mac = <HmacSha256 as Mac>::new_from_slice(secret.trim().as_bytes())
        .expect("HMAC accepts any key length");
    let abuse_flag = if acknowledge_abuse { "1" } else { "0" };
    let msg = format!("v1:{file_id}:{exp}:{abuse_flag}");
    mac.update(msg.as_bytes());
    hex::encode(mac.finalize().into_bytes())
}

/// Verify HMAC-SHA256 signature for `signed_id` edge 302 mode in constant time.
pub fn verify_edge_file_id(
    secret: &str,
    file_id: &str,
    exp: i64,
    acknowledge_abuse: bool,
    sig_hex: &str,
) -> bool {
    let Ok(provided) = hex::decode(sig_hex.trim()) else {
        return false;
    };
    let mut mac = match <HmacSha256 as Mac>::new_from_slice(secret.trim().as_bytes()) {
        Ok(m) => m,
        Err(_) => return false,
    };
    let abuse_flag = if acknowledge_abuse { "1" } else { "0" };
    let msg = format!("v1:{file_id}:{exp}:{abuse_flag}");
    mac.update(msg.as_bytes());
    mac.verify_slice(&provided).is_ok()
}

#[derive(Debug, Clone, Deserialize)]
struct ServiceAccountKeyFile {
    client_email: String,
    private_key: String,
    #[serde(default)]
    token_uri: String,
}

#[derive(Debug, Serialize)]
struct GoogleSaJwtClaims<'a> {
    iss: &'a str,
    #[serde(skip_serializing_if = "Option::is_none")]
    sub: Option<&'a str>,
    scope: &'a str,
    aud: &'a str,
    iat: i64,
    exp: i64,
}

#[derive(Clone)]
pub struct GoogleDriveConfig {
    pub id: String,
    pub name: String,
    pub auth_mode: GoogleDriveAuthMode,
    pub client_id: String,
    pub client_secret: String,
    pub refresh_token: String,
    pub access_token: String,
    pub use_online_api: bool,
    pub api_url_address: String,
    pub service_account_json: String,
    pub service_account_dir: String,
    pub impersonate_email: String,

    pub delivery_mode: GoogleDriveDeliveryMode,
    pub edge_proxy_url: String,
    pub edge_proxy_secret: String,
    pub edge_token_mode: GoogleDriveEdgeTokenMode,
    pub edge_ticket_ttl_sec: u64,
    pub edge_fallback_local_proxy: bool,

    pub root_folder_id: String,
    pub root_path: String,
    pub drive_id: String,
    pub remove_way: String,
    pub acknowledge_abuse: bool,
    pub chunk_size_mb: u64,
    pub api_base_url: String,
    pub oauth_token_url: String,
    pub proxy_url: String,
    pub insecure_tls: bool,
    pub state_dir: Option<PathBuf>,
    pub state_path: Option<PathBuf>,
}

impl Default for GoogleDriveConfig {
    fn default() -> Self {
        Self {
            id: String::new(),
            name: String::new(),
            auth_mode: GoogleDriveAuthMode::OAuth2,
            client_id: String::new(),
            client_secret: String::new(),
            refresh_token: String::new(),
            access_token: String::new(),
            use_online_api: false,
            api_url_address: DEFAULT_GD_ONLINE_API.to_owned(),
            service_account_json: String::new(),
            service_account_dir: String::new(),
            impersonate_email: String::new(),
            delivery_mode: GoogleDriveDeliveryMode::LocalProxy,
            edge_proxy_url: String::new(),
            edge_proxy_secret: String::new(),
            edge_token_mode: GoogleDriveEdgeTokenMode::SealedTicket,
            edge_ticket_ttl_sec: GD_DEFAULT_TICKET_TTL_SEC,
            edge_fallback_local_proxy: false,
            root_folder_id: "root".to_owned(),
            root_path: "/".to_owned(),
            drive_id: String::new(),
            remove_way: "trash".to_owned(),
            acknowledge_abuse: true,
            chunk_size_mb: GD_DEFAULT_CHUNK_SIZE_MB,
            api_base_url: DEFAULT_GD_API_BASE.to_owned(),
            oauth_token_url: DEFAULT_GD_OAUTH_TOKEN_URL.to_owned(),
            proxy_url: String::new(),
            insecure_tls: false,
            state_dir: None,
            state_path: None,
        }
    }
}

impl GoogleDriveConfig {
    pub fn from_plugin_instance(inst: &PluginInstanceConfig, state_dir: Option<PathBuf>) -> Self {
        let extra = extra_map_json(inst);
        let name = if inst.name.trim().is_empty() {
            inst.id.trim().to_owned()
        } else {
            inst.name.trim().to_owned()
        };

        let raw_auth_mode = json_param_str(&extra, "auth_mode");
        let sa_json = json_param_str(&extra, "service_account_json");
        let sa_dir = json_param_str(&extra, "service_account_dir");
        let auth_mode = if !raw_auth_mode.is_empty() {
            GoogleDriveAuthMode::parse(&raw_auth_mode)
        } else if !sa_json.is_empty() || !sa_dir.is_empty() {
            GoogleDriveAuthMode::ServiceAccount
        } else {
            GoogleDriveAuthMode::OAuth2
        };

        let raw_delivery = json_param_str(&extra, "delivery_mode");
        let edge_proxy_url = json_param_str(&extra, "edge_proxy_url");
        let delivery_mode = if !raw_delivery.is_empty() {
            GoogleDriveDeliveryMode::parse(&raw_delivery)
        } else if inst.stream_mode.eq_ignore_ascii_case("redirect") && !edge_proxy_url.is_empty() {
            GoogleDriveDeliveryMode::Edge302
        } else {
            GoogleDriveDeliveryMode::LocalProxy
        };

        let edge_token_mode = GoogleDriveEdgeTokenMode::parse(&json_param_str(&extra, "edge_token_mode"));
        let edge_ticket_ttl_sec = extra
            .get("edge_ticket_ttl_sec")
            .and_then(|v| {
                v.as_u64()
                    .or_else(|| v.as_str().and_then(|s| s.trim().parse::<u64>().ok()))
            })
            .unwrap_or(GD_DEFAULT_TICKET_TTL_SEC)
            .clamp(GD_MIN_TICKET_TTL_SEC, GD_MAX_TICKET_TTL_SEC);

        let chunk_size_mb = extra
            .get("chunk_size_mb")
            .and_then(|v| {
                v.as_u64()
                    .or_else(|| v.as_str().and_then(|s| s.trim().parse::<u64>().ok()))
            })
            .unwrap_or(GD_DEFAULT_CHUNK_SIZE_MB)
            .clamp(1, 256);

        let root_folder_id = {
            let v = json_param_str(&extra, "root_folder_id");
            if v.is_empty() { "root".to_owned() } else { v }
        };
        let remove_way = {
            let v = json_param_str(&extra, "remove_way");
            if v.eq_ignore_ascii_case("delete") {
                "delete".to_owned()
            } else {
                "trash".to_owned()
            }
        };
        let api_base_url = if !inst.base_url.trim().is_empty() {
            inst.base_url.trim().trim_end_matches('/').to_owned()
        } else {
            let v = json_param_str(&extra, "api_base_url");
            if v.is_empty() {
                DEFAULT_GD_API_BASE.to_owned()
            } else {
                v.trim_end_matches('/').to_owned()
            }
        };
        let oauth_token_url = {
            let v = json_param_str(&extra, "oauth_token_url");
            if v.is_empty() {
                DEFAULT_GD_OAUTH_TOKEN_URL.to_owned()
            } else {
                v
            }
        };
        let api_url_address = {
            let v = json_param_str(&extra, "api_url_address");
            if v.is_empty() {
                DEFAULT_GD_ONLINE_API.to_owned()
            } else {
                v
            }
        };

        Self {
            id: inst.id.trim().to_owned(),
            name,
            auth_mode,
            client_id: json_param_str(&extra, "client_id"),
            client_secret: json_param_str(&extra, "client_secret"),
            refresh_token: json_param_str(&extra, "refresh_token"),
            access_token: resolve_plugin_access_token(inst, &extra),
            use_online_api: json_param_bool(&extra, "use_online_api", false),
            api_url_address,
            service_account_json: sa_json,
            service_account_dir: sa_dir,
            impersonate_email: json_param_str(&extra, "impersonate_email"),
            delivery_mode,
            edge_proxy_url: edge_proxy_url.trim_end_matches('/').to_owned(),
            edge_proxy_secret: json_param_str(&extra, "edge_proxy_secret"),
            edge_token_mode,
            edge_ticket_ttl_sec,
            edge_fallback_local_proxy: json_param_bool(&extra, "edge_fallback_local_proxy", false),
            root_folder_id,
            root_path: resolve_plugin_root_path(inst, &extra),
            drive_id: json_param_str(&extra, "drive_id"),
            remove_way,
            acknowledge_abuse: json_param_bool(&extra, "acknowledge_abuse", true),
            chunk_size_mb,
            api_base_url,
            oauth_token_url,
            proxy_url: resolve_plugin_proxy_url(&extra),
            insecure_tls: inst.insecure_tls,
            state_dir,
            state_path: None,
        }
    }

    pub fn with_proxy_fallback(mut self, fallback: Option<&str>) -> Self {
        if self.proxy_url.trim().is_empty()
            && let Some(raw) = fallback.map(str::trim).filter(|s| !s.is_empty())
        {
            self.proxy_url = raw.to_owned();
        }
        self
    }
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdShortcutDetails {
    #[serde(default)]
    target_id: String,
    #[serde(default)]
    target_mime_type: String,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdFile {
    #[serde(default)]
    id: String,
    #[serde(default)]
    name: String,
    #[serde(default)]
    mime_type: String,
    #[serde(default)]
    size: Option<String>,
    #[serde(default)]
    parents: Vec<String>,
    #[serde(default)]
    modified_time: Option<String>,
    #[serde(default)]
    thumbnail_link: Option<String>,
    #[serde(default)]
    sha1_checksum: Option<String>,
    #[serde(default)]
    trashed: Option<bool>,
    #[serde(default)]
    shortcut_details: Option<GdShortcutDetails>,
}

impl GdFile {
    fn effective_id(&self) -> &str {
        if self.mime_type == GD_SHORTCUT_MIME
            && let Some(sc) = &self.shortcut_details
            && !sc.target_id.trim().is_empty()
        {
            return sc.target_id.trim();
        }
        self.id.trim()
    }

    fn effective_mime(&self) -> &str {
        if self.mime_type == GD_SHORTCUT_MIME
            && let Some(sc) = &self.shortcut_details
            && !sc.target_mime_type.trim().is_empty()
        {
            return sc.target_mime_type.trim();
        }
        self.mime_type.trim()
    }

    fn is_folder(&self) -> bool {
        self.effective_mime() == GD_FOLDER_MIME
    }

    fn parsed_size(&self) -> i64 {
        self.size
            .as_deref()
            .and_then(|s| s.trim().parse::<i64>().ok())
            .unwrap_or(0)
    }

    fn to_vfs_file(&self, parent_fallback: &str, full_path: &str) -> VfsFile {
        let id = self.effective_id().to_owned();
        let parent_id = self
            .parents
            .first()
            .cloned()
            .unwrap_or_else(|| parent_fallback.to_owned());
        let is_dir = self.is_folder();
        let modified_at: Option<DateTime<Utc>> = self
            .modified_time
            .as_deref()
            .and_then(parse_flexible_datetime);
        VfsFile {
            id: id.clone(),
            parent_id,
            name: self.name.clone(),
            path: full_path.to_owned(),
            size: if is_dir { 0 } else { self.parsed_size() },
            is_dir,
            pick_code: id,
            sha1: self.sha1_checksum.clone().unwrap_or_default(),
            thumb_url: self.thumbnail_link.clone().unwrap_or_default(),
            modified_at,
        }
    }
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdListResponse {
    #[serde(default)]
    next_page_token: Option<String>,
    #[serde(default)]
    files: Vec<GdFile>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdAboutResponse {
    #[serde(default)]
    user: Option<GdAboutUser>,
    #[serde(default)]
    storage_quota: Option<GdStorageQuota>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdAboutUser {
    #[serde(default)]
    display_name: String,
    #[serde(default)]
    email_address: String,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdStorageQuota {
    #[serde(default)]
    limit: Option<String>,
    #[serde(default)]
    usage: Option<String>,
    #[serde(default)]
    usage_in_drive_trash: Option<String>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdStartPageTokenResp {
    #[serde(default)]
    start_page_token: String,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdChangesListResp {
    #[serde(default)]
    next_page_token: Option<String>,
    #[serde(default)]
    new_start_page_token: Option<String>,
    #[serde(default)]
    changes: Vec<GdChangeItem>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct GdChangeItem {
    #[serde(default)]
    file_id: String,
    #[serde(default)]
    removed: bool,
    #[serde(default)]
    time: Option<String>,
    #[serde(default)]
    file: Option<GdFile>,
}

pub struct GoogleDriveDriver {
    cfg: GoogleDriveConfig,
    http: reqwest::Client,
    upload_http: reqwest::Client,
    token_state: Arc<RwLock<GoogleDriveTokenState>>,
    token_refresh_lock: tokio::sync::Mutex<()>,
    state_path: Option<PathBuf>,
    path_cache: TtlMap<String, VfsFile>,
    sa_cursor: AtomicUsize,
}

impl GoogleDriveDriver {
    pub fn new_with_config(cfg: GoogleDriveConfig) -> Self {
        let proxy_opt = {
            let p = cfg.proxy_url.trim();
            if p.is_empty() { None } else { Some(p) }
        };
        let http = build_http_client_with_proxy(
            Some(Duration::from_secs(30)),
            cfg.insecure_tls,
            reqwest::redirect::Policy::limited(5),
            proxy_opt,
        );
        let upload_http = build_http_client_with_proxy(
            Some(Duration::from_secs(600)),
            cfg.insecure_tls,
            reqwest::redirect::Policy::none(),
            proxy_opt,
        );

        let key_material = if !cfg.id.trim().is_empty() {
            format!("gd:{}:{}", cfg.id.trim(), cfg.name.trim())
        } else {
            format!("gd:{}", cfg.name.trim())
        };
        let state_paths = resolve_driver_state_paths(
            cfg.state_path.clone(),
            cfg.state_dir.clone(),
            "googledrive",
            &key_material,
        );
        let mut initial = GoogleDriveTokenState {
            access_token: cfg.access_token.clone(),
            refresh_token: cfg.refresh_token.clone(),
            expires_at_unix: if cfg.access_token.trim().is_empty() {
                0
            } else {
                // Static/pre-filled token: assume valid briefly until first 401 refresh
                now_unix() + 1800
            },
            changes_page_token: String::new(),
        };
        let state_path = state_paths.as_ref().map(|p| p.primary.clone());
        if let Some(ref paths) = state_paths
            && let Some(saved) = load_json_state_migrating::<GoogleDriveTokenState>(paths)
        {
            if initial.refresh_token.trim().is_empty() && !saved.refresh_token.trim().is_empty() {
                initial.refresh_token = saved.refresh_token.clone();
            }
            // Reuse persisted access token if refresh token matches (or in SA mode) and not expired
            let refresh_matches = cfg.auth_mode == GoogleDriveAuthMode::ServiceAccount
                || saved.refresh_token.trim() == initial.refresh_token.trim()
                || initial.refresh_token.trim().is_empty();
            if refresh_matches
                && !saved.access_token.trim().is_empty()
                && saved.expires_at_unix > now_unix() + 60
            {
                initial.access_token = saved.access_token;
                initial.expires_at_unix = saved.expires_at_unix;
            }
            if !saved.changes_page_token.trim().is_empty() {
                initial.changes_page_token = saved.changes_page_token;
            }
        }

        Self {
            cfg,
            http,
            upload_http,
            token_state: Arc::new(RwLock::new(initial)),
            token_refresh_lock: tokio::sync::Mutex::new(()),
            state_path,
            path_cache: TtlMap::new(4096),
            sa_cursor: AtomicUsize::new(0),
        }
    }

    pub fn config(&self) -> &GoogleDriveConfig {
        &self.cfg
    }

    fn persist_state(&self) {
        if let Some(ref path) = self.state_path
            && let Ok(guard) = self.token_state.read()
        {
            save_json_state(path, &*guard);
        }
    }

    fn api_url(&self, suffix: &str) -> String {
        format!(
            "{}{}",
            self.cfg.api_base_url.trim_end_matches('/'),
            suffix
        )
    }

    fn effective_root_id(&self) -> &str {
        let r = self.cfg.root_folder_id.trim();
        if r.is_empty() { "root" } else { r }
    }

    fn escape_query_literal(raw: &str) -> String {
        raw.replace('\\', "\\\\").replace('\'', "\\'")
    }

    fn load_service_accounts(&self) -> Result<Vec<ServiceAccountKeyFile>> {
        let mut accounts = Vec::new();
        if !self.cfg.service_account_json.trim().is_empty() {
            let parsed: ServiceAccountKeyFile =
                serde_json::from_str(self.cfg.service_account_json.trim()).map_err(|e| {
                    HexError::InvalidInput(format!("invalid service_account_json: {e}"))
                })?;
            accounts.push(parsed);
        }
        if !self.cfg.service_account_dir.trim().is_empty() {
            let dir = Path::new(self.cfg.service_account_dir.trim());
            let entries = std::fs::read_dir(dir).map_err(|e| {
                HexError::InvalidInput(format!(
                    "failed to read service_account_dir '{}': {e}",
                    dir.display()
                ))
            })?;
            let mut files: Vec<PathBuf> = entries
                .filter_map(|e| e.ok().map(|ent| ent.path()))
                .filter(|p| {
                    p.is_file()
                        && p.extension()
                            .and_then(|ext| ext.to_str())
                            .is_some_and(|ext| ext.eq_ignore_ascii_case("json"))
                })
                .collect();
            files.sort();
            for path in files {
                let raw = std::fs::read_to_string(&path).map_err(|e| {
                    HexError::InvalidInput(format!(
                        "failed to read service account file '{}': {e}",
                        path.display()
                    ))
                })?;
                if let Ok(parsed) = serde_json::from_str::<ServiceAccountKeyFile>(&raw)
                    && !parsed.client_email.trim().is_empty()
                    && !parsed.private_key.trim().is_empty()
                {
                    accounts.push(parsed);
                }
            }
        }
        if accounts.is_empty() {
            return Err(HexError::Auth(
                "Google Drive Service Account 模式未配置有效的 SA JSON 或目录".into(),
            ));
        }
        Ok(accounts)
    }

    async fn ensure_access_token(&self, min_remaining_sec: i64, force_refresh: bool) -> Result<(String, i64)> {
        if !force_refresh
            && let Ok(guard) = self.token_state.read()
            && !guard.access_token.trim().is_empty()
        {
            let remaining = guard.expires_at_unix - now_unix();
            if remaining >= min_remaining_sec {
                return Ok((guard.access_token.clone(), guard.expires_at_unix));
            }
        }

        let _lock = self.token_refresh_lock.lock().await;
        if !force_refresh
            && let Ok(guard) = self.token_state.read()
            && !guard.access_token.trim().is_empty()
        {
            let remaining = guard.expires_at_unix - now_unix();
            if remaining >= min_remaining_sec {
                return Ok((guard.access_token.clone(), guard.expires_at_unix));
            }
        }

        self.refresh_access_token_locked(false).await
    }

    async fn rotate_sa_and_refresh(&self) -> Result<bool> {
        if self.cfg.auth_mode != GoogleDriveAuthMode::ServiceAccount {
            return Ok(false);
        }
        let accounts = self.load_service_accounts()?;
        if accounts.len() <= 1 {
            return Ok(false);
        }
        let _lock = self.token_refresh_lock.lock().await;
        self.refresh_access_token_locked(true).await?;
        Ok(true)
    }

    async fn refresh_access_token_locked(&self, advance_sa: bool) -> Result<(String, i64)> {
        match self.cfg.auth_mode {
            GoogleDriveAuthMode::ServiceAccount => {
                let accounts = self.load_service_accounts()?;
                let idx = if advance_sa {
                    self.sa_cursor.fetch_add(1, Ordering::Relaxed) + 1
                } else {
                    self.sa_cursor.load(Ordering::Relaxed)
                } % accounts.len();
                let sa = &accounts[idx];
                let token_uri = if !self.cfg.oauth_token_url.trim().is_empty()
                    && self.cfg.oauth_token_url != DEFAULT_GD_OAUTH_TOKEN_URL
                {
                    self.cfg.oauth_token_url.trim().to_owned()
                } else if !sa.token_uri.trim().is_empty() {
                    sa.token_uri.trim().to_owned()
                } else {
                    DEFAULT_GD_OAUTH_TOKEN_URL.to_owned()
                };
                let iat = now_unix();
                let exp = iat + 3600;
                let sub = {
                    let s = self.cfg.impersonate_email.trim();
                    if s.is_empty() { None } else { Some(s) }
                };
                let claims = GoogleSaJwtClaims {
                    iss: sa.client_email.trim(),
                    sub,
                    scope: DEFAULT_GD_SCOPE,
                    aud: &token_uri,
                    iat,
                    exp,
                };
                let encoding_key = EncodingKey::from_rsa_pem(sa.private_key.as_bytes())
                    .map_err(|e| HexError::Auth(format!("invalid Service Account private_key PEM: {e}")))?;
                let assertion =
                    jsonwebtoken::encode(&JwtHeader::new(Algorithm::RS256), &claims, &encoding_key)
                        .map_err(|e| HexError::Auth(format!("sign Service Account JWT failed: {e}")))?;

                let resp = self
                    .http
                    .post(&token_uri)
                    .form(&[
                        ("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer"),
                        ("assertion", assertion.as_str()),
                    ])
                    .send()
                    .await
                    .map_err(|e| HexError::Auth(format!("Google SA token request failed: {e}")))?;
                let status = resp.status();
                let body: Value = resp
                    .json()
                    .await
                    .map_err(|e| HexError::Auth(format!("Google SA token decode failed: {e}")))?;
                if !status.is_success() {
                    let msg = body
                        .get("error_description")
                        .or_else(|| body.get("error"))
                        .and_then(Value::as_str)
                        .unwrap_or("unknown SA token error");
                    return Err(HexError::Auth(format!(
                        "Google SA token exchange failed (HTTP {}): {msg}",
                        status.as_u16()
                    )));
                }
                let tok = body
                    .get("access_token")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .trim()
                    .to_owned();
                let expires_in = body
                    .get("expires_in")
                    .and_then(Value::as_i64)
                    .unwrap_or(3600)
                    .max(60);
                if tok.is_empty() {
                    return Err(HexError::Auth("Google SA token response missing access_token".into()));
                }
                let expires_at = now_unix() + expires_in;
                if let Ok(mut guard) = self.token_state.write() {
                    guard.access_token = tok.clone();
                    guard.expires_at_unix = expires_at;
                }
                self.persist_state();
                Ok((tok, expires_at))
            }
            GoogleDriveAuthMode::OAuth2 => {
                let current_refresh = self
                    .token_state
                    .read()
                    .ok()
                    .map(|g| g.refresh_token.clone())
                    .unwrap_or_else(|| self.cfg.refresh_token.clone());

                if current_refresh.trim().is_empty() {
                    if let Ok(guard) = self.token_state.read()
                        && !guard.access_token.trim().is_empty()
                    {
                        return Ok((guard.access_token.clone(), guard.expires_at_unix));
                    }
                    return Err(HexError::Auth(
                        "Google Drive 未配置 refresh_token 或 access_token".into(),
                    ));
                }

                if self.cfg.use_online_api && !self.cfg.api_url_address.trim().is_empty() {
                    let resp = self
                        .http
                        .get(self.cfg.api_url_address.trim())
                        .query(&[
                            ("refresh_ui", current_refresh.trim()),
                            ("server_use", "true"),
                            ("driver_txt", "googleui_go"),
                        ])
                        .send()
                        .await
                        .map_err(|e| HexError::Auth(format!("Google online token renew failed: {e}")))?;
                    let status = resp.status();
                    let body: Value = resp
                        .json()
                        .await
                        .map_err(|e| HexError::Auth(format!("Google online token decode failed: {e}")))?;
                    if !status.is_success() {
                        let msg = body
                            .get("text")
                            .or_else(|| body.get("error"))
                            .and_then(Value::as_str)
                            .unwrap_or("online renew API error");
                        return Err(HexError::Auth(format!(
                            "Google online token renew failed (HTTP {}): {msg}",
                            status.as_u16()
                        )));
                    }
                    let tok = body
                        .get("access_token")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .trim()
                        .to_owned();
                    let new_refresh = body
                        .get("refresh_token")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .trim()
                        .to_owned();
                    if tok.is_empty() {
                        return Err(HexError::Auth(
                            "Google online renew API returned empty access_token".into(),
                        ));
                    }
                    let expires_at = now_unix() + 3500;
                    if let Ok(mut guard) = self.token_state.write() {
                        guard.access_token = tok.clone();
                        if !new_refresh.is_empty() {
                            guard.refresh_token = new_refresh;
                        }
                        guard.expires_at_unix = expires_at;
                    }
                    self.persist_state();
                    return Ok((tok, expires_at));
                }

                if self.cfg.client_id.trim().is_empty() || self.cfg.client_secret.trim().is_empty() {
                    return Err(HexError::Auth(
                        "Google Drive OAuth2 刷新需要填写 client_id 和 client_secret".into(),
                    ));
                }
                let token_url = if self.cfg.oauth_token_url.trim().is_empty() {
                    DEFAULT_GD_OAUTH_TOKEN_URL
                } else {
                    self.cfg.oauth_token_url.trim()
                };
                let resp = self
                    .http
                    .post(token_url)
                    .form(&[
                        ("client_id", self.cfg.client_id.trim()),
                        ("client_secret", self.cfg.client_secret.trim()),
                        ("refresh_token", current_refresh.trim()),
                        ("grant_type", "refresh_token"),
                    ])
                    .send()
                    .await
                    .map_err(|e| HexError::Auth(format!("Google OAuth2 refresh failed: {e}")))?;
                let status = resp.status();
                let body: Value = resp
                    .json()
                    .await
                    .map_err(|e| HexError::Auth(format!("Google OAuth2 refresh decode failed: {e}")))?;
                if !status.is_success() {
                    let msg = body
                        .get("error_description")
                        .or_else(|| body.get("error"))
                        .and_then(Value::as_str)
                        .unwrap_or("OAuth2 refresh error");
                    return Err(HexError::Auth(format!(
                        "Google OAuth2 refresh failed (HTTP {}): {msg}",
                        status.as_u16()
                    )));
                }
                let tok = body
                    .get("access_token")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .trim()
                    .to_owned();
                let expires_in = body
                    .get("expires_in")
                    .and_then(Value::as_i64)
                    .unwrap_or(3600)
                    .max(60);
                let new_refresh = body
                    .get("refresh_token")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .trim()
                    .to_owned();
                if tok.is_empty() {
                    return Err(HexError::Auth(
                        "Google OAuth2 refresh response missing access_token".into(),
                    ));
                }
                let expires_at = now_unix() + expires_in;
                if let Ok(mut guard) = self.token_state.write() {
                    guard.access_token = tok.clone();
                    if !new_refresh.is_empty() {
                        guard.refresh_token = new_refresh;
                    }
                    guard.expires_at_unix = expires_at;
                }
                self.persist_state();
                Ok((tok, expires_at))
            }
        }
    }

    async fn send_json_request<T: serde::de::DeserializeOwned>(
        &self,
        method: reqwest::Method,
        url: &str,
        query: &[(&str, String)],
        json_body: Option<&Value>,
    ) -> Result<T> {
        let mut attempt = 0;
        loop {
            let force_refresh = attempt > 0;
            let (token, _) = self.ensure_access_token(60, force_refresh).await?;
            let mut req = self
                .http
                .request(method.clone(), url)
                .bearer_auth(&token);
            if !query.is_empty() {
                req = req.query(query);
            }
            if let Some(b) = json_body {
                req = req.json(b);
            }
            let resp = req
                .send()
                .await
                .map_err(|e| HexError::Other(format!("Google Drive API request failed: {e}")))?;
            let status = resp.status();
            let bytes = resp
                .bytes()
                .await
                .map_err(|e| HexError::Other(format!("Google Drive read body failed: {e}")))?;

            if status == reqwest::StatusCode::UNAUTHORIZED && attempt == 0 {
                attempt += 1;
                continue;
            }

            if (status == reqwest::StatusCode::TOO_MANY_REQUESTS
                || status == reqwest::StatusCode::FORBIDDEN)
                && attempt == 0
                && is_google_quota_error(&bytes)
                && self.rotate_sa_and_refresh().await.unwrap_or(false)
            {
                attempt += 1;
                continue;
            }

            if !status.is_success() {
                return Err(map_google_http_error(status, &bytes));
            }
            if bytes.is_empty() {
                return serde_json::from_slice(b"{}")
                    .map_err(|e| HexError::Other(format!("parse empty response failed: {e}")));
            }
            return serde_json::from_slice(&bytes).map_err(|e| {
                HexError::Other(format!(
                    "Google Drive JSON decode failed (HTTP {}): {e}",
                    status.as_u16()
                ))
            });
        }
    }

    async fn send_empty_request(
        &self,
        method: reqwest::Method,
        url: &str,
        query: &[(&str, String)],
        json_body: Option<&Value>,
    ) -> Result<()> {
        let _: Value = self.send_json_request(method, url, query, json_body).await?;
        Ok(())
    }

    async fn get_file_metadata(&self, file_id: &str) -> Result<GdFile> {
        let id = file_id.trim();
        if id.is_empty() {
            return Err(HexError::InvalidInput("file_id is required".into()));
        }
        let url = self.api_url(&format!("/drive/v3/files/{}", urlencoding::encode(id)));
        let query = vec![
            ("fields", GD_FILE_FIELDS.to_owned()),
            ("supportsAllDrives", "true".to_owned()),
        ];
        self.send_json_request(reqwest::Method::GET, &url, &query, None)
            .await
    }

    async fn find_child_by_name(&self, parent_id: &str, name: &str, only_dir: bool) -> Result<Option<GdFile>> {
        let escaped_parent = Self::escape_query_literal(parent_id);
        let escaped_name = Self::escape_query_literal(name);
        let mut q = format!(
            "'{escaped_parent}' in parents and name = '{escaped_name}' and trashed = false"
        );
        if only_dir {
            q.push_str(&format!(
                " and (mimeType = '{GD_FOLDER_MIME}' or mimeType = '{GD_SHORTCUT_MIME}')"
            ));
        }
        let url = self.api_url("/drive/v3/files");
        let mut query = vec![
            ("q", q),
            ("fields", GD_LIST_FIELDS.to_owned()),
            ("pageSize", "10".to_owned()),
            ("supportsAllDrives", "true".to_owned()),
            ("includeItemsFromAllDrives", "true".to_owned()),
        ];
        if !self.cfg.drive_id.trim().is_empty() {
            query.push(("corpora", "drive".to_owned()));
            query.push(("driveId", self.cfg.drive_id.trim().to_owned()));
        }
        let resp: GdListResponse = self
            .send_json_request(reqwest::Method::GET, &url, &query, None)
            .await?;
        for item in resp.files {
            if item.trashed.unwrap_or(false) {
                continue;
            }
            if only_dir && !item.is_folder() {
                continue;
            }
            return Ok(Some(item));
        }
        Ok(None)
    }

    async fn resolve_base_root_dir(&self) -> Result<VfsFile> {
        let root_id = self.effective_root_id().to_owned();
        let configured_root_path = normalize_cloud_path(&self.cfg.root_path);
        if configured_root_path == "/" {
            return Ok(VfsFile {
                id: root_id.clone(),
                parent_id: String::new(),
                name: "/".to_owned(),
                path: "/".to_owned(),
                size: 0,
                is_dir: true,
                pick_code: root_id,
                ..Default::default()
            });
        }
        self.resolve_segments_from(&root_id, &configured_root_path, true)
            .await
    }

    async fn resolve_segments_from(
        &self,
        start_id: &str,
        rel_path: &str,
        require_dir: bool,
    ) -> Result<VfsFile> {
        let norm = normalize_cloud_path(rel_path);
        if norm == "/" {
            return Ok(VfsFile {
                id: start_id.to_owned(),
                parent_id: String::new(),
                name: "/".to_owned(),
                path: "/".to_owned(),
                size: 0,
                is_dir: true,
                pick_code: start_id.to_owned(),
                ..Default::default()
            });
        }

        let cache_key = format!("{start_id}:{norm}:{require_dir}");
        if let Some(hit) = self.path_cache.get(&cache_key) {
            return Ok(hit);
        }

        let segments: Vec<&str> = norm
            .trim_start_matches('/')
            .split('/')
            .filter(|s| !s.is_empty())
            .collect();
        let mut cur_id = start_id.to_owned();
        let mut cur_path = String::new();
        let mut last_entry: Option<VfsFile> = None;

        for (idx, seg) in segments.iter().enumerate() {
            let is_last = idx + 1 == segments.len();
            let must_be_dir = !is_last || require_dir;
            cur_path.push('/');
            cur_path.push_str(seg);

            let step_key = format!("{start_id}:{cur_path}:{must_be_dir}");
            if let Some(hit) = self.path_cache.get(&step_key) {
                cur_id = hit.id.clone();
                last_entry = Some(hit);
                continue;
            }

            let found = self
                .find_child_by_name(&cur_id, seg, must_be_dir)
                .await?
                .ok_or_else(|| {
                    HexError::NotFound(format!("Google Drive path not found: {cur_path}"))
                })?;
            let entry = found.to_vfs_file(&cur_id, &cur_path);
            cur_id = entry.id.clone();
            self.path_cache
                .insert(step_key, entry.clone(), GD_ENTRY_CACHE_TTL);
            last_entry = Some(entry);
        }

        let out = last_entry
            .ok_or_else(|| HexError::NotFound(format!("Google Drive path not found: {norm}")))?;
        self.path_cache
            .insert(cache_key, out.clone(), GD_ENTRY_CACHE_TTL);
        Ok(out)
    }

    async fn resolve_entry_by_path(&self, path: &str, require_dir: bool) -> Result<VfsFile> {
        let base = self.resolve_base_root_dir().await?;
        let norm = normalize_cloud_path(path);
        if norm == "/" {
            return Ok(base);
        }
        self.resolve_segments_from(&base.id, &norm, require_dir).await
    }

    async fn list_dir_raw(&self, dir_id: &str) -> Result<Vec<GdFile>> {
        let target_id = if dir_id.trim().is_empty() || dir_id.trim() == "/" {
            self.resolve_base_root_dir().await?.id
        } else if dir_id.trim().starts_with('/') {
            self.resolve_entry_by_path(dir_id.trim(), true).await?.id
        } else {
            dir_id.trim().to_owned()
        };

        let escaped = Self::escape_query_literal(&target_id);
        let q = format!("'{escaped}' in parents and trashed = false");
        let url = self.api_url("/drive/v3/files");

        let mut all = Vec::new();
        let mut page_token: Option<String> = None;
        for _ in 0..200 {
            let mut query = vec![
                ("q", q.clone()),
                ("fields", GD_LIST_FIELDS.to_owned()),
                ("pageSize", "1000".to_owned()),
                ("orderBy", "folder,name".to_owned()),
                ("supportsAllDrives", "true".to_owned()),
                ("includeItemsFromAllDrives", "true".to_owned()),
            ];
            if !self.cfg.drive_id.trim().is_empty() {
                query.push(("corpora", "drive".to_owned()));
                query.push(("driveId", self.cfg.drive_id.trim().to_owned()));
            }
            if let Some(ref pt) = page_token {
                query.push(("pageToken", pt.clone()));
            }
            let resp: GdListResponse = self
                .send_json_request(reqwest::Method::GET, &url, &query, None)
                .await?;
            all.extend(resp.files.into_iter().filter(|f| !f.trashed.unwrap_or(false)));
            match resp.next_page_token {
                Some(next) if !next.trim().is_empty() => page_token = Some(next),
                _ => break,
            }
        }
        Ok(all)
    }

    pub async fn account_info(&self) -> Result<GoogleDriveAccountInfo> {
        let url = self.api_url("/drive/v3/about");
        let query = vec![("fields", "user(displayName,emailAddress),storageQuota(limit,usage,usageInDriveTrash)".to_owned())];
        let about: GdAboutResponse = self
            .send_json_request(reqwest::Method::GET, &url, &query, None)
            .await?;
        let quota = about.storage_quota.unwrap_or(GdStorageQuota {
            limit: None,
            usage: None,
            usage_in_drive_trash: None,
        });
        let total_bytes = quota
            .limit
            .as_deref()
            .and_then(|s| s.parse::<u64>().ok())
            .unwrap_or(0);
        let used_bytes = quota
            .usage
            .as_deref()
            .and_then(|s| s.parse::<u64>().ok())
            .unwrap_or(0);
        let used_in_trash_bytes = quota
            .usage_in_drive_trash
            .as_deref()
            .and_then(|s| s.parse::<u64>().ok())
            .unwrap_or(0);
        let free_bytes = total_bytes.saturating_sub(used_bytes);
        let user = about.user.unwrap_or(GdAboutUser {
            display_name: String::new(),
            email_address: String::new(),
        });

        Ok(GoogleDriveAccountInfo {
            display_name: user.display_name,
            email_address: user.email_address,
            auth_mode: self.cfg.auth_mode.as_str().to_owned(),
            delivery_mode: self.cfg.delivery_mode.as_str().to_owned(),
            edge_token_mode: self.cfg.edge_token_mode.as_str().to_owned(),
            edge_proxy_url: self.cfg.edge_proxy_url.clone(),
            root_folder_id: self.effective_root_id().to_owned(),
            total_bytes,
            used_bytes,
            free_bytes,
            used_in_trash_bytes,
        })
    }

    fn build_local_proxy_download(
        &self,
        file_id: &str,
        file_name: String,
        file_size: i64,
        access_token: &str,
    ) -> DownloadInfo {
        let mut url = format!(
            "{}/drive/v3/files/{}?supportsAllDrives=true&alt=media",
            self.cfg.api_base_url.trim_end_matches('/'),
            urlencoding::encode(file_id)
        );
        if self.cfg.acknowledge_abuse {
            url.push_str("&acknowledgeAbuse=true");
        }
        let mut headers = HashMap::new();
        headers.insert(
            "Authorization".to_owned(),
            format!("Bearer {access_token}"),
        );
        DownloadInfo {
            url,
            file_name,
            file_size,
            pick_code: file_id.to_owned(),
            headers,
        }
    }

    async fn build_edge_302_download(
        &self,
        file_id: &str,
        file_name: String,
        file_size: i64,
    ) -> Result<DownloadInfo> {
        let edge_base = self.cfg.edge_proxy_url.trim().trim_end_matches('/');
        let secret = self.cfg.edge_proxy_secret.trim();
        if edge_base.is_empty() || secret.is_empty() {
            if self.cfg.edge_fallback_local_proxy {
                let (token, _) = self.ensure_access_token(120, false).await?;
                return Ok(self.build_local_proxy_download(file_id, file_name, file_size, &token));
            }
            return Err(HexError::InvalidInput(
                "Google Drive 边缘反代 302 模式需要填写 edge_proxy_url 和 edge_proxy_secret".into(),
            ));
        }

        let safe_name = if file_name.trim().is_empty() {
            file_id.to_owned()
        } else {
            file_name.trim().to_owned()
        };
        let encoded_name = urlencoding::encode(&safe_name);
        let ttl = self
            .cfg
            .edge_ticket_ttl_sec
            .clamp(GD_MIN_TICKET_TTL_SEC, GD_MAX_TICKET_TTL_SEC) as i64;
        let now = now_unix();

        let url = match self.cfg.edge_token_mode {
            GoogleDriveEdgeTokenMode::SealedTicket => {
                // Ensure the sealed access_token has enough remaining lifetime before minting a ticket
                let min_rem = ttl.min(300);
                let (token, token_exp) = self.ensure_access_token(min_rem, false).await?;
                let remaining = (token_exp - now).max(60);
                let effective_ttl = ttl.min(remaining);
                let exp = now + effective_ttl;
                let api = if self.cfg.api_base_url.trim_end_matches('/') == DEFAULT_GD_API_BASE {
                    String::new()
                } else {
                    self.cfg.api_base_url.trim_end_matches('/').to_owned()
                };
                let payload = EdgeTicketPayload {
                    v: 1,
                    fid: file_id.to_owned(),
                    tok: token,
                    exp,
                    name: safe_name.clone(),
                    abuse: self.cfg.acknowledge_abuse,
                    api,
                };
                let ticket = seal_edge_ticket(secret, &payload)?;
                format!("{edge_base}/p/{ticket}/{encoded_name}")
            }
            GoogleDriveEdgeTokenMode::SignedId => {
                let exp = now + ttl;
                let sig = sign_edge_file_id(secret, file_id, exp, self.cfg.acknowledge_abuse);
                let abuse_flag = if self.cfg.acknowledge_abuse { 1 } else { 0 };
                format!(
                    "{edge_base}/f/{}/{encoded_name}?exp={exp}&abuse={abuse_flag}&sig={sig}",
                    urlencoding::encode(file_id)
                )
            }
        };

        // Intentionally empty headers: Hexgate redirect302 emits HTTP 302 directly to edge proxy!
        Ok(DownloadInfo {
            url,
            file_name: safe_name,
            file_size,
            pick_code: file_id.to_owned(),
            headers: HashMap::new(),
        })
    }
}

#[async_trait]
impl StorageDriver for GoogleDriveDriver {
    fn kind(&self) -> VfsKind {
        VfsKind::GoogleDrive
    }

    fn account_name(&self) -> &str {
        &self.cfg.name
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        self.resolve_entry_by_path(path, true).await
    }

    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        let target_id = if dir_id.trim().is_empty() || dir_id.trim() == "/" {
            self.resolve_base_root_dir().await?.id
        } else if dir_id.trim().starts_with('/') {
            self.resolve_entry_by_path(dir_id.trim(), true).await?.id
        } else {
            dir_id.trim().to_owned()
        };
        let files = self.list_dir_raw(&target_id).await?;
        Ok(files
            .into_iter()
            .map(|f| f.to_vfs_file(&target_id, ""))
            .collect())
    }

    async fn search_file_in_dir(&self, parent_dir_id: &str, name: &str) -> Result<Option<VfsFile>> {
        let parent_id = if parent_dir_id.trim().is_empty() || parent_dir_id.trim() == "/" {
            self.resolve_base_root_dir().await?.id
        } else if parent_dir_id.trim().starts_with('/') {
            self.resolve_entry_by_path(parent_dir_id.trim(), true)
                .await?
                .id
        } else {
            parent_dir_id.trim().to_owned()
        };
        let found = self.find_child_by_name(&parent_id, name.trim(), false).await?;
        Ok(found
            .filter(|f| !f.is_folder())
            .map(|f| f.to_vfs_file(&parent_id, "")))
    }

    async fn list_flat_tree(
        &self,
        dir_id: &str,
        root_path: &str,
        file_type: Option<u8>,
    ) -> Result<Vec<VfsFile>> {
        let start_id = if dir_id.trim().is_empty() || dir_id.trim() == "/" {
            self.resolve_base_root_dir().await?.id
        } else if dir_id.trim().starts_with('/') {
            self.resolve_entry_by_path(dir_id.trim(), true).await?.id
        } else {
            dir_id.trim().to_owned()
        };
        let norm_root = normalize_cloud_path(root_path);
        let mut queue = VecDeque::new();
        queue.push_back((start_id, norm_root));
        let mut out = Vec::new();
        let mut visited = std::collections::HashSet::new();

        while let Some((cur_id, cur_path)) = queue.pop_front() {
            if !visited.insert(cur_id.clone()) {
                continue;
            }
            let children = self.list_dir_raw(&cur_id).await?;
            for child in children {
                let child_path = if cur_path == "/" {
                    format!("/{}", child.name)
                } else {
                    format!("{}/{}", cur_path.trim_end_matches('/'), child.name)
                };
                if child.is_folder() {
                    queue.push_back((child.effective_id().to_owned(), child_path));
                } else {
                    if file_type == Some(4) && !is_video_gd_file(&child) {
                        continue;
                    }
                    out.push(child.to_vfs_file(&cur_id, &child_path));
                }
            }
        }
        Ok(out)
    }

    async fn resolve_download(&self, pick_code: &str, _user_agent: &str) -> Result<DownloadInfo> {
        let raw = pick_code.trim();
        if raw.is_empty() {
            return Err(HexError::InvalidInput("file_id or path is required".into()));
        }

        let (file_id, file_name, file_size) = if raw.starts_with('/') {
            let entry = self.resolve_entry_by_path(raw, false).await?;
            if entry.is_dir {
                return Err(HexError::InvalidInput(format!(
                    "target is a directory, not a file: {raw}"
                )));
            }
            (entry.id, entry.name, entry.size)
        } else {
            let meta = self.get_file_metadata(raw).await?;
            if meta.is_folder() {
                return Err(HexError::InvalidInput(format!(
                    "target is a directory, not a file: {raw}"
                )));
            }
            (
                meta.effective_id().to_owned(),
                meta.name.clone(),
                meta.parsed_size(),
            )
        };

        match self.cfg.delivery_mode {
            GoogleDriveDeliveryMode::LocalProxy => {
                let (token, _) = self.ensure_access_token(120, false).await?;
                Ok(self.build_local_proxy_download(&file_id, file_name, file_size, &token))
            }
            GoogleDriveDeliveryMode::Edge302 => {
                self.build_edge_302_download(&file_id, file_name, file_size)
                    .await
            }
        }
    }

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        let valid_name = validate_entry_name(name)?;
        let parent = if parent_id.trim().is_empty() || parent_id.trim() == "/" {
            self.resolve_base_root_dir().await?.id
        } else if parent_id.trim().starts_with('/') {
            self.resolve_entry_by_path(parent_id.trim(), true).await?.id
        } else {
            parent_id.trim().to_owned()
        };
        let url = self.api_url("/drive/v3/files");
        let query = vec![
            ("fields", "id,name".to_owned()),
            ("supportsAllDrives", "true".to_owned()),
        ];
        let body = json!({
            "name": valid_name,
            "mimeType": GD_FOLDER_MIME,
            "parents": [parent],
        });
        let created: GdFile = self
            .send_json_request(reqwest::Method::POST, &url, &query, Some(&body))
            .await?;
        self.path_cache.clear();
        Ok(created.id)
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let dst = if dst_dir_id.trim().is_empty() || dst_dir_id.trim() == "/" {
            self.resolve_base_root_dir().await?.id
        } else if dst_dir_id.trim().starts_with('/') {
            self.resolve_entry_by_path(dst_dir_id.trim(), true).await?.id
        } else {
            dst_dir_id.trim().to_owned()
        };
        for raw_id in file_ids {
            let id = raw_id.trim();
            if id.is_empty() {
                continue;
            }
            let meta = self.get_file_metadata(id).await?;
            let prev_parents = meta.parents.join(",");
            let url = self.api_url(&format!("/drive/v3/files/{}", urlencoding::encode(id)));
            let mut query = vec![
                ("addParents", dst.clone()),
                ("supportsAllDrives", "true".to_owned()),
                ("fields", "id,parents".to_owned()),
            ];
            if !prev_parents.is_empty() {
                query.push(("removeParents", prev_parents));
            }
            self.send_empty_request(reqwest::Method::PATCH, &url, &query, Some(&json!({})))
                .await?;
        }
        self.path_cache.clear();
        Ok(())
    }

    async fn copy_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let dst = if dst_dir_id.trim().is_empty() || dst_dir_id.trim() == "/" {
            self.resolve_base_root_dir().await?.id
        } else if dst_dir_id.trim().starts_with('/') {
            self.resolve_entry_by_path(dst_dir_id.trim(), true).await?.id
        } else {
            dst_dir_id.trim().to_owned()
        };
        for raw_id in file_ids {
            let id = raw_id.trim();
            if id.is_empty() {
                continue;
            }
            let url = self.api_url(&format!(
                "/drive/v3/files/{}/copy",
                urlencoding::encode(id)
            ));
            let query = vec![
                ("supportsAllDrives", "true".to_owned()),
                ("fields", "id".to_owned()),
            ];
            let body = json!({ "parents": [dst] });
            self.send_empty_request(reqwest::Method::POST, &url, &query, Some(&body))
                .await?;
        }
        self.path_cache.clear();
        Ok(())
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        for (raw_id, new_name) in renames {
            let id = raw_id.trim();
            if id.is_empty() {
                continue;
            }
            let valid_name = validate_entry_name(new_name)?;
            let url = self.api_url(&format!("/drive/v3/files/{}", urlencoding::encode(id)));
            let query = vec![
                ("supportsAllDrives", "true".to_owned()),
                ("fields", "id,name".to_owned()),
            ];
            let body = json!({ "name": valid_name });
            self.send_empty_request(reqwest::Method::PATCH, &url, &query, Some(&body))
                .await?;
        }
        self.path_cache.clear();
        Ok(())
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        let permanent = self.cfg.remove_way.eq_ignore_ascii_case("delete");
        for raw_id in file_ids {
            let id = raw_id.trim();
            if id.is_empty() {
                continue;
            }
            let url = self.api_url(&format!("/drive/v3/files/{}", urlencoding::encode(id)));
            let query = vec![("supportsAllDrives", "true".to_owned())];
            if permanent {
                self.send_empty_request(reqwest::Method::DELETE, &url, &query, None)
                    .await?;
            } else {
                self.send_empty_request(
                    reqwest::Method::PATCH,
                    &url,
                    &query,
                    Some(&json!({ "trashed": true })),
                )
                .await?;
            }
        }
        self.path_cache.clear();
        Ok(())
    }

    async fn upload_file(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        self.upload_file_with_sha1(local_path, remote_dir_id, remote_name, None)
            .await
    }

    async fn upload_file_with_sha1(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
        precomputed_sha1: Option<&str>,
    ) -> Result<UploadOutcome> {
        let valid_name = validate_entry_name(remote_name)?;
        let parent_id = if remote_dir_id.trim().is_empty() || remote_dir_id.trim() == "/" {
            self.resolve_base_root_dir().await?.id
        } else if remote_dir_id.trim().starts_with('/') {
            self.resolve_entry_by_path(remote_dir_id.trim(), true)
                .await?
                .id
        } else {
            remote_dir_id.trim().to_owned()
        };

        let (sha1_hex, file_size) = match precomputed_sha1.map(str::trim).filter(|s| s.len() == 40) {
            Some(s) => {
                let sz = tokio::fs::metadata(local_path).await?.len();
                (s.to_ascii_lowercase(), sz)
            }
            None => hash_file_sha1_hex(local_path, false).await?,
        };

        let mime = guess_mime_type(&valid_name);
        let (token, _) = self.ensure_access_token(300, false).await?;

        // 1. Initiate resumable upload session
        let init_url = format!(
            "{}/upload/drive/v3/files?uploadType=resumable&supportsAllDrives=true&fields={}",
            self.cfg.api_base_url.trim_end_matches('/'),
            query_escape("id,name,size,sha1Checksum")
        );
        let meta = json!({
            "name": valid_name,
            "parents": [parent_id],
        });
        let init_resp = self
            .upload_http
            .post(&init_url)
            .bearer_auth(&token)
            .header("X-Upload-Content-Type", mime)
            .header("X-Upload-Content-Length", file_size.to_string())
            .json(&meta)
            .send()
            .await
            .map_err(|e| HexError::Other(format!("Google Drive initiate upload failed: {e}")))?;
        let init_status = init_resp.status();
        let location = init_resp
            .headers()
            .get(reqwest::header::LOCATION)
            .and_then(|v| v.to_str().ok())
            .map(str::trim)
            .unwrap_or("")
            .to_owned();
        if !init_status.is_success() || location.is_empty() {
            let body = init_resp.bytes().await.unwrap_or_default();
            return Err(map_google_http_error(init_status, &body));
        }

        // 2. Upload payload (single PUT for 0-byte file, chunked resumable PUTs otherwise)
        let uploaded: GdFile = if file_size == 0 {
            let resp = self
                .upload_http
                .put(&location)
                .header("Content-Type", mime)
                .header("Content-Length", "0")
                .body(Vec::<u8>::new())
                .send()
                .await
                .map_err(|e| HexError::Other(format!("Google Drive upload empty file failed: {e}")))?;
            let status = resp.status();
            let bytes = resp.bytes().await.unwrap_or_default();
            if !status.is_success() {
                return Err(map_google_http_error(status, &bytes));
            }
            serde_json::from_slice(&bytes).unwrap_or(GdFile {
                id: String::new(),
                name: valid_name.clone(),
                mime_type: mime.to_owned(),
                size: Some("0".to_owned()),
                parents: vec![parent_id.clone()],
                modified_time: None,
                thumbnail_link: None,
                sha1_checksum: Some(sha1_hex.clone()),
                trashed: Some(false),
                shortcut_details: None,
            })
        } else {
            let chunk_bytes = self.cfg.chunk_size_mb.clamp(1, 256) * 1024 * 1024;
            let mut offset = 0u64;
            let mut final_file: Option<GdFile> = None;

            while offset < file_size {
                let len = (file_size - offset).min(chunk_bytes);
                let end = offset + len - 1;
                let body = stream_file_range_body(local_path, offset, len).await?;
                let content_range = format!("bytes {offset}-{end}/{file_size}");
                let resp = self
                    .upload_http
                    .put(&location)
                    .header("Content-Type", mime)
                    .header("Content-Length", len.to_string())
                    .header("Content-Range", content_range)
                    .body(body)
                    .send()
                    .await
                    .map_err(|e| {
                        HexError::Other(format!(
                            "Google Drive upload chunk at offset {offset} failed: {e}"
                        ))
                    })?;
                let status = resp.status();
                if status.as_u16() == 308 {
                    offset += len;
                    continue;
                }
                let bytes = resp.bytes().await.unwrap_or_default();
                if !status.is_success() {
                    return Err(map_google_http_error(status, &bytes));
                }
                final_file = serde_json::from_slice(&bytes).ok();
                break;
            }

            final_file.unwrap_or(GdFile {
                id: String::new(),
                name: valid_name.clone(),
                mime_type: mime.to_owned(),
                size: Some(file_size.to_string()),
                parents: vec![parent_id.clone()],
                modified_time: None,
                thumbnail_link: None,
                sha1_checksum: Some(sha1_hex.clone()),
                trashed: Some(false),
                shortcut_details: None,
            })
        };

        self.path_cache.clear();
        Ok(UploadOutcome {
            rapid: false,
            file_name: valid_name,
            file_size: file_size as i64,
            sha1: uploaded.sha1_checksum.unwrap_or(sha1_hex),
            remote_dir_id: parent_id,
            pick_code: (!uploaded.id.trim().is_empty()).then_some(uploaded.id),
        })
    }

    async fn list_changes(&self, _offset: usize, limit: usize) -> Result<Vec<BehaviorEvent>> {
        let mut page_token = self
            .token_state
            .read()
            .ok()
            .map(|g| g.changes_page_token.clone())
            .unwrap_or_default();

        if page_token.trim().is_empty() {
            let start_url = self.api_url("/drive/v3/changes/startPageToken");
            let mut query = vec![("supportsAllDrives", "true".to_owned())];
            if !self.cfg.drive_id.trim().is_empty() {
                query.push(("driveId", self.cfg.drive_id.trim().to_owned()));
            }
            let resp: GdStartPageTokenResp = self
                .send_json_request(reqwest::Method::GET, &start_url, &query, None)
                .await?;
            page_token = resp.start_page_token;
            if let Ok(mut guard) = self.token_state.write() {
                guard.changes_page_token = page_token.clone();
            }
            self.persist_state();
            return Ok(Vec::new());
        }

        let page_size = limit.clamp(1, 1000);
        let url = self.api_url("/drive/v3/changes");
        let mut query = vec![
            ("pageToken", page_token),
            ("pageSize", page_size.to_string()),
            ("supportsAllDrives", "true".to_owned()),
            ("includeItemsFromAllDrives", "true".to_owned()),
            (
                "fields",
                "nextPageToken,newStartPageToken,changes(fileId,removed,time,file(id,name,mimeType,parents,sha1Checksum,trashed))".to_owned(),
            ),
        ];
        if !self.cfg.drive_id.trim().is_empty() {
            query.push(("driveId", self.cfg.drive_id.trim().to_owned()));
        }
        let resp: GdChangesListResp = self
            .send_json_request(reqwest::Method::GET, &url, &query, None)
            .await?;

        let next_cursor = resp
            .next_page_token
            .or(resp.new_start_page_token)
            .unwrap_or_default();
        if !next_cursor.trim().is_empty() {
            if let Ok(mut guard) = self.token_state.write() {
                guard.changes_page_token = next_cursor;
            }
            self.persist_state();
        }

        let mut events = Vec::with_capacity(resp.changes.len());
        for (idx, ch) in resp.changes.into_iter().enumerate() {
            let ts = ch
                .time
                .as_deref()
                .and_then(parse_flexible_datetime)
                .map(|dt| dt.timestamp())
                .unwrap_or_else(now_unix);
            let removed = ch.removed
                || ch
                    .file
                    .as_ref()
                    .and_then(|f| f.trashed)
                    .unwrap_or(false);
            let (parent_id, file_name, sha1) = match ch.file {
                Some(f) => (
                    f.parents.first().cloned().unwrap_or_default(),
                    f.name,
                    f.sha1_checksum.unwrap_or_default(),
                ),
                None => (String::new(), String::new(), String::new()),
            };
            events.push(BehaviorEvent {
                id: idx as i64 + 1,
                event_type: if removed { 22 } else { 1 },
                file_id: ch.file_id.clone(),
                parent_id,
                file_name,
                pick_code: ch.file_id,
                sha1,
                update_time: ts,
            });
        }
        Ok(events)
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        let info = self.account_info().await?;
        Ok(SpaceInfo {
            total_bytes: info.total_bytes,
            used_bytes: info.used_bytes,
            free_bytes: info.free_bytes,
        })
    }
}

fn now_unix() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs() as i64)
        .unwrap_or(0)
}

fn is_video_gd_file(file: &GdFile) -> bool {
    if file.effective_mime().starts_with("video/") {
        return true;
    }
    let lower = file.name.to_ascii_lowercase();
    matches!(
        Path::new(&lower).extension().and_then(|e| e.to_str()),
        Some(
            "mp4"
                | "mkv"
                | "avi"
                | "mov"
                | "wmv"
                | "flv"
                | "webm"
                | "m4v"
                | "ts"
                | "m2ts"
                | "iso"
                | "rmvb"
                | "mpg"
                | "mpeg"
        )
    )
}

fn is_google_quota_error(body: &[u8]) -> bool {
    let text = String::from_utf8_lossy(body).to_ascii_lowercase();
    text.contains("userratelimitexceeded")
        || text.contains("ratelimitexceeded")
        || text.contains("downloadquotaexceeded")
        || text.contains("dailylimitexceeded")
}

fn map_google_http_error(status: reqwest::StatusCode, body: &[u8]) -> HexError {
    let parsed_msg = serde_json::from_slice::<Value>(body)
        .ok()
        .and_then(|v| {
            v.get("error")
                .and_then(|e| e.get("message").and_then(Value::as_str).or_else(|| e.as_str()))
                .map(str::to_owned)
        })
        .unwrap_or_else(|| {
            let s = String::from_utf8_lossy(body);
            s.chars().take(240).collect()
        });

    match status.as_u16() {
        401 => HexError::Auth(format!("Google Drive 认证失效 (401): {parsed_msg}")),
        404 => HexError::NotFound(format!("Google Drive 资源不存在 (404): {parsed_msg}")),
        429 => HexError::RateLimited(format!("Google Drive 触发限流 (429): {parsed_msg}")),
        403 if is_google_quota_error(body) => {
            HexError::RateLimited(format!("Google Drive 触发配额限流 (403): {parsed_msg}"))
        }
        403 => HexError::Auth(format!("Google Drive 权限不足 (403): {parsed_msg}")),
        400 => HexError::InvalidInput(format!("Google Drive 请求参数错误 (400): {parsed_msg}")),
        code => HexError::Other(format!("Google Drive API 错误 (HTTP {code}): {parsed_msg}")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::util::mock_http::{MockResponse, MockServer};

    #[test]
    fn sealed_ticket_roundtrip_and_tamper_detection() {
        let secret = "super-secret-edge-key-2026";
        let payload = EdgeTicketPayload {
            v: 1,
            fid: "1AbCdEfGhIjKlMnOpQrStUvWxYz".into(),
            tok: "ya29.a0AfH6SM_test_token".into(),
            exp: 1_900_000_000,
            name: "Demo Movie 4K.mkv".into(),
            abuse: true,
            api: String::new(),
        };

        let ticket = seal_edge_ticket(secret, &payload).expect("seal ticket");
        assert!(!ticket.contains("ya29"), "token must be encrypted");
        let opened = open_edge_ticket(secret, &ticket).expect("open ticket");
        assert_eq!(opened, payload);

        // Wrong secret must fail
        assert!(open_edge_ticket("wrong-secret", &ticket).is_err());

        // Tampered ciphertext must fail
        let mut tampered = ticket.clone();
        let last = tampered.pop().unwrap();
        tampered.push(if last == 'A' { 'B' } else { 'A' });
        assert!(open_edge_ticket(secret, &tampered).is_err());
    }

    #[test]
    fn signed_id_hmac_verify_works() {
        let secret = "hmac-edge-secret";
        let fid = "file_12345";
        let exp = 1_900_001_800;
        let sig = sign_edge_file_id(secret, fid, exp, true);
        assert!(verify_edge_file_id(secret, fid, exp, true, &sig));
        assert!(!verify_edge_file_id(secret, fid, exp, false, &sig));
        assert!(!verify_edge_file_id(secret, "file_99999", exp, true, &sig));
        assert!(!verify_edge_file_id("wrong", fid, exp, true, &sig));
    }

    #[tokio::test]
    async fn oauth2_local_proxy_and_edge_302_modes_work() {
        let server = MockServer::start(|req| {
            if req.path.starts_with("/token") {
                return MockResponse::json(
                    200,
                    json!({
                        "access_token": "ya29.mock_fresh_token",
                        "expires_in": 3600,
                        "token_type": "Bearer"
                    }),
                );
            }
            if req.path.starts_with("/drive/v3/files/file_4k") {
                assert_eq!(
                    req.headers.get("authorization").map(String::as_str),
                    Some("Bearer ya29.mock_fresh_token")
                );
                return MockResponse::json(
                    200,
                    json!({
                        "id": "file_4k",
                        "name": "Inception.2010.2160p.mkv",
                        "mimeType": "video/x-matroska",
                        "size": "1234567890",
                        "parents": ["folder_movies"],
                        "sha1Checksum": "0123456789abcdef0123456789abcdef01234567"
                    }),
                );
            }
            if req.path.starts_with("/drive/v3/about") {
                return MockResponse::json(
                    200,
                    json!({
                        "user": {
                            "displayName": "Test User",
                            "emailAddress": "test@example.com"
                        },
                        "storageQuota": {
                            "limit": "2199023255552",
                            "usage": "107374182400",
                            "usageInDriveTrash": "1048576"
                        }
                    }),
                );
            }
            MockResponse::json(404, json!({ "error": { "message": "not found" } }))
        })
        .await;

        let tmp = tempfile::tempdir().unwrap();

        // 1. Scheme 1: local_proxy
        let local_cfg = GoogleDriveConfig {
            id: "gd-local".into(),
            name: "GD Local".into(),
            auth_mode: GoogleDriveAuthMode::OAuth2,
            client_id: "cid".into(),
            client_secret: "csec".into(),
            refresh_token: "rtok".into(),
            delivery_mode: GoogleDriveDeliveryMode::LocalProxy,
            api_base_url: server.base_url.clone(),
            oauth_token_url: format!("{}/token", server.base_url.clone()),
            state_dir: Some(tmp.path().to_path_buf()),
            ..Default::default()
        };
        let local_drv = GoogleDriveDriver::new_with_config(local_cfg);
        let dl_local = local_drv
            .resolve_download("file_4k", "Infuse/8.0")
            .await
            .expect("local_proxy resolve");
        assert!(dl_local.requires_proxy_headers());
        assert_eq!(
            dl_local.headers.get("Authorization").map(String::as_str),
            Some("Bearer ya29.mock_fresh_token")
        );
        assert!(dl_local.url.contains("/drive/v3/files/file_4k?supportsAllDrives=true&alt=media&acknowledgeAbuse=true"));
        assert_eq!(dl_local.file_size, 1_234_567_890);

        let info = local_drv.account_info().await.expect("account_info");
        assert_eq!(info.email_address, "test@example.com");
        assert_eq!(info.total_bytes, 2_199_023_255_552);

        // 2. Scheme 2A: edge_302 with sealed_ticket
        let edge_secret = "my-shared-edge-secret";
        let edge_cfg = GoogleDriveConfig {
            id: "gd-edge".into(),
            name: "GD Edge".into(),
            auth_mode: GoogleDriveAuthMode::OAuth2,
            client_id: "cid".into(),
            client_secret: "csec".into(),
            refresh_token: "rtok".into(),
            delivery_mode: GoogleDriveDeliveryMode::Edge302,
            edge_proxy_url: "https://gd-edge.example.com".into(),
            edge_proxy_secret: edge_secret.into(),
            edge_token_mode: GoogleDriveEdgeTokenMode::SealedTicket,
            edge_ticket_ttl_sec: 1200,
            api_base_url: server.base_url.clone(),
            oauth_token_url: format!("{}/token", server.base_url.clone()),
            state_dir: Some(tmp.path().to_path_buf()),
            ..Default::default()
        };
        let edge_drv = GoogleDriveDriver::new_with_config(edge_cfg);
        let dl_edge = edge_drv
            .resolve_download("file_4k", "Infuse/8.0")
            .await
            .expect("edge_302 sealed_ticket resolve");
        assert!(!dl_edge.requires_proxy_headers(), "edge 302 must not carry Authorization header");
        assert!(dl_edge.url.starts_with("https://gd-edge.example.com/p/"));
        let rest = dl_edge
            .url
            .strip_prefix("https://gd-edge.example.com/p/")
            .unwrap();
        let (ticket, fname) = rest.split_once('/').unwrap();
        assert_eq!(fname, "Inception.2010.2160p.mkv");
        let opened = open_edge_ticket(edge_secret, ticket).expect("decrypt ticket");
        assert_eq!(opened.fid, "file_4k");
        assert_eq!(opened.tok, "ya29.mock_fresh_token");
        assert!(opened.abuse);
        assert!(opened.exp > now_unix());

        // 3. Scheme 2B: edge_302 with signed_id
        let signed_cfg = GoogleDriveConfig {
            id: "gd-signed".into(),
            name: "GD Signed".into(),
            auth_mode: GoogleDriveAuthMode::OAuth2,
            client_id: "cid".into(),
            client_secret: "csec".into(),
            refresh_token: "rtok".into(),
            delivery_mode: GoogleDriveDeliveryMode::Edge302,
            edge_proxy_url: "https://gd-edge.example.com".into(),
            edge_proxy_secret: edge_secret.into(),
            edge_token_mode: GoogleDriveEdgeTokenMode::SignedId,
            edge_ticket_ttl_sec: 900,
            api_base_url: server.base_url.clone(),
            oauth_token_url: format!("{}/token", server.base_url.clone()),
            state_dir: Some(tmp.path().to_path_buf()),
            ..Default::default()
        };
        let signed_drv = GoogleDriveDriver::new_with_config(signed_cfg);
        let dl_signed = signed_drv
            .resolve_download("file_4k", "Infuse/8.0")
            .await
            .expect("edge_302 signed_id resolve");
        assert!(!dl_signed.requires_proxy_headers());
        assert!(dl_signed.url.starts_with("https://gd-edge.example.com/f/file_4k/"));
        assert!(dl_signed.url.contains("&sig="));

        // 4. Missing edge config with fallback enabled falls back cleanly to local_proxy
        let fallback_cfg = GoogleDriveConfig {
            id: "gd-fallback".into(),
            name: "GD Fallback".into(),
            auth_mode: GoogleDriveAuthMode::OAuth2,
            client_id: "cid".into(),
            client_secret: "csec".into(),
            refresh_token: "rtok".into(),
            delivery_mode: GoogleDriveDeliveryMode::Edge302,
            edge_proxy_url: String::new(),
            edge_proxy_secret: String::new(),
            edge_fallback_local_proxy: true,
            api_base_url: server.base_url.clone(),
            oauth_token_url: format!("{}/token", server.base_url.clone()),
            state_dir: Some(tmp.path().to_path_buf()),
            ..Default::default()
        };
        let fallback_drv = GoogleDriveDriver::new_with_config(fallback_cfg);
        let dl_fb = fallback_drv
            .resolve_download("file_4k", "Infuse/8.0")
            .await
            .expect("fallback resolve");
        assert!(dl_fb.requires_proxy_headers());
    }

    #[tokio::test]
    async fn list_path_shortcut_and_resumable_upload_work() {
        let server = MockServer::start(|req| {
            if req.path.starts_with("/drive/v3/files?") {
                if req.path.contains("name+%3D+%27Movies%27") || req.path.contains("name%20%3D%20%27Movies%27") {
                    return MockResponse::json(
                        200,
                        json!({
                            "files": [{
                                "id": "dir_movies",
                                "name": "Movies",
                                "mimeType": GD_FOLDER_MIME,
                                "parents": ["root"]
                            }]
                        }),
                    );
                }
                return MockResponse::json(
                    200,
                    json!({
                        "files": [
                            {
                                "id": "sc_1",
                                "name": "Linked.mkv",
                                "mimeType": GD_SHORTCUT_MIME,
                                "size": "4096",
                                "parents": ["dir_movies"],
                                "shortcutDetails": {
                                    "targetId": "real_file_99",
                                    "targetMimeType": "video/x-matroska"
                                }
                            }
                        ]
                    }),
                );
            }
            if req.method == "POST" && req.path.starts_with("/upload/drive/v3/files") {
                return MockResponse {
                    status: 200,
                    headers: vec![("Location".into(), "http://__HOST__/upload/session/abc".into())],
                    body: Vec::new(),
                };
            }
            if req.method == "PUT" && req.path.starts_with("/upload/session/abc") {
                return MockResponse::json(
                    200,
                    json!({
                        "id": "uploaded_file_1",
                        "name": "sample.mkv",
                        "size": "11",
                        "sha1Checksum": "2aae6c35c94fcfb415dbe95f408b9ce91ee846ed"
                    }),
                );
            }
            MockResponse::json(200, json!({}))
        })
        .await;

        let drv = GoogleDriveDriver::new_with_config(GoogleDriveConfig {
            id: "gd-vfs".into(),
            name: "GD VFS".into(),
            access_token: "ya29.static_test".into(),
            api_base_url: server.base_url.clone(),
            ..Default::default()
        });

        let dir = drv.get_dir_by_path("/Movies").await.expect("get_dir_by_path");
        assert_eq!(dir.id, "dir_movies");

        let list = drv.list_dir("dir_movies").await.expect("list_dir");
        assert_eq!(list.len(), 1);
        assert_eq!(list[0].id, "real_file_99");
        assert!(!list[0].is_dir);

        // Verify empty-file resumable upload works cleanly via custom mock server
        let tmp = tempfile::tempdir().unwrap();
        let fpath = tmp.path().join("sample.mkv");
        std::fs::write(&fpath, b"hello world").unwrap();
        let upload_server = MockServer::start({
            move |req| {
                if req.method == "POST" && req.path.starts_with("/upload/drive/v3/files") {
                    let host = req
                        .headers
                        .get("host")
                        .cloned()
                        .unwrap_or_else(|| "127.0.0.1".into());
                    return MockResponse {
                        status: 200,
                        headers: vec![("Location".into(), format!("http://{host}/upload/session/s1"))],
                        body: Vec::new(),
                    };
                }
                if req.method == "PUT" && req.path == "/upload/session/s1" {
                    assert_eq!(
                        req.headers.get("content-range").map(String::as_str),
                        Some("bytes 0-10/11")
                    );
                    assert_eq!(req.body, b"hello world");
                    return MockResponse::json(
                        200,
                        json!({
                            "id": "uploaded_file_1",
                            "name": "sample.mkv",
                            "size": "11",
                            "sha1Checksum": "2aae6c35c94fcfb415dbe95f408b9ce91ee846ed"
                        }),
                    );
                }
                MockResponse::json(404, json!({}))
            }
        })
        .await;
        let up_drv = GoogleDriveDriver::new_with_config(GoogleDriveConfig {
            id: "gd-up".into(),
            name: "GD Upload".into(),
            access_token: "ya29.static_test".into(),
            api_base_url: upload_server.base_url.clone(),
            ..Default::default()
        });
        let outcome = up_drv
            .upload_file(&fpath, "dir_movies", "sample.mkv")
            .await
            .expect("upload_file");
        assert_eq!(outcome.pick_code.as_deref(), Some("uploaded_file_1"));
        assert_eq!(outcome.file_size, 11);
    }
}
