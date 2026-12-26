//! HexPool P2P rapid-upload pool (full federation + challenge + receive), PT keepalive /
//! 28-site catalog / browser extension & CookieCloud sync / custom adapters,
//! full qBittorrent & Transmission downloader management (15+ routes),
//! admin-protected OpenAPI 3.1, and MCP JSON-RPC.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::{Arc, LazyLock};
use std::time::Duration;

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::config::{DownloaderPathMapping, HexPoolConfig, PluginInstanceConfig};
use hexgate_core::{HexError, StorageDriver};
use hexgate_db::{CustomPtAdapterRow, HexPoolPublishedFileRow};
use hexgate_services::{
    build_ws_url, builtin_pt_site_catalog, fetch_cookiecloud, find_pt_preset_by_id,
    match_pt_preset_by_host, sync_cookies_to_pt_instances, verify_webhook_signature,
    ApplyNodeRequest, ApplyStatusRequest, BrowseQuery as HpBrowseQuery, ChallengeRequest,
    CookieCloudItem, CookieCloudPayload, HexPoolGatewayClient, ReceiveItemInput,
    RegisterNodeRequest, ResourceMetadata, HEXPOOL_HEADER_SIGNATURE, HEXPOOL_HEADER_TIMESTAMP,
};
use hexgate_sources::downloaders::{
    detect_path_mapping, AddTorrentOptions, DownloaderClient, DownloaderLimits,
    DownloaderQueueAction, DownloaderShareLimits, DownloaderTaskLimits, DownloaderTaskOptions,
    PathDetectOptions, QBittorrentClient, TagUpdateMode, TrackerAction, TransmissionClient,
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
use crate::routes::{api_err, api_ok};
use crate::state::AppState;

static HEXPOOL_RECEIVE_TASKS: LazyLock<DashMap<String, Value>> = LazyLock::new(DashMap::new);
static LAST_PT_COOKIE_SYNC: LazyLock<parking_lot::RwLock<Option<Value>>> =
    LazyLock::new(|| parking_lot::RwLock::new(None));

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
        .route(
            "/api/cookiesync/config",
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
        .route("/api/downloaders/submit", post(downloader_submit_body))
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

fn build_hexpool_accounts_115(state: &AppState, cfg: &hexgate_core::HexgateConfig) -> Vec<Value> {
    let mut accounts_115 = Vec::new();
    let mut seen_ids = HashSet::new();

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
    }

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
    }

    for (idx, acc) in cfg.open_platform.accounts.iter().enumerate() {
        if !acc.enabled
            || (acc.access_token.trim().is_empty() && acc.refresh_token.trim().is_empty())
        {
            continue;
        }
        let name = if acc.name.trim().is_empty() {
            format!("Open115 #{}", idx + 1)
        } else {
            acc.name.trim().to_owned()
        };
        if !seen_ids.insert(name.to_ascii_lowercase()) {
            continue;
        }
        let role = if acc.role.trim().is_empty() {
            "open"
        } else {
            acc.role.trim()
        };
        let uid = acc
            .extra
            .get("uid")
            .or_else(|| acc.extra.get("user_id"))
            .and_then(|v| {
                v.as_str()
                    .map(str::to_owned)
                    .or_else(|| v.as_i64().map(|n| n.to_string()))
            })
            .unwrap_or_default();
        accounts_115.push(json!({
            "id": name,
            "name": name,
            "role": role,
            "uid": uid,
            "cookie_count": 0,
            "aliases": [name],
        }));
    }

    // Include any enabled 115 plugin instances or primary runtime pool account not yet represented
    for inst in cfg.plugins.instances.iter().filter(|i| {
        i.enabled
            && matches!(
                i.plugin_type.trim().to_ascii_lowercase().as_str(),
                "115" | "p115"
            )
    }) {
        let name = if !inst.name.trim().is_empty() {
            inst.name.trim().to_owned()
        } else {
            inst.id.trim().to_owned()
        };
        if !name.is_empty() && seen_ids.insert(name.to_ascii_lowercase()) {
            accounts_115.push(json!({
                "id": if inst.id.trim().is_empty() { name.clone() } else { inst.id.trim().to_owned() },
                "name": name,
                "role": "admin",
                "uid": "",
                "cookie_count": usize::from(!inst.token.trim().is_empty()),
                "aliases": [name],
            }));
        }
    }

    if let Some(primary) = state.pool115.primary_driver() {
        let name = primary.account_name().trim().to_owned();
        if !name.is_empty() && seen_ids.insert(name.to_ascii_lowercase()) {
            accounts_115.push(json!({
                "id": name,
                "name": name,
                "role": "admin",
                "uid": "",
                "cookie_count": 1,
                "aliases": [name],
            }));
        }
    }

    accounts_115
}

fn build_hexpool_share_scopes(cfg: &hexgate_core::HexgateConfig) -> (Vec<Value>, Vec<Value>) {
    let excludes: Vec<String> = cfg
        .hexpool
        .exclude_dirs
        .iter()
        .map(|s| hexgate_core::normalize_cloud_path(s))
        .filter(|s| s != "/")
        .collect();

    let mut share_scopes = Vec::new();
    let mut excluded_scopes = Vec::new();
    for (idx, task) in cfg.strm.tasks.iter().enumerate() {
        let st = task.storage_type.trim();
        let sn = task.storage_name.trim();
        let is_115 = (st.is_empty()
            || st.eq_ignore_ascii_case("115")
            || st.eq_ignore_ascii_case("p115"))
            && (sn.is_empty()
                || sn.eq_ignore_ascii_case("115")
                || sn.eq_ignore_ascii_case("p115")
                || cfg
                    .cookies
                    .main_cookies
                    .iter()
                    .chain(cfg.cookies.guest_cookies.iter())
                    .any(|c| c.name.trim().eq_ignore_ascii_case(sn)));
        let norm_path = hexgate_core::normalize_cloud_path(&task.path);
        if !is_115 || task.path.trim().is_empty() {
            continue;
        }
        let is_excluded = excludes.iter().any(|ex| {
            norm_path == *ex || norm_path.starts_with(&format!("{ex}/"))
        });
        let driver_name = if !sn.is_empty() {
            sn.to_owned()
        } else {
            "115".to_owned()
        };
        let scope = json!({
            "task_index": idx,
            "task_name": task.name,
            "task_enabled": task.enabled,
            "excluded": is_excluded,
            "driver_name": driver_name,
            "path": norm_path,
        });
        if is_excluded {
            excluded_scopes.push(scope);
        } else {
            share_scopes.push(scope);
        }
    }
    (share_scopes, excluded_scopes)
}

async fn build_hexpool_status_bundle(state: &AppState) -> Result<(Value, Value, Vec<Value>, Value), String> {
    let cfg = state.config.read().clone();
    let mut masked_hp = cfg.masked_for_api().hexpool;
    masked_hp.assist_enabled = true;
    let raw_hp = &cfg.hexpool;
    let stats = state
        .services
        .hexpool
        .stats()
        .await
        .map_err(|e| e.to_string())?;
    let pub_stats = state.store.count_hexpool_published_stats().await.ok();
    let quota = state.services.hexpool.assist_quota_snapshot().await;
    let ws_connected = state.services.hexpool.ws_connected();
    let has_node_token = !raw_hp.node_token.trim().is_empty();
    let has_callback_secret = !raw_hp.callback_secret.trim().is_empty();
    let has_apply_secret = !raw_hp.apply_secret.trim().is_empty();
    let ws_url = build_ws_url(&raw_hp.pool_url).unwrap_or_default();

    let today_start = Utc::now().format("%Y-%m-%dT00:00:00").to_string();
    let today_assists: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM hexpool_transfer_logs WHERE direction = 'assist' AND created_at >= ?",
    )
    .bind(&today_start)
    .fetch_one(state.store.pool())
    .await
    .unwrap_or(0);

    let (share_scopes, excluded_scopes) = build_hexpool_share_scopes(&cfg);
    let accounts_115 = build_hexpool_accounts_115(state, &cfg);
    let auto_sync_interval_min = if raw_hp.auto_sync_interval_min == 0 {
        360
    } else {
        raw_hp.auto_sync_interval_min
    };
    let user_disabled_count = pub_stats
        .as_ref()
        .map(|s| s.user_disabled_count)
        .unwrap_or(0);

    let status_obj = json!({
        "enabled": raw_hp.enabled,
        "pool_url": masked_hp.pool_url,
        "node_id": masked_hp.node_id,
        "node_name": masked_hp.node_name,
        "approval_status": masked_hp.approval_status,
        "ws_connected": ws_connected,
        "connected": ws_connected,
        "published_count": stats.published_enabled,
        "user_disabled_count": user_disabled_count,
        "today_assists": today_assists,
        "assist_enabled": true,
        "assist_quota": quota,
        "auto_sync_interval_min": auto_sync_interval_min,
        "share_scopes": share_scopes,
        "excluded_scopes": excluded_scopes,
        "sync_running": false,
        "published_total": stats.published_total,
        "published_enabled": stats.published_enabled,
        "assist_logs": stats.assist_logs,
        "receive_logs": stats.receive_logs,
    });

    let config_val = serde_json::to_value(&masked_hp).unwrap_or_else(|_| json!({}));

    let legacy_data = json!({
        "enabled": raw_hp.enabled,
        "connected": ws_connected,
        "ws_connected": ws_connected,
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
        "auto_sync_interval_min": auto_sync_interval_min,
        "assist_enabled": true,
        "assist_max_qps": raw_hp.assist_max_qps,
        "assist_max_per_hour": raw_hp.assist_max_per_hour,
        "assist_max_per_day": raw_hp.assist_max_per_day,
        "assist_max_concurrency": raw_hp.assist_max_concurrency,
        "receive_driver": raw_hp.receive_driver,
        "receive_dir": raw_hp.receive_dir,
        "auto_pipeline": raw_hp.auto_pipeline,
        "config": config_val,
        "stats": stats,
        "published_stats": pub_stats,
        "assist_quota": quota,
        "tunnel": {
            "ws_url": ws_url,
            "ws_connected": ws_connected,
            "configured": has_node_token && !raw_hp.pool_url.trim().is_empty() && raw_hp.enabled,
            "assist_enabled": true,
        },
        "published_total": stats.published_total,
        "published_enabled": stats.published_enabled,
        "assist_logs": stats.assist_logs,
        "receive_logs": stats.receive_logs,
    });

    Ok((status_obj, config_val, accounts_115, legacy_data))
}

