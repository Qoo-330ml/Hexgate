use std::sync::RwLock;

use async_trait::async_trait;
use base64::Engine as _;
use hexgate_core::{HexError, Result};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct DownloaderTask {
    pub hash: String,
    pub name: String,
    pub state: String,
    pub progress: f64,
    pub total_size: i64,
    pub downloaded: i64,
    pub dlspeed: i64,
    pub upspeed: i64,
    pub save_path: String,
    pub category: String,
}

#[async_trait]
pub trait DownloaderClient: Send + Sync {
    fn id(&self) -> &str;
    fn kind(&self) -> &str;
    async fn list_tasks(&self) -> Result<Vec<DownloaderTask>>;
    async fn add_url(&self, url: &str, save_path: Option<&str>, category: Option<&str>) -> Result<()>;
    async fn pause(&self, hashes: &[String]) -> Result<()>;
    async fn resume(&self, hashes: &[String]) -> Result<()>;
    async fn delete(&self, hashes: &[String], delete_files: bool) -> Result<()>;
}

/// qBittorrent WebUI API v2 client.
pub struct QBittorrentClient {
    id: String,
    base_url: String,
    username: String,
    password: String,
    http: reqwest::Client,
}

impl QBittorrentClient {
    pub fn new(
        id: impl Into<String>,
        base_url: impl Into<String>,
        username: impl Into<String>,
        password: impl Into<String>,
    ) -> Self {
        let http = reqwest::Client::builder()
            .cookie_store(true)
            .timeout(std::time::Duration::from_secs(20))
            .build()
            .unwrap_or_default();
        Self {
            id: id.into(),
            base_url: base_url.into().trim_end_matches('/').to_owned(),
            username: username.into(),
            password: password.into(),
            http,
        }
    }

    async fn login(&self) -> Result<()> {
        if self.username.is_empty() {
            return Ok(());
        }
        let resp = self
            .http
            .post(format!("{}/api/v2/auth/login", self.base_url))
            .form(&[
                ("username", self.username.as_str()),
                ("password", self.password.as_str()),
            ])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        if !resp.status().is_success() {
            return Err(HexError::Auth(format!(
                "qbittorrent login HTTP {}",
                resp.status()
            )));
        }
        let body = resp
            .text()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        if !body.trim().eq_ignore_ascii_case("Ok.") {
            return Err(HexError::Auth(format!(
                "qbittorrent login rejected: {}",
                body.trim()
            )));
        }
        Ok(())
    }

    async fn post_action_with_v5_fallback(
        &self,
        legacy_path: &str,
        v5_path: &str,
        hashes: &[String],
    ) -> Result<()> {
        self.login().await?;
        let joined = hashes.join("|");
        let resp = self
            .http
            .post(format!("{}{legacy_path}", self.base_url))
            .form(&[("hashes", joined.as_str())])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        if resp.status().as_u16() == 404 {
            self.http
                .post(format!("{}{v5_path}", self.base_url))
                .form(&[("hashes", joined.as_str())])
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?
                .error_for_status()
                .map_err(|e| HexError::upstream(format!("qbittorrent {v5_path} failed: {e}")))?;
            return Ok(());
        }
        resp.error_for_status()
            .map_err(|e| HexError::upstream(format!("qbittorrent {legacy_path} failed: {e}")))?;
        Ok(())
    }
}

#[async_trait]
impl DownloaderClient for QBittorrentClient {
    fn id(&self) -> &str {
        &self.id
    }

    fn kind(&self) -> &str {
        "qbittorrent"
    }

    async fn list_tasks(&self) -> Result<Vec<DownloaderTask>> {
        self.login().await?;
        let val: Value = self
            .http
            .get(format!("{}/api/v2/torrents/info", self.base_url))
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;
        let mut out = Vec::new();
        if let Some(arr) = val.as_array() {
            for t in arr {
                out.push(DownloaderTask {
                    hash: t.get("hash").and_then(|v| v.as_str()).unwrap_or("").to_owned(),
                    name: t.get("name").and_then(|v| v.as_str()).unwrap_or("").to_owned(),
                    state: t.get("state").and_then(|v| v.as_str()).unwrap_or("").to_owned(),
                    progress: t.get("progress").and_then(|v| v.as_f64()).unwrap_or(0.0),
                    total_size: t.get("size").and_then(|v| v.as_i64()).unwrap_or(0),
                    downloaded: t.get("downloaded").and_then(|v| v.as_i64()).unwrap_or(0),
                    dlspeed: t.get("dlspeed").and_then(|v| v.as_i64()).unwrap_or(0),
                    upspeed: t.get("upspeed").and_then(|v| v.as_i64()).unwrap_or(0),
                    save_path: t
                        .get("save_path")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .to_owned(),
                    category: t
                        .get("category")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .to_owned(),
                });
            }
        }
        Ok(out)
    }

    async fn add_url(&self, url: &str, save_path: Option<&str>, category: Option<&str>) -> Result<()> {
        self.login().await?;
        let mut form: Vec<(&str, &str)> = vec![("urls", url)];
        if let Some(sp) = save_path {
            form.push(("savepath", sp));
        }
        if let Some(cat) = category {
            form.push(("category", cat));
        }
        self.http
            .post(format!("{}/api/v2/torrents/add", self.base_url))
            .form(&form)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?;
        Ok(())
    }

    async fn pause(&self, hashes: &[String]) -> Result<()> {
        self.post_action_with_v5_fallback("/api/v2/torrents/pause", "/api/v2/torrents/stop", hashes)
            .await
    }

