//! Unified File Manager across all registered cloud drivers, multi-115 accounts, and multi-root
//! local filesystems with symlink-escape protection, `EXDEV` streaming move, cross-driver
//! `bridge_copy`, 115 chat-first `p115_rapid_transfer`, cross-driver `?query=` search, and
//! Pending Deletion Recycle Bin.

use std::collections::{BTreeMap, HashMap};
use std::fs::{self, File};
use std::io::{self, Read, Write};
use std::path::{Component, Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, RwLock};
use std::time::{Duration, Instant, UNIX_EPOCH};

use chrono::{Duration as ChronoDuration, Utc};
use dashmap::DashMap;
use futures_util::StreamExt;
use hexgate_core::config::{FileManagerConfig, LocalRootConfig};
use hexgate_core::{HexError, Result, SpaceInfo, StorageDriver, VfsFile, VfsKind};
use hexgate_db::{PendingDeletionRow, Store};
use hexgate_drivers::DriverRegistry;
use hexgate_p115::{
    is_chat_send_limit_error, sha1_range_from_download_url, ChatCancelToken, ChatTransferClient,
    ChatTransferRequest, Driver115, Pool115,
};
use serde::{Deserialize, Serialize};
use tracing::warn;
use uuid::Uuid;

const LIST_CACHE_TTL: Duration = Duration::from_secs(60);
const LIST_CACHE_MAX_ENTRIES: usize = 512;
const PURGE_BATCH_CHUNK: usize = 50;
const PURGE_CIRCUIT_BREAKER_FILES: usize = 50;
const PURGE_CIRCUIT_BREAKER_BYTES: i64 = 200 * 1024 * 1024 * 1024; // 200 GiB
const STREAM_COPY_BUF_SIZE: usize = 512 * 1024; // 512 KiB
const UA_115_DISK: &str = "Mozilla/5.0 115disk/30.5.1";

// =============================================================================
// Cooperative Cancellation, Progress & Cross-Driver Bridge Types
// =============================================================================

#[derive(Clone, Default)]
pub struct TransferCancelToken {
    cancelled: Arc<AtomicBool>,
}

impl TransferCancelToken {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn cancel(&self) {
        self.cancelled.store(true, Ordering::SeqCst);
    }

