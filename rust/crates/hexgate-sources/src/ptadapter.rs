//! `.hexgate-site.json` v1 custom PT adapter specification, domain-allowlisted sandbox,
//! declarative/script rule executor, read-only preview mode, and built-in AI guide
//! (aligned with Go `pkg/ptadapter/{spec,sandbox,ai_guide}.go`).

use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::OnceLock;
use std::time::Duration;

use base64::Engine as _;
use hexgate_core::{HexError, Result};
use regex::Regex;
use reqwest::header::{HeaderMap, HeaderName, HeaderValue};
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::bencode::{extract_magnet_info_hash, parse_torrent_metadata};
use crate::pt::parse_torznab_rss_items;

pub const CURRENT_FORMAT_VERSION: i32 = 1;
pub const MAX_SCRIPT_BYTES: usize = 512 * 1024;
pub const MAX_PREVIEW_ITEMS: usize = 20;
pub const MAX_HTTP_REQUESTS: u32 = 32;
pub const MAX_RESPONSE_BYTES: usize = 16 * 1024 * 1024;
pub const MAX_TORRENT_BYTES: usize = 10 * 1024 * 1024;
pub const MAX_REDIRECTS: usize = 10;

pub const VALID_OPERATIONS: &[&str] = &["latest", "search", "rss", "download", "profile", "messages"];
pub const PREVIEW_OPS: &[&str] = &["latest", "search", "rss", "profile"];

const FORBIDDEN_MANUAL_HEADERS: &[&str] = &[
    "cookie",
    "authorization",
    "x-api-key",
    "proxy-authorization",
];

fn re_valid_adapter_id() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"^[a-z0-9][a-z0-9_-]{0,63}$").unwrap())
}

fn re_valid_field_key() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"^[a-zA-Z_][a-zA-Z0-9_-]{0,63}$").unwrap())
}

/// Setting field exposed in a `.hexgate-site.json` adapter package.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SettingField {
    pub key: String,
    #[serde(default)]
    pub label: String,
    #[serde(rename = "type", default, skip_serializing_if = "String::is_empty")]
    pub field_type: String,
    #[serde(default)]
    pub secret: bool,
    #[serde(default)]
    pub required: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub placeholder: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub default: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub help: String,
}

/// Optional declarative operation rule (used natively in Rust or embedded as JSON in `script`).
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct DeclarativeOpRule {
    /// HTTP method (`GET` or `POST`).
    #[serde(default = "default_get")]
    pub method: String,
    /// Path or absolute URL template supporting `{query}`, `{imdb_id}`, `{tmdb_id}`,
    /// `{torrent_id}`, `{download_url}`, `{page}`, `{limit}`, `{rss_url}`, `{base_url}`.
    pub url: String,
    /// Optional request body template (JSON or form).
    #[serde(default)]
    pub body: Option<Value>,
    /// Auth injection mode: `all`, `cookie`, `authorization`, `api_key`, `none`.
    #[serde(default = "default_auth_all")]
    pub auth: String,
    /// Optional extra non-credential request headers.
    #[serde(default)]
    pub headers: BTreeMap<String, String>,
    /// Response parser mode: `json`, `rss`, `torrent`, `html`.
    #[serde(default = "default_format_json")]
    pub format: String,
    /// Dot-separated path into JSON response to reach items array (e.g. `"data.items"`).
    #[serde(default)]
    pub items_path: String,
    /// Field mapping for JSON extraction (`torrent_id`, `title`, `subtitle`, `page_url`,
    /// `download_url`, `size_bytes`, `seeders`, `leechers`, `publish_time`, `imdb_id`, `free`, `free_factor`, `hr`, `category`).
    #[serde(default)]
    pub fields: BTreeMap<String, String>,
    /// URL template for `page_url` / `download_url` using `{torrent_id}`.
    #[serde(default)]
    pub page_url_template: String,
    #[serde(default)]
    pub download_url_template: String,
}

fn default_get() -> String {
    "GET".into()
}

fn default_auth_all() -> String {
    "all".into()
}

fn default_format_json() -> String {
    "json".into()
}

/// `.hexgate-site.json` v1 custom PT site adapter package.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct AdapterPackage {
    #[serde(default)]
    pub format_version: i32,
    pub id: String,
    pub name: String,
    #[serde(default)]
    pub version: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(default)]
    pub domains: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub network_domains: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub credential_domains: Vec<String>,
    #[serde(default)]
    pub operations: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub settings_fields: Vec<SettingField>,
    #[serde(default)]
    pub script: String,
    /// Optional declarative operation rules (for zero-JS declarative adapters).
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub rules: BTreeMap<String, DeclarativeOpRule>,
}

/// Host-injected credentials (never exported in `.hexgate-site.json` or logs).
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct AdapterCredentials {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub cookie: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub authorization: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub api_key: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub passkey: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub rss_url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub user_agent: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub settings: BTreeMap<String, String>,
}

/// Input arguments for a single adapter execution.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ExecutionInput {
    #[serde(default)]
    pub query: String,
    #[serde(default)]
    pub imdb_id: String,
    #[serde(default)]
    pub tmdb_id: i64,
    #[serde(default)]
    pub media_type: String,
    #[serde(default)]
    pub page: i32,
    #[serde(default)]
    pub max_pages: i32,
    #[serde(default)]
    pub limit: usize,
    #[serde(default)]
    pub torrent_id: String,
    #[serde(default)]
    pub download_url: String,
}

/// Standard torrent item returned by `latest` / `search` / `rss`.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct AdapterItem {
    pub torrent_id: String,
    pub title: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub subtitle: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub page_url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub download_url: String,
    #[serde(default)]
    pub size_bytes: i64,
    #[serde(default)]
    pub seeders: i32,
    #[serde(default)]
    pub leechers: i32,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub publish_time: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub imdb_id: String,
    #[serde(default)]
    pub free: bool,
    #[serde(default)]
    pub free_factor: f64,
    #[serde(default)]
    pub hr: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub category: String,
}

