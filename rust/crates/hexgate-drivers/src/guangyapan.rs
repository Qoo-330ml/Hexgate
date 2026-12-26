use std::collections::{HashMap, VecDeque};
use std::path::Path;

use async_trait::async_trait;
use hexgate_core::{
    normalize_cloud_path, BehaviorEvent, DownloadInfo, HexError, Result, SpaceInfo, StorageDriver,
    UploadOutcome, VfsFile, VfsKind,
};
use serde_json::{json, Value};

/// 光鸭盘 / 夸克-style REST cloud driver.
pub struct GuangyaDriver {
    name: String,
    api_base: String,
    token: String,
    http: reqwest::Client,
}

impl GuangyaDriver {
    pub fn new(
        name: impl Into<String>,
        api_base: impl Into<String>,
        token: impl Into<String>,
    ) -> Self {
        let base = api_base.into();
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        Self {
            name: name.into(),
            api_base: base.trim().trim_end_matches('/').to_owned(),
            token: token.into(),
            http,
        }
    }

    async fn post_json(&self, path: &str, body: Value) -> Result<Value> {
        if self.api_base.is_empty() {
            return Err(HexError::Config(
                "guangya api_base is required (no default upstream endpoint)".into(),
            ));
        }
        self.http
            .post(format!("{}{path}", self.api_base))
            .bearer_auth(&self.token)
            .json(&body)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))
    }
}

#[async_trait]
impl StorageDriver for GuangyaDriver {
    fn kind(&self) -> VfsKind {
        VfsKind::Guangya
    }

    fn account_name(&self) -> &str {
        &self.name
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        let norm = normalize_cloud_path(path);
        if norm == "/" {
            return Ok(VfsFile {
                id: "0".into(),
                name: "/".into(),
                path: "/".into(),
                is_dir: true,
                ..Default::default()
            });
        }
        let mut cur_id = "0".to_owned();
        for seg in norm.trim_start_matches('/').split('/').filter(|s| !s.is_empty()) {
            let entries = self.list_dir(&cur_id).await?;
            let found = entries
                .into_iter()
                .find(|e| e.is_dir && e.name == seg)
                .ok_or_else(|| HexError::NotFound(format!("guangya dir not found: {seg}")))?;
            cur_id = found.id;
        }
        Ok(VfsFile {
            id: cur_id,
            name: Path::new(&norm)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_default(),
            path: norm,
            is_dir: true,
            ..Default::default()
        })
    }

    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        let val = self
            .post_json("/v1/file/list", json!({ "parent_id": dir_id, "limit": 200 }))
            .await?;
        let mut out = Vec::new();
        if let Some(arr) = val.pointer("/data/list").and_then(|v| v.as_array()) {
            for item in arr {
                let id = item.get("id").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                let name = item.get("name").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                let is_dir = item.get("is_dir").and_then(|v| v.as_bool()).unwrap_or(false);
                let size = item.get("size").and_then(|v| v.as_i64()).unwrap_or(0);
                out.push(VfsFile {
                    id: id.clone(),
                    parent_id: dir_id.to_owned(),
                    name,
                    path: String::new(),
                    size,
                    is_dir,
                    pick_code: id,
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
        let mut queue = VecDeque::from([(dir_id.to_owned(), normalize_cloud_path(root_path))]);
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
        let val = self
            .post_json("/v1/file/download", json!({ "file_id": pick_code }))
            .await?;
        let url = val
            .pointer("/data/url")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned();
        if url.is_empty() {
            return Err(HexError::NotFound("guangya download url empty".into()));
        }
        Ok(DownloadInfo {
            url,
            file_name: String::new(),
            file_size: 0,
            pick_code: pick_code.to_owned(),
            headers: HashMap::new(),
        })
    }

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        let val = self
            .post_json("/v1/file/mkdir", json!({ "parent_id": parent_id, "name": name }))
            .await?;
        Ok(val
            .pointer("/data/id")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned())
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        self.post_json(
            "/v1/file/move",
            json!({ "target_id": dst_dir_id, "file_ids": file_ids }),
        )
        .await?;
        Ok(())
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        for (fid, name) in renames {
            self.post_json("/v1/file/rename", json!({ "file_id": fid, "name": name }))
                .await?;
        }
        Ok(())
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        self.post_json("/v1/file/delete", json!({ "file_ids": file_ids }))
            .await?;
        Ok(())
    }

    async fn upload_file(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        let data = tokio::fs::read(local_path).await?;
        let size = data.len() as i64;
        let val = self
            .post_json(
                "/v1/file/upload/init",
                json!({ "parent_id": remote_dir_id, "name": remote_name, "size": size }),
            )
            .await?;
        let rapid = val
            .pointer("/data/rapid")
            .and_then(|v| v.as_bool())
            .unwrap_or(false);
        let file_id = val
            .pointer("/data/id")
            .or_else(|| val.pointer("/data/file_id"))
            .and_then(|v| v.as_str())
            .map(str::to_owned);
        if !rapid {
            let upload_url = val
                .pointer("/data/upload_url")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            if upload_url.is_empty() {
                return Err(HexError::upstream(
                    "guangya non-rapid upload missing data.upload_url",
                ));
            }
            self.http
                .put(upload_url)
                .body(data)
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?
                .error_for_status()
                .map_err(|e| HexError::upstream(format!("guangya upload PUT failed: {e}")))?;
        }
        Ok(UploadOutcome {
            rapid,
            file_name: remote_name.to_owned(),
            file_size: size,
            sha1: String::new(),
            remote_dir_id: remote_dir_id.to_owned(),
            pick_code: file_id,
        })
    }

    async fn list_changes(&self, _offset: usize, _limit: usize) -> Result<Vec<BehaviorEvent>> {
        Ok(vec![])
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        Ok(SpaceInfo::default())
    }
}
