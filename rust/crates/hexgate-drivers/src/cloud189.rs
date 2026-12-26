use std::collections::{HashMap, VecDeque};
use std::path::Path;

use async_trait::async_trait;
use hexgate_core::{
    normalize_cloud_path, BehaviorEvent, DownloadInfo, HexError, Result, SpaceInfo, StorageDriver,
    UploadOutcome, VfsFile, VfsKind,
};
use serde_json::{json, Value};

const CLOUD189_API: &str = "https://cloud.189.cn/api/open/file";

/// 天翼云盘 (Cloud189) driver.
pub struct Cloud189Driver {
    name: String,
    cookie: String,
    http: reqwest::Client,
}

impl Cloud189Driver {
    pub fn new(name: impl Into<String>, cookie: impl Into<String>) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        Self {
            name: name.into(),
            cookie: cookie.into(),
            http,
        }
    }

    async fn api_get(&self, path: &str) -> Result<Value> {
        let resp = self
            .http
            .get(format!("{CLOUD189_API}{path}"))
            .header("Cookie", &self.cookie)
            .header("Accept", "application/json;charset=UTF-8")
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?;
        let val: Value = resp
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;
        Self::check_res_code(&val)?;
        Ok(val)
    }

    fn check_res_code(val: &Value) -> Result<()> {
        if val.get("res_code").and_then(|v| v.as_i64()).unwrap_or(0) != 0 {
            return Err(HexError::upstream(format!(
                "cloud189 error: {}",
                val.get("res_message").and_then(|v| v.as_str()).unwrap_or("")
            )));
        }
        Ok(())
    }

    async fn check_post_response(resp: reqwest::Response) -> Result<Value> {
        let resp = resp
            .error_for_status()
            .map_err(|e| HexError::upstream(format!("cloud189 HTTP error: {e}")))?;
        let text = resp
            .text()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        if text.trim().is_empty() {
            return Ok(Value::Null);
        }
        if let Ok(val) = serde_json::from_str::<Value>(&text) {
            Self::check_res_code(&val)?;
            return Ok(val);
        }
        Ok(Value::String(text))
    }
}

#[async_trait]
impl StorageDriver for Cloud189Driver {
    fn kind(&self) -> VfsKind {
        VfsKind::Cloud189
    }

    fn account_name(&self) -> &str {
        &self.name
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        let norm = normalize_cloud_path(path);
        if norm == "/" {
            return Ok(VfsFile {
                id: "-11".into(),
                name: "/".into(),
                path: "/".into(),
                is_dir: true,
                ..Default::default()
            });
        }
        let mut cur_id = "-11".to_owned();
        for seg in norm.trim_start_matches('/').split('/').filter(|s| !s.is_empty()) {
            let entries = self.list_dir(&cur_id).await?;
            let found = entries
                .into_iter()
                .find(|e| e.is_dir && e.name == seg)
                .ok_or_else(|| HexError::NotFound(format!("cloud189 dir not found: {seg}")))?;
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
        let fid = if dir_id.is_empty() || dir_id == "0" { "-11" } else { dir_id };
        let val = self
            .api_get(&format!(
                "/listFiles.action?folderId={fid}&pageNum=1&pageSize=200&mediaType=0&iconOption=5&orderBy=lastOpTime&descending=true"
            ))
            .await?;
        let mut out = Vec::new();
        if let Some(arr) = val.pointer("/fileListAO/folderList").and_then(|v| v.as_array()) {
            for item in arr {
                let id = item.get("id").and_then(|v| v.as_i64()).map(|n| n.to_string()).unwrap_or_default();
                let name = item.get("name").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                out.push(VfsFile {
                    id: id.clone(),
                    parent_id: fid.to_owned(),
                    name,
                    path: String::new(),
                    size: 0,
                    is_dir: true,
                    pick_code: id,
                    ..Default::default()
                });
            }
        }
        if let Some(arr) = val.pointer("/fileListAO/fileList").and_then(|v| v.as_array()) {
            for item in arr {
                let id = item.get("id").and_then(|v| v.as_i64()).map(|n| n.to_string()).unwrap_or_default();
                let name = item.get("name").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                let size = item.get("size").and_then(|v| v.as_i64()).unwrap_or(0);
                out.push(VfsFile {
                    id: id.clone(),
                    parent_id: fid.to_owned(),
                    name,
                    path: String::new(),
                    size,
                    is_dir: false,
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
        let start = if dir_id.is_empty() || dir_id == "0" { "-11" } else { dir_id };
        let mut queue = VecDeque::from([(start.to_owned(), normalize_cloud_path(root_path))]);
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
            .api_get(&format!("/getFileDownloadUrl.action?fileId={pick_code}"))
            .await?;
        let url = val
            .get("fileDownloadUrl")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_owned();
        if url.is_empty() {
            return Err(HexError::NotFound("cloud189 download url empty".into()));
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
        let resp = self
            .http
            .post(format!("{CLOUD189_API}/createFolder.action"))
            .header("Cookie", &self.cookie)
            .form(&[("parentFolderId", parent_id), ("folderName", name)])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let val = Self::check_post_response(resp).await?;
        Ok(val
            .get("id")
            .and_then(|v| v.as_i64())
            .map(|n| n.to_string())
            .unwrap_or_default())
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let infos: Vec<Value> = file_ids
            .iter()
            .map(|id| json!({ "fileId": id, "isFolder": 0 }))
            .collect();
        let resp = self
            .http
            .post("https://cloud.189.cn/api/open/batch/createBatchTask.action")
            .header("Cookie", &self.cookie)
            .form(&[
                ("type", "MOVE"),
                ("targetFolderId", dst_dir_id),
                ("taskInfos", &serde_json::to_string(&infos).unwrap_or_default()),
            ])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        Self::check_post_response(resp).await?;
        Ok(())
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        for (fid, name) in renames {
            let resp = self
                .http
                .post(format!("{CLOUD189_API}/renameFile.action"))
                .header("Cookie", &self.cookie)
                .form(&[("fileId", fid.as_str()), ("destFileName", name.as_str())])
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?;
            Self::check_post_response(resp).await?;
        }
        Ok(())
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        let infos: Vec<Value> = file_ids
            .iter()
            .map(|id| json!({ "fileId": id, "isFolder": 0 }))
            .collect();
        let resp = self
            .http
            .post("https://cloud.189.cn/api/open/batch/createBatchTask.action")
            .header("Cookie", &self.cookie)
            .form(&[
                ("type", "DELETE"),
                ("taskInfos", &serde_json::to_string(&infos).unwrap_or_default()),
            ])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        Self::check_post_response(resp).await?;
        Ok(())
    }

    async fn upload_file(
        &self,
        _local_path: &Path,
        _remote_dir_id: &str,
        _remote_name: &str,
    ) -> Result<UploadOutcome> {
        Err(HexError::upstream(
            "cloud189 multipart upload requires RSA session token",
        ))
    }

    async fn list_changes(&self, _offset: usize, _limit: usize) -> Result<Vec<BehaviorEvent>> {
        Ok(vec![])
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        Ok(SpaceInfo::default())
    }
}