async fn hexpool_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match build_hexpool_status_bundle(&state).await {
        Ok((status_obj, config_val, accounts_115, legacy_data)) => {
            let ws_connected = status_obj
                .get("ws_connected")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let enabled = status_obj
                .get("enabled")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let published_total = status_obj
                .get("published_total")
                .and_then(Value::as_i64)
                .unwrap_or(0);
            let published_enabled = status_obj
                .get("published_enabled")
                .and_then(Value::as_i64)
                .unwrap_or(0);
            let assist_logs = status_obj
                .get("assist_logs")
                .and_then(Value::as_i64)
                .unwrap_or(0);
            let receive_logs = status_obj
                .get("receive_logs")
                .and_then(Value::as_i64)
                .unwrap_or(0);
            api_ok(json!({
                "status": status_obj,
                "config": config_val,
                "accounts_115": accounts_115,
                "data": legacy_data,
                "enabled": enabled,
                "ws_connected": ws_connected,
                "connected": ws_connected,
                "published_total": published_total,
                "published_enabled": published_enabled,
                "assist_logs": assist_logs,
                "receive_logs": receive_logs,
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    }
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
            let status_obj = build_hexpool_status_bundle(&state)
                .await
                .map(|(st, _, _, _)| st)
                .unwrap_or_else(|_| json!({}));
            api_ok(json!({
                "saved": true,
                "revision": rev,
                "message": "HexPool 配置已保存",
                "config": masked,
                "status": status_obj,
                "data": masked,
            }))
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
    let masked = next.masked_for_api().hexpool;
    match state.persist_config(None, next) {
        Ok(rev) => {
            state.services.hexpool.update_config(hp_for_svc).await;
            let status_obj = build_hexpool_status_bundle(&state)
                .await
                .map(|(st, _, _, _)| st)
                .unwrap_or_else(|_| json!({}));
            api_ok(json!({
                "ok": true,
                "disconnected": true,
                "revision": rev,
                "config": masked,
                "status": status_obj,
            }))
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
    let ws_connected = state.services.hexpool.ws_connected();
    let quota = state.services.hexpool.assist_quota_snapshot().await;
    let ready = hp_cfg.enabled && has_token && !ws_url.is_empty();
    let payload = json!({
        "enabled": hp_cfg.enabled,
        "assist_enabled": hp_cfg.assist_enabled,
        "pool_url": hp_cfg.pool_url,
        "ws_url": ws_url,
        "ws_connected": ws_connected,
        "connected": ws_connected,
        "node_id": hp_cfg.node_id,
        "has_node_token": has_token,
        "callback_url": hp_cfg.callback_url,
        "has_callback_secret": !hp_cfg.callback_secret.trim().is_empty(),
        "ready": ready,
        "assist_quota": quota,
    });
    api_ok(json!({
        "data": payload,
        "ready": ready,
        "ws_connected": ws_connected,
        "connected": ws_connected,
    }))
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

#[derive(Clone)]
struct ResolvedPtKeepalivePolicy {
    site_id: String,
    site_name: String,
    keepalive_mode: String,
    keepalive_path: String,
    keepalive_enabled: bool,
    keepalive_interval_days: i64,
    auto_checkin: bool,
    checkin_supported: bool,
    checkin_risk_note: String,
    inactivity_days: i64,
    manual_login_remind_days: i64,
}

fn pt_extra_str(inst: &PluginInstanceConfig, key: &str) -> String {
    inst.extra
        .get(key)
        .and_then(|v| {
            v.as_str()
                .map(str::to_owned)
                .or_else(|| v.as_i64().map(|n| n.to_string()))
        })
        .unwrap_or_default()
        .trim()
        .to_owned()
}

fn pt_extra_bool(inst: &PluginInstanceConfig, key: &str, default: bool) -> bool {
    inst.extra
        .get(key)
        .and_then(|v| {
            v.as_bool().or_else(|| {
                v.as_str().map(|s| {
                    matches!(
                        s.trim().to_ascii_lowercase().as_str(),
                        "true" | "1" | "yes" | "on"
                    )
                })
            })
        })
        .unwrap_or(default)
}

fn pt_extra_i64(inst: &PluginInstanceConfig, key: &str, default: i64) -> i64 {
    inst.extra
        .get(key)
        .and_then(|v| {
            v.as_i64()
                .or_else(|| v.as_u64().and_then(|n| i64::try_from(n).ok()))
                .or_else(|| v.as_f64().map(|f| f as i64))
                .or_else(|| v.as_str().and_then(|s| s.trim().parse().ok()))
        })
        .unwrap_or(default)
}

fn resolve_pt_keepalive_policy(
    inst: &PluginInstanceConfig,
    builtin_presets: &[ptcatalog::SitePreset],
) -> ResolvedPtKeepalivePolicy {
    let raw_sid = pt_extra_str(inst, "site_id").to_ascii_lowercase();
    let driver = pt_extra_str(inst, "driver").to_ascii_lowercase();
    let preset = (!raw_sid.is_empty())
        .then(|| ptcatalog::find_builtin_by_id(&raw_sid))
        .flatten()
        .or_else(|| ptcatalog::match_preset_by_host(builtin_presets, &inst.base_url));

    let mut site_id = if !raw_sid.is_empty() {
        raw_sid
    } else if let Some(ref p) = preset {
        p.id.clone()
    } else {
        inst.id.clone()
    };
    if site_id == "m-team" {
        site_id = "mteam".to_owned();
    }

    let site_name = if !inst.name.trim().is_empty() {
        inst.name.trim().to_owned()
    } else if let Some(ref p) = preset {
        p.name.clone()
    } else {
        inst.id.clone()
    };

    let mut keepalive_mode = preset
        .as_ref()
        .map(|p| p.effective_keepalive_mode().to_owned())
        .unwrap_or_else(|| ptcatalog::KEEPALIVE_MODE_WEB_VISIT.to_owned());
    let mut keepalive_path = preset
        .as_ref()
        .map(|p| p.effective_keepalive_path())
        .unwrap_or_else(|| "/index.php".to_owned());
    let mut inactivity_days = preset
        .as_ref()
        .map(|p| i64::from(p.effective_inactivity_days()))
        .unwrap_or(60);
    let mut checkin_supported = preset.as_ref().is_some_and(|p| p.supports_checkin());
    let mut checkin_risk_note = preset
        .as_ref()
        .and_then(|p| p.checkin.as_ref())
        .map(|c| c.risk_note.trim().to_owned())
        .unwrap_or_default();

    if driver == ptcatalog::DRIVER_MTEAM_API || site_id == "mteam" {
        keepalive_mode = ptcatalog::KEEPALIVE_MODE_MANUAL_ONLY.to_owned();
        checkin_supported = false;
        inactivity_days = preset
            .as_ref()
            .map(|p| i64::from(p.effective_inactivity_days()))
            .unwrap_or(40);
        if checkin_risk_note.is_empty() {
            checkin_risk_note =
                "M-Team 使用 API-Key 且严禁脚本保活，仅建议浏览器定期手动登录".to_owned();
        }
    }

    let custom_inactivity = pt_extra_i64(inst, "inactivity_days", 0);
    if custom_inactivity > 0 {
        inactivity_days = custom_inactivity.clamp(7, 365);
    }

    let keepalive_interval_days = pt_extra_i64(inst, "keepalive_interval_days", 2).clamp(1, 30);
    let default_remind = if inactivity_days <= 30 {
        (inactivity_days - 7).max(5)
    } else {
        25
    };
    let max_remind = (inactivity_days - 3).max(5);
    let manual_login_remind_days =
        pt_extra_i64(inst, "manual_login_remind_days", default_remind).clamp(5, max_remind);

    let (keepalive_enabled, auto_checkin) =
        if keepalive_mode == ptcatalog::KEEPALIVE_MODE_MANUAL_ONLY {
            keepalive_path.clear();
            if checkin_risk_note.is_empty() {
                checkin_risk_note =
                    "该站点仅支持人工登录提醒，不执行脚本保活或签到".to_owned();
            }
            (false, false)
        } else {
            let ka_en = pt_extra_bool(inst, "keepalive_enabled", true);
            let auto_ck = checkin_supported && pt_extra_bool(inst, "auto_checkin", false);
            if !checkin_supported && checkin_risk_note.is_empty() {
                checkin_risk_note =
                    "该站点不支持标准无验证码签到，仅建议使用网页保活".to_owned();
            }
            (ka_en, auto_ck)
        };

    ResolvedPtKeepalivePolicy {
        site_id,
        site_name,
        keepalive_mode,
        keepalive_path,
        keepalive_enabled,
        keepalive_interval_days,
        auto_checkin,
        checkin_supported,
        checkin_risk_note,
        inactivity_days,
        manual_login_remind_days,
    }
}

fn days_since_iso(now: chrono::DateTime<Utc>, iso: &str) -> Option<i64> {
    let trimmed = iso.trim();
    if trimmed.is_empty() {
        return None;
    }
    let dt = hexgate_db::parse_compat_timestamp(trimmed)?;
    Some(((now - dt).num_hours() / 24).max(0))
}

fn keepalive_health_sort_priority(health: &str) -> u8 {
    match health {
        "cookie_expired" => 0,
        "challenge" => 1,
        "overdue" => 2,
        "manual_due" => 3,
        "no_cookie" | "warning" => 4,
        "unrecorded" => 5,
        "ok" => 6,
        _ => 7,
    }
}

async fn build_pt_keepalive_site_view(
    state: &AppState,
    inst: &PluginInstanceConfig,
    policy: &ResolvedPtKeepalivePolicy,
    snap: Option<&hexgate_sources::pt::PtSiteKeepaliveSnapshot>,
    now: chrono::DateTime<Utc>,
) -> Value {
    let manual_login_at = state
        .store
        .get_user_preference("pt_manual_login", &inst.id)
        .await
        .ok()
        .flatten()
        .and_then(|r| serde_json::from_str::<Value>(&r.value_json).ok())
        .and_then(|v| {
            v.get("recorded_at")
                .and_then(Value::as_str)
                .map(str::to_owned)
        })
        .unwrap_or_default();
    let cookie_updated_at = state
        .store
        .get_user_preference("pt_cookie_updated", &inst.id)
        .await
        .ok()
        .flatten()
        .and_then(|r| serde_json::from_str::<Value>(&r.value_json).ok())
        .and_then(|v| {
            v.get("updated_at")
                .and_then(Value::as_str)
                .map(str::to_owned)
        })
        .unwrap_or_default();

    let last_ka = snap.and_then(|s| s.last_keepalive.as_ref());
    let last_ck = snap.and_then(|s| s.last_checkin.as_ref());

    let last_ka_at = last_ka.map(|k| k.checked_at.clone()).unwrap_or_default();
    let last_ka_status = last_ka.map(|k| k.status.clone()).unwrap_or_default();
    let last_ka_msg = last_ka.map(|k| k.message.clone()).unwrap_or_default();

    let last_ck_at = last_ck.map(|c| c.checked_at.clone()).unwrap_or_default();
    let last_ck_status = last_ck.map(|c| c.status.clone()).unwrap_or_default();
    let last_ck_msg = last_ck.map(|c| c.message.clone()).unwrap_or_default();
    let checkin_streak = last_ck.map(|c| c.consecutive_signin).unwrap_or(0);
    let last_points_delta = last_ck.map(|c| c.points_delta).unwrap_or(0);

    let has_cookie = !inst.token.trim().is_empty();
    let days_since_manual = days_since_iso(now, &manual_login_at);

    let active_ts = if policy.keepalive_mode == ptcatalog::KEEPALIVE_MODE_MANUAL_ONLY {
        hexgate_db::parse_compat_timestamp(&manual_login_at)
    } else {
        let mut candidates = Vec::new();
        if let Some(dt) = hexgate_db::parse_compat_timestamp(&manual_login_at) {
            candidates.push(dt);
        }
        if let Some(dt) = hexgate_db::parse_compat_timestamp(&cookie_updated_at) {
            candidates.push(dt);
        }
        if last_ka_status == "ok"
            && let Some(dt) = hexgate_db::parse_compat_timestamp(&last_ka_at)
        {
            candidates.push(dt);
        }
        if matches!(last_ck_status.as_str(), "ok" | "already_signed")
            && let Some(dt) = hexgate_db::parse_compat_timestamp(&last_ck_at)
        {
            candidates.push(dt);
        }
        candidates.into_iter().max()
    };

    let days_since_active = active_ts.map(|dt| ((now - dt).num_hours() / 24).max(0));
    let days_until_inactivity = days_since_active.map(|d| policy.inactivity_days - d);

    let (health, health_reason) = if !inst.enabled {
        ("disabled", "该 PT 实例已禁用".to_owned())
    } else if last_ka_status == "cookie_expired" || last_ck_status == "cookie_expired" {
        (
            "cookie_expired",
            "Cookie 已失效，需重新在浏览器登录并同步 Cookie".to_owned(),
        )
    } else if last_ka_status == "challenge" || last_ck_status == "challenge" {
        (
            "challenge",
            "触发验证码或 Cloudflare 防护，需手动打开浏览器处理".to_owned(),
        )
    } else if policy.keepalive_mode == ptcatalog::KEEPALIVE_MODE_WEB_VISIT && !has_cookie {
        ("no_cookie", "未配置 Cookie，无法执行网页保活".to_owned())
    } else if policy.keepalive_mode == ptcatalog::KEEPALIVE_MODE_MANUAL_ONLY {
        match days_since_manual {
            None => (
                "unrecorded",
                format!(
                    "尚未记录浏览器手动登录时间（建议每 {} 天登录一次并打卡）",
                    policy.manual_login_remind_days
                ),
            ),
            Some(d) => {
                let overdue_threshold =
                    (policy.inactivity_days - 5).max(policy.manual_login_remind_days);
                if d >= overdue_threshold {
                    (
                        "overdue",
                        format!(
                            "距上次手动登录已 {d} 天，临近 {} 天不活跃删号红线",
                            policy.inactivity_days
                        ),
                    )
                } else if d >= policy.manual_login_remind_days {
                    (
                        "manual_due",
                        format!("距上次手动登录已 {d} 天，建议近期使用浏览器登录一次"),
                    )
                } else {
                    (
                        "ok",
                        format!(
                            "距上次手动登录 {d} 天，距 {} 天红线还剩 {} 天",
                            policy.inactivity_days,
                            policy.inactivity_days - d
                        ),
                    )
                }
            }
        }
    } else if let Some(d) = days_since_active
        && d >= (policy.inactivity_days - 5).max(policy.manual_login_remind_days)
    {
        (
            "overdue",
            format!(
                "已 {d} 天未检测到有效保活或登录，临近 {} 天不活跃红线",
                policy.inactivity_days
            ),
        )
    } else if !policy.keepalive_enabled
        && let Some(d) = days_since_active
        && d >= policy.manual_login_remind_days
    {
        (
            "manual_due",
            format!("已关闭自动保活且 {d} 天未登录，建议手动打开站点"),
        )
    } else if matches!(
        last_ka_status.as_str(),
        "announcement_pending" | "error" | "rate_limited"
    ) {
        (
            "warning",
            if last_ka_msg.is_empty() {
                "最近一次网页保活未成功".to_owned()
            } else {
                last_ka_msg.clone()
            },
        )
    } else if !policy.keepalive_enabled {
        if days_since_active.is_none() {
            (
                "unrecorded",
                "已关闭自动保活，且尚未记录手动登录时间".to_owned(),
            )
        } else {
            ("ok", "已关闭自动保活，按手动登录倒计时追踪".to_owned())
        }
    } else if last_ka_at.is_empty() {
        (
            "ok",
            format!(
                "已开启网页保活（每 {} 天随机访问），等待首次巡检",
                policy.keepalive_interval_days
            ),
        )
    } else {
        ("ok", "网页保活正常".to_owned())
    };

    let instance_name = if inst.name.trim().is_empty() {
        policy.site_name.clone()
    } else {
        inst.name.trim().to_owned()
    };

    let mut obj = json!({
        "instance_id": inst.id,
        "instance_name": instance_name,
        "name": instance_name,
        "site_id": policy.site_id,
        "site_name": policy.site_name,
        "base_url": inst.base_url.trim(),
        "enabled": inst.enabled,
        "has_cookie": has_cookie,
        "has_credential": has_cookie,
        "keepalive_mode": policy.keepalive_mode,
        "mode": policy.keepalive_mode,
        "keepalive_path": policy.keepalive_path,
        "keepalive_enabled": policy.keepalive_enabled,
        "keepalive_interval_days": policy.keepalive_interval_days,
        "auto_checkin": policy.auto_checkin,
        "checkin_supported": policy.checkin_supported,
        "checkin_risk_note": policy.checkin_risk_note,
        "inactivity_days": policy.inactivity_days,
        "manual_login_remind_days": policy.manual_login_remind_days,
        "health": health,
        "health_reason": health_reason,
        "last_keepalive_at": last_ka_at,
        "last_keepalive_status": last_ka_status,
        "last_keepalive_message": last_ka_msg,
        "last_checkin_at": last_ck_at,
        "last_checkin_status": last_ck_status,
        "last_checkin_message": last_ck_msg,
        "checkin_streak": checkin_streak,
        "last_points_delta": last_points_delta,
        "last_manual_login_at": manual_login_at,
        "last_cookie_updated_at": cookie_updated_at,
        "last_keepalive": last_ka,
        "last_checkin": last_ck,
    });
    if let Some(m) = obj.as_object_mut() {
        if let Some(d) = days_since_active {
            m.insert("days_since_active".into(), json!(d));
        }
        if let Some(d) = days_until_inactivity {
            m.insert("days_until_inactivity".into(), json!(d));
        }
        if let Some(d) = days_since_manual {
            m.insert("days_since_manual_login".into(), json!(d));
        }
    }
    obj
}

async fn build_pt_keepalive_status_payload(state: &AppState) -> (Value, Vec<Value>) {
    let snapshots = state.pt_keepalive.snapshots();
    let snap_map: HashMap<String, _> = snapshots
        .into_iter()
        .map(|s| (s.instance_id.clone(), s))
        .collect();

    let instances = state.config.read().plugins.instances.clone();
    let builtin_presets = ptcatalog::builtin_presets();
    let now = Utc::now();

    let mut items = Vec::new();
    for inst in instances.iter().filter(|i| {
        matches!(
            i.plugin_type.trim().to_ascii_lowercase().as_str(),
            "pt" | "torznab"
        )
    }) {
        let policy = resolve_pt_keepalive_policy(inst, &builtin_presets);
        let view =
            build_pt_keepalive_site_view(state, inst, &policy, snap_map.get(&inst.id), now).await;
        items.push(view);
    }

    items.sort_by(|a, b| {
        let pa = keepalive_health_sort_priority(
            a.get("health").and_then(Value::as_str).unwrap_or(""),
        );
        let pb = keepalive_health_sort_priority(
            b.get("health").and_then(Value::as_str).unwrap_or(""),
        );
        pa.cmp(&pb).then_with(|| {
            let na = a
                .get("instance_name")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_ascii_lowercase();
            let nb = b
                .get("instance_name")
                .and_then(Value::as_str)
                .unwrap_or("")
                .to_ascii_lowercase();
            na.cmp(&nb)
        })
    });

    let mut enabled = 0usize;
    let mut ok = 0usize;
    let mut need_attention = 0usize;
    let mut expired_or_challenge = 0usize;
    let mut manual_only = 0usize;
    let mut auto_checkin_enabled = 0usize;

    for it in &items {
        if it.get("enabled").and_then(Value::as_bool).unwrap_or(false) {
            enabled += 1;
        }
        if it.get("keepalive_mode").and_then(Value::as_str)
            == Some(ptcatalog::KEEPALIVE_MODE_MANUAL_ONLY)
        {
            manual_only += 1;
        }
        if it
            .get("auto_checkin")
            .and_then(Value::as_bool)
            .unwrap_or(false)
        {
            auto_checkin_enabled += 1;
        }
        match it.get("health").and_then(Value::as_str).unwrap_or("") {
            "ok" => ok += 1,
            "cookie_expired" | "challenge" => {
                expired_or_challenge += 1;
                need_attention += 1;
            }
            "overdue" | "manual_due" | "no_cookie" | "unrecorded" | "warning" => {
                need_attention += 1;
            }
            _ => {}
        }
    }

    let summary = json!({
        "total": items.len(),
        "enabled": enabled,
        "ok": ok,
        "need_attention": need_attention,
        "expired_or_challenge": expired_or_challenge,
        "manual_only": manual_only,
        "auto_checkin_enabled": auto_checkin_enabled,
    });
    (summary, items)
}

async fn pt_keepalive_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let (summary, items) = build_pt_keepalive_status_payload(&state).await;
    api_ok(json!({
        "summary": summary,
        "items": items,
        "enabled": true,
        "sites": items,
        "data": {
            "summary": summary,
            "items": items,
            "enabled": true,
            "sites": items,
        },
    }))
}

#[derive(Deserialize, Default)]
struct PtKeepaliveRunReq {
    #[serde(default)]
    instance_id: String,
    #[serde(default)]
    site_id: String,
    #[serde(default)]
    mode: String,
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
    let builtin_presets = ptcatalog::builtin_presets();
    let mut results = Vec::new();
    let mut checkin_results = Vec::new();

    for inst in instances.iter().filter(|i| i.enabled) {
        if !matches!(
            inst.plugin_type.trim().to_ascii_lowercase().as_str(),
            "pt" | "torznab"
        ) {
            continue;
        }
        if !req.instance_id.trim().is_empty() && inst.id != req.instance_id.trim() {
            continue;
        }
        if !req.site_id.trim().is_empty() {
            let sid = pt_extra_str(inst, "site_id");
            if !sid.eq_ignore_ascii_case(req.site_id.trim())
                && !inst.id.eq_ignore_ascii_case(req.site_id.trim())
            {
                continue;
            }
        }
        let policy = resolve_pt_keepalive_policy(inst, &builtin_presets);
        if policy.keepalive_mode != ptcatalog::KEEPALIVE_MODE_WEB_VISIT
            || !policy.keepalive_enabled
            || inst.token.trim().is_empty()
        {
            continue;
        }
        let Some(src) = build_pt_source_from_instance(&state, inst) else {
            continue;
        };
        let ka = state.pt_keepalive.run_keepalive(&src).await;
        let ka_blocks_checkin = !ka.ok
            || matches!(
                ka.status.as_str(),
                "cookie_expired" | "challenge" | "no_cookie"
            );
        results.push(json!({
            "instance_id": inst.id,
            "result": ka,
        }));
        // Strictly respect per-site `auto_checkin`: never force checkin when disabled!
        if req.include_checkin
            && policy.auto_checkin
            && policy.checkin_supported
            && !ka_blocks_checkin
        {
            let ck = state.pt_keepalive.run_checkin(&src).await;
            checkin_results.push(json!({
                "instance_id": inst.id,
                "result": ck,
            }));
        }
    }

    let snapshots = state.pt_keepalive.snapshots();
    let (summary, items) = build_pt_keepalive_status_payload(&state).await;
    let ok_cnt = summary.get("ok").and_then(Value::as_u64).unwrap_or(0);
    let attn_cnt = summary
        .get("need_attention")
        .and_then(Value::as_u64)
        .unwrap_or(0);
    let msg = format!(
        "已完成 PT 站点巡检，本次执行 {} 个网页保活站点（正常 {} · 需关注 {}）",
        results.len(),
        ok_cnt,
        attn_cnt
    );
    state.emit_topic_event(
        "subscriptions",
        json!({ "action": "pt_keepalive_run", "count": results.len() }),
    );
    api_ok(json!({
        "ok": true,
        "executed": results.len(),
        "count": results.len(),
        "message": msg,
        "summary": summary,
        "items": items,
        "results": results,
        "checkin_results": checkin_results,
        "snapshots": snapshots,
        "data": {
            "ok": true,
            "executed": results.len(),
            "count": results.len(),
            "message": msg,
            "summary": summary,
            "items": items,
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
    let req = body.map(|b| b.0).unwrap_or_default();
    let mode = req.mode.trim().to_ascii_lowercase();
    if !mode.is_empty() && !matches!(mode.as_str(), "keepalive" | "checkin" | "auto") {
        return api_err(
            StatusCode::BAD_REQUEST,
            "mode 仅支持 keepalive / checkin / auto",
        );
    }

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
    let builtin_presets = ptcatalog::builtin_presets();
    let policy = resolve_pt_keepalive_policy(&inst, &builtin_presets);
    let Some(src) = build_pt_source_from_instance(&state, &inst) else {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("instance {instance_id} is not a valid PT source"),
        );
    };

    let eff_mode = if mode.is_empty() {
        if req.include_checkin {
            "auto"
        } else {
            "keepalive"
        }
    } else {
        mode.as_str()
    };

    if eff_mode == "keepalive" && policy.keepalive_mode == ptcatalog::KEEPALIVE_MODE_MANUAL_ONLY {
        let now = Utc::now();
        let snap = state
            .pt_keepalive
            .snapshots()
            .into_iter()
            .find(|s| s.instance_id == inst.id);
        let item =
            build_pt_keepalive_site_view(&state, &inst, &policy, snap.as_ref(), now).await;
        let msg = format!(
            "站点 {} 为仅人工登录模式，已跳过自动脚本保活；请在浏览器手动登录后点击「已登录打卡」",
            policy.site_name
        );
        return api_ok(json!({
            "ok": true,
            "instance_id": instance_id,
            "data": {
                "ok": true,
                "message": msg,
                "keepalive_status": "manual_only",
                "item": item,
            }
        }));
    }

    if eff_mode == "checkin" && !policy.checkin_supported {
        let now = Utc::now();
        let snap = state
            .pt_keepalive
            .snapshots()
            .into_iter()
            .find(|s| s.instance_id == inst.id);
        let item =
            build_pt_keepalive_site_view(&state, &inst, &policy, snap.as_ref(), now).await;
        let msg = format!(
            "站点 {} 不支持自动签到：{}",
            policy.site_name, policy.checkin_risk_note
        );
        return api_ok(json!({
            "ok": false,
            "instance_id": instance_id,
            "data": {
                "ok": false,
                "message": msg,
                "checkin_status": "unsupported",
                "checkin_message": policy.checkin_risk_note,
                "item": item,
            }
        }));
    }

    let do_keepalive = eff_mode == "keepalive"
        || (eff_mode == "auto"
            && policy.keepalive_mode == ptcatalog::KEEPALIVE_MODE_WEB_VISIT
            && policy.keepalive_enabled);
    // In `auto` / default trigger mode, strictly respect per-site `auto_checkin`!
    // Explicit `mode == "checkin"` only runs if the site supports checkin and is not manual_only.
    let mut do_checkin = match eff_mode {
        "checkin" => {
            policy.checkin_supported
                && policy.keepalive_mode != ptcatalog::KEEPALIVE_MODE_MANUAL_ONLY
        }
        "auto" => policy.auto_checkin && policy.checkin_supported,
        _ => false,
    };

    let mut messages = Vec::new();
    let mut overall_ok = true;

    let ka = if do_keepalive {
        let res = state.pt_keepalive.run_keepalive(&src).await;
        if !res.ok {
            overall_ok = false;
        }
        if !res.message.trim().is_empty() {
            messages.push(res.message.clone());
        }
        if !res.ok
            || matches!(
                res.status.as_str(),
                "cookie_expired" | "challenge" | "no_cookie"
            )
        {
            do_checkin = false;
        }
        Some(res)
    } else {
        None
    };

    let ck = if do_checkin {
        let res = state.pt_keepalive.run_checkin(&src).await;
        if !res.ok {
            overall_ok = false;
        }
        if !res.message.trim().is_empty() {
            messages.push(res.message.clone());
        }
        Some(res)
    } else {
        None
    };

    let now = Utc::now();
    let snap = state
        .pt_keepalive
        .snapshots()
        .into_iter()
        .find(|s| s.instance_id == inst.id);
    let item = build_pt_keepalive_site_view(&state, &inst, &policy, snap.as_ref(), now).await;
    let msg = if !messages.is_empty() {
        messages.join("；")
    } else {
        item.get("health_reason")
            .and_then(Value::as_str)
            .unwrap_or("已完成巡检")
            .to_owned()
    };

    api_ok(json!({
        "ok": overall_ok,
        "instance_id": instance_id,
        "result": ka,
        "checkin": ck,
        "data": {
            "ok": overall_ok,
            "message": msg,
            "instance_id": instance_id,
            "keepalive_ran": ka.is_some(),
            "keepalive_status": ka.as_ref().map(|k| k.status.as_str()).unwrap_or(""),
            "keepalive_message": ka.as_ref().map(|k| k.message.as_str()).unwrap_or(""),
            "checkin_ran": ck.is_some(),
            "checkin_status": ck.as_ref().map(|c| c.status.as_str()).unwrap_or(""),
            "checkin_message": ck.as_ref().map(|c| c.message.as_str()).unwrap_or(""),
            "keepalive": ka,
            "checkin": ck,
            "item": item,
        },
    }))
}

async fn pt_keepalive_manual_login(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(instance_id): Path<String>,
) -> Response {
    let now = Utc::now();
    let now_iso = now.to_rfc3339();
    let record = json!({ "instance_id": instance_id, "recorded_at": now_iso });
    if let Err(e) = state
        .store
        .put_user_preference("pt_manual_login", &instance_id, &record.to_string())
        .await
    {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }
    let inst = state
        .config
        .read()
        .plugins
        .instances
        .iter()
        .find(|i| i.id == instance_id)
        .cloned();
    let (item, msg) = if let Some(inst) = inst {
        let builtin_presets = ptcatalog::builtin_presets();
        let policy = resolve_pt_keepalive_policy(&inst, &builtin_presets);
        let snap = state
            .pt_keepalive
            .snapshots()
            .into_iter()
            .find(|s| s.instance_id == inst.id);
        let view = build_pt_keepalive_site_view(&state, &inst, &policy, snap.as_ref(), now).await;
        let msg = format!(
            "已记录站点「{}」手动登录时间，不活跃倒计时已重置（{} 天红线）",
            policy.site_name, policy.inactivity_days
        );
        (Some(view), msg)
    } else {
        (None, "已记录手动登录时间".to_owned())
    };
    api_ok(json!({
        "ok": true,
        "data": {
            "ok": true,
            "instance_id": instance_id,
            "recorded_at": now_iso,
            "message": msg,
            "item": item,
        }
    }))
}

fn read_pt_extension_token_from_config(state: &AppState) -> Option<String> {
    let cfg = state.config.read();
    let top = cfg.pt_cookie_sync.extension_sync_token.trim();
    if !top.is_empty() {
        return Some(top.to_owned());
    }
    cfg.subscription
        .pt_cookie_sync
        .as_ref()
        .map(|s| s.extension_sync_token.trim())
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
}

async fn verify_pt_extension_token(state: &AppState, headers: &HeaderMap) -> Result<(), Response> {
    let Some(expected) = read_pt_extension_token_from_config(state) else {
        return Err(api_err(
            StatusCode::SERVICE_UNAVAILABLE,
            "PT browser extension token is not configured",
        ));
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
        "app": "Hexgate",
        "engine": "hexgate-rs",
        "version": env!("CARGO_PKG_VERSION"),
        "time": Utc::now().to_rfc3339(),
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
    let (instances, ext_auto_create) = {
        let cfg = state.config.read();
        (
            cfg.plugins.instances.clone(),
            cfg.pt_cookie_sync.extension_auto_create,
        )
    };
    let sites_views: Vec<Value> = builtin
        .iter()
        .filter(|p| p.supports_cookie())
        .map(|p| {
            let inst = instances.iter().find(|i| {
                i.plugin_type.eq_ignore_ascii_case("pt")
                    && (pt_extra_str(i, "site_id").eq_ignore_ascii_case(&p.id)
                        || match_pt_preset_by_host(&i.base_url).is_some_and(|m| m.id == p.id))
            });
            json!({
                "id": p.id,
                "site_id": p.id,
                "name": p.name,
                "base_url": p.base_url,
                "domains": p.effective_domains(),
                "configured": inst.is_some(),
                "instance_id": inst.map(|i| i.id.as_str()).unwrap_or(""),
                "enabled": inst.is_some_and(|i| i.enabled),
                "has_token": inst.is_some_and(|i| !i.token.trim().is_empty()),
                "auto_create_ok": ext_auto_create,
            })
        })
        .collect();
    let configured: Vec<Value> = instances
        .iter()
        .filter(|i| matches!(i.plugin_type.to_ascii_lowercase().as_str(), "pt" | "torznab"))
        .map(|i| {
            json!({
                "id": i.id,
                "name": i.name,
                "base_url": i.base_url,
                "enabled": i.enabled,
                "site_id": pt_extra_str(i, "site_id"),
            })
        })
        .collect();
    api_ok(json!({
        "sites": sites_views,
        "configured_instances": configured,
        "custom_adapters": custom,
    }))
}

fn push_site_entry_into_cookie_data(
    site: &Value,
    cookie_data: &mut BTreeMap<String, Vec<CookieCloudItem>>,
    item_ua: &mut Option<String>,
) {
    if item_ua.is_none()
        && let Some(ua) = site
            .get("user_agent")
            .or_else(|| site.get("userAgent"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
    {
        *item_ua = Some(ua.to_owned());
    }

    let site_id = site
        .get("site_id")
        .or_else(|| site.get("siteId"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim();

    let mut domain = site
        .get("domain")
        .or_else(|| site.get("host"))
        .or_else(|| site.get("url"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_owned();
    if domain.is_empty() && !site_id.is_empty()
        && let Some(preset) = find_pt_preset_by_id(site_id)
    {
        domain = preset.base_url;
    }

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

/// Convert diverse browser-extension JSON payloads into a canonical `CookieCloudPayload`.
/// Supports:
/// - Browser extension `items: [{ site_id?, domain?, url?, cookie?, cookies?, user_agent? }]`
/// - Native CookieCloudPayload (`{ cookie_data: { "hdsky.me": [ ... ] } }`)
/// - `{ sites: [ ... ] }`
/// - Flat single-site `{ site_id?, domain?, url?, cookies?, cookie_header?/cookie? }`
fn parse_extension_cookie_payload(raw: &Value) -> (CookieCloudPayload, Option<String>, Option<bool>) {
    let mut user_agent = raw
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

    // Format 2: Browser extension `{ items: [ { site_id?, domain?, url?, cookie?, cookies?, user_agent? } ] }`
    if let Some(items) = raw.get("items").and_then(Value::as_array) {
        for item in items {
            push_site_entry_into_cookie_data(item, &mut cookie_data, &mut user_agent);
        }
    }

    // Format 3: `{ sites: [ { domain/url, cookies: [...], cookie_header/cookie: "a=1; b=2" } ] }`
    if let Some(sites) = raw.get("sites").and_then(Value::as_array) {
        for site in sites {
            push_site_entry_into_cookie_data(site, &mut cookie_data, &mut user_agent);
        }
    }

    // Format 4: Flat `{ site_id?, domain?, url?, cookies: [...], cookie_header?/cookie? }`
    push_site_entry_into_cookie_data(raw, &mut cookie_data, &mut user_agent);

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

fn build_pt_cookie_sync_report_json(
    source: &str,
    dry_run: bool,
    before_instances: &[PluginInstanceConfig],
    after_instances: &[PluginInstanceConfig],
    report: &hexgate_services::PtCookieSyncReport,
    payload: &CookieCloudPayload,
) -> Value {
    let before_map: HashMap<&str, &str> = before_instances
        .iter()
        .filter(|i| i.plugin_type.eq_ignore_ascii_case("pt"))
        .map(|i| (i.id.as_str(), i.token.trim()))
        .collect();
    let mut items = Vec::new();
    let mut actual_updated = 0usize;
    let mut unchanged = 0usize;
    let mut created = 0usize;

    for inst in after_instances
        .iter()
        .filter(|i| i.plugin_type.eq_ignore_ascii_case("pt"))
    {
        let sid = pt_extra_str(inst, "site_id");
        let name = if inst.name.trim().is_empty() {
            inst.id.clone()
        } else {
            inst.name.clone()
        };
        match before_map.get(inst.id.as_str()) {
            None => {
                created += 1;
                let cnt = inst.token.split(';').filter(|s| !s.trim().is_empty()).count();
                items.push(json!({
                    "site_id": sid,
                    "site_name": name,
                    "instance_id": inst.id,
                    "action": "created",
                    "cookie_count": cnt,
                    "message": format!("已自动创建站点实例（{cnt} 项 Cookie）"),
                }));
            }
            Some(&prev_tok) => {
                if inst.token.trim() != prev_tok {
                    actual_updated += 1;
                    let cnt = inst.token.split(';').filter(|s| !s.trim().is_empty()).count();
                    items.push(json!({
                        "site_id": sid,
                        "site_name": name,
                        "instance_id": inst.id,
                        "action": "updated",
                        "cookie_count": cnt,
                        "message": format!("已更新 {cnt} 项 Cookie"),
                    }));
                } else if report
                    .matched_sites
                    .iter()
                    .any(|m| m.eq_ignore_ascii_case(&sid) || m.eq_ignore_ascii_case(&inst.id))
                {
                    unchanged += 1;
                    let cnt = inst.token.split(';').filter(|s| !s.trim().is_empty()).count();
                    items.push(json!({
                        "site_id": sid,
                        "site_name": name,
                        "instance_id": inst.id,
                        "action": "unchanged",
                        "cookie_count": cnt,
                        "message": "Cookie 无变化",
                    }));
                }
            }
        }
    }

    let skipped = report.skipped_api_key + report.skipped_empty;
    let summary = format!(
        "更新 {actual_updated} 站、新建 {created} 站、无变化 {unchanged} 站、跳过 {skipped} 站"
    );
    json!({
        "source": source,
        "dry_run": dry_run,
        "synced_at": Utc::now().to_rfc3339(),
        "domains": payload.cookie_data.len(),
        "updated": actual_updated,
        "created": created,
        "unchanged": unchanged,
        "skipped": skipped,
        "skipped_api_key": report.skipped_api_key,
        "skipped_empty": report.skipped_empty,
        "matched_sites": report.matched_sites,
        "summary": summary,
        "items": items,
    })
}

async fn mark_pt_cookies_updated(state: &AppState, before: &[PluginInstanceConfig], after: &[PluginInstanceConfig]) {
    let before_map: HashMap<&str, &str> = before
        .iter()
        .filter(|i| i.plugin_type.eq_ignore_ascii_case("pt"))
        .map(|i| (i.id.as_str(), i.token.trim()))
        .collect();
    let now_iso = Utc::now().to_rfc3339();
    for inst in after
        .iter()
        .filter(|i| i.plugin_type.eq_ignore_ascii_case("pt"))
    {
        let changed = match before_map.get(inst.id.as_str()) {
            None => true,
            Some(&prev) => prev != inst.token.trim(),
        };
        if changed {
            let _ = state
                .store
                .put_user_preference(
                    "pt_cookie_updated",
                    &inst.id,
                    &json!({ "updated_at": now_iso }).to_string(),
                )
                .await;
        }
    }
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
    if cc_payload.cookie_data.is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "请至少提供一条站点 Cookie 同步记录",
        );
    }

    let before_instances = state.config.read().plugins.instances.clone();
    let mut next = state.config.read().clone();
    let auto_create = req_auto_create.unwrap_or(next.pt_cookie_sync.extension_auto_create);

    let report = sync_cookies_to_pt_instances(
        &mut next.plugins.instances,
        &cc_payload,
        auto_create,
        user_agent.as_deref(),
        None,
    );

    let after_instances = next.plugins.instances.clone();
    let summary = build_pt_cookie_sync_report_json(
        "extension",
        false,
        &before_instances,
        &after_instances,
        &report,
        &cc_payload,
    );
    let actual_changed = summary
        .get("updated")
        .and_then(Value::as_u64)
        .unwrap_or(0)
        + summary
            .get("created")
            .and_then(Value::as_u64)
            .unwrap_or(0)
        > 0;

    if actual_changed {
        if let Err(e) = state.persist_config(None, next) {
            return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
        }
        mark_pt_cookies_updated(&state, &before_instances, &after_instances).await;
    }

    *LAST_PT_COOKIE_SYNC.write() = Some(summary.clone());
    let _ = state
        .store
        .put_user_preference("pt_extension", "last_sync", &summary.to_string())
        .await;
    state.emit_topic_event("subscriptions", summary.clone());

    let updated = summary.get("updated").and_then(Value::as_u64).unwrap_or(0);
    let created = summary.get("created").and_then(Value::as_u64).unwrap_or(0);
    api_ok(json!({
        "synced": true,
        "updated": updated,
        "created": created,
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

fn mask_secret_preview(raw: &str) -> String {
    let s = raw.trim();
    if s.is_empty() {
        return String::new();
    }
    if s.len() <= 8 {
        return "****".to_owned();
    }
    format!("{}****{}", &s[..4], &s[s.len() - 4..])
}

fn build_pt_cookie_sync_config_view(cfg: &hexgate_core::HexgateConfig) -> Value {
    let sc = &cfg.pt_cookie_sync;
    let masked = cfg.masked_for_api().pt_cookie_sync;
    let last_sync = LAST_PT_COOKIE_SYNC.read().clone();
    json!({
        "cookiecloud_enabled": sc.cookiecloud_enabled,
        "cookiecloud_url": sc.cookiecloud_url,
        "cookiecloud_uuid": sc.cookiecloud_uuid,
        "cookiecloud_password": masked.cookiecloud_password,
        "cookiecloud_has_password": !sc.cookiecloud_password.trim().is_empty(),
        "cookiecloud_interval_min": sc.effective_cookiecloud_interval_min(),
        "cookiecloud_auto_create": sc.cookiecloud_auto_create,
        "cookiecloud_user_agent": sc.cookiecloud_user_agent,
        "extension_sync_token": masked.extension_sync_token,
        "extension_has_token": !sc.extension_sync_token.trim().is_empty(),
        "extension_token_preview": mask_secret_preview(&sc.extension_sync_token),
        "extension_auto_create": sc.extension_auto_create,
        "pt_search_mode": cfg.subscription.effective_pt_search_mode(),
        "pt_fallback_24h_enabled": cfg.subscription.pt_fallback_24h_enabled,
        "pt_verify_rss_metadata": cfg.subscription.effective_pt_verify_rss_metadata(),
        "feed_poll_interval_minutes": cfg.subscription.effective_feed_poll_interval_minutes(),
        "extension_endpoints": {
            "ping": "/api/pt/extension/ping",
            "sites": "/api/pt/extension/sites",
            "cookies": "/api/pt/extension/cookies",
        },
        "last_sync": last_sync,
    })
}

async fn get_pt_cookie_sync_config(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let cfg = state.config.read().clone();
    Json(json!({ "data": build_pt_cookie_sync_config_view(&cfg) }))
}

#[derive(Deserialize, Default)]
struct PutPtCookieSyncConfigReq {
    #[serde(default)]
    cookiecloud_enabled: Option<bool>,
    #[serde(default)]
    cookiecloud_url: Option<String>,
    #[serde(default)]
    cookiecloud_uuid: Option<String>,
    #[serde(default)]
    cookiecloud_password: Option<String>,
    #[serde(default)]
    cookiecloud_interval_min: Option<u64>,
    #[serde(default)]
    cookiecloud_auto_create: Option<bool>,
    #[serde(default)]
    cookiecloud_user_agent: Option<String>,
    #[serde(default)]
    extension_auto_create: Option<bool>,
    #[serde(default)]
    extension_sync_token: Option<String>,
    #[serde(default)]
    pt_search_mode: Option<String>,
    #[serde(default)]
    pt_fallback_24h_enabled: Option<bool>,
    #[serde(default)]
    pt_verify_rss_metadata: Option<bool>,
    #[serde(default)]
    feed_poll_interval_minutes: Option<u64>,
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
    let req: PutPtCookieSyncConfigReq = match serde_json::from_value(payload) {
        Ok(c) => c,
        Err(e) => {
            return api_err(
                StatusCode::BAD_REQUEST,
                format!("invalid pt_cookie_sync config: {e}"),
            );
        }
    };
    let mut next = state.config.read().clone();
    {
        let sc = &mut next.pt_cookie_sync;
        if let Some(v) = req.cookiecloud_enabled {
            sc.cookiecloud_enabled = v;
        }
        if let Some(v) = req.cookiecloud_url {
            sc.cookiecloud_url = v.trim().trim_end_matches('/').to_owned();
        }
        if let Some(v) = req.cookiecloud_uuid {
            sc.cookiecloud_uuid = v.trim().to_owned();
        }
        if let Some(v) = req.cookiecloud_password {
            let trimmed = v.trim();
            if !trimmed.is_empty() && trimmed != hexgate_core::config::MASKED_SECRET_SENTINEL {
                sc.cookiecloud_password = trimmed.to_owned();
            }
        }
        if let Some(v) = req.cookiecloud_interval_min {
            sc.cookiecloud_interval_min = v;
            sc.cookiecloud_interval_min = sc.effective_cookiecloud_interval_min();
        }
        if let Some(v) = req.cookiecloud_auto_create {
            sc.cookiecloud_auto_create = v;
        }
        if let Some(v) = req.cookiecloud_user_agent {
            sc.cookiecloud_user_agent = v.trim().to_owned();
        }
        if let Some(v) = req.extension_auto_create {
            sc.extension_auto_create = v;
        }
        if let Some(v) = req.extension_sync_token {
            let trimmed = v.trim();
            if !trimmed.is_empty() && trimmed != hexgate_core::config::MASKED_SECRET_SENTINEL {
                sc.extension_sync_token = trimmed.to_owned();
            }
        }
    }
    // Preserve all 4 PT strategy fields on `config.subscription` matching Go `putPTCookieSyncConfigHandler`.
    if let Some(mode) = req.pt_search_mode {
        next.subscription.pt_search_mode = match mode.trim().to_ascii_lowercase().as_str() {
            "initial_then_rss" => "initial_then_rss".to_owned(),
            "rss_only" => "rss_only".to_owned(),
            "always_active" => "always_active".to_owned(),
            _ => "initial_then_rss".to_owned(),
        };
    }
    if let Some(v) = req.pt_fallback_24h_enabled {
        next.subscription.pt_fallback_24h_enabled = v;
    }
    if let Some(v) = req.pt_verify_rss_metadata {
        next.subscription.pt_verify_rss_metadata = Some(v);
    }
    if let Some(iv) = req.feed_poll_interval_minutes
        && iv > 0
    {
        next.subscription.feed_poll_interval_minutes = iv.min(1440);
    }
    next.subscription.pt_cookie_sync = Some(next.pt_cookie_sync.clone());

    let view = build_pt_cookie_sync_config_view(&next);
    match state.persist_config(None, next) {
        Ok(rev) => api_ok(json!({
            "saved": true,
            "revision": rev,
            "message": "PT 同步与找种策略已保存",
            "data": view,
        })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct RunPtCookieSyncReq {
    #[serde(default)]
    dry_run: bool,
    #[serde(default)]
    auto_create: Option<bool>,
    #[serde(default, alias = "url")]
    cookiecloud_url: String,
    #[serde(default, alias = "uuid")]
    cookiecloud_uuid: String,
    #[serde(default, alias = "password")]
    cookiecloud_password: String,
    #[serde(default, alias = "user_agent")]
    cookiecloud_user_agent: String,
}

async fn run_pt_cookie_sync(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Option<Json<RunPtCookieSyncReq>>,
) -> Response {
    let req = body.map(|b| b.0).unwrap_or_default();
    let (sync_cfg, proxy) = {
        let cfg = state.config.read();
        (cfg.pt_cookie_sync.clone(), cfg.system.proxy.clone())
    };

    let cc_url = if !req.cookiecloud_url.trim().is_empty() {
        req.cookiecloud_url.trim().to_owned()
    } else {
        sync_cfg.cookiecloud_url.trim().to_owned()
    };
    let cc_uuid = if !req.cookiecloud_uuid.trim().is_empty() {
        req.cookiecloud_uuid.trim().to_owned()
    } else {
        sync_cfg.cookiecloud_uuid.trim().to_owned()
    };
    let cc_password = if !req.cookiecloud_password.trim().is_empty()
        && req.cookiecloud_password.trim() != hexgate_core::config::MASKED_SECRET_SENTINEL
    {
        req.cookiecloud_password.trim().to_owned()
    } else {
        sync_cfg.cookiecloud_password.trim().to_owned()
    };
    let ua_override = if !req.cookiecloud_user_agent.trim().is_empty() {
        Some(req.cookiecloud_user_agent.trim().to_owned())
    } else if !sync_cfg.cookiecloud_user_agent.trim().is_empty() {
        Some(sync_cfg.cookiecloud_user_agent.trim().to_owned())
    } else {
        None
    };
    let auto_create = req.auto_create.unwrap_or(sync_cfg.cookiecloud_auto_create);

    let payload = match fetch_cookiecloud(
        &cc_url,
        &cc_uuid,
        &cc_password,
        (!proxy.trim().is_empty()).then_some(proxy.as_str()),
    )
    .await
    {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    };

    let before_instances = state.config.read().plugins.instances.clone();
    let mut simulated = state.config.read().clone();
    let report = sync_cookies_to_pt_instances(
        &mut simulated.plugins.instances,
        &payload,
        auto_create,
        ua_override.as_deref(),
        None,
    );

    let after_instances = simulated.plugins.instances.clone();
    let summary = build_pt_cookie_sync_report_json(
        "cookiecloud",
        req.dry_run,
        &before_instances,
        &after_instances,
        &report,
        &payload,
    );
    let actual_changed = summary
        .get("updated")
        .and_then(Value::as_u64)
        .unwrap_or(0)
        + summary
            .get("created")
            .and_then(Value::as_u64)
            .unwrap_or(0)
        > 0;

    // Strictly honor `dry_run: true` as preview: NEVER mutate or persist `config.yaml`!
    if !req.dry_run {
        if actual_changed {
            if let Err(e) = state.persist_config(None, simulated) {
                return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
            }
            mark_pt_cookies_updated(&state, &before_instances, &after_instances).await;
        }
        *LAST_PT_COOKIE_SYNC.write() = Some(summary.clone());
        let _ = state
            .store
            .put_user_preference("pt_cookie_sync", "last_run", &summary.to_string())
            .await;
    }

    let domain_count = payload.cookie_data.len();
    let updated = summary.get("updated").and_then(Value::as_u64).unwrap_or(0);
    let created = summary.get("created").and_then(Value::as_u64).unwrap_or(0);
    api_ok(json!({
        "synced": !req.dry_run,
        "dry_run": req.dry_run,
        "domains": domain_count,
        "update_time": payload.update_time,
        "updated": updated,
        "created": created,
        "updated_instances": report.matched_sites,
        "report": report,
        "data": summary,
    }))
}

async fn rotate_pt_ext_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let tok = format!("hgpt_{}", Uuid::new_v4().simple());
    let mut next = state.config.read().clone();
    next.pt_cookie_sync.extension_sync_token = tok.clone();
    next.subscription.pt_cookie_sync = Some(next.pt_cookie_sync.clone());
    match state.persist_config(None, next) {
        Ok(_) => {
            let preview = mask_secret_preview(&tok);
            api_ok(json!({
                "token": tok,
                "token_preview": preview,
                "data": { "token": tok, "token_preview": preview },
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn revoke_pt_ext_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let mut next = state.config.read().clone();
    next.pt_cookie_sync.extension_sync_token.clear();
    next.subscription.pt_cookie_sync = Some(next.pt_cookie_sync.clone());
    match state.persist_config(None, next) {
        Ok(_) => api_ok(json!({
            "revoked": true,
            "message": "浏览器扩展同步令牌已吊销",
        })),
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

fn normalize_downloader_task_json(t: &hexgate_sources::downloaders::DownloaderTask) -> Value {
    let mut val = serde_json::to_value(t).unwrap_or_else(|_| json!({}));
    if let Some(obj) = val.as_object_mut() {
        let info_hash = if !t.info_hash.trim().is_empty() {
            t.info_hash.clone()
        } else {
            t.hash.clone()
        };
        obj.insert("info_hash".into(), json!(info_hash));
        if t.download_speed == 0 && t.dlspeed > 0 {
            obj.insert("download_speed".into(), json!(t.dlspeed));
        }
        if t.upload_speed == 0 && t.upspeed > 0 {
            obj.insert("upload_speed".into(), json!(t.upspeed));
        }
        if t.downloaded_bytes == 0 && t.downloaded > 0 {
            obj.insert("downloaded_bytes".into(), json!(t.downloaded));
        }
    }
    val
}

fn resolve_downloader_name(state: &AppState, dl_id: &str) -> String {
    state
        .config
        .read()
        .plugins
        .instances
        .iter()
        .find(|i| i.id.eq_ignore_ascii_case(dl_id))
        .map(|i| {
            if i.name.trim().is_empty() {
                i.id.clone()
            } else {
                i.name.trim().to_owned()
            }
        })
        .unwrap_or_else(|| dl_id.to_owned())
}

async fn list_all_downloader_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DownloaderTasksQuery>,
) -> Response {
    let mut tasks_out = Vec::new();
    let mut warnings = Vec::new();
    let mut errors = Vec::new();
    let downloaders: Vec<_> = state
        .downloaders
        .iter()
        .map(|e| (e.key().clone(), e.value().clone()))
        .collect();
    let target_filter = q.downloader_id.trim();
    for (dl_id, dl) in downloaders {
        let dl_name = resolve_downloader_name(&state, &dl_id);
        if !target_filter.is_empty()
            && !dl_id.eq_ignore_ascii_case(target_filter)
            && !dl_name.eq_ignore_ascii_case(target_filter)
        {
            continue;
        }
        match dl.list_tasks().await {
            Ok(list) => {
                for t in list {
                    if !matches_task_filter(&t, &q) {
                        continue;
                    }
                    let task_val = normalize_downloader_task_json(&t);
                    tasks_out.push(json!({
                        "downloader_id": dl_id,
                        "downloader_name": dl_name,
                        "downloader_kind": dl.kind(),
                        "task": task_val,
                    }));
                }
            }
            Err(e) => {
                warnings.push(format!("{dl_name}: {e}"));
                errors.push(json!({ "downloader_id": dl_id, "error": e.to_string() }));
            }
        }
    }
    api_ok(json!({
        "tasks": tasks_out,
        "items": tasks_out,
        "warnings": warnings,
        "errors": errors,
        "data": { "tasks": tasks_out, "warnings": warnings, "errors": errors },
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
            let filtered: Vec<Value> = list
                .iter()
                .filter(|t| matches_task_filter(t, &q))
                .map(normalize_downloader_task_json)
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
            "download_bps": applied.download_bps,
            "upload_bps": applied.upload_bps,
            "dl_limit": applied.download_bps.unwrap_or(0),
            "up_limit": applied.upload_bps.unwrap_or(0),
            "alt_speed": applied.alt_speed,
            "max_active_downloads": applied.max_active_downloads,
            "max_active_uploads": applied.max_active_uploads,
            "max_active_torrents": applied.max_active_torrents,
            "data": applied,
        })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct DetectPathReq {
    #[serde(default, alias = "instance_id", alias = "id")]
    downloader_id: String,
    #[serde(default, rename = "type", alias = "plugin_type", alias = "kind")]
    plugin_type: String,
    #[serde(default)]
    name: String,
    #[serde(default)]
    base_url: String,
    #[serde(default)]
    username: String,
    #[serde(default)]
    password: String,
    #[serde(default)]
    insecure_tls: bool,
    #[serde(default)]
    extra: BTreeMap<String, Value>,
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
    #[serde(default)]
    auto_save: bool,
}

fn json_extra_str(map: &BTreeMap<String, Value>, key: &str) -> String {
    map.get(key)
        .and_then(|v| {
            v.as_str()
                .map(str::to_owned)
                .or_else(|| v.as_i64().map(|n| n.to_string()))
        })
        .unwrap_or_default()
        .trim()
        .to_owned()
}

#[allow(clippy::too_many_arguments)]
fn build_ephemeral_downloader_client(
    id: &str,
    plugin_type: &str,
    base_url: &str,
    username: &str,
    password: &str,
    default_save_path: String,
    default_category: String,
    insecure_tls: bool,
) -> Result<Arc<dyn DownloaderClient>, String> {
    let kind = plugin_type.trim().to_ascii_lowercase();
    match kind.as_str() {
        "qbittorrent" | "qb" => Ok(Arc::new(
            QBittorrentClient::new(id, base_url, username, password).with_defaults(
                default_save_path,
                default_category,
                insecure_tls,
            ),
        )),
        "transmission" | "tr" => Ok(Arc::new(
            TransmissionClient::new(id, base_url, username, password)
                .with_defaults(default_save_path, insecure_tls),
        )),
        "" => Err("下载器类型不能为空".to_owned()),
        other => Err(format!("不支持的下载器类型: {other}")),
    }
}

fn persist_learned_downloader_path_mapping(
    state: &AppState,
    downloader_id: &str,
    remote_prefix: &str,
    local_prefix: &str,
    same_path: bool,
) -> Result<bool, String> {
    let dl_id = downloader_id.trim();
    let rp = remote_prefix.trim().trim_end_matches('/');
    let lp = local_prefix.trim().trim_end_matches('/');
    if rp.is_empty() || (lp.is_empty() && !same_path) {
        return Ok(false);
    }
    let effective_lp = if lp.is_empty() { rp } else { lp };
    let mut next = state.config.read().clone();
    let mut updated_instance = false;

    if !dl_id.is_empty() {
        for inst in &mut next.plugins.instances {
            let is_dl = inst.normalized_category() == "downloader"
                || matches!(
                    inst.plugin_type.trim().to_ascii_lowercase().as_str(),
                    "qbittorrent" | "qb" | "transmission" | "tr"
                );
            if !is_dl {
                continue;
            }
            if !inst.id.trim().eq_ignore_ascii_case(dl_id)
                && !inst.name.trim().eq_ignore_ascii_case(dl_id)
            {
                continue;
            }
            let cur_remote = pt_extra_str(inst, "default_save_path")
                .trim_end_matches('/')
                .to_owned();
            if cur_remote.is_empty() || cur_remote.eq_ignore_ascii_case(rp) {
                if cur_remote.is_empty() {
                    inst.extra.insert(
                        "default_save_path".into(),
                        serde_yaml_ng::Value::String(rp.to_owned()),
                    );
                }
                if same_path || effective_lp.eq_ignore_ascii_case(rp) {
                    inst.extra.remove("local_save_path");
                } else {
                    inst.extra.insert(
                        "local_save_path".into(),
                        serde_yaml_ng::Value::String(effective_lp.to_owned()),
                    );
                }
                updated_instance = true;
            }
            break;
        }
    }

    if !updated_instance {
        let mut found = false;
        for m in &mut next.subscription.downloader_path_mappings {
            if m.downloader_id.trim().eq_ignore_ascii_case(dl_id)
                && m.remote_prefix
                    .trim()
                    .trim_end_matches('/')
                    .eq_ignore_ascii_case(rp)
            {
                m.local_prefix = effective_lp.to_owned();
                found = true;
                break;
            }
        }
        if !found {
            next.subscription
                .downloader_path_mappings
                .push(DownloaderPathMapping {
                    downloader_id: dl_id.to_owned(),
                    remote_prefix: rp.to_owned(),
                    local_prefix: effective_lp.to_owned(),
                    extra: BTreeMap::new(),
                });
        }
    }

    state
        .persist_config(None, next)
        .map_err(|e| e.to_string())?;
    Ok(true)
}

async fn downloader_detect_path_body(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<DetectPathReq>,
) -> Response {
    let id = req.downloader_id.trim().to_owned();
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

async fn run_detect_path(state: AppState, mut target_id: String, req: DetectPathReq) -> Response {
    let cfg = state.config.read().clone();
    let saved_inst = if !target_id.is_empty() {
        cfg.plugins
            .instances
            .iter()
            .find(|inst| {
                (inst.normalized_category() == "downloader"
                    || matches!(
                        inst.plugin_type.trim().to_ascii_lowercase().as_str(),
                        "qbittorrent" | "qb" | "transmission" | "tr"
                    ))
                    && (inst.id.trim().eq_ignore_ascii_case(&target_id)
                        || inst.name.trim().eq_ignore_ascii_case(&target_id))
            })
            .cloned()
    } else {
        None
    };
    if let Some(ref inst) = saved_inst {
        target_id = inst.id.clone();
    }

    let mut remote_save_path = req.remote_save_path.trim().to_owned();
    let mut hint_local_dirs = req.hint_local_dirs.clone();
    if remote_save_path.is_empty() {
        let s = json_extra_str(&req.extra, "default_save_path");
        if !s.is_empty() {
            remote_save_path = s;
        }
    }
    let draft_local = json_extra_str(&req.extra, "local_save_path");
    if !draft_local.is_empty() && !hint_local_dirs.contains(&draft_local) {
        hint_local_dirs.push(draft_local);
    }
    if let Some(ref inst) = saved_inst {
        if remote_save_path.is_empty() {
            let s = pt_extra_str(inst, "default_save_path");
            if !s.is_empty() {
                remote_save_path = s;
            }
        }
        let saved_local = pt_extra_str(inst, "local_save_path");
        if !saved_local.is_empty() && !hint_local_dirs.contains(&saved_local) {
            hint_local_dirs.push(saved_local);
        }
    }

    let mut exclude_paths = req.exclude_paths.clone();
    let data_dir_str = state.data_dir().to_string_lossy().into_owned();
    if !data_dir_str.is_empty() && !exclude_paths.contains(&data_dir_str) {
        exclude_paths.push(data_dir_str);
    }
    for st in &cfg.strm.tasks {
        let d = st.output_dir.trim();
        if !d.is_empty() && !exclude_paths.iter().any(|p| p == d) {
            exclude_paths.push(d.to_owned());
        }
    }

    // Build ephemeral client when caller passes an unsaved draft `base_url`,
    // otherwise resolve the registered or configured downloader instance.
    let dl: Arc<dyn DownloaderClient> = if !req.base_url.trim().is_empty() {
        let plugin_type = if !req.plugin_type.trim().is_empty() {
            req.plugin_type.trim().to_owned()
        } else if let Some(ref inst) = saved_inst {
            inst.plugin_type.clone()
        } else {
            String::new()
        };
        let password = if req.password.is_empty()
            || req.password == hexgate_core::config::MASKED_SECRET_SENTINEL
        {
            saved_inst
                .as_ref()
                .map(|i| i.password.clone())
                .unwrap_or_default()
        } else {
            req.password.clone()
        };
        let default_cat = {
            let c = json_extra_str(&req.extra, "default_category");
            if !c.is_empty() {
                c
            } else {
                saved_inst
                    .as_ref()
                    .map(|i| pt_extra_str(i, "default_category"))
                    .unwrap_or_default()
            }
        };
        let ephemeral_id = if !target_id.is_empty() {
            target_id.as_str()
        } else if !req.name.trim().is_empty() {
            req.name.trim()
        } else {
            "draft-downloader"
        };
        match build_ephemeral_downloader_client(
            ephemeral_id,
            &plugin_type,
            req.base_url.trim(),
            req.username.trim(),
            &password,
            remote_save_path.clone(),
            default_cat,
            req.insecure_tls,
        ) {
            Ok(client) => client,
            Err(msg) => return api_err(StatusCode::BAD_REQUEST, msg),
        }
    } else if let Some(registered) = (!target_id.is_empty())
        .then(|| state.downloaders.get(&target_id).map(|e| e.value().clone()))
        .flatten()
    {
        registered
    } else if let Some(ref inst) = saved_inst {
        if inst.base_url.trim().is_empty() {
            return api_err(StatusCode::BAD_REQUEST, "下载器连接地址未配置");
        }
        match build_ephemeral_downloader_client(
            &inst.id,
            &inst.plugin_type,
            inst.base_url.trim(),
            inst.username.trim(),
            &inst.password,
            remote_save_path.clone(),
            pt_extra_str(inst, "default_category"),
            inst.insecure_tls,
        ) {
            Ok(client) => client,
            Err(msg) => return api_err(StatusCode::BAD_REQUEST, msg),
        }
    } else if target_id.is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "请提供下载器连接地址或有效的 instance_id",
        );
    } else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("downloader not found: {target_id}"),
        );
    };

    let opts = PathDetectOptions {
        remote_save_path,
        hint_local_dirs,
        mount_roots: req.mount_roots,
        exclude_paths,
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
        Ok(res) => {
            let mut saved = false;
            if req.auto_save
                && res.detected
                && !target_id.is_empty()
                && let Ok(ok) = persist_learned_downloader_path_mapping(
                    &state,
                    &target_id,
                    &res.remote_save_path,
                    &res.local_save_path,
                    res.same_path,
                )
            {
                saved = ok;
            }
            api_ok(json!({
                "ok": true,
                "id": target_id,
                "saved": saved,
                "data": res,
                "result": res,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, format!("路径自动检测失败: {e}")),
    }
}

#[derive(Deserialize, Default)]
struct AddTorrentJsonReq {
    #[serde(default, alias = "instance_id")]
    downloader_id: String,
    #[serde(default)]
    #[allow(dead_code)]
    kind: String,
    #[serde(default, alias = "magnet")]
    url: String,
    #[serde(default, alias = "urls")]
    magnets: Vec<String>,
    #[serde(default)]
    payload_token: String,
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

fn redeem_submitted_url(state: &AppState, raw: &str) -> Result<String, String> {
    let trimmed = raw.trim();
    if trimmed.starts_with("hexgate-payload://") {
        state
            .resolve_payload_token(trimmed)
            .ok_or_else(|| "PT 下载令牌已过期或无效，请重新搜索获取".to_owned())
    } else {
        Ok(trimmed.to_owned())
    }
}

fn clean_opt_nonempty(v: Option<String>) -> Option<String> {
    v.and_then(|s| {
        let t = s.trim();
        (!t.is_empty()).then(|| t.to_owned())
    })
}

fn clean_opt_positive(v: Option<i64>) -> Option<i64> {
    v.filter(|&n| n > 0)
}

async fn downloader_submit_body(
    _auth: AdminAuth,
    State(state): State<AppState>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let parsed_id = serde_json::from_slice::<Value>(&body)
        .ok()
        .and_then(|v| {
            v.get("downloader_id")
                .or_else(|| v.get("instance_id"))
                .and_then(Value::as_str)
                .map(|s| s.trim().to_owned())
        })
        .filter(|s| !s.is_empty());

    let id = match parsed_id {
        Some(id) => id,
        None => {
            let def = state
                .config
                .read()
                .subscription
                .default_downloader_id
                .trim()
                .to_owned();
            if !def.is_empty() && state.downloaders.contains_key(&def) {
                def
            } else if let Some(first) = state.downloaders.iter().next() {
                first.key().clone()
            } else {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    "downloader_id is required (no active downloader configured)",
                );
            }
        }
    };
    downloader_add_torrent_inner(state, id, headers, body).await
}

/// Add a torrent via either `multipart/form-data` (`.torrent` binary file upload) or
/// `application/json` (base64 `.torrent` payload, batch `magnets`, single `url`/`magnet`,
/// or `hexgate-payload://` PT payload token).
async fn downloader_add_torrent(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    downloader_add_torrent_inner(state, id, headers, body).await
}

async fn downloader_add_torrent_inner(
    state: AppState,
    id: String,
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

    let (torrent_bytes, urls_raw, is_batch, opts) = if content_type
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
            save_path: clean_opt_nonempty(fields.get("save_path").cloned()),
            category: clean_opt_nonempty(fields.get("category").cloned()),
            tags,
            paused,
            content_layout: clean_opt_nonempty(fields.get("content_layout").cloned()),
            auto_tmm,
            upload_limit: clean_opt_positive(
                fields.get("upload_limit").and_then(|s| s.parse().ok()),
            ),
            download_limit: clean_opt_positive(
                fields.get("download_limit").and_then(|s| s.parse().ok()),
            ),
        };
        let mut urls = Vec::new();
        if let Some(u) = fields
            .get("url")
            .or_else(|| fields.get("magnet"))
            .map(|s| s.trim())
            .filter(|s| !s.is_empty())
        {
            urls.push(u.to_owned());
        }
        if let Some(ptok) = fields
            .get("payload_token")
            .map(|s| s.trim())
            .filter(|s| !s.is_empty())
        {
            if ptok.starts_with("hexgate-payload://") {
                urls.push(ptok.to_owned());
            } else {
                urls.push(format!("hexgate-payload://{ptok}"));
            }
        }
        (file_bytes, urls, false, opts)
    } else {
        let req: AddTorrentJsonReq = match serde_json::from_slice(&body) {
            Ok(r) => r,
            Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid JSON: {e}")),
        };
        let _ = &req.downloader_id;
        let decoded = if !req.torrent_base64.trim().is_empty() {
            match decode_base64_bytes(req.torrent_base64.trim()) {
                Ok(b) => Some(b),
                Err(msg) => return api_err(StatusCode::BAD_REQUEST, msg),
            }
        } else {
            None
        };
        let opts = AddTorrentOptions {
            save_path: clean_opt_nonempty(req.save_path),
            category: clean_opt_nonempty(req.category),
            tags: req.tags,
            paused: req.paused,
            content_layout: clean_opt_nonempty(req.content_layout),
            auto_tmm: req.auto_tmm,
            upload_limit: clean_opt_positive(req.upload_limit),
            download_limit: clean_opt_positive(req.download_limit),
        };
        let has_batch_magnets = !req.magnets.is_empty();
        let mut urls = Vec::new();
        for m in req.magnets {
            let t = m.trim();
            if !t.is_empty() {
                urls.push(t.to_owned());
            }
        }
        if !req.url.trim().is_empty() {
            urls.push(req.url.trim().to_owned());
        }
        if !req.payload_token.trim().is_empty() {
            let ptok = req.payload_token.trim();
            if ptok.starts_with("hexgate-payload://") {
                urls.push(ptok.to_owned());
            } else {
                urls.push(format!("hexgate-payload://{ptok}"));
            }
        }
        (decoded, urls, has_batch_magnets, opts)
    };

    if let Some(bytes) = torrent_bytes {
        return match dl.add_torrent_bytes(&bytes, &opts).await {
            Ok(res) => api_ok(json!({
                "ok": true,
                "submitted": 1,
                "id": id,
                "info_hash": res.info_hash,
                "name": res.name,
                "already_exists": res.already_exists,
                "result": res,
                "data": res,
            })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        };
    }

    if urls_raw.is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "either torrent file/torrent_base64 or url/magnet/magnets is required",
        );
    }

    // Batch mode when `magnets` array (or multiple URLs) was supplied
    if is_batch || urls_raw.len() > 1 {
        let mut results = Vec::with_capacity(urls_raw.len());
        let mut errors = Vec::new();
        for raw in urls_raw {
            let resolved = match redeem_submitted_url(&state, &raw) {
                Ok(u) => u,
                Err(msg) => {
                    errors.push(msg);
                    continue;
                }
            };
            match dl.add_url_with_options(&resolved, &opts).await {
                Ok(res) => results.push(res),
                Err(e) => errors.push(e.to_string()),
            }
        }
        if results.is_empty() && !errors.is_empty() {
            return (
                StatusCode::BAD_REQUEST,
                Json(json!({ "error": errors[0], "errors": errors })),
            )
                .into_response();
        }
        let first = results.first().cloned();
        return api_ok(json!({
            "ok": true,
            "submitted": results.len(),
            "id": id,
            "info_hash": first.as_ref().map(|r| r.info_hash.as_str()).unwrap_or(""),
            "name": first.as_ref().map(|r| r.name.as_str()).unwrap_or(""),
            "result": first,
            "results": results,
            "errors": errors,
            "data": results,
        }));
    }

    // Single URL / magnet / hexgate-payload:// token submission
    let resolved = match redeem_submitted_url(&state, &urls_raw[0]) {
        Ok(u) => u,
        Err(msg) => return api_err(StatusCode::BAD_REQUEST, msg),
    };
    match dl.add_url_with_options(&resolved, &opts).await {
        Ok(res) => api_ok(json!({
            "ok": true,
            "submitted": 1,
            "id": id,
            "info_hash": res.info_hash,
            "name": res.name,
            "already_exists": res.already_exists,
            "result": res,
            "data": res,
        })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct TaskDetailQuery {
    #[serde(default, alias = "files")]
    include_files: Option<String>,
    #[serde(default, alias = "trackers")]
    include_trackers: Option<String>,
    #[serde(default, alias = "peers")]
    include_peers: Option<String>,
}

fn parse_query_bool(raw: &Option<String>, default: bool) -> bool {
    match raw.as_deref().map(str::trim) {
        Some(v) if !v.is_empty() => !matches!(
            v.to_ascii_lowercase().as_str(),
            "0" | "false" | "no" | "off"
        ),
        _ => default,
    }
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
    let inc_files = parse_query_bool(&q.include_files, true);
    let inc_trackers = parse_query_bool(&q.include_trackers, true);
    let inc_peers = parse_query_bool(&q.include_peers, true);
    match dl
        .get_task_detail(&hash, inc_files, inc_trackers, inc_peers)
        .await
    {
        Ok(Some(task)) => {
            let norm = normalize_downloader_task_json(&task);
            api_ok(json!({ "id": id, "task": norm, "data": norm }))
        }
        Ok(None) => api_err(
            StatusCode::NOT_FOUND,
            format!("task not found: {hash}"),
        ),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct HashQuery {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
}

fn normalize_request_hashes(single_body: &str, single_query: &str, list: &[String]) -> Vec<String> {
    let mut seen = HashSet::with_capacity(list.len() + 2);
    let mut out = Vec::with_capacity(list.len() + 2);
    let mut add = |raw: &str| {
        let h = raw.trim().to_ascii_lowercase();
        if !h.is_empty() && seen.insert(h.clone()) {
            out.push(h);
        }
    };
    add(single_body);
    add(single_query);
    for item in list {
        add(item);
    }
    out
}

#[derive(Deserialize, Default)]
struct DownloaderHashesReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
    hashes: Vec<String>,
    #[serde(default)]
    delete_files: bool,
}

async fn downloader_pause_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.pause(&hashes).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "paused": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_resume_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.resume(&hashes).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "resumed": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_delete_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.delete(&hashes, req.delete_files).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "deleted": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_recheck_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.recheck(&hashes).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "rechecked": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn downloader_reannounce_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderHashesReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.reannounce(&hashes).await {
        Ok(()) => {
            api_ok(json!({ "ok": true, "count": hashes.len(), "reannounced": hashes.len() }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderMoveReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
    hashes: Vec<String>,
    #[serde(alias = "location")]
    save_path: String,
}

async fn downloader_move_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderMoveReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    if req.save_path.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "save_path is required");
    }
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.move_location(&hashes, req.save_path.trim()).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "moved": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderFilesReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default, alias = "file_indices", alias = "indices")]
    selected_indices: Vec<usize>,
}

async fn downloader_set_files_body(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderFilesReq>,
) -> Response {
    let hash = if !req.info_hash.trim().is_empty() {
        req.info_hash.trim().to_owned()
    } else {
        q.info_hash.trim().to_owned()
    };
    if hash.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash is required");
    }
    set_files_impl(state, id, hash, req.selected_indices).await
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
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
    hashes: Vec<String>,
    #[serde(default)]
    category: String,
}

async fn downloader_set_category(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderCategoryReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.set_category(&hashes, req.category.trim()).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "updated": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderTagsReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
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
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderTagsReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.update_tags(&hashes, &req.tags, req.mode).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "updated": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderTaskLimitsReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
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
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderTaskLimitsReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    let limits = DownloaderTaskLimits {
        download_bps: req.download_bps.map(|v| v.max(0)),
        upload_bps: req.upload_bps.map(|v| v.max(0)),
    };
    match dl.set_task_limits(&hashes, &limits).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "updated": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderTaskOptionsReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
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
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderTaskOptionsReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    let opts = DownloaderTaskOptions {
        force_start: req.force_start,
        sequential_download: req.sequential_download,
        first_last_piece_prio: req.first_last_piece_prio,
        super_seeding: req.super_seeding,
        auto_tmm: req.auto_tmm,
    };
    match dl.set_task_options(&hashes, &opts).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "updated": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderQueueReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
    hashes: Vec<String>,
    action: DownloaderQueueAction,
}

async fn downloader_queue_action(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderQueueReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    match dl.queue_action(&hashes, req.action).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "updated": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderShareLimitsReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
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
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderShareLimitsReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    if hashes.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash or hashes is required");
    }
    let limits = DownloaderShareLimits {
        ratio_limit: req.ratio_limit,
        seeding_time_limit_min: req.seeding_time_limit_min,
    };
    match dl.set_share_limits(&hashes, &limits).await {
        Ok(()) => api_ok(json!({ "ok": true, "count": hashes.len(), "updated": hashes.len() })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DownloaderManageTrackersReq {
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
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
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderManageTrackersReq>,
) -> Response {
    let hash = if !req.info_hash.trim().is_empty() {
        req.info_hash.trim().to_owned()
    } else {
        q.info_hash.trim().to_owned()
    };
    if hash.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "info_hash is required");
    }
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
    #[serde(default, alias = "hash", alias = "id")]
    info_hash: String,
    #[serde(default)]
    hashes: Vec<String>,
    find: String,
    replace: String,
}

async fn downloader_replace_trackers(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
    Query(q): Query<HashQuery>,
    Json(req): Json<DownloaderReplaceTrackersReq>,
) -> Response {
    let Some(dl) = state.downloaders.get(&id).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, format!("downloader not found: {id}"));
    };
    if req.find.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "find pattern is required");
    }
    let hashes = normalize_request_hashes(&req.info_hash, &q.info_hash, &req.hashes);
    match dl.replace_trackers(&hashes, &req.find, &req.replace).await {
        Ok(res) => api_ok(json!({
            "ok": true,
            "matched_tasks": res.matched_tasks,
            "updated_trackers": res.updated_trackers,
            "updated_tracks": res.updated_trackers,
            "skipped_tasks": res.skipped_tasks,
            "data": res,
            "result": res,
        })),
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