/// User profile returned by `profile`.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct AdapterProfile {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub username: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub user_level: String,
    #[serde(default)]
    pub uploaded_bytes: i64,
    #[serde(default)]
    pub downloaded_bytes: i64,
    #[serde(default)]
    pub ratio: f64,
    #[serde(default)]
    pub bonus: f64,
    #[serde(default)]
    pub unread_messages: i32,
}

/// Result returned by `download`.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct AdapterDownloadResult {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub torrent_base64: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub download_url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub file_name: String,
}

/// Preview output (strictly read-only, capped at `MAX_PREVIEW_ITEMS`).
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum AdapterPreviewResult {
    Items {
        operation: String,
        items: Vec<AdapterItem>,
        truncated: bool,
    },
    Profile {
        profile: AdapterProfile,
    },
}

/// Normalize a domain or URL into a clean lowercase hostname.
pub fn normalize_domain(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err(HexError::InvalidInput("域名不能为空".into()));
    }
    let parsed = if trimmed.contains("://") {
        reqwest::Url::parse(trimmed)
    } else {
        reqwest::Url::parse(&format!("https://{trimmed}"))
    }
    .map_err(|_| HexError::InvalidInput(format!("无效的域名或 URL: {raw:?}")))?;

    let host = parsed
        .host_str()
        .unwrap_or("")
        .trim()
        .trim_end_matches('.')
        .to_ascii_lowercase();
    if host.is_empty()
        || host
            .chars()
            .any(|c| c.is_whitespace() || matches!(c, '/' | '\\' | '@'))
    {
        return Err(HexError::InvalidInput(format!("无效的域名: {raw:?}")));
    }
    Ok(host)
}

fn normalize_domain_list(list: &[String]) -> Result<Vec<String>> {
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for raw in list {
        if raw.trim().is_empty() {
            continue;
        }
        let d = normalize_domain(raw)?;
        if seen.insert(d.clone()) {
            out.push(d);
        }
    }
    Ok(out)
}

impl AdapterPackage {
    /// Normalize and strictly validate a `.hexgate-site.json` v1 adapter package.
    pub fn normalize_and_validate(&mut self) -> Result<()> {
        if self.format_version == 0 {
            self.format_version = CURRENT_FORMAT_VERSION;
        }
        if self.format_version != CURRENT_FORMAT_VERSION {
            return Err(HexError::InvalidInput(format!(
                "不支持的 format_version={}（当前仅支持 {CURRENT_FORMAT_VERSION}）",
                self.format_version
            )));
        }

        self.id = self.id.trim().to_ascii_lowercase();
        if !re_valid_adapter_id().is_match(&self.id) {
            return Err(HexError::InvalidInput(format!(
                "无效的站点 id {:?}（仅允许小写字母、数字、下划线和短横线，且须以字母或数字开头）",
                self.id
            )));
        }
        self.name = self.name.trim().to_owned();
        if self.name.is_empty() {
            return Err(HexError::InvalidInput("站点名称 name 不能为空".into()));
        }
        self.version = self.version.trim().to_owned();
        if self.version.is_empty() {
            self.version = "1.0.0".into();
        }
        self.description = self.description.trim().to_owned();

        self.domains = normalize_domain_list(&self.domains)?;
        if self.domains.is_empty() {
            return Err(HexError::InvalidInput(
                "domains 至少需要配置一个站点主域名".into(),
            ));
        }
        self.network_domains = normalize_domain_list(&self.network_domains)?;
        self.credential_domains = normalize_domain_list(&self.credential_domains)?;

        let mut seen_ops = HashSet::new();
        let mut clean_ops = Vec::new();
        for op in &self.operations {
            let norm = op.trim().to_ascii_lowercase();
            if norm.is_empty() {
                continue;
            }
            if !VALID_OPERATIONS.contains(&norm.as_str()) {
                return Err(HexError::InvalidInput(format!(
                    "不支持的操作类型 {op:?}（允许: {}）",
                    VALID_OPERATIONS.join(", ")
                )));
            }
            if seen_ops.insert(norm.clone()) {
                clean_ops.push(norm);
            }
        }
        if clean_ops.is_empty() {
            return Err(HexError::InvalidInput(
                "operations 至少需要声明一个支持的操作（如 latest / search / rss）".into(),
            ));
        }
        self.operations = clean_ops;

        let mut seen_fields = HashSet::new();
        for f in &mut self.settings_fields {
            f.key = f.key.trim().to_owned();
            if !re_valid_field_key().is_match(&f.key) {
                return Err(HexError::InvalidInput(format!(
                    "无效的 settings_fields key: {:?}",
                    f.key
                )));
            }
            if !seen_fields.insert(f.key.clone()) {
                return Err(HexError::InvalidInput(format!(
                    "重复的 settings_fields key: {:?}",
                    f.key
                )));
            }
            f.label = f.label.trim().to_owned();
            if f.label.is_empty() {
                f.label = f.key.clone();
            }
            if f.field_type.trim().is_empty() {
                f.field_type = if f.secret {
                    "password".into()
                } else {
                    "text".into()
                };
            }
        }

        self.script = self.script.trim().to_owned();
        if self.script.is_empty() && self.rules.is_empty() {
            return Err(HexError::InvalidInput("script 脚本内容不能为空".into()));
        }
        if self.script.len() > MAX_SCRIPT_BYTES {
            return Err(HexError::InvalidInput(format!(
                "script 超过最大长度限制（{} KB）",
                MAX_SCRIPT_BYTES / 1024
            )));
        }
        Ok(())
    }

    pub fn supports_operation(&self, op: &str) -> bool {
        let norm = op.trim().to_ascii_lowercase();
        self.operations.iter().any(|o| o == &norm)
    }

