use std::collections::{HashMap, VecDeque};
use std::path::Path;
use std::sync::RwLock;

use async_trait::async_trait;
use hexgate_core::{
    normalize_cloud_path, BehaviorEvent, DownloadInfo, HexError, Result, SpaceInfo, StorageDriver,
    UploadOutcome, VfsFile, VfsKind,
};
use serde_json::{json, Value};

const ALIPAN_API: &str = "https://openapi.alipan.com";

/// 阿里云盘 Open API driver (OAuth2 refresh token + `/adrive/v1.0/openFile/*`).
pub struct AlipanDriver {
    name: String,
    drive_id: RwLock<String>,
    access_token: RwLock<String>,
    refresh_token: RwLock<String>,
    oauth_token_url: String,
    http: reqwest::Client,
}

impl AlipanDriver {
    pub fn new(
        name: impl Into<String>,
        drive_id: impl Into<String>,
        access_token: impl Into<String>,
        refresh_token: impl Into<String>,
        oauth_token_url: impl Into<String>,
    ) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        Self {
            name: name.into(),
            drive_id: RwLock::new(drive_id.into()),
            access_token: RwLock::new(access_token.into()),
            refresh_token: RwLock::new(refresh_token.into()),
            oauth_token_url: oauth_token_url.into(),
            http,
        }
    }

    fn can_refresh(&self) -> bool {
        let rt_nonempty = self
            .refresh_token
            .read()
            .map(|r| !r.trim().is_empty())
            .unwrap_or(false);
        rt_nonempty && !self.oauth_token_url.trim().is_empty()
    }

    async fn refresh_access_token(&self) -> Result<String> {
        let rt = self
            .refresh_token
            .read()
            .map(|r| r.clone())
            .unwrap_or_default();
        if rt.trim().is_empty() || self.oauth_token_url.trim().is_empty() {
            return Err(HexError::Auth(
                "alipan missing access_token/refresh_token".into(),
            ));
        }
        let resp = self
            .http
            .post(&self.oauth_token_url)
            .json(&json!({ "grant_type": "refresh_token", "refresh_token": rt }))
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        if !resp.status().is_success() {
            let st = resp.status();
            let txt = resp.text().await.unwrap_or_default();
            return Err(HexError::Auth(format!(
                "alipan refresh HTTP {st}: {txt}"
            )));
        }
        let val: Value = resp
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;
        let tok = val
            .get("access_token")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned();
        if tok.is_empty() {
            return Err(HexError::Auth("alipan refresh returned empty token".into()));
        }
        if let Ok(mut w) = self.access_token.write() {
            *w = tok.clone();
        }
        if let Some(new_rt) = val
            .get("refresh_token")
            .and_then(|v| v.as_str())
            .filter(|s| !s.trim().is_empty())
            && let Ok(mut w) = self.refresh_token.write()
        {
            *w = new_rt.to_owned();
        }
        Ok(tok)
    }

    async fn ensure_token(&self) -> Result<String> {
        if let Ok(t) = self.access_token.read()
            && !t.is_empty()
        {
            return Ok(t.clone());
        }
        self.refresh_access_token().await
    }

    async fn ensure_drive_id(&self) -> Result<String> {
        if let Ok(d) = self.drive_id.read()
            && !d.is_empty() {
                return Ok(d.clone());
            }
        let val = self.api_post("/adrive/v1.0/user/getDriveInfo", json!({})).await?;
        let id = val
            .get("resource_drive_id")
            .or_else(|| val.get("default_drive_id"))
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned();
        if let Ok(mut w) = self.drive_id.write() {
            *w = id.clone();
        }
        Ok(id)
    }

    async fn api_post(&self, endpoint: &str, body: Value) -> Result<Value> {
        for attempt in 0..2 {
            let tok = self.ensure_token().await?;
            let resp = self
                .http
                .post(format!("{ALIPAN_API}{endpoint}"))
                .bearer_auth(tok)
                .json(&body)
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            let status = resp.status();
            if !status.is_success() {
                let text = resp.text().await.unwrap_or_default();
                let is_token_err = status.as_u16() == 401
                    || text.contains("AccessTokenInvalid")
                    || text.contains("AccessTokenExpired");
                if attempt == 0 && is_token_err && self.can_refresh() {
                    if let Ok(mut w) = self.access_token.write() {
                        w.clear();
                    }
                    self.refresh_access_token().await?;
                    continue;
                }
                return Err(HexError::upstream(format!(
                    "alipan HTTP {status}: {text}"
                )));
            }
            return resp.json().await.map_err(|e| HexError::Parse(e.to_string()));
        }
        Err(HexError::Auth("alipan token refresh retry exhausted".into()))
    }
}

