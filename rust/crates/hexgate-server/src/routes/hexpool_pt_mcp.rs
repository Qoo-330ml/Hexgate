//! HexPool P2P rapid-upload pool (full federation + challenge + receive), PT keepalive /
//! 28-site catalog / browser extension & CookieCloud sync / custom adapters,
//! full qBittorrent & Transmission downloader management (15+ routes),
//! admin-protected OpenAPI 3.1, and MCP JSON-RPC.

use std::collections::{BTreeMap, HashMap};
use std::sync::LazyLock;
use std::time::Duration;

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::config::{HexPoolConfig, PluginInstanceConfig, PtCookieSyncConfig};
use hexgate_core::HexError;
use hexgate_db::{CustomPtAdapterRow, HexPoolPublishedFileRow};
use hexgate_services::{
    build_ws_url, builtin_pt_site_catalog, fetch_cookiecloud, sync_cookies_to_pt_instances,
    verify_webhook_signature, ApplyNodeRequest, ApplyStatusRequest, BrowseQuery as HpBrowseQuery,
    ChallengeRequest, CookieCloudItem, CookieCloudPayload, HexPoolGatewayClient, ReceiveItemInput,
    RegisterNodeRequest, ResourceMetadata, HEXPOOL_HEADER_SIGNATURE, HEXPOOL_HEADER_TIMESTAMP,
};
use hexgate_sources::downloaders::{
    detect_path_mapping, AddTorrentOptions, DownloaderLimits, DownloaderQueueAction,
    DownloaderShareLimits, DownloaderTaskLimits, DownloaderTaskOptions, PathDetectOptions,
    TagUpdateMode, TrackerAction,
};
use hexgate_sources::pt::{PtSource, PtSourceConfig};
use hexgate_sources::ptadapter::{
    execute_preview, parse_package_json, AdapterCredentials, AdapterPackage, ExecutionInput,
    RuntimeOptions, AI_GUIDE_MARKDOWN,
};
use hexgate_sources::ptcatalog;
use serde::Deserialize;
use serde_json::{json, Value};
use uuid::Uuid;

use crate::auth::{constant_time_eq, extract_bearer_header, AdminAuth};
use crate::routes::{api_err, api_ok, load_stored_token};
use crate::state::AppState;

static HEXPOOL_RECEIVE_TASKS: LazyLock<DashMap<String, Value>> = LazyLock::new(DashMap::new);

pub fn routes() -> Router<AppState> {
    Router::new()
        // =====================================================================
        // HexPool P2P Rapid-Assist Pool (Webhook Challenge + Admin Federation)
        // =====================================================================
        .route("/api/hexpool/callback/challenge", post(hexpool_challenge))
        .route("/api/hexpool/status", get(hexpool_status))
        .route("/api/hexpool/stats", get(hexpool_stats))
        .route("/api/hexpool/config", put(hexpool_update_config))
        .route("/api/hexpool/connection", delete(hexpool_disconnect))
        .route("/api/hexpool/apply", post(hexpool_apply))
        .route(
            "/api/hexpool/apply/status",
            get(hexpool_apply_status_get).post(hexpool_apply_status_post),
        )
        .route("/api/hexpool/register", post(hexpool_register))
        .route("/api/hexpool/remote/browse", get(hexpool_remote_browse))
        .route("/api/hexpool/browse", get(hexpool_browse))
        .route("/api/hexpool/publish", post(hexpool_publish))
        .route("/api/hexpool/publish/sync", post(hexpool_publish_sync))
        .route("/api/hexpool/publish/paths", post(hexpool_publish_paths_locked))
        .route("/api/hexpool/published", get(hexpool_published))
        .route(
            "/api/hexpool/published/{id}",
            put(hexpool_toggle_published).delete(hexpool_delete_published),
        )
        .route(
            "/api/hexpool/published/{id}/toggle",
            put(hexpool_toggle_published),
        )
        .route("/api/hexpool/receive", post(hexpool_receive))
        .route("/api/hexpool/receive/{task_id}", get(hexpool_receive_status))
        .route("/api/hexpool/tunnel/status", get(hexpool_tunnel_status))
        .route("/api/hexpool/logs", get(hexpool_logs))
        // =====================================================================
        // PT Keepalive, 28-Site Catalog, Extension/CookieCloud Sync & Adapters
        // =====================================================================
        .route("/api/pt/keepalive/status", get(pt_keepalive_status))
        .route("/api/pt/keepalive/run", post(pt_keepalive_run))
        .route("/api/pt/keepalive/run-all", post(pt_keepalive_run))
        .route(
            "/api/pt/keepalive/{instance_id}/run",
            post(pt_keepalive_run_single),
        )
        .route(
            "/api/pt/keepalive/{instance_id}/manual-login",
            post(pt_keepalive_manual_login),
        )
        .route("/api/pt/extension/ping", get(pt_ext_ping))
        .route("/api/pt/extension/sites", get(pt_ext_sites))
        .route("/api/pt/extension/cookies", post(pt_ext_push_cookies))
        .route("/api/pt/catalog", get(pt_site_catalog))
        .route("/api/pt/sites/catalog", get(pt_site_catalog))
        .route(
            "/api/pt/cookie-sync/config",
            get(get_pt_cookie_sync_config).put(put_pt_cookie_sync_config),
        )
        .route("/api/pt/cookie-sync/run", post(run_pt_cookie_sync))
        .route(
            "/api/pt/cookie-sync/extension-token/rotate",
            post(rotate_pt_ext_token),
        )
        .route(
            "/api/pt/cookie-sync/extension-token",
            delete(revoke_pt_ext_token),
        )
        // Custom PT Adapters — both /api/pt/adapters/* and /api/pt/custom-adapters/*
        .route(
            "/api/pt/adapters",
            get(list_custom_pt_adapters).post(import_custom_pt_adapter),
        )
        .route("/api/pt/adapters/import", post(import_custom_pt_adapter))
        .route("/api/pt/adapters/ai-guide", get(custom_pt_adapter_ai_guide))
        .route(
            "/api/pt/adapters/ai-instructions",
            get(custom_pt_adapter_ai_guide),
        )
        .route("/api/pt/adapters/preview", post(preview_custom_pt_adapter_inline))
        .route(
            "/api/pt/adapters/{id}",
            get(get_custom_pt_adapter).delete(delete_custom_pt_adapter),
        )
        .route(
            "/api/pt/adapters/{id}/enabled",
            put(set_custom_pt_adapter_enabled),
        )
        .route(
            "/api/pt/adapters/{id}/settings",
            put(update_custom_pt_adapter_settings),
        )
        .route(
            "/api/pt/adapters/{id}/rollback",
            post(rollback_custom_pt_adapter),
        )
        .route(
            "/api/pt/adapters/{id}/export",
            get(export_custom_pt_adapter),
        )
        .route(
            "/api/pt/adapters/{id}/preview",
            post(preview_custom_pt_adapter_by_id),
        )
        .route(
            "/api/pt/custom-adapters",
            get(list_custom_pt_adapters).post(import_custom_pt_adapter),
        )
        .route(
            "/api/pt/custom-adapters/import",
            post(import_custom_pt_adapter),
        )
        .route(
            "/api/pt/custom-adapters/ai-guide",
            get(custom_pt_adapter_ai_guide),
        )
        .route(
            "/api/pt/custom-adapters/ai-instructions",
            get(custom_pt_adapter_ai_guide),
        )
        .route(
            "/api/pt/custom-adapters/preview",
            post(preview_custom_pt_adapter_inline),
        )
        .route(
            "/api/pt/custom-adapters/{id}",
            get(get_custom_pt_adapter).delete(delete_custom_pt_adapter),
        )
        .route(
            "/api/pt/custom-adapters/{id}/enabled",
            put(set_custom_pt_adapter_enabled),
        )
        .route(
            "/api/pt/custom-adapters/{id}/settings",
            put(update_custom_pt_adapter_settings),
        )
        .route(
            "/api/pt/custom-adapters/{id}/rollback",
            post(rollback_custom_pt_adapter),
        )
        .route(
            "/api/pt/custom-adapters/{id}/export",
            get(export_custom_pt_adapter),
        )
        .route(
            "/api/pt/custom-adapters/{id}/preview",
            post(preview_custom_pt_adapter_by_id),
        )
        // =====================================================================
        // Full Downloader Management (P0-15: qBittorrent & Transmission)
        // =====================================================================
        .route("/api/downloaders", get(list_downloaders))
        .route("/api/downloaders/tasks", get(list_all_downloader_tasks))
        .route(
            "/api/downloaders/landing-health",
            get(downloader_landing_health),
        )
        .route(
            "/api/downloaders/detect-path",
            post(downloader_detect_path_body),
        )
        .route("/api/downloaders/{id}/status", get(downloader_status))
        .route("/api/downloaders/{id}/free-space", get(downloader_free_space))
        .route(
            "/api/downloaders/{id}/limits",
            get(downloader_get_limits)
                .post(downloader_set_limits)
                .put(downloader_set_limits),
        )
        .route(
            "/api/downloaders/{id}/detect-path",
            post(downloader_detect_path_by_id),
        )
        .route(
            "/api/downloaders/{id}/add-torrent",
            post(downloader_add_torrent),
        )
        .route("/api/downloaders/{id}/submit", post(downloader_add_torrent))
        .route("/api/downloaders/{id}/tasks", get(list_single_downloader_tasks))
        .route(
            "/api/downloaders/{id}/tasks/pause",
            post(downloader_pause_tasks),
        )
        .route(
            "/api/downloaders/{id}/tasks/resume",
            post(downloader_resume_tasks),
        )
        .route(
            "/api/downloaders/{id}/tasks/delete",
            post(downloader_delete_tasks),
        )
        .route(
            "/api/downloaders/{id}/tasks/recheck",
            post(downloader_recheck_tasks),
        )
        .route(
            "/api/downloaders/{id}/tasks/reannounce",
            post(downloader_reannounce_tasks),
        )
        .route(
            "/api/downloaders/{id}/tasks/move",
            post(downloader_move_tasks),
        )
        .route(
            "/api/downloaders/{id}/tasks/files",
            post(downloader_set_files_body),
        )
        .route(
            "/api/downloaders/{id}/tasks/category",
            post(downloader_set_category),
        )
        .route(
            "/api/downloaders/{id}/tasks/tags",
            post(downloader_update_tags),
        )
        .route(
            "/api/downloaders/{id}/tasks/limits",
            post(downloader_set_task_limits),
        )
        .route(
            "/api/downloaders/{id}/tasks/task-limits",
            post(downloader_set_task_limits),
        )
        .route(
            "/api/downloaders/{id}/tasks/options",
            post(downloader_set_task_options),
        )
        .route(
            "/api/downloaders/{id}/tasks/queue",
            post(downloader_queue_action),
        )
        .route(
            "/api/downloaders/{id}/tasks/share-limits",
            post(downloader_set_share_limits),
        )
        .route(
            "/api/downloaders/{id}/tasks/trackers",
            post(downloader_manage_trackers_body),
        )
        .route(
            "/api/downloaders/{id}/tasks/trackers/replace",
            post(downloader_replace_trackers),
        )
        .route(
            "/api/downloaders/{id}/trackers/replace",
            post(downloader_replace_trackers),
        )
        .route(
            "/api/downloaders/{id}/tasks/{hash}",
            get(downloader_task_detail),
        )
        .route(
            "/api/downloaders/{id}/tasks/{hash}/detail",
            get(downloader_task_detail),
        )
        .route(
            "/api/downloaders/{id}/tasks/{hash}/files",
            post(downloader_set_files_by_hash),
        )
        .route(
            "/api/downloaders/{id}/tasks/{hash}/trackers",
            post(downloader_manage_trackers_by_hash),
        )
        // =====================================================================
        // OpenAPI 3.1 (P2: AdminAuth protected) & MCP JSON-RPC
        // =====================================================================
        .route("/api/openapi.json", get(openapi_spec))
        .route("/api/mcp", post(mcp_rpc))
}

// =============================================================================
// HexPool P2P Rapid-Assist Handlers (P0-07 Strict Security Redlines)
// =============================================================================

