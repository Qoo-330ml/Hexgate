//! High/low-watermark space cleanup service for 115 guest/transfer accounts
//! (ported from Go `drivers/115/guest_cleanup.go`).
//!
//! Safety guarantees:
//! - Checks space usage first; makes 0 directory calls when below `high_watermark_pct`.
//! - Only deletes files inside explicitly configured transfer/coplay subdirectories;
//!   strictly rejects root (`"/"`, `""`, `"0"`) and path-traversal segments (`".."`).
//! - Deletes oldest files first in batches (`delete_batch_size`, default 100) until usage
//!   reaches `low_watermark_pct`, with optional recycle-bin emptying and `dry_run` preview mode.

use std::collections::HashSet;
use std::sync::Arc;

use async_trait::async_trait;
use hexgate_core::config::{CookieAccount, CookiesConfig};
use hexgate_core::path_utils::normalize_cloud_path;
use hexgate_core::vfs::{SpaceInfo, StorageDriver, VfsFile};
use hexgate_core::{HexError, Result};
use serde::{Deserialize, Serialize};
use tokio::sync::Mutex as AsyncMutex;

use crate::coplay::DEFAULT_COPLAY_COPY_DIR;
use crate::driver::Driver115;
use crate::instant_transfer::DEFAULT_INSTANT_TARGET_DIR;
use crate::pool::Pool115;

pub const DEFAULT_GUEST_CLEANUP_LOW_PCT: u32 = 70;
pub const DEFAULT_GUEST_CLEANUP_HIGH_PCT: u32 = 85;
pub const DEFAULT_GUEST_CLEANUP_BATCH_SIZE: usize = 100;

/// Configuration for guest account space cleanup.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct GuestCleanupConfig {
    pub enabled: bool,
    /// Trigger cleanup when `used_bytes >= total_bytes * high_watermark_pct / 100`.
    pub high_watermark_pct: u32,
    /// Stop deleting once estimated remaining `used_bytes <= total_bytes * low_watermark_pct / 100`.
    pub low_watermark_pct: u32,
    /// Explicitly allowed transfer/coplay directory paths (root `"/"` is always rejected).
    pub cleanup_dirs: Vec<String>,
    /// Batch size for `delete_files` (default 100).
    pub delete_batch_size: usize,
    /// Whether to permanently clear the recycle bin after deleting files.
    pub empty_recycle_bin: bool,
    /// Optional 115 recycle bin password (empty string if not set).
    pub recycle_password: String,
    /// Compute deletion plan without calling `delete_files` or `clean_recycle_bin`.
    pub dry_run: bool,
}

impl Default for GuestCleanupConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            high_watermark_pct: DEFAULT_GUEST_CLEANUP_HIGH_PCT,
            low_watermark_pct: DEFAULT_GUEST_CLEANUP_LOW_PCT,
            cleanup_dirs: vec![
                format!("/{DEFAULT_INSTANT_TARGET_DIR}"),
                format!("/{DEFAULT_COPLAY_COPY_DIR}"),
            ],
            delete_batch_size: DEFAULT_GUEST_CLEANUP_BATCH_SIZE,
            empty_recycle_bin: false,
            recycle_password: String::new(),
            dry_run: false,
        }
    }
}

impl GuestCleanupConfig {
    /// Build a cleanup config from `hexgate_core::config::{CookiesConfig, CookieAccount}`.
    pub fn from_cookie_account(cookies_cfg: &CookiesConfig, account: &CookieAccount) -> Self {
        let enabled = account.guest_cleanup_enabled || cookies_cfg.guest_cleanup_enabled;
        let low = if account.guest_cleanup_enabled && account.guest_cleanup_low > 0 {
            account.guest_cleanup_low
        } else if cookies_cfg.guest_cleanup_low_pct > 0 {
            cookies_cfg.guest_cleanup_low_pct
        } else {
            DEFAULT_GUEST_CLEANUP_LOW_PCT
        };
        let high = if account.guest_cleanup_enabled && account.guest_cleanup_high > 0 {
            account.guest_cleanup_high
        } else if cookies_cfg.guest_cleanup_high_pct > 0 {
            cookies_cfg.guest_cleanup_high_pct
        } else {
            DEFAULT_GUEST_CLEANUP_HIGH_PCT
        };

        let mut dirs = Vec::new();
        if !cookies_cfg.instant_transfer_dir.trim().is_empty() {
            dirs.push(normalize_cloud_path(&cookies_cfg.instant_transfer_dir));
        }
        if !cookies_cfg.coplay_copy_dir.trim().is_empty() {
            let coplay_dir = normalize_cloud_path(&cookies_cfg.coplay_copy_dir);
            if !dirs.iter().any(|d| d == &coplay_dir) {
                dirs.push(coplay_dir);
            }
        }
        if dirs.is_empty() {
            dirs = Self::default().cleanup_dirs;
        }

        Self {
            enabled,
            high_watermark_pct: high,
            low_watermark_pct: low,
            cleanup_dirs: dirs,
            delete_batch_size: DEFAULT_GUEST_CLEANUP_BATCH_SIZE,
            empty_recycle_bin: false,
            recycle_password: String::new(),
            dry_run: false,
        }
    }

