//! Full Axum 0.8 REST API router, native 302 playback engine, OpenAPI/MCP, and static SPA hosting.
//!
//! Modularized cleanly across 7 cohesive domain routers matching Go `internal/server/router.go`:
//! - `auth_sys`: Auth, session, SSE events, user preferences, dashboard, config, logs, system & shortcuts
//! - `p115_strm`: 302 engine, 115 Cookie/OpenAPI, accounts, direct cache, tasks, STRM & upload queue
//! - `organizer_sub`: Organizer, episode plans, media pipelines, link inspect, subscriptions, sources & downloaders
//! - `files_storage`: Storages, multi-driver file manager, share transfers & delayed pending deletions
//! - `emby_segments`: Emby/Lux monitor, risk events, users/expiry/groups, invites & media segments
//! - `economy_pay`: User portal economy (`/api/my/*`), admin points, public & admin payment
//! - `hexpool_pt_mcp`: HexPool collaborative assist, PT custom adapters & extension sync, OpenAPI & MCP

mod auth_sys;
mod economy_pay;
pub(crate) mod emby_segments;
mod files_storage;
mod hexpool_pt_mcp;
pub(crate) mod organizer_sub;
mod p115_strm;
mod plugins;

use std::path::PathBuf;

use axum::http::StatusCode;
use axum::response::{IntoResponse, Response};
use axum::{Json, Router};
use serde_json::json;
use tower_http::cors::{Any, CorsLayer};
use tower_http::services::{ServeDir, ServeFile};
use tower_http::trace::TraceLayer;

use crate::state::AppState;

pub(crate) fn api_err(status: StatusCode, msg: impl Into<String>) -> Response {
    (status, Json(json!({ "error": msg.into() }))).into_response()
}

/// Verify an external webhook/automation API key (`system.webhook_api_key`) in constant time,
/// or accept a valid Admin JWT bearer token. Fails closed (503) if `webhook_api_key` is unconfigured
/// and no valid Admin JWT was presented.
pub(crate) fn verify_webhook_or_admin(
    state: &AppState,
    headers: &axum::http::HeaderMap,
    query_key: Option<&str>,
) -> Result<(), Response> {
    if let Some(bearer) = crate::auth::extract_bearer_header(headers)
        && let Ok(claims) = crate::auth::decode_token(&state.jwt_secret(), &bearer)
        && claims.role == "admin"
    {
        return Ok(());
    }

    let expected = state.config.read().system.webhook_api_key.trim().to_owned();
    if expected.is_empty() {
        return Err(api_err(
            StatusCode::SERVICE_UNAVAILABLE,
            "webhook_api_key is not configured",
        ));
    }

    let presented = headers
        .get("x-api-key")
        .or_else(|| headers.get("x-webhook-key"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .or_else(|| crate::auth::extract_bearer_header(headers))
        .or_else(|| {
            query_key
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(str::to_owned)
        });

    match presented {
        Some(k) if crate::auth::constant_time_eq(k.as_bytes(), expected.as_bytes()) => Ok(()),
        _ => Err(api_err(StatusCode::UNAUTHORIZED, "invalid or missing API key")),
    }
}

/// Load a JSON-stored integration token from `user_preferences(scope, key)` (`{"token":"..."}`).
pub(crate) async fn load_stored_token(
    state: &AppState,
    scope: &str,
    key: &str,
) -> Result<Option<String>, Response> {
    match state.store.get_user_preference(scope, key).await {
        Ok(Some(row)) => {
            let parsed: serde_json::Value =
                serde_json::from_str(&row.value_json).unwrap_or(serde_json::Value::Null);
            let tok = parsed
                .get("token")
                .and_then(|v| v.as_str())
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(str::to_owned);
            Ok(tok)
        }
        Ok(None) => Ok(None),
        Err(e) => Err(api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string())),
    }
}

async fn api_not_found() -> Response {
    api_err(StatusCode::NOT_FOUND, "api route not found")
}

/// Detect the pre-built frontend SPA directory (env `HEXGATE_WEB_DIST` or standard relative paths).
fn detect_web_dist_dir() -> Option<PathBuf> {
    if let Ok(env_dir) = std::env::var("HEXGATE_WEB_DIST") {
        let p = PathBuf::from(env_dir);
        if p.join("index.html").is_file() {
            return Some(p);
        }
    }
    let candidates = [
        PathBuf::from("frontend/dist"),
        PathBuf::from("../frontend/dist"),
        PathBuf::from("/app/frontend/dist"),
        PathBuf::from("web/dist"),
        PathBuf::from("../web/dist"),
        PathBuf::from("data/web/dist"),
    ];
    candidates
        .into_iter()
        .find(|c| c.join("index.html").is_file())
}

/// Resolve and ensure the user avatar directory (`HEXGATE_AVATARS_DIR` or `<config_dir>/avatars`).
fn ensure_avatars_dir(state: &AppState) -> PathBuf {
    if let Ok(env_dir) = std::env::var("HEXGATE_AVATARS_DIR")
        && !env_dir.trim().is_empty()
    {
        let p = PathBuf::from(env_dir.trim());
        let _ = std::fs::create_dir_all(&p);
        return p;
    }
    let legacy = PathBuf::from("data/uploads/avatars");
    if legacy.is_dir() {
        return legacy;
    }
    let dir = state
        .config_path
        .parent()
        .filter(|p| !p.as_os_str().is_empty())
        .map(|p| p.join("avatars"))
        .unwrap_or_else(|| PathBuf::from("data/avatars"));
    let _ = std::fs::create_dir_all(&dir);
    dir
}

/// Build the full Hexgate Axum router with automatic frontend SPA discovery.
pub fn build_router(state: AppState) -> Router {
    build_router_with_spa_dir(state, detect_web_dist_dir())
}

/// Build the full Hexgate Axum router with an explicit optional frontend SPA static directory.
///
/// When `spa_dir` contains `index.html`, non-API routes serve static assets and fall back to
/// `index.html` for client-side React Router navigation.
pub fn build_router_with_spa_dir(state: AppState, spa_dir: Option<PathBuf>) -> Router {
    let mut router = Router::new()
        .merge(auth_sys::routes())
        .merge(p115_strm::routes())
        .merge(organizer_sub::routes())
        .merge(files_storage::routes())
        .merge(emby_segments::routes())
        .merge(economy_pay::routes())
        .merge(hexpool_pt_mcp::routes())
        .merge(plugins::routes());

    let avatars_dir = ensure_avatars_dir(&state);
    router = router.nest_service("/uploads/avatars", ServeDir::new(avatars_dir));

    if let Some(dir) = spa_dir {
        let index_html = dir.join("index.html");
        if index_html.is_file() {
            // Never let unmatched /api/* endpoints silently fall back to SPA 200 index.html
            router = router
                .route("/api/{*rest}", axum::routing::any(api_not_found))
                .fallback_service(ServeDir::new(&dir).fallback(ServeFile::new(index_html)));
        }
    }

    router
        .layer(axum::extract::DefaultBodyLimit::max(16 * 1024 * 1024))
        .layer(
            CorsLayer::new()
                .allow_origin(Any)
                .allow_methods(Any)
                .allow_headers(Any),
        )
        .layer(TraceLayer::new_for_http())
        .with_state(state)
}
