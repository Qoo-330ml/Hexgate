use std::collections::{HashMap, VecDeque};
use std::path::Path;
use std::sync::RwLock;

use async_trait::async_trait;
use hexgate_core::{
    normalize_cloud_path, BehaviorEvent, DownloadInfo, HexError, Result, SpaceInfo, StorageDriver,
    UploadOutcome, VfsFile, VfsKind,
};
use serde_json::{json, Value};

/// OpenList / AList v3 REST API driver.
pub struct OpenListDriver {
    name: String,
    base_url: String,
    username: String,
    password: String,
    token: RwLock<String>,
    http: reqwest::Client,
}

impl OpenListDriver {
    pub fn new(
        name: impl Into<String>,
        base_url: impl Into<String>,
        username: impl Into<String>,
        password: impl Into<String>,
        token: impl Into<String>,
    ) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        Self {
            name: name.into(),
            base_url: base_url.into().trim_end_matches('/').to_owned(),
            username: username.into(),
            password: password.into(),
            token: RwLock::new(token.into()),
            http,
        }
    }

    async fn ensure_token(&self) -> Result<String> {
        if let Ok(t) = self.token.read() {
            if !t.is_empty() {
                return Ok(t.clone());
            }
        }
        if self.username.is_empty() {
            return Ok(String::new());
        }
        let resp: Value = self
            .http
            .post(format!("{}/api/auth/login", self.base_url))
            .json(&json!({ "username": self.username, "password": self.password }))
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;
        let tok = resp
            .pointer("/data/token")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned();
        if tok.is_empty() {
            return Err(HexError::Auth("openlist login returned empty token".into()));
        }
        if let Ok(mut w) = self.token.write() {
            *w = tok.clone();
        }
        Ok(tok)
    }

    async fn post_api(&self, endpoint: &str, body: Value) -> Result<Value> {
        let tok = self.ensure_token().await?;
        let mut req = self
            .http
            .post(format!("{}{endpoint}", self.base_url))
            .json(&body);
        if !tok.is_empty() {
            req = req.header("Authorization", tok);
        }
        let val: Value = req
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;
        let code = val.get("code").and_then(|v| v.as_i64()).unwrap_or(500);
        if code != 200 {
            let msg = val
                .get("message")
                .and_then(|v| v.as_str())
                .unwrap_or("openlist api error");
            return Err(HexError::upstream(format!("openlist {code}: {msg}")));
        }
        Ok(val)
    }
}

#[async_trait]
impl StorageDriver for OpenListDriver {
    fn kind(&self) -> VfsKind {
        VfsKind::OpenList
    }

    fn account_name(&self) -> &str {
        &self.name
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        let norm = normalize_cloud_path(path);
        Ok(VfsFile {
            id: norm.clone(),
            name: Path::new(&norm)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_else(|| "/".into()),
            path: norm,
            is_dir: true,
            ..Default::default()
        })
    }

    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        let norm = normalize_cloud_path(dir_id);
        let val = self
            .post_api(
                "/api/fs/list",
                json!({ "path": norm, "page": 1, "per_page": 0, "refresh": false }),
            )
            .await?;
        let mut out = Vec::new();
        if let Some(arr) = val.pointer("/data/content").and_then(|v| v.as_array()) {
            for item in arr {
                let name = item.get("name").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                let is_dir = item.get("is_dir").and_then(|v| v.as_bool()).unwrap_or(false);
                let size = item.get("size").and_then(|v| v.as_i64()).unwrap_or(0);
                let full_path = normalize_cloud_path(&format!("{norm}/{name}"));
                out.push(VfsFile {
                    id: full_path.clone(),
                    parent_id: norm.clone(),
                    name,
                    path: full_path.clone(),
                    size,
                    is_dir,
                    pick_code: full_path,
                    sha1: item
                        .pointer("/hash_info/sha1")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .to_owned(),
                    ..Default::default()
                });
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
        let start = if dir_id.is_empty() || dir_id == "0" {
            normalize_cloud_path(root_path)
        } else {
            normalize_cloud_path(dir_id)
        };
        let mut queue = VecDeque::from([start]);
        let mut out = Vec::new();
        while let Some(dir) = queue.pop_front() {
            for entry in self.list_dir(&dir).await? {
                if entry.is_dir {
                    queue.push_back(entry.path);
                } else {
                    out.push(entry);
                }
            }
        }
        Ok(out)
    }

    async fn resolve_download(&self, pick_code: &str, _user_agent: &str) -> Result<DownloadInfo> {
        let val = self
            .post_api("/api/fs/get", json!({ "path": normalize_cloud_path(pick_code) }))
            .await?;
        let raw_url = val
            .pointer("/data/raw_url")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned();
        if raw_url.is_empty() {
            return Err(HexError::NotFound("openlist raw_url empty".into()));
        }
        Ok(DownloadInfo {
            url: raw_url,
            file_name: val
                .pointer("/data/name")
                .and_then(|v| v.as_str())
                .unwrap_or("")
                .to_owned(),
            file_size: val.pointer("/data/size").and_then(|v| v.as_i64()).unwrap_or(0),
            pick_code: pick_code.to_owned(),
            headers: HashMap::new(),
        })
    }

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        let full = normalize_cloud_path(&format!("{parent_id}/{name}"));
        self.post_api("/api/fs/mkdir", json!({ "path": full })).await?;
        Ok(full)
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let mut by_src: HashMap<String, Vec<String>> = HashMap::new();
        for id in file_ids {
            let src_dir = Path::new(id)
                .parent()
                .map(|p| normalize_cloud_path(&p.to_string_lossy()))
                .unwrap_or_else(|| "/".into());
            let name = Path::new(id)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_default();
            by_src.entry(src_dir).or_default().push(name);
        }
        for (src_dir, names) in by_src {
            self.post_api(
                "/api/fs/move",
                json!({ "src_dir": src_dir, "dst_dir": normalize_cloud_path(dst_dir_id), "names": names }),
            )
            .await?;
        }
        Ok(())
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        for (path, new_name) in renames {
            self.post_api("/api/fs/rename", json!({ "path": path, "name": new_name }))
                .await?;
        }
        Ok(())
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        let mut by_dir: HashMap<String, Vec<String>> = HashMap::new();
        for id in file_ids {
            let dir = Path::new(id)
                .parent()
                .map(|p| normalize_cloud_path(&p.to_string_lossy()))
                .unwrap_or_else(|| "/".into());
            let name = Path::new(id)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_default();
            by_dir.entry(dir).or_default().push(name);
        }
        for (dir, names) in by_dir {
            self.post_api("/api/fs/remove", json!({ "dir": dir, "names": names }))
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
        let tok = self.ensure_token().await?;
        let data = tokio::fs::read(local_path).await?;
        let size = data.len() as i64;
        let full = normalize_cloud_path(&format!("{remote_dir_id}/{remote_name}"));
        let mut req = self
            .http
            .put(format!("{}/api/fs/put", self.base_url))
            .header("File-Path", urlencoding::encode(&full).as_ref())
            .body(data);
        if !tok.is_empty() {
            req = req.header("Authorization", tok);
        }
        req.send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?;
        Ok(UploadOutcome {
            rapid: false,
            file_name: remote_name.to_owned(),
            file_size: size,
            sha1: String::new(),
            remote_dir_id: remote_dir_id.to_owned(),
            pick_code: Some(full),
        })
    }

    async fn list_changes(&self, _offset: usize, _limit: usize) -> Result<Vec<BehaviorEvent>> {
        Ok(vec![])
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        Ok(SpaceInfo::default())
    }
}