    pub fn primary_base_url(&self) -> String {
        self.domains
            .first()
            .map(|d| format!("https://{d}"))
            .unwrap_or_default()
    }

    /// Export a clean `.hexgate-site.json` without any host credentials or local secrets.
    pub fn marshal_export_json(&self) -> Result<String> {
        serde_json::to_string_pretty(self).map_err(|e| HexError::Serialization(e.to_string()))
    }
}

/// Parse and validate `.hexgate-site.json` bytes.
pub fn parse_package_json(raw: &[u8]) -> Result<AdapterPackage> {
    let mut pkg: AdapterPackage = serde_json::from_slice(raw)
        .map_err(|e| HexError::Parse(format!("解析适配包 JSON 失败: {e}")))?;
    pkg.normalize_and_validate()?;
    Ok(pkg)
}

/// Sandbox runtime options controlling base URL, host-injected credentials, and timeout.
#[derive(Debug, Clone)]
pub struct RuntimeOptions {
    pub base_url: String,
    pub credentials: AdapterCredentials,
    pub timeout: Duration,
    pub allow_http_local_ports: bool,
}

impl Default for RuntimeOptions {
    fn default() -> Self {
        Self {
            base_url: String::new(),
            credentials: AdapterCredentials::default(),
            timeout: Duration::from_secs(20),
            allow_http_local_ports: false,
        }
    }
}

/// HTTP response returned inside the sandbox (with `Set-Cookie` stripped).
#[derive(Debug, Clone)]
pub struct SandboxHttpResponse {
    pub status: u16,
    pub final_url: String,
    pub headers: HashMap<String, String>,
    pub body: Vec<u8>,
}

/// Security-enforcing sandbox HTTP client with strict domain allowlist,
/// forbidden manual credential header checks, redirect validation, and cross-domain credential stripping.
pub struct SandboxHttpClient {
    base_url: String,
    creds: AdapterCredentials,
    primary_set: HashSet<String>,
    network_set: HashSet<String>,
    cred_set: HashSet<String>,
    req_count: AtomicU32,
    http: reqwest::Client,
}

impl SandboxHttpClient {
    pub fn new(pkg: &AdapterPackage, opts: &RuntimeOptions) -> Result<Self> {
        let base_url = if opts.base_url.trim().is_empty() {
            pkg.primary_base_url()
        } else {
            opts.base_url.trim().trim_end_matches('/').to_owned()
        };
        let mut primary_set = HashSet::new();
        let mut network_set = HashSet::new();
        let mut cred_set = HashSet::new();

        for d in &pkg.domains {
            let low = d.to_ascii_lowercase();
            primary_set.insert(low.clone());
            network_set.insert(low);
        }
        if let Ok(u) = reqwest::Url::parse(&base_url)
            && let Some(h) = u.host_str()
        {
            let low = h.to_ascii_lowercase();
            primary_set.insert(low.clone());
            network_set.insert(low);
        }
        for d in &pkg.network_domains {
            network_set.insert(d.to_ascii_lowercase());
        }
        for d in &pkg.credential_domains {
            let low = d.to_ascii_lowercase();
            cred_set.insert(low.clone());
            network_set.insert(low);
        }

        // Disable automatic redirects so every hop is manually validated and stripped on cross-domain.
        let http = reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .timeout(opts.timeout.min(Duration::from_secs(30)))
            .build()
            .map_err(|e| HexError::Network(e.to_string()))?;

        Ok(Self {
            base_url,
            creds: opts.credentials.clone(),
            primary_set,
            network_set,
            cred_set,
            req_count: AtomicU32::new(0),
            http,
        })
    }

    pub fn is_host_allowed(&self, host: &str) -> bool {
        let low = host.trim().to_ascii_lowercase();
        !low.is_empty() && self.network_set.contains(&low)
    }

    pub fn is_primary_host(&self, host: &str) -> bool {
        self.primary_set.contains(&host.trim().to_ascii_lowercase())
    }

    /// Primary hosts always allow credential injection; `credential_domains` ONLY allow HTTPS on port 443.
    pub fn can_inject_credentials(&self, url: &reqwest::Url) -> bool {
        let Some(host) = url.host_str() else {
            return false;
        };
        let low = host.to_ascii_lowercase();
        if self.primary_set.contains(&low) {
            return true;
        }
        if self.cred_set.contains(&low) {
            return url.scheme().eq_ignore_ascii_case("https")
                && url.port().is_none_or(|p| p == 443);
        }
        false
    }

    pub fn validate_target_url(&self, url: &reqwest::Url) -> Result<()> {
        let scheme = url.scheme().to_ascii_lowercase();
        if scheme != "http" && scheme != "https" {
            return Err(HexError::InvalidInput(format!(
                "disallowed URL scheme: {scheme}"
            )));
        }
        let host = url.host_str().unwrap_or("");
        if !self.is_host_allowed(host) {
            return Err(HexError::RiskBlocked(format!(
                "host {host:?} is not in adapter domain allowlist"
            )));
        }
        Ok(())
    }

