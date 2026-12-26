use std::collections::HashMap;
use std::future::Future;
use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, Instant};

use async_trait::async_trait;
use dashmap::DashMap;
use hexgate_core::budget::{AccountBudgetRegistry, ApiPacer, RequestPriority};
use hexgate_core::path_utils::{join_cloud_path, normalize_cloud_path};
use hexgate_core::vfs::{BehaviorEvent, DownloadInfo, SpaceInfo, StorageDriver, UploadOutcome, VfsFile, VfsKind};
use hexgate_core::{pick_code_to_id_string, HexError, Result};
use parking_lot::Mutex;

use crate::sdk::{DownFolderItem, Pan115Client, UploadInitResult, MAX_DIR_PAGE_LIMIT};

const ANDROID_FALLBACK_FAILURE_THRESHOLD: u32 = 3;
const ANDROID_FALLBACK_COOLDOWN: Duration = Duration::from_secs(60);

#[derive(Debug, Clone, Copy)]
struct AndroidAttempt {
    probe: bool,
    prev_open_until: Option<Instant>,
    prev_failures: u32,
    probe_open_until: Option<Instant>,
}

/// Per-account circuit breaker for the 115 Android download endpoint
/// (1:1 port of Go `drivers/115/internal/p115/download_fallback.go`).
#[derive(Debug, Default)]
pub struct AndroidApiHealth {
    state: Mutex<AndroidHealthState>,
}

#[derive(Debug, Default)]
struct AndroidHealthState {
    failures: u32,
    open_until: Option<Instant>,
}

impl AndroidApiHealth {
    fn allow_android(&self, now: Instant) -> (AndroidAttempt, bool) {
        let mut st = self.state.lock();
        let Some(open_until) = st.open_until else {
            return (
                AndroidAttempt {
                    probe: false,
                    prev_open_until: None,
                    prev_failures: st.failures,
                    probe_open_until: None,
                },
                true,
            );
        };
        if now < open_until {
            return (
                AndroidAttempt {
                    probe: false,
                    prev_open_until: Some(open_until),
                    prev_failures: st.failures,
                    probe_open_until: None,
                },
                false,
            );
        }
        // Cooldown elapsed: temporarily extend window so only one half-open probe runs.
        let probe_until = now + ANDROID_FALLBACK_COOLDOWN;
        let attempt = AndroidAttempt {
            probe: true,
            prev_open_until: Some(open_until),
            prev_failures: st.failures,
            probe_open_until: Some(probe_until),
        };
        st.open_until = Some(probe_until);
        (attempt, true)
    }

    fn rollback_probe(&self, attempt: AndroidAttempt) {
        if !attempt.probe {
            return;
        }
        let mut st = self.state.lock();
        if st.open_until == attempt.probe_open_until && st.failures == attempt.prev_failures {
            st.open_until = attempt.prev_open_until;
        }
    }

    fn record_success(&self) -> bool {
        let mut st = self.state.lock();
        let recovered = st.open_until.is_some();
        st.failures = 0;
        st.open_until = None;
        recovered
    }

    fn record_failure(&self, now: Instant) -> bool {
        let mut st = self.state.lock();
        st.failures = st.failures.saturating_add(1);
        if st.failures >= ANDROID_FALLBACK_FAILURE_THRESHOLD {
            st.open_until = Some(now + ANDROID_FALLBACK_COOLDOWN);
            return true;
        }
        false
    }

    pub fn is_circuit_open(&self, now: Instant) -> bool {
        let st = self.state.lock();
        st.open_until.is_some_and(|until| now < until)
    }
}

pub fn is_115_security_or_rate_limit(err: &HexError) -> bool {
    if err.is_rate_limited_or_risk()
        || matches!(
            err,
            HexError::RateLimitCooldown { .. } | HexError::DailyBudgetExceeded { .. }
        )
    {
        return true;
    }
    let msg = err.to_string();
    let lower = msg.to_ascii_lowercase();
    msg.contains("访问的URL可能对网站造成安全威胁")
        || msg.contains("访问被阻断")
        || lower.contains("risk blocked")
        || msg.contains("请求过于频繁")
        || msg.contains("频率限制")
        || msg.contains("限流")
        || lower.contains("rate limit")
        || lower.contains("too many requests")
}

