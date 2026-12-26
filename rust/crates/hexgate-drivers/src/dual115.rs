use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;

use async_trait::async_trait;
use hexgate_core::{
    BehaviorEvent, DownloadInfo, RequestPriority, Result, SpaceInfo, StorageDriver, UploadOutcome,
    VfsFile, VfsKind,
};
use hexgate_p115::{Driver115, Open115Client};

/// Dual-mode 115 driver combining Cookie `Driver115` (high-throughput flat scan, rapid upload,
/// behavior incremental sync) with optional 115 Open Platform client (OAuth2 + cloud M3U8).
pub struct DualDriver115 {
    cookie_driver: Arc<Driver115>,
    open_client: Option<Arc<Open115Client>>,
}

impl DualDriver115 {
    pub fn new(cookie_driver: Arc<Driver115>, open_client: Option<Arc<Open115Client>>) -> Self {
        Self {
            cookie_driver,
            open_client,
        }
    }

    pub fn open_client(&self) -> Option<&Arc<Open115Client>> {
        self.open_client.as_ref()
    }

    /// Resolve cloud M3U8 transcode streams via 115 Open Platform when available (zero local FFmpeg!).
    pub async fn resolve_cloud_hls(&self, pick_code: &str) -> Result<Option<serde_json::Value>> {
        let Some(open) = &self.open_client else {
            return Ok(None);
        };
        let info = open.video_play(pick_code).await?;
        Ok(Some(serde_json::to_value(info).unwrap_or_default()))
    }
}

#[async_trait]
impl StorageDriver for DualDriver115 {
    fn kind(&self) -> VfsKind {
        VfsKind::P115
    }

    fn account_name(&self) -> &str {
        self.cookie_driver.account_name()
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        self.cookie_driver.get_dir_by_path(path).await
    }

    async fn get_dir_by_path_with_priority(
        &self,
        path: &str,
        priority: RequestPriority,
    ) -> Result<VfsFile> {
        self.cookie_driver
            .get_dir_by_path_with_priority(path, priority)
            .await
    }

    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        self.cookie_driver.list_dir(dir_id).await
    }

    async fn search_file_in_dir(&self, parent_dir_id: &str, name: &str) -> Result<Option<VfsFile>> {
        self.cookie_driver
            .search_file_in_dir(parent_dir_id, name)
            .await
    }

    async fn list_flat_tree(
        &self,
        dir_id: &str,
        root_path: &str,
        file_type: Option<u8>,
    ) -> Result<Vec<VfsFile>> {
        self.cookie_driver
            .list_flat_tree(dir_id, root_path, file_type)
            .await
    }

    async fn list_flat_tree_with_dirs(
        &self,
        dir_id: &str,
        root_path: &str,
        file_type: Option<u8>,
    ) -> Result<(Vec<VfsFile>, HashMap<String, String>)> {
        self.cookie_driver
            .list_flat_tree_with_dirs(dir_id, root_path, file_type)
            .await
    }

    async fn resolve_download(&self, pick_code: &str, user_agent: &str) -> Result<DownloadInfo> {
        self.cookie_driver.resolve_download(pick_code, user_agent).await
    }

    async fn resolve_download_with_priority(
        &self,
        pick_code: &str,
        user_agent: &str,
        priority: RequestPriority,
    ) -> Result<DownloadInfo> {
        self.cookie_driver
            .resolve_download_with_priority(pick_code, user_agent, priority)
            .await
    }

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        self.cookie_driver.mkdir(parent_id, name).await
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        self.cookie_driver.move_files(dst_dir_id, file_ids).await
    }

    async fn copy_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        self.cookie_driver.copy_files(dst_dir_id, file_ids).await
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        self.cookie_driver.batch_rename(renames).await
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        self.cookie_driver.delete_files(file_ids).await
    }

    async fn list_share_files(
        &self,
        share_code: &str,
        receive_code: &str,
        cid: &str,
    ) -> Result<Vec<VfsFile>> {
        self.cookie_driver
            .list_share_files(share_code, receive_code, cid)
            .await
    }

    async fn receive_share(
        &self,
        share_code: &str,
        receive_code: &str,
        target_dir_id: &str,
    ) -> Result<()> {
        self.cookie_driver
            .receive_share(share_code, receive_code, target_dir_id)
            .await
    }

    async fn receive_share_selective(
        &self,
        share_code: &str,
        receive_code: &str,
        target_dir_id: &str,
        file_ids: Option<&[String]>,
    ) -> Result<()> {
        self.cookie_driver
            .receive_share_selective(share_code, receive_code, target_dir_id, file_ids)
            .await
    }

    async fn add_offline_download(&self, url: &str, target_dir_id: &str) -> Result<String> {
        self.cookie_driver
            .add_offline_download(url, target_dir_id)
            .await
    }

    async fn add_offline_downloads(
        &self,
        urls: &[String],
        target_dir_id: &str,
    ) -> Result<Vec<String>> {
        self.cookie_driver
            .add_offline_downloads(urls, target_dir_id)
            .await
    }

    async fn upload_file(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        self.cookie_driver
            .upload_file(local_path, remote_dir_id, remote_name)
            .await
    }

    async fn list_changes(&self, offset: usize, limit: usize) -> Result<Vec<BehaviorEvent>> {
        self.cookie_driver.list_changes(offset, limit).await
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        self.cookie_driver.space_info().await
    }
}
