//! Storages, unified multi-driver file manager (local multi-root + cloud drivers + 115),
//! streaming cross-driver `bridge-copy`, cross-account `115/rapid-transfer`, manual organize,
//! share transfers, and delayed pending deletions recycle bin.

use std::collections::{BTreeMap, HashSet};
use std::sync::{Arc, Mutex, OnceLock};

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post};
use axum::{Json, Router};
use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::{normalize_cloud_path, StorageDriver, VfsFile};
use hexgate_organizer::{
    LocalOrganizer, LocalOrganizerOptions, OrganizeRunOptions, OrganizerEngine,
};
use hexgate_services::{
    P115RapidTransferRequest, TransferCancelToken, TransferEndpoint, TransferProgress,
};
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
    source_items: Vec<SourceItemInput>,
    #[serde(default)]
    dry_run: Option<bool>,
}

async fn files_organize(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<OrganizeFilesReq>,
) -> Response {
    let cfg = state.config_snapshot();
    let source_is_local = req.source.trim().eq_ignore_ascii_case("local");
    let task_index = req.task_index.unwrap_or(0);
    let task_opt = cfg.organizer.tasks.get(task_index).cloned();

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
        if let Some(first_rel) = req.paths.first()
            && let Ok(resolved) = state
                .services
                .filemanager
                .local()
                .resolve_item_path(&root_name, first_rel)
        {
            if resolved.is_dir() {
                task.source_path = resolved.to_string_lossy().into_owned();
            } else if let Some(parent) = resolved.parent() {
                task.source_path = parent.to_string_lossy().into_owned();
            }
        }

        let local_org = LocalOrganizer::new(
            state.store.clone(),
            state.events.clone(),
            Arc::new(state.tmdb_client()),
            Arc::new(state.douban_client()),
        );
        return match local_org
            .run_task(
                task_index,
                &task,
                &cfg.movie,
                &cfg.tv,
                None,
                &LocalOrganizerOptions::default(),
            )
            .await
        {
            Ok(rep) => {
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
    let storage = resolve_cloud_storage_name(
        &req.source,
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
        .or_else(|| state.pool115.driver_by_name(&storage).map(|d| d as Arc<dyn StorageDriver>))
        .or_else(|| state.drivers.default_115());
    let Some(driver) = driver else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("未找到云端存储驱动: {storage}"),
        );
    };

    let source_dir = if !req.source_path.trim().is_empty() {
        normalize_cloud_path(&req.source_path)
    } else if let Some(first) = req.source_items.first()
        && !first.path.trim().is_empty()
    {
        let norm = normalize_cloud_path(&first.path);
        if first.is_dir {
            norm
        } else {
            norm.rsplit_once('/')
                .map(|(p, _)| if p.is_empty() { "/" } else { p })
                .unwrap_or("/")
                .to_owned()
        }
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

    let engine = OrganizerEngine::new(
        state.store.clone(),
        state.events.clone(),
        cfg.organizer.clone(),
    )
    .with_policies(cfg.movie.clone(), cfg.tv.clone())
    .with_tmdb_client(Arc::new(state.tmdb_client()))
    .with_douban_client(Arc::new(state.douban_client()));

    let opts = OrganizeRunOptions {
        task_index: task_index as i64,
        task_config: task_opt.clone(),
        movie_policy: Some(cfg.movie.clone()),
        tv_policy: Some(cfg.tv.clone()),
        min_video_size_mb: task_opt
            .as_ref()
            .map(|t| t.min_video_size_mb)
            .unwrap_or(0),
        ..Default::default()
    };

    match engine
        .organize_with_options(driver, &task_name, &source_dir, dry_run, opts)
        .await
    {
        Ok(rep) => {
            state.emit_system_log(
                "info",
                "organizer",
                format!(
                    "已在文件管理中完成云端整理「{task_name}」（成功 {} / 失败 {}）",
                    rep.succeeded, rep.failed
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

#[derive(Deserialize)]
struct ShareTransferReq {
    #[serde(default)]
    storage: String,
    share_code: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    target_dir: String,
    #[serde(default, alias = "key", alias = "token")]
    api_key: String,
}

async fn files_share_transfer(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<ShareTransferReq>,
) -> Response {
    match state
        .services
        .filemanager
        .share_transfer(
            &req.storage,
            &req.share_code,
            &req.receive_code,
            &req.target_dir,
        )
        .await
    {
        Ok(()) => api_ok(json!({ "ok": true })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_share_transfer_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(req): Query<ShareTransferReq>,
) -> Response {
    match state
        .services
        .filemanager
        .share_transfer(
            &req.storage,
            &req.share_code,
            &req.receive_code,
            &req.target_dir,
        )
        .await
    {
        Ok(()) => api_ok(json!({ "ok": true })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn public_share_transfer_get(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(req): Query<ShareTransferReq>,
) -> Response {
    if let Err(resp) = verify_webhook_or_admin(&state, &headers, Some(&req.api_key)) {
        return resp;
    }
    match state
        .services
        .filemanager
        .share_transfer(
            &req.storage,
            &req.share_code,
            &req.receive_code,
            &req.target_dir,
        )
        .await
    {
        Ok(()) => api_ok(json!({ "ok": true })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn public_share_transfer_post(
    State(state): State<AppState>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let req: ShareTransferReq = match serde_json::from_slice(&body) {
        Ok(r) => r,
        Err(e) => {
            if let Err(resp) = verify_webhook_or_admin(&state, &headers, None) {
                return resp;
            }
            return api_err(
                StatusCode::UNPROCESSABLE_ENTITY,
                format!("invalid share-transfer payload: {e}"),
            );
        }
    };
    if let Err(resp) = verify_webhook_or_admin(&state, &headers, Some(&req.api_key)) {
        return resp;
    }
    match state
        .services
        .filemanager
        .share_transfer(
            &req.storage,
            &req.share_code,
            &req.receive_code,
            &req.target_dir,
        )
        .await
    {
        Ok(()) => api_ok(json!({ "ok": true })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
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

async fn purge_due_deletions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.filemanager.purge_due_deletions(200).await {
        Ok(purged) => api_ok(json!({ "purged": purged })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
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
    match state.services.filemanager.purge_single_deletion(id).await {
        Ok(()) => api_ok(json!({ "purged": true, "id": id })),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}