#[async_trait]
impl StorageDriver for AlipanDriver {
    fn kind(&self) -> VfsKind {
        VfsKind::Alipan
    }

    fn account_name(&self) -> &str {
        &self.name
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        let norm = normalize_cloud_path(path);
        if norm == "/" {
            return Ok(VfsFile {
                id: "root".into(),
                name: "/".into(),
                path: "/".into(),
                is_dir: true,
                ..Default::default()
            });
        }
        let drive_id = self.ensure_drive_id().await?;
        let val = self
            .api_post(
                "/adrive/v1.0/openFile/get_by_path",
                json!({ "drive_id": drive_id, "file_path": norm }),
            )
            .await?;
        Ok(VfsFile {
            id: val.get("file_id").and_then(|v| v.as_str()).unwrap_or("root").to_owned(),
            name: val.get("name").and_then(|v| v.as_str()).unwrap_or("").to_owned(),
            path: norm,
            is_dir: val.get("type").and_then(|v| v.as_str()) == Some("folder"),
            ..Default::default()
        })
    }

    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        let drive_id = self.ensure_drive_id().await?;
        let mut out = Vec::new();
        let mut marker = String::new();
        loop {
            let val = self
                .api_post(
                    "/adrive/v1.0/openFile/list",
                    json!({
                        "drive_id": drive_id,
                        "parent_file_id": if dir_id.is_empty() || dir_id == "0" { "root" } else { dir_id },
                        "limit": 100,
                        "marker": marker
                    }),
                )
                .await?;
            if let Some(arr) = val.get("items").and_then(|v| v.as_array()) {
                for item in arr {
                    let id = item.get("file_id").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                    let name = item.get("name").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                    let is_dir = item.get("type").and_then(|v| v.as_str()) == Some("folder");
                    let size = item.get("size").and_then(|v| v.as_i64()).unwrap_or(0);
                    out.push(VfsFile {
                        id: id.clone(),
                        parent_id: dir_id.to_owned(),
                        name,
                        path: String::new(),
                        size,
                        is_dir,
                        pick_code: id,
                        sha1: item
                            .get("content_hash")
                            .and_then(|v| v.as_str())
                            .unwrap_or("")
                            .to_owned(),
                        ..Default::default()
                    });
                }
            }
            marker = val.get("next_marker").and_then(|v| v.as_str()).unwrap_or("").to_owned();
            if marker.is_empty() {
                break;
            }
        }
        Ok(out)
    }

    async fn list_flat_tree(
        &self,
        dir_id: &str,
        root_path: &str,
        _file_type: Option<u8>,
    ) -> Result<Vec<VfsFile>> {
        let start_id = if dir_id.is_empty() || dir_id == "0" { "root" } else { dir_id };
        let mut queue = VecDeque::from([(start_id.to_owned(), normalize_cloud_path(root_path))]);
        let mut out = Vec::new();
        while let Some((cid, cpath)) = queue.pop_front() {
            for mut entry in self.list_dir(&cid).await? {
                entry.path = normalize_cloud_path(&format!("{cpath}/{}", entry.name));
                if entry.is_dir {
                    queue.push_back((entry.id, entry.path));
                } else {
                    out.push(entry);
                }
            }
        }
        Ok(out)
    }

    async fn resolve_download(&self, pick_code: &str, _user_agent: &str) -> Result<DownloadInfo> {
        let drive_id = self.ensure_drive_id().await?;
        let val = self
            .api_post(
                "/adrive/v1.0/openFile/getDownloadUrl",
                json!({ "drive_id": drive_id, "file_id": pick_code }),
            )
            .await?;
        let url = val.get("url").and_then(|v| v.as_str()).unwrap_or("").to_owned();
        if url.is_empty() {
            return Err(HexError::NotFound("alipan download url empty".into()));
        }
        Ok(DownloadInfo {
            url,
            file_name: String::new(),
            file_size: val.get("size").and_then(|v| v.as_i64()).unwrap_or(0),
            pick_code: pick_code.to_owned(),
            headers: HashMap::new(),
        })
    }

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        let drive_id = self.ensure_drive_id().await?;
        let val = self
            .api_post(
                "/adrive/v1.0/openFile/create",
                json!({
                    "drive_id": drive_id,
                    "parent_file_id": parent_id,
                    "name": name,
                    "type": "folder",
                    "check_name_mode": "refuse"
                }),
            )
            .await?;
        Ok(val.get("file_id").and_then(|v| v.as_str()).unwrap_or("").to_owned())
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let drive_id = self.ensure_drive_id().await?;
        for fid in file_ids {
            self.api_post(
                "/adrive/v1.0/openFile/move",
                json!({ "drive_id": drive_id, "file_id": fid, "to_parent_file_id": dst_dir_id }),
            )
            .await?;
        }
        Ok(())
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        let drive_id = self.ensure_drive_id().await?;
        for (fid, name) in renames {
            self.api_post(
                "/adrive/v1.0/openFile/update",
                json!({ "drive_id": drive_id, "file_id": fid, "name": name }),
            )
            .await?;
        }
        Ok(())
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        let drive_id = self.ensure_drive_id().await?;
        for fid in file_ids {
            self.api_post(
                "/adrive/v1.0/openFile/recyclebin/trash",
                json!({ "drive_id": drive_id, "file_id": fid }),
            )
            .await?;
        }
        Ok(())
    }

    async fn upload_file(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        use sha1::{Digest as _, Sha1};
        let drive_id = self.ensure_drive_id().await?;
        let data = tokio::fs::read(local_path).await?;
        let size = data.len() as i64;
        let sha1_hex = hex::encode_upper(Sha1::digest(&data));
        let val = self
            .api_post(
                "/adrive/v1.0/openFile/create",
                json!({
                    "drive_id": drive_id,
                    "parent_file_id": remote_dir_id,
                    "name": remote_name,
                    "type": "file",
                    "check_name_mode": "auto_rename",
                    "size": size,
                    "content_hash": sha1_hex,
                    "content_hash_name": "sha1"
                }),
            )
            .await?;
        let rapid = val.get("rapid_upload").and_then(|v| v.as_bool()).unwrap_or(false);
        let file_id = val.get("file_id").and_then(|v| v.as_str()).map(str::to_owned);
        if !rapid {
            let upload_id = val
                .get("upload_id")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            let upload_url = val
                .pointer("/part_info_list/0/upload_url")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            let fid = file_id.as_deref().unwrap_or("");
            if upload_url.is_empty() || upload_id.is_empty() || fid.is_empty() {
                return Err(HexError::upstream(
                    "alipan non-rapid upload missing part upload_url or upload_id",
                ));
            }
            self.http
                .put(upload_url)
                .body(data)
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?
                .error_for_status()
                .map_err(|e| HexError::upstream(format!("alipan part PUT failed: {e}")))?;
            self.api_post(
                "/adrive/v1.0/openFile/complete",
                json!({
                    "drive_id": drive_id,
                    "file_id": fid,
                    "upload_id": upload_id
                }),
            )
            .await?;
        }
        Ok(UploadOutcome {
            rapid,
            file_name: remote_name.to_owned(),
            file_size: size,
            sha1: sha1_hex,
            remote_dir_id: remote_dir_id.to_owned(),
            pick_code: file_id,
        })
    }

    async fn list_changes(&self, _offset: usize, _limit: usize) -> Result<Vec<BehaviorEvent>> {
        Ok(vec![])
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        let val = self.api_post("/adrive/v1.0/user/getSpaceInfo", json!({})).await?;
        let total = val
            .pointer("/personal_space_info/total_size")
            .and_then(|v| v.as_u64())
            .unwrap_or(0);
        let used = val
            .pointer("/personal_space_info/used_size")
            .and_then(|v| v.as_u64())
            .unwrap_or(0);
        Ok(SpaceInfo {
            total_bytes: total,
            used_bytes: used,
            free_bytes: total.saturating_sub(used),
        })
    }
}
