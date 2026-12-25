use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;

use async_trait::async_trait;
use dashmap::DashMap;
use hexgate_core::budget::{AccountBudgetRegistry, ApiPacer, RequestPriority};
use hexgate_core::path_utils::{join_cloud_path, normalize_cloud_path};
use hexgate_core::vfs::{BehaviorEvent, DownloadInfo, SpaceInfo, StorageDriver, UploadOutcome, VfsFile, VfsKind};
use hexgate_core::{HexError, Result};

use crate::sdk::{DownFolderItem, MAX_DIR_PAGE_LIMIT, Pan115Client};

/// High-level 115 driver wrapping `Pan115Client` with:
/// - Lock-free `DashMap` path -> CID and dirID -> PickCode caches
/// - QPS pacer + daily budget & 405/429 risk cooldown enforcement
/// - Minimal-request flat tree scanner (`downfolders` + `show_dir=0&limit=1150`)
/// - Automatic Chrome -> Android fallback on download resolution
#[derive(Clone)]
pub struct Driver115 {
    account_name: String,
    quota_key: String,
    client: Pan115Client,
    budgets: AccountBudgetRegistry,
    api_pacer: ApiPacer,
    download_pacer: ApiPacer,
    dir_cache: Arc<DashMap<String, String>>,
    dir_pickcode_cache: Arc<DashMap<String, String>>,
}

impl Driver115 {
    pub fn new(
        account_name: impl Into<String>,
        cookie: &str,
        proxy: Option<&str>,
        budgets: AccountBudgetRegistry,
        api_qps: f64,
        download_qps: f64,
        daily_budget: u64,
    ) -> Result<Self> {
        let account_name = account_name.into();
        let client = Pan115Client::from_cookie(cookie, proxy)?;
        let quota_key = client
            .credential()
            .and_then(|c| c.numeric_user_id())
            .map(|id| format!("uid:{id}"))
            .unwrap_or_else(|| account_name.clone());

        budgets.register_alias(&account_name, &quota_key);
        if daily_budget > 0 {
            budgets.set_daily_budget(&quota_key, daily_budget);
        }

        let dir_cache = Arc::new(DashMap::new());
        dir_cache.insert("/".to_owned(), "0".to_owned());

        Ok(Self {
            account_name,
            quota_key,
            client,
            budgets,
            api_pacer: ApiPacer::new(api_qps),
            download_pacer: ApiPacer::new(download_qps),
            dir_cache,
            dir_pickcode_cache: Arc::new(DashMap::new()),
        })
    }

    pub fn client(&self) -> &Pan115Client {
        &self.client
    }

    pub fn quota_key(&self) -> &str {
        &self.quota_key
    }

    pub fn invalidate_caches(&self) {
        self.dir_cache.clear();
        self.dir_cache.insert("/".to_owned(), "0".to_owned());
        self.dir_pickcode_cache.clear();
    }

    async fn pace_and_charge(&self, priority: RequestPriority, is_download: bool) -> Result<()> {
        self.budgets.acquire(&self.quota_key, priority)?;
        if is_download {
            self.download_pacer.wait().await;
        } else {
            self.api_pacer.wait().await;
        }
        Ok(())
    }

    fn handle_upstream_error<T>(&self, res: Result<T>) -> Result<T> {
        if let Err(ref e) = res {
            if e.is_rate_limited_or_risk() {
                self.budgets.record_rate_limit(&self.quota_key);
            }
        }
        res
    }

    /// Ensure a nested cloud directory path exists, creating missing segments on demand.
    pub async fn ensure_dir_path(&self, cloud_path: &str) -> Result<String> {
        let norm = normalize_cloud_path(cloud_path);
        if let Some(cid) = self.dir_cache.get(&norm) {
            return Ok(cid.value().clone());
        }
        if let Ok(file) = self.get_dir_by_path(&norm).await {
            return Ok(file.id);
        }

        let mut current_path = String::from("/");
        let mut current_id = String::from("0");
        for seg in norm.trim_start_matches('/').split('/').filter(|s| !s.is_empty()) {
            let next_path = join_cloud_path(&current_path, seg);
            if let Some(cached) = self.dir_cache.get(&next_path) {
                current_id = cached.value().clone();
                current_path = next_path;
                continue;
            }
            if let Ok(found) = self.get_dir_by_path(&next_path).await {
                current_id = found.id;
                current_path = next_path;
                continue;
            }
            self.pace_and_charge(RequestPriority::Background, false).await?;
            let new_id = self.handle_upstream_error(self.client.mkdir(&current_id, seg).await)?;
            self.dir_cache.insert(next_path.clone(), new_id.clone());
            current_id = new_id;
            current_path = next_path;
        }
        Ok(current_id)
    }

