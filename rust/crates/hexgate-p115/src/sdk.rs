use std::collections::HashMap;
use std::io::{Read, Seek};
use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use chrono::{DateTime, Utc};
use hexgate_core::config::{extract_cookie_field, parse_user_id_from_uid};
use hexgate_core::vfs::{BehaviorEvent, DownloadInfo, SpaceInfo, UploadOutcome, VfsFile};
use hexgate_core::{HexError, Result};
use md5::{Digest as _, Md5};
use parking_lot::RwLock;
use reqwest::header::{COOKIE, HeaderMap, HeaderValue, ORIGIN, REFERER, USER_AGENT};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha1::Sha1;

use crate::crypto::{digest, ec115::EcdhCipher, m115};
use crate::oss::{
    OSS_MULTIPART_THRESHOLD, OssCredentials, OssUploadParams, OssUploader,
};

pub const UA_DEFAULT: &str = "Mozilla/5.0";
pub const UA_115_DISK: &str = "Mozilla/5.0 115disk/30.5.1";
pub const UA_115_BROWSER: &str = "Mozilla/5.0 115Browser/27.0.5.7";
pub const MAX_DIR_PAGE_LIMIT: usize = 1150;
pub const DOWNFOLDERS_PER_PAGE: usize = 5000;
const MD5_SALT: &str = "Qclm8MGWUv59TnrR0XPg";
const DEFAULT_APP_VER: &str = "30.5.1";

// 115 API endpoints (strictly aligned with Hexgate docs/115-api-reference.md)
pub const API_LOGIN_CHECK: &str = "https://passportapi.115.com/app/1.0/web/1.0/check/sso";
pub const API_USER_INFO: &str = "https://my.115.com/?ct=ajax&ac=nav";
pub const API_STATUS_CHECK: &str = "https://my.115.com/?ct=guide&ac=status";
pub const API_DIR_ADD: &str = "https://webapi.115.com/files/add";
pub const API_DIR_NAME_2_CID: &str = "https://webapi.115.com/files/getid";
pub const API_FILE_DELETE: &str = "https://webapi.115.com/rb/delete";
pub const API_FILE_MOVE: &str = "https://webapi.115.com/files/move";
pub const API_FILE_COPY: &str = "https://webapi.115.com/files/copy";
pub const API_FILE_RENAME: &str = "https://webapi.115.com/files/batch_rename";
pub const API_FILE_INDEX_INFO: &str = "https://webapi.115.com/files/index_info";
pub const API_FILE_LIST: &str = "https://webapi.115.com/files";
pub const API_FILE_STAT: &str = "https://webapi.115.com/category/get";
pub const API_FILE_INFO: &str = "https://webapi.115.com/files/get_info";
pub const API_FILE_SEARCH: &str = "https://webapi.115.com/files/search";
pub const API_BEHAVIOR_DETAIL: &str = "https://webapi.115.com/behavior/detail";
pub const API_DOWNFOLDERS: &str = "https://proapi.115.com/app/chrome/downfolders";
pub const API_SHARE_SEND: &str = "https://webapi.115.com/share/send";
pub const API_SHARE_RECEIVE: &str = "https://webapi.115.com/share/receive";
pub const API_SHARE_SNAP: &str = "https://115cdn.com/webapi/share/snap";
pub const API_DOWNLOAD_GET_URL: &str = "https://proapi.115.com/app/chrome/downurl";
pub const API_DOWNLOAD_ANDROID_URL: &str = "https://proapi.115.com/android/2.0/ufile/download";
pub const API_OFFLINE_SPACE: &str = "https://115.com/?ct=offline&ac=space";
pub const API_OFFLINE_ADD_SINGLE: &str = "https://115.com/web/lixian/?ct=lixian&ac=add_task_url";
pub const API_OFFLINE_ADD_BATCH: &str = "https://115.com/web/lixian/?ct=lixian&ac=add_task_urls";
pub const API_OFFLINE_LIST: &str = "https://lixian.115.com/lixian/?ct=lixian&ac=task_lists";
pub const API_OFFLINE_DEL: &str = "https://lixian.115.com/lixian/?ct=lixian&ac=task_del";
pub const API_UPLOAD_INFO: &str = "https://proapi.115.com/app/uploadinfo";
pub const API_UPLOAD_ENDPOINT: &str = "https://uplb.115.com/3.0/getuploadinfo.php";
pub const API_UPLOAD_INIT: &str = "https://uplb.115.com/4.0/initupload.php";
pub const API_UPLOAD_OSS_TOKEN: &str = "https://uplb.115.com/3.0/gettoken.php";
pub const API_QRCODE_TOKEN: &str = "https://qrcodeapi.115.com/api/1.0/web/1.0/token";
pub const API_QRCODE_STATUS: &str = "https://qrcodeapi.115.com/get/status/";
pub const API_QRCODE_LOGIN_FMT: &str = "https://passportapi.115.com/app/1.0/{app}/1.0/login/qrcode";
pub const API_POINTS_SIGN_IN: &str = "https://proapi.115.com/android/2.0/user/points_sign";
pub const API_RECYCLE_LIST: &str = "https://webapi.115.com/rb";
pub const API_RECYCLE_CLEAN: &str = "https://webapi.115.com/rb/clean";
pub const API_RECYCLE_REVERT: &str = "https://webapi.115.com/rb/revert";

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct Credential {
    #[serde(rename = "UID")]
    pub uid: String,
    #[serde(rename = "CID")]
    pub cid: String,
    #[serde(rename = "SEID")]
    pub seid: String,
    #[serde(rename = "KID", default)]
    pub kid: String,
}

impl Credential {
    pub fn from_cookie(cookie: &str) -> Result<Self> {
        let uid = extract_cookie_field(cookie, "UID").unwrap_or_default();
        let cid = extract_cookie_field(cookie, "CID").unwrap_or_default();
        let seid = extract_cookie_field(cookie, "SEID").unwrap_or_default();
        let kid = extract_cookie_field(cookie, "KID").unwrap_or_default();
        if uid.is_empty() || cid.is_empty() || seid.is_empty() {
            return Err(HexError::Auth(
                "bad 115 cookie: missing UID, CID, or SEID".into(),
            ));
        }
        Ok(Self {
            uid,
            cid,
            seid,
            kid,
        })
    }

    pub fn to_cookie_header(&self) -> String {
        if self.kid.is_empty() {
            format!("UID={}; CID={}; SEID={}", self.uid, self.cid, self.seid)
        } else {
            format!(
                "UID={}; CID={}; SEID={}; KID={}",
                self.uid, self.cid, self.seid, self.kid
            )
        }
    }