    async fn resume(&self, hashes: &[String]) -> Result<()> {
        self.post_action_with_v5_fallback(
            "/api/v2/torrents/resume",
            "/api/v2/torrents/start",
            hashes,
        )
        .await
    }

    async fn delete(&self, hashes: &[String], delete_files: bool) -> Result<()> {
        self.login().await?;
        let joined = hashes.join("|");
        let df = if delete_files { "true" } else { "false" };
        self.http
            .post(format!("{}/api/v2/torrents/delete", self.base_url))
            .form(&[("hashes", joined.as_str()), ("deleteFiles", df)])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(format!("qbittorrent delete failed: {e}")))?;
        Ok(())
    }
}

/// Transmission JSON-RPC client with automatic `X-Transmission-Session-Id` 409 handshake.
pub struct TransmissionClient {
    id: String,
    rpc_url: String,
    username: String,
    password: String,
    session_id: RwLock<String>,
    http: reqwest::Client,
}

impl TransmissionClient {
    pub fn new(
        id: impl Into<String>,
        rpc_url: impl Into<String>,
        username: impl Into<String>,
        password: impl Into<String>,
    ) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(20))
            .build()
            .unwrap_or_default();
        Self {
            id: id.into(),
            rpc_url: rpc_url.into(),
            username: username.into(),
            password: password.into(),
            session_id: RwLock::new(String::new()),
            http,
        }
    }

    async fn rpc(&self, method: &str, arguments: Value) -> Result<Value> {
        let payload = json!({ "method": method, "arguments": arguments });
        for _ in 0..2 {
            let sid = self.session_id.read().map(|s| s.clone()).unwrap_or_default();
            let mut req = self.http.post(&self.rpc_url).json(&payload);
            if !sid.is_empty() {
                req = req.header("X-Transmission-Session-Id", sid);
            }
            if !self.username.is_empty() {
                let raw = format!("{}:{}", self.username, self.password);
                req = req.header(
                    "Authorization",
                    format!(
                        "Basic {}",
                        base64::engine::general_purpose::STANDARD.encode(raw)
                    ),
                );
            }
            let resp = req
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            if resp.status().as_u16() == 409
                && let Some(new_sid) = resp
                    .headers()
                    .get("X-Transmission-Session-Id")
                    .and_then(|v| v.to_str().ok())
                {
                    if let Ok(mut w) = self.session_id.write() {
                        *w = new_sid.to_owned();
                    }
                    continue;
                }
            let val: Value = resp
                .error_for_status()
                .map_err(|e| HexError::upstream(e.to_string()))?
                .json()
                .await
                .map_err(|e| HexError::Parse(e.to_string()))?;
            let rpc_res = val.get("result").and_then(|v| v.as_str()).unwrap_or("");
            if rpc_res != "success" {
                return Err(HexError::upstream(format!(
                    "transmission rpc {method} failed: {}",
                    if rpc_res.is_empty() { "unknown error" } else { rpc_res }
                )));
            }
            return Ok(val);
        }
        Err(HexError::upstream("transmission 409 handshake failed"))
    }
}

#[async_trait]
impl DownloaderClient for TransmissionClient {
    fn id(&self) -> &str {
        &self.id
    }

    fn kind(&self) -> &str {
        "transmission"
    }

    async fn list_tasks(&self) -> Result<Vec<DownloaderTask>> {
        let val = self
            .rpc(
                "torrent-get",
                json!({
                    "fields": ["hashString", "name", "status", "percentDone", "totalSize", "downloadedEver", "rateDownload", "rateUpload", "downloadDir"]
                }),
            )
            .await?;
        let mut out = Vec::new();
        if let Some(arr) = val.pointer("/arguments/torrents").and_then(|v| v.as_array()) {
            for t in arr {
                out.push(DownloaderTask {
                    hash: t.get("hashString").and_then(|v| v.as_str()).unwrap_or("").to_owned(),
                    name: t.get("name").and_then(|v| v.as_str()).unwrap_or("").to_owned(),
                    state: t.get("status").and_then(|v| v.as_i64()).unwrap_or(0).to_string(),
                    progress: t.get("percentDone").and_then(|v| v.as_f64()).unwrap_or(0.0),
                    total_size: t.get("totalSize").and_then(|v| v.as_i64()).unwrap_or(0),
                    downloaded: t.get("downloadedEver").and_then(|v| v.as_i64()).unwrap_or(0),
                    dlspeed: t.get("rateDownload").and_then(|v| v.as_i64()).unwrap_or(0),
                    upspeed: t.get("rateUpload").and_then(|v| v.as_i64()).unwrap_or(0),
                    save_path: t
                        .get("downloadDir")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .to_owned(),
                    category: String::new(),
                });
            }
        }
        Ok(out)
    }

    async fn add_url(&self, url: &str, save_path: Option<&str>, _category: Option<&str>) -> Result<()> {
        let mut args = json!({ "filename": url });
        if let Some(sp) = save_path {
            args["download-dir"] = json!(sp);
        }
        self.rpc("torrent-add", args).await?;
        Ok(())
    }

    async fn pause(&self, hashes: &[String]) -> Result<()> {
        self.rpc("torrent-stop", json!({ "ids": hashes })).await?;
        Ok(())
    }

    async fn resume(&self, hashes: &[String]) -> Result<()> {
        self.rpc("torrent-start", json!({ "ids": hashes })).await?;
        Ok(())
    }

    async fn delete(&self, hashes: &[String], delete_files: bool) -> Result<()> {
        self.rpc(
            "torrent-remove",
            json!({ "ids": hashes, "delete-local-data": delete_files }),
        )
        .await?;
        Ok(())
    }
}
