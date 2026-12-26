//! Full Axum 0.8 REST API router, isolated 302 playback + Emby proxy router, OpenAPI/MCP, and static SPA hosting.
//!
//! Modularized cleanly across cohesive domain routers matching Go `internal/server/router.go`:
//! - `auth_sys`: Auth, session, SSE events, user preferences, dashboard, config, logs, system & shortcuts
//! - `p115_strm`: 302 engine, 115 Cookie/OpenAPI, accounts, direct cache, tasks, STRM & upload queue
//! - `organizer_sub`: Organizer, episode plans, media pipelines, link inspect, subscriptions, sources & downloaders
//! - `files_storage`: Storages, multi-driver file manager, share transfers & delayed pending deletions
//! - `emby_segments`: Emby/Lux monitor, risk events, users/expiry/groups, invites & media segments
//! - `economy_pay`: User portal economy (`/api/my/*`), admin points, public & admin payment
//! - `hexpool_pt_mcp`: HexPool collaborative assist, PT custom adapters & extension sync, OpenAPI & MCP
//! - `plugins`: Multi-cloud storage, source & downloader plugin instance registry

mod auth_sys;
mod economy_pay;
pub(crate) mod emby_segments;
mod files_storage;
mod hexpool_pt_mcp;
pub(crate) mod organizer_sub;
mod p115_strm;
mod plugins;

use std::path::PathBuf;

use axum::body::Body;
use axum::extract::{Request, State};
use axum::http::header::{
    ACCESS_CONTROL_ALLOW_CREDENTIALS, ACCESS_CONTROL_ALLOW_HEADERS, ACCESS_CONTROL_ALLOW_METHODS,
    ACCESS_CONTROL_ALLOW_ORIGIN, ACCESS_CONTROL_REQUEST_HEADERS, CACHE_CONTROL, CONTENT_TYPE,
    ORIGIN, VARY,
};
use axum::http::{HeaderName, HeaderValue, Method, StatusCode};
use axum::middleware::{self, Next};
use axum::response::{IntoResponse, Response};
use axum::routing::{any, get, post};
use axum::{Json, Router};
use futures_util::StreamExt;
use serde::Serialize;
use serde_json::json;
use tower_http::compression::predicate::{DefaultPredicate, NotForContentType, Predicate as _};
use tower_http::compression::CompressionLayer;
use tower_http::services::{ServeDir, ServeFile};
use tower_http::trace::TraceLayer;

use crate::emby_proxy;
use crate::redirect302;
use crate::state::AppState;

/// Standard JSON 200 OK helper for domain route handlers.
pub(crate) fn api_ok(data: impl Serialize) -> Response {
    (StatusCode::OK, Json(data)).into_response()
}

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

async fn api_not_found() -> Response {
    api_err(StatusCode::NOT_FOUND, "api route not found")
}

async fn playback_api_blocked() -> Response {
    api_err(
        StatusCode::NOT_FOUND,
        "management api is not exposed on playback port",
    )
}

async fn playback_healthz(State(state): State<AppState>) -> Response {
    api_ok(json!({
        "status": "ok",
        "engine": "hexgate-rs",
        "role": "playback",
        "version": env!("CARGO_PKG_VERSION"),
        "pool": state.pool115.stats(),
    }))
}

/// Middleware that enforces Go-compatible `Cache-Control` headers for SPA static assets:
/// - `/assets/*` -> `public, max-age=31536000, immutable`
/// - HTML / `index.html` SPA fallback -> `no-cache`
/// - Other static assets -> `public, max-age=86400`
async fn spa_cache_control_middleware(req: Request, next: Next) -> Response {
    let path = req.uri().path().to_owned();
    let mut resp = next.run(req).await;

    if path.starts_with("/api/")
        || path.starts_with("/d/")
        || path.starts_with("/strm/")
        || path == "/healthz"
    {
        return resp;
    }

    if resp.headers().contains_key(CACHE_CONTROL) {
        return resp;
    }

    let is_html = resp
        .headers()
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|ct| ct.to_ascii_lowercase().starts_with("text/html"));

    let cc = if path.starts_with("/assets/") {
        HeaderValue::from_static("public, max-age=31536000, immutable")
    } else if is_html || path == "/" || path.ends_with("/index.html") {
        HeaderValue::from_static("no-cache")
    } else {
        HeaderValue::from_static("public, max-age=86400")
    };
    resp.headers_mut().insert(CACHE_CONTROL, cc);
    resp
}

/// Wave 13 CORS middleware matching Go `internal/server/middleware.go`:
/// - Sandboxed plugin iframe requests (`Origin: null` on `/third-party-tools/plugin/*` or `/api/plugins/*`)
///   receive `Access-Control-Allow-Origin: null`, `Access-Control-Allow-Credentials: true`, `Vary: Origin`,
///   and non-wildcard `Access-Control-Allow-Headers` so browser credential rules are strictly respected.
/// - All other requests receive standard wildcard CORS (`Access-Control-Allow-Origin: *`, never with credentials).
fn is_sandboxed_plugin_iframe_path(path: &str) -> bool {
    path.starts_with("/third-party-tools/plugin/") || path.starts_with("/api/plugins/")
}

