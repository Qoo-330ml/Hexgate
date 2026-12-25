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
mod emby_segments;
mod files_storage;
mod hexpool_pt_mcp;
pub(crate) mod organizer_sub;
mod p115_strm;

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
        PathBuf::from("web/dist"),
        PathBuf::from("../web/dist"),
        PathBuf::from("data/web/dist"),
    ];
    candidates
        .into_iter()
        .find(|c| c.join("index.html").is_file())
}

/// Detect the user avatar upload directory (`HEXGATE_AVATARS_DIR` or `./data/uploads/avatars`).
fn detect_avatars_dir() -> Option<PathBuf> {
    if let Ok(env_dir) = std::env::var("HEXGATE_AVATARS_DIR") {
        let p = PathBuf::from(env_dir);
        if p.is_dir() {
            return Some(p);
        }
    }
    let default = PathBuf::from("data/uploads/avatars");
    if default.is_dir() {
        return Some(default);
    }
    None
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
        .merge(hexpool_pt_mcp::routes());

    if let Some(avatars_dir) = detect_avatars_dir() {
        router = router.nest_service("/uploads/avatars", ServeDir::new(avatars_dir));
    }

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
        .layer(
            CorsLayer::new()
                .allow_origin(Any)
                .allow_methods(Any)
                .allow_headers(Any),
        )
        .layer(TraceLayer::new_for_http())
        .with_state(state)
}
