use std::collections::HashMap;
use std::path::Path;

use async_trait::async_trait;
use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};

use crate::error::Result;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum VfsKind {
    P115,
    P115Open,
    Pan123,
    Alipan,
    Cloud189,
    Guangya,
    OpenList,
    WebDav,
    Local,
}

impl VfsKind {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::P115 => "115",
            Self::P115Open => "115open",
            Self::Pan123 => "123pan",
            Self::Alipan => "alipan",
            Self::Cloud189 => "cloud189",
            Self::Guangya => "guangyapan",
            Self::OpenList => "openlist",
            Self::WebDav => "webdav",
            Self::Local => "local",
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct VfsFile {
    pub id: String,
    pub parent_id: String,
    pub name: String,
    /// Full normalized cloud path (e.g. `/Movies/Demo.mkv`), populated by tree/path operations.
    #[serde(default)]
    pub path: String,
    pub size: i64,
    pub is_dir: bool,
    #[serde(default)]
    pub pick_code: String,
    #[serde(default)]
    pub sha1: String,
    #[serde(default)]
    pub thumb_url: String,
    #[serde(default)]
    pub modified_at: Option<DateTime<Utc>>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct DownloadInfo {
    pub url: String,
    pub file_name: String,
    pub file_size: i64,
    pub pick_code: String,
    #[serde(default)]
    pub headers: HashMap<String, String>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SpaceInfo {
    pub total_bytes: u64,
    pub used_bytes: u64,
    pub free_bytes: u64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BehaviorEvent {
    pub id: i64,
    pub event_type: i32,
    pub file_id: String,
    pub parent_id: String,
    pub file_name: String,
    pub pick_code: String,
    pub sha1: String,
    pub update_time: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct StreamRequest {
    pub path: String,
    pub pick_code: Option<String>,
    pub user_agent: String,
    pub client_ip: String,
    pub force_refresh: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct StreamResolution {
    pub url: String,
    pub file_name: String,
    pub pick_code: String,
    pub account_name: String,
    pub driver_type: String,
    pub cache_hit: bool,
    pub trace: String,
    #[serde(default)]
    pub headers: HashMap<String, String>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct UploadOutcome {
    pub rapid: bool,
    pub file_name: String,
    pub file_size: i64,
    pub sha1: String,
    pub remote_dir_id: String,
    pub pick_code: Option<String>,
}

/// Core storage driver abstraction shared across 115 and all future cloud drives.
#[async_trait]
pub trait StorageDriver: Send + Sync {
    fn kind(&self) -> VfsKind;
    fn account_name(&self) -> &str;

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile>;
    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>>;

    /// High-throughput flat tree scan returning files with full paths, PickCode, Size, and SHA1.
    /// `file_type = Some(4)` enables server-side video-only filtering on 115.
    async fn list_flat_tree(
        &self,
        dir_id: &str,
        root_path: &str,
        file_type: Option<u8>,
    ) -> Result<Vec<VfsFile>>;

    async fn resolve_download(&self, pick_code: &str, user_agent: &str) -> Result<DownloadInfo>;

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String>;
    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()>;
    async fn copy_files(&self, _dst_dir_id: &str, _file_ids: &[String]) -> Result<()> {
        Err(crate::HexError::Unsupported(
            "copy_files is not supported by this driver".into(),
        ))
    }
    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()>;
    async fn delete_files(&self, file_ids: &[String]) -> Result<()>;

    async fn receive_share(
        &self,
        _share_code: &str,
        _receive_code: &str,
        _target_dir_id: &str,
    ) -> Result<()> {
        Err(crate::HexError::Unsupported(
            "receive_share is not supported by this driver".into(),
        ))
    }

    async fn add_offline_download(&self, _url: &str, _target_dir_id: &str) -> Result<String> {
        Err(crate::HexError::Unsupported(
            "add_offline_download is not supported by this driver".into(),
        ))
    }

    async fn upload_file(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome>;

    async fn list_changes(&self, offset: usize, limit: usize) -> Result<Vec<BehaviorEvent>>;
    async fn space_info(&self) -> Result<SpaceInfo>;
}