    /// Build an O(N) local `cid -> full cloud path` resolver from `downfolders` items.
    pub fn build_dir_path_map(
        root_dir_id: &str,
        root_path: &str,
        folders: &[DownFolderItem],
    ) -> HashMap<String, String> {
        let norm_root = normalize_cloud_path(root_path);
        let mut by_id: HashMap<&str, (&str, &str)> = HashMap::with_capacity(folders.len());
        for f in folders {
            by_id.insert(f.fid.as_str(), (f.pid.as_str(), f.name.as_str()));
        }

        let mut resolved: HashMap<String, String> = HashMap::with_capacity(folders.len() + 1);
        resolved.insert(root_dir_id.to_owned(), norm_root.clone());

        for f in folders {
            if resolved.contains_key(&f.fid) {
                continue;
            }
            let mut chain: Vec<(&str, &str)> = Vec::new();
            let mut cursor = f.fid.as_str();
            let mut base = norm_root.clone();
            let mut depth = 0usize;

            while cursor != root_dir_id && depth < 128 {
                if let Some(existing) = resolved.get(cursor) {
                    base = existing.clone();
                    break;
                }
                let Some(&(pid, name)) = by_id.get(cursor) else {
                    break;
                };
                chain.push((cursor, name));
                if pid == cursor || pid.is_empty() {
                    break;
                }
                cursor = pid;
                depth += 1;
            }

            let mut acc = base;
            for (cid, name) in chain.into_iter().rev() {
                acc = join_cloud_path(&acc, name);
                resolved.insert(cid.to_owned(), acc.clone());
            }
        }
        resolved
    }

    pub async fn resolve_dir_pickcode(&self, dir_id: &str) -> Result<String> {
        if let Some(pc) = self.dir_pickcode_cache.get(dir_id) {
            return Ok(pc.value().clone());
        }
        self.pace_and_charge(RequestPriority::Background, false).await?;
        let st = self.handle_upstream_error(self.client.stat(dir_id).await)?;
        if !st.pick_code.is_empty() {
            self.dir_pickcode_cache
                .insert(dir_id.to_owned(), st.pick_code.clone());
        }
        Ok(st.pick_code)
    }
}

#[async_trait]
impl StorageDriver for Driver115 {
    fn kind(&self) -> VfsKind {
        VfsKind::P115
    }

