//! Storages, unified multi-driver file manager (local multi-root + cloud drivers + 115),
//! streaming cross-driver `bridge-copy`, cross-account `115/rapid-transfer`, manual organize,
//! share transfers, and delayed pending deletions recycle bin.

use std::collections::{BTreeMap, HashSet};
use std::path::{Path as StdPath, PathBuf};
use std::sync::{Arc, Mutex, OnceLock};

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post};
use axum::{Json, Router};
use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::config::DEFAULT_TRANSFER_INBOX_DIR;
use hexgate_core::{normalize_cloud_path, HexgateConfig, StorageDriver, VfsFile};
use hexgate_db::{
    binding_scope_for_strm_task, MediaPipelineJobRow, PendingDeletionRow, ShareTransferSnapshotRow,
};
use hexgate_organizer::{
    LocalOrganizer, LocalOrganizerOptions, OrganizeRunOptions, OrganizerEngine,
};
use hexgate_services::{
    P115RapidTransferRequest, TransferCancelToken, TransferEndpoint, TransferProgress,
};
use hexgate_strm::{resolve_strm_output_path, StrmRunOptions};
use hexgate_subscription::{extract_115_share_code, inspect_resource_links};
use hexgate_upload::TaskKind;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use uuid::Uuid;

use crate::auth::AdminAuth;
use crate::routes::{api_err, api_ok, verify_webhook_or_admin};
use crate::state::AppState;

// =============================================================================
// Runtime Tracking for Bridge Copy & 115 Rapid Transfer Tasks
// =============================================================================

#[derive(Debug, Clone, Default, Serialize)]
struct RapidTransferStatus {
    running: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    task_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    source_name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    target_name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    method_used: String,
    total: usize,
    processed: usize,
    transferred: usize,
    existed: usize,
    failed: usize,
    #[serde(skip_serializing_if = "String::is_empty")]
    message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    started_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    ended_at: Option<String>,
}

#[derive(Default)]
struct RapidTransferRuntime {
    status: RapidTransferStatus,
    cancel: Option<TransferCancelToken>,
}

#[derive(Debug, Clone, Default, Serialize)]
struct BridgeCopyStatus {
    task_id: String,
    running: bool,
    phase: String,
    current_file: String,
    files_done: usize,
    files_total: usize,
    bytes_done: u64,
    bytes_total: u64,
    downloaded: usize,
    uploaded: usize,
    failed: usize,
    failures: Vec<String>,
    cancelled: bool,
    message: String,
    started_at: Option<String>,
    ended_at: Option<String>,
}

struct BridgeCopyEntry {
    status: BridgeCopyStatus,
    cancel: TransferCancelToken,
}

static RAPID_TRANSFER_STATE: OnceLock<Mutex<RapidTransferRuntime>> = OnceLock::new();
static BRIDGE_COPY_TASKS: OnceLock<DashMap<String, BridgeCopyEntry>> = OnceLock::new();
static LATEST_BRIDGE_TASK_ID: OnceLock<Mutex<Option<String>>> = OnceLock::new();

fn rapid_state() -> &'static Mutex<RapidTransferRuntime> {
    RAPID_TRANSFER_STATE.get_or_init(|| Mutex::new(RapidTransferRuntime::default()))
}

fn bridge_tasks() -> &'static DashMap<String, BridgeCopyEntry> {
    BRIDGE_COPY_TASKS.get_or_init(DashMap::new)
}

fn latest_bridge_id() -> &'static Mutex<Option<String>> {
    LATEST_BRIDGE_TASK_ID.get_or_init(|| Mutex::new(None))
}

pub fn routes() -> Router<AppState> {
    Router::new()
        // Storage management
        .route("/api/storages", get(list_storages))
        .route("/api/storages/test", post(test_storage))
        .route("/api/storages/folders", get(list_storage_folders))
        .route("/api/delete-storage/{name}", delete(delete_storage))
        // Share transfer (public webhook + authed)
        .route(
            "/api/share-transfer",
            get(public_share_transfer_get).post(public_share_transfer_post),
        )
        .route(
            "/api/organizer/share-transfer",
            get(files_share_transfer_get).post(files_share_transfer),
        )
        // Unified File Manager roots & legacy endpoints
        .route("/api/files/roots", get(files_roots))
        .route("/api/files/list", get(files_list))
        .route("/api/files/mkdir", post(files_mkdir))
        .route("/api/files/rename", post(files_rename))
        .route("/api/files/move", post(files_move))
        .route("/api/files/copy", post(files_copy))
        .route("/api/files/delete", post(files_delete))
        .route("/api/files/share-transfer", post(files_share_transfer))
        .route("/api/files/offline", post(files_offline))
        .route("/api/files/space", get(files_space))
        // Cross-driver Bridge Copy, Organize & 115 Rapid Transfer
        .route("/api/files/bridge-copy", post(files_bridge_copy))
        .route(
            "/api/files/bridge-copy/status",
            get(files_bridge_copy_status_latest),
        )
        .route(
            "/api/files/bridge-copy/{task_id}/status",
            get(files_bridge_copy_status_by_id),
        )
        .route(
            "/api/files/bridge-copy/cancel",
            post(files_bridge_copy_cancel_latest),
        )
        .route(
            "/api/files/bridge-copy/{task_id}/cancel",
            post(files_bridge_copy_cancel_by_id),
        )
        .route("/api/files/organize", post(files_organize))
        .route("/api/files/115/rapid-transfer", post(files_rapid_transfer))
        .route(
            "/api/files/115/rapid-transfer/status",
            get(files_rapid_transfer_status),
        )
        .route(
            "/api/files/115/rapid-transfer/cancel",
            post(files_rapid_transfer_cancel),
        )
        // Go-parity source-scoped File Manager endpoints
        .route("/api/files/{source}/list", get(files_list_scoped))
        .route("/api/files/{source}/mkdir", post(files_mkdir_scoped))
        .route("/api/files/{source}/rename", post(files_rename_scoped))
        .route("/api/files/{source}/move", post(files_move_scoped))
        .route("/api/files/{source}/copy", post(files_copy_scoped))
        .route("/api/files/{source}/delete", post(files_delete_scoped))
        .route("/api/files/{source}", delete(files_delete_scoped))
        // Pending Deletions Recycle Bin
        .route("/api/deletions/pending", get(list_pending_deletions))
        .route("/api/deletions/pending/purge", post(purge_due_deletions))
        .route(
            "/api/deletions/pending/purge-due",
            post(purge_due_deletions),
        )
        .route(
            "/api/deletions/pending/{id}/restore",
            post(restore_pending_deletion),
        )
        .route(
            "/api/deletions/pending/{id}/purge",
            post(purge_single_deletion),
        )
}

// =============================================================================
// Storage Management
// =============================================================================

async fn list_storages(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let cfg = state.config_snapshot();
    let default_storage = cfg.subscription.default_storage_id.trim().to_owned();
    let mut items = Vec::new();
    let mut seen = HashSet::new();

    for inst in &cfg.plugins.instances {
        if inst.normalized_category() != "storage" {
            continue;
        }
        let id = if inst.id.trim().is_empty() {
            inst.name.trim().to_owned()
        } else {
            inst.id.trim().to_owned()
        };
        let name = if inst.name.trim().is_empty() {
            id.clone()
        } else {
            inst.name.trim().to_owned()
        };
        if id.is_empty() || !seen.insert(id.to_ascii_lowercase()) {
            continue;
        }
        let host = reqwest::Url::parse(inst.base_url.trim())
            .ok()
            .and_then(|u| u.host_str().map(str::to_owned))
            .unwrap_or_default();
        let account_label = match (!inst.username.trim().is_empty(), !host.is_empty()) {
            (true, true) => format!("{} @ {}", inst.username.trim(), host),
            (true, false) => inst.username.trim().to_owned(),
            (false, true) => host,
            (false, false) => inst.root_path.trim().to_owned(),
        };
        let is_default = inst.enabled
            && !default_storage.is_empty()
            && (default_storage.eq_ignore_ascii_case(&id)
                || default_storage.eq_ignore_ascii_case(&name));
        items.push(json!({
            "id": id,
            "name": name,
            "type": inst.plugin_type,
            "enabled": inst.enabled,
            "base_url": inst.base_url,
            "root_path": inst.root_path,
            "username": inst.username,
            "account_label": account_label,
            "is_default": is_default,
            "stream_mode": inst.stream_mode,
            "insecure_tls": inst.insecure_tls,
        }));
    }

    // Group logical main 115 accounts by UID
    let mut main_groups: BTreeMap<String, (String, String, Vec<String>)> = BTreeMap::new();
    for (idx, c) in cfg.cookies.main_cookies.iter().enumerate() {
        if !c.enabled || c.cookie.trim().is_empty() {
            continue;
        }
        let name = if c.name.trim().is_empty() {
            format!("主账号 #{}", idx + 1)
        } else {
            c.name.trim().to_owned()
        };
        let uid = c.uid().map(|u| u.to_string()).unwrap_or_default();
        let group_key = if !uid.is_empty() {
            format!("uid:{uid}")
        } else {
            format!("name:{}", name.to_ascii_lowercase())
        };
        let entry = main_groups
            .entry(group_key)
            .or_insert_with(|| (name.clone(), uid.clone(), Vec::new()));
        if !entry.2.contains(&name) {
            entry.2.push(name);
        }
    }

    for (_, (name, uid, aliases)) in main_groups {
        if !seen.insert(name.to_ascii_lowercase()) {
            continue;
        }
        let count = aliases.len();
        let account_label = match (!uid.is_empty(), count > 1) {
            (true, true) => format!("UID {uid} · {count}终端"),
            (true, false) => format!("UID {uid}"),
            (false, true) => format!("{count}个终端"),
            (false, false) => String::new(),
        };
        let is_default = !default_storage.is_empty()
            && (default_storage.eq_ignore_ascii_case(&name)
                || aliases
                    .iter()
                    .any(|a| default_storage.eq_ignore_ascii_case(a)));
        items.push(json!({
            "id": name,
            "name": name,
            "type": "115",
            "enabled": true,
            "uid": uid,
            "cookie_count": count,
            "account_label": account_label,
            "is_default": is_default,
            "aliases": aliases,
        }));
    }

    // Include any runtime-registered drivers not already represented
    for drv in state.drivers.list() {
        if seen.insert(drv.name.to_ascii_lowercase()) {
            items.push(json!({
                "id": drv.name,
                "name": drv.name,
                "type": drv.kind.as_str(),
                "enabled": true,
            }));
        }
    }

    api_ok(json!({ "storages": items }))
}

#[derive(Deserialize)]
struct TestStorageReq {
    #[serde(default, alias = "id", alias = "name", alias = "driver_name")]
    storage: String,
    #[serde(default, rename = "type", alias = "plugin_type")]
    storage_type: String,
    #[serde(default)]
    base_url: String,
    #[serde(default)]
    root_path: String,
    #[serde(default)]
    username: String,
    #[serde(default)]
    password: String,
    #[serde(default)]
    token: String,
    #[serde(default)]
    insecure_tls: bool,
}