async fn cors_middleware(req: Request, next: Next) -> Response {
    let origin_is_null = req
        .headers()
        .get(ORIGIN)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|v| v.trim().eq_ignore_ascii_case("null"));
    let path = req.uri().path().to_owned();
    let is_preflight = *req.method() == Method::OPTIONS;
    let requested_headers = req
        .headers()
        .get(ACCESS_CONTROL_REQUEST_HEADERS)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);

    let use_opaque_credentials = origin_is_null && is_sandboxed_plugin_iframe_path(&path);

    let mut resp = if is_preflight {
        StatusCode::NO_CONTENT.into_response()
    } else {
        next.run(req).await
    };

    let hdrs = resp.headers_mut();
    if use_opaque_credentials {
        hdrs.insert(ACCESS_CONTROL_ALLOW_ORIGIN, HeaderValue::from_static("null"));
        hdrs.insert(
            ACCESS_CONTROL_ALLOW_CREDENTIALS,
            HeaderValue::from_static("true"),
        );
        let needs_vary_origin = hdrs
            .get_all(VARY)
            .iter()
            .filter_map(|v| v.to_str().ok())
            .all(|v| !v.split(',').any(|p| p.trim().eq_ignore_ascii_case("origin")));
        if needs_vary_origin {
            hdrs.append(VARY, HeaderValue::from_static("Origin"));
        }
        let allow_headers = requested_headers
            .as_deref()
            .and_then(|h| HeaderValue::from_str(h).ok())
            .unwrap_or_else(|| {
                HeaderValue::from_static("Content-Type, Authorization, X-Requested-With")
            });
        hdrs.insert(ACCESS_CONTROL_ALLOW_HEADERS, allow_headers);
    } else {
        hdrs.insert(ACCESS_CONTROL_ALLOW_ORIGIN, HeaderValue::from_static("*"));
        hdrs.remove(ACCESS_CONTROL_ALLOW_CREDENTIALS);
        let allow_headers = requested_headers
            .as_deref()
            .and_then(|h| HeaderValue::from_str(h).ok())
            .unwrap_or_else(|| HeaderValue::from_static("*"));
        hdrs.insert(ACCESS_CONTROL_ALLOW_HEADERS, allow_headers);
    }
    hdrs.insert(
        ACCESS_CONTROL_ALLOW_METHODS,
        HeaderValue::from_static("GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS"),
    );

    resp
}

/// P0-08: Wrap `text/event-stream` responses so they terminate immediately when `state.shutdown_tx`
/// broadcasts `true`, preventing `axum::serve(...).with_graceful_shutdown(...)` from deadlocking on
/// open SSE connections, and ensure `X-Accel-Buffering: no` is always set for reverse proxies.
async fn shutdown_aware_sse_middleware(
    State(state): State<AppState>,
    req: Request,
    next: Next,
) -> Response {
    let resp = next.run(req).await;
    let is_sse = resp
        .headers()
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|ct| ct.to_ascii_lowercase().contains("text/event-stream"));
    if !is_sse {
        return resp;
    }

    let shutdown_rx = state.shutdown_rx();
    let (mut parts, body) = resp.into_parts();
    parts.headers.insert(
        HeaderName::from_static("x-accel-buffering"),
        HeaderValue::from_static("no"),
    );
    parts
        .headers
        .entry(CACHE_CONTROL)
        .or_insert_with(|| HeaderValue::from_static("no-cache, no-transform"));
    let stream = futures_util::stream::unfold(
        (body.into_data_stream(), shutdown_rx),
        |(mut inner, mut rx)| async move {
            if *rx.borrow() {
                return None;
            }
            tokio::select! {
                biased;
                changed = rx.changed() => {
                    if changed.is_err() || *rx.borrow() {
                        None
                    } else {
                        inner.next().await.map(|item| (item, (inner, rx)))
                    }
                }
                item = inner.next() => item.map(|chunk| (chunk, (inner, rx))),
            }
        },
    );
    Response::from_parts(parts, Body::from_stream(stream))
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

/// Build the strictly isolated `:2083` Playback + Emby Reverse Proxy router (P0-03).
///
/// Mounts ONLY:
/// - `/healthz`
/// - `/hexgate/expired-notice.mp4`
/// - 302 playback & resolution routes (`/d/*`, `/strm/api/302`, `/api/v1/resolve`, `/api/v1/hls/*`)
/// - Native Axum Emby/Jellyfin HTTP + WebSocket reverse proxy
///
/// NEVER mounts `/api/*` management endpoints or the admin SPA.
pub fn build_playback_router(state: AppState) -> Router {
    build_playback_router_for_server(state, None)
}