/// Errors that will fail identically on Chrome (credential invalidation, deleted/missing file,
/// directory download) — never fallback to Chrome and never trip the Android circuit breaker.
pub fn is_115_account_or_file_fatal(err: &HexError) -> bool {
    if matches!(err, HexError::InvalidInput(_)) {
        return true;
    }
    let msg = err.to_string();
    let lower = msg.to_ascii_lowercase();
    if matches!(err, HexError::NotFound(_)) {
        // Empty URL returned by Android endpoint is degradable; missing/deleted file is fatal.
        return !lower.contains("android download url empty")
            && !lower.contains("missing encrypted data");
    }
    if matches!(err, HexError::Auth(_)) {
        // Explicit fatal login/session errors (99 / 990001 / bad cookie) do not fallback;
        // broad HTTP 401/403 cookie-uncertain hints may still work on Chrome without tripping breaker.
        return !is_115_cookie_uncertain(err);
    }
    if let HexError::Upstream { code, .. } = err
        && matches!(code, 99 | 990001 | 50003 | 50028)
    {
        return true;
    }
    msg.contains("凭据失效")
        || msg.contains("未登录")
        || msg.contains("请重新登录")
        || msg.contains("文件不存在")
        || lower.contains("bad cookie")
        || lower.contains("credential invalid")
        || lower.contains("session exited")
        || lower.contains("pick_code not exist")
        || lower.contains("download directory")
}

/// Broad cookie/401/403 error that may be endpoint-specific: allow Chrome fallback,
/// but do NOT count against Android circuit breaker health.
pub fn is_115_cookie_uncertain(err: &HexError) -> bool {
    let msg = err.to_string();
    let lower = msg.to_ascii_lowercase();
    let is_fatal_session = msg.contains("990001")
        || msg.contains("凭据失效")
        || msg.contains("未登录")
        || msg.contains("请重新登录")
        || lower.contains("bad cookie")
        || lower.contains("credential invalid")
        || lower.contains("session exited");
    if is_fatal_session {
        return false;
    }
    matches!(err, HexError::Auth(_))
        && (lower.contains("cookie") || lower.contains("401") || lower.contains("403"))
}