    fn account_name(&self) -> &str {
        &self.account_name
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        let norm = normalize_cloud_path(path);
        if let Some(cached) = self.dir_cache.get(&norm) {
            return Ok(VfsFile {
                id: cached.value().clone(),
                name: norm.rsplit('/').next().unwrap_or_default().to_owned(),
                path: norm,
                is_dir: true,
                ..Default::default()
            });
        }
        self.pace_and_charge(RequestPriority::Foreground, false).await?;
        let cid = self.handle_upstream_error(self.client.dir_name_to_cid(&norm).await)?;
        self.dir_cache.insert(norm.clone(), cid.clone());
        Ok(VfsFile {
            id: cid,
            name: norm.rsplit('/').next().unwrap_or_default().to_owned(),
            path: norm,
            is_dir: true,
            ..Default::default()
        })
    }

    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        let mut all = Vec::new();
        let mut offset = 0usize;
        loop {
            self.pace_and_charge(RequestPriority::Background, false).await?;
            let (page, total) = self.handle_upstream_error(
                self.client
                    .list_page(dir_id, offset, MAX_DIR_PAGE_LIMIT, true, None)
                    .await,
            )?;
            let count = page.len();
            all.extend(page);
            offset += count.max(MAX_DIR_PAGE_LIMIT);
            if count == 0 || all.len() >= total {
                break;
            }
        }
        Ok(all)
    }

    /// Optimal minimal-request flat scan:
    /// 1) `downfolders` (5000/page) -> local O(N) `cid -> full path` map
    /// 2) `/files?show_dir=0&limit=1150(&type=4)` -> all descendant files with full metadata
    async fn list_flat_tree(
        &self,
        dir_id: &str,
        root_path: &str,
        file_type: Option<u8>,
    ) -> Result<Vec<VfsFile>> {
        let norm_root = normalize_cloud_path(root_path);
        let dir_pickcode = if dir_id == "0" {
            String::new()
        } else {
            self.resolve_dir_pickcode(dir_id).await.unwrap_or_default()
        };

        let folders = if !dir_pickcode.is_empty() {
            self.pace_and_charge(RequestPriority::Background, false).await?;
            self.handle_upstream_error(self.client.download_dir_folders(&dir_pickcode).await)
                .unwrap_or_default()
        } else {
            Vec::new()
        };

        let dir_map = Self::build_dir_path_map(dir_id, &norm_root, &folders);

        let mut all_files = Vec::new();
        let mut offset = 0usize;
        loop {
            self.pace_and_charge(RequestPriority::Background, false).await?;
            let (page, total) = self.handle_upstream_error(
                self.client
                    .list_page(dir_id, offset, MAX_DIR_PAGE_LIMIT, false, file_type)
                    .await,
            )?;
            let raw_count = page.len();
            for mut f in page {
                if f.is_dir {
                    continue;
                }
                let parent_path = dir_map
                    .get(&f.parent_id)
                    .map(String::as_str)
                    .unwrap_or(norm_root.as_str());
                f.path = join_cloud_path(parent_path, &f.name);
                all_files.push(f);
            }
            if raw_count == 0 {
                break;
            }
            offset += raw_count;
            if offset >= total {
                break;
            }
        }
        Ok(all_files)
    }

    async fn resolve_download(&self, pick_code: &str, user_agent: &str) -> Result<DownloadInfo> {
        self.pace_and_charge(RequestPriority::Foreground, true).await?;
        match self.client.download_with_ua(pick_code, user_agent).await {
            Ok(info) => Ok(info),
            Err(primary_err) => {
                if primary_err.is_rate_limited_or_risk() {
                    self.budgets.record_rate_limit(&self.quota_key);
                }
                if primary_err.is_auth() {
                    return Err(primary_err);
                }
                // Automatic Android API fallback matching Hexgate's `download_fallback.go`
                self.pace_and_charge(RequestPriority::Foreground, true).await?;
                self.handle_upstream_error(
                    self.client
                        .download_with_ua_android(pick_code, user_agent)
                        .await,
                )
                .map_err(|fallback_err| {
                    HexError::Other(format!(
                        "chrome downurl failed ({primary_err}); android fallback failed ({fallback_err})"
                    ))
                })
            }
        }
    }

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        self.handle_upstream_error(self.client.mkdir(parent_id, name).await)
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        self.handle_upstream_error(self.client.move_files(dst_dir_id, file_ids).await)
    }

    async fn copy_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        self.handle_upstream_error(self.client.copy_files(dst_dir_id, file_ids).await)
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        self.handle_upstream_error(self.client.batch_rename(renames).await)
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        self.handle_upstream_error(self.client.delete_files(file_ids).await)
    }

    async fn receive_share(
        &self,
        share_code: &str,
        receive_code: &str,
        target_dir_id: &str,
    ) -> Result<()> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        let items = self.handle_upstream_error(
            self.client
                .share_snap(share_code, receive_code, "0", 0, 200)
                .await,
        )?;
        let file_ids: Vec<String> = items.into_iter().map(|i| i.file_id).collect();
        if file_ids.is_empty() {
            return Err(HexError::NotFound(format!(
                "share {share_code} contains no files"
            )));
        }
        self.pace_and_charge(RequestPriority::Background, false).await?;
        self.handle_upstream_error(
            self.client
                .share_receive(share_code, receive_code, target_dir_id, &file_ids)
                .await,
        )
    }

    async fn add_offline_download(&self, url: &str, target_dir_id: &str) -> Result<String> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        let hashes = self.handle_upstream_error(
            self.client
                .add_offline_uris(&[url.to_owned()], target_dir_id)
                .await,
        )?;
        Ok(hashes.into_iter().next().unwrap_or_default())
    }

    async fn upload_file(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        self.handle_upstream_error(
            self.client
                .upload_local_file(local_path, remote_dir_id, remote_name)
                .await,
        )
    }

    async fn list_changes(&self, offset: usize, limit: usize) -> Result<Vec<BehaviorEvent>> {
        self.pace_and_charge(RequestPriority::Background, false).await?;
        self.handle_upstream_error(self.client.get_behavior_detail(offset, limit).await)
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        self.pace_and_charge(RequestPriority::Foreground, false).await?;
        self.handle_upstream_error(self.client.space_info().await)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resolves_nested_folder_hierarchy_in_linear_time() {
        let folders = vec![
            DownFolderItem {
                fid: "10".into(),
                pid: "1".into(),
                name: "Movies".into(),
            },
            DownFolderItem {
                fid: "20".into(),
                pid: "10".into(),
                name: "2025".into(),
            },
            DownFolderItem {
                fid: "30".into(),
                pid: "20".into(),
                name: "Sci-Fi".into(),
            },
        ];
        let map = Driver115::build_dir_path_map("1", "/媒体库", &folders);
        assert_eq!(map.get("1").map(String::as_str), Some("/媒体库"));
        assert_eq!(map.get("10").map(String::as_str), Some("/媒体库/Movies"));
        assert_eq!(map.get("30").map(String::as_str), Some("/媒体库/Movies/2025/Sci-Fi"));
    }
}