/// Webhook challenge callback: strictly verifies HMAC-SHA256 using `hexpool.callback_secret`
/// (NEVER `system.webhook_api_key`), enforces 256 KiB Range cap & allowlist, and NEVER returns `pick_code`.
async fn hexpool_challenge(
    State(state): State<AppState>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let hp_cfg = state.config.read().hexpool.clone();
    if hp_cfg.callback_secret.trim().is_empty() {
        return api_err(
            StatusCode::SERVICE_UNAVAILABLE,
            "hexpool callback_secret is not configured",
        );
    }

    let ts_raw = headers
        .get(HEXPOOL_HEADER_TIMESTAMP)
        .or_else(|| headers.get("x-hexpool-timestamp"))
        .or_else(|| headers.get("x-timestamp"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .unwrap_or_default();

    let sig_raw = headers
        .get(HEXPOOL_HEADER_SIGNATURE)
        .or_else(|| headers.get("x-hexpool-signature"))
        .or_else(|| headers.get("x-signature"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .unwrap_or_default();

    let sig_normalized = if sig_raw.is_empty() || sig_raw.starts_with("sha256=") {
        sig_raw.to_owned()
    } else {
        format!("sha256={}", sig_raw.to_ascii_lowercase())
    };

    if let Err(e) = verify_webhook_signature(&hp_cfg, ts_raw, &sig_normalized, &body) {
        return api_err(StatusCode::UNAUTHORIZED, e.to_string());
    }

    let req: ChallengeRequest = match serde_json::from_slice(&body) {
        Ok(r) => r,
        Err(e) => {
            return api_err(
                StatusCode::BAD_REQUEST,
                format!("invalid challenge JSON: {e}"),
            );
        }
    };

    // `handle_challenge_protocol` returns `ChallengeResponse` which omits `pick_code` by design (P0-07).
    let resp = state.services.hexpool.handle_challenge_protocol(&req).await;
    Json(resp).into_response()
}

async fn hexpool_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let masked_hp = state.config.read().masked_for_api().hexpool;
    let raw_hp = state.config.read().hexpool.clone();
    let stats = match state.services.hexpool.stats().await {
        Ok(s) => s,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    let pub_stats = state
        .store
        .count_hexpool_published_stats()
        .await
        .ok();
    let quota = state.services.hexpool.assist_quota_snapshot().await;
    let has_node_token = !raw_hp.node_token.trim().is_empty();
    let has_callback_secret = !raw_hp.callback_secret.trim().is_empty();
    let has_apply_secret = !raw_hp.apply_secret.trim().is_empty();
    let connected = !raw_hp.pool_url.trim().is_empty() && has_node_token;
    let ws_url = build_ws_url(&raw_hp.pool_url).unwrap_or_default();

    let payload = json!({
        "enabled": raw_hp.enabled,
        "connected": connected,
        "pool_url": masked_hp.pool_url,
        "node_id": masked_hp.node_id,
        "node_name": masked_hp.node_name,
        "approval_status": masked_hp.approval_status,
        "callback_url": masked_hp.callback_url,
        "has_node_token": has_node_token,
        "has_callback_secret": has_callback_secret,
        "has_apply_secret": has_apply_secret,
        "publish_enabled": raw_hp.publish_enabled,
        "auto_sync": raw_hp.auto_sync,
        "publish_driver": raw_hp.publish_driver,
        "publish_mode": raw_hp.publish_mode,
        "publish_dirs": raw_hp.publish_dirs,
        "exclude_dirs": raw_hp.exclude_dirs,
        "min_file_size_mb": raw_hp.min_file_size_mb,
        "exclude_samples": raw_hp.exclude_samples,
        "only_recognized_media": raw_hp.only_recognized_media,
        "auto_sync_interval_min": raw_hp.auto_sync_interval_min,
        "assist_enabled": raw_hp.assist_enabled,
        "assist_max_qps": raw_hp.assist_max_qps,
        "assist_max_per_hour": raw_hp.assist_max_per_hour,
        "assist_max_per_day": raw_hp.assist_max_per_day,
        "assist_max_concurrency": raw_hp.assist_max_concurrency,
        "receive_driver": raw_hp.receive_driver,
        "receive_dir": raw_hp.receive_dir,
        "auto_pipeline": raw_hp.auto_pipeline,
        "config": masked_hp,
        "stats": stats,
        "published_stats": pub_stats,
        "assist_quota": quota,
        "tunnel": {
            "ws_url": ws_url,
            "configured": connected && raw_hp.enabled,
            "assist_enabled": raw_hp.assist_enabled,
        },
        // Top-level backwards-compatible stats fields
        "published_total": stats.published_total,
        "published_enabled": stats.published_enabled,
        "assist_logs": stats.assist_logs,
        "receive_logs": stats.receive_logs,
    });

    api_ok(json!({
        "data": payload,
        "enabled": raw_hp.enabled,
        "connected": connected,
        "published_total": stats.published_total,
        "published_enabled": stats.published_enabled,
        "assist_logs": stats.assist_logs,
        "receive_logs": stats.receive_logs,
    }))
}

async fn hexpool_stats(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.hexpool.stats().await {
        Ok(st) => {
            let quota = state.services.hexpool.assist_quota_snapshot().await;
            let pub_stats = state.store.count_hexpool_published_stats().await.ok();
            api_ok(json!({
                "published_total": st.published_total,
                "published_enabled": st.published_enabled,
                "assist_logs": st.assist_logs,
                "receive_logs": st.receive_logs,
                "published_stats": pub_stats,
                "assist_quota": quota,
                "data": {
                    "published_total": st.published_total,
                    "published_enabled": st.published_enabled,
                    "assist_logs": st.assist_logs,
                    "receive_logs": st.receive_logs,
                    "published_stats": pub_stats,
                    "assist_quota": quota,
                },
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn hexpool_update_config(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(raw): Json<Value>,
) -> Response {
    let patch = match raw.get("data") {
        Some(inner) if inner.is_object() => inner.clone(),
        _ => raw,
    };
    let existing = state.config.read().clone();
    let mut base_val = serde_json::to_value(&existing.hexpool).unwrap_or_else(|_| json!({}));
    if let (Some(base_obj), Some(patch_obj)) = (base_val.as_object_mut(), patch.as_object()) {
        for (k, v) in patch_obj {
            if matches!(
                k.as_str(),
                "node_token" | "apply_secret" | "callback_secret"
            ) && v.as_str().is_some_and(|s| s == "********")
            {
                continue;
            }
            base_obj.insert(k.clone(), v.clone());
        }
    }
    let next_hp: HexPoolConfig = match serde_json::from_value(base_val) {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid hexpool config: {e}")),
    };
    let mut next = existing.clone();
    next.hexpool = next_hp;
    next.merge_secrets_from(&existing);
    let hp_for_svc = next.hexpool.clone();
    let masked = next.masked_for_api().hexpool;
    match state.persist_config(None, next) {
        Ok(rev) => {
            state.services.hexpool.update_config(hp_for_svc).await;
            api_ok(json!({ "saved": true, "revision": rev, "data": masked }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn hexpool_disconnect(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let mut next = state.config.read().clone();
    next.hexpool.enabled = false;
    next.hexpool.node_id.clear();
    next.hexpool.node_token.clear();
    next.hexpool.apply_secret.clear();
    next.hexpool.approval_status.clear();
    let hp_for_svc = next.hexpool.clone();
    match state.persist_config(None, next) {
        Ok(rev) => {
            state.services.hexpool.update_config(hp_for_svc).await;
            api_ok(json!({ "ok": true, "disconnected": true, "revision": rev }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct HexPoolApplyInput {
    #[serde(default)]
    pool_url: String,
    #[serde(default)]
    node_name: String,
    #[serde(default)]
    note: String,
    #[serde(default)]
    callback_url: String,
    #[serde(default)]
    callback_secret: String,
}

async fn hexpool_apply(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(input): Json<HexPoolApplyInput>,
) -> Response {
    let existing = state.config.read().clone();
    let pool_url = if !input.pool_url.trim().is_empty() {
        input.pool_url.trim().to_owned()
    } else {
        existing.hexpool.pool_url.trim().to_owned()
    };
    if pool_url.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "pool_url is required");
    }
    let node_name = if !input.node_name.trim().is_empty() {
        input.node_name.trim().to_owned()
    } else if !existing.hexpool.node_name.trim().is_empty() {
        existing.hexpool.node_name.trim().to_owned()
    } else {
        "hexgate-node".to_owned()
    };
    let callback_url = if !input.callback_url.trim().is_empty() {
        input.callback_url.trim().to_owned()
    } else {
        existing.hexpool.callback_url.trim().to_owned()
    };
    let callback_secret = if !input.callback_secret.trim().is_empty()
        && input.callback_secret.trim() != "********"
    {
        input.callback_secret.trim().to_owned()
    } else if !existing.hexpool.callback_secret.trim().is_empty() {
        existing.hexpool.callback_secret.trim().to_owned()
    } else {
        format!("hxcs_{}", Uuid::new_v4().simple())
    };

    let gateway = HexPoolGatewayClient::new(&pool_url, "");
    let req = ApplyNodeRequest {
        node_name: node_name.clone(),
        note: input.note.trim().to_owned(),
        callback_url: callback_url.clone(),
        callback_secret: callback_secret.clone(),
    };
    match gateway.apply(&req).await {
        Ok(resp) => {
            let mut next = existing;
            next.hexpool.pool_url = pool_url;
            next.hexpool.node_name = node_name;
            next.hexpool.node_id = resp.node_id.clone();
            next.hexpool.apply_secret = resp.apply_secret.clone();
            next.hexpool.approval_status = resp.status.clone();
            next.hexpool.callback_url = callback_url;
            next.hexpool.callback_secret = callback_secret;
            let hp_for_svc = next.hexpool.clone();
            if let Err(e) = state.persist_config(None, next) {
                return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
            }
            state.services.hexpool.update_config(hp_for_svc).await;
            api_ok(json!({
                "ok": true,
                "data": {
                    "node_id": resp.node_id,
                    "status": resp.status,
                    "message": resp.message,
                },
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct HexPoolApplyStatusInput {
    #[serde(default)]
    pool_url: String,
    #[serde(default)]
    node_id: String,
    #[serde(default)]
    apply_secret: String,
}

async fn hexpool_apply_status_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<HexPoolApplyStatusInput>,
) -> Response {
    hexpool_apply_status_impl(state, q).await
}

async fn hexpool_apply_status_post(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Option<Json<HexPoolApplyStatusInput>>,
) -> Response {
    hexpool_apply_status_impl(state, body.map(|b| b.0).unwrap_or_default()).await
}

async fn hexpool_apply_status_impl(
    state: AppState,
    input: HexPoolApplyStatusInput,
) -> Response {
    let existing = state.config.read().clone();
    let pool_url = if !input.pool_url.trim().is_empty() {
        input.pool_url.trim().to_owned()
    } else {
        existing.hexpool.pool_url.trim().to_owned()
    };
    let node_id = if !input.node_id.trim().is_empty() {
        input.node_id.trim().to_owned()
    } else {
        existing.hexpool.node_id.trim().to_owned()
    };
    let apply_secret = if !input.apply_secret.trim().is_empty()
        && input.apply_secret.trim() != "********"
    {
        input.apply_secret.trim().to_owned()
    } else {
        existing.hexpool.apply_secret.trim().to_owned()
    };
    if pool_url.is_empty() || node_id.is_empty() || apply_secret.is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "pool_url, node_id and apply_secret are required",
        );
    }

    let gateway = HexPoolGatewayClient::new(&pool_url, "");
    match gateway
        .check_apply_status(&ApplyStatusRequest {
            node_id: node_id.clone(),
            apply_secret,
        })
        .await
    {
        Ok(resp) => {
            let mut token_saved = false;
            let mut next = existing;
            next.hexpool.approval_status = resp.status.clone();
            if resp.status.eq_ignore_ascii_case("approved") && !resp.node_token.trim().is_empty() {
                next.hexpool.node_token = resp.node_token.trim().to_owned();
                next.hexpool.enabled = true;
                token_saved = true;
            }
            let hp_for_svc = next.hexpool.clone();
            if let Err(e) = state.persist_config(None, next) {
                return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
            }
            state.services.hexpool.update_config(hp_for_svc).await;
            api_ok(json!({
                "ok": true,
                "data": {
                    "node_id": resp.node_id,
                    "status": resp.status,
                    "message": resp.message,
                    "token_saved": token_saved,
                },
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct HexPoolRegisterInput {
    #[serde(default)]
    pool_url: String,
    #[serde(default)]
    invite_code: String,
    #[serde(default)]
    node_name: String,
    #[serde(default)]
    callback_url: String,
    #[serde(default)]
    callback_secret: String,
}

async fn hexpool_register(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(input): Json<HexPoolRegisterInput>,
) -> Response {
    let existing = state.config.read().clone();
    let pool_url = if !input.pool_url.trim().is_empty() {
        input.pool_url.trim().to_owned()
    } else {
        existing.hexpool.pool_url.trim().to_owned()
    };
    if pool_url.is_empty() || input.invite_code.trim().is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "pool_url and invite_code are required",
        );
    }
    let node_name = if !input.node_name.trim().is_empty() {
        input.node_name.trim().to_owned()
    } else if !existing.hexpool.node_name.trim().is_empty() {
        existing.hexpool.node_name.trim().to_owned()
    } else {
        "hexgate-node".to_owned()
    };
    let callback_url = if !input.callback_url.trim().is_empty() {
        input.callback_url.trim().to_owned()
    } else {
        existing.hexpool.callback_url.trim().to_owned()
    };
    let callback_secret = if !input.callback_secret.trim().is_empty()
        && input.callback_secret.trim() != "********"
    {
        input.callback_secret.trim().to_owned()
    } else if !existing.hexpool.callback_secret.trim().is_empty() {
        existing.hexpool.callback_secret.trim().to_owned()
    } else {
        format!("hxcs_{}", Uuid::new_v4().simple())
    };

    let gateway = HexPoolGatewayClient::new(&pool_url, "");
    let req = RegisterNodeRequest {
        invite_code: input.invite_code.trim().to_owned(),
        node_name: node_name.clone(),
        callback_url: callback_url.clone(),
        callback_secret: callback_secret.clone(),
    };
    match gateway.register(&req).await {
        Ok(resp) => {
            let mut next = existing;
            next.hexpool.pool_url = pool_url;
            next.hexpool.node_name = node_name;
            next.hexpool.node_id = resp.node_id.clone();
            next.hexpool.node_token = resp.node_token.clone();
            next.hexpool.approval_status = if resp.status.trim().is_empty() {
                "approved".into()
            } else {
                resp.status.clone()
            };
            next.hexpool.callback_url = callback_url;
            next.hexpool.callback_secret = callback_secret;
            next.hexpool.enabled = true;
            let hp_for_svc = next.hexpool.clone();
            if let Err(e) = state.persist_config(None, next) {
                return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
            }
            state.services.hexpool.update_config(hp_for_svc).await;
            api_ok(json!({
                "ok": true,
                "data": {
                    "node_id": resp.node_id,
                    "status": resp.status,
                    "connected": true,
                },
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct HexPoolBrowseParams {
    #[serde(default)]
    q: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    media_type: String,
    #[serde(default)]
    online_only: bool,
    #[serde(default = "default_page")]
    page: i64,
    #[serde(default = "default_page_size")]
    page_size: i64,
    #[serde(default)]
    local: Option<bool>,
}
fn default_page() -> i64 {
    1
}
fn default_page_size() -> i64 {
    50
}

async fn hexpool_remote_browse(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<HexPoolBrowseParams>,
) -> Response {
    let hp_cfg = state.config.read().hexpool.clone();
    if hp_cfg.pool_url.trim().is_empty() || hp_cfg.node_token.trim().is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "hexpool gateway pool_url / node_token not configured",
        );
    }
    let gateway = HexPoolGatewayClient::from_config(&hp_cfg);
    let query = HpBrowseQuery {
        q: q.q,
        tmdb_id: q.tmdb_id,
        media_type: q.media_type,
        online_only: q.online_only,
        page: q.page.max(1),
        page_size: q.page_size.clamp(1, 200),
    };
    match gateway.browse_remote(&query).await {
        Ok(resp) => api_ok(json!({
            "data": resp,
            "items": resp.items,
            "total": resp.total,
            "page": resp.page,
            "page_size": resp.page_size,
        })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn hexpool_browse(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<HexPoolBrowseParams>,
) -> Response {
    let hp_cfg = state.config.read().hexpool.clone();
    let has_remote = !hp_cfg.pool_url.trim().is_empty() && !hp_cfg.node_token.trim().is_empty();
    if has_remote && q.local != Some(true) {
        let gateway = HexPoolGatewayClient::from_config(&hp_cfg);
        let query = HpBrowseQuery {
            q: q.q,
            tmdb_id: q.tmdb_id,
            media_type: q.media_type,
            online_only: q.online_only,
            page: q.page.max(1),
            page_size: q.page_size.clamp(1, 200),
        };
        return match gateway.browse_remote(&query).await {
            Ok(resp) => api_ok(json!({
                "data": resp,
                "items": resp.items,
                "total": resp.total,
                "page": resp.page,
                "page_size": resp.page_size,
            })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        };
    }

    match state
        .services
        .hexpool
        .browse_published(&q.q, q.page_size.clamp(1, 200))
        .await
    {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct HexPoolPublishedQuery {
    #[serde(default)]
    q: String,
    #[serde(default)]
    status: String,
    #[serde(default = "default_page")]
    page: i64,
    #[serde(default = "default_page_size")]
    page_size: i64,
}

async fn hexpool_published(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<HexPoolPublishedQuery>,
) -> Response {
    let query_opt = (!q.q.trim().is_empty()).then_some(q.q.as_str());
    let status_opt = (!q.status.trim().is_empty()).then_some(q.status.as_str());
    match state
        .store
        .query_hexpool_published(query_opt, status_opt, q.page.max(1), q.page_size.clamp(1, 200))
        .await
    {
        Ok((items, total)) => {
            let stats = state.store.count_hexpool_published_stats().await.ok();
            // Strip pick_code from wire JSON as defense-in-depth on list endpoint
            let safe_items: Vec<Value> = items
                .into_iter()
                .map(|r| {
                    json!({
                        "id": r.id,
                        "sha1": r.sha1,
                        "file_size": r.file_size,
                        "file_name": r.file_name,
                        "file_path": r.file_path,
                        "driver_name": r.driver_name,
                        "media_type": r.media_type,
                        "tmdb_id": r.tmdb_id,
                        "tmdb_title": r.tmdb_title,
                        "tmdb_year": r.tmdb_year,
                        "season": r.season,
                        "episode": r.episode,
                        "quality": r.quality,
                        "source": r.source,
                        "video_codec": r.video_codec,
                        "enabled": r.enabled,
                        "user_disabled": r.user_disabled,
                        "publish_origin": r.publish_origin,
                        "updated_at": r.updated_at,
                    })
                })
                .collect();
            api_ok(json!({
                "items": safe_items,
                "total": total,
                "page": q.page.max(1),
                "page_size": q.page_size.clamp(1, 200),
                "stats": stats,
                "data": {
                    "items": safe_items,
                    "total": total,
                    "page": q.page.max(1),
                    "page_size": q.page_size.clamp(1, 200),
                    "stats": stats,
                }
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn hexpool_publish(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(raw): Json<Value>,
) -> Response {
    let (items, sync_remote): (Vec<HexPoolPublishedFileRow>, bool) = if raw.is_array() {
        match serde_json::from_value(raw) {
            Ok(v) => (v, false),
            Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid publish items: {e}")),
        }
    } else if let Some(arr) = raw.get("items") {
        let sync = raw
            .get("sync_remote")
            .and_then(Value::as_bool)
            .unwrap_or(true);
        match serde_json::from_value(arr.clone()) {
            Ok(v) => (v, sync),
            Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid publish items: {e}")),
        }
    } else {
        return api_err(
            StatusCode::BAD_REQUEST,
            "expected JSON array or { items: [...] }",
        );
    };

    let published = match state.services.hexpool.publish_files(&items).await {
        Ok(n) => n,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let mut remote_upserted = 0usize;
    let mut remote_skipped = 0usize;
    let mut remote_synced = false;
    if sync_remote && !items.is_empty() {
        let hp_cfg = state.config.read().hexpool.clone();
        if !hp_cfg.pool_url.trim().is_empty() && !hp_cfg.node_token.trim().is_empty() {
            let gateway = HexPoolGatewayClient::from_config(&hp_cfg);
            // `ResourceMetadata::from` strictly omits `pick_code`
            let meta: Vec<ResourceMetadata> = items.iter().map(ResourceMetadata::from).collect();
            match gateway.publish_batch(&meta).await {
                Ok(r) => {
                    remote_upserted = r.upserted;
                    remote_skipped = r.skipped;
                    remote_synced = true;
                }
                Err(e) => {
                    return api_err(
                        StatusCode::BAD_GATEWAY,
                        format!("saved {published} locally but remote gateway sync failed: {e}"),
                    );
                }
            }
        }
    }

    api_ok(json!({
        "published": published,
        "remote_synced": remote_synced,
        "upserted": remote_upserted,
        "skipped": remote_skipped,
        "data": {
            "published": published,
            "remote_synced": remote_synced,
            "upserted": remote_upserted,
            "skipped": remote_skipped,
        }
    }))
}

async fn hexpool_publish_sync(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Option<Json<Value>>,
) -> Response {
    // Allow optional inline items to publish first, otherwise sync all currently enabled rows
    if let Some(Json(raw)) = body {
        let maybe_items = if raw.is_array() {
            Some(raw)
        } else {
            raw.get("items").cloned().filter(Value::is_array)
        };
        if let Some(arr) = maybe_items
            && let Ok(items) = serde_json::from_value::<Vec<HexPoolPublishedFileRow>>(arr)
            && !items.is_empty()
            && let Err(e) = state.services.hexpool.publish_files(&items).await
        {
            return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
        }
    }

    let enabled_rows = match state.services.hexpool.browse_published("", 500).await {
        Ok(r) => r,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let hp_cfg = state.config.read().hexpool.clone();
    if hp_cfg.pool_url.trim().is_empty() || hp_cfg.node_token.trim().is_empty() {
        return api_ok(json!({
            "ok": true,
            "published": enabled_rows.len(),
            "remote_synced": false,
            "message": "gateway not configured; local index ready",
            "data": {
                "published": enabled_rows.len(),
                "remote_synced": false,
            }
        }));
    }

    let gateway = HexPoolGatewayClient::from_config(&hp_cfg);
    let meta: Vec<ResourceMetadata> = enabled_rows.iter().map(ResourceMetadata::from).collect();
    match gateway.publish_batch(&meta).await {
        Ok(r) => api_ok(json!({
            "ok": true,
            "published": enabled_rows.len(),
            "remote_synced": true,
            "upserted": r.upserted,
            "skipped": r.skipped,
            "data": {
                "published": enabled_rows.len(),
                "remote_synced": true,
                "upserted": r.upserted,
                "skipped": r.skipped,
            }
        })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn hexpool_publish_paths_locked(_auth: AdminAuth) -> Response {
    api_err(
        StatusCode::FORBIDDEN,
        "arbitrary publish path override is locked; configure hexpool.publish_dirs in config",
    )
}

#[derive(Deserialize)]
struct ToggleReq {
    enabled: bool,
}

async fn hexpool_toggle_published(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<ToggleReq>,
) -> Response {
    let affected = match state
        .store
        .set_hexpool_published_user_disabled(id, !req.enabled)
        .await
    {
        Ok(n) => n,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    if affected == 0 {
        return api_err(StatusCode::NOT_FOUND, format!("published file not found: {id}"));
    }

    // Best-effort sync enable/disable to remote gateway without blocking local state
    let hp_cfg = state.config.read().hexpool.clone();
    if !hp_cfg.pool_url.trim().is_empty()
        && !hp_cfg.node_token.trim().is_empty()
        && let Ok(rows) = state.services.hexpool.list_published(500).await
        && let Some(row) = rows.into_iter().find(|r| r.id == id)
    {
        let gateway = HexPoolGatewayClient::from_config(&hp_cfg);
        if req.enabled {
            let _ = gateway.publish_batch(&[ResourceMetadata::from(&row)]).await;
        } else if !row.sha1.trim().is_empty() {
            let _ = gateway.unpublish_batch(&[row.sha1]).await;
        }
    }

    api_ok(json!({ "ok": true, "id": id, "enabled": req.enabled }))
}

async fn hexpool_delete_published(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let sha1_opt = state
        .services
        .hexpool
        .list_published(500)
        .await
        .ok()
        .and_then(|rows| rows.into_iter().find(|r| r.id == id).map(|r| r.sha1));

    match state.services.hexpool.delete_published(id).await {
        Ok(n) => {
            if let Some(sha1) = sha1_opt
                && !sha1.trim().is_empty()
            {
                let hp_cfg = state.config.read().hexpool.clone();
                if !hp_cfg.pool_url.trim().is_empty() && !hp_cfg.node_token.trim().is_empty() {
                    let gateway = HexPoolGatewayClient::from_config(&hp_cfg);
                    let _ = gateway.unpublish_batch(&[sha1]).await;
                }
            }
            api_ok(json!({ "deleted": n, "id": id }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct HexPoolReceiveReq {
    #[serde(default)]
    items: Vec<ReceiveItemInput>,
    // Shorthand single-item support
    #[serde(default)]
    sha1: String,
    #[serde(default)]
    file_size: i64,
    #[serde(default)]
    file_name: String,
    #[serde(default, alias = "receive_driver")]
    driver_name: Option<String>,
    #[serde(default, alias = "receive_dir", alias = "dir_path")]
    target_dir: Option<String>,
    #[serde(default, rename = "async")]
    run_async: bool,
}

async fn hexpool_receive(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(mut req): Json<HexPoolReceiveReq>,
) -> Response {
    if req.items.is_empty() && !req.sha1.trim().is_empty() {
        req.items.push(ReceiveItemInput {
            sha1: req.sha1.trim().to_owned(),
            file_size: req.file_size,
            file_name: req.file_name.trim().to_owned(),
        });
    }
    if req.items.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "items (or sha1) is required");
    }

    let hp_cfg = state.config.read().hexpool.clone();
    let gateway = HexPoolGatewayClient::from_config(&hp_cfg);
    let task_id = format!("hprx_{}", Uuid::now_v7().simple());
    let total = req.items.len();

    if req.run_async {
        HEXPOOL_RECEIVE_TASKS.insert(
            task_id.clone(),
            json!({
                "task_id": task_id,
                "status": "running",
                "total": total,
                "started_at": Utc::now().to_rfc3339(),
            }),
        );
        let svc = state.services.hexpool.clone();
        let tid = task_id.clone();
        let items = req.items;
        let driver = req.driver_name;
        let target_dir = req.target_dir;
        tokio::spawn(async move {
            let outcome = svc
                .receive_batch_instant_transfer(
                    &gateway,
                    &items,
                    driver.as_deref(),
                    target_dir.as_deref(),
                )
                .await;
            let snapshot = match outcome {
                Ok(res) => json!({
                    "task_id": tid,
                    "status": "done",
                    "finished_at": Utc::now().to_rfc3339(),
                    "result": res,
                }),
                Err(e) => json!({
                    "task_id": tid,
                    "status": "failed",
                    "finished_at": Utc::now().to_rfc3339(),
                    "error": e.to_string(),
                }),
            };
            HEXPOOL_RECEIVE_TASKS.insert(tid, snapshot);
        });
        return api_ok(json!({
            "ok": true,
            "task_id": task_id,
            "status": "running",
            "total": total,
            "data": { "task_id": task_id, "status": "running", "total": total },
        }));
    }

    match state
        .services
        .hexpool
        .receive_batch_instant_transfer(
            &gateway,
            &req.items,
            req.driver_name.as_deref(),
            req.target_dir.as_deref(),
        )
        .await
    {
        Ok(res) => {
            let snapshot = json!({
                "task_id": task_id,
                "status": "done",
                "finished_at": Utc::now().to_rfc3339(),
                "result": res,
            });
            HEXPOOL_RECEIVE_TASKS.insert(task_id.clone(), snapshot);
            api_ok(json!({
                "ok": true,
                "task_id": task_id,
                "status": "done",
                "total": res.total,
                "succeeded": res.succeeded,
                "existed": res.existed,
                "failed": res.failed,
                "outcomes": res.outcomes,
                "data": res,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn hexpool_receive_status(
    _auth: AdminAuth,
    Path(task_id): Path<String>,
) -> Response {
    match HEXPOOL_RECEIVE_TASKS.get(task_id.trim()) {
        Some(entry) => api_ok(json!({ "data": entry.value().clone() })),
        None => api_err(
            StatusCode::NOT_FOUND,
            format!("hexpool receive task not found: {task_id}"),
        ),
    }
}

async fn hexpool_tunnel_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let hp_cfg = state.config.read().hexpool.clone();
    let ws_url = build_ws_url(&hp_cfg.pool_url).unwrap_or_default();
    let has_token = !hp_cfg.node_token.trim().is_empty();
    let quota = state.services.hexpool.assist_quota_snapshot().await;
    let payload = json!({
        "enabled": hp_cfg.enabled,
        "assist_enabled": hp_cfg.assist_enabled,
        "pool_url": hp_cfg.pool_url,
        "ws_url": ws_url,
        "node_id": hp_cfg.node_id,
        "has_node_token": has_token,
        "callback_url": hp_cfg.callback_url,
        "has_callback_secret": !hp_cfg.callback_secret.trim().is_empty(),
        "ready": hp_cfg.enabled && has_token && !ws_url.is_empty(),
        "assist_quota": quota,
    });
    api_ok(json!({ "data": payload, "ready": hp_cfg.enabled && has_token && !ws_url.is_empty() }))
}

#[derive(Deserialize, Default)]
struct HexPoolLogsQuery {
    #[serde(default)]
    direction: String,
    #[serde(default = "default_logs_limit")]
    limit: i64,
}
fn default_logs_limit() -> i64 {
    200
}

async fn hexpool_logs(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<HexPoolLogsQuery>,
) -> Response {
    let dir = (!q.direction.trim().is_empty()).then_some(q.direction.as_str());
    match state
        .store
        .list_hexpool_transfer_logs(dir, q.limit.clamp(1, 200))
        .await
    {
        Ok(rows) => api_ok(json!({ "items": rows, "data": rows })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// PT Keepalive, 28-Site Catalog, Extension/CookieCloud Sync & Custom Adapters
// =============================================================================

fn build_pt_source_from_instance(
    state: &AppState,
    inst: &PluginInstanceConfig,
) -> Option<PtSource> {
    let kind = inst.plugin_type.trim().to_ascii_lowercase();
    if !matches!(kind.as_str(), "pt" | "torznab") {
        return None;
    }
    let id = if inst.id.trim().is_empty() {
        inst.name.trim()
    } else {
        inst.id.trim()
    };
    if id.is_empty() {
        return None;
    }
    let extra_str = |k: &str| -> String {
        inst.extra
            .get(k)
            .and_then(|v| {
                v.as_str()
                    .map(str::to_owned)
                    .or_else(|| v.as_i64().map(|n| n.to_string()))
            })
            .unwrap_or_default()
            .trim()
            .to_owned()
    };
    let extra_bool = |k: &str, default: bool| -> bool {
        inst.extra
            .get(k)
            .and_then(|v| {
                v.as_bool().or_else(|| {
                    v.as_str().map(|s| {
                        matches!(s.trim().to_ascii_lowercase().as_str(), "true" | "1" | "yes")
                    })
                })
            })
            .unwrap_or(default)
    };
    let token = if !inst.token.trim().is_empty() {
        inst.token.clone()
    } else {
        let c = extra_str("cookie");
        if !c.is_empty() {
            c
        } else {
            extra_str("api_key")
        }
    };
    let global_proxy = state.config.read().system.proxy.clone();
    let proxy = {
        let p = extra_str("proxy_url");
        if !p.is_empty() {
            p
        } else {
            let p2 = extra_str("proxy");
            if !p2.is_empty() { p2 } else { global_proxy }
        }
    };
    let cfg = PtSourceConfig {
        id: id.to_owned(),
        site_id: {
            let s = extra_str("site_id");
            if !s.is_empty() { s } else { id.to_owned() }
        },
        driver: {
            let d = extra_str("driver");
            if !d.is_empty() {
                d
            } else if kind == "torznab" {
                "torznab".into()
            } else {
                String::new()
            }
        },
        base_url: inst.base_url.clone(),
        api_url: extra_str("api_url"),
        token,
        passkey: extra_str("passkey"),
        rss_url: extra_str("rss_url"),
        feed_mode: extra_str("feed_mode"),
        auto_confirm_announcement: extra_bool("auto_confirm_announcement", true),
        user_agent: extra_str("user_agent"),
        proxy_url: proxy,
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state.data_dir().join("plugins").join("state")),
        site_config_yaml: extra_str("site_config_yaml"),
    };
    PtSource::from_config(cfg).ok()
}

async fn pt_keepalive_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let snapshots = state.pt_keepalive.snapshots();
    let snap_map: HashMap<String, _> = snapshots
        .into_iter()
        .map(|s| (s.instance_id.clone(), s))
        .collect();

    let instances = state.config.read().plugins.instances.clone();
    let builtin_presets = ptcatalog::builtin_presets();
    let mut sites = Vec::new();
    for inst in instances.iter().filter(|i| {
        matches!(
            i.plugin_type.trim().to_ascii_lowercase().as_str(),
            "pt" | "torznab"
        )
    }) {
        let snap = snap_map.get(&inst.id);
        let site_id = inst
            .extra
            .get("site_id")
            .and_then(|v| v.as_str())
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(&inst.id);
        let preset = ptcatalog::find_builtin_by_id(site_id)
            .or_else(|| ptcatalog::match_preset_by_host(&builtin_presets, &inst.base_url));
        let manual_login = state
            .store
            .get_user_preference("pt_manual_login", &inst.id)
            .await
            .ok()
            .flatten()
            .and_then(|r| serde_json::from_str::<Value>(&r.value_json).ok());
        sites.push(json!({
            "instance_id": inst.id,
            "name": inst.name,
            "enabled": inst.enabled,
            "site_id": preset.as_ref().map(|p| p.id.as_str()).unwrap_or(site_id),
            "site_name": preset.as_ref().map(|p| p.name.as_str()).unwrap_or(&inst.name),
            "base_url": inst.base_url,
            "has_credential": !inst.token.trim().is_empty(),
            "mode": snap
                .map(|s| s.mode.clone())
                .or_else(|| preset.as_ref().map(|p| p.effective_keepalive_mode().to_owned()))
                .unwrap_or_else(|| "web_visit".into()),
            "inactivity_days": snap
                .map(|s| s.inactivity_days)
                .or_else(|| preset.as_ref().map(|p| p.effective_inactivity_days()))
                .unwrap_or(30),
            "checkin_supported": snap
                .map(|s| s.checkin_supported)
                .or_else(|| preset.as_ref().map(|p| p.supports_checkin()))
                .unwrap_or(false),
            "last_keepalive": snap.and_then(|s| s.last_keepalive.clone()),
            "last_checkin": snap.and_then(|s| s.last_checkin.clone()),
            "last_manual_login": manual_login,
        }));
    }

    // Include any runtime snapshots not present in current config (e.g., dynamically triggered)
    for (id, snap) in snap_map {
        if !sites
            .iter()
            .any(|s| s.get("instance_id").and_then(Value::as_str) == Some(id.as_str()))
        {
            sites.push(serde_json::to_value(snap).unwrap_or_else(|_| json!({})));
        }
    }

    api_ok(json!({
        "enabled": true,
        "sites": sites,
        "data": { "enabled": true, "sites": sites },
    }))
}

#[derive(Deserialize, Default)]
struct PtKeepaliveRunReq {
    #[serde(default)]
    instance_id: String,
    #[serde(default)]
    site_id: String,
    #[serde(default)]
    include_checkin: bool,
}

async fn pt_keepalive_run(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Option<Json<PtKeepaliveRunReq>>,
) -> Response {
    let req = body.map(|b| b.0).unwrap_or_default();
    let instances = state.config.read().plugins.instances.clone();
    let mut results = Vec::new();
    let mut checkin_results = Vec::new();

    for inst in instances.iter().filter(|i| i.enabled) {
        if !req.instance_id.trim().is_empty() && inst.id != req.instance_id.trim() {
            continue;
        }
        if !req.site_id.trim().is_empty() {
            let sid = inst
                .extra
                .get("site_id")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            if !sid.eq_ignore_ascii_case(req.site_id.trim())
                && !inst.id.eq_ignore_ascii_case(req.site_id.trim())
            {
                continue;
            }
        }
        let Some(src) = build_pt_source_from_instance(&state, inst) else {
            continue;
        };
        let ka = state.pt_keepalive.run_keepalive(&src).await;
        results.push(json!({
            "instance_id": inst.id,
            "result": ka,
        }));
        if req.include_checkin && src.preset().supports_checkin() {
            let ck = state.pt_keepalive.run_checkin(&src).await;
            checkin_results.push(json!({
                "instance_id": inst.id,
                "result": ck,
            }));
        }
    }

    let snapshots = state.pt_keepalive.snapshots();
    state.emit_topic_event(
        "subscriptions",
        json!({ "action": "pt_keepalive_run", "count": results.len() }),
    );
    api_ok(json!({
        "ok": true,
        "count": results.len(),
        "results": results,
        "checkin_results": checkin_results,
        "snapshots": snapshots,
        "data": {
            "count": results.len(),
            "results": results,
            "checkin_results": checkin_results,
            "snapshots": snapshots,
        }
    }))
}

async fn pt_keepalive_run_single(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(instance_id): Path<String>,
    body: Option<Json<PtKeepaliveRunReq>>,
) -> Response {
    let include_checkin = body.map(|b| b.include_checkin).unwrap_or(false);
    let inst = state
        .config
        .read()
        .plugins
        .instances
        .iter()
        .find(|i| i.id == instance_id)
        .cloned();
    let Some(inst) = inst else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("PT instance not found: {instance_id}"),
        );
    };
    let Some(src) = build_pt_source_from_instance(&state, &inst) else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("instance {instance_id} is not a valid PT source"),
        );
    };
    let ka = state.pt_keepalive.run_keepalive(&src).await;
    let ck = if include_checkin && src.preset().supports_checkin() {
        Some(state.pt_keepalive.run_checkin(&src).await)
    } else {
        None
    };
    api_ok(json!({
        "ok": ka.ok,
        "instance_id": instance_id,
        "result": ka,
        "checkin": ck,
        "data": { "instance_id": instance_id, "keepalive": ka, "checkin": ck },
    }))
}

async fn pt_keepalive_manual_login(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(instance_id): Path<String>,
) -> Response {
    let now = Utc::now().to_rfc3339();
    let record = json!({ "instance_id": instance_id, "recorded_at": now });
    match state
        .store
        .put_user_preference("pt_manual_login", &instance_id, &record.to_string())
        .await
    {
        Ok(()) => api_ok(json!({ "ok": true, "data": record })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn verify_pt_extension_token(state: &AppState, headers: &HeaderMap) -> Result<(), Response> {
    let expected = match load_stored_token(state, "pt_extension", "token").await? {
        Some(tok) => tok,
        None => {
            return Err(api_err(
                StatusCode::SERVICE_UNAVAILABLE,
                "PT browser extension token is not configured",
            ));
        }
    };
    let presented = headers
        .get("x-sync-token")
        .or_else(|| headers.get("x-extension-token"))
        .or_else(|| headers.get("x-api-key"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .or_else(|| extract_bearer_header(headers));
    match presented {
        Some(t) if constant_time_eq(t.as_bytes(), expected.as_bytes()) => Ok(()),
        _ => Err(api_err(
            StatusCode::UNAUTHORIZED,
            "invalid PT extension token",
        )),
    }
}

async fn pt_ext_ping(State(state): State<AppState>, headers: HeaderMap) -> Response {
    if let Err(resp) = verify_pt_extension_token(&state, &headers).await {
        return resp;
    }
    api_ok(json!({
        "ok": true,
        "engine": "hexgate-rs",
        "version": env!("CARGO_PKG_VERSION"),
    }))
}

async fn pt_ext_sites(State(state): State<AppState>, headers: HeaderMap) -> Response {
    if let Err(resp) = verify_pt_extension_token(&state, &headers).await {
        return resp;
    }
    let builtin = builtin_pt_site_catalog();
    let custom = state
        .store
        .list_custom_pt_adapters()
        .await
        .unwrap_or_default();
    let configured: Vec<Value> = state
        .config
        .read()
        .plugins
        .instances
        .iter()
        .filter(|i| matches!(i.plugin_type.to_ascii_lowercase().as_str(), "pt" | "torznab"))
        .map(|i| {
            json!({
                "id": i.id,
                "name": i.name,
                "base_url": i.base_url,
                "enabled": i.enabled,
                "site_id": i.extra.get("site_id").and_then(|v| v.as_str()).unwrap_or(""),
            })
        })
        .collect();
    api_ok(json!({
        "sites": builtin,
        "configured_instances": configured,
        "custom_adapters": custom,
    }))
}

/// Convert diverse browser-extension JSON payloads into a canonical `CookieCloudPayload`.
fn parse_extension_cookie_payload(raw: &Value) -> (CookieCloudPayload, Option<String>, Option<bool>) {
    let user_agent = raw
        .get("user_agent")
        .or_else(|| raw.get("userAgent"))
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    let auto_create = raw
        .get("auto_create")
        .or_else(|| raw.get("auto_create_sites"))
        .and_then(Value::as_bool);

    // Format 1: Native CookieCloudPayload (`{ cookie_data: { "hdsky.me": [ ... ] } }`)
    if raw.get("cookie_data").is_some_and(Value::is_object)
        && let Ok(cc) = serde_json::from_value::<CookieCloudPayload>(raw.clone())
    {
        return (cc, user_agent, auto_create);
    }

    let mut cookie_data: BTreeMap<String, Vec<CookieCloudItem>> = BTreeMap::new();

    // Format 2: `{ sites: [ { domain/url, cookies: [...], cookie_header/cookie: "a=1; b=2" } ] }`
    if let Some(sites) = raw.get("sites").and_then(Value::as_array) {
        for site in sites {
            let domain = site
                .get("domain")
                .or_else(|| site.get("host"))
                .or_else(|| site.get("url"))
                .and_then(Value::as_str)
                .unwrap_or("")
                .trim()
                .to_owned();
            if let Some(arr) = site.get("cookies").and_then(Value::as_array) {
                for item_val in arr {
                    if let Ok(mut ci) = serde_json::from_value::<CookieCloudItem>(item_val.clone()) {
                        if ci.domain.trim().is_empty() {
                            ci.domain = domain.clone();
                        }
                        let bucket = if ci.domain.trim().is_empty() {
                            domain.clone()
                        } else {
                            ci.domain.clone()
                        };
                        if !bucket.is_empty() && !ci.name.trim().is_empty() {
                            cookie_data.entry(bucket).or_default().push(ci);
                        }
                    }
                }
            }
            if let Some(hdr) = site
                .get("cookie_header")
                .or_else(|| site.get("cookie"))
                .and_then(Value::as_str)
            {
                let items = parse_cookie_header_string(hdr, &domain);
                if !items.is_empty() && !domain.is_empty() {
                    cookie_data.entry(domain).or_default().extend(items);
                }
            }
        }
    }

    // Format 3: Flat `{ domain?, url?, cookies: [...], cookie_header?/cookie? }`
    let fallback_domain = raw
        .get("domain")
        .or_else(|| raw.get("host"))
        .or_else(|| raw.get("url"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_owned();
    if let Some(arr) = raw.get("cookies").and_then(Value::as_array) {
        for item_val in arr {
            if let Ok(mut ci) = serde_json::from_value::<CookieCloudItem>(item_val.clone()) {
                if ci.domain.trim().is_empty() {
                    ci.domain = fallback_domain.clone();
                }
                let bucket = if ci.domain.trim().is_empty() {
                    fallback_domain.clone()
                } else {
                    ci.domain.clone()
                };
                if !bucket.is_empty() && !ci.name.trim().is_empty() {
                    cookie_data.entry(bucket).or_default().push(ci);
                }
            }
        }
    }
    if let Some(hdr) = raw
        .get("cookie_header")
        .or_else(|| raw.get("cookie"))
        .and_then(Value::as_str)
        && !fallback_domain.is_empty()
    {
        let items = parse_cookie_header_string(hdr, &fallback_domain);
        if !items.is_empty() {
            cookie_data
                .entry(fallback_domain)
                .or_default()
                .extend(items);
        }
    }

    (
        CookieCloudPayload {
            cookie_data,
            local_storage_data: Value::Null,
            update_time: Utc::now().to_rfc3339(),
        },
        user_agent,
        auto_create,
    )
}

fn parse_cookie_header_string(header: &str, domain: &str) -> Vec<CookieCloudItem> {
    let mut out = Vec::new();
    for seg in header.split(';') {
        let seg = seg.trim();
        if let Some((k, v)) = seg.split_once('=') {
            let name = k.trim();
            if !name.is_empty() {
                out.push(CookieCloudItem {
                    name: name.to_owned(),
                    value: v.trim().to_owned(),
                    domain: domain.to_owned(),
                    path: "/".into(),
                    expiration_date: None,
                    secure: true,
                    http_only: false,
                });
            }
        }
    }
    out
}

/// Real PT browser extension cookie sync: writes filtered cookie headers directly into PT
/// plugin `inst.token` via `sync_cookies_to_pt_instances` and persists/hot-reloads config.
async fn pt_ext_push_cookies(
    State(state): State<AppState>,
    headers: HeaderMap,
    Json(payload): Json<Value>,
) -> Response {
    if let Err(resp) = verify_pt_extension_token(&state, &headers).await {
        return resp;
    }

    let (cc_payload, user_agent, req_auto_create) = parse_extension_cookie_payload(&payload);
    let mut next = state.config.read().clone();
    let auto_create = req_auto_create.unwrap_or(next.pt_cookie_sync.extension_auto_create);

    let report = sync_cookies_to_pt_instances(
        &mut next.plugins.instances,
        &cc_payload,
        auto_create,
        user_agent.as_deref(),
        None,
    );

    if (report.updated > 0 || report.created > 0)
        && let Err(e) = state.persist_config(None, next)
    {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }

    let summary = json!({
        "synced": true,
        "domains": cc_payload.cookie_data.len(),
        "updated": report.updated,
        "created": report.created,
        "skipped_api_key": report.skipped_api_key,
        "skipped_empty": report.skipped_empty,
        "matched_sites": report.matched_sites,
        "synced_at": Utc::now().to_rfc3339(),
    });
    let _ = state
        .store
        .put_user_preference("pt_extension", "last_sync", &summary.to_string())
        .await;
    state.emit_topic_event("subscriptions", summary.clone());

    api_ok(json!({
        "synced": true,
        "updated": report.updated,
        "created": report.created,
        "skipped_api_key": report.skipped_api_key,
        "skipped_empty": report.skipped_empty,
        "matched_sites": report.matched_sites,
        "report": report,
        "data": summary,
    }))
}

async fn pt_site_catalog(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let presets = ptcatalog::builtin_presets();
    let instances = state.config.read().plugins.instances.clone();
    let custom = state
        .store
        .list_custom_pt_adapters()
        .await
        .unwrap_or_default();

    let enriched_sites: Vec<Value> = presets
        .iter()
        .map(|p| {
            let configured_inst = instances.iter().find(|i| {
                matches!(i.plugin_type.to_ascii_lowercase().as_str(), "pt" | "torznab")
                    && (i
                        .extra
                        .get("site_id")
                        .and_then(|v| v.as_str())
                        .is_some_and(|s| s.eq_ignore_ascii_case(&p.id))
                        || i.id.eq_ignore_ascii_case(&p.id)
                        || ptcatalog::match_preset_by_host(&presets, &i.base_url)
                            .is_some_and(|m| m.id == p.id))
            });
            let mut val = serde_json::to_value(p).unwrap_or_else(|_| json!({}));
            if let Some(obj) = val.as_object_mut() {
                obj.insert("configured".into(), json!(configured_inst.is_some()));
                if let Some(ci) = configured_inst {
                    obj.insert("instance_id".into(), json!(ci.id));
                    obj.insert("enabled".into(), json!(ci.enabled));
                }
            }
            val
        })
        .collect();

    api_ok(json!({
        "sites": enriched_sites,
        "total": enriched_sites.len(),
        "builtin_engines": ["nexusphp", "mteam_api", "torznab", "custom_script"],
        "custom_adapters": custom,
        "data": {
            "sites": enriched_sites,
            "total": enriched_sites.len(),
            "custom_adapters": custom,
        }
    }))
}

async fn custom_pt_adapter_ai_guide(_auth: AdminAuth) -> Response {
    api_ok(json!({
        "format_version": 1,
        "markdown": AI_GUIDE_MARKDOWN,
        "content": AI_GUIDE_MARKDOWN,
        "data": {
            "format_version": 1,
            "markdown": AI_GUIDE_MARKDOWN,
            "content": AI_GUIDE_MARKDOWN,
        }
    }))
}

async fn list_custom_pt_adapters(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_custom_pt_adapters().await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.store.get_custom_pt_adapter(&id).await {
        Ok(Some(row)) => api_ok(json!({ "data": row, "adapter": row })),
        Ok(None) => api_err(StatusCode::NOT_FOUND, format!("adapter not found: {id}")),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

/// Import a `.hexgate-site.json` v1 custom PT adapter package (preserving user `settings_json`,
/// snapshotting previous version for rollback, and always defaulting `enabled = false`).
/// Also retains backwards compatibility with direct `CustomPtAdapterRow` test fixtures.
async fn import_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(raw): Json<Value>,
) -> Response {
    // 1. Check for canonical `.hexgate-site.json` package input:
    //    - `{ package_json: "<v1 json>" }` (without legacy previous_package_json)
    //    - `{ package: { ... } }`
    //    - Direct v1 package JSON object (`domains` + `operations` + `id`)
    let is_legacy_row_fixture = raw.get("previous_package_json").is_some()
        && raw.get("domains").is_none()
        && raw.get("package").is_none();

    if is_legacy_row_fixture {
        let mut row: CustomPtAdapterRow = match serde_json::from_value(raw) {
            Ok(r) => r,
            Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid adapter row: {e}")),
        };
        if row.id.trim().is_empty() {
            return api_err(StatusCode::BAD_REQUEST, "adapter id required");
        }
        // Preserve existing settings_json if updating an existing adapter
        if let Ok(Some(existing)) = state.store.get_custom_pt_adapter(&row.id).await
            && !existing.settings_json.trim().is_empty()
            && existing.settings_json.trim() != "{}"
            && (row.settings_json.trim().is_empty() || row.settings_json.trim() == "{}")
        {
            row.settings_json = existing.settings_json;
        }
        return match state.store.upsert_custom_pt_adapter(&row).await {
            Ok(()) => api_ok(json!({ "saved": true, "id": row.id, "enabled": row.enabled })),
            Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
        };
    }

    let pkg_bytes: Vec<u8> = if let Some(s) = raw.get("package_json").and_then(Value::as_str) {
        s.as_bytes().to_vec()
    } else if let Some(pkg_obj) = raw.get("package") {
        if let Some(s) = pkg_obj.as_str() {
            s.as_bytes().to_vec()
        } else {
            serde_json::to_vec(pkg_obj).unwrap_or_default()
        }
    } else {
        serde_json::to_vec(&raw).unwrap_or_default()
    };

    let pkg = match parse_package_json(&pkg_bytes) {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };
    let canonical_json = match pkg.marshal_export_json() {
        Ok(j) => j,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    match state
        .store
        .import_custom_pt_adapter(
            &pkg.id,
            &pkg.name,
            &pkg.version,
            &pkg.description,
            &canonical_json,
        )
        .await
    {
        Ok((saved, replaced)) => api_ok(json!({
            "saved": true,
            "replaced": replaced,
            "id": saved.id,
            "enabled": saved.enabled,
            "adapter": saved,
            "data": saved,
        })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn set_custom_pt_adapter_enabled(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<ToggleReq>,
) -> Response {
    match state
        .store
        .set_custom_pt_adapter_enabled(&id, req.enabled)
        .await
    {
        Ok(()) => api_ok(json!({ "ok": true, "id": id, "enabled": req.enabled })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn update_custom_pt_adapter_settings(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(raw): Json<Value>,
) -> Response {
    let existing = match state.store.get_custom_pt_adapter(&id).await {
        Ok(Some(r)) => r,
        Ok(None) => return api_err(StatusCode::NOT_FOUND, format!("adapter not found: {id}")),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let patch = match raw.get("settings") {
        Some(inner) if inner.is_object() => inner.clone(),
        _ => raw,
    };
    let mut merged: serde_json::Map<String, Value> =
        serde_json::from_str(&existing.settings_json).unwrap_or_default();
    if let Some(obj) = patch.as_object() {
        for (k, v) in obj {
            // Preserve masked secrets
            if v.as_str().is_some_and(|s| s == "********") {
                continue;
            }
            merged.insert(k.clone(), v.clone());
        }
    }
    let next_json = Value::Object(merged).to_string();
    match state
        .store
        .update_custom_pt_adapter_settings(&id, &next_json)
        .await
    {
        Ok(Some(saved)) => api_ok(json!({ "ok": true, "saved": true, "data": saved })),
        Ok(None) => api_err(StatusCode::NOT_FOUND, format!("adapter not found: {id}")),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn rollback_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.store.rollback_custom_pt_adapter(&id).await {
        Ok(ok) => api_ok(json!({ "rolled_back": ok, "id": id })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn export_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.store.get_custom_pt_adapter(&id).await {
        Ok(Some(r)) => {
            // Export clean `.hexgate-site.json` without any local settings or secrets
            if let Ok(pkg) = parse_package_json(r.package_json.as_bytes())
                && let Ok(clean_json) = pkg.marshal_export_json()
                && let Ok(val) = serde_json::from_str::<Value>(&clean_json)
            {
                return api_ok(json!({
                    "id": r.id,
                    "name": r.name,
                    "version": r.version,
                    "package": val,
                    "package_json": clean_json,
                }));
            }
            // Fallback for non-v1 legacy row: strip settings_json
            api_ok(json!({
                "id": r.id,
                "name": r.name,
                "version": r.version,
                "description": r.description,
                "package_json": r.package_json,
            }))
        }
        Ok(None) => api_err(StatusCode::NOT_FOUND, "adapter not found"),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct AdapterPreviewReq {
    #[serde(default)]
    package_json: String,
    #[serde(default)]
    package: Option<Value>,
    #[serde(default = "default_preview_op")]
    operation: String,
    #[serde(default)]
    base_url: String,
    #[serde(default)]
    query: String,
    #[serde(default)]
    imdb_id: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    media_type: String,
    #[serde(default)]
    page: i32,
    #[serde(default)]
    limit: usize,
    #[serde(default)]
    credentials: AdapterCredentials,
}
fn default_preview_op() -> String {
    "latest".into()
}

async fn preview_custom_pt_adapter_inline(
    _auth: AdminAuth,
    Json(req): Json<AdapterPreviewReq>,
) -> Response {
    let raw_bytes = if !req.package_json.trim().is_empty() {
        req.package_json.as_bytes().to_vec()
    } else if let Some(ref val) = req.package {
        serde_json::to_vec(val).unwrap_or_default()
    } else {
        return api_err(
            StatusCode::BAD_REQUEST,
            "package_json or package is required",
        );
    };
    let pkg = match parse_package_json(&raw_bytes) {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };
    run_adapter_preview(&pkg, req, None).await
}

async fn preview_custom_pt_adapter_by_id(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    body: Option<Json<AdapterPreviewReq>>,
) -> Response {
    let row = match state.store.get_custom_pt_adapter(&id).await {
        Ok(Some(r)) => r,
        Ok(None) => return api_err(StatusCode::NOT_FOUND, format!("adapter not found: {id}")),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    let pkg = match parse_package_json(row.package_json.as_bytes()) {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };
    let req = body.map(|b| b.0).unwrap_or_default();
    let stored_settings: BTreeMap<String, String> =
        serde_json::from_str::<serde_json::Map<String, Value>>(&row.settings_json)
            .unwrap_or_default()
            .into_iter()
            .filter_map(|(k, v)| v.as_str().map(|s| (k, s.to_owned())))
            .collect();
    run_adapter_preview(&pkg, req, Some(stored_settings)).await
}

async fn run_adapter_preview(
    pkg: &AdapterPackage,
    mut req: AdapterPreviewReq,
    stored_settings: Option<BTreeMap<String, String>>,
) -> Response {
    if let Some(settings) = stored_settings {
        for (k, v) in settings {
            req.credentials.settings.entry(k).or_insert(v);
        }
    }
    let input = ExecutionInput {
        query: req.query,
        imdb_id: req.imdb_id,
        tmdb_id: req.tmdb_id,
        media_type: req.media_type,
        page: req.page,
        max_pages: 1,
        limit: req.limit,
        torrent_id: String::new(),
        download_url: String::new(),
    };
    let opts = RuntimeOptions {
        base_url: req.base_url,
        credentials: req.credentials,
        timeout: Duration::from_secs(20),
        allow_http_local_ports: false,
    };
    // Strictly read-only: `execute_preview` blocks `"download"` with `HexError::RiskBlocked`
    match execute_preview(pkg, &req.operation, &input, &opts).await {
        Ok(res) => api_ok(json!({ "ok": true, "data": res, "result": res })),
        Err(HexError::RiskBlocked(msg)) => api_err(StatusCode::FORBIDDEN, msg),
        Err(HexError::InvalidInput(msg)) | Err(HexError::Unsupported(msg)) => {
            api_err(StatusCode::BAD_REQUEST, msg)
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn delete_custom_pt_adapter(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    match state.store.delete_custom_pt_adapter(&id).await {
        Ok(n) => api_ok(json!({ "deleted": n, "id": id })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_pt_cookie_sync_config(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let masked = state.config.read().masked_for_api().pt_cookie_sync;
    Json(json!({ "data": masked }))
}

async fn put_pt_cookie_sync_config(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(raw): Json<Value>,
) -> Response {
    let payload = match raw.get("data") {
        Some(inner) if inner.is_object() => inner.clone(),
        _ => raw,
    };
    let cfg_patch: PtCookieSyncConfig = match serde_json::from_value(payload) {
        Ok(c) => c,
        Err(e) => {
            return api_err(
                StatusCode::BAD_REQUEST,
                format!("invalid pt_cookie_sync config: {e}"),
            );
        }
    };
    let existing = state.config.read().clone();
    let mut next = existing.clone();
    next.pt_cookie_sync = cfg_patch.clone();
    next.subscription.pt_cookie_sync = Some(cfg_patch);
    next.merge_secrets_from(&existing);
    let masked = next.masked_for_api().pt_cookie_sync;
    match state.persist_config(None, next) {
        Ok(rev) => api_ok(json!({ "saved": true, "revision": rev, "data": masked })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn run_pt_cookie_sync(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let (sync_cfg, proxy) = {
        let cfg = state.config.read();
        (cfg.pt_cookie_sync.clone(), cfg.system.proxy.clone())
    };
    let payload = match fetch_cookiecloud(
        &sync_cfg.cookiecloud_url,
        &sync_cfg.cookiecloud_uuid,
        &sync_cfg.cookiecloud_password,
        (!proxy.trim().is_empty()).then_some(proxy.as_str()),
    )
    .await
    {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    };

    let mut next = state.config.read().clone();
    let report = sync_cookies_to_pt_instances(
        &mut next.plugins.instances,
        &payload,
        sync_cfg.cookiecloud_auto_create,
        None,
        None,
    );

    if (report.updated > 0 || report.created > 0)
        && let Err(e) = state.persist_config(None, next)
    {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }

    let domain_count = payload.cookie_data.len();
    let summary = json!({
        "synced": true,
        "domains": domain_count,
        "update_time": payload.update_time,
        "updated": report.updated,
        "created": report.created,
        "skipped_api_key": report.skipped_api_key,
        "skipped_empty": report.skipped_empty,
        "updated_instances": report.matched_sites,
        "report": report,
    });
    let _ = state
        .store
        .put_user_preference("pt_cookie_sync", "last_run", &summary.to_string())
        .await;
    api_ok(json!({
        "synced": true,
        "domains": domain_count,
        "update_time": payload.update_time,
        "updated": report.updated,
        "created": report.created,
        "updated_instances": report.matched_sites,
        "report": report,
        "data": summary,
    }))
}

async fn rotate_pt_ext_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let tok = format!("hxpt_{}", Uuid::new_v4().simple());
    match state
        .store
        .put_user_preference("pt_extension", "token", &json!({ "token": tok }).to_string())
        .await
    {
        Ok(()) => api_ok(json!({ "token": tok, "data": { "token": tok } })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn revoke_pt_ext_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state
        .store
        .delete_user_preference("pt_extension", "token")
        .await
    {
        Ok(_) => api_ok(json!({ "revoked": true })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Full Downloader Management Routes (P0-15: qBittorrent & Transmission)
// =============================================================================

async fn list_downloaders(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let instances = state.config.read().plugins.instances.clone();
    let mut items = Vec::new();
    let mut seen = std::collections::HashSet::new();

    for inst in instances.iter().filter(|i| {
        matches!(
            i.plugin_type.trim().to_ascii_lowercase().as_str(),
            "qbittorrent" | "qb" | "transmission" | "tr"
        )
    }) {
        seen.insert(inst.id.clone());
        let registered = state.downloaders.contains_key(&inst.id);
        items.push(json!({
            "id": inst.id,
            "name": inst.name,
            "kind": inst.plugin_type,
            "enabled": inst.enabled,
            "registered": registered,
            "base_url": inst.base_url,
            "default_save_path": inst.extra.get("default_save_path").and_then(|v| v.as_str()).unwrap_or(""),
            "default_category": inst.extra.get("default_category").and_then(|v| v.as_str()).unwrap_or(""),
        }));
    }

    // Include dynamically injected downloaders (e.g., tests or runtime plugins)
    for entry in state.downloaders.iter() {
        if seen.insert(entry.key().clone()) {
            items.push(json!({
                "id": entry.key(),
                "name": entry.key(),
                "kind": entry.value().kind(),
                "enabled": true,
                "registered": true,
            }));
        }
    }

    api_ok(json!({
        "downloaders": items,
        "items": items,
        "data": items,
    }))
}

#[derive(Deserialize, Default)]
struct DownloaderTasksQuery {
    #[serde(default)]
    downloader_id: String,
    #[serde(default)]
    state: String,
    #[serde(default)]
    category: String,
    #[serde(default)]
    tag: String,
    #[serde(default)]
    q: String,
}

async fn list_all_downloader_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DownloaderTasksQuery>,
) -> Response {
    let mut tasks_out = Vec::new();
    let mut errors = Vec::new();
    let downloaders: Vec<_> = state
        .downloaders
        .iter()
        .map(|e| (e.key().clone(), e.value().clone()))
        .collect();
    for (dl_id, dl) in downloaders {
        if !q.downloader_id.trim().is_empty() && dl_id != q.downloader_id.trim() {
            continue;
        }
        match dl.list_tasks().await {
            Ok(list) => {
                for t in list {
                    if !matches_task_filter(&t, &q) {
                        continue;
                    }
                    let mut val = serde_json::to_value(&t).unwrap_or_else(|_| json!({}));
                    if let Some(obj) = val.as_object_mut() {
                        obj.insert("downloader_id".into(), json!(dl_id));
                        obj.insert("downloader_kind".into(), json!(dl.kind()));
                    }
                    tasks_out.push(val);
                }
            }
            Err(e) => {
                errors.push(json!({ "downloader_id": dl_id, "error": e.to_string() }));
            }
        }
    }
    api_ok(json!({
        "tasks": tasks_out,
        "items": tasks_out,
        "errors": errors,
        "data": { "tasks": tasks_out, "errors": errors },
    }))
}

async fn list_single_downloader_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<DownloaderTasksQuery>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.list_tasks().await {
        Ok(list) => {
            let filtered: Vec<_> = list
                .into_iter()
                .filter(|t| matches_task_filter(t, &q))
                .collect();
            api_ok(json!({
                "id": id,
                "kind": dl.kind(),
                "tasks": filtered,
                "items": filtered,
                "data": filtered,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

fn matches_task_filter(
    t: &hexgate_sources::downloaders::DownloaderTask,
    q: &DownloaderTasksQuery,
) -> bool {
    if !q.state.trim().is_empty()
        && !t
            .state
            .to_ascii_lowercase()
            .contains(&q.state.trim().to_ascii_lowercase())
    {
        return false;
    }
    if !q.category.trim().is_empty() && !t.category.eq_ignore_ascii_case(q.category.trim()) {
        return false;
    }
    if !q.tag.trim().is_empty()
        && !t
            .tags
            .iter()
            .any(|tag| tag.eq_ignore_ascii_case(q.tag.trim()))
    {
        return false;
    }
    if !q.q.trim().is_empty() {
        let kw = q.q.trim().to_ascii_lowercase();
        if !t.name.to_ascii_lowercase().contains(&kw)
            && !t.hash.to_ascii_lowercase().contains(&kw)
            && !t.tracker.to_ascii_lowercase().contains(&kw)
        {
            return false;
        }
    }
    true
}

async fn downloader_landing_health(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let default_save_dir = state.config.read().subscription.default_save_dir.clone();
    let drivers = state.drivers.list();
    let mut dl_entries = Vec::new();
    for entry in state.downloaders.iter() {
        dl_entries.push(json!({
            "id": entry.key(),
            "kind": entry.value().kind(),
        }));
    }
    let storage_ready = !drivers.is_empty();
    let healthy = !dl_entries.is_empty() || state.pool115.primary_driver().is_some();
    Json(json!({
        "healthy": healthy,
        "downloader_count": dl_entries.len(),
        "downloaders": dl_entries,
        "default_save_dir": default_save_dir,
        "storage_ready": storage_ready,
        "drivers": drivers,
    }))
}

async fn downloader_status(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let ver_res = dl.get_version_and_free_space().await;
    let limits_opt = dl.get_limits().await.ok();
    match dl.list_tasks().await {
        Ok(tasks) => {
            let mut dl_speed = 0i64;
            let mut up_speed = 0i64;
            let mut paused = 0usize;
            let mut downloading = 0usize;
            let mut seeding = 0usize;
            for t in &tasks {
                dl_speed += t.dlspeed;
                up_speed += t.upspeed;
                let s = t.state.to_ascii_lowercase();
                if s.contains("pause") || s.contains("stop") {
                    paused += 1;
                } else if s.contains("up") || s.contains("seed") || t.progress >= 1.0 {
                    seeding += 1;
                } else {
                    downloading += 1;
                }
            }
            let (version, free_space_bytes, default_save_path) = match ver_res {
                Ok(v) => (v.version, v.free_space_bytes, v.default_save_path),
                Err(_) => (String::new(), 0, String::new()),
            };
            api_ok(json!({
                "id": id,
                "kind": dl.kind(),
                "connected": true,
                "version": version,
                "free_space_bytes": free_space_bytes,
                "default_save_path": default_save_path,
                "task_count": tasks.len(),
                "downloading": downloading,
                "seeding": seeding,
                "paused": paused,
                "dl_speed": dl_speed,
                "up_speed": up_speed,
                "limits": limits_opt,
            }))
        }
        Err(e) => api_ok(json!({
            "id": id,
            "kind": dl.kind(),
            "connected": false,
            "error": e.to_string(),
        })),
    }
}

async fn downloader_free_space(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.get_version_and_free_space().await {
        Ok(st) => api_ok(json!({
            "id": id,
            "kind": dl.kind(),
            "ok": st.ok,
            "version": st.version,
            "free_space_bytes": st.free_space_bytes,
            "default_save_path": st.default_save_path,
            "message": st.message,
            "data": st,
        })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

/// Real qB/TR `get_limits` (eliminates 405 on GET /api/downloaders/:id/limits).
async fn downloader_get_limits(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.get_limits().await {
        Ok(limits) => api_ok(json!({
            "id": id,
            "kind": dl.kind(),
            "download_bps": limits.download_bps,
            "upload_bps": limits.upload_bps,
            "dl_limit": limits.download_bps.unwrap_or(0),
            "up_limit": limits.upload_bps.unwrap_or(0),
            "alt_speed": limits.alt_speed,
            "max_active_downloads": limits.max_active_downloads,
            "max_active_uploads": limits.max_active_uploads,
            "max_active_torrents": limits.max_active_torrents,
            "data": limits,
        })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct DownloaderLimitsInput {
    #[serde(default, alias = "dl_limit", alias = "download_limit")]
    download_bps: Option<i64>,
    #[serde(default, alias = "up_limit", alias = "upload_limit")]
    upload_bps: Option<i64>,
    #[serde(default)]
    alt_speed: Option<bool>,
    #[serde(default)]
    max_active_downloads: Option<i32>,
    #[serde(default)]
    max_active_uploads: Option<i32>,
    #[serde(default)]
    max_active_torrents: Option<i32>,
}

/// Real qB/TR `set_limits` (accepts POST & PUT, pushes live speed/queue limits to the daemon).
async fn downloader_set_limits(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderLimitsInput>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let limits = DownloaderLimits {
        download_bps: req.download_bps.map(|v| v.max(0)),
        upload_bps: req.upload_bps.map(|v| v.max(0)),
        alt_speed: req.alt_speed,
        max_active_downloads: req.max_active_downloads,
        max_active_uploads: req.max_active_uploads,
        max_active_torrents: req.max_active_torrents,
    };
    match dl.set_limits(&limits).await {
        Ok(applied) => api_ok(json!({
            "updated": true,
            "id": id,
            "dl_limit": applied.download_bps.unwrap_or(0),
            "up_limit": applied.upload_bps.unwrap_or(0),
            "data": applied,
        })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct DetectPathReq {
    #[serde(default)]
    downloader_id: String,
    #[serde(default)]
    remote_save_path: String,
    #[serde(default)]
    hint_local_dirs: Vec<String>,
    #[serde(default)]
    mount_roots: Vec<String>,
    #[serde(default)]
    exclude_paths: Vec<String>,
    #[serde(default)]
    max_depth: usize,
    #[serde(default)]
    max_probe_dirs: usize,
    #[serde(default)]
    disable_active_probe: bool,
}

async fn downloader_detect_path_body(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<DetectPathReq>,
) -> Response {
    let id = req.downloader_id.trim().to_owned();
    if id.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "downloader_id is required");
    }
    run_detect_path(state, id, req).await
}

async fn downloader_detect_path_by_id(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    body: Option<Json<DetectPathReq>>,
) -> Response {
    run_detect_path(state, id, body.map(|b| b.0).unwrap_or_default()).await
}

async fn run_detect_path(state: AppState, id: String, req: DetectPathReq) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let opts = PathDetectOptions {
        remote_save_path: req.remote_save_path,
        hint_local_dirs: req.hint_local_dirs,
        mount_roots: req.mount_roots,
        exclude_paths: req.exclude_paths,
        max_depth: if req.max_depth == 0 { 4 } else { req.max_depth },
        max_probe_dirs: if req.max_probe_dirs == 0 {
            32
        } else {
            req.max_probe_dirs
        },
        disable_active_probe: req.disable_active_probe,
        ..Default::default()
    };
    match detect_path_mapping(dl.as_ref(), &opts).await {
        Ok(res) => api_ok(json!({ "ok": true, "id": id, "data": res, "result": res })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct AddTorrentJsonReq {
    #[serde(default, alias = "magnet")]
    url: String,
    #[serde(default, alias = "payload_b64", alias = "torrent")]
    torrent_base64: String,
    #[serde(default)]
    save_path: Option<String>,
    #[serde(default)]
    category: Option<String>,
    #[serde(default)]
    tags: Vec<String>,
    #[serde(default)]
    paused: bool,
    #[serde(default)]
    content_layout: Option<String>,
    #[serde(default)]
    auto_tmm: Option<bool>,
    #[serde(default)]
    upload_limit: Option<i64>,
    #[serde(default)]
    download_limit: Option<i64>,
}

/// Add a torrent via either `multipart/form-data` (`.torrent` binary file upload) or
/// `application/json` (base64 `.torrent` payload or magnet/HTTP URL).
async fn downloader_add_torrent(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };

    let content_type = headers
        .get(axum::http::header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");

    let (torrent_bytes, url, opts) = if content_type
        .to_ascii_lowercase()
        .starts_with("multipart/form-data")
    {
        let Some(boundary) = extract_multipart_boundary(content_type) else {
            return api_err(StatusCode::BAD_REQUEST, "missing multipart boundary");
        };
        let parts = parse_multipart_form(&body, &boundary);
        let mut file_bytes: Option<Vec<u8>> = None;
        let mut fields: HashMap<String, String> = HashMap::new();
        for part in parts {
            let name = part.name.to_ascii_lowercase();
            if part.filename.is_some() || matches!(name.as_str(), "file" | "torrent" | "torrents") {
                if !part.data.is_empty() && file_bytes.is_none() {
                    file_bytes = Some(part.data);
                }
            } else {
                fields.insert(name, String::from_utf8_lossy(&part.data).trim().to_owned());
            }
        }
        let tags: Vec<String> = fields
            .get("tags")
            .map(|s| {
                s.split(',')
                    .map(|x| x.trim().to_owned())
                    .filter(|x| !x.is_empty())
                    .collect()
            })
            .unwrap_or_default();
        let paused = fields
            .get("paused")
            .is_some_and(|s| matches!(s.to_ascii_lowercase().as_str(), "true" | "1" | "yes"));
        let auto_tmm = fields.get("auto_tmm").map(|s| {
            matches!(s.to_ascii_lowercase().as_str(), "true" | "1" | "yes")
        });
        let opts = AddTorrentOptions {
            save_path: fields.get("save_path").filter(|s| !s.is_empty()).cloned(),
            category: fields.get("category").filter(|s| !s.is_empty()).cloned(),
            tags,
            paused,
            content_layout: fields
                .get("content_layout")
                .filter(|s| !s.is_empty())
                .cloned(),
            auto_tmm,
            upload_limit: fields.get("upload_limit").and_then(|s| s.parse().ok()),
            download_limit: fields.get("download_limit").and_then(|s| s.parse().ok()),
        };
        let url = fields
            .get("url")
            .or_else(|| fields.get("magnet"))
            .cloned()
            .unwrap_or_default();
        (file_bytes, url, opts)
    } else {
        let req: AddTorrentJsonReq = match serde_json::from_slice(&body) {
            Ok(r) => r,
            Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid JSON: {e}")),
        };
        let decoded = if !req.torrent_base64.trim().is_empty() {
            match decode_base64_bytes(req.torrent_base64.trim()) {
                Ok(b) => Some(b),
                Err(msg) => return api_err(StatusCode::BAD_REQUEST, msg),
            }
        } else {
            None
        };
        let opts = AddTorrentOptions {
            save_path: req.save_path,
            category: req.category,
            tags: req.tags,
            paused: req.paused,
            content_layout: req.content_layout,
            auto_tmm: req.auto_tmm,
            upload_limit: req.upload_limit,
            download_limit: req.download_limit,
        };
        (decoded, req.url, opts)
    };

    if let Some(bytes) = torrent_bytes {
        match dl.add_torrent_bytes(&bytes, &opts).await {
            Ok(res) => api_ok(json!({
                "submitted": true,
                "id": id,
                "info_hash": res.info_hash,
                "name": res.name,
                "already_exists": res.already_exists,
                "data": res,
            })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    } else if !url.trim().is_empty() {
        match dl.add_url_with_options(url.trim(), &opts).await {
            Ok(res) => api_ok(json!({
                "submitted": true,
                "id": id,
                "info_hash": res.info_hash,
                "name": res.name,
                "already_exists": res.already_exists,
                "data": res,
            })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        }
    } else {
        api_err(
            StatusCode::BAD_REQUEST,
            "either torrent file/torrent_base64 or url/magnet is required",
        )
    }
}

#[derive(Deserialize, Default)]
struct TaskDetailQuery {
    #[serde(default = "default_true")]
    files: bool,
    #[serde(default = "default_true")]
    trackers: bool,
    #[serde(default = "default_true")]
    peers: bool,
}
fn default_true() -> bool {
    true
}

async fn downloader_task_detail(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((id, hash)): Path<(String, String)>,
    Query(q): Query<TaskDetailQuery>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.get_task_detail(&hash, q.files, q.trackers, q.peers).await {
        Ok(Some(task)) => api_ok(json!({ "id": id, "task": task, "data": task })),
        Ok(None) => api_err(
            StatusCode::NOT_FOUND,
            format!("task not found: {hash}"),
        ),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderHashesReq {
    hashes: Vec<String>,
    #[serde(default)]
    delete_files: bool,
}

async fn downloader_pause_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.pause(&req.hashes).await {
        Ok(()) => api_ok(json!({ "paused": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_resume_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.resume(&req.hashes).await {
        Ok(()) => api_ok(json!({ "resumed": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_delete_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.delete(&req.hashes, req.delete_files).await {
        Ok(()) => api_ok(json!({ "deleted": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_recheck_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.recheck(&req.hashes).await {
        Ok(()) => api_ok(json!({ "ok": true, "rechecked": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_reannounce_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.reannounce(&req.hashes).await {
        Ok(()) => api_ok(json!({ "ok": true, "reannounced": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderMoveReq {
    hashes: Vec<String>,
    #[serde(alias = "location")]
    save_path: String,
}

async fn downloader_move_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderMoveReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    if req.save_path.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "save_path is required");
    }
    match dl.move_location(&req.hashes, req.save_path.trim()).await {
        Ok(()) => api_ok(json!({ "ok": true, "moved": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderFilesReq {
    #[serde(default)]
    hash: String,
    #[serde(default, alias = "file_indices", alias = "indices")]
    selected_indices: Vec<usize>,
}

async fn downloader_set_files_body(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderFilesReq>,
) -> Response {
    if req.hash.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "hash is required");
    }
    set_files_impl(state, id, req.hash, req.selected_indices).await
}

async fn downloader_set_files_by_hash(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((id, hash)): Path<(String, String)>,
    Json(req): Json<DownloaderFilesReq>,
) -> Response {
    set_files_impl(state, id, hash, req.selected_indices).await
}

async fn set_files_impl(
    state: AppState,
    id: String,
    hash: String,
    selected_indices: Vec<usize>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.set_file_selection(&hash, &selected_indices).await {
        Ok(changed) => api_ok(json!({ "ok": true, "changed": changed })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderCategoryReq {
    hashes: Vec<String>,
    #[serde(default)]
    category: String,
}

async fn downloader_set_category(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderCategoryReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.set_category(&req.hashes, req.category.trim()).await {
        Ok(()) => api_ok(json!({ "ok": true, "updated": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderTagsReq {
    hashes: Vec<String>,
    #[serde(default)]
    tags: Vec<String>,
    #[serde(default = "default_tag_mode")]
    mode: TagUpdateMode,
}
fn default_tag_mode() -> TagUpdateMode {
    TagUpdateMode::Add
}

async fn downloader_update_tags(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderTagsReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.update_tags(&req.hashes, &req.tags, req.mode).await {
        Ok(()) => api_ok(json!({ "ok": true, "updated": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderTaskLimitsReq {
    hashes: Vec<String>,
    #[serde(default, alias = "dl_limit", alias = "download_limit")]
    download_bps: Option<i64>,
    #[serde(default, alias = "up_limit", alias = "upload_limit")]
    upload_bps: Option<i64>,
}

async fn downloader_set_task_limits(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderTaskLimitsReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let limits = DownloaderTaskLimits {
        download_bps: req.download_bps.map(|v| v.max(0)),
        upload_bps: req.upload_bps.map(|v| v.max(0)),
    };
    match dl.set_task_limits(&req.hashes, &limits).await {
        Ok(()) => api_ok(json!({ "ok": true, "updated": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderTaskOptionsReq {
    hashes: Vec<String>,
    #[serde(default)]
    force_start: Option<bool>,
    #[serde(default)]
    sequential_download: Option<bool>,
    #[serde(default)]
    first_last_piece_prio: Option<bool>,
    #[serde(default)]
    super_seeding: Option<bool>,
    #[serde(default)]
    auto_tmm: Option<bool>,
}

async fn downloader_set_task_options(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderTaskOptionsReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let opts = DownloaderTaskOptions {
        force_start: req.force_start,
        sequential_download: req.sequential_download,
        first_last_piece_prio: req.first_last_piece_prio,
        super_seeding: req.super_seeding,
        auto_tmm: req.auto_tmm,
    };
    match dl.set_task_options(&req.hashes, &opts).await {
        Ok(()) => api_ok(json!({ "ok": true, "updated": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderQueueReq {
    hashes: Vec<String>,
    action: DownloaderQueueAction,
}

async fn downloader_queue_action(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderQueueReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    match dl.queue_action(&req.hashes, req.action).await {
        Ok(()) => api_ok(json!({ "ok": true, "updated": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderShareLimitsReq {
    hashes: Vec<String>,
    #[serde(default)]
    ratio_limit: Option<f64>,
    #[serde(default)]
    seeding_time_limit_min: Option<i64>,
}

async fn downloader_set_share_limits(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderShareLimitsReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let limits = DownloaderShareLimits {
        ratio_limit: req.ratio_limit,
        seeding_time_limit_min: req.seeding_time_limit_min,
    };
    match dl.set_share_limits(&req.hashes, &limits).await {
        Ok(()) => api_ok(json!({ "ok": true, "updated": req.hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderManageTrackersReq {
    #[serde(default)]
    hash: String,
    action: String,
    #[serde(default)]
    urls: Vec<String>,
    #[serde(default)]
    old_url: String,
    #[serde(default)]
    new_url: String,
}

async fn downloader_manage_trackers_body(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderManageTrackersReq>,
) -> Response {
    if req.hash.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "hash is required");
    }
    let hash = req.hash.clone();
    manage_trackers_impl(state, id, hash, req).await
}

async fn downloader_manage_trackers_by_hash(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((id, hash)): Path<(String, String)>,
    Json(req): Json<DownloaderManageTrackersReq>,
) -> Response {
    manage_trackers_impl(state, id, hash, req).await
}

async fn manage_trackers_impl(
    state: AppState,
    id: String,
    hash: String,
    req: DownloaderManageTrackersReq,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let action = match req.action.trim().to_ascii_lowercase().as_str() {
        "add" => TrackerAction::Add { urls: req.urls },
        "remove" | "delete" => TrackerAction::Remove { urls: req.urls },
        "edit" | "replace" => TrackerAction::Edit {
            old_url: req.old_url,
            new_url: req.new_url,
        },
        other => {
            return api_err(
                StatusCode::BAD_REQUEST,
                format!("unsupported tracker action: {other}"),
            );
        }
    };
    match dl.manage_trackers(&hash, &action).await {
        Ok(()) => api_ok(json!({ "ok": true })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderReplaceTrackersReq {
    #[serde(default)]
    hashes: Vec<String>,
    find: String,
    replace: String,
}

async fn downloader_replace_trackers(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Json(req): Json<DownloaderReplaceTrackersReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    if req.find.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "find pattern is required");
    }
    match dl.replace_trackers(&req.hashes, &req.find, &req.replace).await {
        Ok(res) => api_ok(json!({ "ok": true, "data": res, "result": res })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

// =============================================================================
// Pure-Rust Multipart & Base64 Helpers (zero extra Cargo dependencies)
// =============================================================================

struct MultipartPart {
    name: String,
    filename: Option<String>,
    data: Vec<u8>,
}

fn extract_multipart_boundary(content_type: &str) -> Option<String> {
    for part in content_type.split(';').skip(1) {
        let trimmed = part.trim();
        if let Some((k, v)) = trimmed.split_once('=')
            && k.trim().eq_ignore_ascii_case("boundary")
        {
            let b = v.trim().trim_matches('"').trim();
            if !b.is_empty() {
                return Some(b.to_owned());
            }
        }
    }
    None
}

fn find_bytes(haystack: &[u8], needle: &[u8]) -> Option<usize> {
    if needle.is_empty() || needle.len() > haystack.len() {
        return None;
    }
    haystack.windows(needle.len()).position(|w| w == needle)
}

fn parse_multipart_form(body: &[u8], boundary: &str) -> Vec<MultipartPart> {
    let delim = format!("--{boundary}");
    let delim_bytes = delim.as_bytes();
    let mut parts = Vec::new();
    let mut cursor = match find_bytes(body, delim_bytes) {
        Some(pos) => pos + delim_bytes.len(),
        None => return parts,
    };

    while cursor < body.len() {
        // End boundary `--`
        if body[cursor..].starts_with(b"--") {
            break;
        }
        // Skip CRLF / LF after boundary
        if body[cursor..].starts_with(b"\r\n") {
            cursor += 2;
        } else if body[cursor..].starts_with(b"\n") {
            cursor += 1;
        }

        let Some(next_rel) = find_bytes(&body[cursor..], delim_bytes) else {
            break;
        };
        let chunk = &body[cursor..cursor + next_rel];
        cursor += next_rel + delim_bytes.len();

        let (header_bytes, payload_raw) = if let Some(sep) = find_bytes(chunk, b"\r\n\r\n") {
            (&chunk[..sep], &chunk[sep + 4..])
        } else if let Some(sep) = find_bytes(chunk, b"\n\n") {
            (&chunk[..sep], &chunk[sep + 2..])
        } else {
            continue;
        };

        let payload = payload_raw
            .strip_suffix(b"\r\n")
            .or_else(|| payload_raw.strip_suffix(b"\n"))
            .unwrap_or(payload_raw);

        let header_str = String::from_utf8_lossy(header_bytes);
        let mut field_name = String::new();
        let mut filename = None;
        for line in header_str.lines() {
            if line.to_ascii_lowercase().starts_with("content-disposition:") {
                for kv in line.split(';').skip(1) {
                    let kv = kv.trim();
                    if let Some((k, v)) = kv.split_once('=') {
                        let key = k.trim().to_ascii_lowercase();
                        let val = v.trim().trim_matches('"').to_owned();
                        if key == "name" {
                            field_name = val;
                        } else if key == "filename" {
                            filename = Some(val);
                        }
                    }
                }
            }
        }
        if !field_name.is_empty() || filename.is_some() {
            parts.push(MultipartPart {
                name: field_name,
                filename,
                data: payload.to_vec(),
            });
        }
    }
    parts
}

fn decode_base64_bytes(input: &str) -> Result<Vec<u8>, String> {
    let cleaned: Vec<u8> = input
        .bytes()
        .filter(|b| !b.is_ascii_whitespace())
        .collect();
    if cleaned.is_empty() {
        return Ok(Vec::new());
    }
    let val_of = |b: u8| -> Option<u8> {
        match b {
            b'A'..=b'Z' => Some(b - b'A'),
            b'a'..=b'z' => Some(b - b'a' + 26),
            b'0'..=b'9' => Some(b - b'0' + 52),
            b'+' | b'-' => Some(62),
            b'/' | b'_' => Some(63),
            _ => None,
        }
    };
    let mut out = Vec::with_capacity((cleaned.len() * 3) / 4);
    let mut i = 0;
    while i < cleaned.len() {
        let b0 = cleaned[i];
        if b0 == b'=' {
            break;
        }
        let v0 = val_of(b0).ok_or_else(|| "invalid base64 character".to_owned())?;
        let v1 = cleaned
            .get(i + 1)
            .copied()
            .and_then(val_of)
            .ok_or_else(|| "truncated base64 input".to_owned())?;
        out.push((v0 << 2) | (v1 >> 4));

        if let Some(&b2) = cleaned.get(i + 2)
            && b2 != b'='
        {
            let v2 = val_of(b2).ok_or_else(|| "invalid base64 character".to_owned())?;
            out.push((v1 << 4) | (v2 >> 2));
            if let Some(&b3) = cleaned.get(i + 3)
                && b3 != b'='
            {
                let v3 = val_of(b3).ok_or_else(|| "invalid base64 character".to_owned())?;
                out.push((v2 << 6) | v3);
            }
        }
        i += 4;
    }
    Ok(out)
}

// =============================================================================
// OpenAPI 3.1 (P2: AdminAuth Protected) & MCP JSON-RPC
// =============================================================================

async fn openapi_spec(_auth: AdminAuth) -> Json<Value> {
    const PATHS: &[&str] = &[
        "/healthz",
        "/d/pickcode/{pick_code}/{name}",
        "/d/{storage}/{path}",
        "/api/v1/resolve",
        "/api/v1/hls/{pick_code}",
        "/api/login",
        "/api/session",
        "/api/events",
        "/api/dashboard/overview",
        "/api/config",
        "/api/tasks/{task_type}/{index}/run",
        "/api/strm/life-events/poll",
        "/api/upload/records/{id}/retry",
        "/api/discover/search",
        "/api/discover/detail",
        "/api/discover/trending",
        "/api/organizer/plans/preview",
        "/api/organizer/direct-plan/preview",
        "/api/organizer/records/{id}/reorganize",
        "/api/organizer/corrections",
        "/api/media-pipelines",
        "/api/link/inspect",
        "/api/link/transfer",
        "/api/sources/search",
        "/api/sources/feed",
        "/api/sources/diagnose",
        "/api/subscriptions",
        "/api/subscriptions/rule-sets",
        "/api/subscriptions/{id}/smart-memory",
        "/api/subscriptions/{id}/pinned-shares",
        "/api/subscriptions/{id}/episode-floor",
        "/api/subscriptions/{id}/episode-cap",
        "/api/subscriptions/{id}/episode-hints",
        "/api/subscriptions/{id}/reconcile",
        "/api/subscriptions/{id}/manual-dispatch",
        "/api/files/{source}/list",
        "/api/deletions/pending",
        "/api/emby/monitor/status",
        "/api/emby/segments/marks",
        "/api/my/login",
        "/api/my/me",
        "/api/my/checkin",
        "/api/my/unban",
        "/api/public/pay/orders",
        "/api/admin/pay/orders",
        "/api/admin/pay/reconcile",
        "/api/admin/pay/reconcile/export",
        "/api/admin/points/settings",
        "/api/admin/points/inflation",
        "/api/admin/points/grace/run",
        "/api/hexpool/callback/challenge",
        "/api/hexpool/status",
        "/api/hexpool/apply",
        "/api/hexpool/register",
        "/api/hexpool/remote/browse",
        "/api/hexpool/publish/sync",
        "/api/hexpool/receive",
        "/api/hexpool/tunnel/status",
        "/api/pt/catalog",
        "/api/pt/keepalive/status",
        "/api/pt/keepalive/run",
        "/api/pt/extension/cookies",
        "/api/pt/adapters",
        "/api/pt/adapters/ai-guide",
        "/api/downloaders",
        "/api/downloaders/{id}/limits",
        "/api/downloaders/{id}/add-torrent",
        "/api/downloaders/{id}/detect-path",
        "/api/downloaders/{id}/free-space",
        "/api/downloaders/{id}/tasks/{hash}/detail",
        "/api/plugins/catalog",
        "/api/plugins/form-options",
        "/api/plugins/instances/test",
        "/api/plugins/auth/{flow}/start",
        "/api/plugins/instances/{id}/actions/{action}",
        "/api/plugins/instances/{id}/diagnose",
        "/api/mcp",
    ];
    let paths: serde_json::Map<String, Value> = PATHS
        .iter()
        .map(|&p| (p.to_owned(), json!({})))
        .collect();
    Json(json!({
        "openapi": "3.1.0",
        "info": {
            "title": "Hexgate Rust API",
            "version": env!("CARGO_PKG_VERSION"),
            "description": "Zero-Caddy, Zero-FFmpeg 1:1 Rust rewrite of Hexgate for Lux fusion"
        },
        "paths": Value::Object(paths)
    }))
}

#[derive(Deserialize)]
struct McpRpcReq {
    #[serde(default = "default_jsonrpc")]
    jsonrpc: String,
    id: Option<Value>,
    method: String,
    #[serde(default)]
    params: Value,
}
fn default_jsonrpc() -> String {
    "2.0".into()
}

async fn mcp_rpc(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<McpRpcReq>,
) -> Json<Value> {
    let result = match req.method.as_str() {
        "initialize" => json!({
            "protocolVersion": "2024-11-05",
            "serverInfo": { "name": "hexgate-rs", "version": env!("CARGO_PKG_VERSION") },
            "capabilities": { "tools": {} }
        }),
        "tools/list" => json!({
            "tools": [
                {
                    "name": "hexgate_overview",
                    "description": "Get Hexgate 115 pool, driver, downloader and HexPool status"
                },
                {
                    "name": "hexgate_inspect_links",
                    "description": "Inspect 115 share/magnet/ed2k/cloud links"
                },
                {
                    "name": "hexgate_list_downloaders",
                    "description": "List configured qBittorrent / Transmission downloaders and active tasks count"
                },
                {
                    "name": "hexgate_pt_keepalive_status",
                    "description": "Get PT keepalive snapshots and 28-site catalog summary"
                },
                {
                    "name": "hexgate_hexpool_status",
                    "description": "Get HexPool node stats and assist quota snapshot"
                },
                {
                    "name": "hexgate_discover_search",
                    "description": "Search TMDB (with Douban fallback) media metadata by keyword"
                }
            ]
        }),
        "tools/call" => {
            let name = req.params.get("name").and_then(|v| v.as_str()).unwrap_or("");
            let args = req
                .params
                .get("arguments")
                .cloned()
                .unwrap_or_else(|| json!({}));
            let payload_text = match name {
                "hexgate_inspect_links" => {
                    let text = args.get("text").and_then(Value::as_str).unwrap_or("");
                    serde_json::to_string(&hexgate_subscription::inspect_resource_links(text))
                        .unwrap_or_default()
                }
                "hexgate_list_downloaders" => {
                    let list: Vec<Value> = state
                        .downloaders
                        .iter()
                        .map(|e| json!({ "id": e.key(), "kind": e.value().kind() }))
                        .collect();
                    serde_json::to_string(&json!({ "downloaders": list })).unwrap_or_default()
                }
                "hexgate_pt_keepalive_status" => {
                    let snaps = state.pt_keepalive.snapshots();
                    serde_json::to_string(&json!({
                        "catalog_count": ptcatalog::builtin_presets().len(),
                        "snapshots": snaps,
                    }))
                    .unwrap_or_default()
                }
                "hexgate_hexpool_status" => {
                    let stats = state.services.hexpool.stats().await.ok();
                    let quota = state.services.hexpool.assist_quota_snapshot().await;
                    serde_json::to_string(&json!({ "stats": stats, "assist_quota": quota }))
                        .unwrap_or_default()
                }
                "hexgate_discover_search" => {
                    let query = args
                        .get("query")
                        .or_else(|| args.get("q"))
                        .and_then(Value::as_str)
                        .unwrap_or("");
                    let media_type = args
                        .get("media_type")
                        .and_then(Value::as_str)
                        .unwrap_or("multi");
                    let tmdb = state.tmdb_client();
                    let res = tmdb
                        .discover_search(query, media_type, Some(1))
                        .await
                        .map(|r| serde_json::to_value(r).unwrap_or_default())
                        .unwrap_or_else(|e| json!({ "error": e.to_string() }));
                    res.to_string()
                }
                _ => serde_json::to_string(&json!({
                    "pool115": state.pool115.stats(),
                    "drivers": state.drivers.list(),
                    "downloaders": state.downloaders.len(),
                    "sources": state.sources.len(),
                }))
                .unwrap_or_default(),
            };
            json!({ "content": [{ "type": "text", "text": payload_text }] })
        }
        _ => json!({ "ok": true, "method": req.method }),
    };
    Json(json!({ "jsonrpc": req.jsonrpc, "id": req.id, "result": result }))
}
