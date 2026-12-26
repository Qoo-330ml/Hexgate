use std::collections::HashMap;
use std::sync::Arc;
use std::time::{Duration, Instant};

use base64::Engine as _;
use base64::engine::general_purpose::{STANDARD as BASE64_STD, URL_SAFE_NO_PAD as BASE64_URL};
use hexgate_core::vfs::{DownloadInfo, SpaceInfo, VfsFile};
use hexgate_core::{HexError, Result};
use parking_lot::RwLock;
use rand::RngCore;
use reqwest::header::{AUTHORIZATION, CONTENT_TYPE, HeaderMap, HeaderValue, USER_AGENT};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest as _, Sha256};

pub const DEFAULT_OPEN_CLIENT_ID: &str = "100195135";
pub const OPEN_API_BASE: &str = "https://proapi.115.com";
pub const OPEN_PASSPORT_BASE: &str = "https://passportapi.115.com";
pub const OPEN_QRCODE_BASE: &str = "https://qrcodeapi.115.com";
pub const OPEN_USER_INFO: &str = "https://proapi.115.com/open/user/info";
pub const OPEN_VIDEO_PLAY: &str = "https://proapi.115.com/open/video/play";
pub const OPEN_UFILE_DOWNURL: &str = "https://proapi.115.com/open/ufile/downurl";
pub const OPEN_TOKEN_REFRESH: &str = "https://passportapi.115.com/open/refreshToken";