    pub fn is_valid_watermarks(&self) -> bool {
        self.high_watermark_pct <= 100 && self.high_watermark_pct > self.low_watermark_pct
    }
}

/// Per-account cleanup result report.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct GuestCleanupAccountReport {
    pub account_name: String,
    pub account_key: String,
    pub triggered: bool,
    pub dry_run: bool,
    pub total_bytes: u64,
    pub used_bytes_before: u64,
    pub used_bytes_after_est: u64,
    pub used_pct_before: f64,
    pub high_watermark_pct: u32,
    pub low_watermark_pct: u32,
    pub target_used_bytes: u64,
    pub scanned_files: usize,
    pub deleted_files: usize,
    pub deleted_bytes: u64,
    pub deleted_file_ids: Vec<String>,
    pub batches_executed: usize,
    pub recycle_bin_cleaned: bool,
    pub skipped_unsafe_dirs: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub skipped_reason: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
}

/// Aggregated report across all evaluated guest accounts.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct GuestCleanupReport {
    pub accounts_checked: usize,
    pub accounts_triggered: usize,
    pub total_deleted_files: usize,
    pub total_deleted_bytes: u64,
    pub dry_run: bool,
    pub skipped_concurrent_run: bool,
    pub accounts: Vec<GuestCleanupAccountReport>,
}

/// Minimal storage operations required for guest space cleanup (implemented for `Driver115`,
/// mockable in unit tests).
#[async_trait]
pub trait GuestCleanupOperator: Send + Sync {
    fn account_name(&self) -> &str;
    fn account_key(&self) -> &str;
    async fn space_info(&self) -> Result<SpaceInfo>;
    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile>;
    async fn list_dir_files(&self, dir_id: &str) -> Result<Vec<VfsFile>>;
    async fn delete_files(&self, file_ids: &[String]) -> Result<()>;
    async fn clean_recycle_bin(&self, password: &str) -> Result<()>;
}

#[async_trait]
impl GuestCleanupOperator for Driver115 {
    fn account_name(&self) -> &str {
        StorageDriver::account_name(self)
    }

    fn account_key(&self) -> &str {
        self.quota_key()
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        StorageDriver::space_info(self).await
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        StorageDriver::get_dir_by_path(self, path).await
    }

    async fn list_dir_files(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        self.list_flat_files_in_dir(dir_id).await
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        StorageDriver::delete_files(self, file_ids).await
    }

    async fn clean_recycle_bin(&self, password: &str) -> Result<()> {
        self.rb_clean(password, &[]).await
    }
}

/// Strictly verify that `path` is a non-root transfer/coplay subdirectory (never `"/"`, `""`,
/// `"."`, `"0"`, or path traversal containing `".."`).
pub fn is_safe_cleanup_dir_path(path: &str) -> bool {
    let trimmed = path.trim();
    if trimmed.is_empty() || trimmed == "/" || trimmed == "." || trimmed == ".." || trimmed == "0" {
        return false;
    }
    let replaced = trimmed.replace('\\', "/");
    let raw_segments: Vec<&str> = replaced.split('/').filter(|s| !s.is_empty()).collect();
    if raw_segments.is_empty() {
        return false;
    }
    if raw_segments.iter().any(|s| *s == "." || *s == "..") {
        return false;
    }
    let norm = normalize_cloud_path(&replaced);
    norm != "/" && norm.len() > 1
}