/// Build an isolated Playback + Emby Reverse Proxy router targeting either the primary Emby server
/// (`None`) or an `EmbyConfig.additional_servers[index]` entry (`Some(index)`).
pub fn build_playback_router_for_server(
    state: AppState,
    target_server_index: Option<usize>,
) -> Router {
    Router::new()
        .route("/healthz", get(playback_healthz))
        .route(
            "/hexgate/expired-notice.mp4",
            get(redirect302::serve_expired_notice).head(redirect302::serve_expired_notice),
        )
        .route(
            "/d/pickcode/{pick_code}",
            get(redirect302::redirect_by_pickcode).head(redirect302::redirect_by_pickcode),
        )
        .route(
            "/d/pickcode/{pick_code}/{*name}",
            get(redirect302::redirect_by_pickcode_with_name)
                .head(redirect302::redirect_by_pickcode_with_name),
        )
        .route(
            "/d/{storage}/{*path}",
            get(redirect302::redirect_by_storage_path).head(redirect302::redirect_by_storage_path),
        )
        .route(
            "/strm/api/302",
            get(redirect302::redirect_legacy_strm_302).head(redirect302::redirect_legacy_strm_302),
        )
        .route(
            "/api/v1/resolve",
            get(redirect302::resolve_json_get).post(redirect302::resolve_json_post),
        )
        .route("/api/v1/hls/{pick_code}", get(redirect302::resolve_cloud_hls))
        // Strictly block all management /api/* routes from leaking on the playback port
        .route("/api/{*rest}", any(playback_api_blocked))
        .fallback_service(emby_proxy::emby_proxy_router(target_server_index).with_state(state.clone()))
        .layer(middleware::from_fn(cors_middleware))
        .layer(TraceLayer::new_for_http())
        .with_state(state)
}

/// Build the full Hexgate Axum management router (`:2084`) with automatic frontend SPA discovery.
pub fn build_router(state: AppState) -> Router {
    build_router_with_spa_dir(state, detect_web_dist_dir())
}

/// Build the full Hexgate Axum management router (`:2084`) with an explicit optional frontend SPA static directory.
///
/// Includes Gzip compression (skipping `text/event-stream`), SPA `Cache-Control` headers,
/// and graceful-shutdown-aware SSE termination.
///
/// Auth note: All management route authentication in `hexgate-server` is extractor-based
/// (`AdminAuth` / `UserAuth`) rather than router-layer middleware.
/// - Public Emby image proxy routes (`/api/emby/fanart`, `/api/emby/user-avatar/{user_id}`,
///   `/api/emby/monitor/poster/{item_id}`) are mounted by `emby_segments::routes()` without
///   `AdminAuth` so `<img>` tags & notification cards never 401.
/// - Unified scheduler routes (`GET /api/tasks/scheduler`, `POST /api/tasks/scheduler/{id}/run`)
///   are registered here statically so they take precedence over `/api/tasks/{task_type}`.
pub fn build_router_with_spa_dir(state: AppState, spa_dir: Option<PathBuf>) -> Router {
    let mut router = Router::new()
        .merge(auth_sys::routes())
        .merge(p115_strm::routes())
        .merge(organizer_sub::routes())
        .merge(files_storage::routes())
        .merge(emby_segments::routes())
        .merge(economy_pay::routes())
        .merge(hexpool_pt_mcp::routes())
        .merge(plugins::routes())
        // P0 #24: Unified scheduler routes (admin-authed inside handlers via `AdminAuth`)
        .route("/api/tasks/scheduler", get(p115_strm::list_scheduler_tasks))
        .route(
            "/api/tasks/scheduler/{id}/run",
            post(p115_strm::run_scheduler_task),
        )
        .route(
            "/hexgate/expired-notice.mp4",
            get(redirect302::serve_expired_notice).head(redirect302::serve_expired_notice),
        );

    let avatars_dir = ensure_avatars_dir(&state);
    router = router.nest_service("/uploads/avatars", ServeDir::new(avatars_dir));

    if let Some(dir) = spa_dir {
        let index_html = dir.join("index.html");
        if index_html.is_file() {
            // Never let unmatched /api/* endpoints silently fall back to SPA 200 index.html
            router = router
                .route("/api/{*rest}", any(api_not_found))
                .fallback_service(ServeDir::new(&dir).fallback(ServeFile::new(index_html)));
        }
    }

    let compression_predicate = DefaultPredicate::new()
        .and(NotForContentType::new("text/event-stream"))
        .and(NotForContentType::new("video/"))
        .and(NotForContentType::new("audio/"));

    router
        .layer(middleware::from_fn(spa_cache_control_middleware))
        .layer(middleware::from_fn_with_state(
            state.clone(),
            shutdown_aware_sse_middleware,
        ))
        .layer(
            CompressionLayer::new()
                .gzip(true)
                .compress_when(compression_predicate),
        )
        .layer(axum::extract::DefaultBodyLimit::max(16 * 1024 * 1024))
        .layer(middleware::from_fn(cors_middleware))
        .layer(TraceLayer::new_for_http())
        .with_state(state)
}
