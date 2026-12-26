//! Organizer, episode plans, media pipelines, link inspection, subscriptions, rules, sources & downloaders.

use std::sync::Arc;

use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, patch, post, put};
use axum::{Json, Router};
use hexgate_db::{MediaItemRow, MediaPipelineJobRow, SubscriptionRuleSetRow};
use hexgate_organizer::{parse_media_filename, OrganizerEngine, TmdbClient};
use hexgate_sources::SearchQuery;
use hexgate_subscription::{
    evaluate_upgrade, inspect_resource_links, CandidateInput, QualityPreference,
};
use serde::Deserialize;
use serde_json::{json, Value};
use uuid::Uuid;

use crate::auth::AdminAuth;
use crate::routes::api_err;
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        // Organizer & Episode Plans
        .route("/api/organizer/parse", post(organizer_parse))
        .route("/api/organizer/records", get(list_organizer_records))
        .route("/api/organizer/run", post(run_organizer))
        .route("/api/organizer/tmdb/search", get(organizer_tmdb_search))
        .route(
            "/api/organizer/records/{id}/reorganize",
            post(reorganize_record),
        )
        .route("/api/organizer/plans", get(list_episode_plans))
        .route("/api/organizer/plans/preview", post(preview_episode_plan))
        .route(
            "/api/organizer/plans/{plan_key}",
            patch(patch_episode_plan).delete(delete_episode_plan),
        )
        // Media Pipeline Jobs
        .route(
            "/api/media-pipelines",
            get(list_media_pipelines).post(create_media_pipeline),
        )
        .route("/api/media-pipelines/{id}", get(get_media_pipeline))
        .route("/api/media-pipelines/{id}/retry", post(retry_media_pipeline))
        .route(
            "/api/media-pipelines/{id}/release",
            post(release_media_pipeline),
        )
        // Link Inspect & Submit
        .route("/api/link/inspect", post(inspect_links))
        .route("/api/link/submit", post(submit_links))
        // Subscriptions, Smart Memory, Claims & Rules
        .route(
            "/api/subscriptions",
            get(list_subscriptions).post(create_subscription),
        )
        .route("/api/subscriptions/health", get(subscription_health))
        .route(
            "/api/subscriptions/smart-memory",
            get(get_smart_memory).patch(update_smart_memory),
        )
        .route("/api/subscriptions/claims", get(list_subscription_claims))
        .route(
            "/api/subscriptions/claims/{id}",
            delete(release_subscription_claim),
        )
        .route(
            "/api/subscriptions/candidates/evaluate",
            post(evaluate_candidate_upgrade),
        )
        .route(
            "/api/subscriptions/{id}",
            get(get_subscription_detail).delete(delete_subscription),
        )
        .route("/api/subscriptions/{id}/gaps", get(subscription_gaps))
        .route(
            "/api/subscriptions/{id}/dispatch",
            post(subscription_dispatch),
        )
        .route("/api/subscriptions/{id}/pause", post(pause_subscription))
        .route("/api/subscriptions/{id}/resume", post(resume_subscription))
        .route(
            "/api/subscriptions/{id}/episode-floor",
            post(apply_episode_floor),
        )
        .route(
            "/api/subscription-rules",
            get(list_subscription_rules).post(save_subscription_rule),
        )
        .route(
            "/api/subscription-rules/{id}",
            put(update_subscription_rule).delete(delete_subscription_rule),
        )
        // Discover, Sources & Downloaders
        .route(
            "/api/discover/search",
            get(discover_search_get).post(discover_search),
        )
        .route("/api/sources", get(list_sources))
        .route("/api/sources/search", post(discover_search))
        .route("/api/downloaders", get(list_downloaders))
        .route("/api/downloaders/tasks", get(list_downloader_tasks))
}

fn default_storage_115() -> String {
    "115".into()
}

#[derive(Deserialize)]
struct ParseReq {
    filename: String,
}

async fn organizer_parse(_auth: AdminAuth, Json(req): Json<ParseReq>) -> Json<Value> {
    Json(json!(parse_media_filename(&req.filename)))
}