/// Select the oldest non-directory files to delete until `used_bytes <= target_used_bytes`.
/// Ties on timestamp are broken deterministically by `file.id` ascending (Go `guestCleanupFiles` parity).
pub fn select_oldest_files_to_delete(
    files: &[VfsFile],
    used_bytes: u64,
    target_used_bytes: u64,
) -> Vec<VfsFile> {
    if used_bytes <= target_used_bytes {
        return Vec::new();
    }
    let mut candidates: Vec<VfsFile> = files
        .iter()
        .filter(|f| !f.is_dir && !f.id.trim().is_empty())
        .cloned()
        .collect();

    candidates.sort_by(|a, b| {
        let ta = a.modified_at.map(|dt| dt.timestamp()).unwrap_or(0);
        let tb = b.modified_at.map(|dt| dt.timestamp()).unwrap_or(0);
        ta.cmp(&tb).then_with(|| a.id.cmp(&b.id))
    });

    let mut remaining = used_bytes;
    let mut selected = Vec::new();
    for file in candidates {
        if remaining <= target_used_bytes {
            break;
        }
        let sz = file.size.max(0) as u64;
        selected.push(file);
        remaining = remaining.saturating_sub(sz);
    }
    selected
}

/// Space-based high/low watermark cleanup orchestrator for 115 guest accounts.
#[derive(Clone, Default)]
pub struct GuestCleanupService {
    run_lock: Arc<AsyncMutex<()>>,
}

impl GuestCleanupService {
    pub fn new() -> Self {
        Self::default()
    }

    /// Inspect a single guest account and clean its transfer/coplay directories down to the low
    /// watermark if current space usage meets or exceeds the high watermark.
    pub async fn cleanup_account<O: GuestCleanupOperator + ?Sized>(
        &self,
        op: &O,
        cfg: &GuestCleanupConfig,
    ) -> Result<GuestCleanupAccountReport> {
        let mut report = GuestCleanupAccountReport {
            account_name: op.account_name().to_owned(),
            account_key: op.account_key().to_owned(),
            dry_run: cfg.dry_run,
            high_watermark_pct: cfg.high_watermark_pct,
            low_watermark_pct: cfg.low_watermark_pct,
            ..Default::default()
        };

        if !cfg.enabled {
            report.skipped_reason = Some("cleanup disabled".into());
            return Ok(report);
        }
        if !cfg.is_valid_watermarks() {
            report.skipped_reason = Some(format!(
                "invalid watermarks: low={} high={}",
                cfg.low_watermark_pct, cfg.high_watermark_pct
            ));
            return Ok(report);
        }

        let space = op.space_info().await?;
        report.total_bytes = space.total_bytes;
        report.used_bytes_before = space.used_bytes;
        report.used_bytes_after_est = space.used_bytes;

        if space.total_bytes == 0 {
            report.skipped_reason = Some("total space reported as 0".into());
            return Ok(report);
        }

        let used_pct = (space.used_bytes as f64 / space.total_bytes as f64) * 100.0;
        report.used_pct_before = used_pct;

        let high_threshold =
            ((space.total_bytes as f64) * (cfg.high_watermark_pct as f64) / 100.0) as u64;
        let target_used =
            ((space.total_bytes as f64) * (cfg.low_watermark_pct as f64) / 100.0) as u64;
        report.target_used_bytes = target_used;

        if space.used_bytes < high_threshold {
            report.skipped_reason = Some(format!(
                "usage {:.1}% below high watermark {}%",
                used_pct, cfg.high_watermark_pct
            ));
            return Ok(report);
        }

        report.triggered = true;

        // Collect files strictly from validated non-root transfer/coplay directories.
        let mut seen_dir_ids = HashSet::new();
        let mut seen_file_ids = HashSet::new();
        let mut candidates = Vec::new();
        let mut seen_paths = HashSet::new();

        for raw_dir in &cfg.cleanup_dirs {
            if !is_safe_cleanup_dir_path(raw_dir) {
                report.skipped_unsafe_dirs.push(raw_dir.clone());
                continue;
            }
            let norm = normalize_cloud_path(raw_dir);
            if !seen_paths.insert(norm.clone()) {
                continue;
            }
            let dir = match op.get_dir_by_path(&norm).await {
                Ok(d) => d,
                Err(HexError::NotFound(_)) => continue,
                Err(e) => return Err(e),
            };
            let dir_id = dir.id.trim();
            if dir_id.is_empty() || dir_id == "0" {
                report.skipped_unsafe_dirs.push(norm);
                continue;
            }
            if !seen_dir_ids.insert(dir_id.to_owned()) {
                continue;
            }
            let listed = op.list_dir_files(dir_id).await?;
            for f in listed {
                if !f.is_dir && !f.id.trim().is_empty() && seen_file_ids.insert(f.id.clone()) {
                    candidates.push(f);
                }
            }
        }

        report.scanned_files = candidates.len();
        let to_delete = select_oldest_files_to_delete(&candidates, space.used_bytes, target_used);
        if to_delete.is_empty() {
            return Ok(report);
        }

        let batch_size = cfg.delete_batch_size.max(1);
        if cfg.dry_run {
            let bytes: u64 = to_delete.iter().map(|f| f.size.max(0) as u64).sum();
            report.deleted_files = to_delete.len();
            report.deleted_bytes = bytes;
            report.deleted_file_ids = to_delete.into_iter().map(|f| f.id).collect();
            report.used_bytes_after_est = space.used_bytes.saturating_sub(bytes);
            return Ok(report);
        }

        for chunk in to_delete.chunks(batch_size) {
            let ids: Vec<String> = chunk.iter().map(|f| f.id.clone()).collect();
            let chunk_bytes: u64 = chunk.iter().map(|f| f.size.max(0) as u64).sum();
            op.delete_files(&ids).await?;
            report.batches_executed += 1;
            report.deleted_files += ids.len();
            report.deleted_bytes += chunk_bytes;
            report.deleted_file_ids.extend(ids);
            report.used_bytes_after_est =
                report.used_bytes_after_est.saturating_sub(chunk_bytes);
        }

        if cfg.empty_recycle_bin && report.deleted_files > 0 {
            op.clean_recycle_bin(&cfg.recycle_password).await?;
            report.recycle_bin_cleaned = true;
        }

        Ok(report)
    }