    pub fn resolve_url(&self, raw: &str) -> Result<reqwest::Url> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return reqwest::Url::parse(&self.base_url)
                .map_err(|e| HexError::InvalidInput(format!("invalid base url: {e}")));
        }
        if let Ok(abs) = reqwest::Url::parse(trimmed) {
            return Ok(abs);
        }
        let base = reqwest::Url::parse(&self.base_url)
            .map_err(|e| HexError::InvalidInput(format!("invalid base url: {e}")))?;
        base.join(trimmed)
            .map_err(|e| HexError::InvalidInput(format!("invalid relative url {raw:?}: {e}")))
    }

    fn build_headers_for_url(
        &self,
        url: &reqwest::Url,
        extra_headers: &BTreeMap<String, String>,
        auth_mode: &str,
    ) -> Result<HeaderMap> {
        let mut hdrs = HeaderMap::new();
        let ua = if self.creds.user_agent.trim().is_empty() {
            "Mozilla/5.0 (compatible; Hexgate-PT-Adapter/1.0)"
        } else {
            self.creds.user_agent.trim()
        };
        if let Ok(v) = HeaderValue::from_str(ua) {
            hdrs.insert(reqwest::header::USER_AGENT, v);
        }

        for (k, v) in extra_headers {
            let lk = k.trim().to_ascii_lowercase();
            if FORBIDDEN_MANUAL_HEADERS.contains(&lk.as_str()) {
                return Err(HexError::RiskBlocked(format!(
                    "manual {k:?} header is forbidden; use auth mode instead"
                )));
            }
            if lk.is_empty() {
                continue;
            }
            if let (Ok(name), Ok(val)) = (HeaderName::from_bytes(lk.as_bytes()), HeaderValue::from_str(v)) {
                hdrs.insert(name, val);
            }
        }

        let mode = auth_mode.trim().to_ascii_lowercase();
        let mode = if mode.is_empty() { "all" } else { mode.as_str() };
        if mode != "none" && self.can_inject_credentials(url) {
            let inject_cookie = matches!(mode, "all" | "cookie") && !self.creds.cookie.is_empty();
            let inject_auth =
                matches!(mode, "all" | "authorization") && !self.creds.authorization.is_empty();
            let inject_apikey =
                matches!(mode, "all" | "api_key") && !self.creds.api_key.is_empty();

            if inject_cookie && let Ok(v) = HeaderValue::from_str(&self.creds.cookie) {
                hdrs.insert(reqwest::header::COOKIE, v);
            }
            if inject_auth && let Ok(v) = HeaderValue::from_str(&self.creds.authorization) {
                hdrs.insert(reqwest::header::AUTHORIZATION, v);
            }
            if inject_apikey && let Ok(v) = HeaderValue::from_str(&self.creds.api_key) {
                hdrs.insert(HeaderName::from_static("x-api-key"), v);
            }
        }
        Ok(hdrs)
    }

    /// Execute an HTTP request enforcing domain allowlist, forbidden headers, per-hop redirect
    /// allowlist & credential stripping, request quota, and response byte ceiling.
    pub async fn request(
        &self,
        method: &str,
        raw_url: &str,
        body: Option<Vec<u8>>,
        extra_headers: &BTreeMap<String, String>,
        auth_mode: &str,
        max_bytes: usize,
    ) -> Result<SandboxHttpResponse> {
        let count = self.req_count.fetch_add(1, Ordering::SeqCst) + 1;
        if count > MAX_HTTP_REQUESTS {
            return Err(HexError::RateLimited(format!(
                "HTTP request quota exceeded (max {MAX_HTTP_REQUESTS})"
            )));
        }

        let mut cur_url = self.resolve_url(raw_url)?;
        let mut cur_method = method.trim().to_ascii_uppercase();
        if cur_method.is_empty() {
            cur_method = "GET".into();
        }
        let mut cur_body = body;

        for hop in 0..=MAX_REDIRECTS {
            self.validate_target_url(&cur_url)?;
            let headers = self.build_headers_for_url(&cur_url, extra_headers, auth_mode)?;
            let req_method = reqwest::Method::from_bytes(cur_method.as_bytes())
                .map_err(|_| HexError::InvalidInput(format!("invalid HTTP method: {cur_method}")))?;
            let mut req = self.http.request(req_method, cur_url.clone()).headers(headers);
            if let Some(ref b) = cur_body {
                req = req.body(b.clone());
            }
            let resp = req
                .send()
                .await
                .map_err(|e| HexError::Network(format!("adapter HTTP request failed: {e}")))?;

            let status = resp.status();
            if status.is_redirection()
                && let Some(loc) = resp.headers().get(reqwest::header::LOCATION)
                && let Ok(loc_str) = loc.to_str()
            {
                if hop >= MAX_REDIRECTS {
                    return Err(HexError::Network("redirect limit exceeded".into()));
                }
                cur_url = cur_url
                    .join(loc_str.trim())
                    .map_err(|_| HexError::InvalidInput("invalid redirect Location".into()))?;
                if status.as_u16() == 301 || status.as_u16() == 302 || status.as_u16() == 303 {
                    cur_method = "GET".into();
                    cur_body = None;
                }
                continue;
            }

            let mut resp_headers = HashMap::new();
            for (k, v) in resp.headers() {
                let lk = k.as_str().to_ascii_lowercase();
                if lk == "set-cookie" {
                    continue;
                }
                if let Ok(s) = v.to_str() {
                    resp_headers.insert(lk, s.to_owned());
                }
            }

            let bytes = resp
                .bytes()
                .await
                .map_err(|e| HexError::Network(format!("read adapter response: {e}")))?;
            if bytes.len() > max_bytes {
                return Err(HexError::InvalidInput(format!(
                    "HTTP response exceeded size limit ({max_bytes} bytes)"
                )));
            }

            return Ok(SandboxHttpResponse {
                status: status.as_u16(),
                final_url: cur_url.to_string(),
                headers: resp_headers,
                body: bytes.to_vec(),
            });
        }
        Err(HexError::Network("redirect limit exceeded".into()))
    }
}