async fn list_organizer_records(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_organizer_records(100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RunOrganizerReq {
    #[serde(default = "default_storage_115")]
    storage: String,
    source_dir: String,
    #[serde(default)]
    dry_run: bool,
}

async fn run_organizer(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RunOrganizerReq>,
) -> Response {
    let Some(driver) = state.drivers.get(&req.storage) else {
        return api_err(StatusCode::NOT_FOUND, format!("storage not found: {}", req.storage));
    };
    let org_cfg = state.config.read().organizer.clone();
    let engine = OrganizerEngine::new(state.store.clone(), state.events.clone(), org_cfg);
    match engine
        .organize_directory(driver, "manual", &req.source_dir, req.dry_run)
        .await
    {
        Ok(rep) => Json(rep).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct TmdbSearchQuery {
    query: String,
    #[serde(default = "default_media_movie")]
    media_type: String,
    year: Option<i32>,
}
fn default_media_movie() -> String {
    "movie".into()
}

async fn organizer_tmdb_search(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<TmdbSearchQuery>,
) -> Response {
    let org_cfg = state.config.read().organizer.clone();
    let client = TmdbClient::new(&org_cfg.tmdb_api_key, &org_cfg.tmdb_language);
    if !client.is_configured() {
        return Json(json!({ "configured": false, "match": null })).into_response();
    }
    match client.search(&q.media_type, &q.query, q.year).await {
        Ok(m) => Json(json!({ "configured": true, "match": m })).into_response(),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct ReorganizeReq {
    #[serde(default = "default_storage_115")]
    storage: String,
    corrected_tmdb_id: i64,
    corrected_title: String,
    season: Option<i32>,
    episode: Option<i32>,
}

async fn reorganize_record(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<ReorganizeReq>,
) -> Response {
    let Some(driver) = state.drivers.get(&req.storage) else {
        return api_err(StatusCode::NOT_FOUND, format!("storage not found: {}", req.storage));
    };
    let org_cfg = state.config.read().organizer.clone();
    let engine = OrganizerEngine::new(state.store.clone(), state.events.clone(), org_cfg);
    match engine
        .reorganize_record(
            driver,
            id,
            req.corrected_tmdb_id,
            &req.corrected_title,
            req.season,
            req.episode,
        )
        .await
    {
        Ok(new_path) => Json(json!({ "ok": true, "target_path": new_path })).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn list_episode_plans(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_episode_plans(200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct PreviewPlanReq {
    plan_key: String,
    media_title: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default = "default_tv")]
    media_type: String,
    files: Vec<(String, i64)>,
}
fn default_tv() -> String {
    "tv".into()
}

async fn preview_episode_plan(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<PreviewPlanReq>,
) -> Response {
    let org_cfg = state.config.read().organizer.clone();
    let engine = OrganizerEngine::new(state.store.clone(), state.events.clone(), org_cfg);
    match engine
        .preview_episode_plan(
            &req.plan_key,
            &req.media_title,
            req.tmdb_id,
            &req.media_type,
            &req.files,
        )
        .await
    {
        Ok(plans) => Json(plans).into_response(),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

#[derive(Deserialize)]
struct PatchPlanReq {
    file_path: String,
    selected: bool,
    library_season: i64,
    library_episode: i64,
    #[serde(default)]
    note: String,
}

async fn patch_episode_plan(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plan_key): Path<String>,
    Json(req): Json<PatchPlanReq>,
) -> Response {
    match state
        .store
        .patch_episode_plan(
            &plan_key,
            &req.file_path,
            req.selected,
            req.library_season,
            req.library_episode,
            &req.note,
        )
        .await
    {
        Ok(updated) => Json(json!({ "updated": updated })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_episode_plan(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plan_key): Path<String>,
) -> Response {
    match state.store.delete_episode_plan(&plan_key).await {
        Ok(deleted) => Json(json!({ "deleted": deleted })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_media_pipelines(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_media_pipeline_jobs(100).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct CreatePipelineReq {
    #[serde(default)]
    origin: String,
    #[serde(default = "default_media_movie")]
    media_type: String,
    #[serde(default)]
    tmdb_id: i64,
    canonical_title: String,
    #[serde(default)]
    media_year: i64,
}

async fn create_media_pipeline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreatePipelineReq>,
) -> Response {
    let job = MediaPipelineJobRow {
        id: 0,
        correlation_id: format!("pipe_{}", Uuid::now_v7().simple()),
        identity_mode: "tmdb".into(),
        origin: if req.origin.is_empty() { "manual".into() } else { req.origin },
        subscription_id: 0,
        media_request_id: 0,
        media_type: req.media_type,
        tmdb_id: req.tmdb_id,
        canonical_title: req.canonical_title.clone(),
        original_title: req.canonical_title,
        media_year: req.media_year,
        season_number: None,
        start_episode_number: 0,
        total_episode_count: 1,
        organizer_task_index: 0,
        strm_task_indexes_json: "[0]".into(),
        auto_organize: true,
        auto_generate_strm: true,
        overwrite_existing: false,
        snapshot_id: 0,
        stage: "ingest".into(),
        status: "queued".into(),
        error_code: String::new(),
        error_message: String::new(),
        attempts: 0,
        last_attempt_at: None,
        created_at: String::new(),
        updated_at: String::new(),
    };
    match state.store.create_media_pipeline_job(&job).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_media_pipeline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.store.get_media_pipeline_job(id).await {
        Ok(Some(job)) => Json(job).into_response(),
        Ok(None) => api_err(StatusCode::NOT_FOUND, "pipeline job not found"),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn retry_media_pipeline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let org_cfg = state.config.read().organizer.clone();
    let engine = OrganizerEngine::new(state.store.clone(), state.events.clone(), org_cfg);
    match engine.retry_pipeline_job(id).await {
        Ok(()) => Json(json!({ "retried": true, "id": id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn release_media_pipeline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let org_cfg = state.config.read().organizer.clone();
    let engine = OrganizerEngine::new(state.store.clone(), state.events.clone(), org_cfg);
    match engine.release_pipeline_job(id).await {
        Ok(()) => Json(json!({ "released": true, "id": id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct InspectLinkReq {
    text: String,
}

async fn inspect_links(_auth: AdminAuth, Json(req): Json<InspectLinkReq>) -> Json<Value> {
    let links = inspect_resource_links(&req.text);
    Json(json!({ "count": links.len(), "links": links }))
}

#[derive(Deserialize)]
struct SubmitLinkReq {
    text: String,
    #[serde(default = "default_storage_115")]
    storage: String,
    #[serde(default)]
    target_dir: String,
}

async fn submit_links(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SubmitLinkReq>,
) -> Response {
    let links = inspect_resource_links(&req.text);
    let mut submitted = 0usize;
    let mut errors = Vec::new();
    let mut seen_shares: std::collections::HashSet<(String, String)> =
        std::collections::HashSet::new();
    let mut seen_offline: std::collections::HashSet<String> = std::collections::HashSet::new();
    let mut offline_urls: Vec<String> = Vec::new();

    // Resolve target directory once for the whole pasted batch.
    let resolved_dir = if links
        .iter()
        .any(|l| matches!(l.kind.as_str(), "115_share" | "magnet" | "ed2k"))
    {
        match resolve_target_dir_id(&state, &req.storage, &req.target_dir).await {
            Ok(id) => id,
            Err(e) => {
                return Json(json!({
                    "detected": links.len(),
                    "submitted": 0,
                    "errors": [e.to_string()],
                }))
                .into_response();
            }
        }
    } else {
        req.target_dir.clone()
    };

    for link in &links {
        match link.kind.as_str() {
            "115_share" => {
                let key = (
                    link.share_code.trim().to_owned(),
                    link.receive_code.trim().to_owned(),
                );
                if !seen_shares.insert(key) {
                    continue;
                }
                match state
                    .services
                    .filemanager
                    .share_transfer(
                        &req.storage,
                        &link.share_code,
                        &link.receive_code,
                        &resolved_dir,
                    )
                    .await
                {
                    Ok(()) => submitted += 1,
                    Err(e) => errors.push(e.to_string()),
                }
            }
            "magnet" | "ed2k" => {
                let trimmed = link.url.trim().to_owned();
                if !trimmed.is_empty() && seen_offline.insert(trimmed.clone()) {
                    offline_urls.push(trimmed);
                }
            }
            _ => {
                submitted += 1;
            }
        }
    }

    if !offline_urls.is_empty() {
        match state
            .services
            .filemanager
            .add_offline_batch(&req.storage, &offline_urls, &resolved_dir)
            .await
        {
            Ok(_) => submitted += offline_urls.len(),
            Err(e) => errors.push(e.to_string()),
        }
    }

    Json(json!({ "detected": links.len(), "submitted": submitted, "errors": errors })).into_response()
}

// =============================================================================
// Subscriptions, Smart Memory, Claims & Rules
// =============================================================================

async fn list_subscriptions(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_subscriptions().await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn subscription_health(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let subs = state.store.list_subscriptions().await.unwrap_or_default();
    let claims = state.store.list_episode_claims(100).await.unwrap_or_default();
    let source_count = state.sources.len();
    let downloader_count = state.downloaders.len();
    let has_115 = state.drivers.default_115().is_some();

    let sources_ok = source_count > 0;
    let delivery_ok = downloader_count > 0 || has_115;
    let status = if sources_ok && delivery_ok {
        "healthy"
    } else if sources_ok || delivery_ok {
        "degraded"
    } else {
        "attention"
    };
    let narrative = if status == "healthy" {
        format!(
            "订阅系统就绪：已接入 {source_count} 个资源源、{downloader_count} 个下载器，当前追踪 {} 项订阅。",
            subs.len()
        )
    } else {
        "尚未完整配置资源源或下载/115投递通道，请在设置中补充。".to_owned()
    };

    let checks = vec![
        json!({
            "key": "sources",
            "label": "资源搜索源",
            "status": if sources_ok { "ok" } else { "warn" },
            "detail": format!("{source_count} 个已启用"),
        }),
        json!({
            "key": "downloaders",
            "label": "下载与投递通道",
            "status": if delivery_ok { "ok" } else { "warn" },
            "detail": format!("{downloader_count} 个下载器 / 115 {}", if has_115 { "在线" } else { "未接入" }),
        }),
        json!({
            "key": "claims",
            "label": "剧集防重锁",
            "status": "ok",
            "detail": format!("{} 条活跃锁定", claims.len()),
        }),
    ];

    Json(json!({
        "ok": true,
        "status": status,
        "narrative": narrative,
        "checks": checks,
        "subscription_count": subs.len(),
        "active_claims": claims.len(),
        "source_count": source_count,
        "downloader_count": downloader_count,
    }))
    .into_response()
}

#[derive(Deserialize)]
struct CreateSubReq {
    media: MediaItemRow,
    #[serde(default = "default_storage_115")]
    target_storage_id: String,
    #[serde(default)]
    seasons_episodes: Vec<(i64, i64)>,
}

async fn create_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateSubReq>,
) -> Response {
    match state
        .subscription
        .subscribe_media(&req.media, &req.seasons_episodes, &req.target_storage_id)
        .await
    {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_subscription_detail(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let sub = match state.store.get_subscription(id).await {
        Ok(Some(s)) => s,
        Ok(None) => return api_err(StatusCode::NOT_FOUND, "subscription not found"),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    let wanted = state.store.list_wanted_items(id).await.unwrap_or_default();
    Json(json!({ "subscription": sub, "wanted": wanted })).into_response()
}

async fn pause_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.pause_subscription(id).await {
        Ok(()) => Json(json!({ "status": "paused" })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn resume_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.resume_subscription(id).await {
        Ok(()) => Json(json!({ "status": "active" })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.delete_subscription(id).await {
        Ok(n) => Json(json!({ "deleted": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct EpisodeFloorReq {
    season: i64,
    min_episode: i64,
}

async fn apply_episode_floor(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<EpisodeFloorReq>,
) -> Response {
    match state
        .subscription
        .apply_episode_floor(id, req.season, req.min_episode)
        .await
    {
        Ok(skipped) => Json(json!({ "skipped": skipped })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn subscription_gaps(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.compute_gaps(id).await {
        Ok(gaps) => Json(gaps).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct DispatchReq {
    #[serde(default)]
    tmdb_id: i64,
    candidates: Vec<CandidateInput>,
    #[serde(default)]
    pref: QualityPreference,
}

#[derive(Debug, Clone, serde::Serialize)]
pub(crate) struct DeliveryAttemptOutcome {
    pub season: i64,
    pub episode: i64,
    pub title: String,
    pub method: String,
    pub status: String,
    pub detail: String,
}

#[derive(Debug, Clone, serde::Serialize)]
pub(crate) struct SubscriptionDispatchOutcome {
    pub subscription_id: i64,
    pub gaps_found: usize,
    pub claimed_episodes: Vec<(i64, i64)>,
    pub skipped_already_claimed: usize,
    pub best_candidates: Vec<hexgate_subscription::ScoredCandidate>,
    pub delivered_count: usize,
    pub failed_count: usize,
    pub deliveries: Vec<DeliveryAttemptOutcome>,
}

async fn resolve_target_dir_id(
    state: &AppState,
    storage: &str,
    default_save_dir: &str,
) -> hexgate_core::Result<String> {
    let trimmed = default_save_dir.trim();
    if trimmed.is_empty() || trimmed == "/" {
        if let Some(driver) = state.drivers.get(storage).or_else(|| state.drivers.default_115())
            && let Ok(root) = driver.get_dir_by_path("/").await
        {
            return Ok(root.id);
        }
        return Ok("0".to_owned());
    }
    if trimmed.starts_with('/') {
        let driver = state
            .drivers
            .get(storage)
            .or_else(|| state.drivers.default_115())
            .ok_or_else(|| {
                hexgate_core::HexError::NotFound(format!(
                    "storage driver not configured to resolve save dir {trimmed}"
                ))
            })?;
        let dir = driver.get_dir_by_path(trimmed).await.map_err(|e| {
            hexgate_core::HexError::NotFound(format!(
                "failed to resolve target save_dir '{trimmed}' on storage '{storage}': {e}"
            ))
        })?;
        return Ok(dir.id);
    }
    Ok(trimmed.to_owned())
}

fn is_pt_protected_candidate(scored: &hexgate_subscription::ScoredCandidate, url: &str) -> bool {
    if scored.input.source_kind.eq_ignore_ascii_case("pt") {
        return true;
    }
    let lower = url.to_ascii_lowercase();
    lower.contains("passkey=")
        || lower.contains("downhash=")
        || lower.contains("download.php?")
        || (lower.ends_with(".torrent") && !lower.contains("mikanani.me"))
}

pub(crate) async fn execute_subscription_dispatch(
    state: &AppState,
    sub_id: i64,
    tmdb_id: i64,
    candidates: &[CandidateInput],
    pref: &QualityPreference,
) -> hexgate_core::Result<SubscriptionDispatchOutcome> {
    let sub = state
        .store
        .get_subscription(sub_id)
        .await?
        .ok_or_else(|| hexgate_core::HexError::NotFound(format!("subscription {sub_id} not found")))?;

    let effective_tmdb_id = if tmdb_id > 0 {
        tmdb_id
    } else {
        state
            .store
            .get_media_item(sub.media_item_id)
            .await?
            .map(|m| m.tmdb_id)
            .unwrap_or(0)
    };

    let plan = state
        .subscription
        .plan_dispatch(sub_id, effective_tmdb_id, candidates, pref)
        .await?;

    let target_storage = if sub.target_storage_id.trim().is_empty() {
        "115"
    } else {
        sub.target_storage_id.trim()
    };
    let default_save_dir = state.config.read().subscription.default_save_dir.clone();
    let save_dir_opt = (!default_save_dir.trim().is_empty()).then_some(default_save_dir.as_str());

    let mut delivered_count = 0usize;
    let mut failed_count = 0usize;
    let mut deliveries = Vec::with_capacity(plan.best_candidates.len());

    enum PlannedDelivery {
        Share {
            share_code: String,
            pwd: String,
        },
        Offline115 {
            url: String,
        },
        Downloader {
            dl: Arc<dyn hexgate_sources::DownloaderClient>,
            url: String,
        },
        ImmediateErr {
            method: String,
            err: String,
        },
    }

    let explicit_dl: Option<Arc<dyn hexgate_sources::DownloaderClient>> =
        if !sub.downloader_id.trim().is_empty() {
            state
                .downloaders
                .get(sub.downloader_id.trim())
                .map(|e| e.value().clone())
        } else {
            None
        };
    let fallback_dl: Option<Arc<dyn hexgate_sources::DownloaderClient>> = if explicit_dl.is_none() {
        state.downloaders.iter().next().map(|e| e.value().clone())
    } else {
        None
    };
    let has_target_driver = state.drivers.get(target_storage).is_some();

    let mut planned: Vec<(i64, i64, &hexgate_subscription::ScoredCandidate, PlannedDelivery)> =
        Vec::with_capacity(plan.best_candidates.len());
    let mut needs_dir_id = false;
    let mut distinct_offline_urls: Vec<String> = Vec::new();
    let mut seen_offline_urls: std::collections::HashSet<String> = std::collections::HashSet::new();

    for ((season, episode), scored) in plan
        .claimed_episodes
        .iter()
        .zip(plan.best_candidates.iter())
    {
        let url = scored.input.download_url.trim();
        let inspected = inspect_resource_links(url);
        let share_link = inspected.iter().find(|l| l.kind == "115_share");

        let action = if let Some(link) = share_link {
            needs_dir_id = true;
            let pwd = if !link.receive_code.is_empty() {
                link.receive_code.clone()
            } else {
                scored.input.receive_code.trim().to_owned()
            };
            PlannedDelivery::Share {
                share_code: link.share_code.clone(),
                pwd,
            }
        } else if !url.is_empty() {
            let is_pt = is_pt_protected_candidate(scored, url);
            if let Some(dl) = explicit_dl.clone() {
                PlannedDelivery::Downloader {
                    dl,
                    url: url.to_owned(),
                }
            } else if is_pt {
                if let Some(dl) = fallback_dl.clone() {
                    PlannedDelivery::Downloader {
                        dl,
                        url: url.to_owned(),
                    }
                } else {
                    PlannedDelivery::ImmediateErr {
                        method: "pt_blocked_115".to_owned(),
                        err: "PT candidates must use a local downloader (never 115 offline) and no downloader is configured".to_owned(),
                    }
                }
            } else if has_target_driver
                && (url.starts_with("magnet:")
                    || url.starts_with("ed2k://")
                    || url.starts_with("http://")
                    || url.starts_with("https://"))
            {
                needs_dir_id = true;
                if seen_offline_urls.insert(url.to_owned()) {
                    distinct_offline_urls.push(url.to_owned());
                }
                PlannedDelivery::Offline115 {
                    url: url.to_owned(),
                }
            } else if let Some(dl) = fallback_dl.clone() {
                PlannedDelivery::Downloader {
                    dl,
                    url: url.to_owned(),
                }
            } else {
                PlannedDelivery::ImmediateErr {
                    method: "none".to_owned(),
                    err: "no storage driver or downloader configured for delivery".to_owned(),
                }
            }
        } else {
            PlannedDelivery::ImmediateErr {
                method: "none".to_owned(),
                err: "candidate missing download_url".to_owned(),
            }
        };
        planned.push((*season, *episode, scored, action));
    }

    // Resolve the cloud save directory at most once per dispatch batch.
    let resolved_dir_res: Option<std::result::Result<String, String>> = if needs_dir_id {
        Some(
            resolve_target_dir_id(state, target_storage, &default_save_dir)
                .await
                .map_err(|e| e.to_string()),
        )
    } else {
        None
    };

    // Submit all distinct 115 offline URLs in a single batched call (1 sign + 1 batch submit).
    let offline_batch_res: Option<std::result::Result<std::collections::HashMap<String, String>, String>> =
        if !distinct_offline_urls.is_empty() {
            match resolved_dir_res.as_ref() {
                Some(Ok(dir_id)) => match state
                    .services
                    .filemanager
                    .add_offline_batch(target_storage, &distinct_offline_urls, dir_id)
                    .await
                {
                    Ok(ids) => {
                        let mut map = std::collections::HashMap::with_capacity(distinct_offline_urls.len());
                        for (idx, u) in distinct_offline_urls.iter().enumerate() {
                            let tid = ids
                                .get(idx)
                                .filter(|s| !s.is_empty())
                                .cloned()
                                .unwrap_or_else(|| "queued".to_owned());
                            map.insert(u.clone(), tid);
                        }
                        Some(Ok(map))
                    }
                    Err(e) => Some(Err(e.to_string())),
                },
                Some(Err(e)) => Some(Err(e.clone())),
                None => Some(Err("target save dir unresolved".to_owned())),
            }
        } else {
            None
        };

    // Deduplicate identical 115 share links across multi-episode season packs within one dispatch.
    let mut share_cache: std::collections::HashMap<(String, String), std::result::Result<String, String>> =
        std::collections::HashMap::new();

    for (season, episode, scored, action) in planned {
        let (method, delivery_res): (String, std::result::Result<String, String>) = match action {
            PlannedDelivery::Share { share_code, pwd } => {
                let key = (share_code.clone(), pwd.clone());
                let res = if let Some(cached) = share_cache.get(&key) {
                    cached.clone()
                } else {
                    let computed = match resolved_dir_res.as_ref() {
                        Some(Ok(dir_id)) => state
                            .services
                            .filemanager
                            .share_transfer(target_storage, &share_code, &pwd, dir_id)
                            .await
                            .map(|()| format!("share:{share_code}"))
                            .map_err(|e| e.to_string()),
                        Some(Err(e)) => Err(e.clone()),
                        None => Err("target save dir unresolved".to_owned()),
                    };
                    share_cache.insert(key, computed.clone());
                    computed
                };
                ("115_share".to_owned(), res)
            }
            PlannedDelivery::Offline115 { url } => {
                let res = match offline_batch_res.as_ref() {
                    Some(Ok(map)) => Ok(map
                        .get(&url)
                        .cloned()
                        .unwrap_or_else(|| "queued".to_owned())),
                    Some(Err(e)) => Err(e.clone()),
                    None => Err("offline batch not executed".to_owned()),
                };
                ("115_offline".to_owned(), res)
            }
            PlannedDelivery::Downloader { dl, url } => {
                let m = format!("downloader:{}", dl.id());
                let res = dl
                    .add_url(&url, save_dir_opt, Some("hexgate"))
                    .await
                    .map(|()| "queued".to_owned())
                    .map_err(|e| e.to_string());
                (m, res)
            }
            PlannedDelivery::ImmediateErr { method, err } => (method, Err(err)),
        };

        match delivery_res {
            Ok(detail) => {
                let _ = state
                    .store
                    .mark_wanted_item_grabbed(sub_id, season, episode, &scored.input.fingerprint)
                    .await;
                delivered_count += 1;
                deliveries.push(DeliveryAttemptOutcome {
                    season,
                    episode,
                    title: scored.input.title.clone(),
                    method,
                    status: "delivered".into(),
                    detail,
                });
            }
            Err(err_msg) => {
                // Release episode claim on delivery failure so the next sweep can retry cleanly.
                let scope_key = format!("tmdb:{effective_tmdb_id}:s{season}");
                let _ = state.store.release_episode_claim(&scope_key, episode).await;
                failed_count += 1;
                deliveries.push(DeliveryAttemptOutcome {
                    season,
                    episode,
                    title: scored.input.title.clone(),
                    method,
                    status: "failed".into(),
                    detail: err_msg,
                });
            }
        }
    }

    if delivered_count > 0 || failed_count > 0 {
        state.events.publish(
            "subscription.dispatched",
            json!({
                "subscription_id": sub_id,
                "delivered": delivered_count,
                "failed": failed_count,
            }),
        );
    }

    Ok(SubscriptionDispatchOutcome {
        subscription_id: plan.subscription_id,
        gaps_found: plan.gaps_found,
        claimed_episodes: plan.claimed_episodes,
        skipped_already_claimed: plan.skipped_already_claimed,
        best_candidates: plan.best_candidates,
        delivered_count,
        failed_count,
        deliveries,
    })
}

async fn subscription_dispatch(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<DispatchReq>,
) -> Response {
    match execute_subscription_dispatch(&state, id, req.tmdb_id, &req.candidates, &req.pref).await {
        Ok(outcome) => Json(outcome).into_response(),
        Err(hexgate_core::HexError::NotFound(msg)) => api_err(StatusCode::NOT_FOUND, msg),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_smart_memory(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.get_smart_memory().await {
        Ok(mem) => Json(mem).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct UpdateSmartMemoryReq {
    #[serde(default = "default_empty_arr")]
    watchable_languages_json: String,
    #[serde(default = "default_empty_obj")]
    defaults_json: String,
    #[serde(default = "default_empty_obj")]
    habits_json: String,
}
fn default_empty_arr() -> String {
    "[]".into()
}
fn default_empty_obj() -> String {
    "{}".into()
}

async fn update_smart_memory(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<UpdateSmartMemoryReq>,
) -> Response {
    match state
        .store
        .update_smart_memory(
            &req.watchable_languages_json,
            &req.defaults_json,
            &req.habits_json,
        )
        .await
    {
        Ok(mem) => Json(mem).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_subscription_claims(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_episode_claims(200).await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn release_subscription_claim(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.store.release_episode_claim_by_id(id).await {
        Ok(deleted) => Json(json!({ "released": deleted })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct EvaluateUpgradeReq {
    current_filename: String,
    candidate: CandidateInput,
    #[serde(default)]
    pref: QualityPreference,
    #[serde(default)]
    cutoff_score: Option<i32>,
    #[serde(default = "default_min_delta")]
    min_delta: i32,
}
fn default_min_delta() -> i32 {
    10
}

async fn evaluate_candidate_upgrade(
    _auth: AdminAuth,
    Json(req): Json<EvaluateUpgradeReq>,
) -> Json<Value> {
    let decision = evaluate_upgrade(
        &req.current_filename,
        &req.candidate,
        &req.pref,
        req.min_delta,
        req.cutoff_score,
    );
    Json(json!(decision))
}

async fn list_subscription_rules(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_subscription_rule_sets().await {
        Ok(rows) => Json(rows).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn save_subscription_rule(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(rule): Json<SubscriptionRuleSetRow>,
) -> Response {
    match state.store.save_subscription_rule_set(&rule).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn update_subscription_rule(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(mut rule): Json<SubscriptionRuleSetRow>,
) -> Response {
    rule.id = id;
    match state.store.save_subscription_rule_set(&rule).await {
        Ok(saved_id) => Json(json!({ "id": saved_id })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_subscription_rule(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.store.delete_subscription_rule_set(id).await {
        Ok(deleted) => Json(json!({ "deleted": deleted })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Discover, Sources & Downloaders
// =============================================================================

#[derive(Deserialize)]
struct DiscoverGetQuery {
    #[serde(default)]
    q: String,
}

async fn discover_search_get(
    auth: AdminAuth,
    state: State<AppState>,
    Query(q): Query<DiscoverGetQuery>,
) -> Json<Value> {
    discover_search(
        auth,
        state,
        Json(SearchQuery {
            keyword: q.q,
            ..Default::default()
        }),
    )
    .await
}

async fn discover_search(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(query): Json<SearchQuery>,
) -> Json<Value> {
    let mut results = Vec::new();
    let sources: Vec<Arc<dyn hexgate_sources::ResourceSource>> =
        state.sources.iter().map(|e| e.value().clone()).collect();
    for src in sources {
        if let Ok(items) = src.search(&query).await {
            results.extend(items);
        }
    }
    Json(json!({ "count": results.len(), "items": results }))
}

async fn list_sources(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let items: Vec<Value> = state
        .sources
        .iter()
        .map(|e| json!({ "id": e.key(), "kind": e.value().kind() }))
        .collect();
    Json(json!({ "sources": items }))
}

async fn list_downloaders(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let items: Vec<Value> = state
        .downloaders
        .iter()
        .map(|e| json!({ "id": e.key(), "kind": e.value().kind() }))
        .collect();
    Json(json!({ "downloaders": items }))
}

#[derive(Deserialize, Default)]
struct DownloaderTasksQuery {
    #[serde(default)]
    downloader_id: String,
}

async fn list_downloader_tasks(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DownloaderTasksQuery>,
) -> Json<Value> {
    let filter_id = q.downloader_id.trim();
    let mut tasks = Vec::new();
    let dls: Vec<_> = state
        .downloaders
        .iter()
        .filter(|e| filter_id.is_empty() || e.key() == filter_id)
        .map(|e| (e.key().clone(), e.value().clone()))
        .collect();
    for (id, dl) in dls {
        if let Ok(list) = dl.list_tasks().await {
            for t in list {
                tasks.push(json!({ "downloader_id": id, "task": t }));
            }
        }
    }
    Json(json!({ "tasks": tasks }))
}