    /// Run high/low-watermark cleanup across all eligible guest accounts in `Pool115`,
    /// deduplicating sibling cookies sharing a 115 UID and purging pool download caches
    /// for every account that had files removed.
    pub async fn cleanup_pool(
        &self,
        pool: &Pool115,
        base_cfg: &GuestCleanupConfig,
    ) -> GuestCleanupReport {
        let Ok(_guard) = self.run_lock.try_lock() else {
            return GuestCleanupReport {
                dry_run: base_cfg.dry_run,
                skipped_concurrent_run: true,
                ..Default::default()
            };
        };

        let mut cleanup_dirs = base_cfg.cleanup_dirs.clone();
        if cleanup_dirs.is_empty() {
            let instant_dir = normalize_cloud_path(&pool.instant_transfer_dir());
            if is_safe_cleanup_dir_path(&instant_dir) {
                cleanup_dirs.push(instant_dir);
            }
            let coplay_dir = normalize_cloud_path(&pool.coplay_copy_dir());
            if is_safe_cleanup_dir_path(&coplay_dir) && !cleanup_dirs.contains(&coplay_dir) {
                cleanup_dirs.push(coplay_dir);
            }
        }

        let targets = pool.collect_guest_cleanup_targets();
        let mut summary = GuestCleanupReport {
            dry_run: base_cfg.dry_run,
            ..Default::default()
        };

        for target in targets {
            let mut acct_cfg = base_cfg.clone();
            acct_cfg.cleanup_dirs = cleanup_dirs.clone();
            if target.cleanup_enabled {
                acct_cfg.enabled = true;
                if target.low_watermark_pct > 0
                    && target.high_watermark_pct > target.low_watermark_pct
                    && target.high_watermark_pct <= 100
                {
                    acct_cfg.low_watermark_pct = target.low_watermark_pct;
                    acct_cfg.high_watermark_pct = target.high_watermark_pct;
                }
            }
            if !acct_cfg.enabled {
                continue;
            }

            summary.accounts_checked += 1;
            match self.cleanup_account(target.driver.as_ref(), &acct_cfg).await {
                Ok(acct_report) => {
                    if acct_report.triggered {
                        summary.accounts_triggered += 1;
                    }
                    summary.total_deleted_files += acct_report.deleted_files;
                    summary.total_deleted_bytes += acct_report.deleted_bytes;
                    if !acct_cfg.dry_run && acct_report.deleted_files > 0 {
                        for slot in &target.slot_names {
                            pool.purge_caches_for_account(slot);
                        }
                    }
                    summary.accounts.push(acct_report);
                }
                Err(err) => {
                    tracing::warn!(
                        account = %target.account_name,
                        account_key = %target.account_key,
                        error = %err,
                        "guest space cleanup failed"
                    );
                    summary.accounts.push(GuestCleanupAccountReport {
                        account_name: target.account_name,
                        account_key: target.account_key,
                        dry_run: acct_cfg.dry_run,
                        high_watermark_pct: acct_cfg.high_watermark_pct,
                        low_watermark_pct: acct_cfg.low_watermark_pct,
                        error: Some(err.to_string()),
                        ..Default::default()
                    });
                }
            }
        }

        summary
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use chrono::{DateTime, Utc};
    use parking_lot::Mutex;
    use std::collections::HashMap;
    use std::sync::atomic::{AtomicUsize, Ordering};

    struct MockGuestOp {
        name: String,
        space: SpaceInfo,
        dirs: HashMap<String, String>,
        files_by_dir: HashMap<String, Vec<VfsFile>>,
        list_calls: AtomicUsize,
        deleted_batches: Mutex<Vec<Vec<String>>>,
        recycle_clean_calls: AtomicUsize,
    }

    #[async_trait]
    impl GuestCleanupOperator for MockGuestOp {
        fn account_name(&self) -> &str {
            &self.name
        }

        fn account_key(&self) -> &str {
            "uid:2001"
        }

        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(self.space.clone())
        }

        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            let norm = normalize_cloud_path(path);
            let Some(id) = self.dirs.get(&norm) else {
                return Err(HexError::NotFound(format!("missing dir {norm}")));
            };
            Ok(VfsFile {
                id: id.clone(),
                name: norm.clone(),
                path: norm,
                is_dir: true,
                ..Default::default()
            })
        }