/// Resolve declarative rules either from `pkg.rules` or from a JSON-encoded `pkg.script`
/// or simple JS helper conventions (`http_get(absolute_url("..."))`).
fn resolve_declarative_rule(pkg: &AdapterPackage, operation: &str) -> Option<DeclarativeOpRule> {
    if let Some(rule) = pkg.rules.get(operation) {
        return Some(rule.clone());
    }
    let trimmed = pkg.script.trim();
    if trimmed.starts_with('{')
        && let Ok(map) = serde_json::from_str::<BTreeMap<String, DeclarativeOpRule>>(trimmed)
        && let Some(rule) = map.get(operation)
    {
        return Some(rule.clone());
    }
    // Lightweight heuristic fallback for simple RSS/download JS scripts when `rss` or `download` is requested.
    if operation == "rss" && trimmed.contains("rss_items(") {
        return Some(DeclarativeOpRule {
            method: "GET".into(),
            url: "{rss_url}".into(),
            auth: "all".into(),
            format: "rss".into(),
            ..Default::default()
        });
    }
    if operation == "download" && trimmed.contains("torrent_get(") {
        return Some(DeclarativeOpRule {
            method: "GET".into(),
            url: "{download_url}".into(),
            auth: "all".into(),
            format: "torrent".into(),
            ..Default::default()
        });
    }
    None
}

fn interpolate_template(
    tpl: &str,
    base_url: &str,
    creds: &AdapterCredentials,
    input: &ExecutionInput,
    settings: &BTreeMap<String, String>,
) -> String {
    let mut s = tpl.to_owned();
    let page = input.page.max(1);
    let limit = if input.limit == 0 { 50 } else { input.limit };
    s = s.replace("{base_url}", base_url);
    s = s.replace("{rss_url}", creds.rss_url.trim());
    s = s.replace("{query}", &urlencoding::encode(&input.query));
    s = s.replace("{query_raw}", &input.query);
    s = s.replace("{imdb_id}", &urlencoding::encode(&input.imdb_id));
    s = s.replace("{tmdb_id}", &input.tmdb_id.to_string());
    s = s.replace("{media_type}", &urlencoding::encode(&input.media_type));
    s = s.replace("{page}", &page.to_string());
    s = s.replace("{limit}", &limit.to_string());
    s = s.replace("{torrent_id}", &urlencoding::encode(&input.torrent_id));
    s = s.replace("{download_url}", input.download_url.trim());
    for (k, v) in settings {
        s = s.replace(&format!("{{settings.{k}}}"), &urlencoding::encode(v));
    }
    s
}

fn interpolate_json_value(
    val: &Value,
    base_url: &str,
    creds: &AdapterCredentials,
    input: &ExecutionInput,
    settings: &BTreeMap<String, String>,
) -> Value {
    match val {
        Value::String(s) => Value::String(interpolate_template(s, base_url, creds, input, settings)),
        Value::Array(arr) => Value::Array(
            arr.iter()
                .map(|v| interpolate_json_value(v, base_url, creds, input, settings))
                .collect(),
        ),
        Value::Object(map) => Value::Object(
            map.iter()
                .map(|(k, v)| {
                    (
                        k.clone(),
                        interpolate_json_value(v, base_url, creds, input, settings),
                    )
                })
                .collect(),
        ),
        other => other.clone(),
    }
}

fn json_dot_get<'a>(val: &'a Value, path: &str) -> Option<&'a Value> {
    if path.trim().is_empty() {
        return Some(val);
    }
    let mut cur = val;
    for seg in path.split('.') {
        let seg = seg.trim();
        if seg.is_empty() {
            continue;
        }
        cur = cur.get(seg)?;
    }
    Some(cur)
}

fn val_as_string(v: Option<&Value>) -> String {
    match v {
        Some(Value::String(s)) => s.trim().to_owned(),
        Some(Value::Number(n)) => n.to_string(),
        Some(Value::Bool(b)) => b.to_string(),
        _ => String::new(),
    }
}

fn val_as_i64(v: Option<&Value>) -> i64 {
    match v {
        Some(Value::Number(n)) => n.as_i64().or_else(|| n.as_f64().map(|f| f as i64)).unwrap_or(0),
        Some(Value::String(s)) => s.trim().parse::<i64>().unwrap_or(0),
        _ => 0,
    }
}

fn val_as_f64(v: Option<&Value>) -> f64 {
    match v {
        Some(Value::Number(n)) => n.as_f64().unwrap_or(0.0),
        Some(Value::String(s)) => s.trim().parse::<f64>().unwrap_or(0.0),
        _ => 0.0,
    }
}

fn val_as_bool(v: Option<&Value>) -> bool {
    match v {
        Some(Value::Bool(b)) => *b,
        Some(Value::Number(n)) => n.as_i64().unwrap_or(0) != 0,
        Some(Value::String(s)) => matches!(
            s.trim().to_ascii_lowercase().as_str(),
            "true" | "1" | "yes"
        ),
        _ => false,
    }
}

fn build_effective_settings(pkg: &AdapterPackage, creds: &AdapterCredentials) -> BTreeMap<String, String> {
    let mut settings = BTreeMap::new();
    for f in &pkg.settings_fields {
        if !f.default.is_empty() {
            settings.insert(f.key.clone(), f.default.clone());
        }
    }
    for (k, v) in &creds.settings {
        settings.insert(k.clone(), v.clone());
    }
    settings
}