    pub fn numeric_user_id(&self) -> Option<i64> {
        parse_user_id_from_uid(&self.uid)
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct QRCodeSession {
    pub qrcode: String,
    pub sign: String,
    pub time: i64,
    pub uid: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct QRCodeStatus {
    pub status: i32,
    #[serde(default)]
    pub msg: String,
    #[serde(default)]
    pub version: String,
}

impl QRCodeStatus {
    pub fn is_waiting(&self) -> bool {
        self.status == 0
    }
    pub fn is_scanned(&self) -> bool {
        self.status == 1
    }
    pub fn is_allowed(&self) -> bool {
        self.status == 2
    }
    pub fn is_expired(&self) -> bool {
        self.status == -1
    }
    pub fn is_canceled(&self) -> bool {
        self.status == -2
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct UserInfo {
    pub user_id: i64,
    pub user_name: String,
    pub is_vip: bool,
    pub vip_expire: i64,
    #[serde(default)]
    pub face: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DownFolderItem {
    pub fid: String,
    pub pid: String,
    pub name: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct DirStat {
    pub file_count: i64,
    pub folder_count: i64,
    pub pick_code: String,
    pub sha1: String,
    pub parents: Vec<(String, String)>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ShareSendInfo {
    pub share_code: String,
    pub receive_code: String,
    pub share_url: String,
    pub share_id: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ShareSnapItem {
    pub file_id: String,
    pub parent_id: String,
    pub name: String,
    pub size: i64,
    pub is_dir: bool,
    pub sha1: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OfflineTaskItem {
    pub info_hash: String,
    pub name: String,
    pub size: i64,
    pub url: String,
    pub status: i32,
    pub percent_done: f64,
    pub file_id: String,
    pub dir_id: String,
}

#[derive(Debug, Clone, Default)]
struct UploadSessionMeta {
    user_id: i64,
    user_key: String,
    size_limit: u64,
}

#[derive(Debug, Clone)]
pub struct UploadInitResult {
    pub status: i32,
    pub pick_code: String,
    pub sign_key: String,
    pub sign_check: String,
    pub oss_params: Option<OssUploadParams>,
}

#[derive(Clone)]
pub struct Pan115Client {
    http: reqwest::Client,
    oss_http: reqwest::Client,
    cred: Arc<RwLock<Option<Credential>>>,
    upload_meta: Arc<RwLock<UploadSessionMeta>>,
    app_ver: Arc<RwLock<String>>,
    use_internal_oss: bool,
}

impl Pan115Client {
    pub fn new(proxy: Option<&str>) -> Result<Self> {
        let mut builder = reqwest::Client::builder()
            .timeout(Duration::from_secs(30))
            .connect_timeout(Duration::from_secs(10))
            .pool_max_idle_per_host(16)
            .user_agent(UA_115_DISK);
        // Dedicated OSS uploader client: no short whole-request timeout so large objects/parts
        // never abort prematurely on home broadband connections.
        let mut oss_builder = reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(15))
            .tcp_keepalive(Duration::from_secs(30))
            .pool_max_idle_per_host(8);
        if let Some(p) = proxy.filter(|s| !s.trim().is_empty()) {
            let proxy_obj = reqwest::Proxy::all(p)
                .map_err(|e| HexError::Config(format!("invalid proxy {p}: {e}")))?;
            builder = builder.proxy(proxy_obj.clone());
            oss_builder = oss_builder.proxy(proxy_obj);
        }
        let http = builder
            .build()
            .map_err(|e| HexError::Network(format!("failed to build HTTP client: {e}")))?;
        let oss_http = oss_builder
            .build()
            .map_err(|e| HexError::Network(format!("failed to build OSS HTTP client: {e}")))?;

        Ok(Self {
            http,
            oss_http,
            cred: Arc::new(RwLock::new(None)),
            upload_meta: Arc::new(RwLock::new(UploadSessionMeta::default())),
            app_ver: Arc::new(RwLock::new(DEFAULT_APP_VER.to_owned())),
            use_internal_oss: false,
        })
    }

    pub fn from_cookie(cookie: &str, proxy: Option<&str>) -> Result<Self> {
        let client = Self::new(proxy)?;
        let cred = Credential::from_cookie(cookie)?;
        client.set_credential(cred);
        Ok(client)
    }

    pub fn set_credential(&self, cred: Credential) {
        if let Some(uid) = cred.numeric_user_id() {
            self.upload_meta.write().user_id = uid;
        }
        *self.cred.write() = Some(cred);
    }

    pub fn credential(&self) -> Option<Credential> {
        self.cred.read().clone()
    }

    pub fn http_client(&self) -> &reqwest::Client {
        &self.http
    }

    pub fn oss_http_client(&self) -> &reqwest::Client {
        &self.oss_http
    }

    pub fn use_internal_oss(&self) -> bool {
        self.use_internal_oss
    }

    pub fn with_internal_oss(mut self, enabled: bool) -> Self {
        self.use_internal_oss = enabled;
        self
    }

    pub fn oss_endpoint(&self) -> &'static str {
        if self.use_internal_oss {
            "https://oss-cn-shenzhen-internal.aliyuncs.com"
        } else {
            "https://oss-cn-shenzhen.aliyuncs.com"
        }
    }

    fn auth_headers(&self, custom_ua: Option<&str>) -> Result<HeaderMap> {
        let mut headers = HeaderMap::new();
        if let Some(cred) = self.cred.read().as_ref() {
            let val = HeaderValue::from_str(&cred.to_cookie_header())
                .map_err(|e| HexError::Auth(format!("invalid cookie header: {e}")))?;
            headers.insert(COOKIE, val);
        }
        if let Some(ua) = custom_ua.filter(|s| !s.trim().is_empty())
            && let Ok(val) = HeaderValue::from_str(ua) {
                headers.insert(USER_AGENT, val);
            }
        Ok(headers)
    }

    fn map_reqwest_err(e: reqwest::Error) -> HexError {
        if e.is_timeout() {
            HexError::Network(format!("request timeout: {e}"))
        } else {
            HexError::Network(e.to_string())
        }
    }

    fn contains_waf_or_risk_html(body_preview: &str) -> bool {
        let lower = body_preview.to_ascii_lowercase();
        lower.contains("<html")
            || lower.contains("<!doctype")
            || lower.contains("errors.aliyun.com")
            || body_preview.contains("访问被阻断")
            || body_preview.contains("访问的URL可能对网站造成安全威胁")
            || lower.contains("访问的url可能对网站造成安全威胁")
    }

    fn is_rate_limit_message(msg: &str) -> bool {
        let lower = msg.to_ascii_lowercase();
        msg.contains("请求过于频繁")
            || msg.contains("频率限制")
            || msg.contains("操作频繁")
            || msg.contains("限流")
            || lower.contains("too many requests")
            || lower.contains("rate limit")
    }

    fn is_risk_message(msg: &str) -> bool {
        let lower = msg.to_ascii_lowercase();
        msg.contains("访问被阻断")
            || msg.contains("访问的URL可能对网站造成安全威胁")
            || lower.contains("访问的url可能对网站造成安全威胁")
            || lower.contains("errors.aliyun.com")
            || lower.contains("risk blocked")
            || msg.contains("安全验证")
    }

    pub(crate) fn check_raw_http_status(status: u16, body: &[u8]) -> Result<()> {
        if status == 405 || status == 429 {
            return Err(HexError::RateLimited(format!("115 returned HTTP {status}")));
        }
        let preview_len = body.len().min(2048);
        let preview = String::from_utf8_lossy(&body[..preview_len]);
        if Self::contains_waf_or_risk_html(&preview) {
            return Err(HexError::RiskBlocked(format!(
                "115 returned WAF/HTML risk block page (HTTP {status})"
            )));
        }
        if status == 401 || status == 403 {
            return Err(HexError::Auth(format!("115 returned HTTP {status}")));
        }
        if status >= 400 {
            return Err(HexError::Upstream {
                code: status as i64,
                message: format!("115 HTTP {status}"),
            });
        }
        Ok(())
    }

    pub(crate) fn parse_checked_json(status: u16, body: &[u8]) -> Result<Value> {
        Self::check_raw_http_status(status, body)?;
        let json: Value =
            serde_json::from_slice(body).map_err(|e| HexError::Serialization(e.to_string()))?;
        Self::check_http_and_json_status(status, &json)?;
        Ok(json)
    }

    fn check_http_and_json_status(status: u16, json: &Value) -> Result<()> {
        if status == 405 || status == 429 {
            return Err(HexError::RateLimited(format!("115 returned HTTP {status}")));
        }
        if status == 401 || status == 403 {
            return Err(HexError::Auth(format!("115 returned HTTP {status}")));
        }
        if status >= 400 {
            return Err(HexError::Upstream {
                code: status as i64,
                message: format!("115 HTTP {status}"),
            });
        }
        let state = json
            .get("state")
            .map(|v| match v {
                Value::Bool(b) => *b,
                Value::Number(n) => n.as_i64().unwrap_or(0) != 0,
                Value::String(s) => s == "true" || s == "1",
                _ => true,
            })
            .unwrap_or(true);
        let errno = json_i64(json, &["errno", "errNo", "errcode", "code"]).unwrap_or(0);
        let raw_msg = json_str(json, &["error", "error_msg", "msg", "message", "statusmsg"]);
        if let Some(ref m) = raw_msg {
            if Self::is_rate_limit_message(m) {
                return Err(HexError::RateLimited(format!(
                    "115 rate limited ({errno}): {m}"
                )));
            }
            if Self::is_risk_message(m) {
                return Err(HexError::RiskBlocked(format!(
                    "115 risk blocked ({errno}): {m}"
                )));
            }
        }
        if !state || (errno != 0 && errno != 200) {
            let msg = raw_msg.unwrap_or_else(|| "115 API error".to_owned());
            if matches!(
                errno,
                99 | 990001 | 40101017 | 40101030 | 40101032 | 40101035 | 40101037 | 40101038
            ) {
                return Err(HexError::Auth(format!("115 auth error ({errno}): {msg}")));
            }
            if matches!(errno, 405 | 429 | 911) {
                return Err(HexError::RiskBlocked(format!(
                    "115 risk/rate error ({errno}): {msg}"
                )));
            }
            if !state {
                return Err(HexError::Upstream {
                    code: errno,
                    message: msg,
                });
            }
        }
        Ok(())
    }

    // ---- Auth & QR Code ----

    pub async fn cookie_check(&self) -> Result<()> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_STATUS_CHECK)
            .query(&[("_", now_millis().to_string())])
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        Self::check_raw_http_status(status, &body)?;
        let json: Value =
            serde_json::from_slice(&body).map_err(|e| HexError::Serialization(e.to_string()))?;
        let state_ok = json
            .get("state")
            .map(|v| match v {
                Value::Bool(b) => *b,
                Value::Number(n) => n.as_i64().unwrap_or(0) != 0,
                Value::String(s) => s == "true" || s == "1",
                _ => false,
            })
            .unwrap_or(false);
        if !state_ok {
            Self::check_http_and_json_status(status, &json)?;
            return Err(HexError::Auth("115 cookie invalid or expired".into()));
        }
        Ok(())
    }

    pub async fn get_user(&self) -> Result<UserInfo> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_USER_INFO)
            .query(&[("_", now_secs().to_string())])
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let data = json.get("data").unwrap_or(&json);
        let user_id = json_i64(data, &["user_id", "uid"]).unwrap_or(0);
        if user_id > 0 {
            self.upload_meta.write().user_id = user_id;
        }
        let forever = json_i64(data, &["forever"]).unwrap_or(0) > 0;
        let is_priv = json_i64(data, &["is_privilege"]).unwrap_or(0) > 0;
        let priv_obj = data.get("privilege").filter(|v| v.is_object());
        let priv_state = priv_obj
            .and_then(|p| p.get("state"))
            .map(|v| match v {
                Value::Bool(b) => *b,
                Value::Number(n) => n.as_i64().unwrap_or(0) != 0,
                Value::String(s) => s == "true" || s == "1",
                _ => false,
            })
            .unwrap_or(false);
        let priv_expire = priv_obj
            .and_then(|p| json_i64(p, &["expire"]))
            .unwrap_or(0);
        let vip_num = json_i64(data, &["vip", "is_vip"]).unwrap_or(0) > 0;
        let vip_expire = json_i64(data, &["expire"])
            .filter(|&e| e > 0)
            .unwrap_or(priv_expire);
        let is_vip = forever || vip_num || is_priv || priv_state;
        let face = json_str(data, &["face"]).unwrap_or_default();
        Ok(UserInfo {
            user_id,
            user_name: json_str(data, &["user_name", "name"]).unwrap_or_default(),
            is_vip,
            vip_expire,
            face,
        })
    }

    pub async fn space_info(&self) -> Result<SpaceInfo> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_FILE_INDEX_INFO)
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let space = json
            .get("data")
            .and_then(|d| d.get("space_info"))
            .unwrap_or(&json);
        let total = space
            .get("all_total")
            .and_then(|v| json_i64(v, &["size"]))
            .unwrap_or(0) as u64;
        let used = space
            .get("all_use")
            .and_then(|v| json_i64(v, &["size"]))
            .unwrap_or(0) as u64;
        let free = space
            .get("all_remain")
            .and_then(|v| json_i64(v, &["size"]))
            .unwrap_or_else(|| total.saturating_sub(used) as i64) as u64;
        Ok(SpaceInfo {
            total_bytes: total,
            used_bytes: used,
            free_bytes: free,
        })
    }

    pub async fn qrcode_start(&self) -> Result<QRCodeSession> {
        let resp = self
            .http
            .get(API_QRCODE_TOKEN)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let data = json.get("data").cloned().unwrap_or(Value::Null);
        serde_json::from_value(data).map_err(|e| HexError::Serialization(e.to_string()))
    }

    pub async fn qrcode_status(&self, session: &QRCodeSession) -> Result<QRCodeStatus> {
        let resp = self
            .http
            .get(API_QRCODE_STATUS)
            .query(&[
                ("uid", session.uid.as_str()),
                ("time", &session.time.to_string()),
                ("sign", session.sign.as_str()),
                ("_", &now_secs().to_string()),
            ])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let data = json.get("data").cloned().unwrap_or(Value::Null);
        serde_json::from_value(data).map_err(|e| HexError::Serialization(e.to_string()))
    }

    pub async fn qrcode_login_with_app(
        &self,
        session: &QRCodeSession,
        app: &str,
    ) -> Result<Credential> {
        let url = API_QRCODE_LOGIN_FMT.replace("{app}", app);
        let resp = self
            .http
            .post(&url)
            .form(&[("account", session.uid.as_str()), ("app", app)])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let cookie_obj = json
            .get("data")
            .and_then(|d| d.get("cookie"))
            .cloned()
            .unwrap_or(Value::Null);
        let cred: Credential =
            serde_json::from_value(cookie_obj).map_err(|e| HexError::Serialization(e.to_string()))?;
        self.set_credential(cred.clone());
        Ok(cred)
    }

    // ---- Low-Request Directory, Flat Scan & Incremental Behavior APIs ----

    /// Single-request path -> CID lookup (`GET /files/getid`, leading `/` stripped to match Go p115).
    pub async fn dir_name_to_cid(&self, path: &str) -> Result<String> {
        let clean = path.trim().trim_start_matches('/').trim_end_matches('/');
        if clean.is_empty() {
            return Ok("0".to_owned());
        }
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_DIR_NAME_2_CID)
            .query(&[("path", clean)])
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let id = json_str(&json, &["id"]).unwrap_or_default();
        if id.is_empty() || id == "0" {
            return Err(HexError::NotFound(format!("115 directory not found: {clean}")));
        }
        Ok(id)
    }

    pub async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .post(API_DIR_ADD)
            .headers(headers)
            .form(&[("pid", parent_id), ("cname", name)])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        json_str(&json, &["cid", "file_id"])
            .ok_or_else(|| HexError::Upstream {
                code: 0,
                message: "mkdir returned empty cid".into(),
            })
    }

