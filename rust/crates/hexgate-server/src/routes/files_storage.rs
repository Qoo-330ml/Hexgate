//! Storages, unified multi-driver file manager, share transfers, and delayed pending deletions.

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post};
use axum::{Json, Router};
use serde::Deserialize;
use serde_json::{json, Value};

use crate::auth::AdminAuth;
use crate::routes::{api_err, verify_webhook_or_admin};
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        .route("/api/storages", get(list_storages))
        .route("/api/storages/test", post(test_storage))
        .route("/api/storages/folders", get(files_list))
        .route("/api/delete-storage/{name}", delete(delete_storage))
        .route(
            "/api/share-transfer",
            get(public_share_transfer_get).post(public_share_transfer_post),
        )
        .route("/api/organizer/share-transfer", post(files_share_transfer))
        // Legacy & Unified File Manager endpoints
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
        // Go-parity source-scoped File Manager endpoints
        .route("/api/files/{source}/list", get(files_list_scoped))
        .route("/api/files/{source}/mkdir", post(files_mkdir_scoped))
        .route("/api/files/{source}/rename", post(files_rename_scoped))
        .route("/api/files/{source}/move", post(files_move_scoped))
        .route("/api/files/{source}/copy", post(files_copy_scoped))
        .route("/api/files/{source}", delete(files_delete_scoped))
        // Pending Deletions Recycle Bin
        .route("/api/deletions/pending", get(list_pending_deletions))
        .route("/api/deletions/pending/purge", post(purge_due_deletions))
        .route("/api/deletions/pending/purge-due", post(purge_due_deletions))
        .route(
            "/api/deletions/pending/{id}/restore",
            post(restore_pending_deletion),
        )
        .route(
            "/api/deletions/pending/{id}/purge",
            post(purge_single_deletion),
        )
}

async fn list_storages(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!({ "storages": state.drivers.list() }))
}

#[derive(Deserialize)]
struct TestStorageReq {
    #[serde(default)]
    storage: String,
}

async fn test_storage(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<TestStorageReq>,
) -> Response {
    match state.services.filemanager.space_info(&req.storage).await {
        Ok(info) => Json(json!({ "ok": true, "space": info })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn delete_storage(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(name): Path<String>,
) -> Json<Value> {
    state.drivers.unregister(&name);
    Json(json!({ "deleted": name }))
}

async fn files_roots(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    Json(json!({ "roots": state.drivers.list() }))
}

#[derive(Deserialize)]
struct StoragePathQuery {
    #[serde(default)]
    storage: String,
    #[serde(default = "default_root_path")]
    path: String,
    #[serde(default)]
    refresh: bool,
}
fn default_root_path() -> String {
    "/".into()
}

async fn files_list(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    match state
        .services
        .filemanager
        .list_with_refresh(&q.storage, &q.path, q.refresh)
        .await
    {
        Ok(files) => Json(json!({ "files": files })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_list_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    match state
        .services
        .filemanager
        .list_with_refresh(&source, &q.path, q.refresh)
        .await
    {
        Ok(files) => Json(json!({ "source": source, "files": files })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct MkdirReq {
    #[serde(default)]
    storage: String,
    path: String,
}

async fn files_mkdir(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MkdirReq>,
) -> Response {
    match state.services.filemanager.mkdir(&req.storage, &req.path).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_mkdir_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<MkdirReq>,
) -> Response {
    match state.services.filemanager.mkdir(&source, &req.path).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RenameReq {
    #[serde(default)]
    storage: String,
    file_id: String,
    new_name: String,
}

async fn files_rename(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RenameReq>,
) -> Response {
    match state
        .services
        .filemanager
        .rename(&req.storage, &req.file_id, &req.new_name)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_rename_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<RenameReq>,
) -> Response {
    match state
        .services
        .filemanager
        .rename(&source, &req.file_id, &req.new_name)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct MoveCopyReq {
    #[serde(default)]
    storage: String,
    file_ids: Vec<String>,
    target_dir_id: String,
}

async fn files_move(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    match state
        .services
        .filemanager
        .move_files(&req.storage, &req.file_ids, &req.target_dir_id)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_move_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    match state
        .services
        .filemanager
        .move_files(&source, &req.file_ids, &req.target_dir_id)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_copy(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    match state
        .services
        .filemanager
        .copy_files(&req.storage, &req.file_ids, &req.target_dir_id)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_copy_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<MoveCopyReq>,
) -> Response {
    match state
        .services
        .filemanager
        .copy_files(&source, &req.file_ids, &req.target_dir_id)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DeleteFilesReq {
    #[serde(default)]
    storage: String,
    file_ids: Vec<String>,
    #[serde(default)]
    immediate: bool,
    #[serde(default)]
    reason: String,
}

async fn files_delete(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<DeleteFilesReq>,
) -> Response {
    delete_files_inner(&state, &req.storage, &req.file_ids, req.immediate, &req.reason).await
}

async fn files_delete_scoped(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(source): Path<String>,
    Json(req): Json<DeleteFilesReq>,
) -> Response {
    delete_files_inner(&state, &source, &req.file_ids, req.immediate, &req.reason).await
}

async fn delete_files_inner(
    state: &AppState,
    storage: &str,
    file_ids: &[String],
    immediate: bool,
    reason: &str,
) -> Response {
    if immediate {
        match state
            .services
            .filemanager
            .delete_immediate(storage, file_ids)
            .await
        {
            Ok(()) => Json(json!({ "deleted": file_ids.len() })).into_response(),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    } else {
        let mut ids = Vec::new();
        for fid in file_ids {
            if let Ok(id) = state
                .services
                .filemanager
                .schedule_deletion(storage, fid, "", "", 0, reason, 24)
                .await
            {
                ids.push(id);
            }
        }
        Json(json!({ "queued": ids })).into_response()
    }
}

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
        Ok(()) => Json(json!({ "ok": true })).into_response(),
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
        Ok(()) => Json(json!({ "ok": true })).into_response(),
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
            return api_err(StatusCode::UNPROCESSABLE_ENTITY, format!("invalid share-transfer payload: {e}"));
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
        Ok(()) => Json(json!({ "ok": true })).into_response(),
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
        Ok(hash) => Json(json!({ "info_hash": hash })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn files_space(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<StoragePathQuery>,
) -> Response {
    match state.services.filemanager.space_info(&q.storage).await {
        Ok(info) => Json(info).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn list_pending_deletions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_pending_deletions(200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn purge_due_deletions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.filemanager.purge_due_deletions(200).await {
        Ok(purged) => Json(json!({ "purged": purged })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn restore_pending_deletion(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.services.filemanager.restore_pending_deletion(id).await {
        Ok(()) => Json(json!({ "restored": true, "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn purge_single_deletion(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.services.filemanager.purge_single_deletion(id).await {
        Ok(()) => Json(json!({ "purged": true, "id": id })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}