/// Execute `latest`, `search`, or `rss` on a validated `AdapterPackage`.
pub async fn execute_items(
    pkg: &AdapterPackage,
    operation: &str,
    input: &ExecutionInput,
    opts: &RuntimeOptions,
) -> Result<Vec<AdapterItem>> {
    let mut validated = pkg.clone();
    validated.normalize_and_validate()?;
    let op = operation.trim().to_ascii_lowercase();
    if !validated.supports_operation(&op) {
        return Err(HexError::Unsupported(format!(
            "适配包 {:?} 未声明支持操作 {op:?}",
            validated.id
        )));
    }
    let rule = resolve_declarative_rule(&validated, &op).ok_or_else(|| {
        HexError::Unsupported(format!(
            "适配包 {:?} 的操作 {op:?} 缺少声明式规则配置（请在 rules.{op} 或 JSON script 中定义）",
            validated.id
        ))
    })?;

    let client = SandboxHttpClient::new(&validated, opts)?;
    let settings = build_effective_settings(&validated, &opts.credentials);
    let url = interpolate_template(&rule.url, &client.base_url, &opts.credentials, input, &settings);
    let body_bytes = rule.body.as_ref().map(|b| {
        let interp = interpolate_json_value(b, &client.base_url, &opts.credentials, input, &settings);
        serde_json::to_vec(&interp).unwrap_or_default()
    });
    let mut extra_headers = rule.headers.clone();
    if body_bytes.is_some()
        && !extra_headers
            .keys()
            .any(|k| k.eq_ignore_ascii_case("content-type"))
    {
        extra_headers.insert("Content-Type".into(), "application/json".into());
    }

    let resp = client
        .request(
            &rule.method,
            &url,
            body_bytes,
            &extra_headers,
            &rule.auth,
            MAX_RESPONSE_BYTES,
        )
        .await?;
    if resp.status >= 400 {
        return Err(HexError::upstream(format!(
            "adapter {op} HTTP {}",
            resp.status
        )));
    }

    let limit = if input.limit == 0 { 50 } else { input.limit };
    let fmt = rule.format.trim().to_ascii_lowercase();
    if fmt == "rss" {
        let xml = String::from_utf8_lossy(&resp.body);
        let parsed = parse_torznab_rss_items(&xml, &validated.id)?;
        let out = parsed
            .into_iter()
            .take(limit)
            .map(|c| AdapterItem {
                torrent_id: c.external_id,
                title: c.title,
                subtitle: c.subtitle,
                page_url: c.detail_url,
                download_url: c.download_url,
                size_bytes: c.size_bytes,
                seeders: c.seeders.unwrap_or(0),
                leechers: c.leechers.unwrap_or(0),
                publish_time: if c.published_at > 0 {
                    c.published_at.to_string()
                } else {
                    String::new()
                },
                imdb_id: c.imdb_id,
                free: c.download_factor.is_some_and(|f| f == 0.0),
                free_factor: c.download_factor.unwrap_or(1.0),
                hr: c.hit_and_run.unwrap_or(false),
                category: c.category,
            })
            .collect();
        return Ok(out);
    }

    // Default JSON extraction
    let val: Value = serde_json::from_slice(&resp.body)
        .map_err(|e| HexError::Parse(format!("adapter json parse: {e}")))?;
    let items_val = if !rule.items_path.is_empty() {
        json_dot_get(&val, &rule.items_path)
    } else {
        val.get("items")
            .or_else(|| val.pointer("/data/items"))
            .or_else(|| val.pointer("/data/data"))
            .or(Some(&val))
    };
    let Some(arr) = items_val.and_then(Value::as_array) else {
        return Ok(Vec::new());
    };

    let field_key = |logical: &str, default_key: &str| -> String {
        rule.fields
            .get(logical)
            .cloned()
            .unwrap_or_else(|| default_key.to_owned())
    };
    let mut out = Vec::with_capacity(arr.len().min(limit));
    for row in arr.iter().take(limit) {
        let tid = val_as_string(json_dot_get(row, &field_key("torrent_id", "id")));
        let title = val_as_string(json_dot_get(row, &field_key("title", "title")));
        if title.is_empty() {
            continue;
        }
        let subtitle = val_as_string(json_dot_get(row, &field_key("subtitle", "subtitle")));
        let mut page_url = val_as_string(json_dot_get(row, &field_key("page_url", "page_url")));
        if page_url.is_empty() && !rule.page_url_template.is_empty() {
            page_url = rule.page_url_template.replace("{torrent_id}", &tid);
        }
        if !page_url.is_empty()
            && let Ok(abs) = client.resolve_url(&page_url)
        {
            page_url = abs.to_string();
        }
        let mut download_url =
            val_as_string(json_dot_get(row, &field_key("download_url", "download_url")));
        if download_url.is_empty() && !rule.download_url_template.is_empty() {
            download_url = rule.download_url_template.replace("{torrent_id}", &tid);
        }
        if !download_url.is_empty()
            && !download_url.to_ascii_lowercase().starts_with("magnet:?")
            && let Ok(abs) = client.resolve_url(&download_url)
        {
            download_url = abs.to_string();
        }
        let free = val_as_bool(json_dot_get(row, &field_key("free", "is_free")));
        let ff_raw = json_dot_get(row, &field_key("free_factor", "free_factor"));
        let free_factor = if ff_raw.is_some() {
            val_as_f64(ff_raw)
        } else if free {
            0.0
        } else {
            1.0
        };
        out.push(AdapterItem {
            torrent_id: tid,
            title,
            subtitle,
            page_url,
            download_url,
            size_bytes: val_as_i64(json_dot_get(row, &field_key("size_bytes", "size"))),
            seeders: val_as_i64(json_dot_get(row, &field_key("seeders", "seeders"))) as i32,
            leechers: val_as_i64(json_dot_get(row, &field_key("leechers", "leechers"))) as i32,
            publish_time: val_as_string(json_dot_get(
                row,
                &field_key("publish_time", "publish_time"),
            )),
            imdb_id: val_as_string(json_dot_get(row, &field_key("imdb_id", "imdb_id"))),
            free,
            free_factor,
            hr: val_as_bool(json_dot_get(row, &field_key("hr", "hr"))),
            category: val_as_string(json_dot_get(row, &field_key("category", "category"))),
        });
    }
    Ok(out)
}

