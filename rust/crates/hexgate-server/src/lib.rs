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

pub use routes::build_router;
pub use scheduler::spawn_background_scheduler;
pub use state::AppState;

/// Boot a standalone Hexgate Rust HTTP server (302 engine + full REST API + scheduler).
pub async fn run_server(config_path: PathBuf, db_path: PathBuf) -> Result<()> {
    let db = Database::open(&db_path).await?;
    let state = AppState::initialize(config_path, db).await?;
    let listen_addr = state.config.read().server.listen_addr.clone();
    let _scheduler = spawn_background_scheduler(state.clone());

    let app = build_router(state);
    let listener = TcpListener::bind(&listen_addr).await?;
    info!(%listen_addr, "hexgate-rs listening (native Axum 302 engine + REST API)");
    axum::serve(listener, app).await?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::body::Body;
    use axum::http::{header, Request, StatusCode};
    use tower::ServiceExt;

    #[tokio::test]
    async fn end_to_end_http_login_dashboard_parse_and_checkin() {
        let dir = tempfile::tempdir().unwrap();
        let cfg_path = dir.path().join("config.yaml");
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(cfg_path, db).await.unwrap();
        let app = build_router(state);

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

        // 5. User portal login + check-in
        let ulogin = app
            .clone()
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri("/api/public/my/login")
                    .header(header::CONTENT_TYPE, "application/json")
                    .body(Body::from(
                        r#"{"emby_user_id":"emby-42","emby_user_name":"neo"}"#,
                    ))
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
}