    /// Fetch one page of files returning `(parsed_items, total_count, raw_page_len)`.
    /// Uses `asc=1&fc_mix=0` matching Go p115 for stable deterministic pagination.
    pub async fn list_page_raw(
        &self,
        dir_id: &str,
        offset: usize,
        limit: usize,
        show_dir: bool,
        file_type: Option<u8>,
    ) -> Result<(Vec<VfsFile>, usize, usize)> {
        let cid = if dir_id.is_empty() { "0" } else { dir_id };
        let eff_limit = limit.clamp(1, MAX_DIR_PAGE_LIMIT);
        let mut query = vec![
            ("aid", "1".to_owned()),
            ("cid", cid.to_owned()),
            ("o", "user_ptime".to_owned()),
            ("asc", "1".to_owned()),
            ("fc_mix", "0".to_owned()),
            ("offset", offset.to_string()),
            ("show_dir", if show_dir { "1" } else { "0" }.to_owned()),
            ("limit", eff_limit.to_string()),
            ("snap", "0".to_owned()),
            ("natsort", "0".to_owned()),
            ("record_open_time", "1".to_owned()),
            ("format", "json".to_owned()),
        ];
        if let Some(ft) = file_type.filter(|&t| t > 0) {
            query.push(("type", ft.to_string()));
        }

        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_FILE_LIST)
            .query(&query)
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let total = json_i64(&json, &["count"]).unwrap_or(0).max(0) as usize;
        // 115 silently falls back to root ("0") when the requested cid has been deleted or is invalid.
        // Reject such mismatches so callers never treat root directory entries as the requested subfolder.
        if cid != "0"
            && let Some(returned_cid) = json_str(&json, &["cid"])
            && !returned_cid.is_empty()
            && returned_cid != cid
        {
            return Err(HexError::NotFound(format!(
                "115 directory {cid} not found (upstream fell back to cid={returned_cid})"
            )));
        }
        let raw_arr = json.get("data").and_then(Value::as_array);
        let raw_len = raw_arr.map(Vec::len).unwrap_or(0);
        let items = raw_arr
            .map(|arr| arr.iter().filter_map(parse_file_item).collect())
            .unwrap_or_default();
        Ok((items, total, raw_len))
    }

    /// Fetch one page of files (`show_dir = true` for single level, `false` for flat recursive).
    /// Supports `limit=1150` and optional server-side `file_type=4` (video only).
    pub async fn list_page(
        &self,
        dir_id: &str,
        offset: usize,
        limit: usize,
        show_dir: bool,
        file_type: Option<u8>,
    ) -> Result<(Vec<VfsFile>, usize)> {
        let (items, total, _) = self
            .list_page_raw(dir_id, offset, limit, show_dir, file_type)
            .await?;
        Ok((items, total))
    }

    /// Single page of `proapi/downfolders` (5000/page, Browser UA) so callers can pace & charge every page.
    pub async fn download_dir_folders_page(
        &self,
        root_pick_code: &str,
        page: usize,
    ) -> Result<(Vec<DownFolderItem>, bool)> {
        let headers = self.auth_headers(Some(UA_115_BROWSER))?;
        let resp = self
            .http
            .get(API_DOWNFOLDERS)
            .query(&[
                ("pickcode", root_pick_code),
                ("per_page", &DOWNFOLDERS_PER_PAGE.to_string()),
                ("page", &page.max(1).to_string()),
            ])
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let data = json.get("data").unwrap_or(&json);
        let list = data
            .get("list")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let mut items = Vec::with_capacity(list.len());
        for item in &list {
            let fid = json_str(item, &["fid", "cid"]).unwrap_or_default();
            let pid = json_str(item, &["pid"]).unwrap_or_default();
            let name = json_str(item, &["fn", "n"]).unwrap_or_default();
            if !fid.is_empty() {
                items.push(DownFolderItem { fid, pid, name });
            }
        }
        let has_next = data
            .get("has_next_page")
            .map(|v| match v {
                Value::Bool(b) => *b,
                Value::Number(n) => n.as_i64().unwrap_or(0) != 0,
                _ => false,
            })
            .unwrap_or(false);
        Ok((items, has_next && !list.is_empty()))
    }

    /// High-throughput recursive folder hierarchy pull (`proapi/downfolders`, 5000/page).
    pub async fn download_dir_folders(&self, root_pick_code: &str) -> Result<Vec<DownFolderItem>> {
        let mut all = Vec::new();
        let mut page = 1usize;
        loop {
            let (items, has_next) = self.download_dir_folders_page(root_pick_code, page).await?;
            all.extend(items);
            if !has_next {
                break;
            }
            page += 1;
        }
        Ok(all)
    }

    /// Lightweight single-file/directory info lookup (`GET /files/get_info?file_id=<id>`).
    pub async fn get_file_info(&self, file_id: &str) -> Result<VfsFile> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_FILE_INFO)
            .query(&[("file_id", file_id)])
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let item = json
            .get("data")
            .and_then(|d| {
                if let Some(arr) = d.as_array() {
                    arr.first()
                } else if d.is_object() {
                    Some(d)
                } else {
                    None
                }
            })
            .unwrap_or(&json);
        let is_dir = json_str(item, &["file_category"]).as_deref() == Some("0")
            || item.get("is_dir").and_then(Value::as_bool).unwrap_or(false);
        let id = json_str(item, &["file_id", "cid", "fid"]).unwrap_or_else(|| file_id.to_owned());
        let name = json_str(item, &["file_name", "name", "n"]).unwrap_or_default();
        let pick_code = json_str(item, &["pick_code", "pickcode", "pc"]).unwrap_or_default();
        let sha1 = json_str(item, &["sha1", "sha"]).unwrap_or_default();
        let size = json_i64(item, &["size_byte", "file_size", "size", "s"]).unwrap_or(0);
        let parent_id = json_str(item, &["parent_id", "pid", "cid"]).unwrap_or_else(|| "0".into());
        Ok(VfsFile {
            id,
            parent_id,
            name,
            path: String::new(),
            size,
            is_dir,
            pick_code,
            sha1,
            ..Default::default()
        })
    }

    /// Single-request directory stats & ancestor path chain (`GET /category/get`).
    pub async fn stat(&self, dir_id: &str) -> Result<DirStat> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_FILE_STAT)
            .query(&[("aid", "1"), ("cid", dir_id)])
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let mut parents = Vec::new();
        if let Some(arr) = json.get("paths").and_then(Value::as_array) {
            for p in arr {
                let id = json_str(p, &["file_id", "cid"]).unwrap_or_default();
                let name = json_str(p, &["file_name", "name"]).unwrap_or_default();
                if !id.is_empty() {
                    parents.push((id, name));
                }
            }
        }
        Ok(DirStat {
            file_count: json_i64(&json, &["count"]).unwrap_or(0),
            folder_count: json_i64(&json, &["folder_count"]).unwrap_or(0),
            pick_code: json_str(&json, &["pick_code"]).unwrap_or_default(),
            sha1: json_str(&json, &["sha1"]).unwrap_or_default(),
            parents,
        })
    }

    /// Fetch full file metadata (name, size, sha1, pick_code, parent_id, path) for a file ID (`GET /category/get`).
    pub async fn get_file_stat(&self, file_id: &str) -> Result<VfsFile> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_FILE_STAT)
            .query(&[("aid", "1"), ("cid", file_id)])
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let name = json_str(&json, &["file_name", "name"]).unwrap_or_default();
        let mut parent_id = String::from("0");
        let mut path_parts = Vec::new();
        if let Some(arr) = json.get("paths").and_then(Value::as_array) {
            for p in arr {
                let cid = json_str(p, &["file_id", "cid"]).unwrap_or_default();
                let pname = json_str(p, &["file_name", "name"]).unwrap_or_default();
                if !cid.is_empty() && cid != "0" {
                    parent_id = cid;
                }
                if !pname.is_empty() && pname != "根目录" {
                    path_parts.push(pname);
                }
            }
        }
        if !name.is_empty() {
            path_parts.push(name.clone());
        }
        let path = if path_parts.is_empty() {
            String::new()
        } else {
            format!("/{}", path_parts.join("/"))
        };
        let is_dir = json_str(&json, &["file_category"]).as_deref() == Some("0");
        Ok(VfsFile {
            id: json_str(&json, &["file_id", "cid"]).unwrap_or_else(|| file_id.to_owned()),
            parent_id,
            name,
            path,
            size: json_i64(&json, &["size_byte", "file_size", "size"]).unwrap_or(0),
            is_dir,
            pick_code: json_str(&json, &["pick_code", "pickcode"]).unwrap_or_default(),
            sha1: json_str(&json, &["sha1"]).unwrap_or_default(),
            ..Default::default()
        })
    }

    /// Full-account incremental change stream (`GET /behavior/detail`, up to 500/page).
    pub async fn get_behavior_detail(&self, offset: usize, limit: usize) -> Result<Vec<BehaviorEvent>> {
        let eff_limit = limit.clamp(1, 500);
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_BEHAVIOR_DETAIL)
            .query(&[
                ("type", "".to_owned()),
                ("offset", offset.to_string()),
                ("limit", eff_limit.to_string()),
            ])
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let raw_list = json
            .get("data")
            .and_then(|d| d.get("list"))
            .and_then(Value::as_array)
            .or_else(|| json.get("list").and_then(Value::as_array))
            .cloned()
            .unwrap_or_default();

        let mut events = Vec::with_capacity(raw_list.len());
        for item in raw_list {
            let raw_name = json_str(&item, &["file_name"]).unwrap_or_default();
            events.push(BehaviorEvent {
                id: json_i64(&item, &["id"]).unwrap_or(0),
                event_type: json_i64(&item, &["type"]).unwrap_or(0) as i32,
                file_id: json_str(&item, &["file_id"]).unwrap_or_default(),
                parent_id: json_str(&item, &["parent_id"]).unwrap_or_default(),
                file_name: unescape_html_entities(&raw_name),
                pick_code: json_str(&item, &["pick_code"]).unwrap_or_default(),
                sha1: json_str(&item, &["sha1"]).unwrap_or_default(),
                update_time: json_i64(&item, &["update_time"]).unwrap_or(0),
            });
        }
        Ok(events)
    }

    /// Server-side cross-directory search (`GET /files/search`, default limit 1150).
    pub async fn search(
        &self,
        cid: &str,
        keyword: &str,
        file_type: Option<u8>,
        suffix: Option<&str>,
        offset: usize,
        limit: usize,
    ) -> Result<Vec<VfsFile>> {
        let eff_limit = limit.clamp(1, MAX_DIR_PAGE_LIMIT);
        let mut query = vec![
            ("aid", "7".to_owned()),
            ("cid", if cid.is_empty() { "0" } else { cid }.to_owned()),
            ("format", "json".to_owned()),
            ("offset", offset.to_string()),
            ("limit", eff_limit.to_string()),
            ("search_value", keyword.to_owned()),
            ("type", file_type.unwrap_or(0).to_string()),
            ("count_folders", "1".to_owned()),
            ("o", "file_name".to_owned()),
            ("asc", "1".to_owned()),
        ];
        if let Some(sfx) = suffix.filter(|s| !s.is_empty()) {
            query.push(("suffix", sfx.to_owned()));
        }
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_FILE_SEARCH)
            .query(&query)
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        Ok(json
            .get("data")
            .and_then(Value::as_array)
            .map(|arr| arr.iter().filter_map(parse_file_item).collect())
            .unwrap_or_default())
    }

    // ---- Batch Write Operations ----

    pub async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        if file_ids.is_empty() {
            return Ok(());
        }
        let form: Vec<(String, String)> = file_ids
            .iter()
            .enumerate()
            .map(|(i, fid)| (format!("fid[{i}]"), fid.clone()))
            .collect();
        self.post_basic_form(API_FILE_DELETE, &form).await
    }

    pub async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        if file_ids.is_empty() {
            return Ok(());
        }
        let mut form = vec![("pid".to_owned(), dst_dir_id.to_owned())];
        for (i, fid) in file_ids.iter().enumerate() {
            form.push((format!("fid[{i}]"), fid.clone()));
        }
        self.post_basic_form(API_FILE_MOVE, &form).await
    }

    pub async fn copy_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        if file_ids.is_empty() {
            return Ok(());
        }
        let mut form = vec![("pid".to_owned(), dst_dir_id.to_owned())];
        for (i, fid) in file_ids.iter().enumerate() {
            form.push((format!("fid[{i}]"), fid.clone()));
        }
        self.post_basic_form(API_FILE_COPY, &form).await
    }

    pub async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        if renames.is_empty() {
            return Ok(());
        }
        let mut form = Vec::with_capacity(renames.len() + 2);
        let mut first = true;
        for (fid, new_name) in renames {
            if fid.is_empty() || new_name.is_empty() {
                continue;
            }
            if first {
                form.push(("fid".to_owned(), fid.clone()));
                form.push(("file_name".to_owned(), new_name.clone()));
                first = false;
            }
            form.push((format!("files_new_name[{fid}]"), new_name.clone()));
        }
        if first {
            return Ok(());
        }
        self.post_basic_form(API_FILE_RENAME, &form).await
    }

    async fn post_basic_form(&self, url: &str, form: &[(String, String)]) -> Result<()> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .post(url)
            .headers(headers)
            .form(form)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let _ = Self::parse_checked_json(status, &body)?;
        Ok(())
    }

    // ---- Share & Offline Operations ----

    pub async fn share_snap(
        &self,
        share_code: &str,
        receive_code: &str,
        cid: &str,
        offset: usize,
        limit: usize,
    ) -> Result<Vec<ShareSnapItem>> {
        let mut headers = self.auth_headers(None)?;
        let referer = format!("https://115cdn.com/s/{share_code}?password={receive_code}&");
        if let Ok(val) = HeaderValue::from_str(&referer) {
            headers.insert(REFERER, val);
        }
        let resp = self
            .http
            .get(API_SHARE_SNAP)
            .headers(headers)
            .query(&[
                ("share_code", share_code),
                ("receive_code", receive_code),
                ("cid", cid),
                ("limit", &limit.clamp(1, 1000).to_string()),
                ("offset", &offset.to_string()),
                ("asc", "0"),
                ("format", "json"),
            ])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let list = json
            .get("data")
            .and_then(|d| d.get("list"))
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        Ok(list
            .iter()
            .map(|item| {
                let fid = json_str(item, &["fid"]).unwrap_or_default();
                let cid = json_str(item, &["cid"]).unwrap_or_default();
                let is_dir = fid.is_empty();
                ShareSnapItem {
                    file_id: if is_dir { cid.clone() } else { fid },
                    parent_id: cid,
                    name: json_str(item, &["n", "fn"]).unwrap_or_default(),
                    size: json_i64(item, &["s", "fs"]).unwrap_or(0),
                    is_dir,
                    sha1: json_str(item, &["sha"]).unwrap_or_default(),
                }
            })
            .collect())
    }

    pub async fn share_receive(
        &self,
        share_code: &str,
        receive_code: &str,
        dst_dir_id: &str,
        file_ids: &[String],
    ) -> Result<()> {
        if file_ids.is_empty() {
            return Err(HexError::InvalidInput("file_ids cannot be empty".into()));
        }
        let mut headers = self.auth_headers(None)?;
        let referer = format!("https://115cdn.com/s/{share_code}?password={receive_code}&");
        if let Ok(val) = HeaderValue::from_str(&referer) {
            headers.insert(REFERER, val);
        }
        let resp = self
            .http
            .post(API_SHARE_RECEIVE)
            .headers(headers)
            .form(&[
                ("share_code", share_code),
                ("receive_code", receive_code),
                ("cid", if dst_dir_id.is_empty() { "0" } else { dst_dir_id }),
                ("file_id", &file_ids.join(",")),
                ("is_check", "0"),
            ])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let _ = Self::parse_checked_json(status, &body)?;
        Ok(())
    }

    pub async fn list_offline_tasks(&self, page: u64) -> Result<Vec<OfflineTaskItem>> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .post(API_OFFLINE_LIST)
            .headers(headers)
            .query(&[("page", page.to_string())])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let tasks = json
            .get("tasks")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        Ok(tasks
            .iter()
            .map(|t| OfflineTaskItem {
                info_hash: json_str(t, &["info_hash"]).unwrap_or_default(),
                name: json_str(t, &["name"]).unwrap_or_default(),
                size: json_i64(t, &["size"]).unwrap_or(0),
                url: json_str(t, &["url"]).unwrap_or_default(),
                status: json_i64(t, &["status"]).unwrap_or(0) as i32,
                percent_done: t.get("percentDone").and_then(Value::as_f64).unwrap_or(0.0),
                file_id: json_str(t, &["file_id"]).unwrap_or_default(),
                dir_id: json_str(t, &["wp_path_id"]).unwrap_or_default(),
            })
            .collect())
    }

    /// Fetch offline `(sign, time)` token from `GET /?ct=offline&ac=space`.
    pub async fn fetch_offline_space(&self) -> Result<(String, String)> {
        let mut space_headers = self.auth_headers(None)?;
        space_headers.insert(REFERER, HeaderValue::from_static("https://115.com/"));
        let space_resp = self
            .http
            .get(API_OFFLINE_SPACE)
            .headers(space_headers)
            .query(&[("_", now_millis().to_string())])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let space_status = space_resp.status().as_u16();
        let space_body = space_resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let space_json = Self::parse_checked_json(space_status, &space_body)?;

        let sign = json_str(&space_json, &["sign"]).unwrap_or_default();
        let time_val = json_str(&space_json, &["time"]).unwrap_or_default();
        if sign.is_empty() || time_val.is_empty() {
            return Err(HexError::Upstream {
                code: 0,
                message: "115 offline space response missing sign/time".into(),
            });
        }
        Ok((sign, time_val))
    }

    /// Submit single or batched offline URIs using an already-fetched `(user_id, sign, time)`.
    pub async fn submit_offline_uris_with_sign(
        &self,
        user_id: i64,
        sign: &str,
        time_val: &str,
        uris: &[String],
        save_dir_id: &str,
    ) -> Result<Vec<String>> {
        if uris.is_empty() {
            return Ok(Vec::new());
        }
        let wp_path_id = if save_dir_id.trim().is_empty() {
            "0"
        } else {
            save_dir_id.trim()
        };
        let mut form = vec![
            ("wp_path_id".to_owned(), wp_path_id.to_owned()),
            ("uid".to_owned(), user_id.to_string()),
            ("sign".to_owned(), sign.to_owned()),
            ("time".to_owned(), time_val.to_owned()),
            ("savepath".to_owned(), String::new()),
        ];
        let endpoint = if uris.len() == 1 {
            form.push(("url".to_owned(), uris[0].clone()));
            API_OFFLINE_ADD_SINGLE
        } else {
            for (i, u) in uris.iter().enumerate() {
                form.push((format!("url[{i}]"), u.clone()));
            }
            API_OFFLINE_ADD_BATCH
        };

        let mut headers = self.auth_headers(None)?;
        headers.insert(REFERER, HeaderValue::from_static("https://115.com/"));
        let resp = self
            .http
            .post(endpoint)
            .headers(headers)
            .form(&form)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let mut hashes = Vec::new();
        if let Some(h) = json_str(&json, &["info_hash"]) {
            hashes.push(h);
        }
        if let Some(arr) = json.get("result").and_then(Value::as_array) {
            let mut failed_msgs = Vec::new();
            for item in arr {
                let item_ok = item
                    .get("state")
                    .map(|v| match v {
                        Value::Bool(b) => *b,
                        Value::Number(n) => n.as_i64().unwrap_or(0) != 0,
                        _ => true,
                    })
                    .unwrap_or(true);
                if let Some(h) = json_str(item, &["info_hash"]) {
                    hashes.push(h);
                } else if !item_ok {
                    let msg = json_str(item, &["error_msg", "msg", "error"])
                        .unwrap_or_else(|| "offline item rejected".into());
                    failed_msgs.push(msg);
                }
            }
            if hashes.is_empty() && !failed_msgs.is_empty() {
                return Err(HexError::Upstream {
                    code: 0,
                    message: failed_msgs.join("; "),
                });
            }
        }
        Ok(hashes)
    }

    pub async fn add_offline_uris(&self, uris: &[String], save_dir_id: &str) -> Result<Vec<String>> {
        if uris.is_empty() {
            return Ok(Vec::new());
        }
        let user_id = self.ensure_user_id().await?;
        let (sign, time_val) = self.fetch_offline_space().await?;
        self.submit_offline_uris_with_sign(user_id, &sign, &time_val, uris, save_dir_id)
            .await
    }

    // ---- 302 Direct Download URL Resolution (m115 encrypted) ----

    /// Resolve direct CDN download URL via Chrome API (`proapi.115.com/app/chrome/downurl`)
    /// bound to the exact client `user_agent`.
    pub async fn download_with_ua(&self, pick_code: &str, user_agent: &str) -> Result<DownloadInfo> {
        let key = m115::generate_key();
        let payload = serde_json::to_vec(&serde_json::json!({ "pickcode": pick_code }))
            .map_err(|e| HexError::Serialization(e.to_string()))?;
        let encoded = m115::encode(&payload, key);

        let ua = if user_agent.trim().is_empty() {
            UA_DEFAULT
        } else {
            user_agent.trim()
        };
        let headers = self.auth_headers(Some(ua))?;
        let resp = self
            .http
            .post(API_DOWNLOAD_GET_URL)
            .query(&[("t", now_secs().to_string())])
            .headers(headers)
            .form(&[("data", encoded)])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let response_cookie = extract_set_cookie_header(resp.headers());
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let encoded_data = json
            .get("data")
            .and_then(Value::as_str)
            .ok_or_else(|| HexError::Upstream {
                code: 0,
                message: "115 download response missing encrypted data".into(),
            })?;
        let decoded = m115::decode(encoded_data, key)?;
        let map: HashMap<String, Value> =
            serde_json::from_slice(&decoded).map_err(|e| HexError::Serialization(e.to_string()))?;

        for (_fid, info) in map {
            let file_size = json_i64(&info, &["file_size"]).unwrap_or(0);
            if file_size < 0 {
                return Err(HexError::NotFound("115 download target is empty".into()));
            }
            let url = info
                .get("url")
                .and_then(|u| u.get("url").and_then(Value::as_str).or_else(|| u.as_str()))
                .unwrap_or_default()
                .to_owned();
            if url.is_empty() {
                continue;
            }
            let file_name = json_str(&info, &["file_name"]).unwrap_or_default();
            let mut out_headers = HashMap::new();
            out_headers.insert("User-Agent".to_owned(), ua.to_owned());
            if let Some(ref c) = response_cookie {
                out_headers.insert("Cookie".to_owned(), c.clone());
            }
            return Ok(DownloadInfo {
                url,
                file_name,
                file_size,
                pick_code: pick_code.to_owned(),
                headers: out_headers,
            });
        }
        Err(HexError::NotFound(format!(
            "115 download URL not returned for pick_code {pick_code}"
        )))
    }

    /// Fallback download URL resolver via Android API (`proapi.115.com/android/2.0/ufile/download`).
    pub async fn download_with_ua_android(
        &self,
        pick_code: &str,
        user_agent: &str,
    ) -> Result<DownloadInfo> {
        let key = m115::generate_key();
        let payload = serde_json::to_vec(&serde_json::json!({ "pick_code": pick_code }))
            .map_err(|e| HexError::Serialization(e.to_string()))?;
        let encoded = m115::encode(&payload, key);

        let ua = if user_agent.trim().is_empty() {
            UA_DEFAULT
        } else {
            user_agent.trim()
        };
        let headers = self.auth_headers(Some(ua))?;
        let resp = self
            .http
            .post(API_DOWNLOAD_ANDROID_URL)
            .query(&[("t", now_secs().to_string())])
            .headers(headers)
            .form(&[("data", encoded)])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let response_cookie = extract_set_cookie_header(resp.headers());
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let encoded_data = json
            .get("data")
            .and_then(Value::as_str)
            .ok_or_else(|| HexError::Upstream {
                code: 0,
                message: "115 android download missing encrypted data".into(),
            })?;
        let decoded = m115::decode(encoded_data, key)?;
        let info: Value =
            serde_json::from_slice(&decoded).map_err(|e| HexError::Serialization(e.to_string()))?;
        let url = json_str(&info, &["url"]).unwrap_or_default();
        if url.is_empty() {
            return Err(HexError::NotFound("android download URL empty".into()));
        }
        let file_name = json_str(&info, &["file_name", "fn"]).unwrap_or_default();
        let mut out_headers = HashMap::new();
        out_headers.insert("User-Agent".to_owned(), ua.to_owned());
        if let Some(c) = response_cookie {
            out_headers.insert("Cookie".to_owned(), c);
        }
        Ok(DownloadInfo {
            url,
            file_name,
            file_size: 0,
            pick_code: pick_code.to_owned(),
            headers: out_headers,
        })
    }

    /// Compute 115 Android daily points sign-in token: `SHA1("<uid>-Points_Sign@#115-<ts>")`.
    pub fn build_points_sign_token(user_id: i64, ts: i64) -> String {
        let raw = format!("{user_id}-Points_Sign@#115-{ts}");
        hex::encode(Sha1::digest(raw.as_bytes()))
    }

    /// Perform real 115 daily points check-in (`POST proapi.115.com/android/2.0/user/points_sign`).
    pub async fn points_sign_in(&self) -> Result<Value> {
        let user_id = self.ensure_user_id().await?;
        if user_id <= 0 {
            return Err(HexError::Auth("115 points sign-in requires valid numeric UID".into()));
        }
        let ts = now_secs();
        let token = Self::build_points_sign_token(user_id, ts);
        let ts_str = ts.to_string();
        let mut headers = self.auth_headers(Some(UA_115_DISK))?;
        headers.insert(ORIGIN, HeaderValue::from_static("https://proapi.115.com"));
        headers.insert(REFERER, HeaderValue::from_static("https://proapi.115.com/"));
        let resp = self
            .http
            .post(API_POINTS_SIGN_IN)
            .headers(headers)
            .form(&[("token", token.as_str()), ("token_time", ts_str.as_str())])
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        Self::parse_checked_json(status, &body)
    }

    // ---- Upload (Rapid SHA-1 + Range Challenge + Aliyun OSS PutObject / Multipart) ----

    pub async fn ensure_upload_meta(&self) -> Result<(i64, String, u64)> {
        {
            let meta = self.upload_meta.read();
            if meta.user_id > 0 && !meta.user_key.is_empty() {
                return Ok((meta.user_id, meta.user_key.clone(), meta.size_limit));
            }
        }
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .post(API_UPLOAD_INFO)
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;

        let user_id = json_i64(&json, &["user_id"]).unwrap_or(0);
        let user_key = json_str(&json, &["userkey"]).unwrap_or_default();
        let size_limit = json_i64(&json, &["size_limit"]).unwrap_or(115 * 1024 * 1024 * 1024) as u64;
        if user_id <= 0 || user_key.is_empty() {
            return Err(HexError::Auth("failed to fetch 115 upload userkey".into()));
        }
        {
            let mut meta = self.upload_meta.write();
            meta.user_id = user_id;
            meta.user_key = user_key.clone();
            meta.size_limit = size_limit;
        }
        Ok((user_id, user_key, size_limit))
    }

    pub async fn ensure_user_id(&self) -> Result<i64> {
        let existing = self.upload_meta.read().user_id;
        if existing > 0 {
            return Ok(existing);
        }
        if let Some(uid) = self.cred.read().as_ref().and_then(Credential::numeric_user_id) {
            self.upload_meta.write().user_id = uid;
            return Ok(uid);
        }
        let info = self.get_user().await?;
        Ok(info.user_id)
    }

    pub async fn get_oss_token(&self) -> Result<OssCredentials> {
        let headers = self.auth_headers(None)?;
        let resp = self
            .http
            .get(API_UPLOAD_OSS_TOKEN)
            .headers(headers)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let body = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        let json = Self::parse_checked_json(status, &body)?;
        let access_key_id = json_str(&json, &["AccessKeyId", "AccessKeyID"]).unwrap_or_default();
        let access_key_secret = json_str(&json, &["AccessKeySecret"]).unwrap_or_default();
        let security_token = json_str(&json, &["SecurityToken"]).unwrap_or_default();
        if access_key_id.is_empty() || access_key_secret.is_empty() {
            return Err(HexError::Upstream {
                code: 0,
                message: "115 OSS token missing credentials".into(),
            });
        }
        Ok(OssCredentials {
            access_key_id,
            access_key_secret,
            security_token,
        })
    }

    /// Exact match of Go `Pan115Client.GenerateSignature`.
    pub fn generate_upload_signature(user_id: i64, user_key: &str, file_id: &str, target: &str) -> String {
        let inner = Sha1::digest(format!("{user_id}{file_id}{target}0").as_bytes());
        let inner_hex = hex::encode(inner);
        let outer = Sha1::digest(format!("{user_key}{inner_hex}000000").as_bytes());
        hex::encode_upper(outer)
    }

    /// Exact match of Go `Pan115Client.GenerateToken`.
    pub fn generate_upload_token(
        user_id: i64,
        file_id: &str,
        timestamp: &str,
        file_size: &str,
        sign_key: &str,
        sign_val: &str,
        app_ver: &str,
    ) -> String {
        let uid_str = user_id.to_string();
        let uid_md5 = hex::encode(Md5::digest(uid_str.as_bytes()));
        let raw = format!(
            "{MD5_SALT}{file_id}{file_size}{sign_key}{sign_val}{uid_str}{timestamp}{uid_md5}{app_ver}"
        );
        hex::encode(Md5::digest(raw.as_bytes()))
    }

    /// Execute a single-shot 115 v4.0 ECDH-encrypted `initupload.php` call with explicit
    /// `(sign_key, sign_val)` (used by cross-account InstantTransfer `status=7` handshake).
    pub async fn rapid_upload_init_single(
        &self,
        file_size: u64,
        file_name: &str,
        dir_id: &str,
        sha1_hex: &str,
        sign_key: &str,
        sign_val: &str,
    ) -> Result<UploadInitResult> {
        let (user_id, user_key, size_limit) = self.ensure_upload_meta().await?;
        if size_limit > 0 && file_size > size_limit {
            return Err(HexError::InvalidInput(format!(
                "file size {file_size} exceeds 115 upload limit {size_limit}"
            )));
        }

        let cipher = EcdhCipher::new()?;
        let target = format!("U_1_{dir_id}");
        let file_size_str = file_size.to_string();
        let app_ver = self.app_ver.read().clone();
        let sig = Self::generate_upload_signature(user_id, &user_key, sha1_hex, &target);

        let t = now_millis();
        let t_str = t.to_string();
        let k_ec = cipher.encode_token(t);
        let token = Self::generate_upload_token(
            user_id,
            sha1_hex,
            &t_str,
            &file_size_str,
            sign_key,
            sign_val,
            &app_ver,
        );

        let mut pairs = vec![
            ("appid", "0".to_owned()),
            ("appversion", app_ver),
            ("userid", user_id.to_string()),
            ("filename", file_name.to_owned()),
            ("filesize", file_size_str),
            ("fileid", sha1_hex.to_owned()),
            ("target", target),
            ("sig", sig),
            ("topupload", "true".to_owned()),
            ("t", t_str),
            ("token", token),
        ];
        if !sign_key.is_empty() && !sign_val.is_empty() {
            pairs.push(("sign_key", sign_key.to_owned()));
            pairs.push(("sign_val", sign_val.to_owned()));
        }
        let form_encoded = url::form_urlencoded::Serializer::new(String::new())
            .extend_pairs(pairs)
            .finish();
        let encrypted_body = cipher.encrypt(form_encoded.as_bytes())?;

        let mut headers = self.auth_headers(None)?;
        headers.insert(
            reqwest::header::CONTENT_TYPE,
            HeaderValue::from_static("application/x-www-form-urlencoded"),
        );

        let resp = self
            .http
            .post(API_UPLOAD_INIT)
            .query(&[("k_ec", k_ec)])
            .headers(headers)
            .body(encrypted_body)
            .send()
            .await
            .map_err(Self::map_reqwest_err)?;
        let status = resp.status().as_u16();
        let raw_bytes = resp.bytes().await.map_err(Self::map_reqwest_err)?;
        Self::check_raw_http_status(status, &raw_bytes)?;

        let decrypted = cipher.decrypt(&raw_bytes)?;
        let json: Value = serde_json::from_slice(&decrypted)
            .map_err(|e| HexError::Serialization(e.to_string()))?;
        Self::check_upload_init_status(&json)?;

        let init_status = json_i64(&json, &["status"]).unwrap_or(0) as i32;
        let resp_sign_key = json_str(&json, &["sign_key"]).unwrap_or_default();
        let resp_sign_check = json_str(&json, &["sign_check"]).unwrap_or_default();

        Ok(UploadInitResult {
            status: init_status,
            pick_code: json_str(&json, &["pickcode", "pick_code"]).unwrap_or_default(),
            sign_key: resp_sign_key,
            sign_check: resp_sign_check,
            oss_params: None,
        })
    }

    /// Execute 115 v4.0 ECDH-encrypted rapid upload (`initupload.php`), handling status=7 range SHA1 challenges.
    pub async fn rapid_upload_init<R: Read + Seek>(
        &self,
        file_size: u64,
        file_name: &str,
        dir_id: &str,
        sha1_hex: &str,
        mut reader: Option<&mut R>,
    ) -> Result<UploadInitResult> {
        let (user_id, user_key, size_limit) = self.ensure_upload_meta().await?;
        if size_limit > 0 && file_size > size_limit {
            return Err(HexError::InvalidInput(format!(
                "file size {file_size} exceeds 115 upload limit {size_limit}"
            )));
        }

        let cipher = EcdhCipher::new()?;
        let target = format!("U_1_{dir_id}");
        let file_size_str = file_size.to_string();
        let app_ver = self.app_ver.read().clone();
        let sig = Self::generate_upload_signature(user_id, &user_key, sha1_hex, &target);

        let mut sign_key = String::new();
        let mut sign_val = String::new();

        for attempt in 0..5 {
            let t = now_millis();
            let t_str = t.to_string();
            let k_ec = cipher.encode_token(t);
            let token = Self::generate_upload_token(
                user_id,
                sha1_hex,
                &t_str,
                &file_size_str,
                &sign_key,
                &sign_val,
                &app_ver,
            );

            let mut pairs = vec![
                ("appid", "0".to_owned()),
                ("appversion", app_ver.clone()),
                ("userid", user_id.to_string()),
                ("filename", file_name.to_owned()),
                ("filesize", file_size_str.clone()),
                ("fileid", sha1_hex.to_owned()),
                ("target", target.clone()),
                ("sig", sig.clone()),
                ("topupload", "true".to_owned()),
                ("t", t_str),
                ("token", token),
            ];
            if !sign_key.is_empty() && !sign_val.is_empty() {
                pairs.push(("sign_key", sign_key.clone()));
                pairs.push(("sign_val", sign_val.clone()));
            }
            let form_encoded = url::form_urlencoded::Serializer::new(String::new())
                .extend_pairs(pairs)
                .finish();
            let encrypted_body = cipher.encrypt(form_encoded.as_bytes())?;

            let mut headers = self.auth_headers(None)?;
            headers.insert(
                reqwest::header::CONTENT_TYPE,
                HeaderValue::from_static("application/x-www-form-urlencoded"),
            );

            let resp = self
                .http
                .post(API_UPLOAD_INIT)
                .query(&[("k_ec", k_ec)])
                .headers(headers)
                .body(encrypted_body)
                .send()
                .await
                .map_err(Self::map_reqwest_err)?;
            let status = resp.status().as_u16();
            let raw_bytes = resp.bytes().await.map_err(Self::map_reqwest_err)?;
            Self::check_raw_http_status(status, &raw_bytes)?;

            let decrypted = cipher.decrypt(&raw_bytes)?;
            let json: Value = serde_json::from_slice(&decrypted)
                .map_err(|e| HexError::Serialization(e.to_string()))?;
            Self::check_upload_init_status(&json)?;

            let init_status = json_i64(&json, &["status"]).unwrap_or(0) as i32;
            let resp_sign_key = json_str(&json, &["sign_key"]).unwrap_or_default();
            let resp_sign_check = json_str(&json, &["sign_check"]).unwrap_or_default();

            if init_status == 7 {
                let Some(ref mut r) = reader else {
                    return Ok(UploadInitResult {
                        status: 7,
                        pick_code: String::new(),
                        sign_key: resp_sign_key,
                        sign_check: resp_sign_check,
                        oss_params: None,
                    });
                };
                if attempt == 4 {
                    return Err(HexError::Upstream {
                        code: 7,
                        message: "rapid upload exceeded max signature challenge retries".into(),
                    });
                }
                sign_key = resp_sign_key;
                sign_val = digest::compute_range_sha1(*r, &resp_sign_check)?;
                continue;
            }

            let oss_params = if init_status == 1 {
                let bucket = json_str(&json, &["bucket"]).unwrap_or_default();
                let object = json_str(&json, &["object"]).unwrap_or_default();
                let cb = json
                    .get("callback")
                    .and_then(|c| c.get("callback").and_then(Value::as_str))
                    .unwrap_or_default()
                    .to_owned();
                let cb_var = json
                    .get("callback")
                    .and_then(|c| c.get("callback_var").and_then(Value::as_str))
                    .unwrap_or_default()
                    .to_owned();
                if !bucket.is_empty() && !object.is_empty() {
                    Some(OssUploadParams {
                        bucket,
                        object,
                        callback: cb,
                        callback_var: cb_var,
                    })
                } else {
                    None
                }
            } else {
                None
            };

            return Ok(UploadInitResult {
                status: init_status,
                pick_code: json_str(&json, &["pickcode", "pick_code"]).unwrap_or_default(),
                sign_key: resp_sign_key,
                sign_check: resp_sign_check,
                oss_params,
            });
        }

        Err(HexError::Other("rapid upload loop exhausted".into()))
    }

    /// Complete upload flow: compute SHA-1 -> attempt rapid upload (with range challenge)
    /// -> fallback to Aliyun OSS PutObject (<= 4 GiB) or Sequential Multipart (> 4 GiB).
    pub async fn upload_local_file(
        &self,
        local_path: &Path,
        dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        // Compute full-file SHA-1 digest on a blocking thread so large media files never stall Tokio workers.
        let path_for_hash = local_path.to_path_buf();
        let dig = tokio::task::spawn_blocking(move || {
            let mut file = std::fs::File::open(&path_for_hash)?;
            digest::compute_digest(&mut file)
        })
        .await
        .map_err(|e| HexError::Other(format!("digest task join error: {e}")))??;

        let mut file = std::fs::File::open(local_path)?;
        let init = self
            .rapid_upload_init(dig.size, remote_name, dir_id, &dig.quick_id, Some(&mut file))
            .await?;

        if init.status == 2 {
            return Ok(UploadOutcome {
                rapid: true,
                file_name: remote_name.to_owned(),
                file_size: dig.size as i64,
                sha1: dig.quick_id,
                remote_dir_id: dir_id.to_owned(),
                pick_code: if init.pick_code.is_empty() {
                    None
                } else {
                    Some(init.pick_code)
                },
            });
        }

        let oss_params = init.oss_params.ok_or_else(|| HexError::Upstream {
            code: init.status as i64,
            message: format!("115 initupload status={} without OSS params", init.status),
        })?;

        let creds = self.get_oss_token().await?;
        let oss_host = self
            .oss_endpoint()
            .trim_start_matches("https://")
            .trim_start_matches("http://");
        let uploader = OssUploader::new(self.oss_http.clone(), oss_host);

        let simple_put_limit = OSS_MULTIPART_THRESHOLD.min(128 * 1024 * 1024);
        if dig.size <= simple_put_limit {
            let path_for_read = local_path.to_path_buf();
            let body = tokio::task::spawn_blocking(move || std::fs::read(&path_for_read))
                .await
                .map_err(|e| HexError::Other(format!("file read task join error: {e}")))??;
            let _ = uploader.put_object(&creds, &oss_params, body).await?;
        } else {
            let client_ref = self.clone();
            let _ = uploader
                .upload_file_multipart(creds, &oss_params, &mut file, dig.size, move || {
                    let c = client_ref.clone();
                    async move { c.get_oss_token().await }
                })
                .await?;
        }

        Ok(UploadOutcome {
            rapid: false,
            file_name: remote_name.to_owned(),
            file_size: dig.size as i64,
            sha1: dig.quick_id,
            remote_dir_id: dir_id.to_owned(),
            pick_code: None,
        })
    }

    fn check_upload_init_status(json: &Value) -> Result<()> {
        let code = json_i64(json, &["statuscode", "errno", "errcode"]).unwrap_or(0);
        let msg = json_str(json, &["statusmsg", "message", "msg"]).unwrap_or_default();
        if !msg.is_empty() {
            if Self::is_rate_limit_message(&msg) {
                return Err(HexError::RateLimited(format!(
                    "115 initupload rate limited ({code}): {msg}"
                )));
            }
            if Self::is_risk_message(&msg) {
                return Err(HexError::RiskBlocked(format!(
                    "115 initupload risk blocked ({code}): {msg}"
                )));
            }
        }
        if matches!(code, 405 | 429 | 911) {
            return Err(HexError::RiskBlocked(format!(
                "115 initupload risk/rate error ({code}): {msg}"
            )));
        }
        if matches!(
            code,
            99 | 990001 | 40101017 | 40101030 | 40101032 | 40101035 | 40101037 | 40101038
        ) {
            return Err(HexError::Auth(format!(
                "115 initupload auth error ({code}): {msg}"
            )));
        }
        Ok(())
    }
}