        async fn list_dir_files(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
            self.list_calls.fetch_add(1, Ordering::SeqCst);
            Ok(self.files_by_dir.get(dir_id).cloned().unwrap_or_default())
        }

        async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
            self.deleted_batches.lock().push(file_ids.to_vec());
            Ok(())
        }

        async fn clean_recycle_bin(&self, _password: &str) -> Result<()> {
            self.recycle_clean_calls.fetch_add(1, Ordering::SeqCst);
            Ok(())
        }
    }

    fn file_with_ts(id: &str, size: i64, ts: i64) -> VfsFile {
        VfsFile {
            id: id.into(),
            name: format!("{id}.mkv"),
            size,
            is_dir: false,
            modified_at: DateTime::<Utc>::from_timestamp(ts, 0),
            ..Default::default()
        }
    }

    #[test]
    fn rejects_root_and_traversal_cleanup_paths() {
        assert!(!is_safe_cleanup_dir_path(""));
        assert!(!is_safe_cleanup_dir_path("/"));
        assert!(!is_safe_cleanup_dir_path("   /  "));
        assert!(!is_safe_cleanup_dir_path("0"));
        assert!(!is_safe_cleanup_dir_path("."));
        assert!(!is_safe_cleanup_dir_path("/../etc"));
        assert!(!is_safe_cleanup_dir_path("/Hexgate/../"));
        assert!(is_safe_cleanup_dir_path("/Hexgate秒传缓存"));
        assert!(is_safe_cleanup_dir_path("同播复制缓存"));
    }

    #[tokio::test]
    async fn skips_listing_when_below_high_watermark() {
        let op = MockGuestOp {
            name: "guest-1".into(),
            space: SpaceInfo {
                total_bytes: 1000,
                used_bytes: 800, // 80% < 85%
                free_bytes: 200,
            },
            dirs: HashMap::new(),
            files_by_dir: HashMap::new(),
            list_calls: AtomicUsize::new(0),
            deleted_batches: Mutex::new(Vec::new()),
            recycle_clean_calls: AtomicUsize::new(0),
        };
        let svc = GuestCleanupService::new();
        let report = svc
            .cleanup_account(&op, &GuestCleanupConfig::default())
            .await
            .unwrap();
        assert!(!report.triggered);
        assert_eq!(op.list_calls.load(Ordering::SeqCst), 0);
        assert!(op.deleted_batches.lock().is_empty());
    }

    #[tokio::test]
    async fn deletes_oldest_files_in_batches_down_to_low_watermark_and_skips_unsafe_dirs() {
        let mut dirs = HashMap::new();
        dirs.insert("/Hexgate秒传缓存".into(), "dir_instant".into());
        dirs.insert("/BadRootAlias".into(), "0".into()); // resolves to root id "0" -> MUST skip!

        let mut files_by_dir = HashMap::new();
        files_by_dir.insert(
            "dir_instant".into(),
            vec![
                file_with_ts("f_newest", 100, 1700000300),
                file_with_ts("f_oldest", 100, 1700000100),
                file_with_ts("f_mid", 100, 1700000200),
                VfsFile {
                    id: "sub_folder".into(),
                    name: "Sub".into(),
                    is_dir: true,
                    ..Default::default()
                },
            ],
        );

        let op = MockGuestOp {
            name: "guest-1".into(),
            space: SpaceInfo {
                total_bytes: 1000,
                used_bytes: 900, // 90% >= 85%, target low 70% = 700 -> need to delete 200 bytes (2 oldest files)
                free_bytes: 100,
            },
            dirs,
            files_by_dir,
            list_calls: AtomicUsize::new(0),
            deleted_batches: Mutex::new(Vec::new()),
            recycle_clean_calls: AtomicUsize::new(0),
        };

        let svc = GuestCleanupService::new();
        let cfg = GuestCleanupConfig {
            enabled: true,
            high_watermark_pct: 85,
            low_watermark_pct: 70,
            cleanup_dirs: vec![
                "/".into(),
                "/../root".into(),
                "/BadRootAlias".into(),
                "/Hexgate秒传缓存".into(),
            ],
            delete_batch_size: 1,
            empty_recycle_bin: true,
            recycle_password: String::new(),
            dry_run: false,
        };

        let report = svc.cleanup_account(&op, &cfg).await.unwrap();
        assert!(report.triggered);
        assert_eq!(report.deleted_files, 2);
        assert_eq!(report.deleted_bytes, 200);
        assert_eq!(report.deleted_file_ids, vec!["f_oldest", "f_mid"]);
        assert_eq!(report.used_bytes_after_est, 700);
        assert_eq!(report.batches_executed, 2);
        assert!(report.recycle_bin_cleaned);
        assert_eq!(op.recycle_clean_calls.load(Ordering::SeqCst), 1);
        assert_eq!(report.skipped_unsafe_dirs.len(), 3);
        assert_eq!(op.deleted_batches.lock().len(), 2);

        // Dry run makes 0 delete/clean calls while reporting identical plan
        let op_dry = MockGuestOp {
            name: "guest-dry".into(),
            space: op.space.clone(),
            dirs: op.dirs.clone(),
            files_by_dir: op.files_by_dir.clone(),
            list_calls: AtomicUsize::new(0),
            deleted_batches: Mutex::new(Vec::new()),
            recycle_clean_calls: AtomicUsize::new(0),
        };
        let mut dry_cfg = cfg.clone();
        dry_cfg.dry_run = true;
        let dry_report = svc.cleanup_account(&op_dry, &dry_cfg).await.unwrap();
        assert!(dry_report.dry_run);
        assert_eq!(dry_report.deleted_file_ids, vec!["f_oldest", "f_mid"]);
        assert!(op_dry.deleted_batches.lock().is_empty());
        assert_eq!(op_dry.recycle_clean_calls.load(Ordering::SeqCst), 0);
    }

    #[test]
    fn pool_collect_guest_cleanup_targets_deduplicates_sibling_uid_and_picks_stricter_watermark() {
        use hexgate_core::budget::AccountBudgetRegistry;

        let pool = Pool115::new(AccountBudgetRegistry::new());
        let cfg = CookiesConfig {
            guest_cookies: vec![
                CookieAccount {
                    name: "guest-a-web".into(),
                    enabled: true,
                    cookie: "UID=3001_A1_1; CID=c1; SEID=s1".into(),
                    load_balance_enabled: true,
                    guest_cleanup_enabled: true,
                    guest_cleanup_low: 70,
                    guest_cleanup_high: 90,
                    ..Default::default()
                },
                CookieAccount {
                    name: "guest-a-tv".into(),
                    enabled: true,
                    cookie: "UID=3001_R1_2; CID=c2; SEID=s2".into(),
                    load_balance_enabled: true,
                    guest_cleanup_enabled: true,
                    guest_cleanup_low: 60,
                    guest_cleanup_high: 80,
                    ..Default::default()
                },
            ],
            ..Default::default()
        };
        pool.sync_cookies_config(&cfg, None).unwrap();

        let targets = pool.collect_guest_cleanup_targets();
        assert_eq!(targets.len(), 1);
        assert_eq!(targets[0].account_key, "uid:3001");
        assert_eq!(targets[0].slot_names.len(), 2);
        assert_eq!(targets[0].high_watermark_pct, 80);
        assert_eq!(targets[0].low_watermark_pct, 60);
    }
}