    pub fn is_cancelled(&self) -> bool {
        self.cancelled.load(Ordering::SeqCst)
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TransferProgress {
    pub phase: String,
    pub current_file: String,
    pub files_done: usize,
    pub files_total: usize,
    pub bytes_done: u64,
    pub bytes_total: u64,
    pub message: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum TransferEndpoint {
    Cloud {
        storage: String,
        /// Cloud file or directory path (e.g. `"/Movies/Dune.mkv"` or `"/Inbox"`).
        path: String,
        #[serde(default)]
        pick_code: String,
        #[serde(default)]
        file_name: String,
    },
    Local {
        root: String,
        path: String,
    },
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BridgeCopyResult {
    pub bytes_copied: u64,
    pub files_copied: usize,
    pub destination_path: String,
    pub cancelled: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct P115RapidTransferRequest {
    pub source_account: String,
    pub target_account: String,
    pub files: Vec<VfsFile>,
    pub target_dir_path: String,
    /// Optional custom `pmsg.115.com` base URL (used in tests or custom relays).
    #[serde(default)]
    pub chat_base_url: Option<String>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct P115RapidTransferResult {
    /// `"chat"` when Stage 2A `ChatTransferClient` succeeded, or `"sha1_rapid"` on fallback.
    pub method_used: String,
    pub total_items: usize,
    pub transferred: usize,
    pub existed: usize,
    pub cancelled: bool,
    pub fallback_reason: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CrossDriverSearchHit {
    pub storage: String,
    pub kind: String,
    pub entry: VfsFile,
}

// =============================================================================
// Multi-Root Local File Manager (Go `internal/filemanager/local.go` Parity)
// =============================================================================

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct LocalRoot {
    pub name: String,
    #[serde(skip_serializing)]
    pub path: PathBuf,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct LocalEntry {
    pub name: String,
    pub path: String,
    pub is_dir: bool,
    pub size: u64,
    pub modified_at: i64,
}

/// Multi-root local filesystem manager enforcing strict canonical root containment,
/// symlink escape rejection, symlink copy rejection, and `EXDEV` cross-device streaming moves.
#[derive(Clone, Default)]
pub struct LocalFileManager {
    roots: Arc<RwLock<BTreeMap<String, PathBuf>>>,
}

impl LocalFileManager {
    pub fn new(roots: &[LocalRootConfig]) -> Result<Self> {
        let mgr = Self::default();
        mgr.set_roots(roots)?;
        Ok(mgr)
    }

    pub fn set_roots(&self, roots: &[LocalRootConfig]) -> Result<()> {
        let mut map = BTreeMap::new();
        for root in roots {
            let name = root.name.trim();
            if name.is_empty() {
                return Err(HexError::InvalidInput(
                    "local root name cannot be empty".into(),
                ));
            }
            let raw_path = root.path.trim();
            if raw_path.is_empty() {
                return Err(HexError::InvalidInput(format!(
                    "local root '{name}' path cannot be empty"
                )));
            }
            let abs = absolutize_path(Path::new(raw_path))?;
            map.insert(name.to_owned(), abs);
        }
        if let Ok(mut g) = self.roots.write() {
            *g = map;
        }
        Ok(())
    }

    pub fn roots(&self) -> Vec<LocalRoot> {
        self.roots
            .read()
            .map(|g| {
                g.iter()
                    .map(|(name, path)| LocalRoot {
                        name: name.clone(),
                        path: path.clone(),
                    })
                    .collect()
            })
            .unwrap_or_default()
    }

    pub fn list(&self, root_name: &str, relative_path: &str, query: &str) -> Result<Vec<LocalEntry>> {
        let (dir, canonical_root) = self.resolve_path(root_name, relative_path, false)?;
        let meta = fs::metadata(&dir).map_err(io_err)?;
        if !meta.is_dir() {
            return Err(HexError::InvalidInput("path is not a directory".into()));
        }
        let q = query.trim().to_ascii_lowercase();
        let mut entries = Vec::new();
        for child in fs::read_dir(&dir).map_err(io_err)? {
            let Ok(child) = child else { continue };
            let name = child.file_name().to_string_lossy().into_owned();
            if !q.is_empty() && !name.to_ascii_lowercase().contains(&q) {
                continue;
            }
            let child_path = child.path();
            // Skip any symlink that escapes the root boundary.
            if let Ok(resolved_child) = fs::canonicalize(&child_path)
                && !resolved_child.starts_with(&canonical_root)
            {
                continue;
            }
            let Ok(child_meta) = fs::symlink_metadata(&child_path) else {
                continue;
            };
            let rel = if let Ok(r) = child_path.strip_prefix(&canonical_root) {
                path_to_slash(r)
            } else if let Ok(canon) = fs::canonicalize(&child_path)
                && let Ok(r) = canon.strip_prefix(&canonical_root)
            {
                path_to_slash(r)
            } else {
                name.clone()
            };
            let modified_at = child_meta
                .modified()
                .ok()
                .and_then(|t| t.duration_since(UNIX_EPOCH).ok())
                .map(|d| d.as_secs() as i64)
                .unwrap_or(0);
            entries.push(LocalEntry {
                name,
                path: rel,
                is_dir: child_meta.is_dir(),
                size: if child_meta.is_dir() { 0 } else { child_meta.len() },
                modified_at,
            });
        }
        entries.sort_by(|a, b| {
            b.is_dir
                .cmp(&a.is_dir)
                .then_with(|| a.name.to_ascii_lowercase().cmp(&b.name.to_ascii_lowercase()))
        });
        Ok(entries)
    }

    pub fn mkdir(&self, root_name: &str, relative_path: &str, name: &str) -> Result<()> {
        validate_local_name(name)?;
        let (parent, canonical_root) = self.resolve_path(root_name, relative_path, false)?;
        require_local_dir(&parent)?;
        let target = parent.join(name.trim());
        ensure_inside_root(&target, &canonical_root, true)?;
        fs::create_dir(&target).map_err(io_err)
    }

    pub fn rename(&self, root_name: &str, relative_path: &str, new_name: &str) -> Result<()> {
        validate_local_name(new_name)?;
        let (src, canonical_root) = self.resolve_item(root_name, relative_path)?;
        let parent = src
            .parent()
            .ok_or_else(|| HexError::InvalidInput("cannot rename root".into()))?;
        let dst = parent.join(new_name.trim());
        ensure_inside_root(&dst, &canonical_root, true)?;
        if fs::symlink_metadata(&dst).is_ok() {
            return Err(HexError::InvalidInput("destination already exists".into()));
        }
        fs::rename(&src, &dst).map_err(io_err)
    }

    pub fn delete(&self, root_name: &str, paths: &[String]) -> Result<()> {
        for p in paths {
            let (target, _) = self.resolve_item(root_name, p)?;
            let meta = fs::symlink_metadata(&target).map_err(io_err)?;
            if meta.file_type().is_symlink() || meta.is_file() {
                fs::remove_file(&target).map_err(io_err)?;
            } else {
                fs::remove_dir_all(&target).map_err(io_err)?;
            }
        }
        Ok(())
    }

    pub fn copy(&self, root_name: &str, paths: &[String], destination: &str) -> Result<()> {
        let (dst_dir, _) = self.resolve_path(root_name, destination, false)?;
        require_local_dir(&dst_dir)?;
        for p in paths {
            let (src, _) = self.resolve_item(root_name, p)?;
            let base = src
                .file_name()
                .ok_or_else(|| HexError::InvalidInput("invalid source path".into()))?;
            let target = dst_dir.join(base);
            validate_local_transfer_target(&src, &target)?;
            copy_local_path(&src, &target, None)?;
        }
        Ok(())
    }

    pub fn move_paths(&self, root_name: &str, paths: &[String], destination: &str) -> Result<()> {
        let (dst_dir, _) = self.resolve_path(root_name, destination, false)?;
        require_local_dir(&dst_dir)?;
        for p in paths {
            let (src, _) = self.resolve_item(root_name, p)?;
            let base = src
                .file_name()
                .ok_or_else(|| HexError::InvalidInput("invalid source path".into()))?;
            let target = dst_dir.join(base);
            validate_local_transfer_target(&src, &target)?;
            move_local_path_with_exdev_fallback(&src, &target)?;
        }
        Ok(())
    }

    pub fn resolve_dir(&self, root_name: &str, relative_path: &str) -> Result<PathBuf> {
        let (dir, _) = self.resolve_path(root_name, relative_path, false)?;
        require_local_dir(&dir)?;
        Ok(dir)
    }

    pub fn resolve_item_path(&self, root_name: &str, relative_path: &str) -> Result<PathBuf> {
        let (p, _) = self.resolve_item(root_name, relative_path)?;
        Ok(p)
    }

    pub fn resolve_target_file_path(&self, root_name: &str, relative_path: &str) -> Result<PathBuf> {
        let (p, _) = self.resolve_path(root_name, relative_path, true)?;
        Ok(p)
    }

    fn resolve_item(&self, root_name: &str, relative_path: &str) -> Result<(PathBuf, PathBuf)> {
        let trimmed = relative_path.trim();
        if trimmed.is_empty() || trimmed == "." || trimmed == "/" {
            return Err(HexError::InvalidInput(
                "cannot operate on local root directory directly".into(),
            ));
        }
        self.resolve_path(root_name, trimmed, false)
    }

    /// Strict canonical root & symlink escape check matching Go `LocalService.resolve`.
    fn resolve_path(
        &self,
        root_name: &str,
        relative_path: &str,
        allow_missing: bool,
    ) -> Result<(PathBuf, PathBuf)> {
        let root_path = self
            .roots
            .read()
            .ok()
            .and_then(|g| g.get(root_name.trim()).cloned())
            .ok_or_else(|| HexError::NotFound(format!("unknown local root: {root_name}")))?;

        let canonical_root = fs::canonicalize(&root_path).map_err(|e| {
            HexError::InvalidInput(format!("local root '{root_name}' unavailable: {e}"))
        })?;

        let clean_rel = sanitize_relative_path(relative_path)?;
        let candidate = if clean_rel.as_os_str().is_empty() {
            canonical_root.clone()
        } else {
            canonical_root.join(&clean_rel)
        };

        ensure_inside_root(&candidate, &canonical_root, allow_missing)?;
        Ok((candidate, canonical_root))
    }
}

/// Move `src` to `dst`, automatically falling back to streaming copy + delete when the OS returns
/// `EXDEV` (cross-device link error).
pub fn move_local_path_with_exdev_fallback(src: &Path, dst: &Path) -> Result<()> {
    match fs::rename(src, dst) {
        Ok(()) => Ok(()),
        Err(err) if is_exdev_error(&err) => {
            copy_local_path(src, dst, None)?;
            let meta = fs::symlink_metadata(src).map_err(io_err)?;
            if meta.is_dir() {
                fs::remove_dir_all(src).map_err(io_err)?;
            } else {
                fs::remove_file(src).map_err(io_err)?;
            }
            Ok(())
        }
        Err(err) => Err(io_err(err)),
    }
}

pub fn is_exdev_error(err: &io::Error) -> bool {
    if err.kind() == io::ErrorKind::CrossesDevices {
        return true;
    }
    // EXDEV is 18 on macOS & Linux.
    err.raw_os_error() == Some(18)
}

fn ensure_inside_root(candidate: &Path, canonical_root: &Path, allow_missing: bool) -> Result<()> {
    if allow_missing {
        let parent = candidate
            .parent()
            .ok_or_else(|| HexError::InvalidInput("path outside allowed root".into()))?;
        let resolved_parent = fs::canonicalize(parent).map_err(io_err)?;
        if !resolved_parent.starts_with(canonical_root) {
            return Err(HexError::InvalidInput(
                "path escapes configured local root".into(),
            ));
        }
        if let Ok(resolved_target) = fs::canonicalize(candidate)
            && !resolved_target.starts_with(canonical_root)
        {
            return Err(HexError::InvalidInput(
                "symlink target escapes configured local root".into(),
            ));
        }
        return Ok(());
    }

    // Check every existing ancestor + target itself after resolving all symlinks.
    let resolved = fs::canonicalize(candidate).map_err(|e| {
        if e.kind() == io::ErrorKind::NotFound {
            HexError::NotFound(format!("local path not found: {}", candidate.display()))
        } else {
            io_err(e)
        }
    })?;
    if !resolved.starts_with(canonical_root) {
        return Err(HexError::InvalidInput(
            "path or symlink escapes configured local root".into(),
        ));
    }
    Ok(())
}

fn sanitize_relative_path(raw: &str) -> Result<PathBuf> {
    let trimmed = raw.trim().replace('\\', "/");
    if trimmed.is_empty() || trimmed == "." {
        return Ok(PathBuf::new());
    }
    if trimmed.starts_with('/') {
        return Err(HexError::InvalidInput(
            "relative path cannot be absolute".into(),
        ));
    }
    let mut clean = PathBuf::new();
    for comp in Path::new(&trimmed).components() {
        match comp {
            Component::CurDir => {}
            Component::Normal(seg) => clean.push(seg),
            Component::ParentDir | Component::RootDir | Component::Prefix(_) => {
                return Err(HexError::InvalidInput(
                    "path traversal outside local root is forbidden".into(),
                ));
            }
        }
    }
    Ok(clean)
}

fn validate_local_name(name: &str) -> Result<()> {
    let trimmed = name.trim();
    if trimmed.is_empty()
        || trimmed == "."
        || trimmed == ".."
        || trimmed.contains('/')
        || trimmed.contains('\\')
    {
        return Err(HexError::InvalidInput(format!("invalid name: {name}")));
    }
    Ok(())
}

fn require_local_dir(path: &Path) -> Result<()> {
    let meta = fs::metadata(path).map_err(io_err)?;
    if !meta.is_dir() {
        return Err(HexError::InvalidInput(
            "target path is not a directory".into(),
        ));
    }
    Ok(())
}

fn validate_local_transfer_target(src: &Path, dst: &Path) -> Result<()> {
    if fs::symlink_metadata(dst).is_ok() {
        return Err(HexError::InvalidInput("destination already exists".into()));
    }
    if dst == src || dst.starts_with(src) {
        return Err(HexError::InvalidInput(
            "cannot move or copy directory into itself".into(),
        ));
    }
    Ok(())
}

fn copy_local_path(
    src: &Path,
    dst: &Path,
    cancel: Option<&TransferCancelToken>,
) -> Result<u64> {
    if cancel.is_some_and(TransferCancelToken::is_cancelled) {
        return Err(HexError::Other("transfer cancelled".into()));
    }
    let meta = fs::symlink_metadata(src).map_err(io_err)?;
    if meta.file_type().is_symlink() {
        return Err(HexError::InvalidInput(
            "copying symbolic links is not supported".into(),
        ));
    }
    if meta.is_dir() {
        fs::create_dir(dst).map_err(io_err)?;
        let mut total = 0u64;
        for entry in fs::read_dir(src).map_err(io_err)? {
            let entry = entry.map_err(io_err)?;
            let child_src = entry.path();
            let child_dst = dst.join(entry.file_name());
            total += copy_local_path(&child_src, &child_dst, cancel)?;
        }
        return Ok(total);
    }
    copy_local_file_streaming(src, dst, cancel)
}

fn copy_local_file_streaming(
    src: &Path,
    dst: &Path,
    cancel: Option<&TransferCancelToken>,
) -> Result<u64> {
    let mut reader = File::open(src).map_err(io_err)?;
    let mut writer = fs::OpenOptions::new()
        .create_new(true)
        .write(true)
        .open(dst)
        .map_err(io_err)?;
    let mut buf = vec![0u8; STREAM_COPY_BUF_SIZE];
    let mut total = 0u64;
    loop {
        if cancel.is_some_and(TransferCancelToken::is_cancelled) {
            drop(writer);
            let _ = fs::remove_file(dst);
            return Err(HexError::Other("transfer cancelled".into()));
        }
        let n = reader.read(&mut buf).map_err(io_err)?;
        if n == 0 {
            break;
        }
        writer.write_all(&buf[..n]).map_err(io_err)?;
        total += n as u64;
    }
    writer.sync_all().map_err(io_err)?;
    Ok(total)
}

fn absolutize_path(p: &Path) -> Result<PathBuf> {
    if p.is_absolute() {
        Ok(p.to_path_buf())
    } else {
        Ok(std::env::current_dir().map_err(io_err)?.join(p))
    }
}

fn path_to_slash(p: &Path) -> String {
    p.to_string_lossy().replace('\\', "/")
}

fn io_err(e: io::Error) -> HexError {
    HexError::Other(e.to_string())
}

/// Strip leading `storage:` and `plugin:` prefixes cleanly (case-insensitive) when resolving
/// storage/driver identifiers from frontend storage pool routes.
pub fn normalize_storage_id(raw: &str) -> &str {
    let mut s = raw.trim();
    loop {
        if let Some(rest) = strip_prefix_ignore_ascii_case(s, "storage:") {
            s = rest.trim();
        } else if let Some(rest) = strip_prefix_ignore_ascii_case(s, "plugin:") {
            s = rest.trim();
        } else {
            return s;
        }
    }
}

fn strip_prefix_ignore_ascii_case<'a>(s: &'a str, prefix: &str) -> Option<&'a str> {
    if s.len() >= prefix.len() && s[..prefix.len()].eq_ignore_ascii_case(prefix) {
        Some(&s[prefix.len()..])
    } else {
        None
    }
}

// =============================================================================
// Unified FileManagerService
// =============================================================================

#[derive(Clone)]
pub struct FileManagerService {
    drivers: DriverRegistry,
    store: Store,
    pool115: Arc<RwLock<Option<Pool115>>>,
    local: LocalFileManager,
    http: reqwest::Client,
    http_insecure: reqwest::Client,
    list_cache: Arc<DashMap<String, (Vec<VfsFile>, Instant)>>,
}

impl FileManagerService {
    pub fn new(drivers: DriverRegistry, store: Store) -> Self {
        let http = reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(15))
            .build()
            .unwrap_or_default();
        let http_insecure = reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(15))
            .danger_accept_invalid_certs(true)
            .build()
            .unwrap_or_default();
        Self {
            drivers,
            store,
            pool115: Arc::new(RwLock::new(None)),
            local: LocalFileManager::default(),
            http,
            http_insecure,
            list_cache: Arc::new(DashMap::new()),
        }
    }

    pub fn with_pool115(self, pool115: Pool115) -> Self {
        if let Ok(mut g) = self.pool115.write() {
            *g = Some(pool115);
        }
        self
    }

    pub fn with_config(self, cfg: &FileManagerConfig) -> Result<Self> {
        self.local.set_roots(&cfg.local_roots)?;
        Ok(self)
    }

    pub fn set_local_roots(&self, roots: &[LocalRootConfig]) -> Result<()> {
        self.local.set_roots(roots)
    }

    pub fn local(&self) -> &LocalFileManager {
        &self.local
    }

    /// Returns whether the target storage/driver is configured with `insecure_tls = true`
    /// in `DriverRegistry` (stripping leading `storage:`/`plugin:` prefixes).
    pub fn is_storage_insecure_tls(&self, storage: &str) -> bool {
        let trimmed = storage.trim();
        if trimmed.is_empty() {
            return false;
        }
        if self.drivers.driver_insecure_tls(trimmed) {
            return true;
        }
        let clean = normalize_storage_id(trimmed);
        clean != trimmed && self.drivers.driver_insecure_tls(clean)
    }

    fn http_client_for_storage(&self, storage: &str) -> &reqwest::Client {
        if self.is_storage_insecure_tls(storage) {
            &self.http_insecure
        } else {
            &self.http
        }
    }

    /// Resolve a storage driver by name, cleanly stripping leading `storage:` / `plugin:` prefixes
    /// and supporting registered drivers AND multi-115 accounts (`"115:<account>"` or `"<account>"`).
    fn resolve_driver(&self, storage_name: &str) -> Result<Arc<dyn StorageDriver>> {
        let trimmed = storage_name.trim();
        if trimmed.is_empty() {
            if let Some(d) = self.drivers.default_115() {
                return Ok(d);
            }
            if let Some(drv) = self
                .pool115
                .read()
                .ok()
                .and_then(|g| g.as_ref().and_then(Pool115::primary_driver))
            {
                return Ok(drv);
            }
            return Err(HexError::NotFound(
                "no default storage driver configured".into(),
            ));
        }

        if let Some(d) = self.drivers.get(trimmed) {
            return Ok(d);
        }

        let clean = normalize_storage_id(trimmed);
        if clean.is_empty() {
            if let Some(d) = self.drivers.default_115() {
                return Ok(d);
            }
            if let Some(drv) = self
                .pool115
                .read()
                .ok()
                .and_then(|g| g.as_ref().and_then(Pool115::primary_driver))
            {
                return Ok(drv);
            }
            return Err(HexError::NotFound(
                "no default storage driver configured".into(),
            ));
        }
        if clean != trimmed
            && let Some(d) = self.drivers.get(clean)
        {
            return Ok(d);
        }

        let pool_name = strip_prefix_ignore_ascii_case(clean, "115:")
            .or_else(|| strip_prefix_ignore_ascii_case(clean, "p115:"))
            .unwrap_or(clean)
            .trim();
        if pool_name != clean
            && let Some(d) = self.drivers.get(pool_name)
        {
            return Ok(d);
        }
        if let Some(drv) = self
            .pool115
            .read()
            .ok()
            .and_then(|g| g.as_ref().and_then(|p| p.driver_by_name(pool_name)))
        {
            return Ok(drv);
        }
        if clean.eq_ignore_ascii_case("115") {
            if let Some(d) = self.drivers.default_115() {
                return Ok(d);
            }
            if let Some(drv) = self
                .pool115
                .read()
                .ok()
                .and_then(|g| g.as_ref().and_then(Pool115::primary_driver))
            {
                return Ok(drv);
            }
        }

        Err(HexError::NotFound(format!(
            "storage not found: {storage_name}"
        )))
    }

    fn resolve_115_driver(&self, account_name: &str) -> Result<Arc<Driver115>> {
        let pool = self
            .pool115
            .read()
            .ok()
            .and_then(|g| g.clone())
            .ok_or_else(|| HexError::Config("115 account pool not attached to FileManagerService".into()))?;
        let stripped = normalize_storage_id(account_name);
        let clean = strip_prefix_ignore_ascii_case(stripped, "115:")
            .or_else(|| strip_prefix_ignore_ascii_case(stripped, "p115:"))
            .unwrap_or(stripped)
            .trim();
        if clean.is_empty() || clean.eq_ignore_ascii_case("115") {
            pool.primary_driver()
                .ok_or_else(|| HexError::NotFound("no primary 115 driver available".into()))
        } else {
            pool.driver_by_name(clean)
                .ok_or_else(|| HexError::NotFound(format!("115 account not found: {account_name}")))
        }
    }

    async fn resolve_target_dir_id(
        &self,
        driver: &Arc<dyn StorageDriver>,
        target_dir: &str,
    ) -> Result<String> {
        let trimmed = target_dir.trim();
        if trimmed.is_empty() || trimmed == "/" {
            return Ok(match driver.kind() {
                VfsKind::Local | VfsKind::WebDav => "/".to_owned(),
                _ => "0".to_owned(),
            });
        }
        if trimmed.starts_with('/') {
            let norm = hexgate_core::normalize_cloud_path(trimmed);
            return Ok(driver.get_dir_by_path(&norm).await?.id);
        }
        Ok(trimmed.to_owned())
    }

    fn cache_storage_prefix(storage: &str) -> String {
        let s = normalize_storage_id(storage);
        if s.is_empty() {
            "default|".to_owned()
        } else {
            format!("{s}|")
        }
    }

    fn invalidate_storage_cache(&self, storage: &str) {
        let prefix = Self::cache_storage_prefix(storage);
        self.list_cache
            .retain(|k, _| !k.starts_with(&prefix) && !k.starts_with("default|"));
    }

    pub async fn list(&self, storage: &str, path: &str) -> Result<Vec<VfsFile>> {
        self.list_with_refresh(storage, path, false).await
    }

    pub async fn list_with_refresh(
        &self,
        storage: &str,
        path: &str,
        refresh: bool,
    ) -> Result<Vec<VfsFile>> {
        let trimmed_path = path.trim();
        let norm_key = if trimmed_path.is_empty() || trimmed_path == "/" {
            "/".to_owned()
        } else if trimmed_path.starts_with('/') {
            hexgate_core::normalize_cloud_path(trimmed_path)
        } else {
            trimmed_path.to_owned()
        };
        let cache_key = format!("{}{}", Self::cache_storage_prefix(storage), norm_key);

        if !refresh
            && let Some(hit) = self.list_cache.get(&cache_key)
            && hit.1.elapsed() < LIST_CACHE_TTL
        {
            return Ok(hit.0.clone());
        }

        let driver = self.resolve_driver(storage)?;
        let dir_id = if norm_key == "/" {
            driver.get_dir_by_path("/").await?.id
        } else if norm_key.starts_with('/') {
            driver.get_dir_by_path(&norm_key).await?.id
        } else {
            norm_key
        };
        let entries = driver.list_dir(&dir_id).await?;

        if self.list_cache.len() >= LIST_CACHE_MAX_ENTRIES {
            self.list_cache
                .retain(|_, (_, ts)| ts.elapsed() < LIST_CACHE_TTL);
            if self.list_cache.len() >= LIST_CACHE_MAX_ENTRIES {
                self.list_cache.clear();
            }
        }
        self.list_cache
            .insert(cache_key, (entries.clone(), Instant::now()));
        Ok(entries)
    }

    /// Filter files in a storage directory (or `"local:<root>"`) by `?query=`.
    pub async fn search(
        &self,
        storage: &str,
        path: &str,
        query: &str,
    ) -> Result<Vec<VfsFile>> {
        let q = query.trim().to_ascii_lowercase();
        if let Some(root_name) = storage.trim().strip_prefix("local:") {
            let entries = self.local.list(root_name, path, query)?;
            return Ok(entries
                .into_iter()
                .map(|e| VfsFile {
                    id: e.path.clone(),
                    name: e.name,
                    path: e.path,
                    size: e.size as i64,
                    is_dir: e.is_dir,
                    modified_at: chrono::DateTime::from_timestamp(e.modified_at, 0),
                    ..Default::default()
                })
                .collect());
        }
        let entries = self.list(storage, path).await?;
        if q.is_empty() {
            return Ok(entries);
        }
        Ok(entries
            .into_iter()
            .filter(|f| {
                f.name.to_ascii_lowercase().contains(&q) || f.path.to_ascii_lowercase().contains(&q)
            })
            .collect())
    }

    /// Cross-driver `?query=` search across all registered cloud drivers and configured local roots.
    pub async fn search_all_drivers(
        &self,
        query: &str,
        limit_per_driver: usize,
    ) -> Result<Vec<CrossDriverSearchHit>> {
        let q = query.trim();
        if q.is_empty() {
            return Ok(Vec::new());
        }
        let cap = limit_per_driver.clamp(1, 200);
        let mut hits = Vec::new();

        for summary in self.drivers.list() {
            if let Ok(entries) = self.search(&summary.name, "/", q).await {
                for entry in entries.into_iter().take(cap) {
                    hits.push(CrossDriverSearchHit {
                        storage: summary.name.clone(),
                        kind: format!("{:?}", summary.kind).to_ascii_lowercase(),
                        entry,
                    });
                }
            }
        }

        for root in self.local.roots() {
            if let Ok(entries) = self.local.list(&root.name, "", q) {
                for e in entries.into_iter().take(cap) {
                    hits.push(CrossDriverSearchHit {
                        storage: format!("local:{}", root.name),
                        kind: "local".into(),
                        entry: VfsFile {
                            id: e.path.clone(),
                            name: e.name,
                            path: e.path,
                            size: e.size as i64,
                            is_dir: e.is_dir,
                            modified_at: chrono::DateTime::from_timestamp(e.modified_at, 0),
                            ..Default::default()
                        },
                    });
                }
            }
        }

        Ok(hits)
    }

    pub async fn stat(&self, storage: &str, path: &str) -> Result<VfsFile> {
        let driver = self.resolve_driver(storage)?;
        driver.get_dir_by_path(path).await
    }

    pub async fn mkdir(&self, storage: &str, path: &str) -> Result<String> {
        let driver = self.resolve_driver(storage)?;
        let norm = hexgate_core::normalize_cloud_path(path);
        let trimmed = norm.trim_end_matches('/');
        let (parent_path, name) = match trimmed.rsplit_once('/') {
            Some(("", n)) => ("/", n),
            Some((p, n)) => (p, n),
            None => ("/", trimmed),
        };
        let parent_id = driver.get_dir_by_path(parent_path).await?.id;
        let id = driver.mkdir(&parent_id, name).await?;
        self.invalidate_storage_cache(storage);
        Ok(id)
    }

    pub async fn rename(&self, storage: &str, file_id: &str, new_name: &str) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let mut map = HashMap::with_capacity(1);
        map.insert(file_id.to_owned(), new_name.to_owned());
        driver.batch_rename(&map).await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    pub async fn move_files(
        &self,
        storage: &str,
        file_ids: &[String],
        target_dir_id: &str,
    ) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let resolved_dir = self.resolve_target_dir_id(&driver, target_dir_id).await?;
        driver.move_files(&resolved_dir, file_ids).await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    pub async fn copy_files(
        &self,
        storage: &str,
        file_ids: &[String],
        target_dir_id: &str,
    ) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let resolved_dir = self.resolve_target_dir_id(&driver, target_dir_id).await?;
        driver.copy_files(&resolved_dir, file_ids).await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    /// Default immediate deletion matching Go file manager semantics.
    pub async fn delete_files(&self, storage: &str, file_ids: &[String]) -> Result<()> {
        self.delete_immediate(storage, file_ids).await
    }

    pub async fn delete_immediate(&self, storage: &str, file_ids: &[String]) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        driver.delete_files(file_ids).await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    // -------------------------------------------------------------------------
    // Cross-Driver Streaming `bridge_copy` (Progress & Cancellation)
    // -------------------------------------------------------------------------

    /// Stream-copy a file across any combination of `Local` and `Cloud` endpoints with live
    /// progress callbacks and cooperative cancellation.
    /// When bridging Cloud -> Cloud, writes temporary staged bytes strictly into `staging_dir`
    /// (never hardcoding `/tmp`) and cleans up automatically on success, error, or cancellation.
    pub async fn bridge_copy<F>(
        &self,
        src: &TransferEndpoint,
        dst: &TransferEndpoint,
        staging_dir: Option<&Path>,
        cancel: Option<&TransferCancelToken>,
        mut on_progress: Option<F>,
    ) -> Result<BridgeCopyResult>
    where
        F: FnMut(TransferProgress),
    {
        if cancel.is_some_and(TransferCancelToken::is_cancelled) {
            return Ok(BridgeCopyResult {
                cancelled: true,
                ..Default::default()
            });
        }

        match (src, dst) {
            (
                TransferEndpoint::Local {
                    root: src_root,
                    path: src_path,
                },
                TransferEndpoint::Local {
                    root: dst_root,
                    path: dst_dir_rel,
                },
            ) => {
                let src_abs = self.local.resolve_item_path(src_root, src_path)?;
                let dst_dir = self.local.resolve_dir(dst_root, dst_dir_rel)?;
                let base = src_abs
                    .file_name()
                    .ok_or_else(|| HexError::InvalidInput("invalid source filename".into()))?;
                let target_abs = dst_dir.join(base);
                validate_local_transfer_target(&src_abs, &target_abs)?;
                let name = base.to_string_lossy().into_owned();
                let bytes_total = fs::metadata(&src_abs).map(|m| m.len()).unwrap_or(0);
                emit_transfer_progress(
                    &mut on_progress,
                    TransferProgress {
                        phase: "copying".into(),
                        current_file: name.clone(),
                        files_done: 0,
                        files_total: 1,
                        bytes_done: 0,
                        bytes_total,
                        message: format!("copying local {name}"),
                    },
                );
                let copied = copy_local_path(&src_abs, &target_abs, cancel)?;
                emit_transfer_progress(
                    &mut on_progress,
                    TransferProgress {
                        phase: "completed".into(),
                        current_file: name,
                        files_done: 1,
                        files_total: 1,
                        bytes_done: copied,
                        bytes_total: copied,
                        message: "local bridge copy completed".into(),
                    },
                );
                Ok(BridgeCopyResult {
                    bytes_copied: copied,
                    files_copied: 1,
                    destination_path: target_abs.to_string_lossy().into_owned(),
                    cancelled: false,
                })
            }

            (
                TransferEndpoint::Cloud {
                    storage: src_storage,
                    path: src_path,
                    pick_code,
                    file_name,
                },
                TransferEndpoint::Local {
                    root: dst_root,
                    path: dst_dir_rel,
                },
            ) => {
                let driver = self.resolve_driver(src_storage)?;
                let dl_ref = if !pick_code.trim().is_empty() {
                    pick_code.trim().to_owned()
                } else {
                    src_path.trim().to_owned()
                };
                let dl = driver.resolve_download(&dl_ref, UA_115_DISK).await?;
                let name = resolve_transfer_filename(file_name, &dl.file_name, src_path);
                validate_local_name(&name)?;
                let dst_dir = self.local.resolve_dir(dst_root, dst_dir_rel)?;
                let target_abs = dst_dir.join(&name);
                if fs::symlink_metadata(&target_abs).is_ok() {
                    return Err(HexError::InvalidInput("destination file already exists".into()));
                }
                let part_abs = dst_dir.join(format!(".{name}.hgpart-{}", Uuid::now_v7().simple()));
                let bytes = self
                    .stream_download_to_file(
                        src_storage,
                        &dl.url,
                        &dl.headers,
                        &part_abs,
                        &name,
                        dl.file_size.max(0) as u64,
                        cancel,
                        &mut on_progress,
                    )
                    .await;
                match bytes {
                    Ok((copied, cancelled)) => {
                        if cancelled {
                            let _ = fs::remove_file(&part_abs);
                            return Ok(BridgeCopyResult {
                                bytes_copied: copied,
                                files_copied: 0,
                                destination_path: String::new(),
                                cancelled: true,
                            });
                        }
                        fs::rename(&part_abs, &target_abs).map_err(io_err)?;
                        Ok(BridgeCopyResult {
                            bytes_copied: copied,
                            files_copied: 1,
                            destination_path: target_abs.to_string_lossy().into_owned(),
                            cancelled: false,
                        })
                    }
                    Err(e) => {
                        let _ = fs::remove_file(&part_abs);
                        Err(e)
                    }
                }
            }

            (
                TransferEndpoint::Local {
                    root: src_root,
                    path: src_path,
                },
                TransferEndpoint::Cloud {
                    storage: dst_storage,
                    path: dst_dir_path,
                    file_name,
                    ..
                },
            ) => {
                let src_abs = self.local.resolve_item_path(src_root, src_path)?;
                let meta = fs::metadata(&src_abs).map_err(io_err)?;
                if meta.is_dir() {
                    return Err(HexError::InvalidInput(
                        "bridge_copy Local->Cloud currently supports single files".into(),
                    ));
                }
                let name = if !file_name.trim().is_empty() {
                    file_name.trim().to_owned()
                } else {
                    src_abs
                        .file_name()
                        .map(|n| n.to_string_lossy().into_owned())
                        .unwrap_or_else(|| "file.bin".into())
                };
                let size = meta.len();
                emit_transfer_progress(
                    &mut on_progress,
                    TransferProgress {
                        phase: "uploading".into(),
                        current_file: name.clone(),
                        files_done: 0,
                        files_total: 1,
                        bytes_done: 0,
                        bytes_total: size,
                        message: format!("uploading {name} to {dst_storage}"),
                    },
                );
                let dst_driver = self.resolve_driver(dst_storage)?;
                let target_dir_id = self.resolve_target_dir_id(&dst_driver, dst_dir_path).await?;
                dst_driver.upload_file(&src_abs, &target_dir_id, &name).await?;
                self.invalidate_storage_cache(dst_storage);
                emit_transfer_progress(
                    &mut on_progress,
                    TransferProgress {
                        phase: "completed".into(),
                        current_file: name.clone(),
                        files_done: 1,
                        files_total: 1,
                        bytes_done: size,
                        bytes_total: size,
                        message: "upload completed".into(),
                    },
                );
                Ok(BridgeCopyResult {
                    bytes_copied: size,
                    files_copied: 1,
                    destination_path: format!("{}/{}", dst_dir_path.trim_end_matches('/'), name),
                    cancelled: false,
                })
            }

            (
                TransferEndpoint::Cloud {
                    storage: src_storage,
                    path: src_path,
                    pick_code,
                    file_name: src_name,
                },
                TransferEndpoint::Cloud {
                    storage: dst_storage,
                    path: dst_dir_path,
                    file_name: dst_name,
                    ..
                },
            ) => {
                let src_driver = self.resolve_driver(src_storage)?;
                let dst_driver = self.resolve_driver(dst_storage)?;
                let dl_ref = if !pick_code.trim().is_empty() {
                    pick_code.trim().to_owned()
                } else {
                    src_path.trim().to_owned()
                };
                let dl = src_driver.resolve_download(&dl_ref, UA_115_DISK).await?;
                let chosen_name = if !dst_name.trim().is_empty() {
                    dst_name.trim().to_owned()
                } else {
                    resolve_transfer_filename(src_name, &dl.file_name, src_path)
                };

                // Stage inside explicit external staging_dir (or local root / cwd `.tmp`), NEVER hardcoded `/tmp`.
                let stage_base = match staging_dir {
                    Some(dir) => dir.to_path_buf(),
                    None => self
                        .local
                        .roots()
                        .first()
                        .map(|r| r.path.join(".hexgate-staging"))
                        .unwrap_or_else(|| {
                            std::env::current_dir()
                                .unwrap_or_else(|_| PathBuf::from("."))
                                .join(".tmp")
                                .join("bridge-staging")
                        }),
                };
                fs::create_dir_all(&stage_base).map_err(io_err)?;
                let stage_file = stage_base.join(format!("bridge-{}.bin", Uuid::now_v7().simple()));

                let dl_res = self
                    .stream_download_to_file(
                        src_storage,
                        &dl.url,
                        &dl.headers,
                        &stage_file,
                        &chosen_name,
                        dl.file_size.max(0) as u64,
                        cancel,
                        &mut on_progress,
                    )
                    .await;
                let (copied, cancelled) = match dl_res {
                    Ok(pair) => pair,
                    Err(e) => {
                        let _ = fs::remove_file(&stage_file);
                        return Err(e);
                    }
                };
                if cancelled {
                    let _ = fs::remove_file(&stage_file);
                    return Ok(BridgeCopyResult {
                        bytes_copied: copied,
                        files_copied: 0,
                        destination_path: String::new(),
                        cancelled: true,
                    });
                }

                emit_transfer_progress(
                    &mut on_progress,
                    TransferProgress {
                        phase: "uploading".into(),
                        current_file: chosen_name.clone(),
                        files_done: 0,
                        files_total: 1,
                        bytes_done: copied,
                        bytes_total: copied,
                        message: format!("uploading {chosen_name} to {dst_storage}"),
                    },
                );
                let target_dir_id = self.resolve_target_dir_id(&dst_driver, dst_dir_path).await?;
                let upload_res = dst_driver
                    .upload_file(&stage_file, &target_dir_id, &chosen_name)
                    .await;
                let _ = fs::remove_file(&stage_file);
                upload_res?;
                self.invalidate_storage_cache(dst_storage);

                emit_transfer_progress(
                    &mut on_progress,
                    TransferProgress {
                        phase: "completed".into(),
                        current_file: chosen_name.clone(),
                        files_done: 1,
                        files_total: 1,
                        bytes_done: copied,
                        bytes_total: copied,
                        message: "cloud-to-cloud bridge copy completed".into(),
                    },
                );
                Ok(BridgeCopyResult {
                    bytes_copied: copied,
                    files_copied: 1,
                    destination_path: format!(
                        "{}/{}",
                        dst_dir_path.trim_end_matches('/'),
                        chosen_name
                    ),
                    cancelled: false,
                })
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    async fn stream_download_to_file<F>(
        &self,
        storage: &str,
        url: &str,
        headers: &HashMap<String, String>,
        dest_file: &Path,
        display_name: &str,
        expected_total: u64,
        cancel: Option<&TransferCancelToken>,
        on_progress: &mut Option<F>,
    ) -> Result<(u64, bool)>
    where
        F: FnMut(TransferProgress),
    {
        let mut req = self.http_client_for_storage(storage).get(url);
        for (k, v) in headers {
            req = req.header(k, v);
        }
        let resp = req
            .send()
            .await
            .map_err(|e| HexError::Network(format!("bridge download failed: {e}")))?;
        if !resp.status().is_success() {
            return Err(HexError::Upstream {
                code: resp.status().as_u16() as i64,
                message: format!("bridge download HTTP {}", resp.status()),
            });
        }
        let total = resp.content_length().unwrap_or(expected_total);
        let mut out = File::create(dest_file).map_err(io_err)?;
        let mut stream = resp.bytes_stream();
        let mut done = 0u64;

        while let Some(chunk_res) = stream.next().await {
            if cancel.is_some_and(TransferCancelToken::is_cancelled) {
                return Ok((done, true));
            }
            let chunk =
                chunk_res.map_err(|e| HexError::Network(format!("bridge stream error: {e}")))?;
            out.write_all(&chunk).map_err(io_err)?;
            done += chunk.len() as u64;
            emit_transfer_progress(
                on_progress,
                TransferProgress {
                    phase: "downloading".into(),
                    current_file: display_name.to_owned(),
                    files_done: 0,
                    files_total: 1,
                    bytes_done: done,
                    bytes_total: total,
                    message: format!("downloading {display_name}"),
                },
            );
        }
        out.sync_all().map_err(io_err)?;
        Ok((done, false))
    }

    // -------------------------------------------------------------------------
    // Cross-Account 115 Rapid Transfer (Chat Fast Path -> SHA-1 Fallback)
    // -------------------------------------------------------------------------

    /// Cross-account 115 rapid transfer supporting multi-115 account routing:
    /// 1. Prefers Stage 2A `hexgate_p115::ChatTransferClient` (supports folders & batches up to 115 nodes).
    /// 2. Automatically falls back to SHA-1 rapid upload (+ status=7 Range SHA-1 challenge) when
    ///    chat transfer fails or hits daily send limit `43400012`.
    pub async fn p115_rapid_transfer<F>(
        &self,
        req: &P115RapidTransferRequest,
        cancel: Option<&TransferCancelToken>,
        mut on_progress: Option<F>,
    ) -> Result<P115RapidTransferResult>
    where
        F: FnMut(TransferProgress),
    {
        if req.files.is_empty() {
            return Err(HexError::InvalidInput("rapid transfer files list is empty".into()));
        }
        let source = self.resolve_115_driver(&req.source_account)?;
        let target = self.resolve_115_driver(&req.target_account)?;
        let target_dir_id = target.ensure_dir_path(&req.target_dir_path).await?;
        let target_children = target.list_dir(&target_dir_id).await.unwrap_or_default();

        // Bridge cooperative cancel token to Stage 2A `ChatCancelToken`.
        let chat_cancel = ChatCancelToken::new();
        if cancel.is_some_and(TransferCancelToken::is_cancelled) {
            chat_cancel.cancel();
            return Ok(P115RapidTransferResult {
                method_used: "chat".into(),
                total_items: req.files.len(),
                cancelled: true,
                ..Default::default()
            });
        }

        let mut chat_client = ChatTransferClient::new();
        if let Some(ref base) = req.chat_base_url {
            chat_client = chat_client.with_base_url(base.clone());
        }
        let mut chat_req = ChatTransferRequest::new(
            source.clone(),
            target.clone(),
            req.files.clone(),
            target_dir_id.clone(),
        );
        chat_req.existing_target_files = Some(target_children.clone());

        let chat_res = chat_client
            .transfer_with_callbacks(
                &chat_req,
                Some(&chat_cancel),
                Some(|p: hexgate_p115::ChatTransferProgress| {
                    if cancel.is_some_and(TransferCancelToken::is_cancelled) {
                        chat_cancel.cancel();
                    }
                    emit_transfer_progress(
                        &mut on_progress,
                        TransferProgress {
                            phase: p.phase,
                            current_file: String::new(),
                            files_done: p.processed_items,
                            files_total: p.total_items,
                            bytes_done: 0,
                            bytes_total: 0,
                            message: p.message,
                        },
                    );
                }),
            )
            .await;

        let fallback_reason = match chat_res {
            Ok(cr) => {
                self.invalidate_storage_cache(&req.target_account);
                return Ok(P115RapidTransferResult {
                    method_used: "chat".into(),
                    total_items: cr.total_items,
                    transferred: cr.transferred,
                    existed: cr.existed,
                    cancelled: cr.cancelled,
                    fallback_reason: String::new(),
                });
            }
            Err(err) => {
                if cancel.is_some_and(TransferCancelToken::is_cancelled) {
                    return Ok(P115RapidTransferResult {
                        method_used: "chat".into(),
                        total_items: req.files.len(),
                        cancelled: true,
                        ..Default::default()
                    });
                }
                if is_chat_send_limit_error(&err) {
                    format!("chat daily send limit reached (43400012): {err}")
                } else {
                    format!("chat transfer failed, falling back to sha1 rapid: {err}")
                }
            }
        };

        // Step 2: SHA-1 rapid upload fallback (single files; handles status=7 Range SHA-1 challenge).
        let existing_by_name: HashMap<&str, &VfsFile> = target_children
            .iter()
            .map(|c| (c.name.as_str(), c))
            .collect();

        let total_items = req.files.len();
        let mut transferred = 0usize;
        let mut existed = 0usize;

        for (idx, file) in req.files.iter().enumerate() {
            if cancel.is_some_and(TransferCancelToken::is_cancelled) {
                return Ok(P115RapidTransferResult {
                    method_used: "sha1_rapid".into(),
                    total_items,
                    transferred,
                    existed,
                    cancelled: true,
                    fallback_reason,
                });
            }
            if file.is_dir {
                return Err(HexError::InvalidInput(format!(
                    "SHA-1 rapid transfer fallback does not support directory '{}' ({fallback_reason})",
                    file.name
                )));
            }
            if let Some(child) = existing_by_name.get(file.name.as_str()) {
                if !child.is_dir
                    && !file.sha1.trim().is_empty()
                    && child.sha1.trim().eq_ignore_ascii_case(file.sha1.trim())
                {
                    existed += 1;
                    continue;
                }
                return Err(HexError::InvalidInput(format!(
                    "target directory already contains conflicting item: {}",
                    file.name
                )));
            }
            if file.size <= 0 || file.sha1.trim().is_empty() {
                return Err(HexError::InvalidInput(format!(
                    "source file missing size or sha1 for rapid transfer: {}",
                    file.name
                )));
            }

            emit_transfer_progress(
                &mut on_progress,
                TransferProgress {
                    phase: "sha1_rapid".into(),
                    current_file: file.name.clone(),
                    files_done: idx,
                    files_total: total_items,
                    bytes_done: 0,
                    bytes_total: file.size as u64,
                    message: format!("SHA-1 rapid uploading {}", file.name),
                },
            );

            let init = target
                .rapid_upload_single(
                    file.size as u64,
                    &file.name,
                    &target_dir_id,
                    file.sha1.trim(),
                    "",
                    "",
                )
                .await?;

            if init.status == 2 {
                transferred += 1;
            } else if init.status == 7 {
                if file.pick_code.trim().is_empty() {
                    return Err(HexError::InvalidInput(format!(
                        "115 requested range check but source file lacks pick_code: {}",
                        file.name
                    )));
                }
                let dl = source
                    .resolve_download(&file.pick_code, UA_115_DISK)
                    .await?;
                let sign_val =
                    sha1_range_from_download_url(&self.http, &dl.url, &dl.headers, &init.sign_check)
                        .await?;
                let retry = target
                    .rapid_upload_single(
                        file.size as u64,
                        &file.name,
                        &target_dir_id,
                        file.sha1.trim(),
                        &init.sign_key,
                        &sign_val,
                    )
                    .await?;
                if retry.status != 2 {
                    return Err(HexError::Upstream {
                        code: retry.status as i64,
                        message: format!(
                            "115 SHA-1 rapid upload failed after range challenge (status={})",
                            retry.status
                        ),
                    });
                }
                transferred += 1;
            } else {
                return Err(HexError::Upstream {
                    code: init.status as i64,
                    message: format!(
                        "115 SHA-1 rapid upload miss for {} (status={})",
                        file.name, init.status
                    ),
                });
            }
        }

        self.invalidate_storage_cache(&req.target_account);
        emit_transfer_progress(
            &mut on_progress,
            TransferProgress {
                phase: "completed".into(),
                current_file: String::new(),
                files_done: total_items,
                files_total: total_items,
                bytes_done: 0,
                bytes_total: 0,
                message: "SHA-1 rapid transfer fallback completed".into(),
            },
        );
        Ok(P115RapidTransferResult {
            method_used: "sha1_rapid".into(),
            total_items,
            transferred,
            existed,
            cancelled: false,
            fallback_reason,
        })
    }

    // -------------------------------------------------------------------------
    // Pending Deletion Recycle Bin, Share Transfer & Offline Downloads
    // -------------------------------------------------------------------------

    /// Queue a safe delayed deletion (default 24h cooling period) instead of immediate irreversible removal.
    #[allow(clippy::too_many_arguments)]
    pub async fn schedule_deletion(
        &self,
        storage: &str,
        remote_file_id: &str,
        remote_path: &str,
        local_path: &str,
        size_bytes: i64,
        reason: &str,
        delay_hours: i64,
    ) -> Result<i64> {
        let purge_after = (Utc::now() + ChronoDuration::hours(delay_hours.max(1))).to_rfc3339();
        let row = PendingDeletionRow {
            id: 0,
            source: "filemanager".into(),
            driver_name: storage.to_owned(),
            remote_file_id: remote_file_id.to_owned(),
            remote_path: remote_path.to_owned(),
            local_path: local_path.to_owned(),
            size_bytes,
            reason: reason.to_owned(),
            status: "pending".into(),
            purge_after,
            error_message: String::new(),
            created_at: String::new(),
            updated_at: String::new(),
        };
        self.store.enqueue_pending_deletion(&row).await
    }

    pub async fn purge_due_deletions(&self, limit: i64) -> Result<usize> {
        let due = self.store.list_due_pending_deletions(limit).await?;
        if due.is_empty() {
            return Ok(0);
        }

        let total_files = due.len();
        let total_bytes: i64 = due.iter().map(|r| r.size_bytes.max(0)).sum();
        if total_files > PURGE_CIRCUIT_BREAKER_FILES || total_bytes > PURGE_CIRCUIT_BREAKER_BYTES {
            warn!(
                total_files,
                total_bytes,
                max_files = PURGE_CIRCUIT_BREAKER_FILES,
                max_bytes = PURGE_CIRCUIT_BREAKER_BYTES,
                "pending deletion batch exceeded safety circuit breaker; refusing automatic purge"
            );
            return Err(HexError::InvalidInput(format!(
                "pending deletion circuit breaker triggered ({total_files} files, {total_bytes} bytes)"
            )));
        }

        let mut grouped: BTreeMap<String, Vec<PendingDeletionRow>> = BTreeMap::new();
        for item in due {
            grouped
                .entry(item.driver_name.clone())
                .or_default()
                .push(item);
        }

        let mut purged = 0usize;
        for (driver_name, rows) in grouped {
            let (remote_rows, local_only_rows): (Vec<_>, Vec<_>) = rows
                .into_iter()
                .partition(|r| !r.remote_file_id.trim().is_empty());

            for item in local_only_rows {
                let mut err_msg = String::new();
                if !item.local_path.is_empty()
                    && let Err(e) = tokio::fs::remove_file(&item.local_path).await
                    && e.kind() != std::io::ErrorKind::NotFound
                {
                    err_msg = e.to_string();
                }
                let status = if err_msg.is_empty() {
                    purged += 1;
                    "purged"
                } else {
                    "failed"
                };
                let _ = self
                    .store
                    .update_pending_deletion_status(item.id, status, &err_msg)
                    .await;
            }

            if remote_rows.is_empty() {
                continue;
            }

            let driver = match self.resolve_driver(&driver_name) {
                Ok(d) => d,
                Err(e) => {
                    let msg = e.to_string();
                    for item in remote_rows {
                        let _ = self
                            .store
                            .update_pending_deletion_status(item.id, "failed", &msg)
                            .await;
                    }
                    continue;
                }
            };

            let mut any_remote_deleted = false;
            for chunk in remote_rows.chunks(PURGE_BATCH_CHUNK) {
                let ids: Vec<String> = chunk.iter().map(|r| r.remote_file_id.clone()).collect();
                match driver.delete_files(&ids).await {
                    Ok(()) => {
                        any_remote_deleted = true;
                        for item in chunk {
                            if !item.local_path.is_empty() {
                                let _ = tokio::fs::remove_file(&item.local_path).await;
                            }
                            purged += 1;
                            let _ = self
                                .store
                                .update_pending_deletion_status(item.id, "purged", "")
                                .await;
                        }
                    }
                    Err(e) => {
                        let msg = e.to_string();
                        for item in chunk {
                            let _ = self
                                .store
                                .update_pending_deletion_status(item.id, "failed", &msg)
                                .await;
                        }
                        if e.is_rate_limited_or_risk() || e.is_auth() {
                            warn!(
                                driver = %driver_name,
                                error = %msg,
                                "aborting remaining pending deletion batches after rate-limit/risk/auth"
                            );
                            break;
                        }
                    }
                }
            }
            if any_remote_deleted {
                self.invalidate_storage_cache(&driver_name);
            }
        }
        Ok(purged)
    }

    pub async fn restore_pending_deletion(&self, id: i64) -> Result<()> {
        let item = self
            .store
            .get_pending_deletion(id)
            .await?
            .ok_or_else(|| HexError::NotFound(format!("pending deletion {id} not found")))?;
        if item.status != "pending" {
            return Err(HexError::InvalidInput(format!(
                "cannot restore pending deletion in status {}",
                item.status
            )));
        }
        self.store
            .update_pending_deletion_status(id, "restored", "")
            .await
    }

    pub async fn purge_single_deletion(&self, id: i64) -> Result<()> {
        let item = self
            .store
            .get_pending_deletion(id)
            .await?
            .ok_or_else(|| HexError::NotFound(format!("pending deletion {id} not found")))?;
        let mut err_msg = String::new();
        if !item.remote_file_id.trim().is_empty() {
            match self.resolve_driver(&item.driver_name) {
                Ok(driver) => {
                    if let Err(e) = driver
                        .delete_files(std::slice::from_ref(&item.remote_file_id))
                        .await
                    {
                        err_msg = e.to_string();
                    } else {
                        self.invalidate_storage_cache(&item.driver_name);
                    }
                }
                Err(e) => {
                    err_msg = e.to_string();
                }
            }
        }
        if !item.local_path.is_empty() && err_msg.is_empty() {
            let _ = tokio::fs::remove_file(&item.local_path).await;
        }
        let status = if err_msg.is_empty() { "purged" } else { "failed" };
        self.store
            .update_pending_deletion_status(id, status, &err_msg)
            .await
    }

    pub async fn share_transfer(
        &self,
        storage: &str,
        share_code: &str,
        receive_code: &str,
        target_dir: &str,
    ) -> Result<()> {
        let driver = self.resolve_driver(storage)?;
        let dir_id = self.resolve_target_dir_id(&driver, target_dir).await?;
        driver
            .receive_share(share_code, receive_code, &dir_id)
            .await?;
        self.invalidate_storage_cache(storage);
        Ok(())
    }

    pub async fn add_offline(
        &self,
        storage: &str,
        url: &str,
        target_dir_id: &str,
    ) -> Result<String> {
        let driver = self.resolve_driver(storage)?;
        let dir_id = self.resolve_target_dir_id(&driver, target_dir_id).await?;
        driver.add_offline_download(url, &dir_id).await
    }

    pub async fn add_offline_batch(
        &self,
        storage: &str,
        urls: &[String],
        target_dir: &str,
    ) -> Result<Vec<String>> {
        let driver = self.resolve_driver(storage)?;
        let dir_id = self.resolve_target_dir_id(&driver, target_dir).await?;
        driver.add_offline_downloads(urls, &dir_id).await
    }

    pub async fn space_info(&self, storage: &str) -> Result<SpaceInfo> {
        let driver = self.resolve_driver(storage)?;
        driver.space_info().await
    }
}

fn emit_transfer_progress<F: FnMut(TransferProgress)>(
    cb: &mut Option<F>,
    progress: TransferProgress,
) {
    if let Some(f) = cb.as_mut() {
        f(progress);
    }
}

fn resolve_transfer_filename(explicit: &str, from_dl: &str, src_path: &str) -> String {
    for cand in [
        explicit.trim(),
        from_dl.trim(),
        src_path.trim().rsplit('/').next().unwrap_or(""),
    ] {
        if !cand.is_empty() && cand != "." && cand != ".." {
            return cand.to_owned();
        }
    }
    "download.bin".to_owned()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::Path;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Mutex;

    use async_trait::async_trait;
    use hexgate_core::{BehaviorEvent, DownloadInfo, UploadOutcome};
    use hexgate_db::Database;

    struct MockFmDriver {
        list_calls: AtomicUsize,
        delete_batches: Mutex<Vec<Vec<String>>>,
        received_share_dirs: Mutex<Vec<String>>,
    }

    #[async_trait]
    impl StorageDriver for MockFmDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "mock115"
        }
        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            let id = match path {
                "/" => "0",
                "/Inbox" => "cid_inbox",
                _ => "cid_other",
            };
            Ok(VfsFile {
                id: id.into(),
                name: path.into(),
                path: path.into(),
                is_dir: true,
                ..Default::default()
            })
        }
        async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
            self.list_calls.fetch_add(1, Ordering::SeqCst);
            Ok(vec![VfsFile {
                id: "f1".into(),
                name: "movie.mkv".into(),
                ..Default::default()
            }])
        }
        async fn list_flat_tree(&self, _d: &str, _r: &str, _t: Option<u8>) -> Result<Vec<VfsFile>> {
            Ok(vec![])
        }
        async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
            unreachable!()
        }
        async fn mkdir(&self, _p: &str, _n: &str) -> Result<String> {
            Ok("cid_new".into())
        }
        async fn move_files(&self, _d: &str, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn batch_rename(&self, _r: &HashMap<String, String>) -> Result<()> {
            Ok(())
        }
        async fn delete_files(&self, ids: &[String]) -> Result<()> {
            self.delete_batches.lock().unwrap().push(ids.to_vec());
            Ok(())
        }
        async fn upload_file(&self, _l: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
            unreachable!()
        }
        async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
            Ok(vec![])
        }
        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
        async fn receive_share(&self, _sc: &str, _rc: &str, target_dir_id: &str) -> Result<()> {
            self.received_share_dirs
                .lock()
                .unwrap()
                .push(target_dir_id.to_owned());
            Ok(())
        }
    }

    #[tokio::test]
    async fn caches_directory_listing_and_resolves_share_target_path_to_cid() {
        let db = Database::open_in_memory().await.unwrap();
        let registry = DriverRegistry::new();
        let mock = Arc::new(MockFmDriver {
            list_calls: AtomicUsize::new(0),
            delete_batches: Mutex::new(Vec::new()),
            received_share_dirs: Mutex::new(Vec::new()),
        });
        registry.register("115", mock.clone());
        let fm = FileManagerService::new(registry, db.store());

        let _ = fm.list("115", "/Inbox").await.unwrap();
        let _ = fm.list("115", "/Inbox").await.unwrap();
        assert_eq!(mock.list_calls.load(Ordering::SeqCst), 1);

        let _ = fm.list_with_refresh("115", "/Inbox", true).await.unwrap();
        assert_eq!(mock.list_calls.load(Ordering::SeqCst), 2);

        fm.share_transfer("115", "sw123", "abcd", "/Inbox")
            .await
            .unwrap();
        assert_eq!(
            *mock.received_share_dirs.lock().unwrap(),
            vec!["cid_inbox".to_owned()]
        );
    }

    #[tokio::test]
    async fn purge_batches_remote_deletes_marks_missing_driver_failed_and_enforces_breaker() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let registry = DriverRegistry::new();
        let mock = Arc::new(MockFmDriver {
            list_calls: AtomicUsize::new(0),
            delete_batches: Mutex::new(Vec::new()),
            received_share_dirs: Mutex::new(Vec::new()),
        });
        registry.register("115", mock.clone());
        let fm = FileManagerService::new(registry, store.clone());

        let past = (Utc::now() - ChronoDuration::hours(2)).to_rfc3339();
        for i in 1..=3 {
            store
                .enqueue_pending_deletion(&PendingDeletionRow {
                    id: 0,
                    source: "test".into(),
                    driver_name: "115".into(),
                    remote_file_id: format!("fid_{i}"),
                    remote_path: format!("/a_{i}.mkv"),
                    local_path: String::new(),
                    size_bytes: 1024,
                    reason: "test".into(),
                    status: "pending".into(),
                    purge_after: past.clone(),
                    error_message: String::new(),
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await
                .unwrap();
        }
        let missing_id = store
            .enqueue_pending_deletion(&PendingDeletionRow {
                id: 0,
                source: "test".into(),
                driver_name: "nonexistent".into(),
                remote_file_id: "fid_missing".into(),
                remote_path: "/ghost.mkv".into(),
                local_path: String::new(),
                size_bytes: 1024,
                reason: "test".into(),
                status: "pending".into(),
                purge_after: past.clone(),
                error_message: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        let purged = fm.purge_due_deletions(50).await.unwrap();
        assert_eq!(purged, 3);
        {
            let batches = mock.delete_batches.lock().unwrap();
            assert_eq!(batches.len(), 1);
            assert_eq!(batches[0].len(), 3);
        }
        let missing_row = store.get_pending_deletion(missing_id).await.unwrap().unwrap();
        assert_eq!(missing_row.status, "failed");
        assert!(!missing_row.error_message.is_empty());

        store
            .enqueue_pending_deletion(&PendingDeletionRow {
                id: 0,
                source: "test".into(),
                driver_name: "115".into(),
                remote_file_id: "fid_huge".into(),
                remote_path: "/huge.mkv".into(),
                local_path: String::new(),
                size_bytes: PURGE_CIRCUIT_BREAKER_BYTES + 1,
                reason: "test".into(),
                status: "pending".into(),
                purge_after: past,
                error_message: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        assert!(fm.purge_due_deletions(50).await.is_err());
    }
}