fn unescape_html_entities(input: &str) -> String {
    if !input.contains('&') {
        return input.to_owned();
    }
    input
        .replace("&amp;", "&")
        .replace("&lt;", "<")
        .replace("&gt;", ">")
        .replace("&quot;", "\"")
        .replace("&#39;", "'")
        .replace("&#x27;", "'")
        .replace("&apos;", "'")
        .replace("&nbsp;", " ")
}

fn extract_set_cookie_header(headers: &HeaderMap) -> Option<String> {
    let mut parts = Vec::new();
    for val in headers.get_all(reqwest::header::SET_COOKIE) {
        if let Ok(raw) = val.to_str()
            && let Some(kv) = raw.split(';').next().map(str::trim)
            && !kv.is_empty()
        {
            parts.push(kv.to_owned());
        }
    }
    if parts.is_empty() {
        None
    } else {
        Some(parts.join("; "))
    }
}

fn parse_file_item(v: &Value) -> Option<VfsFile> {
    let fid = json_str(v, &["fid"]).unwrap_or_default();
    let cid = json_str(v, &["cid"]).unwrap_or_default();
    let pid = json_str(v, &["pid"]).unwrap_or_default();
    let is_dir = fid.is_empty();
    let id = if is_dir { cid.clone() } else { fid };
    if id.is_empty() {
        return None;
    }
    let parent_id = if is_dir { pid } else { cid };
    let name = json_str(v, &["n", "fn"]).unwrap_or_default();
    let size = json_i64(v, &["s", "fs"]).unwrap_or(0);
    let pick_code = json_str(v, &["pc", "pick_code"]).unwrap_or_default();
    let sha1 = json_str(v, &["sha", "sha1"]).unwrap_or_default();
    let thumb_url = json_str(v, &["u"]).unwrap_or_default();
    let ts = json_i64(v, &["te", "tp", "t"]);
    let modified_at = ts.and_then(|secs| DateTime::<Utc>::from_timestamp(secs, 0));

    Some(VfsFile {
        id,
        parent_id,
        name,
        path: String::new(),
        size,
        is_dir,
        pick_code,
        sha1,
        thumb_url,
        modified_at,
    })
}