/// Execute `download` operation and validate `.torrent` bencode or magnet URI.
pub async fn execute_download(
    pkg: &AdapterPackage,
    input: &ExecutionInput,
    opts: &RuntimeOptions,
) -> Result<AdapterDownloadResult> {
    let mut validated = pkg.clone();
    validated.normalize_and_validate()?;
    if !validated.supports_operation("download") {
        return Err(HexError::Unsupported(format!(
            "适配包 {:?} 未声明支持 download 操作",
            validated.id
        )));
    }
    let rule = resolve_declarative_rule(&validated, "download").ok_or_else(|| {
        HexError::Unsupported(format!("适配包 {:?} 缺少 download 规则", validated.id))
    })?;
    let client = SandboxHttpClient::new(&validated, opts)?;
    let settings = build_effective_settings(&validated, &opts.credentials);
    let target = interpolate_template(&rule.url, &client.base_url, &opts.credentials, input, &settings);

    if target.to_ascii_lowercase().starts_with("magnet:?") {
        let _ = extract_magnet_info_hash(&target);
        return Ok(AdapterDownloadResult {
            torrent_base64: String::new(),
            download_url: target,
            file_name: format!("{}.magnet", input.torrent_id),
        });
    }

    let resp = client
        .request(
            &rule.method,
            &target,
            None,
            &rule.headers,
            &rule.auth,
            MAX_TORRENT_BYTES,
        )
        .await?;
    if resp.status >= 400 {
        return Err(HexError::upstream(format!(
            "adapter download HTTP {}",
            resp.status
        )));
    }
    let meta = parse_torrent_metadata(&resp.body)?;
    let file_name = if !meta.name.is_empty() {
        format!("{}.torrent", meta.name)
    } else if !input.torrent_id.is_empty() {
        format!("{}.torrent", input.torrent_id)
    } else {
        format!("{}.torrent", meta.info_hash)
    };
    Ok(AdapterDownloadResult {
        torrent_base64: base64::engine::general_purpose::STANDARD.encode(&resp.body),
        download_url: target,
        file_name,
    })
}

/// Execute `profile` operation.
pub async fn execute_profile(
    pkg: &AdapterPackage,
    opts: &RuntimeOptions,
) -> Result<AdapterProfile> {
    let mut validated = pkg.clone();
    validated.normalize_and_validate()?;
    if !validated.supports_operation("profile") {
        return Err(HexError::Unsupported(format!(
            "适配包 {:?} 未声明支持 profile 操作",
            validated.id
        )));
    }
    let rule = resolve_declarative_rule(&validated, "profile").ok_or_else(|| {
        HexError::Unsupported(format!("适配包 {:?} 缺少 profile 规则", validated.id))
    })?;
    let client = SandboxHttpClient::new(&validated, opts)?;
    let settings = build_effective_settings(&validated, &opts.credentials);
    let url = interpolate_template(
        &rule.url,
        &client.base_url,
        &opts.credentials,
        &ExecutionInput::default(),
        &settings,
    );
    let resp = client
        .request(
            &rule.method,
            &url,
            None,
            &rule.headers,
            &rule.auth,
            MAX_RESPONSE_BYTES,
        )
        .await?;
    if resp.status >= 400 {
        return Err(HexError::upstream(format!(
            "adapter profile HTTP {}",
            resp.status
        )));
    }
    let val: Value = serde_json::from_slice(&resp.body)
        .map_err(|e| HexError::Parse(format!("adapter profile json: {e}")))?;
    let root = if !rule.items_path.is_empty() {
        json_dot_get(&val, &rule.items_path).unwrap_or(&val)
    } else {
        val.get("data").unwrap_or(&val)
    };
    let fk = |logical: &str, def: &str| -> String {
        rule.fields
            .get(logical)
            .cloned()
            .unwrap_or_else(|| def.to_owned())
    };
    Ok(AdapterProfile {
        username: val_as_string(json_dot_get(root, &fk("username", "username"))),
        user_level: val_as_string(json_dot_get(root, &fk("user_level", "user_level"))),
        uploaded_bytes: val_as_i64(json_dot_get(root, &fk("uploaded_bytes", "uploaded_bytes"))),
        downloaded_bytes: val_as_i64(json_dot_get(
            root,
            &fk("downloaded_bytes", "downloaded_bytes"),
        )),
        ratio: val_as_f64(json_dot_get(root, &fk("ratio", "ratio"))),
        bonus: val_as_f64(json_dot_get(root, &fk("bonus", "bonus"))),
        unread_messages: val_as_i64(json_dot_get(
            root,
            &fk("unread_messages", "unread_messages"),
        )) as i32,
    })
}

/// Strictly read-only preview execution (ONLY allows `latest`, `search`, `rss`, `profile`,
/// refuses `download`, and caps output at `MAX_PREVIEW_ITEMS`).
pub async fn execute_preview(
    pkg: &AdapterPackage,
    operation: &str,
    input: &ExecutionInput,
    opts: &RuntimeOptions,
) -> Result<AdapterPreviewResult> {
    let op = operation.trim().to_ascii_lowercase();
    if !PREVIEW_OPS.contains(&op.as_str()) {
        return Err(HexError::RiskBlocked(format!(
            "预览接口仅允许只读操作（{}），拒绝执行 {op:?}",
            PREVIEW_OPS.join(", ")
        )));
    }
    if op == "profile" {
        let profile = execute_profile(pkg, opts).await?;
        return Ok(AdapterPreviewResult::Profile { profile });
    }
    let mut bounded_input = input.clone();
    if bounded_input.limit == 0 || bounded_input.limit > MAX_PREVIEW_ITEMS + 1 {
        bounded_input.limit = MAX_PREVIEW_ITEMS + 1;
    }
    let mut items = execute_items(pkg, &op, &bounded_input, opts).await?;
    let truncated = items.len() > MAX_PREVIEW_ITEMS;
    if truncated {
        items.truncate(MAX_PREVIEW_ITEMS);
    }
    Ok(AdapterPreviewResult::Items {
        operation: op,
        items,
        truncated,
    })
}

/// Built-in AI authoring specification for `.hexgate-site.json` v1 adapters
/// (aligned with Go `pkg/ptadapter/ai_guide.go`).
pub const AI_GUIDE_MARKDOWN: &str = r#"# Hexgate 自定义 PT 站点适配开发规范（v1 · 沙箱规范）

> 将本说明文档与目标 PT 站的页面 HTML 片段 / API 返回 JSON 一并发送给大模型，即可生成可直接导入 Hexgate 的 `*.hexgate-site.json` 适配包。

