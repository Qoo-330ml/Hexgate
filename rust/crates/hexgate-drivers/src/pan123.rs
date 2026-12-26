use std::collections::{HashMap, VecDeque};
use std::path::Path;
use std::sync::RwLock;

use async_trait::async_trait;
use hexgate_core::{
    normalize_cloud_path, BehaviorEvent, DownloadInfo, HexError, Result, SpaceInfo, StorageDriver,
    UploadOutcome, VfsFile, VfsKind,
};
use md5::{Digest as _, Md5};
use serde_json::{json, Value};

const PAN123_API: &str = "https://open-api.123pan.com";

/// 123云盘 Open API v1/v2 driver (with client_id/client_secret token management & MD5 rapid upload).
pub struct Pan123Driver {
    name: String,
    client_id: String,
    client_secret: String,
    access_token: RwLock<String>,
    http: reqwest::Client,
}

impl Pan123Driver {
    pub fn new(
        name: impl Into<String>,
        client_id: impl Into<String>,
        client_secret: impl Into<String>,
        access_token: impl Into<String>,
    ) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        Self {
            name: name.into(),
            client_id: client_id.into(),
            client_secret: client_secret.into(),
            access_token: RwLock::new(access_token.into()),
            http,
        }
    }

    fn can_refresh(&self) -> bool {
        !self.client_id.trim().is_empty() && !self.client_secret.trim().is_empty()
    }

    async fn refresh_token(&self) -> Result<String> {
        if !self.can_refresh() {
            return Err(HexError::Auth(
                "123pan missing client_id/client_secret for token refresh".into(),
            ));
        }
        let val: Value = self
            .http
            .post(format!("{PAN123_API}/api/v1/access_token"))
            .header("Platform", "open_platform")
            .json(&json!({ "clientID": self.client_id, "clientSecret": self.client_secret }))
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::Auth(format!("123pan access_token HTTP error: {e}")))?
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;
        let tok = val
            .pointer("/data/accessToken")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned();
        if tok.is_empty() {
            return Err(HexError::Auth("123pan access_token failed".into()));
        }
        if let Ok(mut w) = self.access_token.write() {
            *w = tok.clone();
        }
        Ok(tok)
    }

    async fn ensure_token(&self) -> Result<String> {
        if let Ok(t) = self.access_token.read()
            && !t.is_empty()
        {
            return Ok(t.clone());
        }
        self.refresh_token().await
    }

    async fn api_get(&self, path: &str) -> Result<Value> {
        for attempt in 0..2 {
            let tok = self.ensure_token().await?;
            let resp = self
                .http
                .get(format!("{PAN123_API}{path}"))
                .header("Platform", "open_platform")
                .bearer_auth(tok)
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            let status = resp.status();
            let val: Value = resp
                .json()
                .await
                .map_err(|e| HexError::Parse(e.to_string()))?;
            let code = val.get("code").and_then(|v| v.as_i64()).unwrap_or(-1);
            if (status.as_u16() == 401 || code == 401) && attempt == 0 && self.can_refresh() {
                if let Ok(mut w) = self.access_token.write() {
                    w.clear();
                }
                self.refresh_token().await?;
                continue;
            }
            if !status.is_success() || code != 0 {
                return Err(HexError::upstream(format!(
                    "123pan error ({code}): {}",
                    val.get("message").and_then(|v| v.as_str()).unwrap_or("")
                )));
            }
            return Ok(val);
        }
        Err(HexError::Auth("123pan token refresh retry exhausted".into()))
    }

    async fn api_post(&self, path: &str, body: Value) -> Result<Value> {
        for attempt in 0..2 {
            let tok = self.ensure_token().await?;
            let resp = self
                .http
                .post(format!("{PAN123_API}{path}"))
                .header("Platform", "open_platform")
                .bearer_auth(tok)
                .json(&body)
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            let status = resp.status();
            let val: Value = resp
                .json()
                .await
                .map_err(|e| HexError::Parse(e.to_string()))?;
            let code = val.get("code").and_then(|v| v.as_i64()).unwrap_or(-1);
            if (status.as_u16() == 401 || code == 401) && attempt == 0 && self.can_refresh() {
                if let Ok(mut w) = self.access_token.write() {
                    w.clear();
                }
                self.refresh_token().await?;
                continue;
            }
            if !status.is_success() || code != 0 {
                return Err(HexError::upstream(format!(
                    "123pan error ({code}): {}",
                    val.get("message").and_then(|v| v.as_str()).unwrap_or("")
                )));
            }
            return Ok(val);
        }
        Err(HexError::Auth("123pan token refresh retry exhausted".into()))
    }
}