async fn test_storage(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<TestStorageReq>,
) -> Response {
    // Try ephemeral WebDAV / OpenList test if explicit base_url is supplied
    let kind = req.storage_type.trim().to_ascii_lowercase();
    if !req.base_url.trim().is_empty() && matches!(kind.as_str(), "webdav" | "openlist" | "alist") {
        let root_path = if req.root_path.trim().is_empty() {
            "/".to_owned()
        } else {
            req.root_path.trim().to_owned()
        };
        let drv: Arc<dyn StorageDriver> = if kind == "webdav" {
            Arc::new(hexgate_drivers::WebDavDriver::new_with_config(
                hexgate_drivers::WebDavConfig {
                    name: req.storage.clone(),
                    base_url: req.base_url.clone(),
                    root_path: root_path.clone(),
                    username: req.username.clone(),
                    password: req.password.clone(),
                    token: req.token.clone(),
                    stream_mode: String::new(),
                    insecure_tls: req.insecure_tls,
                },
            ))
        } else {
            Arc::new(hexgate_drivers::OpenListDriver::new_with_config(
                hexgate_drivers::OpenListConfig {
                    name: req.storage.clone(),
                    base_url: req.base_url.clone(),
                    root_path: root_path.clone(),
                    username: req.username.clone(),
                    password: req.password.clone(),
                    token: req.token.clone(),
                    stream_mode: String::new(),
                    insecure_tls: req.insecure_tls,
                },
            ))
        };
        return match drv.get_dir_by_path("/").await {
            Ok(root_dir) => match drv.list_dir(&root_dir.id).await {
                Ok(entries) => api_ok(json!({
                    "ok": true,
                    "name": req.storage,
                    "type": kind,
                    "root_entries": entries.len(),
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, format!("连接失败: {e}")),
            },
            Err(e) => api_err(StatusCode::BAD_GATEWAY, format!("连接失败: {e}")),
        };
    }

    match state.services.filemanager.space_info(&req.storage).await {
        Ok(info) => api_ok(json!({ "ok": true, "name": req.storage, "space": info })),
        Err(_) => match state.services.filemanager.list(&req.storage, "/").await {
            Ok(entries) => api_ok(json!({
                "ok": true,
                "name": req.storage,
                "root_entries": entries.len(),
            })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        },
    }
}

async fn list_storage_folders(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    let storage = q.effective_storage();
    let clean_path = clean_rel_path(&q.path);
    let lookup_path = if clean_path.is_empty() {
        "/".to_owned()
    } else {
        format!("/{clean_path}")
    };

    let current = match state.services.filemanager.stat(&storage, &lookup_path).await {
        Ok(f) => f,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("目录不存在: {e}")),
    };
    let entries = match state
        .services
        .filemanager
        .list_with_refresh(&storage, &lookup_path, q.refresh)
        .await
    {
        Ok(list) => list,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, format!("读取目录失败: {e}")),
    };

    let mut folders: Vec<Value> = entries
        .into_iter()
        .filter(|e| e.is_dir)
        .map(|f| {
            let child_path = if clean_path.is_empty() {
                f.name.clone()
            } else {
                format!("{clean_path}/{}", f.name)
            };
            json!({
                "id": f.id,
                "name": f.name,
                "path": child_path,
            })
        })
        .collect();
    folders.sort_by(|a, b| {
        let na = a["name"].as_str().unwrap_or("").to_ascii_lowercase();
        let nb = b["name"].as_str().unwrap_or("").to_ascii_lowercase();
        na.cmp(&nb)
    });

    let driver_type = state
        .drivers
        .get(&storage)
        .map(|d| d.kind().as_str().to_owned())
        .unwrap_or_else(|| "115".to_owned());

    api_ok(json!({
        "path": clean_path,
        "id": current.id,
        "driver_name": storage,
        "driver_type": driver_type,
        "folders": folders,
    }))
}

async fn delete_storage(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(name): Path<String>,
) -> Response {
    state.drivers.unregister(&name);
    api_ok(json!({ "deleted": name }))
}

// =============================================================================
// File Manager Roots, List & Search
// =============================================================================

fn clean_rel_path(raw: &str) -> String {
    raw.trim()
        .replace('\\', "/")
        .trim_matches('/')
        .to_owned()
}

fn format_managed_cloud_file(f: VfsFile, parent_rel: &str, parent_id: &str) -> Value {
    let rel_path = if !f.path.trim().is_empty() {
        clean_rel_path(&f.path)
    } else if parent_rel.is_empty() {
        f.name.clone()
    } else {
        format!("{parent_rel}/{}", f.name)
    };
    let pid = if !f.parent_id.trim().is_empty() {
        f.parent_id
    } else {
        parent_id.to_owned()
    };
    let modified_at = f.modified_at.map(|dt| dt.timestamp()).unwrap_or(0);
    json!({
        "id": f.id,
        "name": f.name,
        "path": rel_path,
        "parent_id": pid,
        "is_dir": f.is_dir,
        "size": f.size,
        "modified_at": modified_at,
        "pick_code": f.pick_code,
        "sha1": f.sha1,
    })
}

async fn files_roots(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let cfg = state.config_snapshot();
    let local_roots: Vec<Value> = state
        .services
        .filemanager
        .local()
        .roots()
        .into_iter()
        .map(|r| json!({ "name": r.name }))
        .collect();

    let mut accounts_115 = Vec::new();
    let mut cloud_storages = Vec::new();
    let mut seen_ids = HashSet::new();

    // 115 Main accounts
    for (idx, c) in cfg.cookies.main_cookies.iter().enumerate() {
        if !c.enabled || c.cookie.trim().is_empty() {
            continue;
        }
        let name = if c.name.trim().is_empty() {
            format!("主账号 #{}", idx + 1)
        } else {
            c.name.trim().to_owned()
        };
        let uid = c.uid().map(|u| u.to_string()).unwrap_or_default();
        if !seen_ids.insert(name.to_ascii_lowercase()) {
            continue;
        }
        accounts_115.push(json!({
            "id": name,
            "name": name,
            "role": "admin",
            "uid": uid,
            "cookie_count": 1,
            "aliases": [name],
        }));
        cloud_storages.push(json!({
            "id": name,
            "name": name,
            "role": "admin",
            "type": "115",
            "uid": uid,
            "cookie_count": 1,
        }));
    }

    // 115 Guest accounts
    for (idx, c) in cfg.cookies.guest_cookies.iter().enumerate() {
        if !c.enabled || c.cookie.trim().is_empty() {
            continue;
        }
        let name = if c.name.trim().is_empty() {
            format!("访客账号 #{}", idx + 1)
        } else {
            c.name.trim().to_owned()
        };
        let uid = c.uid().map(|u| u.to_string()).unwrap_or_default();
        if !seen_ids.insert(name.to_ascii_lowercase()) {
            continue;
        }
        accounts_115.push(json!({
            "id": name,
            "name": name,
            "role": "guest",
            "uid": uid,
            "cookie_count": 1,
            "aliases": [name],
        }));
        cloud_storages.push(json!({
            "id": name,
            "name": name,
            "role": "guest",
            "type": "115",
            "uid": uid,
            "cookie_count": 1,
        }));
    }

    // Configured storage plugins
    for inst in cfg
        .plugins
        .instances
        .iter()
        .filter(|i| i.enabled && i.normalized_category() == "storage")
    {
        let id = if inst.id.trim().is_empty() {
            inst.name.trim().to_owned()
        } else {
            inst.id.trim().to_owned()
        };
        let name = if inst.name.trim().is_empty() {
            id.clone()
        } else {
            inst.name.trim().to_owned()
        };
        if id.is_empty() || !seen_ids.insert(id.to_ascii_lowercase()) {
            continue;
        }
        cloud_storages.push(json!({
            "id": id,
            "name": name,
            "type": inst.plugin_type,
        }));
    }

    // Any remaining runtime drivers
    let runtime_drivers = state.drivers.list();
    for drv in &runtime_drivers {
        if drv.kind == hexgate_core::VfsKind::Local {
            continue;
        }
        if seen_ids.insert(drv.name.to_ascii_lowercase()) {
            cloud_storages.push(json!({
                "id": drv.name,
                "name": drv.name,
                "type": drv.kind.as_str(),
            }));
        }
    }

    api_ok(json!({
        "local_roots": local_roots,
        "accounts_115": accounts_115,
        "cloud_storages": cloud_storages,
        "roots": runtime_drivers,
    }))
}

#[derive(Deserialize, Default)]
struct StoragePathQuery {
    #[serde(default)]
    storage: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    root: String,
    #[serde(default)]
    path: String,
    #[serde(default)]
    query: String,
    #[serde(default)]
    refresh: bool,
}

impl StoragePathQuery {
    fn effective_storage(&self) -> String {
        if !self.driver_name.trim().is_empty() {
            self.driver_name.trim().to_owned()
        } else if !self.storage.trim().is_empty() {
            self.storage.trim().to_owned()
        } else {
            String::new()
        }
    }
}

fn resolve_local_root_name(state: &AppState, requested: &str) -> String {
    let trimmed = requested.trim();
    if !trimmed.is_empty() {
        return trimmed.to_owned();
    }
    state
        .services
        .filemanager
        .local()
        .roots()
        .first()
        .map(|r| r.name.clone())
        .unwrap_or_default()
}

fn resolve_cloud_storage_name(source: &str, driver_name: &str, storage: &str) -> String {
    if !driver_name.trim().is_empty() {
        return driver_name.trim().to_owned();
    }
    if !storage.trim().is_empty() {
        return storage.trim().to_owned();
    }
    let src = source.trim();
    if src.is_empty() || src.eq_ignore_ascii_case("cloud") {
        "115".to_owned()
    } else {
        src.to_owned()
    }
}

async fn files_list(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    let storage = q.effective_storage();
    if !q.query.trim().is_empty() && storage.is_empty() {
        return match state
            .services
            .filemanager
            .search_all_drivers(&q.query, 50)
            .await
        {
            Ok(hits) => api_ok(json!({ "hits": hits, "files": hits.iter().map(|h| &h.entry).collect::<Vec<_>>() })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        };
    }

    let path = if q.path.trim().is_empty() {
        "/".to_owned()
    } else {
        normalize_cloud_path(&q.path)
    };
    let entries = if !q.query.trim().is_empty() {
        state
            .services
            .filemanager
            .search(&storage, &path, &q.query)
            .await
    } else {
        state
            .services
            .filemanager
            .list_with_refresh(&storage, &path, q.refresh)
            .await
    };
    match entries {
        Ok(files) => api_ok(json!({ "files": files })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_list_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    let src_lower = source.trim().to_ascii_lowercase();

    // Cross-driver search via `/api/files/all/list?query=...` or `/api/files/search/list?query=...`
    if matches!(src_lower.as_str(), "all" | "search") && !q.query.trim().is_empty() {
        return match state
            .services
            .filemanager
            .search_all_drivers(&q.query, 50)
            .await
        {
            Ok(hits) => api_ok(json!({ "source": source, "hits": hits })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        };
    }

    // Local multi-root file listing
    if src_lower == "local" {
        let root_name = resolve_local_root_name(&state, &q.root);
        return match state
            .services
            .filemanager
            .local()
            .list(&root_name, &q.path, &q.query)
        {
            Ok(entries) => {
                let files: Vec<Value> = entries
                    .into_iter()
                    .map(|e| {
                        json!({
                            "id": e.path,
                            "name": e.name,
                            "path": e.path,
                            "is_dir": e.is_dir,
                            "size": e.size,
                            "modified_at": e.modified_at,
                        })
                    })
                    .collect();
                api_ok(json!({ "source": "local", "root": root_name, "files": files }))
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }

    // Cloud / 115 / named driver listing (with optional `?query=` filter)
    let storage = resolve_cloud_storage_name(&source, &q.driver_name, &q.storage);
    let clean_path = clean_rel_path(&q.path);
    let lookup_path = if clean_path.is_empty() {
        "/".to_owned()
    } else {
        format!("/{clean_path}")
    };

    let entries = match state
        .services
        .filemanager
        .list_with_refresh(&storage, &lookup_path, q.refresh)
        .await
    {
        Ok(list) => list,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    };

    let query_lower = q.query.trim().to_ascii_lowercase();
    let mut files: Vec<VfsFile> = if query_lower.is_empty() {
        entries
    } else {
        entries
            .into_iter()
            .filter(|f| {
                f.name.to_ascii_lowercase().contains(&query_lower)
                    || f.path.to_ascii_lowercase().contains(&query_lower)
            })
            .collect()
    };
    files.sort_by(|a, b| {
        b.is_dir
            .cmp(&a.is_dir)
            .then_with(|| a.name.to_ascii_lowercase().cmp(&b.name.to_ascii_lowercase()))
    });

    let formatted: Vec<Value> = files
        .into_iter()
        .map(|f| format_managed_cloud_file(f, &clean_path, ""))
        .collect();
    let storage_type = state
        .drivers
        .get(&storage)
        .map(|d| d.kind().as_str().to_owned())
        .unwrap_or_else(|| "115".to_owned());

    api_ok(json!({
        "source": source,
        "driver_name": storage,
        "storage_type": storage_type,
        "cached": false,
        "files": formatted,
    }))
}

// =============================================================================
// File Mutations (mkdir, rename, move, copy, delete) — Go & Rust Field Compat
// =============================================================================

#[derive(Deserialize)]
struct MkdirReq {
    #[serde(default)]
    storage: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    root: String,
    #[serde(default)]
    parent_id: String,
    #[serde(default)]
    path: String,
    #[serde(default)]
    name: String,
}

async fn files_mkdir(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MkdirReq>,
) -> Response {
    let source = if !req.root.trim().is_empty() {
        "local"
    } else {
        "cloud"
    };
    files_mkdir_inner(&state, source, req).await
}

async fn files_mkdir_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<MkdirReq>,
) -> Response {
    files_mkdir_inner(&state, &source, req).await
}

async fn files_mkdir_inner(state: &AppState, source: &str, req: MkdirReq) -> Response {
    if source.trim().eq_ignore_ascii_case("local") {
        let root = resolve_local_root_name(state, &req.root);
        let (parent, name) = if !req.name.trim().is_empty() {
            (req.path.clone(), req.name.trim().to_owned())
        } else {
            let clean = clean_rel_path(&req.path);
            match clean.rsplit_once('/') {
                Some((p, n)) => (p.to_owned(), n.to_owned()),
                None => (String::new(), clean),
            }
        };
        return match state.services.filemanager.local().mkdir(&root, &parent, &name) {
            Ok(()) => {
                state.emit_system_log(
                    "info",
                    "file",
                    format!("已在本地「{root}」新建目录「{name}」"),
                    None,
                );
                api_ok(json!({ "ok": true, "message": "新建目录完成" }))
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }

    let storage = resolve_cloud_storage_name(source, &req.driver_name, &req.storage);
    if !req.parent_id.trim().is_empty() && !req.name.trim().is_empty() && req.path.trim().is_empty() {
        let Some(driver) = state.drivers.get(&storage) else {
            return api_err(StatusCode::NOT_FOUND, format!("storage driver not found: {storage}"));
        };
        return match driver.mkdir(req.parent_id.trim(), req.name.trim()).await {
            Ok(id) => {
                state.emit_system_log(
                    "info",
                    "file",
                    format!("已在存储「{storage}」新建目录「{}」", req.name.trim()),
                    None,
                );
                api_ok(json!({ "id": id, "ok": true, "message": "新建目录完成" }))
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        };
    }
    let target_path = if !req.name.trim().is_empty() {
        let base = clean_rel_path(&req.path);
        if base.is_empty() {
            format!("/{}", req.name.trim())
        } else {
            format!("/{}/{}", base, req.name.trim())
        }
    } else {
        normalize_cloud_path(&req.path)
    };

    match state.services.filemanager.mkdir(&storage, &target_path).await {
        Ok(id) => {
            state.emit_system_log(
                "info",
                "file",
                format!("已在存储「{storage}」新建目录「{target_path}」"),
                None,
            );
            api_ok(json!({ "id": id, "ok": true, "message": "新建目录完成" }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RenameReq {
    #[serde(default)]
    storage: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    root: String,
    #[serde(default)]
    file_id: String,
    #[serde(default)]
    ids: Vec<String>,
    #[serde(default)]
    path: String,
    #[serde(default, alias = "name")]
    new_name: String,
}

async fn files_rename(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RenameReq>,
) -> Response {
    let source = if !req.root.trim().is_empty() {
        "local"
    } else {
        "cloud"
    };
    files_rename_inner(&state, source, req).await
}

async fn files_rename_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<RenameReq>,
) -> Response {
    files_rename_inner(&state, &source, req).await
}

async fn files_rename_inner(state: &AppState, source: &str, req: RenameReq) -> Response {
    let new_name = req.new_name.trim();
    if new_name.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "新名称不能为空");
    }
    if source.trim().eq_ignore_ascii_case("local") {
        let root = resolve_local_root_name(state, &req.root);
        return match state
            .services
            .filemanager
            .local()
            .rename(&root, &req.path, new_name)
        {
            Ok(()) => {
                state.emit_system_log(
                    "info",
                    "file",
                    format!("已将本地「{}」重命名为「{new_name}」", req.path),
                    None,
                );
                api_ok(json!({ "ok": true, "message": "重命名完成" }))
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }

    let storage = resolve_cloud_storage_name(source, &req.driver_name, &req.storage);
    let target_id = if !req.file_id.trim().is_empty() {
        req.file_id.trim().to_owned()
    } else if let Some(first) = req.ids.iter().find(|s| !s.trim().is_empty()) {
        first.trim().to_owned()
    } else if !req.path.trim().is_empty() {
        normalize_cloud_path(&req.path)
    } else {
        return api_err(StatusCode::BAD_REQUEST, "未选择要重命名的文件");
    };

    match state
        .services
        .filemanager
        .rename(&storage, &target_id, new_name)
        .await
    {
        Ok(()) => {
            state.emit_system_log(
                "info",
                "file",
                format!("已将存储「{storage}」中的项目重命名为「{new_name}」"),
                None,
            );
            api_ok(json!({ "ok": true, "message": "重命名完成" }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct MoveCopyReq {
    #[serde(default)]
    storage: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    root: String,
    #[serde(default)]
    file_ids: Vec<String>,
    #[serde(default)]
    ids: Vec<String>,
    #[serde(default)]
    paths: Vec<String>,
    #[serde(default, alias = "target_dir", alias = "destination")]
    target_dir_id: String,
}

impl MoveCopyReq {
    fn cloud_refs(&self) -> Vec<String> {
        let from_ids: Vec<String> = if !self.file_ids.is_empty() {
            self.file_ids.clone()
        } else {
            self.ids.clone()
        };
        let clean_ids: Vec<String> = from_ids
            .into_iter()
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty())
            .collect();
        if !clean_ids.is_empty() {
            return clean_ids;
        }
        self.paths
            .iter()
            .map(|p| normalize_cloud_path(p))
            .filter(|p| !p.is_empty() && p != "/")
            .collect()
    }
}

async fn files_move(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    let source = if !req.root.trim().is_empty() {
        "local"
    } else {
        "cloud"
    };
    files_transfer_inner(&state, source, req, true).await
}

async fn files_move_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    files_transfer_inner(&state, &source, req, true).await
}

async fn files_copy(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    let source = if !req.root.trim().is_empty() {
        "local"
    } else {
        "cloud"
    };
    files_transfer_inner(&state, source, req, false).await
}

async fn files_copy_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    files_transfer_inner(&state, &source, req, false).await
}

async fn files_transfer_inner(
    state: &AppState,
    source: &str,
    req: MoveCopyReq,
    is_move: bool,
) -> Response {
    let action_cn = if is_move { "移动" } else { "复制" };
    if source.trim().eq_ignore_ascii_case("local") {
        let root = resolve_local_root_name(state, &req.root);
        let paths = if !req.paths.is_empty() {
            req.paths.clone()
        } else {
            req.file_ids.clone()
        };
        if paths.is_empty() {
            return api_err(StatusCode::BAD_REQUEST, "未选择文件");
        }
        let res = if is_move {
            state
                .services
                .filemanager
                .local()
                .move_paths(&root, &paths, &req.target_dir_id)
        } else {
            state
                .services
                .filemanager
                .local()
                .copy(&root, &paths, &req.target_dir_id)
        };
        return match res {
            Ok(()) => {
                state.emit_system_log(
                    "info",
                    "file",
                    format!("已将本地 {} 个项目{action_cn}至「{}」", paths.len(), req.target_dir_id),
                    None,
                );
                api_ok(json!({ "ok": true, "message": format!("{action_cn}完成") }))
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }

    let storage = resolve_cloud_storage_name(source, &req.driver_name, &req.storage);
    let refs = req.cloud_refs();
    if refs.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "未选择文件");
    }
    let target_dir = if req.target_dir_id.trim().is_empty() {
        "/".to_owned()
    } else if req.target_dir_id.trim().contains('/') || req.target_dir_id.trim().starts_with('/') {
        normalize_cloud_path(&req.target_dir_id)
    } else {
        // Could be either a 115 folder ID or a single-segment relative directory name;
        // numeric IDs go straight through, otherwise resolve as cloud path.
        let t = req.target_dir_id.trim();
        if t.bytes().all(|b| b.is_ascii_digit()) {
            t.to_owned()
        } else {
            format!("/{t}")
        }
    };

    let res = if is_move {
        state
            .services
            .filemanager
            .move_files(&storage, &refs, &target_dir)
            .await
    } else {
        state
            .services
            .filemanager
            .copy_files(&storage, &refs, &target_dir)
            .await
    };
    match res {
        Ok(()) => {
            state.emit_system_log(
                "info",
                "file",
                format!("已将存储「{storage}」中的 {} 个项目{action_cn}至「{target_dir}」", refs.len()),
                None,
            );
            api_ok(json!({ "ok": true, "message": format!("{action_cn}完成") }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DeleteFilesReq {
    #[serde(default)]
    storage: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    root: String,
    #[serde(default)]
    file_ids: Vec<String>,
    #[serde(default)]
    ids: Vec<String>,
    #[serde(default)]
    paths: Vec<String>,
    #[serde(default)]
    immediate: Option<bool>,
    #[serde(default)]
    reason: String,
}

async fn files_delete(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<DeleteFilesReq>,
) -> Response {
    let source = if !req.root.trim().is_empty() {
        "local"
    } else {
        "cloud"
    };
    // Legacy `/api/files/delete` defaults to immediate=false unless specified, preserving recycle bin behavior.
    let immediate = req.immediate.unwrap_or(false);
    files_delete_inner(&state, source, req, immediate).await
}

async fn files_delete_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<DeleteFilesReq>,
) -> Response {
    // Go file manager `DELETE /api/files/{source}` deletes immediately unless caller explicitly asks for delayed mode.
    let immediate = req.immediate.unwrap_or(true);
    files_delete_inner(&state, &source, req, immediate).await
}

async fn files_delete_inner(
    state: &AppState,
    source: &str,
    req: DeleteFilesReq,
    immediate: bool,
) -> Response {
    if source.trim().eq_ignore_ascii_case("local") {
        let root = resolve_local_root_name(state, &req.root);
        let paths = if !req.paths.is_empty() {
            req.paths.clone()
        } else {
            req.file_ids.clone()
        };
        if paths.is_empty() {
            return api_err(StatusCode::BAD_REQUEST, "未选择文件");
        }
        return match state.services.filemanager.local().delete(&root, &paths) {
            Ok(()) => {
                state.emit_system_log(
                    "info",
                    "file",
                    format!("已从本地「{root}」删除 {} 个项目", paths.len()),
                    None,
                );
                api_ok(json!({ "deleted": paths.len(), "message": "删除完成" }))
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }

    let storage = resolve_cloud_storage_name(source, &req.driver_name, &req.storage);
    let refs: Vec<String> = {
        let primary = if !req.file_ids.is_empty() {
            req.file_ids
        } else {
            req.ids
        };
        let clean: Vec<String> = primary
            .into_iter()
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty())
            .collect();
        if !clean.is_empty() {
            clean
        } else {
            req.paths
                .into_iter()
                .map(|p| normalize_cloud_path(&p))
                .filter(|p| !p.is_empty() && p != "/")
                .collect()
        }
    };
    if refs.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "未选择文件");
    }

    if immediate {
        match state
            .services
            .filemanager
            .delete_immediate(&storage, &refs)
            .await
        {
            Ok(()) => {
                state.emit_system_log(
                    "info",
                    "file",
                    format!("已从存储「{storage}」删除 {} 个项目", refs.len()),
                    None,
                );
                api_ok(json!({ "deleted": refs.len(), "message": "删除完成" }))
            }
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    } else {
        let mut ids = Vec::new();
        for fid in &refs {
            if let Ok(id) = state
                .services
                .filemanager
                .schedule_deletion(&storage, fid, "", "", 0, &req.reason, 24)
                .await
            {
                ids.push(id);
            }
        }
        api_ok(json!({ "queued": ids, "message": "已加入延迟删除回收站" }))
    }
}

// =============================================================================
// Cross-Driver Streaming Bridge Copy (+ Progress & Cancel via runtime_tasks)
// =============================================================================

#[derive(Debug, Clone, Deserialize)]
struct SourceItemInput {
    #[serde(default)]
    id: String,
    #[serde(default)]
    name: String,
    #[serde(default)]
    path: String,
    #[serde(default)]
    is_dir: bool,
    #[serde(default)]
    size: i64,
    #[serde(default)]
    pick_code: String,
    #[serde(default)]
    sha1: String,
}

#[derive(Deserialize)]
struct BridgeCopyReq {
    // Direct Rust endpoint pair (optional)
    #[serde(default)]
    src: Option<TransferEndpoint>,
    #[serde(default)]
    dst: Option<TransferEndpoint>,
    #[serde(default)]
    async_mode: bool,
    // Go frontend file manager bridge-copy contract
    #[serde(default)]
    source: String,
    #[serde(default)]
    target: String,
    #[serde(default)]
    root: String,
    #[serde(default)]
    source_root: String,
    #[serde(default)]
    target_root: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    source_driver_name: String,
    #[serde(default)]
    target_driver_name: String,
    #[serde(default)]
    source_ids: Vec<String>,
    #[serde(default)]
    source_items: Vec<SourceItemInput>,
    #[serde(default)]
    paths: Vec<String>,
    #[serde(default)]
    destination: String,
}

fn build_bridge_pairs(
    state: &AppState,
    req: &BridgeCopyReq,
) -> Result<Vec<(TransferEndpoint, TransferEndpoint, bool)>, String> {
    if let (Some(src), Some(dst)) = (req.src.clone(), req.dst.clone()) {
        let is_download = matches!(
            (&src, &dst),
            (TransferEndpoint::Cloud { .. }, TransferEndpoint::Local { .. })
        );
        return Ok(vec![(src, dst, is_download)]);
    }

    let src_local = req.source.trim().eq_ignore_ascii_case("local");
    let dst_local = req.target.trim().eq_ignore_ascii_case("local");
    if req.source.trim().is_empty() || req.target.trim().is_empty() {
        return Err("缺少 source 或 target 参数".into());
    }
    if src_local && dst_local {
        return Err("本地同来源复制请直接粘贴".into());
    }

    let mut pairs = Vec::new();
    match (src_local, dst_local) {
        (false, true) => {
            let src_storage = resolve_cloud_storage_name(
                &req.source,
                &req.source_driver_name,
                &req.driver_name,
            );
            let dst_root = resolve_local_root_name(
                state,
                if !req.target_root.trim().is_empty() {
                    &req.target_root
                } else {
                    &req.root
                },
            );
            let dst_path = clean_rel_path(&req.destination);
            if !req.source_items.is_empty() {
                for item in &req.source_items {
                    let cloud_path = if !item.path.trim().is_empty() {
                        normalize_cloud_path(&item.path)
                    } else {
                        item.id.clone()
                    };
                    pairs.push((
                        TransferEndpoint::Cloud {
                            storage: src_storage.clone(),
                            path: cloud_path,
                            pick_code: item.pick_code.clone(),
                            file_name: item.name.clone(),
                        },
                        TransferEndpoint::Local {
                            root: dst_root.clone(),
                            path: dst_path.clone(),
                        },
                        true,
                    ));
                }
            } else {
                for id in &req.source_ids {
                    pairs.push((
                        TransferEndpoint::Cloud {
                            storage: src_storage.clone(),
                            path: id.clone(),
                            pick_code: String::new(),
                            file_name: String::new(),
                        },
                        TransferEndpoint::Local {
                            root: dst_root.clone(),
                            path: dst_path.clone(),
                        },
                        true,
                    ));
                }
            }
        }
        (true, false) => {
            let src_root = resolve_local_root_name(
                state,
                if !req.source_root.trim().is_empty() {
                    &req.source_root
                } else {
                    &req.root
                },
            );
            let dst_storage = resolve_cloud_storage_name(
                &req.target,
                &req.target_driver_name,
                &req.driver_name,
            );
            let dst_path = if req.destination.trim().is_empty() {
                "/".to_owned()
            } else {
                normalize_cloud_path(&req.destination)
            };
            for p in &req.paths {
                pairs.push((
                    TransferEndpoint::Local {
                        root: src_root.clone(),
                        path: clean_rel_path(p),
                    },
                    TransferEndpoint::Cloud {
                        storage: dst_storage.clone(),
                        path: dst_path.clone(),
                        pick_code: String::new(),
                        file_name: String::new(),
                    },
                    false,
                ));
            }
        }
        (false, false) => {
            let src_storage = resolve_cloud_storage_name(
                &req.source,
                &req.source_driver_name,
                &req.driver_name,
            );
            let dst_storage = resolve_cloud_storage_name(
                &req.target,
                &req.target_driver_name,
                &req.driver_name,
            );
            if src_storage.eq_ignore_ascii_case(&dst_storage) {
                return Err("同一存储内复制请直接粘贴".into());
            }
            let dst_path = if req.destination.trim().is_empty() {
                "/".to_owned()
            } else {
                normalize_cloud_path(&req.destination)
            };
            if !req.source_items.is_empty() {
                for item in &req.source_items {
                    let cloud_path = if !item.path.trim().is_empty() {
                        normalize_cloud_path(&item.path)
                    } else {
                        item.id.clone()
                    };
                    pairs.push((
                        TransferEndpoint::Cloud {
                            storage: src_storage.clone(),
                            path: cloud_path,
                            pick_code: item.pick_code.clone(),
                            file_name: item.name.clone(),
                        },
                        TransferEndpoint::Cloud {
                            storage: dst_storage.clone(),
                            path: dst_path.clone(),
                            pick_code: String::new(),
                            file_name: item.name.clone(),
                        },
                        false,
                    ));
                }
            } else {
                for id in &req.source_ids {
                    pairs.push((
                        TransferEndpoint::Cloud {
                            storage: src_storage.clone(),
                            path: id.clone(),
                            pick_code: String::new(),
                            file_name: String::new(),
                        },
                        TransferEndpoint::Cloud {
                            storage: dst_storage.clone(),
                            path: dst_path.clone(),
                            pick_code: String::new(),
                            file_name: String::new(),
                        },
                        false,
                    ));
                }
            }
        }
        (true, true) => unreachable!(),
    }

    if pairs.is_empty() {
        return Err("未选择源文件".into());
    }
    Ok(pairs)
}

async fn execute_bridge_copy_batch(
    state: AppState,
    task_id: String,
    pairs: Vec<(TransferEndpoint, TransferEndpoint, bool)>,
    cancel_tok: TransferCancelToken,
    handle: hexgate_upload::TaskHandle,
) -> BridgeCopyStatus {
    let staging_dir = state.data_dir().join(".tmp").join("bridge-staging");
    let total_files = pairs.len();
    handle.set_total(total_files, 0);

    let mut downloaded = 0usize;
    let mut uploaded = 0usize;
    let mut failed = 0usize;
    let mut cancelled = false;
    let mut failures = Vec::new();

    for (idx, (src, dst, is_download)) in pairs.into_iter().enumerate() {
        if cancel_tok.is_cancelled() || handle.is_cancelled() {
            cancel_tok.cancel();
            cancelled = true;
            break;
        }
        let tid_cb = task_id.clone();
        let handle_cb = handle.clone();
        let cancel_cb = cancel_tok.clone();
        let res = state
            .services
            .filemanager
            .bridge_copy(
                &src,
                &dst,
                Some(&staging_dir),
                Some(&cancel_tok),
                Some(move |p: TransferProgress| {
                    if handle_cb.is_cancelled() {
                        cancel_cb.cancel();
                    }
                    handle_cb.update_progress(
                        idx + p.files_done,
                        total_files,
                        p.bytes_done,
                        p.bytes_total,
                        p.current_file.clone(),
                        p.message.clone(),
                    );
                    if let Some(mut entry) = bridge_tasks().get_mut(&tid_cb) {
                        entry.status.phase = p.phase;
                        entry.status.current_file = p.current_file;
                        entry.status.files_done = idx + p.files_done;
                        entry.status.files_total = total_files;
                        entry.status.bytes_done = p.bytes_done;
                        entry.status.bytes_total = p.bytes_total;
                        entry.status.message = p.message;
                    }
                }),
            )
            .await;

        match res {
            Ok(r) if r.cancelled => {
                cancelled = true;
                break;
            }
            Ok(r) => {
                if is_download {
                    downloaded += r.files_copied.max(1);
                } else {
                    uploaded += r.files_copied.max(1);
                }
            }
            Err(e) => {
                failed += 1;
                failures.push(e.to_string());
            }
        }
    }

    let ended_at = Utc::now().to_rfc3339();
    let msg = if cancelled {
        "跨来源复制已取消".to_owned()
    } else if failed > 0 {
        format!("跨来源复制完成，失败 {failed} 个")
    } else {
        "跨来源复制完成".to_owned()
    };

    if cancelled {
        handle.mark_cancelled(&msg);
    } else if failed > 0 && downloaded == 0 && uploaded == 0 {
        handle.fail(failures.join("; "));
    } else {
        handle.complete(&msg);
    }

    let final_status = if let Some(mut entry) = bridge_tasks().get_mut(&task_id) {
        entry.status.running = false;
        entry.status.phase = if cancelled {
            "cancelled".into()
        } else if failed > 0 && downloaded == 0 && uploaded == 0 {
            "failed".into()
        } else {
            "completed".into()
        };
        entry.status.files_done = downloaded + uploaded;
        entry.status.downloaded = downloaded;
        entry.status.uploaded = uploaded;
        entry.status.failed = failed;
        entry.status.failures = failures.clone();
        entry.status.cancelled = cancelled;
        entry.status.message = msg.clone();
        entry.status.ended_at = Some(ended_at);
        entry.status.clone()
    } else {
        BridgeCopyStatus {
            task_id: task_id.clone(),
            running: false,
            downloaded,
            uploaded,
            failed,
            failures,
            cancelled,
            message: msg.clone(),
            ended_at: Some(ended_at),
            ..Default::default()
        }
    };

    state.emit_system_log(
        if failed > 0 { "warn" } else { "info" },
        "file",
        format!(
            "跨来源复制结束：下载 {} 项、上传 {} 项、失败 {} 项",
            final_status.downloaded, final_status.uploaded, final_status.failed
        ),
        Some(json!({ "task_id": task_id, "cancelled": final_status.cancelled })),
    );
    final_status
}

async fn files_bridge_copy(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<BridgeCopyReq>,
) -> Response {
    let pairs = match build_bridge_pairs(&state, &req) {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e),
    };

    let task_id = format!("bridge_{}", &Uuid::now_v7().simple().to_string()[..12]);
    let handle = match state
        .runtime_tasks
        .start(&task_id, TaskKind::Upload, "bridge-copy", None)
    {
        Ok(h) => h,
        Err(e) => return api_err(StatusCode::CONFLICT, e.to_string()),
    };
    let cancel_tok = TransferCancelToken::new();
    let now_iso = Utc::now().to_rfc3339();
    bridge_tasks().insert(
        task_id.clone(),
        BridgeCopyEntry {
            status: BridgeCopyStatus {
                task_id: task_id.clone(),
                running: true,
                phase: "starting".into(),
                files_total: pairs.len(),
                started_at: Some(now_iso),
                ..Default::default()
            },
            cancel: cancel_tok.clone(),
        },
    );
    if let Ok(mut g) = latest_bridge_id().lock() {
        *g = Some(task_id.clone());
    }

    if req.async_mode {
        let st = state.clone();
        let tid = task_id.clone();
        tokio::spawn(async move {
            let _ = execute_bridge_copy_batch(st, tid, pairs, cancel_tok, handle).await;
        });
        return api_ok(json!({
            "task_id": task_id,
            "running": true,
            "message": "跨来源复制任务已启动",
        }));
    }

    let result = execute_bridge_copy_batch(state, task_id.clone(), pairs, cancel_tok, handle).await;
    if result.failed > 0 && result.downloaded == 0 && result.uploaded == 0 && !result.cancelled {
        return (
            StatusCode::BAD_REQUEST,
            Json(json!({
                "error": result.failures.first().cloned().unwrap_or_else(|| "跨来源复制失败".into()),
                "task_id": task_id,
                "failures": result.failures,
            })),
        )
            .into_response();
    }
    api_ok(json!({
        "task_id": task_id,
        "message": result.message,
        "downloaded": result.downloaded,
        "uploaded": result.uploaded,
        "rapid": 0,
        "normal": result.uploaded,
        "existed": 0,
        "failed": result.failed,
        "failures": result.failures,
        "cancelled": result.cancelled,
    }))
}

async fn files_bridge_copy_status_latest(_auth: AdminAuth) -> Response {
    let tid = latest_bridge_id().lock().ok().and_then(|g| g.clone());
    let Some(tid) = tid else {
        return api_ok(BridgeCopyStatus::default());
    };
    match bridge_tasks().get(&tid) {
        Some(entry) => api_ok(entry.status.clone()),
        None => api_ok(BridgeCopyStatus::default()),
    }
}

async fn files_bridge_copy_status_by_id(
    _auth: AdminAuth,
    Path(task_id): Path<String>,
) -> Response {
    match bridge_tasks().get(&task_id) {
        Some(entry) => api_ok(entry.status.clone()),
        None => api_err(StatusCode::NOT_FOUND, "bridge copy task not found"),
    }
}

async fn files_bridge_copy_cancel_latest(
    _auth: AdminAuth,
    State(state): State<AppState>,
) -> Response {
    let tid = latest_bridge_id().lock().ok().and_then(|g| g.clone());
    let Some(tid) = tid else {
        return api_err(StatusCode::NOT_FOUND, "没有运行中的跨来源复制任务");
    };
    cancel_bridge_task(&state, &tid)
}

async fn files_bridge_copy_cancel_by_id(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(task_id): Path<String>,
) -> Response {
    cancel_bridge_task(&state, &task_id)
}

fn cancel_bridge_task(state: &AppState, task_id: &str) -> Response {
    let Some(entry) = bridge_tasks().get(task_id) else {
        return api_err(StatusCode::NOT_FOUND, "bridge copy task not found");
    };
    entry.cancel.cancel();
    let _ = state.runtime_tasks.cancel(task_id);
    api_ok(json!({ "cancelled": true, "task_id": task_id, "message": "已发送取消信号" }))
}

// =============================================================================
// Manual Organize from File Manager
// =============================================================================

#[derive(Deserialize)]
struct OrganizeFilesReq {
    #[serde(default)]
    source: String,
    #[serde(default)]
    target: String,
    #[serde(default)]
    task_index: Option<usize>,
    #[serde(default)]
    root: String,
    #[serde(default)]
    source_root: String,
    #[serde(default)]
    driver_name: String,
    #[serde(default)]
    source_driver_name: String,
    #[serde(default)]
    source_path: String,
    #[serde(default)]
    paths: Vec<String>,
    #[serde(default)]
    source_ids: Vec<String>,
    #[serde(default)]
    source_items: Vec<SourceItemInput>,
    #[serde(default)]
    dry_run: Option<bool>,
    #[serde(default)]
    auto_generate_strm: Option<bool>,
}

fn path_under_cloud_root(path: &str, root: &str) -> bool {
    let norm_path = normalize_cloud_path(path);
    let norm_root = normalize_cloud_path(root);
    if norm_root == "/" {
        return true;
    }
    norm_path == norm_root || norm_path.starts_with(&format!("{norm_root}/"))
}

fn common_local_ancestor(paths: &[PathBuf]) -> Option<PathBuf> {
    let first = paths.first()?;
    let mut base = if first.is_dir() && paths.len() == 1 {
        first.clone()
    } else {
        first.parent().unwrap_or(first).to_path_buf()
    };
    for p in paths.iter().skip(1) {
        let target = if p.is_dir() {
            p.as_path()
        } else {
            p.parent().unwrap_or(p.as_path())
        };
        while !target.starts_with(&base) {
            if let Some(parent) = base.parent() {
                base = parent.to_path_buf();
            } else {
                break;
            }
        }
    }
    Some(base)
}

fn common_cloud_ancestor(paths: &[String]) -> Option<String> {
    let first = paths.first()?;
    let norm_first = normalize_cloud_path(first);
    let mut parts: Vec<&str> = norm_first
        .trim_matches('/')
        .split('/')
        .filter(|s| !s.is_empty())
        .collect();
    for p in paths.iter().skip(1) {
        let norm = normalize_cloud_path(p);
        let cur: Vec<&str> = norm
            .trim_matches('/')
            .split('/')
            .filter(|s| !s.is_empty())
            .collect();
        let mut keep = 0usize;
        while keep < parts.len() && keep < cur.len() && parts[keep] == cur[keep] {
            keep += 1;
        }
        parts.truncate(keep);
    }
    if parts.is_empty() {
        Some("/".to_owned())
    } else {
        Some(format!("/{}", parts.join("/")))
    }
}

fn matching_strm_tasks_for_organizer(
    cfg: &HexgateConfig,
    task_opt: Option<&hexgate_core::OrganizerTaskConfig>,
    driver_name: &str,
    organized_paths: &[String],
) -> Vec<(usize, hexgate_core::StrmTaskConfig)> {
    if let Some(task) = task_opt
        && let Some(explicit_idx) = task.explicit_strm_task_index()
    {
        return cfg
            .strm
            .tasks
            .get(explicit_idx)
            .filter(|t| !t.path.trim().is_empty())
            .cloned()
            .map(|t| vec![(explicit_idx, t)])
            .unwrap_or_default();
    }

    let drv_norm = driver_name.trim().to_ascii_lowercase();
    let is_115_name = |name: &str| {
        let n = name.trim().to_ascii_lowercase();
        n.is_empty() || n == "115" || n == "p115" || n == "dual115"
    };
    let mut matched = Vec::new();
    for (idx, strm_task) in cfg.strm.tasks.iter().enumerate() {
        if !strm_task.enabled || strm_task.path.trim().is_empty() {
            continue;
        }
        let task_drv = if !strm_task.storage_name.trim().is_empty() {
            strm_task.storage_name.trim()
        } else {
            strm_task.storage_type.trim()
        };
        let driver_ok = if is_115_name(&drv_norm) && is_115_name(task_drv) {
            true
        } else {
            task_drv.eq_ignore_ascii_case(&drv_norm)
        };
        if !driver_ok {
            continue;
        }
        let path_matches = organized_paths
            .iter()
            .any(|p| path_under_cloud_root(p, &strm_task.path))
            || task_opt.is_some_and(|ot| {
                (!ot.movie_dest_path.trim().is_empty()
                    && path_under_cloud_root(&ot.movie_dest_path, &strm_task.path))
                    || (!ot.tv_dest_path.trim().is_empty()
                        && path_under_cloud_root(&ot.tv_dest_path, &strm_task.path))
            });
        if path_matches {
            matched.push((idx, strm_task.clone()));
        }
    }
    matched
}

async fn trigger_targeted_strm_for_paths(
    state: &AppState,
    cfg: &HexgateConfig,
    task_opt: Option<&hexgate_core::OrganizerTaskConfig>,
    driver_name: &str,
    organized_paths: &[String],
) -> usize {
    if organized_paths.is_empty() {
        return 0;
    }
    let targets = matching_strm_tasks_for_organizer(cfg, task_opt, driver_name, organized_paths);
    if targets.is_empty() {
        return 0;
    }

    let mut total_written = 0usize;
    let mut local_strm_paths = Vec::new();
    let mut seen_local = HashSet::new();

    for (idx, strm_task) in targets {
        let pref_drv = if !strm_task.storage_name.trim().is_empty() {
            strm_task.storage_name.as_str()
        } else {
            driver_name
        };
        let driver = state
            .drivers
            .get(pref_drv)
            .or_else(|| {
                state
                    .pool115
                    .driver_by_name(pref_drv)
                    .map(|d| d as Arc<dyn StorageDriver>)
            })
            .or_else(|| state.drivers.default_115());
        let Some(driver) = driver else {
            continue;
        };
        let scope = binding_scope_for_strm_task(idx);
        let binding_gen = state
            .store
            .get_binding_generation(&scope)
            .await
            .unwrap_or(1);
        let opts = StrmRunOptions::default().with_system_host(cfg.system.host.clone());
        if let Ok(report) = state
            .strm
            .apply_targeted_paths_with_options(
                driver,
                &cfg.strm,
                &strm_task,
                organized_paths,
                binding_gen,
                opts,
            )
            .await
        {
            total_written += report.strm_written;
            let out_dir = if !strm_task.output_dir.trim().is_empty() {
                strm_task.output_dir.trim()
            } else if !cfg.strm.output_dir.trim().is_empty() {
                cfg.strm.output_dir.trim()
            } else {
                "./data/strm"
            };
            let output_root = PathBuf::from(out_dir);
            let task_root = normalize_cloud_path(&strm_task.path);
            for obs in &report.observed_files {
                if let Ok(Some((_, local_p))) = resolve_strm_output_path(
                    &output_root,
                    &obs.path,
                    &task_root,
                    strm_task.strip_prefix,
                ) {
                    let s = local_p.to_string_lossy().into_owned();
                    if seen_local.insert(s.clone()) {
                        local_strm_paths.push(s);
                    }
                }
            }
        }
    }

    if total_written > 0 {
        notify_media_servers_best_effort(state, cfg, &local_strm_paths, &[]).await;
    }
    total_written
}

async fn notify_media_servers_best_effort(
    state: &AppState,
    cfg: &HexgateConfig,
    added_paths: &[String],
    removed_paths: &[String],
) {
    if cfg.lux.enabled {
        let _ = state.notifier.notify_lux(&cfg.lux, None).await;
    }
    let has_emby = (!cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty())
        || cfg
            .emby
            .additional_servers
            .iter()
            .any(|s| s.enabled && !s.url.trim().is_empty() && !s.api_key.trim().is_empty());
    if has_emby {
        let _ = if !added_paths.is_empty() || !removed_paths.is_empty() {
            state
                .notifier
                .notify_emby_grouped(&cfg.emby, added_paths, removed_paths)
                .await
        } else {
            state.notifier.notify_emby(&cfg.emby).await
        };
    }
}

async fn files_organize(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<OrganizeFilesReq>,
) -> Response {
    let cfg = state.config_snapshot();
    let effective_source = if !req.source.trim().is_empty() {
        req.source.trim()
    } else {
        req.target.trim()
    };
    let source_is_local = effective_source.eq_ignore_ascii_case("local");
    let task_index = req.task_index.unwrap_or(0);
    let task_opt = cfg.organizer.tasks.get(task_index).cloned();

    let shared_tmdb = state
        .shared_tmdb_client()
        .unwrap_or_else(|| Arc::new(state.tmdb_client()));
    let shared_douban = state.shared_douban_client();

    if source_is_local {
        let Some(mut task) = task_opt else {
            return api_err(StatusCode::BAD_REQUEST, "未找到对应的本地整理任务");
        };
        if !task.task_type.eq_ignore_ascii_case("local") {
            return api_err(StatusCode::BAD_REQUEST, "请选择本地整理任务");
        }
        if let Some(dr) = req.dry_run {
            task.dry_run = dr;
        }
        let root_name = resolve_local_root_name(
            &state,
            if !req.source_root.trim().is_empty() {
                &req.source_root
            } else {
                &req.root
            },
        );

        let mut selected_rel_paths: Vec<String> = req
            .paths
            .iter()
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty())
            .collect();
        if selected_rel_paths.is_empty() {
            for item in &req.source_items {
                if !item.path.trim().is_empty() {
                    selected_rel_paths.push(item.path.trim().to_owned());
                }
            }
        }
        if selected_rel_paths.is_empty() {
            return api_err(StatusCode::BAD_REQUEST, "未选择要整理的本地文件或目录");
        }

        let mut resolved_local_paths = Vec::with_capacity(selected_rel_paths.len());
        for rel in &selected_rel_paths {
            match state
                .services
                .filemanager
                .local()
                .resolve_item_path(&root_name, rel)
            {
                Ok(resolved) => resolved_local_paths.push(resolved),
                Err(e) => {
                    return api_err(
                        StatusCode::BAD_REQUEST,
                        format!("无法解析本地路径 {rel}: {e}"),
                    );
                }
            }
        }

        if let Some(common_dir) = common_local_ancestor(&resolved_local_paths) {
            task.source_path = common_dir.to_string_lossy().into_owned();
        }
        let only_paths: HashSet<String> = resolved_local_paths
            .iter()
            .map(|p| p.to_string_lossy().into_owned())
            .collect();

        let local_org = LocalOrganizer::new(
            state.store.clone(),
            state.events.clone(),
            shared_tmdb,
            shared_douban,
        );
        let local_opts = LocalOrganizerOptions {
            only_source_paths: Some(only_paths),
            ..Default::default()
        };
        return match local_org
            .run_task(
                task_index,
                &task,
                &cfg.movie,
                &cfg.tv,
                None,
                &local_opts,
            )
            .await
        {
            Ok(rep) => {
                if !task.dry_run && !rep.strm_paths.is_empty() {
                    notify_media_servers_best_effort(&state, &cfg, &rep.strm_paths, &[]).await;
                }
                state.emit_system_log(
                    "info",
                    "organizer",
                    format!(
                        "已在文件管理中完成本地整理任务「{}」（成功 {} / 失败 {}）",
                        task.name, rep.succeeded, rep.failed
                    ),
                    None,
                );
                api_ok(json!({
                    "message": "识别整理完成",
                    "strm_paths": rep.strm_paths,
                    "report": rep,
                }))
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }

    // Cloud organize
    if let Some(ref task) = task_opt
        && task.task_type.eq_ignore_ascii_case("local")
    {
        return api_err(StatusCode::BAD_REQUEST, "请选择云端整理任务");
    }

    let storage = resolve_cloud_storage_name(
        effective_source,
        if !req.source_driver_name.trim().is_empty() {
            &req.source_driver_name
        } else if !req.driver_name.trim().is_empty() {
            &req.driver_name
        } else {
            task_opt
                .as_ref()
                .map(|t| t.driver_name.as_str())
                .unwrap_or("")
        },
        "",
    );
    let driver = state
        .drivers
        .get(&storage)
        .or_else(|| {
            state
                .pool115
                .driver_by_name(&storage)
                .map(|d| d as Arc<dyn StorageDriver>)
        })
        .or_else(|| state.drivers.default_115());
    let Some(driver) = driver else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("未找到云端存储驱动: {storage}"),
        );
    };

    // Extract strict selective item filters (`only_source_paths` & `only_source_ids`) so sibling
    // unselected files in the parent directory are NEVER organized.
    let mut only_paths: HashSet<String> = HashSet::new();
    let mut only_ids: HashSet<String> = HashSet::new();
    let mut selected_dirs_or_parents: Vec<String> = Vec::new();
    let req_parent_norm = if !req.source_path.trim().is_empty() {
        Some(normalize_cloud_path(&req.source_path))
    } else {
        None
    };

    for id in &req.source_ids {
        let trimmed = id.trim();
        if !trimmed.is_empty() {
            only_ids.insert(trimmed.to_owned());
        }
    }
    for p in &req.paths {
        let trimmed = p.trim();
        if !trimmed.is_empty() {
            let norm = normalize_cloud_path(trimmed);
            only_paths.insert(norm.clone());
            let parent = norm
                .rsplit_once('/')
                .map(|(par, _)| if par.is_empty() { "/" } else { par })
                .unwrap_or("/");
            selected_dirs_or_parents.push(parent.to_owned());
        }
    }
    for item in &req.source_items {
        let id_trimmed = item.id.trim();
        if !id_trimmed.is_empty() {
            only_ids.insert(id_trimmed.to_owned());
        }
        let item_path = if !item.path.trim().is_empty() {
            Some(normalize_cloud_path(&item.path))
        } else if !item.name.trim().is_empty() {
            let base = req_parent_norm.as_deref().unwrap_or("/");
            let joined = if base == "/" {
                format!("/{}", item.name.trim())
            } else {
                format!("{base}/{}", item.name.trim())
            };
            Some(normalize_cloud_path(&joined))
        } else {
            None
        };
        if let Some(norm) = item_path {
            only_paths.insert(norm.clone());
            if item.is_dir {
                selected_dirs_or_parents.push(norm);
            } else {
                let parent = norm
                    .rsplit_once('/')
                    .map(|(par, _)| if par.is_empty() { "/" } else { par })
                    .unwrap_or("/");
                selected_dirs_or_parents.push(parent.to_owned());
            }
        }
    }

    let source_dir = if req.source_items.len() == 1 && req.source_items[0].is_dir {
        selected_dirs_or_parents
            .first()
            .cloned()
            .or(req_parent_norm)
            .unwrap_or_else(|| "/".to_owned())
    } else if let Some(ref sp) = req_parent_norm {
        sp.clone()
    } else if let Some(common) = common_cloud_ancestor(&selected_dirs_or_parents) {
        common
    } else if let Some(ref t) = task_opt
        && !t.source_path.trim().is_empty()
    {
        normalize_cloud_path(&t.source_path)
    } else {
        return api_err(StatusCode::BAD_REQUEST, "请指定要整理的源目录或文件");
    };

    let dry_run = req
        .dry_run
        .or_else(|| task_opt.as_ref().map(|t| t.dry_run))
        .unwrap_or(false);
    let task_name = task_opt
        .as_ref()
        .map(|t| t.name.clone())
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| "file_manager_manual".to_owned());

    let mut engine = OrganizerEngine::new(
        state.store.clone(),
        state.events.clone(),
        cfg.organizer.clone(),
    )
    .with_policies(cfg.movie.clone(), cfg.tv.clone())
    .with_douban_client(shared_douban);
    if let Some(tmdb) = state.shared_tmdb_client() {
        engine = engine.with_tmdb_client(tmdb);
    }

    let opts = OrganizeRunOptions {
        task_index: task_index as i64,
        task_config: task_opt.clone(),
        movie_policy: Some(cfg.movie.clone()),
        tv_policy: Some(cfg.tv.clone()),
        min_video_size_mb: task_opt
            .as_ref()
            .map(|t| t.min_video_size_mb)
            .unwrap_or(0),
        only_source_paths: (!only_paths.is_empty()).then_some(only_paths),
        only_source_ids: (!only_ids.is_empty()).then_some(only_ids),
        ..Default::default()
    };

    match engine
        .organize_with_options(driver, &task_name, &source_dir, dry_run, opts)
        .await
    {
        Ok(rep) => {
            let should_auto_strm = req
                .auto_generate_strm
                .unwrap_or_else(|| task_opt.as_ref().is_some_and(|t| t.auto_generate_strm));
            let strm_generated = if should_auto_strm && !dry_run && !rep.strm_paths.is_empty() {
                trigger_targeted_strm_for_paths(
                    &state,
                    &cfg,
                    task_opt.as_ref(),
                    &storage,
                    &rep.strm_paths,
                )
                .await
            } else {
                0
            };
            state.emit_system_log(
                "info",
                "organizer",
                format!(
                    "已在文件管理中完成云端整理「{task_name}」（成功 {} / 失败 {} / 联动 STRM {}）",
                    rep.succeeded, rep.failed, strm_generated
                ),
                None,
            );
            api_ok(json!({
                "message": "识别整理完成",
                "strm_paths": rep.strm_paths,
                "strm_generated": strm_generated,
                "report": rep,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

// =============================================================================
// Cross-Account 115 Rapid Transfer (Async + runtime_tasks + Cancel)
// =============================================================================

#[derive(Deserialize)]
struct RapidTransferReq {
    #[serde(default, alias = "source_account")]
    source_driver_name: String,
    #[serde(default, alias = "target_account")]
    target_driver_name: String,
    #[serde(default)]
    source_path: String,
    #[serde(default)]
    source_ids: Vec<String>,
    #[serde(default)]
    source_items: Vec<SourceItemInput>,
    #[serde(default)]
    files: Vec<VfsFile>,
    #[serde(default, alias = "target_dir_path")]
    destination: String,
}

async fn resolve_rapid_transfer_files(
    state: &AppState,
    req: &RapidTransferReq,
) -> Result<Vec<VfsFile>, String> {
    if !req.files.is_empty() {
        return Ok(req.files.clone());
    }
    let src_driver = state
        .pool115
        .driver_by_name(req.source_driver_name.trim())
        .or_else(|| state.pool115.primary_driver())
        .ok_or_else(|| format!("未找到源 115 账号: {}", req.source_driver_name))?;

    let dir_path = if req.source_path.trim().is_empty() {
        "/".to_owned()
    } else {
        normalize_cloud_path(&req.source_path)
    };
    let dir_children: Vec<VfsFile> = match src_driver.get_dir_by_path(&dir_path).await {
        Ok(d) => src_driver.list_dir(&d.id).await.unwrap_or_default(),
        Err(_) => Vec::new(),
    };

    let mut out = Vec::new();
    if !req.source_items.is_empty() {
        for item in &req.source_items {
            if let Some(found) = dir_children
                .iter()
                .find(|c| (!item.id.is_empty() && c.id == item.id) || c.name == item.name)
            {
                out.push(found.clone());
            } else {
                out.push(VfsFile {
                    id: item.id.clone(),
                    name: item.name.clone(),
                    path: item.path.clone(),
                    size: item.size,
                    is_dir: item.is_dir,
                    pick_code: item.pick_code.clone(),
                    sha1: item.sha1.clone(),
                    ..Default::default()
                });
            }
        }
    } else {
        for id in &req.source_ids {
            if let Some(found) = dir_children.iter().find(|c| c.id == *id) {
                out.push(found.clone());
            } else {
                out.push(VfsFile {
                    id: id.clone(),
                    ..Default::default()
                });
            }
        }
    }

    if out.is_empty() {
        return Err("未选择要跨账号转存的 115 文件".into());
    }
    Ok(out)
}

async fn files_rapid_transfer(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RapidTransferReq>,
) -> Response {
    let source_name = req.source_driver_name.trim().to_owned();
    let target_name = req.target_driver_name.trim().to_owned();
    if source_name.is_empty() || target_name.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "请指定源账号与目标账号");
    }
    if source_name.eq_ignore_ascii_case(&target_name) {
        return api_err(StatusCode::BAD_REQUEST, "同一账号内复制请直接粘贴");
    }

    let files = match resolve_rapid_transfer_files(&state, &req).await {
        Ok(f) => f,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e),
    };

    let task_id = "p115_rapid_transfer".to_owned();
    let handle = match state
        .runtime_tasks
        .start(&task_id, TaskKind::Upload, "115-rapid-transfer", None)
    {
        Ok(h) => h,
        Err(_) => return api_err(StatusCode::CONFLICT, "已有跨账号秒传任务正在运行"),
    };

    let cancel_tok = TransferCancelToken::new();
    let now_iso = Utc::now().to_rfc3339();
    let total = files.len();
    handle.set_total(total, 0);

    if let Ok(mut guard) = rapid_state().lock() {
        guard.cancel = Some(cancel_tok.clone());
        guard.status = RapidTransferStatus {
            running: true,
            task_id: task_id.clone(),
            source_name: source_name.clone(),
            target_name: target_name.clone(),
            method_used: String::new(),
            total,
            processed: 0,
            transferred: 0,
            existed: 0,
            failed: 0,
            message: "跨账号转存任务已启动".into(),
            started_at: Some(now_iso),
            ended_at: None,
        };
    }

    let target_dir_path = if req.destination.trim().is_empty() {
        "/".to_owned()
    } else {
        normalize_cloud_path(&req.destination)
    };
    let transfer_req = P115RapidTransferRequest {
        source_account: source_name.clone(),
        target_account: target_name.clone(),
        files,
        target_dir_path,
        chat_base_url: None,
    };

    let st = state.clone();
    tokio::spawn(async move {
        let handle_cb = handle.clone();
        let cancel_cb = cancel_tok.clone();
        let res = st
            .services
            .filemanager
            .p115_rapid_transfer(
                &transfer_req,
                Some(&cancel_tok),
                Some(move |p: TransferProgress| {
                    if handle_cb.is_cancelled() {
                        cancel_cb.cancel();
                    }
                    handle_cb.update_progress(
                        p.files_done,
                        p.files_total.max(total),
                        p.bytes_done,
                        p.bytes_total,
                        p.current_file.clone(),
                        p.message.clone(),
                    );
                    if let Ok(mut g) = rapid_state().lock() {
                        g.status.processed = p.files_done;
                        if p.files_total > 0 {
                            g.status.total = p.files_total;
                        }
                        if !p.message.is_empty() {
                            g.status.message = p.message;
                        }
                    }
                }),
            )
            .await;

        let ended_at = Utc::now().to_rfc3339();
        match res {
            Ok(outcome) => {
                let msg = if outcome.cancelled {
                    "任务已取消".to_owned()
                } else {
                    format!(
                        "转存完成（{}）：成功 {}，已存在 {}",
                        outcome.method_used, outcome.transferred, outcome.existed
                    )
                };
                if outcome.cancelled {
                    handle.mark_cancelled(&msg);
                } else {
                    handle.complete(&msg);
                }
                if let Ok(mut g) = rapid_state().lock() {
                    g.status.running = false;
                    g.status.method_used = outcome.method_used;
                    g.status.total = outcome.total_items;
                    g.status.processed = outcome.transferred + outcome.existed;
                    g.status.transferred = outcome.transferred;
                    g.status.existed = outcome.existed;
                    g.status.message = msg.clone();
                    g.status.ended_at = Some(ended_at);
                    g.cancel = None;
                }
                st.emit_system_log("success", "file", msg, None);
            }
            Err(e) => {
                let err_msg = e.to_string();
                handle.fail(&err_msg);
                if let Ok(mut g) = rapid_state().lock() {
                    g.status.running = false;
                    g.status.failed = g.status.failed.max(1);
                    g.status.message = err_msg.clone();
                    g.status.ended_at = Some(ended_at);
                    g.cancel = None;
                }
                st.emit_system_log(
                    "error",
                    "file",
                    format!("115 跨账号秒传失败: {err_msg}"),
                    None,
                );
            }
        }
    });

    api_ok(json!({
        "task_id": task_id,
        "running": true,
        "message": "跨账号秒传任务已启动",
    }))
}

async fn files_rapid_transfer_status(_auth: AdminAuth) -> Response {
    let status = rapid_state()
        .lock()
        .map(|g| g.status.clone())
        .unwrap_or_default();
    api_ok(status)
}

async fn files_rapid_transfer_cancel(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let cancelled = {
        let Ok(mut g) = rapid_state().lock() else {
            return api_err(StatusCode::INTERNAL_SERVER_ERROR, "状态锁异常");
        };
        if !g.status.running {
            return api_err(StatusCode::CONFLICT, "没有运行中的跨账号秒传任务");
        }
        if let Some(ref tok) = g.cancel {
            tok.cancel();
        }
        g.status.message = "正在取消任务...".into();
        true
    };
    let _ = state.runtime_tasks.cancel("p115_rapid_transfer");
    api_ok(json!({ "cancelled": cancelled, "message": "已发送取消信号" }))
}

// =============================================================================
// Share Transfers, Offline, Space & Pending Deletions Recycle Bin
// =============================================================================

#[derive(Deserialize, Default)]
struct ShareTransferReq {
    #[serde(default, alias = "storage_id", alias = "driver_name")]
    storage: String,
    #[serde(default, alias = "share_code", alias = "url", alias = "share_url")]
    link: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default, alias = "save_path")]
    target_dir: String,
    #[serde(default, alias = "key", alias = "token")]
    api_key: String,
    #[serde(default)]
    subscription_id: i64,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    media_type: String,
    #[serde(default, alias = "season")]
    season_number: Option<i64>,
    #[serde(default)]
    media_request_id: i64,
    #[serde(default, alias = "title")]
    canonical_title: String,
    #[serde(default)]
    original_title: String,
    #[serde(default, alias = "media_year")]
    year: i64,
    #[serde(default)]
    start_episode_number: i64,
    #[serde(default)]
    total_episode_count: i64,
    #[serde(default)]
    origin: String,
    #[serde(default)]
    correlation_id: String,
    #[serde(default)]
    overwrite_existing: bool,
    #[serde(default, alias = "selected_file_ids")]
    file_ids: Vec<String>,
}

fn merge_share_transfer_req(mut base: ShareTransferReq, body: ShareTransferReq) -> ShareTransferReq {
    if !body.storage.trim().is_empty() {
        base.storage = body.storage;
    }
    if !body.link.trim().is_empty() {
        base.link = body.link;
    }
    if !body.receive_code.trim().is_empty() {
        base.receive_code = body.receive_code;
    }
    if !body.target_dir.trim().is_empty() {
        base.target_dir = body.target_dir;
    }
    if !body.api_key.trim().is_empty() {
        base.api_key = body.api_key;
    }
    if body.subscription_id > 0 {
        base.subscription_id = body.subscription_id;
    }
    if body.tmdb_id > 0 {
        base.tmdb_id = body.tmdb_id;
    }
    if !body.media_type.trim().is_empty() {
        base.media_type = body.media_type;
    }
    if body.season_number.is_some() {
        base.season_number = body.season_number;
    }
    if body.media_request_id > 0 {
        base.media_request_id = body.media_request_id;
    }
    if !body.canonical_title.trim().is_empty() {
        base.canonical_title = body.canonical_title;
    }
    if !body.original_title.trim().is_empty() {
        base.original_title = body.original_title;
    }
    if body.year > 0 {
        base.year = body.year;
    }
    if body.start_episode_number > 0 {
        base.start_episode_number = body.start_episode_number;
    }
    if body.total_episode_count > 0 {
        base.total_episode_count = body.total_episode_count;
    }
    if !body.origin.trim().is_empty() {
        base.origin = body.origin;
    }
    if !body.correlation_id.trim().is_empty() {
        base.correlation_id = body.correlation_id;
    }
    if body.overwrite_existing {
        base.overwrite_existing = true;
    }
    if !body.file_ids.is_empty() {
        base.file_ids = body.file_ids;
    }
    base
}

fn parse_form_urlencoded_share_req(body: &[u8]) -> Option<ShareTransferReq> {
    let text = std::str::from_utf8(body).ok()?.trim();
    if text.is_empty() || text.starts_with('{') {
        return None;
    }
    let mut req = ShareTransferReq::default();
    let mut any = false;
    for pair in text.split('&') {
        let Some((k, v)) = pair.split_once('=') else {
            continue;
        };
        let key = urlencoding::decode(k).ok()?.into_owned();
        let val = urlencoding::decode(&v.replace('+', " "))
            .ok()?
            .trim()
            .to_owned();
        any = true;
        match key.as_str() {
            "link" | "share_code" | "url" | "share_url" => req.link = val,
            "receive_code" | "pwd" | "password" => req.receive_code = val,
            "storage" | "storage_id" | "driver_name" => req.storage = val,
            "target_dir" | "save_path" => req.target_dir = val,
            "key" | "api_key" | "token" => req.api_key = val,
            "subscription_id" => req.subscription_id = val.parse().unwrap_or(0),
            "tmdb_id" => req.tmdb_id = val.parse().unwrap_or(0),
            "media_type" => req.media_type = val,
            "season_number" | "season" => req.season_number = val.parse().ok(),
            "media_request_id" => req.media_request_id = val.parse().unwrap_or(0),
            "canonical_title" | "title" => req.canonical_title = val,
            "original_title" => req.original_title = val,
            "year" | "media_year" => req.year = val.parse().unwrap_or(0),
            "start_episode_number" => req.start_episode_number = val.parse().unwrap_or(0),
            "total_episode_count" => req.total_episode_count = val.parse().unwrap_or(0),
            "origin" => req.origin = val,
            "correlation_id" => req.correlation_id = val,
            "overwrite_existing" => {
                req.overwrite_existing = matches!(val.to_ascii_lowercase().as_str(), "1" | "true" | "yes")
            }
            _ => {}
        }
    }
    any.then_some(req)
}

fn parse_share_link_and_code(raw_link: &str, explicit_code: &str) -> Option<(String, String)> {
    let trimmed = raw_link.trim();
    if trimmed.is_empty() {
        return None;
    }
    let inspected = inspect_resource_links(trimmed);
    if let Some(found) = inspected.iter().find(|l| l.kind == "115_share") {
        let code = found.share_code.trim().to_owned();
        let pwd = if !explicit_code.trim().is_empty() {
            explicit_code.trim().to_owned()
        } else {
            found.receive_code.trim().to_owned()
        };
        if !code.is_empty() {
            return Some((code, pwd));
        }
    }
    if let Some(code) = extract_115_share_code(trimmed) {
        return Some((code, explicit_code.trim().to_owned()));
    }
    // Bare share code fallback (alphanumeric token without scheme/slashes)
    if !trimmed.contains("://")
        && !trimmed.contains('/')
        && !trimmed.contains(char::is_whitespace)
        && trimmed
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '_' || c == '-')
    {
        return Some((trimmed.to_owned(), explicit_code.trim().to_owned()));
    }
    None
}

async fn ensure_cloud_dir_id_fs(
    driver: &dyn StorageDriver,
    target_path_or_id: &str,
) -> hexgate_core::Result<String> {
    let trimmed = target_path_or_id.trim();
    if trimmed.is_empty() || trimmed == "/" {
        return Ok(driver.get_dir_by_path("/").await?.id);
    }
    if !trimmed.starts_with('/') {
        return Ok(trimmed.to_owned());
    }
    let norm = normalize_cloud_path(trimmed);
    if let Ok(existing) = driver.get_dir_by_path(&norm).await {
        return Ok(existing.id);
    }
    let mut cur_path = String::new();
    let mut cur_id = driver.get_dir_by_path("/").await?.id;
    for seg in norm.trim_matches('/').split('/').filter(|s| !s.is_empty()) {
        cur_path.push('/');
        cur_path.push_str(seg);
        if let Ok(d) = driver.get_dir_by_path(&cur_path).await {
            cur_id = d.id;
        } else {
            cur_id = driver.mkdir(&cur_id, seg).await?;
        }
    }
    Ok(cur_id)
}

async fn execute_share_transfer_pipeline(
    state: &AppState,
    req: &ShareTransferReq,
    enforce_enabled_switch: bool,
) -> Response {
    let cfg = state.config_snapshot();
    if enforce_enabled_switch && !cfg.organizer.share_transfer.enabled {
        return api_err(StatusCode::FORBIDDEN, "分享转存未启用");
    }

    let Some((share_code, receive_code)) = parse_share_link_and_code(&req.link, &req.receive_code)
    else {
        return api_err(StatusCode::BAD_REQUEST, "缺少有效的 115 分享链接或分享码");
    };

    // Resolve destination directory: NEVER default to root "0"; use configured share-transfer inbox or "/HexGate收件箱".
    let save_path = {
        let requested = req.target_dir.trim();
        if !requested.is_empty() && requested != "0" && requested != "/" {
            if requested.starts_with('/') {
                normalize_cloud_path(requested)
            } else {
                requested.to_owned()
            }
        } else if !cfg.organizer.share_transfer.save_path.trim().is_empty() {
            normalize_cloud_path(&cfg.organizer.share_transfer.save_path)
        } else {
            DEFAULT_TRANSFER_INBOX_DIR.to_owned()
        }
    };

    // Locate matching cloud organizer task & linked STRM tasks
    let matched_org = cfg
        .organizer
        .tasks
        .iter()
        .enumerate()
        .find(|(_, t)| {
            t.enabled
                && !t.task_type.eq_ignore_ascii_case("local")
                && !t.source_path.trim().is_empty()
                && path_under_cloud_root(&save_path, &t.source_path)
        })
        .or_else(|| {
            cfg.organizer
                .tasks
                .iter()
                .enumerate()
                .find(|(_, t)| t.enabled && !t.task_type.eq_ignore_ascii_case("local"))
        });
    let org_task_index = matched_org.map(|(i, _)| i as i64).unwrap_or(0);
    let org_task_opt = matched_org.map(|(_, t)| t);

    let storage_name = if !req.storage.trim().is_empty() {
        req.storage.trim().to_owned()
    } else if let Some(t) = org_task_opt
        && !t.driver_name.trim().is_empty()
    {
        t.driver_name.trim().to_owned()
    } else if !cfg.subscription.default_storage_id.trim().is_empty() {
        cfg.subscription.default_storage_id.trim().to_owned()
    } else {
        "115".to_owned()
    };

    let driver = state
        .drivers
        .get(&storage_name)
        .or_else(|| {
            state
                .pool115
                .driver_by_name(&storage_name)
                .map(|d| d as Arc<dyn StorageDriver>)
        })
        .or_else(|| state.drivers.default_115());
    let Some(driver) = driver else {
        return api_err(
            StatusCode::BAD_GATEWAY,
            format!("未找到支持分享转存的存储驱动: {storage_name}"),
        );
    };

    let dir_id = match ensure_cloud_dir_id_fs(driver.as_ref(), &save_path).await {
        Ok(id) => id,
        Err(e) => {
            return api_err(
                StatusCode::BAD_GATEWAY,
                format!("解析/创建转存收件箱目录 {save_path} 失败: {e}"),
            );
        }
    };

    // Snapshot existing top-level child names before transfer so we can diff newly received entries.
    let before_names: HashSet<String> = driver
        .list_dir(&dir_id)
        .await
        .unwrap_or_default()
        .into_iter()
        .map(|f| f.name)
        .collect();

    let file_ids_opt = (!req.file_ids.is_empty()).then_some(req.file_ids.as_slice());
    if let Err(e) = driver
        .receive_share_selective(&share_code, &receive_code, &dir_id, file_ids_opt)
        .await
    {
        return api_err(StatusCode::BAD_GATEWAY, format!("分享转存失败: {e}"));
    }

    let after_names: Vec<String> = driver
        .list_dir(&dir_id)
        .await
        .unwrap_or_default()
        .into_iter()
        .map(|f| f.name)
        .filter(|n| !before_names.contains(n))
        .collect();

    let strm_indexes: Vec<i64> =
        matching_strm_tasks_for_organizer(&cfg, org_task_opt, &storage_name, &[])
            .into_iter()
            .map(|(i, _)| i as i64)
            .collect();
    let auto_organize = cfg.organizer.share_transfer.auto_organize;
    let auto_generate_strm = cfg.organizer.share_transfer.auto_generate_strm
        || org_task_opt.is_some_and(|t| t.auto_generate_strm);

    let snapshot_id = state
        .store
        .create_share_transfer_snapshot(&ShareTransferSnapshotRow {
            share_code: share_code.clone(),
            receive_code: receive_code.clone(),
            save_path: save_path.clone(),
            task_index: org_task_index,
            top_level_json: serde_json::to_string(&after_names).unwrap_or_else(|_| "[]".into()),
            files_json: "[]".into(),
            status: "pending".into(),
            ..Default::default()
        })
        .await
        .unwrap_or(0);

    let media_type = {
        let mt = req.media_type.trim().to_ascii_lowercase();
        if mt == "movie" || mt == "tv" {
            mt
        } else {
            String::new()
        }
    };
    let corr_id = if !req.correlation_id.trim().is_empty() {
        req.correlation_id.trim().to_owned()
    } else {
        format!("share_{}_{}", share_code, Uuid::now_v7().simple())
    };
    let stage = if auto_organize {
        "organize"
    } else if auto_generate_strm {
        "strm"
    } else {
        "completed"
    };
    let status = if auto_organize || auto_generate_strm {
        "pending"
    } else {
        "done"
    };

    let pipeline_job_id = match state
        .store
        .create_media_pipeline_job(&MediaPipelineJobRow {
            id: 0,
            correlation_id: corr_id,
            identity_mode: if req.tmdb_id > 0 { "locked" } else { "infer" }.into(),
            origin: if req.origin.trim().is_empty() {
                "share_transfer".into()
            } else {
                req.origin.trim().to_owned()
            },
            subscription_id: req.subscription_id,
            media_request_id: req.media_request_id,
            media_type,
            tmdb_id: req.tmdb_id,
            canonical_title: req.canonical_title.trim().to_owned(),
            original_title: if !req.original_title.trim().is_empty() {
                req.original_title.trim().to_owned()
            } else {
                req.canonical_title.trim().to_owned()
            },
            media_year: req.year,
            season_number: req.season_number,
            start_episode_number: req.start_episode_number,
            total_episode_count: req.total_episode_count.max(1),
            organizer_task_index: org_task_index,
            strm_task_indexes_json: serde_json::to_string(&strm_indexes)
                .unwrap_or_else(|_| "[]".into()),
            auto_organize,
            auto_generate_strm,
            overwrite_existing: req.overwrite_existing,
            snapshot_id,
            stage: stage.into(),
            status: status.into(),
            error_code: String::new(),
            error_message: String::new(),
            attempts: 0,
            last_attempt_at: None,
            created_at: String::new(),
            updated_at: String::new(),
        })
        .await
    {
        Ok(id) => id,
        Err(e) => {
            return api_err(
                StatusCode::INTERNAL_SERVER_ERROR,
                format!("创建媒体流水线任务失败: {e}"),
            );
        }
    };

    state.emit_topic_event(
        "downloads",
        json!({
            "action": "share_transferred",
            "share_code": share_code,
            "save_path": save_path,
            "pipeline_job_id": pipeline_job_id,
        }),
    );
    state.emit_system_log(
        "success",
        "organizer",
        format!(
            "分享转存（{share_code}）已入库至「{save_path}」，已创建流水线 #{pipeline_job_id}"
        ),
        Some(json!({
            "share_code": share_code,
            "save_path": save_path,
            "pipeline_job_id": pipeline_job_id,
            "snapshot_id": snapshot_id,
        })),
    );

    api_ok(json!({
        "ok": true,
        "message": "分享转存已接收，后续识别整理/STRM 将在后台执行",
        "pipeline_job_id": pipeline_job_id,
        "snapshot_id": snapshot_id,
        "save_path": save_path,
        "data": {
            "share_code": share_code,
            "receive_code": receive_code,
            "save_path": save_path,
            "received_file_ids": req.file_ids,
            "top_level": after_names,
            "already_received": false,
            "organizer_task": org_task_index,
            "strm_tasks": strm_indexes,
            "pipeline_job_id": pipeline_job_id,
        }
    }))
}

async fn files_share_transfer(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<ShareTransferReq>,
) -> Response {
    execute_share_transfer_pipeline(&state, &req, false).await
}

async fn files_share_transfer_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(req): Query<ShareTransferReq>,
) -> Response {
    execute_share_transfer_pipeline(&state, &req, false).await
}

fn extract_share_transfer_header_key<'a>(
    headers: &'a HeaderMap,
    explicit_key: &'a str,
) -> Option<&'a str> {
    let trimmed = explicit_key.trim();
    if !trimmed.is_empty() {
        return Some(trimmed);
    }
    headers
        .get("x-hexgate-share-key")
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
}

async fn public_share_transfer_get(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(req): Query<ShareTransferReq>,
) -> Response {
    let key = extract_share_transfer_header_key(&headers, &req.api_key);
    if let Err(resp) = verify_webhook_or_admin(&state, &headers, key) {
        return resp;
    }
    execute_share_transfer_pipeline(&state, &req, true).await
}

async fn public_share_transfer_post(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(query_req): Query<ShareTransferReq>,
    body: Bytes,
) -> Response {
    let parsed_body: Option<ShareTransferReq> = if body.is_empty() {
        Some(ShareTransferReq::default())
    } else if let Ok(r) = serde_json::from_slice::<ShareTransferReq>(&body) {
        Some(r)
    } else {
        parse_form_urlencoded_share_req(&body)
    };

    let Some(body_req) = parsed_body else {
        let key = extract_share_transfer_header_key(&headers, &query_req.api_key);
        if let Err(resp) = verify_webhook_or_admin(&state, &headers, key) {
            return resp;
        }
        return api_err(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid share-transfer payload",
        );
    };

    let merged = merge_share_transfer_req(query_req, body_req);
    let key = extract_share_transfer_header_key(&headers, &merged.api_key);
    if let Err(resp) = verify_webhook_or_admin(&state, &headers, key) {
        return resp;
    }
    execute_share_transfer_pipeline(&state, &merged, true).await
}

#[derive(Deserialize)]
struct OfflineReq {
    #[serde(default)]
    storage: String,
    url: String,
    #[serde(default)]
    target_dir_id: String,
}

async fn files_offline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<OfflineReq>,
) -> Response {
    match state
        .services
        .filemanager
        .add_offline(&req.storage, &req.url, &req.target_dir_id)
        .await
    {
        Ok(hash) => api_ok(json!({ "info_hash": hash })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_space(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    let storage = q.effective_storage();
    match state.services.filemanager.space_info(&storage).await {
        Ok(info) => api_ok(info),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn list_pending_deletions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_pending_deletions(200).await {
        Ok(rows) => api_ok(rows),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct PurgeDueQuery {
    #[serde(default)]
    force: Option<String>,
}

#[derive(Deserialize, Default)]
struct PurgeDueBody {
    #[serde(default)]
    force: Option<bool>,
}

fn parse_force_flag(query_val: Option<&str>, body_val: Option<bool>) -> bool {
    if body_val.unwrap_or(false) {
        return true;
    }
    query_val
        .map(str::trim)
        .is_some_and(|s| matches!(s.to_ascii_lowercase().as_str(), "true" | "1" | "yes"))
}

async fn cleanup_purged_deletion_artifacts(
    state: &AppState,
    cfg: &HexgateConfig,
    item: &PendingDeletionRow,
) -> Vec<String> {
    let mut candidate_strm_paths = Vec::new();
    let mut seen_paths = HashSet::new();
    let mut push_strm = |p: String| {
        let trimmed = p.trim();
        if !trimmed.is_empty() && seen_paths.insert(trimmed.to_owned()) {
            candidate_strm_paths.push(trimmed.to_owned());
        }
    };

    for part in item.local_path.split('|') {
        let trimmed = part.trim();
        if !trimmed.is_empty() {
            push_strm(trimmed.to_owned());
        }
    }

    let remote_trimmed = item.remote_path.trim();
    if !remote_trimmed.is_empty() {
        let norm_remote = normalize_cloud_path(remote_trimmed);
        let no_leading = norm_remote.trim_start_matches('/');

        for strm_task in &cfg.strm.tasks {
            if !item.driver_name.trim().is_empty()
                && !strm_task.storage_name.trim().is_empty()
                && !strm_task
                    .storage_name
                    .trim()
                    .eq_ignore_ascii_case(item.driver_name.trim())
            {
                continue;
            }
            let out_dir = if !strm_task.output_dir.trim().is_empty() {
                strm_task.output_dir.trim()
            } else if !cfg.strm.output_dir.trim().is_empty() {
                cfg.strm.output_dir.trim()
            } else {
                continue;
            };
            let output_root = PathBuf::from(out_dir);
            let task_root = normalize_cloud_path(&strm_task.path);
            if let Ok(Some((_, local_p))) = resolve_strm_output_path(
                &output_root,
                &norm_remote,
                &task_root,
                strm_task.strip_prefix,
            ) {
                push_strm(local_p.to_string_lossy().into_owned());
            }
        }

        // Collect any cached pick_code BEFORE deleting cache rows so both path and pick_code entries are purged.
        let mut pick_codes: HashSet<String> = HashSet::new();
        for p in [&norm_remote, no_leading] {
            if let Ok(Some(pc)) = state.store.get_pickcode_by_path(p, 0).await
                && !pc.trim().is_empty()
            {
                pick_codes.insert(pc);
            }
            if let Ok(Some(rf)) = state
                .store
                .get_remote_file_by_path(&item.driver_name, p)
                .await
                && !rf.pick_code.trim().is_empty()
            {
                pick_codes.insert(rf.pick_code);
            }
        }

        let _ = state.store.delete_path_pickcode_by_path(&norm_remote).await;
        if no_leading != norm_remote {
            let _ = state.store.delete_path_pickcode_by_path(no_leading).await;
        }
        for pc in pick_codes {
            let _ = state.store.delete_path_pickcode_by_pick_code(&pc).await;
        }

        let _ = state
            .store
            .delete_remote_file_by_path(&item.driver_name, &norm_remote)
            .await;
        if no_leading != norm_remote {
            let _ = state
                .store
                .delete_remote_file_by_path(&item.driver_name, no_leading)
                .await;
        }
        let _ = state.store.delete_file_by_path(&norm_remote).await;
    }

    if !item.remote_file_id.trim().is_empty() {
        let _ = state
            .store
            .delete_remote_file_by_remote_id(&item.driver_name, &item.remote_file_id)
            .await;
    }

    let mut removed_strm_paths = Vec::new();
    for strm_path in candidate_strm_paths {
        let is_strm = StdPath::new(&strm_path)
            .extension()
            .and_then(|e| e.to_str())
            .is_some_and(|e| e.eq_ignore_ascii_case("strm"));
        if !is_strm && !item.local_path.contains(&strm_path) {
            continue;
        }
        if tokio::fs::remove_file(&strm_path).await.is_ok() && is_strm {
            removed_strm_paths.push(strm_path);
        }
    }
    removed_strm_paths
}

async fn purge_due_deletions(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<PurgeDueQuery>,
    body: Bytes,
) -> Response {
    let body_req: PurgeDueBody = serde_json::from_slice(&body).unwrap_or_default();
    let force = parse_force_flag(q.force.as_deref(), body_req.force);
    let cfg = state.config_snapshot();

    let (due_count, due_bytes) = match state.store.summarize_due_pending_deletions().await {
        Ok(summary) => summary,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    if due_count == 0 {
        return api_ok(json!({
            "purged": 0,
            "due_count": 0,
            "due_bytes": 0,
            "message": "没有到期的待删除文件",
        }));
    }

    let max_files = cfg.emby.effective_batch_limit_files() as i64;
    let max_gb = cfg.emby.effective_batch_limit_gb();
    let max_bytes = (max_gb as i64).saturating_mul(1024 * 1024 * 1024);

    if !force && (due_count > max_files || due_bytes > max_bytes) {
        let reason = if due_count > max_files {
            format!(
                "触发批量删除熔断护栏: 待清理文件数 {due_count} 超过安全上限 {max_files}，已暂停自动清理（如需强制清理请传 force=true）"
            )
        } else {
            format!(
                "触发批量删除熔断护栏: 待清理体积 {:.2} GB 超过安全上限 {max_gb} GB，已暂停自动清理（如需强制清理请传 force=true）",
                (due_bytes as f64) / (1024.0 * 1024.0 * 1024.0)
            )
        };
        state.emit_system_log(
            "warn",
            "emby",
            reason.clone(),
            Some(json!({
                "due_count": due_count,
                "due_bytes": due_bytes,
                "max_files": max_files,
                "max_gb": max_gb,
            })),
        );
        return (
            StatusCode::CONFLICT,
            Json(json!({
                "error": reason,
                "circuit_breaker": true,
                "purged": 0,
                "due_count": due_count,
                "due_bytes": due_bytes,
                "max_files": max_files,
                "max_gb": max_gb,
                "max_bytes": max_bytes,
            })),
        )
            .into_response();
    }

    const CLOUD_DELETE_CHUNK: usize = 50;
    let mut purged = 0usize;
    let mut failed = 0usize;
    let mut removed_strm_paths = Vec::new();
    let mut any_remote_deleted = false;
    let mut seen_ids: HashSet<i64> = HashSet::new();

    loop {
        let due = match state.store.list_due_pending_deletions(500).await {
            Ok(rows) => rows,
            Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
        };
        let batch: Vec<PendingDeletionRow> = due
            .into_iter()
            .filter(|r| seen_ids.insert(r.id))
            .collect();
        if batch.is_empty() {
            break;
        }

        let mut by_driver: BTreeMap<String, Vec<PendingDeletionRow>> = BTreeMap::new();
        for item in batch {
            by_driver
                .entry(item.driver_name.clone())
                .or_default()
                .push(item);
        }

        for (driver_name, rows) in by_driver {
            let (remote_rows, local_only): (Vec<_>, Vec<_>) = rows
                .into_iter()
                .partition(|r| !r.remote_file_id.trim().is_empty());

            for item in local_only {
                let removed = cleanup_purged_deletion_artifacts(&state, &cfg, &item).await;
                removed_strm_paths.extend(removed);
                let _ = state
                    .store
                    .update_pending_deletion_status(item.id, "purged", "")
                    .await;
                purged += 1;
            }

            if remote_rows.is_empty() {
                continue;
            }

            let driver_opt = if !driver_name.trim().is_empty() {
                state
                    .drivers
                    .get(driver_name.trim())
                    .or_else(|| {
                        state
                            .pool115
                            .driver_by_name(driver_name.trim())
                            .map(|d| d as Arc<dyn StorageDriver>)
                    })
                    .or_else(|| state.drivers.default_115())
            } else {
                state.drivers.default_115()
            };

            let Some(driver) = driver_opt else {
                let msg = format!("storage driver unavailable: {driver_name}");
                for item in remote_rows {
                    let _ = state
                        .store
                        .update_pending_deletion_status(item.id, "failed", &msg)
                        .await;
                    failed += 1;
                }
                continue;
            };

            let mut aborted_driver = false;
            for chunk in remote_rows.chunks(CLOUD_DELETE_CHUNK) {
                if aborted_driver {
                    for item in chunk {
                        let _ = state
                            .store
                            .update_pending_deletion_status(
                                item.id,
                                "failed",
                                "aborted due to upstream rate limit or auth error",
                            )
                            .await;
                        failed += 1;
                    }
                    continue;
                }
                let ids: Vec<String> = chunk
                    .iter()
                    .map(|r| r.remote_file_id.trim().to_owned())
                    .collect();
                match driver.delete_files(&ids).await {
                    Ok(()) => {
                        any_remote_deleted = true;
                        for item in chunk {
                            let removed =
                                cleanup_purged_deletion_artifacts(&state, &cfg, item).await;
                            removed_strm_paths.extend(removed);
                            let _ = state
                                .store
                                .update_pending_deletion_status(item.id, "purged", "")
                                .await;
                            purged += 1;
                        }
                    }
                    Err(e) if e.is_rate_limited_or_risk() || e.is_auth() => {
                        let msg = e.to_string();
                        aborted_driver = true;
                        for item in chunk {
                            let _ = state
                                .store
                                .update_pending_deletion_status(item.id, "failed", &msg)
                                .await;
                            failed += 1;
                        }
                    }
                    Err(_) => {
                        // Partial failure fallback: attempt per-item deletion.
                        for item in chunk {
                            let fid = item.remote_file_id.trim().to_owned();
                            match driver.delete_files(std::slice::from_ref(&fid)).await {
                                Ok(()) => {
                                    any_remote_deleted = true;
                                    let removed =
                                        cleanup_purged_deletion_artifacts(&state, &cfg, item)
                                            .await;
                                    removed_strm_paths.extend(removed);
                                    let _ = state
                                        .store
                                        .update_pending_deletion_status(item.id, "purged", "")
                                        .await;
                                    purged += 1;
                                }
                                Err(item_err) => {
                                    let msg = item_err.to_string();
                                    let _ = state
                                        .store
                                        .update_pending_deletion_status(item.id, "failed", &msg)
                                        .await;
                                    failed += 1;
                                    if item_err.is_rate_limited_or_risk() || item_err.is_auth() {
                                        aborted_driver = true;
                                        break;
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
    }

    if any_remote_deleted {
        state.pool115.clear_direct_cache();
    }
    if purged > 0 {
        notify_media_servers_best_effort(&state, &cfg, &[], &removed_strm_paths).await;
        state.emit_system_log(
            "success",
            "emby",
            format!(
                "延迟回收已清理 {purged} 个到期文件（失败 {failed}，联动清理 STRM {} 个）",
                removed_strm_paths.len()
            ),
            Some(json!({
                "purged": purged,
                "failed": failed,
                "removed_strm": removed_strm_paths.len(),
                "force": force,
            })),
        );
    }

    api_ok(json!({
        "purged": purged,
        "failed": failed,
        "due_count": due_count,
        "due_bytes": due_bytes,
        "removed_strm_count": removed_strm_paths.len(),
        "message": format!("已清理 {purged} 个到期文件"),
    }))
}

async fn restore_pending_deletion(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.services.filemanager.restore_pending_deletion(id).await {
        Ok(()) => api_ok(json!({ "restored": true, "id": id })),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn purge_single_deletion(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let cfg = state.config_snapshot();
    let item_opt = state.store.get_pending_deletion(id).await.ok().flatten();
    match state.services.filemanager.purge_single_deletion(id).await {
        Ok(()) => {
            let mut removed = Vec::new();
            if let Some(ref item) = item_opt {
                removed = cleanup_purged_deletion_artifacts(&state, &cfg, item).await;
                if !item.remote_file_id.trim().is_empty() {
                    state.pool115.clear_direct_cache();
                }
            }
            notify_media_servers_best_effort(&state, &cfg, &[], &removed).await;
            api_ok(json!({
                "purged": true,
                "id": id,
                "removed_strm_count": removed.len(),
            }))
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex as StdMutex;

    use async_trait::async_trait;
    use axum::body::Body;
    use axum::http::{header, Request};
    use hexgate_core::config::{LocalRootConfig, OrganizerTaskConfig, StrmTaskConfig};
    use hexgate_core::{
        BehaviorEvent, DownloadInfo, HexError, Result as HexResult, SpaceInfo, UploadOutcome,
        VfsKind,
    };
    use hexgate_db::{Database, RemoteFileCacheRow};
    use tower::ServiceExt;

    type ReceivedShareCall = (String, String, String, Option<Vec<String>>);

    struct MockCloudDriver {
        dirs: StdMutex<BTreeMap<String, String>>,
        received_shares: StdMutex<Vec<ReceivedShareCall>>,
        deleted_ids: StdMutex<Vec<String>>,
    }

    impl MockCloudDriver {
        fn new() -> Self {
            let mut dirs = BTreeMap::new();
            dirs.insert("/".into(), "0".into());
            Self {
                dirs: StdMutex::new(dirs),
                received_shares: StdMutex::new(Vec::new()),
                deleted_ids: StdMutex::new(Vec::new()),
            }
        }
    }

    #[async_trait]
    impl StorageDriver for MockCloudDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "115"
        }
        async fn list_dir(&self, _dir_id: &str) -> HexResult<Vec<VfsFile>> {
            Ok(Vec::new())
        }
        async fn get_dir_by_path(&self, path: &str) -> HexResult<VfsFile> {
            let norm = normalize_cloud_path(path);
            let guard = self.dirs.lock().unwrap();
            if let Some(id) = guard.get(&norm) {
                return Ok(VfsFile {
                    id: id.clone(),
                    name: norm.rsplit('/').next().unwrap_or("").to_owned(),
                    path: norm,
                    is_dir: true,
                    ..Default::default()
                });
            }
            Err(HexError::NotFound(format!("dir not found: {norm}")))
        }
        async fn mkdir(&self, _parent_id: &str, name: &str) -> HexResult<String> {
            let mut guard = self.dirs.lock().unwrap();
            let id = format!("dir_{name}");
            guard.insert(format!("/{name}"), id.clone());
            Ok(id)
        }
        async fn list_flat_tree(
            &self,
            _dir_id: &str,
            _root_path: &str,
            _max_depth: Option<u8>,
        ) -> HexResult<Vec<VfsFile>> {
            Ok(Vec::new())
        }
        async fn resolve_download(&self, _pick_code: &str, _ua: &str) -> HexResult<DownloadInfo> {
            Err(HexError::Unsupported("mock".into()))
        }
        async fn batch_rename(&self, _renames: &std::collections::HashMap<String, String>) -> HexResult<()> {
            Ok(())
        }
        async fn move_files(&self, _target_dir_id: &str, _file_ids: &[String]) -> HexResult<()> {
            Ok(())
        }
        async fn copy_files(&self, _target_dir_id: &str, _file_ids: &[String]) -> HexResult<()> {
            Ok(())
        }
        async fn delete_files(&self, file_ids: &[String]) -> HexResult<()> {
            self.deleted_ids
                .lock()
                .unwrap()
                .extend(file_ids.iter().cloned());
            Ok(())
        }
        async fn list_changes(&self, _limit: usize, _pages: usize) -> HexResult<Vec<BehaviorEvent>> {
            Ok(Vec::new())
        }
        async fn upload_file(
            &self,
            _local_path: &std::path::Path,
            _remote_dir_id: &str,
            _remote_name: &str,
        ) -> HexResult<UploadOutcome> {
            Err(HexError::Unsupported("mock".into()))
        }
        async fn space_info(&self) -> HexResult<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
        async fn receive_share(
            &self,
            share_code: &str,
            receive_code: &str,
            target_dir_id: &str,
        ) -> HexResult<()> {
            self.received_shares.lock().unwrap().push((
                share_code.to_owned(),
                receive_code.to_owned(),
                target_dir_id.to_owned(),
                None,
            ));
            Ok(())
        }
        async fn receive_share_selective(
            &self,
            share_code: &str,
            receive_code: &str,
            target_dir_id: &str,
            file_ids: Option<&[String]>,
        ) -> HexResult<()> {
            self.received_shares.lock().unwrap().push((
                share_code.to_owned(),
                receive_code.to_owned(),
                target_dir_id.to_owned(),
                file_ids.map(|s| s.to_vec()),
            ));
            Ok(())
        }
    }

    async fn test_app_and_token() -> (tempfile::TempDir, AppState, Router, String) {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        let app = crate::routes::build_router(state.clone());
        let tok = crate::auth::issue_admin_token(&state.jwt_secret(), "admin").unwrap();
        (dir, state, app, tok)
    }

    async fn post_json(
        app: &Router,
        uri: &str,
        token: Option<&str>,
        body: Value,
    ) -> (StatusCode, Value) {
        let mut req = Request::builder()
            .method("POST")
            .uri(uri)
            .header(header::CONTENT_TYPE, "application/json");
        if let Some(t) = token {
            req = req.header(header::AUTHORIZATION, format!("Bearer {t}"));
        }
        let resp = app
            .clone()
            .oneshot(req.body(Body::from(body.to_string())).unwrap())
            .await
            .unwrap();
        let st = resp.status();
        let bytes = axum::body::to_bytes(resp.into_body(), 1024 * 1024)
            .await
            .unwrap();
        let val = serde_json::from_slice(&bytes).unwrap_or(Value::Null);
        (st, val)
    }

    #[tokio::test]
    async fn files_organize_local_only_organizes_selected_items() {
        let (dir, state, app, tok) = test_app_and_token().await;
        let inbox = dir.path().join("inbox");
        let movies = dir.path().join("movies");
        std::fs::create_dir_all(&inbox).unwrap();
        std::fs::create_dir_all(&movies).unwrap();
        std::fs::write(inbox.join("Dune.2021.1080p.mkv"), vec![0u8; 64]).unwrap();
        std::fs::write(inbox.join("Arrival.2016.1080p.mkv"), vec![0u8; 64]).unwrap();

        {
            let mut cfg = state.config.write();
            cfg.file_manager.local_roots = vec![LocalRootConfig {
                name: "inbox".into(),
                path: inbox.to_string_lossy().into_owned(),
                ..Default::default()
            }];
            cfg.organizer.tasks = vec![OrganizerTaskConfig {
                name: "local-test".into(),
                enabled: true,
                task_type: "local".into(),
                local_mode: "move".into(),
                source_path: inbox.to_string_lossy().into_owned(),
                movie_dest_path: movies.to_string_lossy().into_owned(),
                tv_dest_path: movies.to_string_lossy().into_owned(),
                min_video_size_mb: 0,
                ..Default::default()
            }];
        }
        state
            .services
            .filemanager
            .set_local_roots(&state.config.read().file_manager.local_roots)
            .unwrap();

        let (st, res) = post_json(
            &app,
            "/api/files/organize",
            Some(&tok),
            json!({
                "source": "local",
                "task_index": 0,
                "root": "inbox",
                "paths": ["Dune.2021.1080p.mkv"]
            }),
        )
        .await;
        assert_eq!(st, StatusCode::OK, "unexpected response: {res}");
        // Unselected sibling file MUST remain untouched!
        assert!(inbox.join("Arrival.2016.1080p.mkv").exists());
        assert_eq!(res["report"]["processed"], 1);
    }

    #[tokio::test]
    async fn share_transfer_webhook_enforces_switch_accepts_link_and_creates_pipeline() {
        let (_dir, state, app, _tok) = test_app_and_token().await;
        let mock_drv = Arc::new(MockCloudDriver::new());
        state.drivers.register("115", mock_drv.clone());
        {
            let mut cfg = state.config.write();
            cfg.system.webhook_api_key = "hook-secret".into();
            cfg.organizer.share_transfer.enabled = false;
        }

        // Disabled switch must fail closed with 403 when key is valid
        let (st_disabled, _) = post_json(
            &app,
            "/api/share-transfer?key=hook-secret",
            None,
            json!({ "link": "https://115cdn.com/s/sw12345?password=abcd" }),
        )
        .await;
        assert_eq!(st_disabled, StatusCode::FORBIDDEN);

        // Enable share transfer -> real 115 link succeeds into /HexGate收件箱 & creates pipeline job
        state.config.write().organizer.share_transfer.enabled = true;
        let (st, body) = post_json(
            &app,
            "/api/share-transfer?key=hook-secret",
            None,
            json!({
                "link": "https://115cdn.com/s/sw12345?password=abcd",
                "tmdb_id": 438631,
                "media_type": "movie",
                "title": "Dune"
            }),
        )
        .await;
        assert_eq!(st, StatusCode::OK, "body={body}");
        assert_eq!(body["save_path"], DEFAULT_TRANSFER_INBOX_DIR);
        let pipe_id = body["pipeline_job_id"].as_i64().unwrap();
        assert!(pipe_id > 0);
        let job = state
            .store
            .get_media_pipeline_job(pipe_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(job.tmdb_id, 438631);
        assert_eq!(job.identity_mode, "locked");

        let calls = mock_drv.received_shares.lock().unwrap();
        assert_eq!(calls.len(), 1);
        assert_eq!(calls[0].0, "sw12345");
        assert_eq!(calls[0].1, "abcd");
        assert_ne!(calls[0].2, "0");
    }

    #[tokio::test]
    async fn pending_deletions_purge_enforces_circuit_breaker_and_cleans_caches() {
        let (dir, state, app, tok) = test_app_and_token().await;
        let mock_drv = Arc::new(MockCloudDriver::new());
        state.drivers.register("115", mock_drv.clone());
        let strm_out = dir.path().join("strm");
        std::fs::create_dir_all(strm_out.join("Movies")).unwrap();
        let strm_file = strm_out.join("Movies/Test1.strm");
        std::fs::write(&strm_file, "http://127.0.0.1/d/115/Movies/Test1.mkv").unwrap();

        {
            let mut cfg = state.config.write();
            cfg.emby.auto_delete_batch_limit_files = 2;
            cfg.strm.output_dir = strm_out.to_string_lossy().into_owned();
            cfg.strm.tasks = vec![StrmTaskConfig {
                name: "main".into(),
                enabled: true,
                storage_name: "115".into(),
                path: "/".into(),
                output_dir: strm_out.to_string_lossy().into_owned(),
                ..Default::default()
            }];
        }

        let past = (Utc::now() - chrono::Duration::hours(2)).to_rfc3339();
        for i in 1..=3 {
            let path = format!("/Movies/Test{i}.mkv");
            let pc = format!("pc_{i}");
            state
                .store
                .upsert_path_pickcodes_batch(&[(path.clone(), pc.clone())], 1)
                .await
                .unwrap();
            state
                .store
                .upsert_remote_file(&RemoteFileCacheRow {
                    driver_name: "115".into(),
                    parent_path: "/Movies".into(),
                    path: path.clone(),
                    file_id: format!("fid_{i}"),
                    parent_id: "dir_movies".into(),
                    name: format!("Test{i}.mkv"),
                    is_dir: false,
                    size: 1000,
                    pick_code: pc,
                    ..Default::default()
                })
                .await
                .unwrap();
            state
                .store
                .enqueue_pending_deletion(&PendingDeletionRow {
                    id: 0,
                    source: "wash".into(),
                    driver_name: "115".into(),
                    remote_file_id: format!("fid_{i}"),
                    remote_path: path,
                    local_path: String::new(),
                    size_bytes: 1000,
                    reason: "upgrade".into(),
                    status: "pending".into(),
                    purge_after: past.clone(),
                    error_message: String::new(),
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await
                .unwrap();
        }

        // Without force -> 409 Conflict circuit breaker!
        let (st_blocked, blocked_body) =
            post_json(&app, "/api/deletions/pending/purge", Some(&tok), json!({})).await;
        assert_eq!(st_blocked, StatusCode::CONFLICT, "body={blocked_body}");
        assert_eq!(blocked_body["circuit_breaker"], true);
        assert_eq!(blocked_body["due_count"], 3);
        assert!(mock_drv.deleted_ids.lock().unwrap().is_empty());

        // With ?force=true -> purges cloud files, deletes path_pickcode, remote_file_cache, and .strm!
        let (st_ok, ok_body) = post_json(
            &app,
            "/api/deletions/pending/purge?force=true",
            Some(&tok),
            json!({}),
        )
        .await;
        assert_eq!(st_ok, StatusCode::OK, "body={ok_body}");
        assert_eq!(ok_body["purged"], 3);
        assert_eq!(mock_drv.deleted_ids.lock().unwrap().len(), 3);
        assert!(
            state
                .store
                .get_pickcode_by_path("/Movies/Test1.mkv", 0)
                .await
                .unwrap()
                .is_none()
        );
        assert!(
            state
                .store
                .get_remote_file_by_path("115", "/Movies/Test1.mkv")
                .await
                .unwrap()
                .is_none()
        );
        assert!(!strm_file.exists());
    }
}