const DEFAULT_OPEN_UA: &str = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36";

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenUserInfo {
    pub user_id: String,
    pub user_name: String,
    pub space: SpaceInfo,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenVideoStream {
    pub title: String,
    pub definition: i32,
    pub width: i32,
    pub height: i32,
    pub url: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenVideoPlayInfo {
    pub file_id: String,
    pub file_name: String,
    pub duration_secs: f64,
    pub width: i32,
    pub height: i32,
    pub streams: Vec<OpenVideoStream>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenDeviceCodeSession {
    pub uid: String,
    pub time: i64,
    pub qrcode: String,
    pub sign: String,
    pub code_verifier: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenTokenBundle {
    pub access_token: String,
    pub refresh_token: String,
    pub expires_in: i64,
}

#[derive(Debug, Clone, Default)]
struct TokenState {
    access_token: String,
    refresh_token: String,
    expires_in: i64,
    obtained_at: i64,
    last_refresh_at: Option<Instant>,
}

/// Generate a 64-byte URL-safe base64 PKCE `code_verifier` matching Go `p115open`.
pub fn generate_code_verifier() -> String {
    let mut buf = [0u8; 64];
    rand::thread_rng().fill_bytes(&mut buf);
    BASE64_URL.encode(buf)
}

/// Derive 115 Open Platform PKCE `code_challenge = Base64Std(SHA256(verifier))`
/// matching Go `p115open.deriveCodeChallenge`.
pub fn derive_code_challenge(verifier: &str) -> String {
    let digest = Sha256::digest(verifier.as_bytes());
    BASE64_STD.encode(digest)
}

/// Check whether a 115 Open API numeric error code indicates an expired access token.
pub fn is_open_token_expired_code(code: i64) -> bool {
    code == 401
        || code == 99
        || (40100..40200).contains(&code)
        || (40100000..40200000).contains(&code)
}

/// 115 Open Platform client supporting PKCE QR device login, automatic OAuth2 token refresh,
/// cloud M3U8 transcode streams (zero-FFmpeg Web playback!), and full OpenAPI file operations.
#[derive(Clone)]
pub struct Open115Client {
    http: reqwest::Client,
    client_id: String,
    api_base: String,
    auth_base: String,
    qrcode_base: String,
    tokens: Arc<RwLock<TokenState>>,
    refresh_lock: Arc<tokio::sync::Mutex<()>>,
}

impl Open115Client {
    pub fn new(access_token: impl Into<String>, refresh_token: impl Into<String>) -> Result<Self> {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(30))
            .build()
            .map_err(|e| HexError::Network(e.to_string()))?;
        Ok(Self {
            http,
            client_id: DEFAULT_OPEN_CLIENT_ID.to_owned(),
            api_base: OPEN_API_BASE.to_owned(),
            auth_base: OPEN_PASSPORT_BASE.to_owned(),
            qrcode_base: OPEN_QRCODE_BASE.to_owned(),
            tokens: Arc::new(RwLock::new(TokenState {
                access_token: access_token.into(),
                refresh_token: refresh_token.into(),
                expires_in: 0,
                obtained_at: 0,
                last_refresh_at: None,
            })),
            refresh_lock: Arc::new(tokio::sync::Mutex::new(())),
        })
    }

    pub fn with_client_id(mut self, client_id: impl Into<String>) -> Self {
        let id = client_id.into();
        if !id.trim().is_empty() {
            self.client_id = id.trim().to_owned();
        }
        self
    }

    pub fn with_base_urls(
        mut self,
        api_base: impl Into<String>,
        auth_base: impl Into<String>,
        qrcode_base: impl Into<String>,
    ) -> Self {
        self.api_base = api_base.into().trim_end_matches('/').to_owned();
        self.auth_base = auth_base.into().trim_end_matches('/').to_owned();
        self.qrcode_base = qrcode_base.into().trim_end_matches('/').to_owned();
        self
    }

    pub fn current_tokens(&self) -> OpenTokenBundle {
        let t = self.tokens.read();
        OpenTokenBundle {
            access_token: t.access_token.clone(),
            refresh_token: t.refresh_token.clone(),
            expires_in: t.expires_in,
        }
    }

    /// Build browser OAuth2 authorization URL.
    pub fn authorize_url(&self, redirect_uri: &str, state: &str) -> String {
        format!(
            "{}/open/authorize?client_id={}&redirect_uri={}&response_type=code&state={}",
            self.auth_base,
            urlencoding::encode(&self.client_id),
            urlencoding::encode(redirect_uri),
            urlencoding::encode(state),
        )
    }

    /// Start PKCE QR device code auth flow (`POST /open/authDeviceCode`).
    pub async fn auth_device_code(&self) -> Result<OpenDeviceCodeSession> {
        let verifier = generate_code_verifier();
        let challenge = derive_code_challenge(&verifier);
        let url = format!("{}/open/authDeviceCode", self.auth_base);
        let resp = self
            .http
            .post(&url)
            .header(USER_AGENT, DEFAULT_OPEN_UA)
            .form(&[
                ("client_id", self.client_id.as_str()),
                ("code_challenge", challenge.as_str()),
                ("code_challenge_method", "sha256"),
            ])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let status = resp.status().as_u16();
        let body = resp
            .bytes()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let json = parse_open_json(status, &body)?;
        check_open_ok(&json)?;
        let data = json.get("data").unwrap_or(&json);
        Ok(OpenDeviceCodeSession {
            uid: json_str(data.get("uid")),
            time: data.get("time").and_then(Value::as_i64).unwrap_or(0),
            qrcode: json_str(data.get("qrcode")),
            sign: json_str(data.get("sign")),
            code_verifier: verifier,
        })
    }

    /// Poll QR scan status (`GET /get/status/{uid}/{time}/{sign}`, matching Go `p115open`).
    pub async fn qrcode_status(&self, uid: &str, time: i64, sign: &str) -> Result<Value> {
        let url = format!(
            "{}/get/status/{}/{}/{}",
            self.qrcode_base,
            urlencoding::encode(uid),
            time,
            urlencoding::encode(sign),
        );
        let resp = self
            .http
            .get(&url)
            .header(USER_AGENT, DEFAULT_OPEN_UA)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let status = resp.status().as_u16();
        let body = resp
            .bytes()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        parse_open_json(status, &body)
    }

    /// Exchange confirmed device code + PKCE `code_verifier` for OAuth2 tokens (`POST /open/deviceCodeToToken`).
    pub async fn device_code_to_token(
        &self,
        uid: &str,
        code_verifier: &str,
    ) -> Result<OpenTokenBundle> {
        let url = format!("{}/open/deviceCodeToToken", self.auth_base);
        let resp = self
            .http
            .post(&url)
            .header(USER_AGENT, DEFAULT_OPEN_UA)
            .form(&[("uid", uid), ("code_verifier", code_verifier)])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let status = resp.status().as_u16();
        let body = resp
            .bytes()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let json = parse_open_json(status, &body)?;
        check_open_ok(&json)?;
        let data = json.get("data").unwrap_or(&json);
        let bundle = OpenTokenBundle {
            access_token: json_str(data.get("access_token")),
            refresh_token: json_str(data.get("refresh_token")),
            expires_in: data.get("expires_in").and_then(Value::as_i64).unwrap_or(0),
        };
        if bundle.access_token.is_empty() {
            return Err(HexError::Auth("115 open deviceCodeToToken returned empty access_token".into()));
        }
        let mut guard = self.tokens.write();
        guard.access_token = bundle.access_token.clone();
        if !bundle.refresh_token.is_empty() {
            guard.refresh_token = bundle.refresh_token.clone();
        }
        guard.expires_in = bundle.expires_in;
        guard.obtained_at = chrono::Utc::now().timestamp();
        Ok(bundle)
    }

    /// Refresh OAuth2 access token (`POST /open/refreshToken`), serialized with a 30s cooldown gate.
    pub async fn refresh_access_token(&self) -> Result<(String, String)> {
        let _guard = self.refresh_lock.lock().await;
        let (rt, last_ref) = {
            let t = self.tokens.read();
            (t.refresh_token.clone(), t.last_refresh_at)
        };
        if let Some(last) = last_ref
            && last.elapsed() < Duration::from_secs(30) {
                let t = self.tokens.read();
                return Ok((t.access_token.clone(), t.refresh_token.clone()));
            }
        if rt.trim().is_empty() {
            return Err(HexError::Auth("115 open refresh_token is empty".into()));
        }
        let url = format!("{}/open/refreshToken", self.auth_base);
        let resp = self
            .http
            .post(&url)
            .header(USER_AGENT, DEFAULT_OPEN_UA)
            .form(&[
                ("refresh_token", rt.as_str()),
                ("client_id", self.client_id.as_str()),
            ])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let status = resp.status().as_u16();
        let body = resp
            .bytes()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let json = parse_open_json(status, &body)?;
        let data = json.get("data").unwrap_or(&json);
        let access = json_str(data.get("access_token"));
        let refresh = {
            let next = json_str(data.get("refresh_token"));
            if next.is_empty() { rt } else { next }
        };
        let expires_in = data.get("expires_in").and_then(Value::as_i64).unwrap_or(0);
        if access.is_empty() {
            return Err(HexError::Auth(format!(
                "115 open token refresh failed: {json}"
            )));
        }
        let mut t = self.tokens.write();
        t.access_token = access.clone();
        t.refresh_token = refresh.clone();
        t.expires_in = expires_in;
        t.obtained_at = chrono::Utc::now().timestamp();
        t.last_refresh_at = Some(Instant::now());
        Ok((access, refresh))
    }

    fn bearer_headers(&self, user_agent: Option<&str>) -> Result<HeaderMap> {
        let token = self.tokens.read().access_token.clone();
        let mut h = HeaderMap::new();
        let val = HeaderValue::from_str(&format!("Bearer {token}"))
            .map_err(|e| HexError::Auth(format!("invalid open access_token: {e}")))?;
        h.insert(AUTHORIZATION, val);
        let ua = user_agent
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(DEFAULT_OPEN_UA);
        if let Ok(ua_val) = HeaderValue::from_str(ua) {
            h.insert(USER_AGENT, ua_val);
        }
        Ok(h)
    }

    async fn maybe_proactive_refresh(&self) {
        let should = {
            let t = self.tokens.read();
            if t.access_token.trim().is_empty() && !t.refresh_token.trim().is_empty() {
                true
            } else if t.obtained_at > 0 && t.expires_in > 0 {
                let elapsed = chrono::Utc::now().timestamp() - t.obtained_at;
                t.expires_in - elapsed < 300
            } else {
                false
            }
        };
        if should {
            let _ = self.refresh_access_token().await;
        }
    }

    async fn authed_get_json(&self, path: &str, query: &[(&str, &str)]) -> Result<Value> {
        self.maybe_proactive_refresh().await;
        let url = format!("{}{path}", self.api_base);
        for attempt in 0..2 {
            let resp = self
                .http
                .get(&url)
                .headers(self.bearer_headers(None)?)
                .query(query)
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            let status = resp.status().as_u16();
            let body = resp
                .bytes()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            let json = parse_open_json(status, &body)?;
            let code = json.get("code").and_then(Value::as_i64).unwrap_or(0);
            if attempt == 0 && is_open_token_expired_code(code) {
                self.refresh_access_token().await?;
                continue;
            }
            return Ok(json);
        }
        Err(HexError::Auth("115 open token expired after retry".into()))
    }

    async fn authed_post_multipart_json(
        &self,
        path: &str,
        fields: &[(&str, &str)],
        user_agent: Option<&str>,
    ) -> Result<Value> {
        self.maybe_proactive_refresh().await;
        let url = format!("{}{path}", self.api_base);
        let (body_bytes, content_type) = build_multipart_form_bytes(fields);
        for attempt in 0..2 {
            let mut headers = self.bearer_headers(user_agent)?;
            headers.insert(
                CONTENT_TYPE,
                HeaderValue::from_str(&content_type)
                    .map_err(|e| HexError::InvalidInput(e.to_string()))?,
            );
            let resp = self
                .http
                .post(&url)
                .headers(headers)
                .body(body_bytes.clone())
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            let status = resp.status().as_u16();
            let resp_body = resp
                .bytes()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            let json = parse_open_json(status, &resp_body)?;
            let code = json.get("code").and_then(Value::as_i64).unwrap_or(0);
            if attempt == 0 && is_open_token_expired_code(code) {
                self.refresh_access_token().await?;
                continue;
            }
            return Ok(json);
        }
        Err(HexError::Auth("115 open token expired after retry".into()))
    }

    pub async fn user_info(&self) -> Result<OpenUserInfo> {
        let json = self.authed_get_json("/open/user/info", &[]).await?;
        check_open_ok(&json)?;
        let data = json.get("data").unwrap_or(&json);
        let total = data
            .pointer("/rt_space_info/all_total/size")
            .and_then(Value::as_u64)
            .unwrap_or(0);
        let used = data
            .pointer("/rt_space_info/all_use/size")
            .and_then(Value::as_u64)
            .unwrap_or(0);
        let free = data
            .pointer("/rt_space_info/all_remain/size")
            .and_then(Value::as_u64)
            .unwrap_or_else(|| total.saturating_sub(used));
        Ok(OpenUserInfo {
            user_id: json_str(data.get("user_id")),
            user_name: json_str(data.get("user_name")),
            space: SpaceInfo {
                total_bytes: total,
                used_bytes: used,
                free_bytes: free,
            },
        })
    }

    /// List directory entries via `GET /open/ufile/files`.
    pub async fn list_files(
        &self,
        cid: &str,
        offset: usize,
        limit: usize,
    ) -> Result<Vec<VfsFile>> {
        let offset_s = offset.to_string();
        let limit_s = limit.clamp(1, 1150).to_string();
        let json = self
            .authed_get_json(
                "/open/ufile/files",
                &[
                    ("cid", cid),
                    ("offset", &offset_s),
                    ("limit", &limit_s),
                    ("show_dir", "1"),
                ],
            )
            .await?;
        check_open_ok(&json)?;
        let arr = json
            .get("data")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        Ok(arr.into_iter().map(parse_open_vfs_file).collect())
    }

    /// Search files via `GET /open/ufile/search`.
    pub async fn search_files(&self, keyword: &str, cid: &str, limit: usize) -> Result<Vec<VfsFile>> {
        let limit_s = limit.clamp(1, 100).to_string();
        let json = self
            .authed_get_json(
                "/open/ufile/search",
                &[
                    ("search_value", keyword),
                    ("cid", cid),
                    ("limit", &limit_s),
                    ("offset", "0"),
                ],
            )
            .await?;
        check_open_ok(&json)?;
        let arr = json
            .pointer("/data/data")
            .or_else(|| json.get("data"))
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        Ok(arr.into_iter().map(parse_open_vfs_file).collect())
    }

    /// Resolve a UA-bound direct CDN download URL via `POST /open/ufile/downurl`.
    pub async fn download_url(&self, pick_code: &str, user_agent: &str) -> Result<DownloadInfo> {
        let json = self
            .authed_post_multipart_json(
                "/open/ufile/downurl",
                &[("pick_code", pick_code)],
                Some(user_agent),
            )
            .await?;
        check_open_ok(&json)?;
        let data = json.get("data").unwrap_or(&json);
        let entry = if let Some(obj) = data.as_object() {
            obj.values().next().unwrap_or(data)
        } else {
            data
        };
        let url = entry
            .pointer("/url/url")
            .or_else(|| entry.get("url"))
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned();
        if url.is_empty() {
            return Err(HexError::NotFound(format!(
                "115 open downurl returned empty url for {pick_code}"
            )));
        }
        let trimmed_ua = user_agent.trim();
        let mut headers = HashMap::new();
        if !trimmed_ua.is_empty() {
            headers.insert("User-Agent".into(), trimmed_ua.to_owned());
        }
        Ok(DownloadInfo {
            url,
            file_name: json_str(entry.get("file_name")),
            file_size: entry
                .get("file_size")
                .and_then(|v| v.as_i64().or_else(|| v.as_str()?.parse().ok()))
                .unwrap_or(0),
            pick_code: pick_code.to_owned(),
            headers,
        })
    }

    pub async fn mkdir(&self, parent_id: &str, name: &str) -> Result<VfsFile> {
        let json = self
            .authed_post_multipart_json(
                "/open/folder/add",
                &[("pid", parent_id), ("file_name", name)],
                None,
            )
            .await?;
        check_open_ok(&json)?;
        let data = json.get("data").unwrap_or(&json);
        Ok(VfsFile {
            id: json_str(data.get("file_id").or_else(|| data.get("cid"))),
            parent_id: parent_id.to_owned(),
            name: {
                let n = json_str(data.get("file_name"));
                if n.is_empty() { name.to_owned() } else { n }
            },
            is_dir: true,
            ..Default::default()
        })
    }

    pub async fn copy_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let joined = file_ids.join(",");
        let json = self
            .authed_post_multipart_json(
                "/open/ufile/copy",
                &[("pid", dst_dir_id), ("file_id", &joined), ("nodupli", "1")],
                None,
            )
            .await?;
        check_open_ok(&json)
    }

    pub async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let joined = file_ids.join(",");
        let json = self
            .authed_post_multipart_json(
                "/open/ufile/move",
                &[("to_cid", dst_dir_id), ("file_ids", &joined)],
                None,
            )
            .await?;
        check_open_ok(&json)
    }

    pub async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        let joined = file_ids.join(",");
        let json = self
            .authed_post_multipart_json("/open/ufile/delete", &[("file_ids", &joined)], None)
            .await?;
        check_open_ok(&json)
    }

    pub async fn rename_file(&self, file_id: &str, new_name: &str) -> Result<()> {
        let json = self
            .authed_post_multipart_json(
                "/open/ufile/update",
                &[("file_id", file_id), ("file_name", new_name)],
                None,
            )
            .await?;
        check_open_ok(&json)
    }

    /// Query 115 cloud M3U8 HLS playback streams and video metadata (duration/width/height).
    pub async fn video_play(&self, pick_code: &str) -> Result<OpenVideoPlayInfo> {
        let json = self
            .authed_get_json("/open/video/play", &[("pick_code", pick_code)])
            .await?;
        check_open_ok(&json)?;
        let data = json.get("data").unwrap_or(&json);
        let mut streams = Vec::new();
        if let Some(arr) = data.get("video_url").and_then(Value::as_array) {
            for item in arr {
                let url = item
                    .get("url")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned();
                if url.is_empty() {
                    continue;
                }
                streams.push(OpenVideoStream {
                    title: item
                        .get("title")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_owned(),
                    definition: item.get("definition").and_then(Value::as_i64).unwrap_or(0) as i32,
                    width: item.get("width").and_then(Value::as_i64).unwrap_or(0) as i32,
                    height: item.get("height").and_then(Value::as_i64).unwrap_or(0) as i32,
                    url,
                });
            }
        }
        Ok(OpenVideoPlayInfo {
            file_id: json_str(data.get("file_id")),
            file_name: json_str(data.get("file_name")),
            duration_secs: data
                .get("play_long")
                .and_then(|v| v.as_f64().or_else(|| v.as_str()?.parse().ok()))
                .unwrap_or(0.0),
            width: data.get("width").and_then(Value::as_i64).unwrap_or(0) as i32,
            height: data.get("height").and_then(Value::as_i64).unwrap_or(0) as i32,
            streams,
        })
    }
}