#[async_trait]
impl StorageDriver for Pan123Driver {
    fn kind(&self) -> VfsKind {
        VfsKind::Pan123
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
        let mut cur_path = String::new();
        for seg in norm.trim_start_matches('/').split('/').filter(|s| !s.is_empty()) {
            cur_path.push('/');
            cur_path.push_str(seg);
            let entries = self.list_dir(&cur_id).await?;
            let found = entries
                .into_iter()
                .find(|e| e.is_dir && e.name == seg)
                .ok_or_else(|| HexError::NotFound(format!("123pan dir not found: {cur_path}")))?;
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
        let mut out = Vec::new();
        let mut last_file_id: i64 = 0;
        loop {
            let mut q = format!("/api/v2/file/list?parentFileId={dir_id}&limit=100");
            if last_file_id > 0 {
                q.push_str(&format!("&lastFileId={last_file_id}"));
            }
            let val = self.api_get(&q).await?;
            if let Some(arr) = val.pointer("/data/fileList").and_then(|v| v.as_array()) {
                for item in arr {
                    if item.get("trashed").and_then(|v| v.as_i64()).unwrap_or(0) != 0 {
                        continue;
                    }
                    let id = item.get("fileId").and_then(|v| v.as_i64()).unwrap_or(0).to_string();
                    let name = item.get("filename").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                    let is_dir = item.get("type").and_then(|v| v.as_i64()).unwrap_or(0) == 1;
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
            let next_id = val.pointer("/data/lastFileId").and_then(|v| v.as_i64()).unwrap_or(-1);
            if next_id <= 0 || next_id == last_file_id {
                break;
            }
            last_file_id = next_id;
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
            .api_get(&format!("/api/v1/direct-link/url?fileID={pick_code}"))
            .await?;
        let url = val
            .pointer("/data/url")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned();
        if url.is_empty() {
            return Err(HexError::NotFound("123pan direct link empty".into()));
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
        let pid = parent_id.parse::<i64>().unwrap_or(0);
        let val = self
            .api_post("/upload/v1/file/mkdir", json!({ "name": name, "parentID": pid }))
            .await?;
        Ok(val
            .pointer("/data/dirID")
            .and_then(|v| v.as_i64())
            .unwrap_or(0)
            .to_string())
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let ids: Vec<i64> = file_ids.iter().filter_map(|s| s.parse().ok()).collect();
        let dst = dst_dir_id.parse::<i64>().unwrap_or(0);
        self.api_post("/api/v1/file/move", json!({ "fileIDs": ids, "toParentFileID": dst }))
            .await?;
        Ok(())
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        let list: Vec<String> = renames
            .iter()
            .map(|(id, name)| format!("{id}|{name}"))
            .collect();
        self.api_post("/api/v1/file/rename", json!({ "renameList": list }))
            .await?;
        Ok(())
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        let ids: Vec<i64> = file_ids.iter().filter_map(|s| s.parse().ok()).collect();
        self.api_post("/api/v1/file/trash", json!({ "fileIDs": ids }))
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
        let etag = hex::encode(Md5::digest(&data));
        let pid = remote_dir_id.parse::<i64>().unwrap_or(0);
        let val = self
            .api_post(
                "/upload/v1/file/create",
                json!({
                    "parentFileID": pid,
                    "filename": remote_name,
                    "etag": etag,
                    "size": size
                }),
            )
            .await?;
        let reuse = val.pointer("/data/reuse").and_then(|v| v.as_bool()).unwrap_or(false);
        let mut file_id = val
            .pointer("/data/fileID")
            .and_then(|v| v.as_i64())
            .filter(|&i| i > 0)
            .map(|i| i.to_string());
        if !reuse {
            let preupload_id = val
                .pointer("/data/preuploadID")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            let slice_size = val
                .pointer("/data/sliceSize")
                .and_then(|v| v.as_u64())
                .unwrap_or(0) as usize;
            if preupload_id.is_empty() || slice_size == 0 {
                return Err(HexError::upstream(
                    "123pan non-rapid upload missing preuploadID/sliceSize",
                ));
            }
            for (idx, chunk) in data.chunks(slice_size).enumerate() {
                let slice_no = idx + 1;
                let url_val = self
                    .api_post(
                        "/upload/v1/file/get_upload_url",
                        json!({
                            "preuploadID": preupload_id,
                            "sliceNo": slice_no
                        }),
                    )
                    .await?;
                let presigned = url_val
                    .pointer("/data/presignedURL")
                    .and_then(|v| v.as_str())
                    .unwrap_or("");
                if presigned.is_empty() {
                    return Err(HexError::upstream(format!(
                        "123pan missing presignedURL for slice {slice_no}"
                    )));
                }
                self.http
                    .put(presigned)
                    .body(chunk.to_vec())
                    .send()
                    .await
                    .map_err(|e| HexError::Network(e.to_string()))?
                    .error_for_status()
                    .map_err(|e| HexError::upstream(format!("123pan slice PUT failed: {e}")))?;
            }
            let done_val = self
                .api_post(
                    "/upload/v1/file/upload_complete",
                    json!({ "preuploadID": preupload_id }),
                )
                .await?;
            file_id = done_val
                .pointer("/data/fileID")
                .and_then(|v| v.as_i64())
                .filter(|&i| i > 0)
                .map(|i| i.to_string())
                .or(file_id);
        }
        Ok(UploadOutcome {
            rapid: reuse,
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
        let val = self.api_get("/api/v1/user/info").await?;
        let total = val.pointer("/data/spacePermanent").and_then(|v| v.as_u64()).unwrap_or(0);
        let used = val.pointer("/data/spaceUsed").and_then(|v| v.as_u64()).unwrap_or(0);
        Ok(SpaceInfo {
            total_bytes: total,
            used_bytes: used,
            free_bytes: total.saturating_sub(used),
        })
    }
}