---

## 1. 适配包 JSON 结构（`format_version: 1`）

```json
{
  "format_version": 1,
  "id": "example-pt",
  "name": "Example PT",
  "version": "1.0.0",
  "description": "适配 Example PT 站点的搜索、最新列表与种子下载",
  "domains": ["example-pt.org"],
  "network_domains": ["api.example-pt.org"],
  "credential_domains": ["api.example-pt.org"],
  "operations": ["latest", "search", "rss", "download", "profile"],
  "settings_fields": [
    {
      "key": "passkey",
      "label": "RSS Passkey",
      "type": "password",
      "secret": true,
      "placeholder": "可选：用于 RSS 或直下种子"
    }
  ],
  "script": "function latest(ctx) { ... }"
}
```

### 字段说明
- `id`：唯一标识，仅允许小写字母、数字、下划线和短横线（正则 `^[a-z0-9][a-z0-9_-]{0,63}$`）。
- `domains`：站点主域名数组（至少 1 个），自动允许网络访问与宿主凭据注入。
- `network_domains`：可选，脚本需要访问的附加域名白名单（默认不注入凭据）。
- `credential_domains`：可选，允许宿主跨域注入凭据的附加域名（**仅限标准 HTTPS 443 端口**）。
- `operations`：声明支持的操作，可选值：`latest`、`search`、`rss`、`download`、`profile`、`messages`。
- `settings_fields`：可选的站点自定义扩展参数（导出适配包时永远不包含用户填写的本机值与密钥）。

---

## 2. 标准契约

1. `latest` / `search` / `rss` 返回条目数组：
   `torrent_id`, `title`, `subtitle`, `page_url`, `download_url`, `size_bytes`, `seeders`, `leechers`, `publish_time`, `imdb_id`, `free`, `free_factor`, `hr`, `category`。
2. `download` 返回：`torrent_base64`（经 Bencode 校验）、`download_url`、`file_name`。
3. `profile` 返回：`username`, `user_level`, `uploaded_bytes`, `downloaded_bytes`, `ratio`, `bonus`, `unread_messages`。

---

## 3. 安全硬限制（违反将直接中断执行）

1. **严禁手动设置凭据头**：禁止在请求头中手动传入 `Cookie`、`Authorization`、`X-API-Key`、`Proxy-Authorization`，必须由宿主按 `auth` 模式（`all | cookie | authorization | api_key | none`）统一注入。
2. **严格域名白名单**：只能请求 `domains` 与 `network_domains` 内的域名；HTTP 重定向每一跳都会重新校验白名单并在跨域时剥离凭据；`credential_domains` 仅允许 HTTPS 443 端口。
3. **执行配额**：单次调用最多 **32 次 HTTP 请求**、单响应上限 **16 MB**、种子上限 **10 MB**、执行硬超时 **20 秒**。
4. **生命周期安全**：新导入或替换的适配包默认停用；预览接口（Preview）仅允许执行只读操作（`latest`/`search`/`rss`/`profile`），最多返回 20 条，绝不触发 `download` 或下载器。
"#;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn validates_package_spec_and_security_domain_rules() {
        let raw = r#"{
            "format_version": 1,
            "id": "Example-PT",
            "name": "Example PT",
            "domains": ["https://example-pt.org/"],
            "network_domains": ["cdn.example-pt.org"],
            "credential_domains": ["api.example-pt.org"],
            "operations": ["search", "latest", "download"],
            "script": "function search(ctx) { return []; }"
        }"#;
        let pkg = parse_package_json(raw.as_bytes()).unwrap();
        assert_eq!(pkg.id, "example-pt");
        assert_eq!(pkg.domains, vec!["example-pt.org"]);

        let sandbox = SandboxHttpClient::new(&pkg, &RuntimeOptions::default()).unwrap();
        assert!(sandbox.is_host_allowed("example-pt.org"));
        assert!(sandbox.is_host_allowed("cdn.example-pt.org"));
        assert!(!sandbox.is_host_allowed("evil.com"));

        // Primary domain allows credentials
        let u_primary = reqwest::Url::parse("https://example-pt.org/torrents.php").unwrap();
        assert!(sandbox.can_inject_credentials(&u_primary));
        // network_domains does NOT allow credentials
        let u_cdn = reqwest::Url::parse("https://cdn.example-pt.org/a.png").unwrap();
        assert!(!sandbox.can_inject_credentials(&u_cdn));
        // credential_domains ONLY allows HTTPS port 443
        let u_api_https = reqwest::Url::parse("https://api.example-pt.org/v1").unwrap();
        assert!(sandbox.can_inject_credentials(&u_api_https));
        let u_api_http = reqwest::Url::parse("http://api.example-pt.org/v1").unwrap();
        assert!(!sandbox.can_inject_credentials(&u_api_http));
        let u_api_port = reqwest::Url::parse("https://api.example-pt.org:8443/v1").unwrap();
        assert!(!sandbox.can_inject_credentials(&u_api_port));

        // Forbidden manual headers must be rejected
        let mut bad_hdrs = BTreeMap::new();
        bad_hdrs.insert("Cookie".into(), "steal=1".into());
        assert!(sandbox
            .build_headers_for_url(&u_primary, &bad_hdrs, "all")
            .is_err());
    }

    #[tokio::test]
    async fn preview_blocks_download_operation() {
        let pkg = parse_package_json(
            br#"{
                "format_version": 1,
                "id": "demo",
                "name": "Demo",
                "domains": ["demo.local"],
                "operations": ["search", "download"],
                "script": "function download(ctx) {}"
            }"#,
        )
        .unwrap();
        let err = execute_preview(
            &pkg,
            "download",
            &ExecutionInput::default(),
            &RuntimeOptions::default(),
        )
        .await
        .unwrap_err();
        assert!(matches!(err, HexError::RiskBlocked(_)));
    }
}