fn parse_open_json(status: u16, body: &[u8]) -> Result<Value> {
    if status == 405 || status == 429 {
        return Err(HexError::RateLimited(format!(
            "115 open api returned HTTP {status}"
        )));
    }
    let preview_len = body.len().min(2048);
    let preview = String::from_utf8_lossy(&body[..preview_len]);
    let lower = preview.to_ascii_lowercase();
    if lower.contains("<html")
        || lower.contains("<!doctype")
        || lower.contains("errors.aliyun.com")
        || preview.contains("访问被阻断")
    {
        return Err(HexError::RiskBlocked(format!(
            "115 open api returned WAF/HTML block page (HTTP {status})"
        )));
    }
    if status == 401 || status == 403 {
        return Err(HexError::Auth(format!(
            "115 open api returned HTTP {status}"
        )));
    }
    if status >= 400 {
        return Err(HexError::Upstream {
            code: status as i64,
            message: format!("115 open api HTTP {status}"),
        });
    }
    serde_json::from_slice(body).map_err(|e| HexError::Serialization(e.to_string()))
}

fn check_open_ok(json: &Value) -> Result<()> {
    let state = json.get("state").and_then(Value::as_bool).unwrap_or(true);
    let code = json.get("code").and_then(Value::as_i64).unwrap_or(0);
    if state && code == 0 {
        return Ok(());
    }
    let msg = json
        .get("message")
        .or_else(|| json.get("error"))
        .and_then(Value::as_str)
        .unwrap_or("115 open api error");
    if matches!(code, 405 | 429 | 911)
        || msg.contains("请求过于频繁")
        || msg.contains("频率限制")
    {
        return Err(HexError::RateLimited(format!(
            "115 open rate limited ({code}): {msg}"
        )));
    }
    if is_open_token_expired_code(code) {
        return Err(HexError::Auth(format!(
            "115 open auth error ({code}): {msg}"
        )));
    }
    Err(HexError::Upstream {
        code,
        message: msg.to_owned(),
    })
}