fn json_str(v: &Value, keys: &[&str]) -> Option<String> {
    for &k in keys {
        if let Some(val) = v.get(k) {
            match val {
                Value::String(s) if !s.trim().is_empty() => return Some(s.trim().to_owned()),
                Value::Number(n) => return Some(n.to_string()),
                _ => {}
            }
        }
    }
    None
}

fn json_i64(v: &Value, keys: &[&str]) -> Option<i64> {
    for &k in keys {
        if let Some(val) = v.get(k) {
            match val {
                Value::Number(n) => {
                    if let Some(i) = n.as_i64() {
                        return Some(i);
                    }
                    if let Some(f) = n.as_f64() {
                        return Some(f as i64);
                    }
                }
                Value::String(s) => {
                    if let Ok(i) = s.trim().parse::<i64>() {
                        return Some(i);
                    }
                }
                _ => {}
            }
        }
    }
    None
}

fn now_secs() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs() as i64
}

fn now_millis() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis() as i64
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn generates_upload_signature_and_token_deterministically() {
        let sig = Pan115Client::generate_upload_signature(12345, "mykey", "ABCDEF", "U_1_0");
        assert_eq!(sig.len(), 40);
        assert!(sig.chars().all(|c| !c.is_ascii_lowercase()));

        let tok = Pan115Client::generate_upload_token(
            12345,
            "ABCDEF",
            "1700000000000",
            "1024",
            "",
            "",
            "30.5.1",
        );
        assert_eq!(tok.len(), 32);
    }

    #[test]
    fn html_405_429_and_waf_pages_are_classified_before_json_parsing() {
        let waf_html = b"<!DOCTYPE html><html><title>405</title><body>errors.aliyun.com</body></html>";
        assert!(matches!(
            Pan115Client::parse_checked_json(405, waf_html),
            Err(HexError::RateLimited(_))
        ));
        assert!(matches!(
            Pan115Client::parse_checked_json(429, b"<html>too many requests</html>"),
            Err(HexError::RateLimited(_))
        ));
        assert!(matches!(
            Pan115Client::parse_checked_json(200, waf_html),
            Err(HexError::RiskBlocked(_))
        ));
        let chinese_rate = br#"{"state":false,"errno":0,"error":"\u8bf7\u6c42\u8fc7\u4e8e\u9891\u7e41\uff0c\u8bf7\u7a0d\u540e\u518d\u8bd5"}"#;
        assert!(matches!(
            Pan115Client::parse_checked_json(200, chinese_rate),
            Err(HexError::RateLimited(_))
        ));
        // 990002 is parameter error, NOT RiskBlocked
        let param_err = br#"{"state":false,"errno":990002,"error":"invalid param"}"#;
        assert!(matches!(
            Pan115Client::parse_checked_json(200, param_err),
            Err(HexError::Upstream { code: 990002, .. })
        ));
        // 40101035 is kickout Auth error
        let kickout = br#"{"state":false,"errno":40101035,"error":"kicked"}"#;
        assert!(matches!(
            Pan115Client::parse_checked_json(200, kickout),
            Err(HexError::Auth(_))
        ));
    }

    #[test]
    fn points_sign_token_matches_go_sha1_format_and_html_unescape_works() {
        let tok = Pan115Client::build_points_sign_token(123456, 1700000000);
        let expected = hex::encode(Sha1::digest(b"123456-Points_Sign@#115-1700000000"));
        assert_eq!(tok, expected);
        assert_eq!(tok.len(), 40);
        assert_eq!(
            unescape_html_entities("Tom &amp; Jerry &#39;2025&#39;.mkv"),
            "Tom & Jerry '2025'.mkv"
        );
    }
}