/// High-level 115 driver wrapping `Pan115Client` with:
/// - Lock-free `DashMap` path -> CID and dirID -> PickCode caches
/// - QPS pacer + daily budget & 405/429 risk cooldown enforcement
/// - Minimal-request flat tree scanner (`downfolders` + `show_dir=0&limit=1150`)
/// - Android-primary -> Chrome-fallback download resolution with 60s circuit breaker & risk guard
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
    android_health: Arc<AndroidApiHealth>,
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
            android_health: Arc::new(AndroidApiHealth::default()),
        })
    }

    pub fn android_health(&self) -> &AndroidApiHealth {
        &self.android_health
    }

    /// Fetch full file metadata (including `size` and `sha1`) from a 115 pick_code via `pick_code_to_id`.
    pub async fn get_file_info_by_pick_code(&self, pick_code: &str) -> Result<VfsFile> {
        let fid = pick_code_to_id_string(pick_code)
            .ok_or_else(|| HexError::InvalidInput(format!("invalid 115 pick_code: {pick_code}")))?;
        self.pace_and_charge(RequestPriority::Foreground, false).await?;
        let mut file = self.handle_upstream_error(self.client.get_file_stat(&fid).await)?;
        if file.pick_code.is_empty() {
            file.pick_code = pick_code.to_owned();
        }
        Ok(file)
    }

    /// Single-shot rapid upload attempt with explicit range-challenge `(sign_key, sign_val)`.
    pub async fn rapid_upload_single(
        &self,
        file_size: u64,
        file_name: &str,
        dir_id: &str,
        sha1_hex: &str,
        sign_key: &str,
        sign_val: &str,
    ) -> Result<UploadInitResult> {
        self.pace_and_charge(RequestPriority::Foreground, false).await?;
        self.handle_upstream_error(
            self.client
                .rapid_upload_init_single(file_size, file_name, dir_id, sha1_hex, sign_key, sign_val)
                .await,
        )
    }

    /// Core Android-primary -> Chrome-fallback download resolver with 60s circuit breaker
    /// and strict non-fallback guards for risk/rate-limit/fatal account or file errors.
    pub async fn fetch_download_with_fallback<FA, FutA, FC, FutC>(
        health: &AndroidApiHealth,
        now: Instant,
        android_fetch: FA,
        chrome_fetch: FC,
    ) -> Result<DownloadInfo>
    where
        FA: FnOnce() -> FutA,
        FutA: Future<Output = Result<DownloadInfo>>,
        FC: FnOnce() -> FutC,
        FutC: Future<Output = Result<DownloadInfo>>,
    {
        let (attempt, allowed) = health.allow_android(now);
        if !allowed {
            return chrome_fetch().await;
        }

        // Cancel-safe guard: if android_fetch is dropped/cancelled mid-probe, rollback probe state immediately.
        struct ProbeGuard<'a> {
            health: &'a AndroidApiHealth,
            attempt: AndroidAttempt,
            disarmed: bool,
        }
        impl Drop for ProbeGuard<'_> {
            fn drop(&mut self) {
                if !self.disarmed {
                    self.health.rollback_probe(self.attempt);
                }
            }
        }
        let mut probe_guard = ProbeGuard {
            health,
            attempt,
            disarmed: false,
        };

        match android_fetch().await {
            Ok(info) if !info.url.trim().is_empty() => {
                probe_guard.disarmed = true;
                health.record_success();
                Ok(info)
            }
            Ok(_) => {
                probe_guard.disarmed = true;
                health.record_failure(now);
                chrome_fetch().await
            }
            Err(android_err) => {
                probe_guard.disarmed = true;
                if is_115_security_or_rate_limit(&android_err)
                    || is_115_account_or_file_fatal(&android_err)
                {
                    health.rollback_probe(attempt);
                    return Err(android_err);
                }
                if is_115_cookie_uncertain(&android_err) {
                    health.rollback_probe(attempt);
                } else {
                    health.record_failure(now);
                }
                chrome_fetch().await.map_err(|chrome_err| {
                    HexError::Other(format!(
                        "android downurl failed ({android_err}); chrome fallback failed ({chrome_err})"
                    ))
                })
            }
        }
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
        if let Err(ref e) = res
            && e.is_rate_limited_or_risk() {
                self.budgets.record_rate_limit(&self.quota_key);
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
            if count == 0 || all.len() >= total {
                break;
            }
            offset += count;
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
        let folders = if dir_id == "0" {
            // Root directory ("0") has no single pick_code for downfolders; enumerate top-level
            // subdirectories and stitch their downfolders trees so nested paths are never lost.
            let top_entries = self.list_dir("0").await?;
            let mut combined = Vec::new();
            for entry in top_entries.into_iter().filter(|e| e.is_dir) {
                combined.push(DownFolderItem {
                    fid: entry.id.clone(),
                    pid: "0".to_owned(),
                    name: entry.name.clone(),
                });
                let sub_pc = if !entry.pick_code.is_empty() {
                    entry.pick_code
                } else {
                    self.resolve_dir_pickcode(&entry.id).await?
                };
                if !sub_pc.is_empty() {
                    self.pace_and_charge(RequestPriority::Background, false).await?;
                    let sub_folders = self.handle_upstream_error(
                        self.client.download_dir_folders(&sub_pc).await,
                    )?;
                    combined.extend(sub_folders);
                }
            }
            combined
        } else {
            // Never silently degrade to empty folder map on error: missing subfolders would
            // flatten all child paths to root and trigger catastrophic STRM orphan deletion.
            let dir_pickcode = self.resolve_dir_pickcode(dir_id).await?;
            if dir_pickcode.is_empty() {
                return Err(HexError::Upstream {
                    code: -1,
                    message: format!("115 directory {dir_id} returned empty pick_code for downfolders"),
                });
            }
            self.pace_and_charge(RequestPriority::Background, false).await?;
            self.handle_upstream_error(self.client.download_dir_folders(&dir_pickcode).await)?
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
        let now = Instant::now();
        // Note: both branches already invoke `self.handle_upstream_error` which records
        // rate-limit/risk cooldown once; do not double-charge cooldown at the outer layer.
        Self::fetch_download_with_fallback(
            &self.android_health,
            now,
            || async {
                self.pace_and_charge(RequestPriority::Foreground, true).await?;
                self.handle_upstream_error(
                    self.client
                        .download_with_ua_android(pick_code, user_agent)
                        .await,
                )
            },
            || async {
                self.pace_and_charge(RequestPriority::Foreground, true).await?;
                self.handle_upstream_error(self.client.download_with_ua(pick_code, user_agent).await)
            },
        )
        .await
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

    fn ok_download(url: &str) -> DownloadInfo {
        DownloadInfo {
            url: url.to_owned(),
            file_name: "movie.mkv".into(),
            file_size: 1024,
            pick_code: "pc1".into(),
            headers: HashMap::new(),
        }
    }

    #[tokio::test]
    async fn download_uses_android_primary_without_hitting_chrome() {
        let health = AndroidApiHealth::default();
        let chrome_calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let cc = chrome_calls.clone();

        let res = Driver115::fetch_download_with_fallback(
            &health,
            Instant::now(),
            || async { Ok(ok_download("https://cdn.example/android.mkv")) },
            || async move {
                cc.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                Ok(ok_download("https://cdn.example/chrome.mkv"))
            },
        )
        .await
        .unwrap();

        assert_eq!(res.url, "https://cdn.example/android.mkv");
        assert_eq!(chrome_calls.load(std::sync::atomic::Ordering::SeqCst), 0);
    }

    #[tokio::test]
    async fn risk_rate_limit_and_fatal_errors_never_fallback_or_trip_circuit() {
        let health = AndroidApiHealth::default();
        let now = Instant::now();
        let fatal_cases = vec![
            HexError::RiskBlocked("访问被阻断".into()),
            HexError::RateLimited("请求过于频繁".into()),
            HexError::Auth("请重新登录 990001".into()),
            HexError::NotFound("file deleted".into()),
        ];

        for err in fatal_cases {
            let chrome_calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
            let cc = chrome_calls.clone();
            let out = Driver115::fetch_download_with_fallback(
                &health,
                now,
                || async { Err(err) },
                || async move {
                    cc.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                    Ok(ok_download("https://cdn.example/should-not-run.mkv"))
                },
            )
            .await;
            assert!(out.is_err());
            assert_eq!(chrome_calls.load(std::sync::atomic::Ordering::SeqCst), 0);
            assert!(!health.is_circuit_open(now));
        }
    }

    #[tokio::test]
    async fn circuit_trips_after_three_failures_and_half_open_probe_rolls_back_on_risk() {
        let health = AndroidApiHealth::default();
        let t0 = Instant::now();

        for _ in 0..3 {
            let res = Driver115::fetch_download_with_fallback(
                &health,
                t0,
                || async { Err(HexError::Network("timeout".into())) },
                || async { Ok(ok_download("https://cdn.example/chrome.mkv")) },
            )
            .await
            .unwrap();
            assert_eq!(res.url, "https://cdn.example/chrome.mkv");
        }
        assert!(health.is_circuit_open(t0));

        // While open, Android must be skipped completely.
        let android_calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let ac = android_calls.clone();
        let _ = Driver115::fetch_download_with_fallback(
            &health,
            t0 + Duration::from_secs(10),
            || async move {
                ac.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                Ok(ok_download("https://cdn.example/android.mkv"))
            },
            || async { Ok(ok_download("https://cdn.example/chrome.mkv")) },
        )
        .await
        .unwrap();
        assert_eq!(android_calls.load(std::sync::atomic::Ordering::SeqCst), 0);

        // After cooldown, probe interrupted by rate-limit must roll back without locking another 60s.
        let t_probe = t0 + ANDROID_FALLBACK_COOLDOWN + Duration::from_secs(1);
        let err = Driver115::fetch_download_with_fallback(
            &health,
            t_probe,
            || async { Err(HexError::RateLimited("too many requests".into())) },
            || async { Ok(ok_download("https://cdn.example/chrome.mkv")) },
        )
        .await;
        assert!(err.is_err());
        assert!(!health.is_circuit_open(t_probe));

        // Next probe succeeds and closes circuit cleanly.
        let ok = Driver115::fetch_download_with_fallback(
            &health,
            t_probe,
            || async { Ok(ok_download("https://cdn.example/android-back.mkv")) },
            || async { Ok(ok_download("https://cdn.example/chrome.mkv")) },
        )
        .await
        .unwrap();
        assert_eq!(ok.url, "https://cdn.example/android-back.mkv");
        assert!(!health.is_circuit_open(t_probe));
    }
}