fn json_str(v: Option<&Value>) -> String {
    match v {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Number(n)) => n.to_string(),
        _ => String::new(),
    }
}

fn parse_open_vfs_file(v: Value) -> VfsFile {
    let fc = json_str(v.get("fc"));
    let is_dir = fc == "0" || v.get("fid").is_none() && v.get("cid").is_some();
    VfsFile {
        id: json_str(v.get("fid").or_else(|| v.get("cid"))),
        parent_id: json_str(v.get("pid")),
        name: json_str(v.get("fn").or_else(|| v.get("n"))),
        size: v
            .get("fs")
            .and_then(|x| x.as_i64().or_else(|| x.as_str()?.parse().ok()))
            .unwrap_or(0),
        is_dir,
        pick_code: json_str(v.get("pc")),
        sha1: json_str(v.get("sha1")),
        ..Default::default()
    }
}

fn build_multipart_form_bytes(fields: &[(&str, &str)]) -> (Vec<u8>, String) {
    let boundary = "----HexgateOpen115Boundary7MA4YWxkTrZu0gW";
    let mut out = Vec::new();
    for (k, v) in fields {
        out.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
        out.extend_from_slice(
            format!("Content-Disposition: form-data; name=\"{k}\"\r\n\r\n{v}\r\n").as_bytes(),
        );
    }
    out.extend_from_slice(format!("--{boundary}--\r\n").as_bytes());
    (out, format!("multipart/form-data; boundary={boundary}"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::routing::{get, post};
    use axum::{Json, Router};
    use serde_json::json;
    use std::sync::atomic::{AtomicUsize, Ordering};

    #[test]
    fn pkce_challenge_matches_sha256_std_base64() {
        let verifier = "test_verifier_0123456789";
        let challenge = derive_code_challenge(verifier);
        let expected = BASE64_STD.encode(Sha256::digest(verifier.as_bytes()));
        assert_eq!(challenge, expected);
        assert!(generate_code_verifier().len() >= 80);
    }

    #[test]
    fn detects_all_115_open_expired_token_codes() {
        assert!(is_open_token_expired_code(401));
        assert!(is_open_token_expired_code(99));
        assert!(is_open_token_expired_code(40101));
        assert!(is_open_token_expired_code(40140125));
        assert!(!is_open_token_expired_code(0));
        assert!(!is_open_token_expired_code(500));
    }

    #[tokio::test]
    async fn auto_refreshes_expired_token_and_fetches_downurl() {
        let user_calls = Arc::new(AtomicUsize::new(0));
        let uc = user_calls.clone();

        let app = Router::new()
            .route(
                "/open/user/info",
                get(move || {
                    let uc = uc.clone();
                    async move {
                        let n = uc.fetch_add(1, Ordering::SeqCst);
                        if n == 0 {
                            Json(json!({ "state": false, "code": 40140125, "message": "token expired" }))
                        } else {
                            Json(json!({
                                "state": true,
                                "code": 0,
                                "data": {
                                    "user_id": 12345,
                                    "user_name": "HexUser",
                                    "rt_space_info": {
                                        "all_total": { "size": 1000 },
                                        "all_use": { "size": 250 },
                                        "all_remain": { "size": 750 }
                                    }
                                }
                            }))
                        }
                    }
                }),
            )
            .route(
                "/open/refreshToken",
                post(|| async {
                    Json(json!({
                        "state": true,
                        "code": 0,
                        "data": {
                            "access_token": "fresh_at",
                            "refresh_token": "fresh_rt",
                            "expires_in": 7200
                        }
                    }))
                }),
            )
            .route(
                "/open/ufile/downurl",
                post(|| async {
                    Json(json!({
                        "state": true,
                        "code": 0,
                        "data": {
                            "999": {
                                "file_name": "Demo.mkv",
                                "file_size": 123456,
                                "url": { "url": "https://cdn.115.com/demo.mkv?t=9999999999" }
                            }
                        }
                    }))
                }),
            );

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });

        let base = format!("http://{addr}");
        let client = Open115Client::new("stale_at", "old_rt")
            .unwrap()
            .with_base_urls(&base, &base, &base);

        let info = client.user_info().await.unwrap();
        assert_eq!(info.user_id, "12345");
        assert_eq!(info.user_name, "HexUser");
        assert_eq!(info.space.free_bytes, 750);
        assert_eq!(client.current_tokens().access_token, "fresh_at");
        assert_eq!(user_calls.load(Ordering::SeqCst), 2);

        let dl = client.download_url("pc123", "  Infuse  ").await.unwrap();
        assert_eq!(dl.file_name, "Demo.mkv");
        assert_eq!(dl.file_size, 123456);
        assert!(dl.url.contains("cdn.115.com"));
        assert!(!dl.requires_proxy_headers());
        assert!(!dl.requires_proxy_for_client_ua("Infuse"));
        assert!(dl.requires_proxy_for_client_ua("VLC/3.0"));
    }

    #[tokio::test]
    async fn qrcode_status_uses_path_segments_and_checks_waf_and_errors() {
        use axum::extract::Path as AxumPath;
        use axum::http::StatusCode;

        let app = Router::new()
            .route(
                "/get/status/{uid}/{time}/{sign}",
                get(
                    |AxumPath((uid, time, sign)): AxumPath<(String, i64, String)>| async move {
                        Json(json!({
                            "state": 1,
                            "data": { "uid": uid, "time": time, "sign": sign, "status": 2 }
                        }))
                    },
                ),
            )
            .route(
                "/open/user/info",
                get(|| async {
                    (
                        StatusCode::METHOD_NOT_ALLOWED,
                        "<html><body>errors.aliyun.com</body></html>",
                    )
                }),
            )
            .route(
                "/open/video/play",
                get(|| async {
                    Json(json!({
                        "state": false,
                        "code": 990001,
                        "message": "transcode unavailable"
                    }))
                }),
            );

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });

        let base = format!("http://{addr}");
        let client = Open115Client::new("tok", "ref")
            .unwrap()
            .with_base_urls(&base, &base, &base);

        let qr = client.qrcode_status("u_abc", 1700000123, "sig_xyz").await.unwrap();
        assert_eq!(qr["data"]["uid"], "u_abc");
        assert_eq!(qr["data"]["time"], 1700000123);
        assert_eq!(qr["data"]["sign"], "sig_xyz");

        let err = client.user_info().await.unwrap_err();
        assert!(matches!(err, HexError::RateLimited(_)));

        let vp_err = client.video_play("pc1").await.unwrap_err();
        assert!(matches!(vp_err, HexError::Upstream { code: 990001, .. }));
    }
}
