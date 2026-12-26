//! Hexgate Rust Server library — runnable standalone (`hexgate-rs`) or embedded in-process inside Lux.

pub mod auth;
pub mod redirect302;
pub mod routes;
pub mod scheduler;
pub mod state;

use std::path::PathBuf;

use anyhow::Result;
use hexgate_db::Database;
use tokio::net::TcpListener;
use tracing::info;

pub use routes::{build_router, build_router_with_spa_dir};
pub use scheduler::spawn_background_scheduler;
pub use state::AppState;

async fn shutdown_signal() {
    let ctrl_c = async {
        let _ = tokio::signal::ctrl_c().await;
    };

    #[cfg(unix)]
    let terminate = async {
        if let Ok(mut sig) =
            tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
        {
            sig.recv().await;
        }
    };

    #[cfg(not(unix))]
    let terminate = std::future::pending::<()>();

    tokio::select! {
        _ = ctrl_c => {},
        _ = terminate => {},
    }
    info!("hexgate-rs shutdown signal received; draining connections and flushing logs");
}

/// Boot a standalone Hexgate Rust HTTP server (302 engine + full REST API + scheduler).
pub async fn run_server(config_path: PathBuf, db_path: PathBuf) -> Result<()> {
    let db = Database::open(&db_path).await?;
    let state = AppState::initialize(config_path, db).await?;
    let (listen_addr, cfg_playback_addr) = {
        let cfg = state.config.read();
        (
            cfg.server.listen_addr.clone(),
            cfg.server.playback_listen_addr.clone(),
        )
    };
    let playback_addr = std::env::var("HEXGATE_PLAYBACK_ADDR")
        .ok()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .or_else(|| {
            let trimmed = cfg_playback_addr.trim();
            (!trimmed.is_empty() && trimmed != listen_addr).then(|| trimmed.to_owned())
        });

    let scheduler_handle = spawn_background_scheduler(state.clone());
    let app = build_router(state.clone());
    let listener = TcpListener::bind(&listen_addr).await?;
    info!(%listen_addr, "hexgate-rs listening (native Axum 302 engine + REST API)");

    let (shutdown_tx, _) = tokio::sync::broadcast::channel::<()>(1);
    let playback_task = if let Some(addr) = playback_addr {
        let playback_listener = TcpListener::bind(&addr).await?;
        info!(playback_addr = %addr, "hexgate-rs secondary 302 playback listener started");
        let mut rx = shutdown_tx.subscribe();
        let playback_app = app.clone();
        Some(tokio::spawn(async move {
            let _ = axum::serve(
                playback_listener,
                playback_app.into_make_service_with_connect_info::<std::net::SocketAddr>(),
            )
            .with_graceful_shutdown(async move {
                let _ = rx.recv().await;
            })
            .await;
        }))
    } else {
        None
    };

    let tx_clone = shutdown_tx.clone();
    axum::serve(
        listener,
        app.into_make_service_with_connect_info::<std::net::SocketAddr>(),
    )
    .with_graceful_shutdown(async move {
        shutdown_signal().await;
        let _ = tx_clone.send(());
    })
    .await?;

    if let Some(task) = playback_task {
        let _ = task.await;
    }
    scheduler_handle.abort();
    state.logs.flush().await;
    state.db.pool().close().await;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::body::Body;
    use axum::http::{header, Request, StatusCode};
    use tower::ServiceExt;

    async fn spawn_mock_emby_auth_server() -> String {
        use axum::routing::post;
        use axum::Json;
        let mock = axum::Router::new().route(
            "/emby/Users/AuthenticateByName",
            post(|Json(body): Json<serde_json::Value>| async move {
                let u = body["Username"].as_str().unwrap_or("");
                let pw = body["Pw"].as_str().unwrap_or("");
                match (u, pw) {
                    ("neo", "redpill") => (
                        StatusCode::OK,
                        Json(serde_json::json!({ "User": { "Id": "emby-42", "Name": "neo" } })),
                    ),
                    ("trinity", "zion123") => (
                        StatusCode::OK,
                        Json(serde_json::json!({ "User": { "Id": "emby-99", "Name": "trinity" } })),
                    ),
                    _ => (
                        StatusCode::UNAUTHORIZED,
                        Json(serde_json::json!({ "error": "invalid credentials" })),
                    ),
                }
            }),
        );
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(listener, mock).await;
        });
        format!("http://{addr}")
    }

    #[tokio::test]
    async fn end_to_end_http_login_dashboard_parse_and_checkin() {
        let dir = tempfile::tempdir().unwrap();
        let cfg_path = dir.path().join("config.yaml");
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(cfg_path, db).await.unwrap();
        let app = build_router(state.clone());

        // 0. User portal login fails closed (503) when Emby is unconfigured
        let uncfg = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/public/my/login")
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"username":"neo","password":"redpill"}"#))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(uncfg.status(), StatusCode::SERVICE_UNAVAILABLE);

        // Configure mock Emby auth server
        state.config.write().emby.url = spawn_mock_emby_auth_server().await;

        // 1. /healthz
        let resp = app
            .clone()
            .oneshot(Request::builder().uri("/healthz").body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(resp.status(), StatusCode::OK);

        // 2. Admin login
        let login_resp = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/login")
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"username":"admin","password":"admin123"}"#))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(login_resp.status(), StatusCode::OK);
        let bytes = axum::body::to_bytes(login_resp.into_body(), 65536)
            .await
            .unwrap();
        let body: serde_json::Value = serde_json::from_slice(&bytes).unwrap();
        let token = body["token"].as_str().unwrap().to_owned();

        // 3. Authenticated dashboard overview
        let dash = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/api/dashboard/overview")
                    .header(header::AUTHORIZATION, format!("Bearer {token}"))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(dash.status(), StatusCode::OK);

        // 4. Organizer filename parser endpoint
        let parsed = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/organizer/parse")
                    .header(header::AUTHORIZATION, format!("Bearer {token}"))
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(
                        r#"{"filename":"Dune.Part.Two.2024.2160p.WEB-DL.H265.mkv"}"#,
                    ))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(parsed.status(), StatusCode::OK);
        let pbytes = axum::body::to_bytes(parsed.into_body(), 65536).await.unwrap();
        let pjson: serde_json::Value = serde_json::from_slice(&pbytes).unwrap();
        assert_eq!(pjson["year"], 2024);
        assert_eq!(pjson["resolution"], "2160p");

        // 5. User portal login rejects wrong password (401), succeeds with valid Emby password
        let bad_ulogin = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/public/my/login")
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"username":"neo","password":"wrong"}"#))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(bad_ulogin.status(), StatusCode::UNAUTHORIZED);

        let ulogin = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/public/my/login")
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"username":"neo","password":"redpill"}"#))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(ulogin.status(), StatusCode::OK);
        let ubytes = axum::body::to_bytes(ulogin.into_body(), 65536).await.unwrap();
        let ujson: serde_json::Value = serde_json::from_slice(&ubytes).unwrap();
        let utoken = ujson["token"].as_str().unwrap().to_owned();

        let checkin = app
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/my/checkin")
                    .header(header::AUTHORIZATION, format!("Bearer {utoken}"))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(checkin.status(), StatusCode::OK);
        let cbytes = axum::body::to_bytes(checkin.into_body(), 65536).await.unwrap();
        let cjson: serde_json::Value = serde_json::from_slice(&cbytes).unwrap();
        assert_eq!(cjson["reward_granules"], 10);
    }

    async fn send_json(
        app: &axum::Router,
        method: &str,
        uri: &str,
        token: Option<&str>,
        body: Option<serde_json::Value>,
    ) -> (StatusCode, serde_json::Value) {
        let mut builder = Request::builder().method(method).uri(uri);
        if let Some(tok) = token {
            builder = builder.header(header::AUTHORIZATION, format!("Bearer {tok}"));
        }
        let req = match body {
            Some(v) => builder
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(v.to_string()))
                .unwrap(),
            None => builder.body(Body::empty()).unwrap(),
        };
        let resp = app.clone().oneshot(req).await.unwrap();
        let status = resp.status();
        let bytes = axum::body::to_bytes(resp.into_body(), 1024 * 1024)
            .await
            .unwrap();
        let json = serde_json::from_slice(&bytes).unwrap_or_else(|_| {
            serde_json::json!({ "_raw": String::from_utf8_lossy(&bytes).to_string() })
        });
        (status, json)
    }

    #[tokio::test]
    async fn full_domain_http_parity_and_spa_fallback() {
        let dir = tempfile::tempdir().unwrap();
        let cfg_path = dir.path().join("config.yaml");
        let spa_dir = dir.path().join("web_dist");
        std::fs::create_dir_all(spa_dir.join("assets")).unwrap();
        std::fs::write(
            spa_dir.join("index.html"),
            "<!doctype html><html><body>hexgate-spa</body></html>",
        )
        .unwrap();
        std::fs::write(spa_dir.join("assets/app.js"), "console.log('hexgate');").unwrap();

        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(cfg_path, db).await.unwrap();
        state.config.write().emby.url = spawn_mock_emby_auth_server().await;
        let app = build_router_with_spa_dir(state.clone(), Some(spa_dir));

        // 1. Auth boundaries: missing token -> 401; user token on admin route -> 403
        let (st, _) = send_json(&app, "GET", "/api/dashboard/overview", None, None).await;
        assert_eq!(st, StatusCode::UNAUTHORIZED);

        let (st, admin_login) = send_json(
            &app,
            "POST",
            "/api/login",
            None,
            Some(serde_json::json!({"username":"admin","password":"admin123"})),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let admin_tok = admin_login["token"].as_str().unwrap().to_owned();

        let (st, user_login) = send_json(
            &app,
            "POST",
            "/api/public/my/login",
            None,
            Some(serde_json::json!({"username":"trinity","password":"zion123"})),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let user_tok = user_login["token"].as_str().unwrap().to_owned();

        let (st, _) = send_json(
            &app,
            "GET",
            "/api/admin/points/stats",
            Some(&user_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::FORBIDDEN);

        // Hardened admin-only routes must also reject user JWTs with 403
        for admin_only_route in [
            "/api/115/qrcode/token",
            "/api/users/emby",
            "/api/session",
            "/api/profile",
        ] {
            let (st, _) = send_json(&app, "GET", admin_only_route, Some(&user_tok), None).await;
            assert_eq!(st, StatusCode::FORBIDDEN, "expected 403 for {admin_only_route}");
        }

        // Unmatched /api/* must return 404 JSON rather than SPA index.html
        let (st, _) = send_json(&app, "GET", "/api/does-not-exist", Some(&admin_tok), None).await;
        assert_eq!(st, StatusCode::NOT_FOUND);

        // Previously unauthenticated integration endpoints must fail closed (503 when unconfigured)
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/share-transfer",
            None,
            Some(serde_json::json!({"share_code":"sw1"})),
        )
        .await;
        assert_eq!(st, StatusCode::SERVICE_UNAVAILABLE);
        let (st, _) = send_json(&app, "GET", "/api/shortcut/search?q=dune", None, None).await;
        assert_eq!(st, StatusCode::SERVICE_UNAVAILABLE);
        let (st, _) = send_json(&app, "GET", "/api/pt/extension/ping", None, None).await;
        assert_eq!(st, StatusCode::SERVICE_UNAVAILABLE);
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/hexpool/callback/challenge",
            None,
            Some(serde_json::json!({"sha1":"AA","sign_check":"0-1"})),
        )
        .await;
        assert_eq!(st, StatusCode::SERVICE_UNAVAILABLE);
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/emby/event",
            None,
            Some(serde_json::json!({"session_id":"s1","user_id":"u1","user_name":"u1","item_name":"m","client":"web","device_name":"d","remote_ip":"1.1.1.1"})),
        )
        .await;
        assert_eq!(st, StatusCode::SERVICE_UNAVAILABLE);

        // Organizer/unknown task type must NOT silently fall through to STRM execution
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/tasks/organizer/0/run",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::BAD_REQUEST);
        let (st, _) = send_json(
            &app,
            "GET",
            "/api/tasks/unknown_kind",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::BAD_REQUEST);

        // Self-unban must reject unbanned users, and user invite creation must require points
        let (st, _) = send_json(&app, "POST", "/api/my/unban", Some(&user_tok), None).await;
        assert_eq!(st, StatusCode::BAD_REQUEST);
        let (st, _) = send_json(&app, "POST", "/api/my/invites", Some(&user_tok), None).await;
        assert_eq!(st, StatusCode::BAD_REQUEST);

        // Go-compatible /api/session payload for admin token
        let (st, sess) = send_json(&app, "GET", "/api/session", Some(&admin_tok), None).await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(sess["user"], "admin");
        assert_eq!(sess["username"], "admin");
        assert_eq!(sess["role"], "admin");

        // 2. User preferences CRUD
        let (st, _) = send_json(
            &app,
            "PUT",
            "/api/user/preferences/theme",
            Some(&admin_tok),
            Some(serde_json::json!({"value":{"mode":"dark"}})),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, pref) = send_json(
            &app,
            "GET",
            "/api/user/preferences/theme",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(pref["pref_key"], "theme");
        let (st, _) = send_json(
            &app,
            "DELETE",
            "/api/user/preferences/theme",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);

        // 3. Organizer episode plans + media pipeline + link inspect
        let (st, plans) = send_json(
            &app,
            "POST",
            "/api/organizer/plans/preview",
            Some(&admin_tok),
            Some(serde_json::json!({
                "plan_key": "sev-s02",
                "media_title": "Severance",
                "tmdb_id": 95396,
                "media_type": "tv",
                "files": [["Severance.S02E01.2160p.WEB-DL.mkv", 4096]]
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(plans.as_array().unwrap().len(), 1);

        let (st, _) = send_json(
            &app,
            "PATCH",
            "/api/organizer/plans/sev-s02",
            Some(&admin_tok),
            Some(serde_json::json!({
                "file_path": "Severance.S02E01.2160p.WEB-DL.mkv",
                "selected": true,
                "library_season": 2,
                "library_episode": 1,
                "note": "verified"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);

        let (st, pipe) = send_json(
            &app,
            "POST",
            "/api/media-pipelines",
            Some(&admin_tok),
            Some(serde_json::json!({
                "origin": "manual",
                "media_type": "tv",
                "tmdb_id": 95396,
                "canonical_title": "Severance",
                "media_year": 2022
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let pipe_id = pipe["id"].as_i64().unwrap();
        let (st, _) = send_json(
            &app,
            "POST",
            &format!("/api/media-pipelines/{pipe_id}/retry"),
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, _) = send_json(
            &app,
            "POST",
            &format!("/api/media-pipelines/{pipe_id}/release"),
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);

        let (st, inspected) = send_json(
            &app,
            "POST",
            "/api/link/inspect",
            Some(&admin_tok),
            Some(serde_json::json!({
                "text": "https://115cdn.com/s/sw123456?password=abcd\nmagnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(inspected["count"], 2);

        // 4. Subscription lifecycle + episode floor + smart memory + rules
        let (st, sub_created) = send_json(
            &app,
            "POST",
            "/api/subscriptions",
            Some(&admin_tok),
            Some(serde_json::json!({
                "media": {
                    "id": 0,
                    "kind": "tv",
                    "tmdb_id": 95396,
                    "imdb_id": "",
                    "douban_id": "",
                    "title": "Severance",
                    "original_title": "Severance",
                    "year": 2022,
                    "status": "Returning Series",
                    "release_date": "2022-02-18",
                    "poster_path": "",
                    "backdrop_path": "",
                    "created_at": "",
                    "updated_at": ""
                },
                "target_storage_id": "115",
                "seasons_episodes": [[2, 1], [2, 2], [2, 3]]
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let sub_id = sub_created["id"].as_i64().unwrap();
        let (st, _) = send_json(
            &app,
            "POST",
            &format!("/api/subscriptions/{sub_id}/pause"),
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, _) = send_json(
            &app,
            "POST",
            &format!("/api/subscriptions/{sub_id}/resume"),
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, floor) = send_json(
            &app,
            "POST",
            &format!("/api/subscriptions/{sub_id}/episode-floor"),
            Some(&admin_tok),
            Some(serde_json::json!({"season": 2, "min_episode": 3})),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(floor["skipped"], 2);

        // 5. Emby webhook + invites + season intro marks
        let (st, inv) = send_json(
            &app,
            "POST",
            "/api/emby/invites",
            Some(&admin_tok),
            Some(serde_json::json!({"max_uses": 2, "valid_hours": 48, "account_valid_days": 30})),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let inv_code = inv["code"].as_str().unwrap().to_owned();
        let (st, reg_user) = send_json(
            &app,
            "POST",
            &format!("/api/public/emby-invites/{inv_code}/register"),
            None,
            Some(serde_json::json!({"username": "morpheus"})),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(reg_user["emby_user_name"], "morpheus");

        let (st, _) = send_json(
            &app,
            "POST",
            "/api/emby/segments/marks",
            Some(&admin_tok),
            Some(serde_json::json!({
                "id": 0,
                "series_key": "s1",
                "series_name": "Severance",
                "tmdb_id": 95396,
                "season_number": 2,
                "from_episode": 1,
                "intro_start_ms": 10000,
                "intro_end_ms": 95000,
                "note": "manual",
                "created_at": "",
                "updated_at": ""
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, segs) = send_json(
            &app,
            "GET",
            "/api/emby/segments?item_id=ep-204&series_id=s1&series_name=Severance&tmdb_id=95396&season_number=2&episode_number=4",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(segs.as_array().unwrap()[0]["start_ms"], 10000);

        // 6. Economy & Payment full HTTP roundtrip
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/admin/points/items/seed",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/admin/points/airdrop",
            Some(&admin_tok),
            Some(serde_json::json!({"user_ids": ["emby-99"], "amount_granules": 500, "note": "bonus"})),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, shop_items) = send_json(&app, "GET", "/api/my/shop", Some(&user_tok), None).await;
        assert_eq!(st, StatusCode::OK);
        let shop_id = shop_items.as_array().unwrap()[0]["id"]
            .as_str()
            .unwrap()
            .to_owned();
        let (st, redeem) = send_json(
            &app,
            "POST",
            &format!("/api/my/shop/{shop_id}/redeem"),
            Some(&user_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert!(redeem["balance_after"].as_i64().unwrap() < 500);

        let (st, _) = send_json(
            &app,
            "POST",
            "/api/admin/pay/products/seed",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, pay_prods) = send_json(&app, "GET", "/api/public/pay/products", None, None).await;
        assert_eq!(st, StatusCode::OK);
        let prod_id = pay_prods.as_array().unwrap()[0]["id"]
            .as_str()
            .unwrap()
            .to_owned();
        // Unauthenticated order creation targeting a user ID or spending points must be rejected (401)
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/public/pay/orders",
            None,
            Some(serde_json::json!({
                "product_id": prod_id,
                "emby_user_id": "emby-99",
                "provider": "epay",
                "pay_type": "alipay"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::UNAUTHORIZED);

        // Forged amount_cents=1 and forged emby_user_id must be ignored in favor of DB price & JWT identity
        let (st, order) = send_json(
            &app,
            "POST",
            "/api/public/pay/orders",
            Some(&user_tok),
            Some(serde_json::json!({
                "product_id": prod_id,
                "product_name": "FORGED",
                "product_type": "renew",
                "emby_user_id": "victim-user",
                "emby_user_name": "victim",
                "amount_cents": 1,
                "provider": "epay",
                "pay_type": "alipay"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(order["payable_cents"], 1500);
        let order_id = order["order_id"].as_str().unwrap().to_owned();
        let query_token = order["query_token"].as_str().unwrap().to_owned();

        // Public order lookup requires valid query_token (403 without / wrong token, 200 with valid)
        let (st, _) = send_json(
            &app,
            "GET",
            &format!("/api/public/pay/orders/{order_id}"),
            None,
            None,
        )
        .await;
        assert_eq!(st, StatusCode::FORBIDDEN);
        let (st, fetched_order) = send_json(
            &app,
            "GET",
            &format!("/api/public/pay/orders/{order_id}?query_token={query_token}"),
            None,
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(fetched_order["emby_user_id"], "emby-99");

        // Payment callback fails closed (503) when secret is unconfigured
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/public/pay/notify/epay",
            None,
            Some(serde_json::json!({"out_trade_no": order_id, "trade_no": "trd-1001"})),
        )
        .await;
        assert_eq!(st, StatusCode::SERVICE_UNAVAILABLE);

        // Configure secret -> wrong signature returns 401; valid signature marks paid AND auto-grants
        state.config.write().system.payment_secret = "test-pay-secret".into();
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/public/pay/notify/epay",
            None,
            Some(serde_json::json!({"out_trade_no": order_id, "trade_no": "trd-1001", "sign": "bad"})),
        )
        .await;
        assert_eq!(st, StatusCode::UNAUTHORIZED);

        let mut epay_params = std::collections::BTreeMap::new();
        epay_params.insert("out_trade_no".into(), order_id.clone());
        epay_params.insert("trade_no".into(), "trd-1001".into());
        let valid_sign = hexgate_services::sign_epay_params(&epay_params, "test-pay-secret");
        let (st, notify_resp) = send_json(
            &app,
            "POST",
            "/api/public/pay/notify/epay",
            None,
            Some(serde_json::json!({
                "out_trade_no": order_id,
                "trade_no": "trd-1001",
                "sign": valid_sign
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(notify_resp["transitioned"], true);
        assert_eq!(notify_resp["granted"], true);

        // Re-running retry-grant is idempotent (returns granted: false since already granted)
        let (st, granted) = send_json(
            &app,
            "POST",
            &format!("/api/admin/pay/orders/{order_id}/retry-grant"),
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(granted["granted"], false);

        // Verify real entitlement applied to user account (expires_at populated!)
        let (st, me) = send_json(&app, "GET", "/api/my/me", Some(&user_tok), None).await;
        assert_eq!(st, StatusCode::OK);
        assert!(me["expires_at"].as_str().is_some_and(|s| !s.is_empty()));
        let (st, csv_val) = send_json(
            &app,
            "GET",
            "/api/admin/pay/reconcile/export",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert!(csv_val["_raw"].as_str().unwrap().contains(&order_id));

        // 7. HexPool + Custom PT Adapter + OpenAPI + MCP tools/call
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/hexpool/publish",
            Some(&admin_tok),
            Some(serde_json::json!([{
                "id": 0,
                "driver_name": "115",
                "sha1": "DEADBEEF",
                "file_size": 2048,
                "file_name": "Matrix.mkv",
                "file_path": "/Movies/Matrix.mkv",
                "pick_code": "pcm1",
                "media_type": "movie",
                "tmdb_id": 603,
                "tmdb_title": "The Matrix",
                "tmdb_year": 1999,
                "season": 0,
                "episode": 0,
                "quality": "2160p",
                "source": "REMUX",
                "video_codec": "HEVC",
                "publish_origin": "strm",
                "enabled": true,
                "user_disabled": false,
                "updated_at": ""
            }])),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, browsed) = send_json(
            &app,
            "GET",
            "/api/hexpool/browse?q=Matrix",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(browsed.as_array().unwrap().len(), 1);

        let (st, _) = send_json(
            &app,
            "POST",
            "/api/pt/custom-adapters",
            Some(&admin_tok),
            Some(serde_json::json!({
                "id": "custom-pt-1",
                "name": "DemoPT",
                "version": "1.1.0",
                "description": "demo adapter",
                "enabled": true,
                "package_json": "{\"version\":2}",
                "previous_package_json": "{\"version\":1}",
                "previous_version": "1.0.0",
                "settings_json": "{}",
                "created_at": "",
                "updated_at": ""
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let (st, rb) = send_json(
            &app,
            "POST",
            "/api/pt/custom-adapters/custom-pt-1/rollback",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(rb["rolled_back"], true);

        let (st, mcp) = send_json(
            &app,
            "POST",
            "/api/mcp",
            Some(&admin_tok),
            Some(serde_json::json!({
                "jsonrpc": "2.0",
                "id": 7,
                "method": "tools/call",
                "params": {
                    "name": "hexgate_inspect_links",
                    "arguments": {"text": "https://115.com/s/sw9999?password=xyz1"}
                }
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert!(mcp["result"]["content"][0]["text"]
            .as_str()
            .unwrap()
            .contains("sw9999"));

        // 8. Static SPA asset serving + SPA index.html client-side route fallback
        let (st, js) = send_json(&app, "GET", "/assets/app.js", None, None).await;
        assert_eq!(st, StatusCode::OK);
        assert!(js["_raw"].as_str().unwrap().contains("hexgate"));

        let (st, spa) = send_json(&app, "GET", "/settings/subscriptions", None, None).await;
        assert_eq!(st, StatusCode::OK);
        assert!(spa["_raw"].as_str().unwrap().contains("hexgate-spa"));

        // 9. Wave 2 parity checks: masked config GET/PUT + If-Match + subscription health checks + red packet
        state.config.write().system.payment_secret = "super-secret-pay".into();
        let cfg_resp = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri("/api/config")
                    .header(header::AUTHORIZATION, format!("Bearer {admin_tok}"))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(cfg_resp.status(), StatusCode::OK);
        let etag = cfg_resp
            .headers()
            .get(header::ETAG)
            .unwrap()
            .to_str()
            .unwrap()
            .to_owned();
        let cfg_bytes = axum::body::to_bytes(cfg_resp.into_body(), 1024 * 1024)
            .await
            .unwrap();
        let cfg_json: serde_json::Value = serde_json::from_slice(&cfg_bytes).unwrap();
        assert_eq!(
            cfg_json["data"]["system"]["payment_secret"],
            hexgate_core::config::MASKED_SECRET_SENTINEL
        );

        // Wrong If-Match must fail with 412 Precondition Failed
        let mismatch = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("PUT")
                    .uri("/api/config")
                    .header(header::AUTHORIZATION, format!("Bearer {admin_tok}"))
                    .header(header::IF_MATCH, "\"stale-rev\"")
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(
                        serde_json::json!({ "data": cfg_json["data"] }).to_string(),
                    ))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(mismatch.status(), StatusCode::PRECONDITION_FAILED);

        // Saving masked payload with matching ETag preserves the real secret in memory/disk
        let save_ok = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("PUT")
                    .uri("/api/config")
                    .header(header::AUTHORIZATION, format!("Bearer {admin_tok}"))
                    .header(header::IF_MATCH, &etag)
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(
                        serde_json::json!({ "data": cfg_json["data"] }).to_string(),
                    ))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(save_ok.status(), StatusCode::OK);
        assert_eq!(state.config.read().system.payment_secret, "super-secret-pay");

        // Subscription health must expose checks array for frontend compatibility
        let (st, sub_health) = send_json(
            &app,
            "GET",
            "/api/subscriptions/health",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert!(sub_health["checks"].as_array().is_some_and(|a| a.len() >= 3));

        // User-created red packet must debit wallet_transactions using valid schema columns
        let (st, rp) = send_json(
            &app,
            "POST",
            "/api/my/coupons/create",
            Some(&user_tok),
            Some(serde_json::json!({
                "title": "Team Bonus",
                "per_claim_granules": 10,
                "max_claims": 2
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert!(rp["code"].as_str().is_some_and(|s| !s.is_empty()));
    }

    #[tokio::test]
    async fn subscription_dispatch_delivers_and_releases_claim_on_failure() {
        use std::sync::atomic::{AtomicBool, Ordering};
        use std::sync::{Arc, Mutex};
        use async_trait::async_trait;
        use hexgate_sources::{DownloaderClient, DownloaderTask, ResourceSource, SearchQuery};
        use hexgate_subscription::CandidateInput;

        struct MockDownloader {
            added_urls: Mutex<Vec<String>>,
            fail_next: AtomicBool,
        }

        #[async_trait]
        impl DownloaderClient for MockDownloader {
            fn id(&self) -> &str {
                "qb-test"
            }
            fn kind(&self) -> &str {
                "qbittorrent"
            }
            async fn list_tasks(&self) -> hexgate_core::Result<Vec<DownloaderTask>> {
                Ok(vec![])
            }
            async fn add_url(
                &self,
                url: &str,
                _save_path: Option<&str>,
                _category: Option<&str>,
            ) -> hexgate_core::Result<()> {
                if self.fail_next.load(Ordering::SeqCst) {
                    return Err(hexgate_core::HexError::upstream("qb offline"));
                }
                self.added_urls.lock().unwrap().push(url.to_owned());
                Ok(())
            }
            async fn pause(&self, _hashes: &[String]) -> hexgate_core::Result<()> {
                Ok(())
            }
            async fn resume(&self, _hashes: &[String]) -> hexgate_core::Result<()> {
                Ok(())
            }
            async fn delete(&self, _hashes: &[String], _delete_files: bool) -> hexgate_core::Result<()> {
                Ok(())
            }
        }

        struct MockSource {
            items: Vec<CandidateInput>,
        }

        #[async_trait]
        impl ResourceSource for MockSource {
            fn id(&self) -> &str {
                "mock-pt"
            }
            fn kind(&self) -> &str {
                "pt"
            }
            async fn search(&self, _query: &SearchQuery) -> hexgate_core::Result<Vec<CandidateInput>> {
                Ok(self.items.clone())
            }
        }

        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        let dl = Arc::new(MockDownloader {
            added_urls: Mutex::new(vec![]),
            fail_next: AtomicBool::new(true),
        });
        state.downloaders.insert("qb-test".into(), dl.clone());
        state.sources.insert(
            "mock-pt".into(),
            Arc::new(MockSource {
                items: vec![CandidateInput {
                    fingerprint: "fp-ep2".into(),
                    source_kind: "pt".into(),
                    title: "Andor.S01E02.2160p.WEB-DL.mkv".into(),
                    download_url: "magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb".into(),
                    receive_code: String::new(),
                    size_bytes: 2_000_000_000,
                    seeders: Some(25),
                    hit_and_run: Some(false),
                    download_factor: Some(1.0),
                }],
            }),
        );

        let app = build_router(state.clone());
        let (_, admin_login) = send_json(
            &app,
            "POST",
            "/api/login",
            None,
            Some(serde_json::json!({"username":"admin","password":"admin123"})),
        )
        .await;
        let admin_tok = admin_login["token"].as_str().unwrap().to_owned();

        let (st, sub_created) = send_json(
            &app,
            "POST",
            "/api/subscriptions",
            Some(&admin_tok),
            Some(serde_json::json!({
                "media": {
                    "id": 0,
                    "kind": "tv",
                    "tmdb_id": 83867,
                    "imdb_id": "",
                    "douban_id": "",
                    "title": "Andor",
                    "original_title": "Andor",
                    "year": 2022,
                    "status": "Returning Series",
                    "release_date": "2022-09-21",
                    "poster_path": "",
                    "backdrop_path": "",
                    "created_at": "",
                    "updated_at": ""
                },
                "target_storage_id": "115",
                "seasons_episodes": [[1, 2]]
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let sub_id = sub_created["id"].as_i64().unwrap();

        let ep1_candidate = serde_json::json!({
            "fingerprint": "fp-ep1",
            "source_kind": "pt",
            "title": "Andor.S01E01.2160p.WEB-DL.mkv",
            "download_url": "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
            "receive_code": "",
            "size_bytes": 2000000000,
            "seeders": 20,
            "hit_and_run": false,
            "download_factor": 1.0
        });

        // 1) Failing delivery must release claim and leave wanted item ungrabbed
        let (st, failed_rep) = send_json(
            &app,
            "POST",
            &format!("/api/subscriptions/{sub_id}/dispatch"),
            Some(&admin_tok),
            Some(serde_json::json!({
                "tmdb_id": 83867,
                "candidates": [ep1_candidate]
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(failed_rep["delivered_count"], 0);
        assert_eq!(failed_rep["failed_count"], 1);
        assert!(state.store.list_episode_claims(10).await.unwrap().is_empty());

        // 2) After downloader recovers, retry succeeds and marks S01E01 grabbed
        dl.fail_next.store(false, Ordering::SeqCst);
        let (st, ok_rep) = send_json(
            &app,
            "POST",
            &format!("/api/subscriptions/{sub_id}/dispatch"),
            Some(&admin_tok),
            Some(serde_json::json!({
                "tmdb_id": 83867,
                "candidates": [ep1_candidate]
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(ok_rep["delivered_count"], 1);
        assert_eq!(ok_rep["failed_count"], 0);
        assert_eq!(dl.added_urls.lock().unwrap().len(), 1);

        // 3) Background subscription sweep searches registered sources and grabs S01E02
        state.config.write().subscription.enabled = true;
        let swept = crate::scheduler::run_subscription_sweep(&state).await;
        assert_eq!(swept, 1);
        assert_eq!(dl.added_urls.lock().unwrap().len(), 2);

        let wanted = state.store.list_wanted_items(sub_id).await.unwrap();
        assert_eq!(wanted.len(), 2);
        assert!(wanted.iter().all(|w| w.status == "grabbed"));
    }

    #[tokio::test]
    async fn epay_form_and_query_callback_validates_status_and_amount_and_legacy_302_route_exists() {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        state.config.write().system.payment_secret = "epay-sec".into();
        state.services.payment.seed_default_products().await.unwrap();
        state
            .services
            .economy
            .ensure_user_account("u-pay-form", "FormUser")
            .await
            .unwrap();
        let order = state
            .services
            .payment
            .create_order(&hexgate_services::CreateOrderRequest {
                product_id: "prod_month".into(),
                emby_user_id: "u-pay-form".into(),
                emby_user_name: "FormUser".into(),
                provider: "epay".into(),
                pay_type: "alipay".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        let app = build_router(state.clone());

        // 1. Form-urlencoded underpayment (money=1.00 < 15.00) must return 400
        let mut low_params = std::collections::BTreeMap::new();
        low_params.insert("out_trade_no".into(), order.order_id.clone());
        low_params.insert("trade_no".into(), "trd-low".into());
        low_params.insert("trade_status".into(), "TRADE_SUCCESS".into());
        low_params.insert("money".into(), "1.00".into());
        let low_sign = hexgate_services::sign_epay_params(&low_params, "epay-sec");
        let low_body = format!(
            "out_trade_no={}&trade_no=trd-low&trade_status=TRADE_SUCCESS&money=1.00&sign={low_sign}",
            order.order_id
        );
        let resp = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/public/pay/notify/epay")
                    .header("content-type", "application/x-www-form-urlencoded")
                    .body(Body::from(low_body))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(resp.status(), StatusCode::BAD_REQUEST);

        // 2. Non-TRADE_SUCCESS query callback is ignored without marking order paid
        let mut pend_params = std::collections::BTreeMap::new();
        pend_params.insert("out_trade_no".into(), order.order_id.clone());
        pend_params.insert("trade_no".into(), "trd-pend".into());
        pend_params.insert("trade_status".into(), "WAIT_BUYER_PAY".into());
        pend_params.insert("money".into(), "15.00".into());
        let pend_sign = hexgate_services::sign_epay_params(&pend_params, "epay-sec");
        let resp = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("GET")
                    .uri(format!(
                        "/api/public/pay/notify/epay?out_trade_no={}&trade_no=trd-pend&trade_status=WAIT_BUYER_PAY&money=15.00&sign={pend_sign}",
                        order.order_id
                    ))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(resp.status(), StatusCode::OK);
        assert_eq!(
            state
                .services
                .payment
                .get_order(&order.order_id)
                .await
                .unwrap()
                .unwrap()
                .pay_status,
            "unpaid"
        );

        // 3. Valid GET query callback with TRADE_SUCCESS + money=15.00 returns plain "success" and grants
        let mut ok_params = std::collections::BTreeMap::new();
        ok_params.insert("out_trade_no".into(), order.order_id.clone());
        ok_params.insert("trade_no".into(), "trd-ok-1".into());
        ok_params.insert("trade_status".into(), "TRADE_SUCCESS".into());
        ok_params.insert("money".into(), "15.00".into());
        let ok_sign = hexgate_services::sign_epay_params(&ok_params, "epay-sec");
        let resp = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("GET")
                    .uri(format!(
                        "/api/public/pay/notify/epay?out_trade_no={}&trade_no=trd-ok-1&trade_status=TRADE_SUCCESS&money=15.00&sign={ok_sign}",
                        order.order_id
                    ))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(resp.status(), StatusCode::OK);
        let raw_body = axum::body::to_bytes(resp.into_body(), 1024).await.unwrap();
        assert_eq!(raw_body.as_ref(), b"success");
        let paid = state
            .services
            .payment
            .get_order(&order.order_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(paid.pay_status, "paid");
        assert_eq!(paid.grant_status, "done");

        // 4. Legacy /strm/api/302 route is mounted (missing params -> 400, not 404)
        let resp = app
            .oneshot(
                Request::builder()
                    .method("GET")
                    .uri("/strm/api/302")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(resp.status(), StatusCode::BAD_REQUEST);
    }

    #[tokio::test]
    async fn wave4_plugins_downloaders_emby_webhook_notify_cookiecloud_and_filemanager() {
        let dir = tempfile::tempdir().unwrap();
        let media_dir = dir.path().join("media");
        std::fs::create_dir_all(&media_dir).unwrap();
        std::fs::write(media_dir.join("sample.mkv"), b"hello-video").unwrap();

        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        {
            let mut cfg = state.config.write();
            cfg.server.media_dir = media_dir.to_string_lossy().into_owned();
            cfg.system.webhook_api_key = "hook-secret-w4".into();
            cfg.emby_monitor.max_concurrent_ips = 1;
        }
        state.sync_runtime_from_config().unwrap();

        let app = build_router(state.clone());
        let (_, admin_login) = send_json(
            &app,
            "POST",
            "/api/login",
            None,
            Some(serde_json::json!({"username":"admin","password":"admin123"})),
        )
        .await;
        let admin_tok = admin_login["token"].as_str().unwrap().to_owned();

        // 1. LocalFsDriver root listing via FileManagerService works without hardcoded "0"
        let listed = state
            .services
            .filemanager
            .list("local", "/")
            .await
            .unwrap();
        assert_eq!(listed.len(), 1);
        assert_eq!(listed[0].name, "sample.mkv");

        // 2. Plugin instance CRUD hot-reloads downloader + masks/preserves secrets
        let (st, created) = send_json(
            &app,
            "POST",
            "/api/plugins/qbittorrent/instances",
            Some(&admin_tok),
            Some(serde_json::json!({
                "id": "qb-main",
                "name": "Home qB",
                "enabled": true,
                "base_url": "http://127.0.0.1:8080",
                "username": "admin",
                "password": "qb-real-password"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(created["instance"]["password"], "********");
        assert!(state.downloaders.contains_key("qb-main"));

        // PUT with masked password preserves original secret
        let (st, _) = send_json(
            &app,
            "PUT",
            "/api/plugins/qbittorrent/instances/qb-main",
            Some(&admin_tok),
            Some(serde_json::json!({
                "name": "Home qB Renamed",
                "enabled": true,
                "base_url": "http://127.0.0.1:8080",
                "username": "admin",
                "password": "********"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(
            state.config.read().plugins.instances[0].password,
            "qb-real-password"
        );

        let (st, plugins_list) = send_json(
            &app,
            "GET",
            "/api/plugins?category=downloader",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(plugins_list["instances"].as_array().unwrap().len(), 1);

        let (st, health) = send_json(
            &app,
            "GET",
            "/api/downloaders/landing-health",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(health["downloader_count"], 1);

        let (st, _) = send_json(
            &app,
            "DELETE",
            "/api/plugins/qbittorrent/instances/qb-main",
            Some(&admin_tok),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert!(!state.downloaders.contains_key("qb-main"));

        // 3. Notification test returns 400 when no channel is configured (never fake sent:true)
        let (st, _) = send_json(
            &app,
            "POST",
            "/api/notification/test",
            Some(&admin_tok),
            Some(serde_json::json!({"title":"check","body":"ping"})),
        )
        .await;
        assert_eq!(st, StatusCode::BAD_REQUEST);

        // 4. Native Emby Webhook JSON: 2 concurrent IPs triggers risk_alert; playback.stop removes session
        let (st, ev1) = send_json(
            &app,
            "POST",
            "/api/emby/event?api_key=hook-secret-w4",
            None,
            Some(serde_json::json!({
                "Event": "playback.start",
                "User": { "Id": "emby-u1", "Name": "Alice" },
                "Item": { "Id": "item-1", "Name": "Severance S02E01" },
                "Session": {
                    "Id": "sess-1",
                    "RemoteEndPoint": "1.2.3.4",
                    "Client": "Infuse",
                    "DeviceName": "Apple TV"
                }
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert!(ev1["risk_alert"].is_null());

        let (st, ev2) = send_json(
            &app,
            "POST",
            "/api/emby/event?api_key=hook-secret-w4",
            None,
            Some(serde_json::json!({
                "Event": "playback.start",
                "User": { "Id": "emby-u1", "Name": "Alice" },
                "Item": { "Id": "item-2", "Name": "Severance S02E02" },
                "Session": {
                    "Id": "sess-2",
                    "RemoteEndPoint": "5.6.7.8",
                    "Client": "VidHub",
                    "DeviceName": "iPhone"
                }
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(ev2["risk_alert"]["distinct_ips"], 2);

        let (st, stopped) = send_json(
            &app,
            "POST",
            "/api/emby/event?api_key=hook-secret-w4",
            None,
            Some(serde_json::json!({
                "Event": "playback.stop",
                "Session": { "Id": "sess-1" }
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(stopped["stopped"], true);
        assert_eq!(state.services.monitor.status().active_sessions, 1);

        // 5. PT CookieCloud config masks and preserves password
        let (st, saved_cc) = send_json(
            &app,
            "PUT",
            "/api/pt/cookie-sync/config",
            Some(&admin_tok),
            Some(serde_json::json!({
                "cookiecloud_enabled": true,
                "cookiecloud_url": "https://cc.example.com",
                "cookiecloud_uuid": "my-uuid",
                "cookiecloud_password": "cc-secret-password"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(saved_cc["data"]["cookiecloud_password"], "********");

        let (st, _) = send_json(
            &app,
            "PUT",
            "/api/pt/cookie-sync/config",
            Some(&admin_tok),
            Some(serde_json::json!({
                "cookiecloud_enabled": false,
                "cookiecloud_url": "https://cc.example.com",
                "cookiecloud_uuid": "my-uuid",
                "cookiecloud_password": "********"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(
            state.config.read().pt_cookie_sync.cookiecloud_password,
            "cc-secret-password"
        );

        // 6. PT candidate must NEVER leak to 115 offline when no downloader is registered
        let (st, sub) = send_json(
            &app,
            "POST",
            "/api/subscriptions",
            Some(&admin_tok),
            Some(serde_json::json!({
                "media": {
                    "id": 0,
                    "kind": "tv",
                    "tmdb_id": 95396,
                    "imdb_id": "",
                    "douban_id": "",
                    "title": "Severance",
                    "original_title": "Severance",
                    "year": 2022,
                    "status": "Returning Series",
                    "release_date": "2022-02-18",
                    "poster_path": "",
                    "backdrop_path": "",
                    "created_at": "",
                    "updated_at": ""
                },
                "target_storage_id": "115",
                "seasons_episodes": [[2, 1]]
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let sub_id = sub["id"].as_i64().unwrap();
        let (st, disp) = send_json(
            &app,
            "POST",
            &format!("/api/subscriptions/{sub_id}/dispatch"),
            Some(&admin_tok),
            Some(serde_json::json!({
                "tmdb_id": 95396,
                "candidates": [{
                    "fingerprint": "pt-leak-test",
                    "source_kind": "pt",
                    "title": "Severance.S02E01.2160p.WEB-DL.mkv",
                    "download_url": "https://tracker.example/download.php?id=123&passkey=secret",
                    "receive_code": "",
                    "size_bytes": 4000000000_i64,
                    "seeders": 30
                }]
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(disp["delivered_count"], 0);
        assert_eq!(disp["failed_count"], 1);
        assert!(state.store.list_episode_claims(10).await.unwrap().is_empty());

        // 7. Background media pipeline consumer processes queued jobs
        let (st, pipe_res) = send_json(
            &app,
            "POST",
            "/api/media-pipelines",
            Some(&admin_tok),
            Some(serde_json::json!({
                "media_type": "movie",
                "tmdb_id": 438631,
                "canonical_title": "Dune",
                "media_year": 2021
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let pipe_id = pipe_res["id"].as_i64().unwrap();
        let consumed = crate::scheduler::process_queued_media_pipelines(&state).await;
        assert_eq!(consumed, 1);
        let job = state
            .store
            .get_media_pipeline_job(pipe_id)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(job.status, "done");
    }
}
