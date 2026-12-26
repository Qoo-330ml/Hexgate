//! Organizer, direct target planning, local organizer, episode plans, media pipelines,
//! TMDB/Douban media discovery, link inspection/transfer, subscriptions, rules & sources.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::Arc;

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::Response;
use axum::routing::{delete, get, patch, post, put};
use axum::{Json, Router};
use chrono::Utc;
use hexgate_core::config::OrganizerTaskConfig;
use hexgate_db::{
    normalize_organizer_correction_title, DownloadEpisodePlanRow, MediaItemRow,
    MediaPipelineJobRow, MediaSeasonRow, OrganizerCorrectionRow, OrganizerRecordQuery,
    SubscriptionActivityRow, SubscriptionRuleSetRow,
};
use hexgate_organizer::{
    build_download_episode_plan, enrich_episode_plan_meta, parse_media_filename,
    plan_direct_targets, DirectTargetInput, EpisodePlanBuildInput, EpisodePlanFileInput,
    LocalOrganizer, LocalOrganizerOptions, ManualReorganizeRequest, OrganizeRunOptions,
    OrganizerEngine, TmdbDiscoverItem,
};
use hexgate_sources::SearchQuery;
use hexgate_subscription::{
    evaluate_upgrade, inspect_resource_links, load_pinned_shares, load_smart_memory,
    save_pinned_shares, save_smart_memory_optimistic, CandidateInput, EpisodeCap, PinnedShare,
    QualityPreference, SmartMemoryView,
};
use hexgate_upload::TaskKind;
use serde::Deserialize;
use serde_json::{json, Value};
use uuid::Uuid;

use crate::auth::AdminAuth;
use crate::routes::{api_err, api_ok};
use crate::state::AppState;

pub fn routes() -> Router<AppState> {
    Router::new()
        // Media Discovery (TMDB + Douban fallback — P0-13 fixed!)
        .route(
            "/api/discover/search",
            get(discover_search_get).post(discover_search_post),
        )
        .route("/api/discover/detail", get(discover_detail))
        .route("/api/discover/trending", get(discover_trending))
        // Organizer, Multi-Task Runtime, Direct-Plan, Local & Corrections
        .route("/api/organizer/parse", post(organizer_parse))
        .route("/api/organizer/status", get(organizer_status))
        .route("/api/organizer/records", get(list_organizer_records))
        .route("/api/organizer/run", post(run_organizer))
        .route("/api/organizer/cancel", post(cancel_organizer))
        .route("/api/organizer/tasks/{index}/run", post(run_organizer_task))
        .route(
            "/api/organizer/tasks/{index}/cancel",
            post(cancel_organizer_task),
        )
        .route("/api/organizer/local/run", post(run_local_organizer))
        .route("/api/organizer/tmdb/search", get(organizer_tmdb_search))
        .route(
            "/api/organizer/records/{id}/reorganize",
            post(reorganize_record),
        )
        .route(
            "/api/organizer/direct-plan",
            post(direct_plan_preview),
        )
        .route(
            "/api/organizer/direct-plan/preview",
            post(direct_plan_preview),
        )
        .route(
            "/api/organizer/direct-plan/execute",
            post(direct_plan_execute),
        )
        .route(
            "/api/organizer/corrections",
            get(list_organizer_corrections).post(upsert_organizer_correction),
        )
        .route(
            "/api/organizer/corrections/{id}",
            delete(delete_organizer_correction),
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
        .route(
            "/api/media-pipelines/{id}",
            get(get_media_pipeline).delete(delete_media_pipeline),
        )
        .route("/api/media-pipelines/{id}/retry", post(retry_media_pipeline))
        .route(
            "/api/media-pipelines/{id}/release",
            post(release_media_pipeline),
        )
        .route(
            "/api/media-pipelines/{id}/cancel",
            post(release_media_pipeline),
        )
        // Link Inspect, Submit & Transfer
        .route("/api/link/inspect", post(inspect_links))
        .route("/api/link/submit", post(submit_links))
        .route("/api/link/transfer", post(submit_links))
        // Resource Sources
        .route("/api/sources", get(list_sources))
        .route(
            "/api/sources/order",
            get(get_source_order).put(update_source_order),
        )
        .route("/api/sources/search-meta", get(get_source_search_meta))
        .route("/api/sources/search", post(search_sources))
        .route("/api/sources/feed", get(fetch_sources_feed).post(fetch_sources_feed))
        .route("/api/sources/diagnose", post(diagnose_sources))
        .route("/api/sources/share-preview", post(preview_source_share))
        .route("/api/sources/dispatch", post(dispatch_source_item))
        // Subscriptions — global routes
        .route(
            "/api/subscriptions",
            get(list_subscriptions).post(create_subscription),
        )
        .route("/api/subscriptions/health", get(subscription_health))
        .route(
            "/api/subscriptions/settings",
            get(get_subscription_settings).put(put_subscription_settings),
        )
        .route("/api/subscriptions/prepare", post(prepare_subscription))
        .route(
            "/api/subscriptions/smart-memory",
            get(get_smart_memory)
                .put(update_smart_memory)
                .patch(update_smart_memory),
        )
        .route(
            "/api/subscriptions/rule-sets",
            get(list_subscription_rules).post(save_subscription_rule),
        )
        .route(
            "/api/subscriptions/rule-sets/{id}",
            put(update_subscription_rule).delete(delete_subscription_rule),
        )
        .route(
            "/api/subscription-rules",
            get(list_subscription_rules).post(save_subscription_rule),
        )
        .route(
            "/api/subscription-rules/{id}",
            put(update_subscription_rule).delete(delete_subscription_rule),
        )
        .route("/api/subscriptions/claims", get(list_subscription_claims))
        .route(
            "/api/subscriptions/claims/{id}",
            delete(release_subscription_claim),
        )
        .route(
            "/api/subscriptions/candidates",
            get(list_subscription_candidates),
        )
        .route(
            "/api/subscriptions/candidates/evaluate",
            post(evaluate_candidate_upgrade),
        )
        .route(
            "/api/subscriptions/candidates/ingest",
            post(ingest_subscription_candidates),
        )
        .route(
            "/api/subscriptions/feed-demand",
            get(get_subscription_feed_demand),
        )
        .route(
            "/api/subscriptions/poll-feeds",
            post(poll_subscription_feeds),
        )
        .route("/api/subscriptions/poll-pt", post(poll_subscription_pt))
        .route(
            "/api/subscriptions/poll-organizing",
            post(poll_subscription_organizing),
        )
        .route(
            "/api/subscriptions/schedule",
            get(get_subscription_schedule),
        )
        .route(
            "/api/subscriptions/schedule/reschedules",
            get(get_subscription_schedule_reschedules),
        )
        .route(
            "/api/subscriptions/refresh-metadata",
            post(refresh_subscription_metadata),
        )
        .route(
            "/api/subscriptions/activities",
            get(list_all_subscription_activities),
        )
        .route(
            "/api/subscriptions/notices",
            get(list_all_subscription_notices),
        )
        .route(
            "/api/subscriptions/notices/{id}/read",
            post(mark_subscription_notice_read),
        )
        // Subscriptions — per-subscription routes
        .route(
            "/api/subscriptions/{id}",
            get(get_subscription_detail)
                .put(update_subscription)
                .delete(delete_subscription),
        )
        .route("/api/subscriptions/{id}/gaps", get(subscription_gaps))
        .route(
            "/api/subscriptions/{id}/dispatch",
            post(subscription_dispatch),
        )
        .route(
            "/api/subscriptions/{id}/manual-dispatch",
            post(subscription_dispatch),
        )
        .route(
            "/api/subscriptions/{id}/search-now",
            post(search_subscription_now),
        )
        .route("/api/subscriptions/{id}/pause", post(pause_subscription))
        .route("/api/subscriptions/{id}/resume", post(resume_subscription))
        .route(
            "/api/subscriptions/{id}/reconcile",
            post(reconcile_subscription_now),
        )
        .route(
            "/api/subscriptions/{id}/smart-memory",
            get(get_sub_smart_memory).put(put_sub_smart_memory),
        )
        .route(
            "/api/subscriptions/{id}/pinned-shares",
            get(list_sub_pinned_shares)
                .post(add_sub_pinned_share)
                .delete(delete_sub_pinned_share),
        )
        .route(
            "/api/subscriptions/{id}/share-watch-now",
            post(watch_sub_pinned_shares_now),
        )
        .route(
            "/api/subscriptions/{id}/episode-floor",
            post(apply_episode_floor),
        )
        .route(
            "/api/subscriptions/{id}/episode-cap",
            post(apply_episode_cap),
        )
        .route(
            "/api/subscriptions/{id}/episode-hints",
            get(list_sub_episode_hints).post(post_sub_episode_hint),
        )
        .route(
            "/api/subscriptions/{id}/episode-hints/{season}/dismiss",
            post(dismiss_sub_episode_hint),
        )
        .route(
            "/api/subscriptions/{id}/attempts",
            get(list_sub_attempts),
        )
        .route(
            "/api/subscriptions/{id}/activities",
            get(list_sub_activities),
        )
        .route(
            "/api/subscriptions/{id}/notices",
            get(list_sub_notices),
        )
        .route(
            "/api/subscriptions/{id}/candidates",
            get(list_sub_candidates),
        )
        .route(
            "/api/subscriptions/{id}/schedules",
            get(list_sub_schedules),
        )
        .route(
            "/api/subscriptions/{id}/wanted/{wanted_id}/grab-now",
            post(grab_wanted_now),
        )
        .route(
            "/api/subscriptions/{id}/wanted/{wanted_id}/reselect",
            post(reselect_wanted_now),
        )
}

fn default_storage_115() -> String {
    "115".into()
}

fn default_media_movie() -> String {
    "movie".into()
}

fn default_tv() -> String {
    "tv".into()
}

// =============================================================================
// Media Discovery (TMDB + Douban Fallback — Fixes P0-13!)
// =============================================================================

#[derive(Deserialize, Default)]
struct DiscoverSearchParams {
    #[serde(default, alias = "query", alias = "keyword")]
    q: String,
    #[serde(default, alias = "media_type", alias = "type")]
    kind: String,
    #[serde(default)]
    year: Option<i32>,
}

async fn discover_search_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DiscoverSearchParams>,
) -> Response {
    discover_search_impl(&state, &q.q, &q.kind, q.year).await
}

async fn discover_search_post(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<DiscoverSearchParams>,
) -> Response {
    discover_search_impl(&state, &req.q, &req.kind, req.year).await
}

async fn discover_search_impl(
    state: &AppState,
    query: &str,
    kind: &str,
    year: Option<i32>,
) -> Response {
    let q = query.trim();
    if q.is_empty() {
        return api_ok(json!({ "results": [], "data": [], "source": "tmdb" }));
    }
    let kind_norm = match kind.trim().to_ascii_lowercase().as_str() {
        "movie" => "movie",
        "tv" => "tv",
        _ => "",
    };

    let tmdb = state.tmdb_client();
    let mut tmdb_err: Option<String> = None;
    if tmdb.is_configured() {
        match tmdb.discover_search(kind_norm, q, year).await {
            Ok(items) if !items.is_empty() => {
                return api_ok(json!({
                    "results": items,
                    "data": items,
                    "source": "tmdb",
                }));
            }
            Ok(_) => {}
            Err(e) => tmdb_err = Some(e.to_string()),
        }
    }

    // Automatic Douban fallback when TMDB is unconfigured, returns empty, or fails!
    let douban = state.douban_client();
    let db_kind = if kind_norm.is_empty() { "tv" } else { kind_norm };
    match douban.search_subjects(q, db_kind).await {
        Ok(subjects) => {
            let mapped: Vec<Value> = subjects
                .into_iter()
                .map(|s| {
                    let y = s.year.unwrap_or(0);
                    json!({
                        "kind": if s.media_type.is_empty() { db_kind.to_owned() } else { s.media_type },
                        "tmdb_id": 0,
                        "douban_id": s.id,
                        "imdb_id": s.imdb_id,
                        "title": s.title,
                        "original_title": s.original_title,
                        "year": y,
                        "release_date": if y > 0 { format!("{y}-01-01") } else { String::new() },
                        "overview": s.overview,
                        "poster_path": s.poster_url,
                        "backdrop_path": "",
                        "vote_average": s.rating,
                        "source": "douban",
                    })
                })
                .collect();
            api_ok(json!({
                "results": mapped,
                "data": mapped,
                "source": "douban",
                "tmdb_warning": tmdb_err,
            }))
        }
        Err(e) => {
            if let Some(te) = tmdb_err {
                api_err(
                    StatusCode::BAD_GATEWAY,
                    format!("TMDB 与豆瓣发现检索均失败: tmdb={te}; douban={e}"),
                )
            } else {
                api_ok(json!({
                    "results": [],
                    "data": [],
                    "source": "none",
                    "warning": e.to_string(),
                }))
            }
        }
    }
}

#[derive(Deserialize)]
struct DiscoverDetailQuery {
    #[serde(default = "default_tv", alias = "media_type", alias = "type")]
    kind: String,
    tmdb_id: i64,
}

async fn discover_detail(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DiscoverDetailQuery>,
) -> Response {
    if q.tmdb_id <= 0 {
        return api_err(StatusCode::BAD_REQUEST, "valid tmdb_id is required");
    }
    let tmdb = state.tmdb_client();
    if !tmdb.is_configured() {
        return api_err(StatusCode::SERVICE_UNAVAILABLE, "TMDB API key is not configured");
    }
    match tmdb.fetch_subscription_details(&q.kind, q.tmdb_id).await {
        Ok(detail) => api_ok(json!({ "data": detail })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct DiscoverTrendingQuery {
    #[serde(default, alias = "media_type", alias = "type")]
    kind: String,
    #[serde(default)]
    window: String,
}

async fn discover_trending(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DiscoverTrendingQuery>,
) -> Response {
    let tmdb = state.tmdb_client();
    if !tmdb.is_configured() {
        return api_ok(json!({ "results": [], "data": [], "configured": false }));
    }
    let kind = match q.kind.trim().to_ascii_lowercase().as_str() {
        "movie" => "movie",
        "tv" => "tv",
        _ => "all",
    };
    let window = if q.window.trim().eq_ignore_ascii_case("day") {
        "day"
    } else {
        "week"
    };
    let api_key = state.config.read().organizer.tmdb_api_key.clone();
    let url = format!(
        "https://api.themoviedb.org/3/trending/{kind}/{window}?api_key={}&language={}",
        urlencoding::encode(&api_key),
        urlencoding::encode(tmdb.language()),
    );
    match tmdb.http_client().get(&url).send().await {
        Ok(resp) if resp.status().is_success() => {
            let val: Value = resp.json().await.unwrap_or(Value::Null);
            let mut items: Vec<TmdbDiscoverItem> = Vec::new();
            if let Some(arr) = val.get("results").and_then(Value::as_array) {
                for r in arr {
                    let item_kind = if kind == "movie" || kind == "tv" {
                        kind
                    } else {
                        r.get("media_type").and_then(Value::as_str).unwrap_or("")
                    };
                    if item_kind != "movie" && item_kind != "tv" {
                        continue;
                    }
                    let (tk, ok, dk) = if item_kind == "movie" {
                        ("title", "original_title", "release_date")
                    } else {
                        ("name", "original_name", "first_air_date")
                    };
                    let release_date = r.get(dk).and_then(Value::as_str).unwrap_or("").to_owned();
                    let year = release_date
                        .split('-')
                        .next()
                        .and_then(|y| y.parse::<i32>().ok());
                    let title = r
                        .get(tk)
                        .and_then(Value::as_str)
                        .filter(|s| !s.is_empty())
                        .or_else(|| r.get(ok).and_then(Value::as_str))
                        .unwrap_or("")
                        .to_owned();
                    items.push(TmdbDiscoverItem {
                        kind: item_kind.to_owned(),
                        tmdb_id: r.get("id").and_then(Value::as_i64).unwrap_or(0),
                        title,
                        original_title: r.get(ok).and_then(Value::as_str).unwrap_or("").to_owned(),
                        year,
                        release_date,
                        overview: r.get("overview").and_then(Value::as_str).unwrap_or("").to_owned(),
                        poster_path: r
                            .get("poster_path")
                            .and_then(Value::as_str)
                            .unwrap_or("")
                            .to_owned(),
                        backdrop_path: r
                            .get("backdrop_path")
                            .and_then(Value::as_str)
                            .unwrap_or("")
                            .to_owned(),
                        original_language: r
                            .get("original_language")
                            .and_then(Value::as_str)
                            .unwrap_or("")
                            .to_owned(),
                        origin_countries: Vec::new(),
                        genre_ids: Vec::new(),
                        vote_average: r.get("vote_average").and_then(Value::as_f64).unwrap_or(0.0),
                        popularity: r.get("popularity").and_then(Value::as_f64).unwrap_or(0.0),
                    });
                }
            }
            api_ok(json!({ "results": items, "data": items, "configured": true }))
        }
        Ok(resp) => api_err(
            StatusCode::BAD_GATEWAY,
            format!("TMDB trending HTTP {}", resp.status()),
        ),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

// =============================================================================
// Organizer: Multi-Task Runtime, Records+Meta, Reorganize+Linkage, Direct-Plan, Local & Corrections
// =============================================================================

#[derive(Deserialize)]
struct ParseReq {
    filename: String,
}

async fn organizer_parse(_auth: AdminAuth, Json(req): Json<ParseReq>) -> Json<Value> {
    Json(json!(parse_media_filename(&req.filename)))
}

async fn organizer_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let tasks = state.runtime_tasks.list(Some(TaskKind::Organize));
    let running_snap = tasks
        .iter()
        .find(|t| t.status == hexgate_upload::TaskStatus::Running);
    let running = running_snap.is_some();
    let task_index = running_snap
        .and_then(|t| t.task_index)
        .map(|i| i as i64)
        .unwrap_or(-1);
    api_ok(json!({
        "running": running,
        "task_index": task_index,
        "tasks": tasks,
    }))
}

#[derive(Deserialize, Default)]
struct OrganizerRecordsQuery {
    #[serde(default)]
    page: Option<i64>,
    #[serde(default)]
    limit: Option<i64>,
    #[serde(default)]
    status: Option<String>,
    #[serde(default)]
    task_index: Option<i64>,
    #[serde(default)]
    media_type: Option<String>,
    #[serde(default)]
    tmdb_id: Option<i64>,
    #[serde(default)]
    search: Option<String>,
}

async fn list_organizer_records(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<OrganizerRecordsQuery>,
) -> Response {
    let status = q.status.filter(|s| !s.trim().is_empty());
    let exclude_statuses = if status.is_none() {
        vec!["planned".to_owned(), "renamed".to_owned()]
    } else {
        Vec::new()
    };
    let query = OrganizerRecordQuery {
        status,
        exclude_statuses,
        task_index: q.task_index,
        media_type: q.media_type.filter(|s| !s.trim().is_empty()),
        tmdb_id: q.tmdb_id,
        search: q.search.filter(|s| !s.trim().is_empty()),
        page: q.page,
        limit: q.limit,
    };
    match state.store.query_organizer_records_with_meta(&query).await {
        Ok((records, total)) => api_ok(json!({
            "records": records,
            "total": total,
            "page": query.page.unwrap_or(1).max(1),
            "limit": query.limit.unwrap_or(50),
        })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct RunOrganizerReq {
    #[serde(default = "default_storage_115")]
    storage: String,
    #[serde(default)]
    source_dir: String,
    #[serde(default)]
    dry_run: bool,
    #[serde(default)]
    task_index: Option<usize>,
}

fn build_organizer_engine(state: &AppState) -> OrganizerEngine {
    let cfg = state.config_snapshot();
    OrganizerEngine::new(state.store.clone(), state.events.clone(), cfg.organizer)
        .with_policies(cfg.movie, cfg.tv)
        .with_tmdb_client(Arc::new(state.tmdb_client()))
        .with_douban_client(Arc::new(state.douban_client()))
}

async fn run_organizer(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RunOrganizerReq>,
) -> Response {
    if let Some(idx) = req.task_index {
        return run_organizer_task_inner(&state, idx).await;
    }
    let Some(driver) = state.drivers.get(&req.storage) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("storage not found: {}", req.storage),
        );
    };
    let task_id = format!("organize:manual:{}", req.storage);
    let handle = match state.runtime_tasks.start(
        &task_id,
        TaskKind::Organize,
        format!("manual:{}", req.source_dir),
        None,
    ) {
        Ok(h) => h,
        Err(e) => return api_err(StatusCode::CONFLICT, e.to_string()),
    };

    let engine = build_organizer_engine(&state);
    let res = engine
        .organize_directory(driver, "manual", &req.source_dir, req.dry_run)
        .await;
    match res {
        Ok(rep) => {
            handle.complete(format!(
                "整理完成：成功 {}，失败 {}，待复核 {}",
                rep.succeeded, rep.failed, rep.needs_review
            ));
            state.emit_topic_event(
                "downloads",
                json!({ "action": "organizer_completed", "succeeded": rep.succeeded, "failed": rep.failed }),
            );
            api_ok(rep)
        }
        Err(e) => {
            handle.fail(e.to_string());
            api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string())
        }
    }
}

async fn run_organizer_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(index): Path<usize>,
) -> Response {
    run_organizer_task_inner(&state, index).await
}

async fn run_organizer_task_inner(state: &AppState, index: usize) -> Response {
    let cfg = state.config_snapshot();
    let Some(task) = cfg.organizer.tasks.get(index).cloned() else {
        return api_err(StatusCode::BAD_REQUEST, format!("无效的任务索引: {index}"));
    };
    let task_id = format!("organize:{index}");
    let task_label = if task.name.trim().is_empty() {
        format!("#{index}")
    } else {
        task.name.clone()
    };
    let handle = match state.runtime_tasks.start(
        &task_id,
        TaskKind::Organize,
        task_label.clone(),
        Some(index),
    ) {
        Ok(h) => h,
        Err(e) => return api_err(StatusCode::CONFLICT, e.to_string()),
    };

    let st = state.clone();
    let task_label_bg = task_label.clone();
    tokio::spawn(async move {
        if task.task_type.trim().eq_ignore_ascii_case("local") {
            let local_org = LocalOrganizer::new(
                st.store.clone(),
                st.events.clone(),
                Arc::new(st.tmdb_client()),
                Arc::new(st.douban_client()),
            );
            match local_org
                .run_task(
                    index,
                    &task,
                    &cfg.movie,
                    &cfg.tv,
                    None,
                    &LocalOrganizerOptions::default(),
                )
                .await
            {
                Ok(rep) => {
                    handle.complete(format!(
                        "本地整理完成：成功 {}，跳过 {}，失败 {}",
                        rep.succeeded, rep.skipped, rep.failed
                    ));
                    st.emit_topic_event(
                        "downloads",
                        json!({ "action": "organizer_completed", "task_index": index, "succeeded": rep.succeeded }),
                    );
                }
                Err(e) => {
                    handle.fail(e.to_string());
                    st.emit_system_log("error", "organizer", format!("本地整理任务失败: {e}"), None);
                }
            }
        } else {
            let drv_name = if task.driver_name.trim().is_empty() {
                "115"
            } else {
                task.driver_name.trim()
            };
            let Some(driver) = st.drivers.get(drv_name).or_else(|| st.drivers.default_115()) else {
                handle.fail(format!("未找到存储驱动: {drv_name}"));
                return;
            };
            let engine = build_organizer_engine(&st);
            let opts = OrganizeRunOptions {
                task_index: index as i64,
                task_config: Some(task.clone()),
                movie_policy: Some(cfg.movie.clone()),
                tv_policy: Some(cfg.tv.clone()),
                min_video_size_mb: task.min_video_size_mb,
                ..Default::default()
            };
            match engine
                .organize_with_options(driver, &task_label_bg, &task.source_path, task.dry_run, opts)
                .await
            {
                Ok(rep) => {
                    handle.complete(format!(
                        "云端整理完成：成功 {}，待复核 {}，失败 {}",
                        rep.succeeded, rep.needs_review, rep.failed
                    ));
                    st.emit_topic_event(
                        "downloads",
                        json!({ "action": "organizer_completed", "task_index": index, "succeeded": rep.succeeded }),
                    );
                }
                Err(e) => {
                    handle.fail(e.to_string());
                    st.emit_system_log("error", "organizer", format!("整理任务失败: {e}"), None);
                }
            }
        }
    });

    state.emit_system_log(
        "info",
        "organizer",
        format!("已手动触发识别整理任务「{task_label}」"),
        Some(json!({ "task_index": index })),
    );
    api_ok(json!({
        "ok": true,
        "task_id": task_id,
        "task_index": index,
        "message": format!("识别整理任务 #{index} 已启动"),
    }))
}

async fn cancel_organizer(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let cancelled = state.runtime_tasks.cancel_kind(TaskKind::Organize);
    if cancelled == 0 {
        return api_err(StatusCode::CONFLICT, "没有识别整理任务正在运行");
    }
    api_ok(json!({ "ok": true, "cancelled": cancelled, "message": "停止请求已发送" }))
}

async fn cancel_organizer_task(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(index): Path<usize>,
) -> Response {
    let task_id = format!("organize:{index}");
    if !state.runtime_tasks.cancel(&task_id) {
        return api_err(StatusCode::CONFLICT, "该识别整理任务当前未运行");
    }
    api_ok(json!({ "ok": true, "task_id": task_id, "message": "停止请求已发送" }))
}

#[derive(Deserialize)]
struct RunLocalOrganizerReq {
    #[serde(default)]
    task_index: Option<usize>,
    #[serde(default)]
    name: String,
    #[serde(default)]
    source_path: String,
    #[serde(default)]
    movie_dest_path: String,
    #[serde(default)]
    tv_dest_path: String,
    #[serde(default)]
    local_mode: String,
    #[serde(default)]
    dry_run: bool,
    #[serde(default)]
    clean_empty_source_dirs: bool,
    #[serde(default)]
    overwrite_existing: bool,
}

async fn run_local_organizer(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<RunLocalOrganizerReq>,
) -> Response {
    let cfg = state.config_snapshot();
    let (idx, task) = if let Some(i) = req.task_index {
        let Some(t) = cfg.organizer.tasks.get(i).cloned() else {
            return api_err(StatusCode::BAD_REQUEST, format!("无效的任务索引: {i}"));
        };
        (i, t)
    } else {
        let mut t = OrganizerTaskConfig {
            name: if req.name.trim().is_empty() {
                "manual-local".into()
            } else {
                req.name.trim().to_owned()
            },
            task_type: "local".into(),
            local_mode: if req.local_mode.trim().is_empty() {
                "hardlink".into()
            } else {
                req.local_mode.trim().to_owned()
            },
            source_path: req.source_path,
            movie_dest_path: req.movie_dest_path,
            tv_dest_path: req.tv_dest_path,
            dry_run: req.dry_run,
            ..Default::default()
        };
        if t.source_path.trim().is_empty() {
            return api_err(StatusCode::BAD_REQUEST, "source_path is required");
        }
        t.enabled = true;
        (0, t)
    };

    let local_org = LocalOrganizer::new(
        state.store.clone(),
        state.events.clone(),
        Arc::new(state.tmdb_client()),
        Arc::new(state.douban_client()),
    );
    let opts = LocalOrganizerOptions {
        clean_empty_source_dirs: req.clean_empty_source_dirs,
        follow_sidecars: true,
        overwrite_existing: req.overwrite_existing,
        ..Default::default()
    };
    match local_org
        .run_task(idx, &task, &cfg.movie, &cfg.tv, None, &opts)
        .await
    {
        Ok(report) => api_ok(json!({ "ok": true, "report": report, "data": report })),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

#[derive(Deserialize)]
struct TmdbSearchQuery {
    query: String,
    #[serde(default = "default_media_movie", alias = "type")]
    media_type: String,
    year: Option<i32>,
}

async fn organizer_tmdb_search(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<TmdbSearchQuery>,
) -> Response {
    let client = state.tmdb_client();
    if !client.is_configured() {
        return api_ok(json!({ "configured": false, "results": [], "match": null }));
    }
    match client.search_options(&q.media_type, &q.query, q.year).await {
        Ok(results) => {
            let first = results.first().cloned();
            api_ok(json!({
                "configured": true,
                "results": results,
                "match": first,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct ReorganizeReq {
    #[serde(default)]
    storage: String,
    #[serde(default)]
    media_type: String,
    #[serde(default, alias = "corrected_tmdb_id")]
    tmdb_id: i64,
    #[serde(default)]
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
    let orig = match state.store.get_organizer_record(id).await {
        Ok(Some(r)) => r,
        Ok(None) => return api_err(StatusCode::NOT_FOUND, "整理记录不存在"),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let cfg = state.config_snapshot();
    let task_cfg = usize::try_from(orig.task_index)
        .ok()
        .and_then(|idx| cfg.organizer.tasks.get(idx).cloned());

    let storage_name = if !req.storage.trim().is_empty() {
        req.storage.trim().to_owned()
    } else if let Some(ref tc) = task_cfg
        && !tc.driver_name.trim().is_empty()
    {
        tc.driver_name.trim().to_owned()
    } else {
        "115".to_owned()
    };

    let Some(driver) = state
        .drivers
        .get(&storage_name)
        .or_else(|| state.drivers.default_115())
    else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("storage not found: {storage_name}"),
        );
    };

    let manual_req = ManualReorganizeRequest {
        media_type: req.media_type,
        tmdb_id: req.tmdb_id,
        corrected_title: req.corrected_title,
        season: req.season,
        episode: req.episode,
        task_config: task_cfg.clone(),
        movie_policy: Some(cfg.movie.clone()),
        tv_policy: Some(cfg.tv.clone()),
    };

    let engine = build_organizer_engine(&state);
    let result = match engine
        .reorganize_record_with_request(driver, id, &manual_req)
        .await
    {
        Ok(r) => r,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };

    // Downstream linkage: update subscription wanted item paths, notify Emby, emit SSE!
    let st_bg = state.clone();
    let old_path = result.old_path.clone();
    let new_path = result.new_path.clone();
    let orig_pipeline_id = orig.pipeline_job_id;
    let emby_cfg = cfg.emby.clone();
    tokio::spawn(async move {
        if !old_path.is_empty() && !new_path.is_empty() && old_path != new_path {
            let trimmed_old = old_path.trim_start_matches('/');
            let _ = sqlx::query(
                "UPDATE subscription_wanted_items SET current_file_path = ?, updated_at = ? WHERE current_file_path IN (?, ?, ?)",
            )
            .bind(&new_path)
            .bind(Utc::now().to_rfc3339())
            .bind(&old_path)
            .bind(format!("/{trimmed_old}"))
            .bind(trimmed_old)
            .execute(st_bg.store.pool())
            .await;
        }
        if orig_pipeline_id > 0 {
            let _ = st_bg
                .store
                .update_media_pipeline_job_state(orig_pipeline_id, "completed", "succeeded", "", false)
                .await;
        }
        if !emby_cfg.url.trim().is_empty() && !emby_cfg.api_key.trim().is_empty() {
            let _ = st_bg.notifier.notify_emby(&emby_cfg).await;
        }
        st_bg.emit_topic_event(
            "strm",
            json!({
                "action": "reorganized",
                "record_id": id,
                "old_path": old_path,
                "new_path": new_path,
            }),
        );
    });

    let updated_record = state
        .store
        .get_organizer_record(id)
        .await
        .ok()
        .flatten();

    state.emit_topic_event(
        "downloads",
        json!({
            "action": "record_reorganized",
            "record_id": id,
            "target_path": result.new_path,
        }),
    );
    state.emit_system_log(
        "success",
        "organizer",
        format!(
            "已手动重新整理记录 #{id}：「{}」-> {}",
            orig.original_name, result.new_path
        ),
        Some(json!({ "record_id": id, "old_path": result.old_path, "new_path": result.new_path })),
    );

    api_ok(json!({
        "ok": true,
        "message": "重新整理完成",
        "target_path": result.new_path,
        "result": result,
        "record": updated_record,
    }))
}

#[derive(Deserialize)]
struct DirectPlanReq {
    #[serde(default)]
    task_index: Option<usize>,
    #[serde(default)]
    storage: String,
    #[serde(default = "default_tv")]
    media_type: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    title: String,
    #[serde(default)]
    year: Option<i32>,
    #[serde(default)]
    season_hint: Option<i32>,
    #[serde(default)]
    movie_dest_path: String,
    #[serde(default)]
    tv_dest_path: String,
    files: Vec<String>,
}

async fn build_direct_plan_inner(
    state: &AppState,
    req: &DirectPlanReq,
) -> Result<hexgate_organizer::DirectTargetPlan, Response> {
    let cfg = state.config_snapshot();
    let mut task = req
        .task_index
        .and_then(|i| cfg.organizer.tasks.get(i).cloned())
        .or_else(|| cfg.organizer.tasks.first().cloned())
        .unwrap_or_default();
    if !req.movie_dest_path.trim().is_empty() {
        task.movie_dest_path = req.movie_dest_path.trim().to_owned();
    } else if task.movie_dest_path.trim().is_empty() && !cfg.organizer.movie_target_dir.is_empty() {
        task.movie_dest_path = cfg.organizer.movie_target_dir.clone();
    }
    if !req.tv_dest_path.trim().is_empty() {
        task.tv_dest_path = req.tv_dest_path.trim().to_owned();
    } else if task.tv_dest_path.trim().is_empty() && !cfg.organizer.tv_target_dir.is_empty() {
        task.tv_dest_path = cfg.organizer.tv_target_dir.clone();
    }

    let input = DirectTargetInput {
        task,
        movie_policy: cfg.movie,
        tv_policy: cfg.tv,
        tmdb_api_key: cfg.organizer.tmdb_api_key.clone(),
        language: cfg.organizer.tmdb_language.clone(),
        region: cfg.organizer.region.clone(),
        proxy_url: (!cfg.system.proxy.trim().is_empty()).then(|| cfg.system.proxy.clone()),
        media_type: req.media_type.clone(),
        tmdb_id: req.tmdb_id,
        title: req.title.clone(),
        year: req.year,
        season_hint: req.season_hint,
        files: req.files.clone(),
        pre_resolved_match: None,
    };
    let tmdb = state.tmdb_client();
    plan_direct_targets(&input, Some(&tmdb))
        .await
        .map_err(|e| api_err(StatusCode::BAD_REQUEST, e.to_string()))
}

async fn direct_plan_preview(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<DirectPlanReq>,
) -> Response {
    match build_direct_plan_inner(&state, &req).await {
        Ok(plan) => api_ok(json!({ "ok": true, "plan": plan, "data": plan })),
        Err(resp) => resp,
    }
}

async fn direct_plan_execute(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<DirectPlanReq>,
) -> Response {
    let plan = match build_direct_plan_inner(&state, &req).await {
        Ok(p) => p,
        Err(resp) => return resp,
    };

    let storage = if req.storage.trim().is_empty() {
        "115"
    } else {
        req.storage.trim()
    };
    let Some(driver) = state.drivers.get(storage).or_else(|| state.drivers.default_115()) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("storage not found: {storage}"),
        );
    };

    let mut executed = 0usize;
    let mut skipped = 0usize;
    let mut errors = Vec::new();
    let mut rename_map: HashMap<String, String> = HashMap::new();

    for item in &plan.files {
        if item.skip || item.remote_target_path.trim().is_empty() {
            skipped += 1;
            continue;
        }
        let src_path = item.source_path.trim();
        if src_path.is_empty() {
            skipped += 1;
            continue;
        }
        let Ok(src_file) = driver.get_dir_by_path(src_path).await else {
            errors.push(format!("未找到源文件: {src_path}"));
            continue;
        };
        let target_dir = match driver.get_dir_by_path(&item.remote_dir).await {
            Ok(d) => d.id,
            Err(_) => {
                // Ensure target directory chain best-effort via root/mkdir
                match ensure_cloud_dir_chain(driver.as_ref(), &item.remote_dir).await {
                    Ok(id) => id,
                    Err(e) => {
                        errors.push(format!("创建目标目录 {} 失败: {e}", item.remote_dir));
                        continue;
                    }
                }
            }
        };
        if let Err(e) = driver
            .move_files(&target_dir, std::slice::from_ref(&src_file.id))
            .await
        {
            errors.push(format!("移动 {src_path} 失败: {e}"));
            continue;
        }
        if !item.remote_file_name.is_empty() && item.remote_file_name != src_file.name {
            rename_map.insert(src_file.id.clone(), item.remote_file_name.clone());
        }
        executed += 1;
    }

    if !rename_map.is_empty()
        && let Err(e) = driver.batch_rename(&rename_map).await
    {
        errors.push(format!("批量重命名失败: {e}"));
    }

    api_ok(json!({
        "ok": errors.is_empty(),
        "executed": executed,
        "skipped": skipped,
        "errors": errors,
        "plan": plan,
    }))
}

async fn ensure_cloud_dir_chain(
    driver: &dyn hexgate_core::StorageDriver,
    target_path: &str,
) -> hexgate_core::Result<String> {
    let clean = target_path.trim().trim_matches('/');
    if clean.is_empty() {
        return Ok(driver.get_dir_by_path("/").await?.id);
    }
    if let Ok(existing) = driver.get_dir_by_path(&format!("/{clean}")).await {
        return Ok(existing.id);
    }
    let mut cur_path = String::new();
    let mut cur_id = driver.get_dir_by_path("/").await?.id;
    for seg in clean.split('/').filter(|s| !s.is_empty()) {
        cur_path.push('/');
        cur_path.push_str(seg);
        if let Ok(d) = driver.get_dir_by_path(&cur_path).await {
            cur_id = d.id;
        } else {
            cur_id = driver.mkdir(&cur_id, seg).await?;
        }
    }
    Ok(cur_id)
}

// --- Organizer Corrections 4-Column Key CRUD ---

#[derive(Deserialize, Default)]
struct CorrectionsQuery {
    #[serde(default)]
    title: Option<String>,
    #[serde(default)]
    media_type: Option<String>,
    #[serde(default)]
    media_year: Option<i64>,
}

async fn list_organizer_corrections(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<CorrectionsQuery>,
) -> Response {
    if let Some(title) = q.title.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        let mt = q.media_type.as_deref().unwrap_or("movie");
        let yr = q.media_year.unwrap_or(0);
        match state.store.find_organizer_corrections(title, yr, mt).await {
            Ok(rows) => return api_ok(json!({ "corrections": rows, "data": rows })),
            Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
        }
    }
    let rows: Vec<OrganizerCorrectionRow> = sqlx::query_as(
        "SELECT * FROM organizer_corrections ORDER BY updated_at DESC, id DESC LIMIT 500",
    )
    .fetch_all(state.store.pool())
    .await
    .unwrap_or_default();
    api_ok(json!({ "corrections": rows, "data": rows }))
}

#[derive(Deserialize)]
struct UpsertCorrectionReq {
    #[serde(alias = "title")]
    normalized_title: String,
    #[serde(default)]
    media_year: i64,
    #[serde(default = "default_media_movie")]
    media_type: String,
    #[serde(default)]
    bad_tmdb_id: i64,
    corrected_tmdb_id: i64,
    corrected_title: String,
}

async fn upsert_organizer_correction(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<UpsertCorrectionReq>,
) -> Response {
    let norm = normalize_organizer_correction_title(&req.normalized_title);
    if norm.is_empty() || req.corrected_tmdb_id <= 0 {
        return api_err(
            StatusCode::BAD_REQUEST,
            "normalized_title and positive corrected_tmdb_id are required",
        );
    }
    match state
        .store
        .upsert_organizer_correction(
            &norm,
            req.media_year,
            &req.media_type,
            req.bad_tmdb_id,
            req.corrected_tmdb_id,
            req.corrected_title.trim(),
        )
        .await
    {
        Ok(id) => api_ok(json!({
            "saved": true,
            "id": id,
            "normalized_title": norm,
            "media_year": req.media_year,
            "media_type": req.media_type,
            "bad_tmdb_id": req.bad_tmdb_id,
            "corrected_tmdb_id": req.corrected_tmdb_id,
        })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_organizer_correction(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match sqlx::query("DELETE FROM organizer_corrections WHERE id = ?")
        .bind(id)
        .execute(state.store.pool())
        .await
    {
        Ok(res) => api_ok(json!({ "deleted": res.rows_affected(), "id": id })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Episode Plans
// =============================================================================

#[derive(Deserialize, Default)]
struct EpisodePlansQuery {
    #[serde(default)]
    plan_key: Option<String>,
    #[serde(default)]
    subscription_id: Option<i64>,
    #[serde(default)]
    limit: Option<i64>,
}

async fn list_episode_plans(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<EpisodePlansQuery>,
) -> Response {
    let limit = q.limit.unwrap_or(200).clamp(1, 500);
    if let Some(plan_key) = q.plan_key.as_deref().map(str::trim).filter(|s| !s.is_empty()) {
        let rows: Vec<DownloadEpisodePlanRow> = sqlx::query_as(
            "SELECT * FROM download_episode_plans WHERE plan_key = ? ORDER BY file_index ASC, id ASC",
        )
        .bind(plan_key)
        .fetch_all(state.store.pool())
        .await
        .unwrap_or_default();
        let enriched: Vec<Value> = rows
            .iter()
            .map(|r| {
                let meta = enrich_episode_plan_meta(r);
                let mut v = serde_json::to_value(r).unwrap_or(Value::Null);
                if let (Some(obj), Some(meta_obj)) = (
                    v.as_object_mut(),
                    serde_json::to_value(&meta).ok().and_then(|mv| mv.as_object().cloned()),
                ) {
                    for (k, val) in meta_obj {
                        obj.insert(k, val);
                    }
                }
                v
            })
            .collect();
        let selected_count = rows.iter().filter(|r| r.selected).count();
        let split_detected = rows.iter().any(|r| r.split_package_detected);
        let split_reason = rows
            .iter()
            .find(|r| r.split_package_detected && !r.split_package_reason.is_empty())
            .map(|r| r.split_package_reason.clone())
            .unwrap_or_default();
        return api_ok(json!({
            "plan_key": plan_key,
            "items": enriched,
            "total_count": rows.len(),
            "selected_count": selected_count,
            "split_package_detected": split_detected,
            "split_package_reason": split_reason,
        }));
    }

    let rows = match state.store.list_episode_plans(limit).await {
        Ok(r) => r,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let mut by_key: BTreeMap<String, Vec<&DownloadEpisodePlanRow>> = BTreeMap::new();
    for r in &rows {
        if let Some(sid) = q.subscription_id.filter(|&id| id > 0)
            && r.subscription_id != Some(sid)
        {
            continue;
        }
        by_key.entry(r.plan_key.clone()).or_default().push(r);
    }
    let plans: Vec<Value> = by_key
        .into_iter()
        .map(|(key, group)| {
            let first = group[0];
            let selected_count = group.iter().filter(|r| r.selected).count();
            json!({
                "plan_key": key,
                "subscription_id": first.subscription_id,
                "tmdb_id": first.tmdb_id,
                "media_type": first.media_type,
                "media_title": first.media_title,
                "total_count": group.len(),
                "selected_count": selected_count,
                "split_package_detected": group.iter().any(|r| r.split_package_detected),
                "updated_at": first.updated_at,
            })
        })
        .collect();

    api_ok(json!({ "plans": plans, "items": rows }))
}

#[derive(Deserialize)]
#[serde(untagged)]
enum PlanFileInputCompat {
    Structured(EpisodePlanFileInput),
    Tuple(String, i64),
}

#[derive(Deserialize)]
struct PreviewPlanReq {
    #[serde(default)]
    plan_key: String,
    #[serde(default)]
    subscription_id: Option<i64>,
    #[serde(default)]
    attempt_id: Option<i64>,
    #[serde(default)]
    pipeline_job_id: Option<i64>,
    #[serde(default)]
    media_title: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default = "default_tv")]
    media_type: String,
    #[serde(default)]
    season_hint: i64,
    #[serde(default)]
    season_episodes: HashMap<i64, i64>,
    #[serde(default)]
    library_season_offset: i64,
    #[serde(default)]
    library_episode_offset: i64,
    #[serde(default)]
    persist: bool,
    files: Vec<PlanFileInputCompat>,
}

async fn preview_episode_plan(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<PreviewPlanReq>,
) -> Response {
    if req.files.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "文件列表不能为空");
    }
    let is_legacy_tuple = req
        .files
        .iter()
        .all(|f| matches!(f, PlanFileInputCompat::Tuple(_, _)));
    let plan_key = if req.plan_key.trim().is_empty() {
        format!("preview:{}", Utc::now().timestamp_millis())
    } else {
        req.plan_key.trim().to_owned()
    };

    if is_legacy_tuple && !req.persist {
        let tuples: Vec<(String, i64)> = req
            .files
            .into_iter()
            .filter_map(|f| match f {
                PlanFileInputCompat::Tuple(p, s) => Some((p, s)),
                _ => None,
            })
            .collect();
        let engine = build_organizer_engine(&state);
        return match engine
            .preview_episode_plan(
                &plan_key,
                &req.media_title,
                req.tmdb_id,
                &req.media_type,
                &tuples,
            )
            .await
        {
            Ok(plans) => api_ok(plans),
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }

    let files: Vec<EpisodePlanFileInput> = req
        .files
        .into_iter()
        .enumerate()
        .map(|(i, f)| match f {
            PlanFileInputCompat::Structured(s) => s,
            PlanFileInputCompat::Tuple(path, size) => EpisodePlanFileInput {
                index: i as i64,
                path,
                size,
            },
        })
        .collect();

    let res = match build_download_episode_plan(&EpisodePlanBuildInput {
        plan_key: plan_key.clone(),
        subscription_id: req.subscription_id,
        attempt_id: req.attempt_id,
        pipeline_job_id: req.pipeline_job_id,
        tmdb_id: req.tmdb_id,
        media_type: req.media_type,
        media_title: req.media_title,
        season_hint: req.season_hint as i32,
        season_episodes: req
            .season_episodes
            .into_iter()
            .map(|(k, v)| (k as i32, v as i32))
            .collect(),
        library_season_offset: req.library_season_offset as i32,
        library_episode_offset: req.library_episode_offset as i32,
        files,
    }) {
        Ok(r) => r,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };

    if req.persist {
        let _ = state.store.delete_episode_plan(&plan_key).await;
        for item in &res.items {
            let _ = state.store.upsert_episode_plan(item).await;
        }
        state.emit_topic_event(
            "downloads",
            json!({ "action": "episode_plan_saved", "plan_key": plan_key }),
        );
    }

    api_ok(res)
}

#[derive(Deserialize)]
struct PatchPlanSingle {
    #[serde(default)]
    id: Option<i64>,
    #[serde(default)]
    file_path: String,
    #[serde(default)]
    selected: Option<bool>,
    #[serde(default)]
    library_season: Option<i64>,
    #[serde(default)]
    library_episode: Option<i64>,
    #[serde(default)]
    note: Option<String>,
}

#[derive(Deserialize)]
struct PatchPlanReq {
    #[serde(default)]
    patches: Vec<PatchPlanSingle>,
    #[serde(default)]
    file_path: String,
    #[serde(default)]
    selected: Option<bool>,
    #[serde(default)]
    library_season: Option<i64>,
    #[serde(default)]
    library_episode: Option<i64>,
    #[serde(default)]
    note: Option<String>,
}

async fn patch_episode_plan(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plan_key): Path<String>,
    Json(req): Json<PatchPlanReq>,
) -> Response {
    let mut updated_total = 0u64;
    if !req.patches.is_empty() {
        let now = Utc::now().to_rfc3339();
        for p in req.patches {
            if let Some(row_id) = p.id.filter(|&i| i > 0) {
                let res = sqlx::query(
                    r#"UPDATE download_episode_plans
                       SET selected = COALESCE(?, selected),
                           library_season = COALESCE(?, library_season),
                           library_episode = COALESCE(?, library_episode),
                           note = COALESCE(?, note),
                           updated_at = ?
                       WHERE id = ? AND plan_key = ?"#,
                )
                .bind(p.selected)
                .bind(p.library_season)
                .bind(p.library_episode)
                .bind(p.note)
                .bind(&now)
                .bind(row_id)
                .bind(&plan_key)
                .execute(state.store.pool())
                .await;
                if let Ok(r) = res {
                    updated_total += r.rows_affected();
                }
            } else if !p.file_path.trim().is_empty()
                && let Ok(n) = state
                    .store
                    .patch_episode_plan(
                        &plan_key,
                        &p.file_path,
                        p.selected.unwrap_or(true),
                        p.library_season.unwrap_or(0),
                        p.library_episode.unwrap_or(0),
                        p.note.as_deref().unwrap_or(""),
                    )
                    .await
            {
                updated_total += n;
            }
        }
    } else if !req.file_path.trim().is_empty() {
        match state
            .store
            .patch_episode_plan(
                &plan_key,
                &req.file_path,
                req.selected.unwrap_or(true),
                req.library_season.unwrap_or(0),
                req.library_episode.unwrap_or(0),
                req.note.as_deref().unwrap_or(""),
            )
            .await
        {
            Ok(n) => updated_total = n,
            Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
        }
    }

    let items: Vec<DownloadEpisodePlanRow> = sqlx::query_as(
        "SELECT * FROM download_episode_plans WHERE plan_key = ? ORDER BY file_index ASC, id ASC",
    )
    .bind(&plan_key)
    .fetch_all(state.store.pool())
    .await
    .unwrap_or_default();

    state.emit_topic_event(
        "downloads",
        json!({ "action": "episode_plan_updated", "plan_key": plan_key }),
    );
    api_ok(json!({
        "updated": updated_total,
        "plan_key": plan_key,
        "items": items,
    }))
}

async fn delete_episode_plan(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plan_key): Path<String>,
) -> Response {
    match state.store.delete_episode_plan(&plan_key).await {
        Ok(deleted) => {
            state.emit_topic_event(
                "downloads",
                json!({ "action": "episode_plan_deleted", "plan_key": plan_key }),
            );
            api_ok(json!({ "ok": true, "deleted": deleted }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Media Pipeline Jobs (pending/queued & succeeded/done compat)
// =============================================================================

#[derive(Deserialize, Default)]
struct MediaPipelineQuery {
    #[serde(default)]
    status: Option<String>,
    #[serde(default)]
    subscription_id: Option<i64>,
    #[serde(default)]
    limit: Option<i64>,
    #[serde(default)]
    offset: Option<i64>,
}

async fn list_media_pipelines(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<MediaPipelineQuery>,
) -> Response {
    let limit = q.limit.unwrap_or(50).clamp(1, 200);
    let offset = q.offset.unwrap_or(0).max(0);
    match state
        .store
        .query_media_pipeline_jobs(q.status.as_deref(), q.subscription_id, limit, offset)
        .await
    {
        Ok((items, total)) => api_ok(json!({ "items": items, "total": total })),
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
    #[serde(default)]
    season_number: Option<i64>,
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
        origin: if req.origin.is_empty() {
            "manual".into()
        } else {
            req.origin
        },
        subscription_id: 0,
        media_request_id: 0,
        media_type: req.media_type,
        tmdb_id: req.tmdb_id,
        canonical_title: req.canonical_title.clone(),
        original_title: req.canonical_title,
        media_year: req.media_year,
        season_number: req.season_number,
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
        Ok(id) => api_ok(json!({ "id": id })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_media_pipeline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let job = match state.store.get_media_pipeline_job(id).await {
        Ok(Some(j)) => j,
        Ok(None) => return api_err(StatusCode::NOT_FOUND, "pipeline job not found"),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    let snapshot = if job.snapshot_id > 0 {
        state
            .store
            .get_share_transfer_snapshot(job.snapshot_id)
            .await
            .ok()
            .flatten()
    } else {
        None
    };
    let records = state
        .store
        .list_succeeded_organizer_records_by_pipeline(job.id)
        .await
        .unwrap_or_default();
    api_ok(json!({
        "job": job,
        "snapshot": snapshot,
        "records": records,
    }))
}

#[derive(Deserialize, Default)]
struct RetryPipelineReq {
    #[serde(default)]
    tmdb_id: Option<i64>,
    #[serde(default)]
    media_type: Option<String>,
    #[serde(default)]
    season_number: Option<i64>,
    #[serde(default)]
    overwrite_existing: Option<bool>,
    #[serde(default)]
    stage: String,
}

async fn retry_media_pipeline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    body: Bytes,
) -> Response {
    let req: RetryPipelineReq = serde_json::from_slice(&body).unwrap_or_default();
    let Some(job) = state.store.get_media_pipeline_job(id).await.ok().flatten() else {
        return api_err(StatusCode::NOT_FOUND, "媒体流水线不存在");
    };

    let stage = if !req.stage.trim().is_empty() {
        req.stage.trim().to_owned()
    } else if job.auto_organize && job.snapshot_id > 0 {
        "organize".to_owned()
    } else if job.auto_generate_strm {
        "strm".to_owned()
    } else {
        "organize".to_owned()
    };

    let now = Utc::now().to_rfc3339();
    let _ = sqlx::query(
        r#"UPDATE media_pipeline_jobs
           SET stage = ?, status = 'pending', error_code = '', error_message = '',
               tmdb_id = COALESCE(?, tmdb_id),
               media_type = COALESCE(?, media_type),
               season_number = COALESCE(?, season_number),
               overwrite_existing = COALESCE(?, overwrite_existing),
               updated_at = ?
           WHERE id = ?"#,
    )
    .bind(&stage)
    .bind(req.tmdb_id.filter(|&v| v > 0))
    .bind(req.media_type.as_deref().map(str::trim).filter(|s| *s == "movie" || *s == "tv"))
    .bind(req.season_number)
    .bind(req.overwrite_existing)
    .bind(&now)
    .bind(id)
    .execute(state.store.pool())
    .await;

    if job.snapshot_id > 0 && stage == "organize" {
        let _ = state
            .store
            .reset_share_transfer_snapshot_for_retry(job.snapshot_id)
            .await;
    }

    let engine = build_organizer_engine(&state);
    match engine.retry_pipeline_job(id).await {
        Ok(()) => {
            state.emit_topic_event("downloads", json!({ "action": "pipeline_retried", "id": id }));
            api_ok(json!({
                "retried": true,
                "id": id,
                "stage": stage,
                "message": "已重新加入媒体流水线队列",
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn release_media_pipeline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let _ = state
        .store
        .fail_share_transfer_snapshots_by_pipeline(id)
        .await;
    let engine = build_organizer_engine(&state);
    match engine.release_pipeline_job(id).await {
        Ok(()) => {
            let _ = state
                .store
                .update_media_pipeline_job_state(id, "cancelled", "cancelled", "", false)
                .await;
            state.emit_topic_event(
                "downloads",
                json!({ "action": "pipeline_released", "id": id }),
            );
            api_ok(json!({
                "released": true,
                "cancelled": true,
                "id": id,
                "message": "已释放流水线并解除快照锁定",
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_media_pipeline(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let _ = state
        .store
        .fail_share_transfer_snapshots_by_pipeline(id)
        .await;
    match sqlx::query("DELETE FROM media_pipeline_jobs WHERE id = ?")
        .bind(id)
        .execute(state.store.pool())
        .await
    {
        Ok(res) => api_ok(json!({ "deleted": res.rows_affected(), "id": id })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Link Inspect, Submit & Transfer
// =============================================================================

#[derive(Deserialize)]
struct InspectLinkReq {
    #[serde(default, alias = "input")]
    text: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    storage_id: String,
}

async fn inspect_links(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<InspectLinkReq>,
) -> Response {
    let raw = req.text.trim();
    if raw.is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "请输入磁力链接、ED2K、种子 URL 或 115 分享链接",
        );
    }

    let links = inspect_resource_links(raw);
    let primary = links.first();
    let kind = match primary.map(|l| l.kind.as_str()) {
        Some("115_share") => "cloud_share",
        Some("magnet") => "magnet",
        Some("ed2k") => "ed2k",
        _ if raw.starts_with("http://") || raw.starts_with("https://") => "torrent_url",
        _ => "unknown",
    };
    let normalized_url = primary
        .map(|l| l.url.clone())
        .unwrap_or_else(|| raw.to_owned());
    let receive_code = if !req.receive_code.trim().is_empty() {
        req.receive_code.trim().to_owned()
    } else {
        primary.map(|l| l.receive_code.clone()).unwrap_or_default()
    };

    let info_hash = if kind == "magnet" {
        hexgate_sources::extract_magnet_info_hash(&normalized_url).unwrap_or_default()
    } else {
        String::new()
    };

    let title = if kind == "magnet" {
        reqwest::Url::parse(&normalized_url)
            .ok()
            .and_then(|u| {
                u.query_pairs()
                    .find(|(k, _)| k == "dn")
                    .map(|(_, v)| v.into_owned())
            })
            .unwrap_or_default()
    } else {
        String::new()
    };

    let parsed = parse_media_filename(&title);
    let parsed_media_type = if parsed.season.is_some() || parsed.episode.is_some() {
        "tv"
    } else {
        "movie"
    };

    let mut tmdb_candidates = Vec::new();
    let tmdb = state.tmdb_client();
    if tmdb.is_configured() && !parsed.title.trim().is_empty()
        && let Ok(hits) = tmdb
            .discover_search(parsed_media_type, &parsed.title, parsed.year)
            .await
    {
        tmdb_candidates = hits.into_iter().take(5).collect();
    }

    let available_downloaders: Vec<Value> = state
        .downloaders
        .iter()
        .map(|e| json!({ "id": e.key(), "name": e.key(), "type": e.value().kind() }))
        .collect();
    let has_115 = state.drivers.default_115().is_some();
    let available_storages: Vec<Value> = state
        .drivers
        .list()
        .into_iter()
        .map(|d| {
            let is_115 = d.name == "115";
            json!({
                "id": d.name,
                "name": d.name,
                "supports_share_transfer": is_115,
                "supports_offline_download": is_115,
            })
        })
        .collect();

    let recommended_target = match kind {
        "cloud_share" => "share_transfer",
        "ed2k" => "cloud_offline",
        _ if !available_downloaders.is_empty() => "downloader",
        _ => "cloud_offline",
    };

    let targets = vec![
        json!({
            "target": "share_transfer",
            "label": "115 分享转存",
            "available": kind == "cloud_share" && has_115,
            "recommended": recommended_target == "share_transfer",
        }),
        json!({
            "target": "cloud_offline",
            "label": "115 云端离线",
            "available": (kind == "magnet" || kind == "ed2k") && has_115,
            "recommended": recommended_target == "cloud_offline",
        }),
        json!({
            "target": "downloader",
            "label": "BT 下载器",
            "available": (kind == "magnet" || kind == "torrent_url") && !available_downloaders.is_empty(),
            "recommended": recommended_target == "downloader",
        }),
    ];

    let cfg = state.config.read();
    let default_save_path = if cfg.organizer.share_transfer.save_path.trim().is_empty() {
        hexgate_core::config::DEFAULT_TRANSFER_INBOX_DIR.to_owned()
    } else {
        cfg.organizer.share_transfer.save_path.clone()
    };
    let default_dl = cfg.subscription.default_downloader_id.clone();
    let default_storage = if !req.storage_id.trim().is_empty() {
        req.storage_id.trim().to_owned()
    } else if !cfg.subscription.default_storage_id.trim().is_empty() {
        cfg.subscription.default_storage_id.clone()
    } else {
        "115".to_owned()
    };
    drop(cfg);

    api_ok(json!({
        "count": links.len(),
        "links": links,
        "kind": kind,
        "normalized_url": normalized_url,
        "receive_code": receive_code,
        "title": title,
        "info_hash": info_hash,
        "total_size": 0,
        "parsed_title": parsed.title,
        "parsed_year": parsed.year.unwrap_or(0),
        "parsed_season": parsed.season.unwrap_or(0),
        "parsed_episode": parsed.episode.unwrap_or(0),
        "parsed_media_type": parsed_media_type,
        "parsed_quality": parsed.resolution,
        "files": [],
        "tmdb_candidates": tmdb_candidates,
        "targets": targets,
        "recommended_target": recommended_target,
        "default_downloader_id": default_dl,
        "default_storage_id": default_storage,
        "default_save_path": default_save_path,
        "available_downloaders": available_downloaders,
        "available_storages": available_storages,
        "warnings": [],
    }))
}

#[derive(Deserialize)]
struct SubmitLinkReq {
    #[serde(default, alias = "url", alias = "input")]
    text: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    target: String,
    #[serde(default = "default_storage_115", alias = "storage_id")]
    storage: String,
    #[serde(default)]
    downloader_id: String,
    #[serde(default, alias = "save_path")]
    target_dir: String,
    #[serde(default)]
    paused: bool,
}

async fn submit_links(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SubmitLinkReq>,
) -> Response {
    let raw_text = if !req.receive_code.trim().is_empty() && !req.text.contains("password=") {
        format!("{} 访问码: {}", req.text.trim(), req.receive_code.trim())
    } else {
        req.text.trim().to_owned()
    };

    if req.target.trim().eq_ignore_ascii_case("downloader") {
        let dl_id = if !req.downloader_id.trim().is_empty() {
            req.downloader_id.trim().to_owned()
        } else {
            let def = state.config.read().subscription.default_downloader_id.clone();
            if !def.trim().is_empty() {
                def
            } else {
                state
                    .downloaders
                    .iter()
                    .next()
                    .map(|e| e.key().clone())
                    .unwrap_or_default()
            }
        };
        let Some(dl) = state.downloaders.get(&dl_id).map(|e| e.value().clone()) else {
            return api_err(StatusCode::BAD_REQUEST, "尚未配置并启用任何下载器");
        };
        let opts = hexgate_sources::AddTorrentOptions {
            save_path: (!req.target_dir.trim().is_empty()).then(|| req.target_dir.trim().to_owned()),
            tags: vec!["Hexgate".into(), "link-submit".into()],
            paused: req.paused,
            ..Default::default()
        };
        return match dl.add_url_with_options(req.text.trim(), &opts).await {
            Ok(res) => api_ok(json!({
                "ok": true,
                "target": "downloader",
                "submitted": 1,
                "info_hash": res.info_hash,
                "task_ref": format!("dl:{}", if res.info_hash.is_empty() { &dl_id } else { &res.info_hash }),
                "message": format!("已推送至下载器 {dl_id}"),
            })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, format!("推送下载器失败: {e}")),
        };
    }

    let links = inspect_resource_links(&raw_text);
    let mut submitted = 0usize;
    let mut errors = Vec::new();
    let mut seen_shares: HashSet<(String, String)> = HashSet::new();
    let mut seen_offline: HashSet<String> = HashSet::new();
    let mut offline_urls: Vec<String> = Vec::new();

    let resolved_dir = if links
        .iter()
        .any(|l| matches!(l.kind.as_str(), "115_share" | "magnet" | "ed2k"))
    {
        match resolve_target_dir_id(&state, &req.storage, &req.target_dir).await {
            Ok(id) => id,
            Err(e) => {
                return api_ok(json!({
                    "ok": false,
                    "detected": links.len(),
                    "submitted": 0,
                    "errors": [e.to_string()],
                }));
            }
        }
    } else {
        req.target_dir.clone()
    };

    for link in &links {
        match link.kind.as_str() {
            "115_share" => {
                let pwd = if !link.receive_code.is_empty() {
                    link.receive_code.clone()
                } else {
                    req.receive_code.trim().to_owned()
                };
                let key = (link.share_code.trim().to_owned(), pwd.clone());
                if !seen_shares.insert(key) {
                    continue;
                }
                match state
                    .services
                    .filemanager
                    .share_transfer(&req.storage, &link.share_code, &pwd, &resolved_dir)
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

    api_ok(json!({
        "ok": errors.is_empty() && submitted > 0,
        "detected": links.len(),
        "submitted": submitted,
        "errors": errors,
        "save_path": req.target_dir,
        "message": format!("已投递 {submitted} 项资源"),
    }))
}

// =============================================================================
// Resource Sources (`/api/sources/*`)
// =============================================================================

async fn list_sources(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let items: Vec<Value> = state
        .sources
        .iter()
        .map(|e| json!({ "id": e.key(), "kind": e.value().kind() }))
        .collect();
    Json(json!({ "sources": items }))
}

async fn get_source_order(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let order = state.config.read().subscription.source_order.clone();
    api_ok(json!({ "source_order": order }))
}

#[derive(Deserialize)]
struct UpdateSourceOrderReq {
    source_ids: Vec<String>,
}

async fn update_source_order(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<UpdateSourceOrderReq>,
) -> Response {
    let mut next = state.config_snapshot();
    let mut seen = HashSet::new();
    let cleaned: Vec<String> = req
        .source_ids
        .into_iter()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty() && seen.insert(s.to_ascii_lowercase()))
        .collect();
    next.subscription.source_order = cleaned.clone();
    match state.persist_config(None, next) {
        Ok(_) => api_ok(json!({ "ok": true, "source_order": cleaned })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_source_search_meta(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let cfg = state.config_snapshot();
    let sources: Vec<Value> = state
        .sources
        .iter()
        .map(|e| {
            let name = cfg
                .plugins
                .instances
                .iter()
                .find(|i| i.id == *e.key())
                .map(|i| i.name.clone())
                .filter(|n| !n.trim().is_empty())
                .unwrap_or_else(|| e.key().clone());
            json!({ "id": e.key(), "name": name, "plugin_type": e.value().kind() })
        })
        .collect();

    let storages: Vec<Value> = state
        .drivers
        .list()
        .into_iter()
        .map(|d| {
            let is_115 = d.name == "115";
            json!({
                "id": d.name,
                "name": d.name,
                "type": if is_115 { "115" } else { "storage" },
                "supports_share_transfer": is_115,
                "supports_offline_download": is_115,
            })
        })
        .collect();

    let downloaders: Vec<Value> = state
        .downloaders
        .iter()
        .map(|e| {
            let name = cfg
                .plugins
                .instances
                .iter()
                .find(|i| i.id == *e.key())
                .map(|i| i.name.clone())
                .filter(|n| !n.trim().is_empty())
                .unwrap_or_else(|| e.key().clone());
            json!({ "id": e.key(), "name": name, "plugin_type": e.value().kind() })
        })
        .collect();

    let default_storage = if !cfg.subscription.default_storage_id.trim().is_empty() {
        cfg.subscription.default_storage_id.clone()
    } else {
        "115".into()
    };
    let default_save_path = if !cfg.organizer.share_transfer.save_path.trim().is_empty() {
        cfg.organizer.share_transfer.save_path.clone()
    } else {
        hexgate_core::config::DEFAULT_TRANSFER_INBOX_DIR.to_owned()
    };
    let org_paths: Vec<String> = cfg
        .organizer
        .tasks
        .iter()
        .filter(|t| t.enabled && !t.task_type.eq_ignore_ascii_case("local"))
        .map(|t| t.source_path.trim().to_owned())
        .filter(|s| !s.is_empty())
        .collect();

    api_ok(json!({
        "sources": sources,
        "source_order": cfg.subscription.source_order,
        "hexpool_enabled": cfg.hexpool.enabled && !cfg.hexpool.node_token.trim().is_empty(),
        "storages": storages,
        "downloaders": downloaders,
        "defaults": {
            "storage_id": default_storage,
            "save_path": default_save_path,
            "hexpool_save_path": cfg.hexpool.effective_receive_dir(),
            "downloader_id": cfg.subscription.default_downloader_id,
            "auto_organize": cfg.organizer.share_transfer.auto_organize,
            "auto_generate_strm": cfg.organizer.share_transfer.auto_generate_strm,
            "organizer_source_paths": org_paths,
        }
    }))
}

#[derive(Deserialize, Default)]
struct ActiveSourceSearchReq {
    #[serde(default, alias = "keyword", alias = "q")]
    query: String,
    #[serde(default)]
    source_ids: Vec<String>,
    #[serde(default)]
    tmdb_id: Option<i64>,
    #[serde(default)]
    imdb_id: Option<String>,
    #[serde(default, alias = "media_type")]
    kind: String,
    #[serde(default)]
    season: Option<i32>,
    #[serde(default)]
    episode: Option<i32>,
}

async fn search_sources(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<ActiveSourceSearchReq>,
) -> Response {
    let selected: HashSet<String> = req
        .source_ids
        .iter()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .collect();
    let query = SearchQuery {
        keyword: req.query.trim().to_owned(),
        tmdb_id: req.tmdb_id.filter(|&id| id > 0),
        imdb_id: req.imdb_id.filter(|s| !s.trim().is_empty()),
        media_type: req.kind.trim().to_owned(),
        season: req.season.filter(|&s| s > 0),
        episode: req.episode.filter(|&e| e > 0),
    };

    let sources: Vec<(String, Arc<dyn hexgate_sources::ResourceSource>)> = state
        .sources
        .iter()
        .filter(|e| selected.is_empty() || selected.contains(e.key()))
        .map(|e| (e.key().clone(), e.value().clone()))
        .collect();

    let mut items = Vec::new();
    let mut source_stats = Vec::new();
    for (id, src) in sources {
        let start = std::time::Instant::now();
        match src.search_rich(&query).await {
            Ok(resp) => {
                let count = resp.items.len();
                let latency_ms = start.elapsed().as_millis() as i64;
                for it in resp.items {
                    let actions = if it.source_kind == "cloud_share"
                        || it.download_url.contains("115.com/s/")
                        || it.download_url.contains("115cdn.com/s/")
                        || it.download_url.contains("anxia.com/s/")
                    {
                        vec!["share_transfer", "share_preview"]
                    } else if it.source_kind == "pt" || it.source_kind == "torrent" {
                        vec!["downloader_submit"]
                    } else {
                        vec!["cloud_offline", "downloader_submit"]
                    };
                    items.push(json!({
                        "fingerprint": hexgate_sources::make_fingerprint(src.kind(), &it.download_url),
                        "source_instance_id": id,
                        "source_name": id,
                        "plugin_type": src.kind(),
                        "source_names": [id],
                        "external_id": it.external_id,
                        "source_kind": it.source_kind,
                        "provider": it.provider,
                        "category": it.category,
                        "title": it.title,
                        "subtitle": it.subtitle,
                        "detail_url": it.detail_url,
                        "download_url": it.download_url,
                        "receive_code": it.receive_code,
                        "ed2k": it.ed2k,
                        "info_hash": it.info_hash,
                        "tmdb_id": it.tmdb_id,
                        "size_bytes": it.size_bytes,
                        "seeders": it.seeders,
                        "leechers": it.leechers,
                        "published_at": it.published_at,
                        "download_factor": it.download_factor,
                        "hit_and_run": it.hit_and_run,
                        "requires_unlock": it.requires_unlock,
                        "unlock_cost": it.unlock_cost,
                        "unlocked": it.unlocked,
                        "actions": actions,
                    }));
                }
                source_stats.push(json!({
                    "source_id": id,
                    "source_name": id,
                    "plugin_type": src.kind(),
                    "count": count,
                    "latency_ms": latency_ms,
                    "warnings": resp.warnings,
                }));
            }
            Err(e) => {
                source_stats.push(json!({
                    "source_id": id,
                    "source_name": id,
                    "plugin_type": src.kind(),
                    "count": 0,
                    "latency_ms": start.elapsed().as_millis() as i64,
                    "error": e.to_string(),
                }));
            }
        }
    }

    api_ok(json!({
        "count": items.len(),
        "total": items.len(),
        "deduplicated": 0,
        "filtered_count": 0,
        "items": items,
        "source_stats": source_stats,
    }))
}

#[derive(Deserialize, Default)]
struct SourceFeedQuery {
    #[serde(default)]
    source_id: String,
    #[serde(default)]
    since_unix: i64,
    #[serde(default)]
    limit: Option<usize>,
}

async fn fetch_sources_feed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<SourceFeedQuery>,
    body: Bytes,
) -> Response {
    let body_q: SourceFeedQuery = serde_json::from_slice(&body).unwrap_or_default();
    let filter_id = if !body_q.source_id.trim().is_empty() {
        body_q.source_id.trim().to_owned()
    } else {
        q.source_id.trim().to_owned()
    };
    let since_unix = if body_q.since_unix > 0 {
        body_q.since_unix
    } else {
        q.since_unix
    };
    let limit = body_q.limit.or(q.limit).unwrap_or(50).clamp(1, 200);

    let sources: Vec<(String, Arc<dyn hexgate_sources::ResourceSource>)> = state
        .sources
        .iter()
        .filter(|e| filter_id.is_empty() || e.key() == &filter_id)
        .map(|e| (e.key().clone(), e.value().clone()))
        .collect();

    let mut all_items = Vec::new();
    let mut results = Vec::new();
    for (id, src) in sources {
        match src.fetch_feed(since_unix, limit).await {
            Ok(resp) => {
                let count = resp.items.len();
                all_items.extend(resp.items);
                results.push(json!({
                    "source_id": id,
                    "kind": src.kind(),
                    "ok": true,
                    "count": count,
                    "warnings": resp.warnings,
                }));
            }
            Err(e) => {
                results.push(json!({
                    "source_id": id,
                    "kind": src.kind(),
                    "ok": false,
                    "error": e.to_string(),
                }));
            }
        }
    }

    api_ok(json!({
        "count": all_items.len(),
        "items": all_items,
        "sources": results,
    }))
}

#[derive(Deserialize, Default)]
struct SourceDiagnoseReq {
    #[serde(default)]
    source_id: String,
}

async fn diagnose_sources(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Bytes,
) -> Response {
    let req: SourceDiagnoseReq = serde_json::from_slice(&body).unwrap_or_default();
    let filter_id = req.source_id.trim();

    let sources: Vec<(String, Arc<dyn hexgate_sources::ResourceSource>)> = state
        .sources
        .iter()
        .filter(|e| filter_id.is_empty() || e.key() == filter_id)
        .map(|e| (e.key().clone(), e.value().clone()))
        .collect();

    let mut reports = Vec::new();
    for (id, src) in sources {
        match src.diagnose().await {
            Ok(diag) => reports.push(json!({
                "source_id": id,
                "kind": src.kind(),
                "result": diag,
            })),
            Err(e) => reports.push(json!({
                "source_id": id,
                "kind": src.kind(),
                "result": {
                    "ok": false,
                    "latency_ms": 0,
                    "message": e.to_string(),
                    "sample_count": 0,
                    "checks": [],
                }
            })),
        }
    }
    api_ok(json!({ "ok": true, "reports": reports, "data": reports }))
}

#[derive(Deserialize)]
struct SharePreviewReq {
    #[serde(default)]
    storage_id: String,
    #[serde(default)]
    share_url: String,
    #[serde(default)]
    receive_code: String,
}

async fn preview_source_share(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SharePreviewReq>,
) -> Response {
    let share_url = req.share_url.trim();
    if share_url.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "分享链接不能为空");
    }
    let inspected = inspect_resource_links(share_url);
    let Some(link) = inspected.iter().find(|l| l.kind == "115_share") else {
        return api_err(StatusCode::BAD_REQUEST, "无法解析 115 分享链接");
    };
    let pwd = if !req.receive_code.trim().is_empty() {
        req.receive_code.trim().to_owned()
    } else {
        link.receive_code.clone()
    };
    let Some(drv) = state.pool115.primary_driver() else {
        return api_err(
            StatusCode::BAD_REQUEST,
            "未找到可用的 115 存储账号，请先在设置中配置",
        );
    };
    match drv.list_share_files_recursive(&link.share_code, &pwd, 2).await {
        Ok(items) => {
            let files: Vec<Value> = items
                .into_iter()
                .map(|it| {
                    json!({
                        "id": it.id,
                        "name": it.name,
                        "path": it.path,
                        "size": it.size,
                        "is_dir": it.is_dir,
                    })
                })
                .collect();
            api_ok(json!({
                "share_title": "",
                "storage_id": if req.storage_id.trim().is_empty() { "115" } else { req.storage_id.trim() },
                "files": files,
                "share_url": share_url,
                "receive_code": pwd,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

#[derive(Deserialize)]
struct SourceDispatchItem {
    #[serde(default)]
    download_url: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    sha1: String,
    #[serde(default)]
    title: String,
    #[serde(default)]
    size_bytes: i64,
}

#[derive(Deserialize)]
struct SourceDispatchReq {
    action: String,
    item: SourceDispatchItem,
    #[serde(default = "default_storage_115")]
    storage_id: String,
    #[serde(default)]
    save_path: String,
    #[serde(default)]
    downloader_id: String,
    #[serde(default)]
    paused: bool,
}

async fn dispatch_source_item(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SourceDispatchReq>,
) -> Response {
    match req.action.trim().to_ascii_lowercase().as_str() {
        "share_transfer" => {
            let inspected = inspect_resource_links(&req.item.download_url);
            let Some(link) = inspected.iter().find(|l| l.kind == "115_share") else {
                return api_err(StatusCode::BAD_REQUEST, "分享链接无效");
            };
            let pwd = if !req.item.receive_code.trim().is_empty() {
                req.item.receive_code.trim().to_owned()
            } else {
                link.receive_code.clone()
            };
            let dir_id = match resolve_target_dir_id(&state, &req.storage_id, &req.save_path).await
            {
                Ok(id) => id,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            match state
                .services
                .filemanager
                .share_transfer(&req.storage_id, &link.share_code, &pwd, &dir_id)
                .await
            {
                Ok(()) => api_ok(json!({
                    "ok": true,
                    "action": "share_transfer",
                    "save_path": req.save_path,
                    "message": "115 分享转存已提交",
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "cloud_offline" => {
            let url = req.item.download_url.trim();
            if url.is_empty() {
                return api_err(StatusCode::BAD_REQUEST, "下载链接不能为空");
            }
            let dir_id = match resolve_target_dir_id(&state, &req.storage_id, &req.save_path).await
            {
                Ok(id) => id,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            match state
                .services
                .filemanager
                .add_offline_batch(&req.storage_id, &[url.to_owned()], &dir_id)
                .await
            {
                Ok(ids) => api_ok(json!({
                    "ok": true,
                    "action": "cloud_offline",
                    "task_ids": ids,
                    "message": "云端离线下载已提交",
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "downloader_submit" => {
            let dl_id = if !req.downloader_id.trim().is_empty() {
                req.downloader_id.trim().to_owned()
            } else {
                state
                    .downloaders
                    .iter()
                    .next()
                    .map(|e| e.key().clone())
                    .unwrap_or_default()
            };
            let Some(dl) = state.downloaders.get(&dl_id).map(|e| e.value().clone()) else {
                return api_err(StatusCode::BAD_REQUEST, "尚未配置下载器");
            };
            let opts = hexgate_sources::AddTorrentOptions {
                save_path: (!req.save_path.trim().is_empty())
                    .then(|| req.save_path.trim().to_owned()),
                tags: vec!["Hexgate".into()],
                paused: req.paused,
                ..Default::default()
            };
            match dl
                .add_url_with_options(req.item.download_url.trim(), &opts)
                .await
            {
                Ok(res) => api_ok(json!({
                    "ok": true,
                    "action": "downloader_submit",
                    "info_hash": res.info_hash,
                    "message": format!("已提交至下载器 {dl_id}"),
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "hexpool_receive" => {
            let gw = match state.services.hexpool.gateway_client() {
                Ok(g) => g,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            let input = hexgate_services::ReceiveItemInput {
                sha1: req.item.sha1,
                file_size: req.item.size_bytes,
                file_name: req.item.title,
            };
            match state
                .services
                .hexpool
                .receive_batch_instant_transfer(
                    &gw,
                    &[input],
                    (!req.storage_id.trim().is_empty()).then_some(req.storage_id.as_str()),
                    (!req.save_path.trim().is_empty()).then_some(req.save_path.as_str()),
                )
                .await
            {
                Ok(res) => api_ok(json!({
                    "ok": res.failed == 0,
                    "action": "hexpool_receive",
                    "result": res,
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        other => api_err(StatusCode::BAD_REQUEST, format!("不支持的直发动作: {other}")),
    }
}

// =============================================================================
// Subscriptions: Complete Go & Stage 2D Alignment (19+ routes)
// =============================================================================

async fn hydrate_subscription_detail(state: &AppState, sub_id: i64) -> Option<Value> {
    let sub = state.store.get_subscription(sub_id).await.ok()??;
    let media = state.store.get_media_item(sub.media_item_id).await.ok().flatten();
    let wanted = state.store.list_wanted_items(sub_id).await.unwrap_or_default();
    let seasons = state
        .store
        .list_media_seasons(sub.media_item_id)
        .await
        .unwrap_or_default();
    let pinned_shares = load_pinned_shares(&state.store, sub_id)
        .await
        .unwrap_or_default();
    let episode_hints = state
        .subscription
        .pending_episode_hints(sub_id)
        .await
        .unwrap_or_default();
    let gap_meta = state
        .subscription
        .load_gap_meta(sub_id)
        .await
        .unwrap_or_default();

    let fulfilled_count = wanted.iter().filter(|w| w.status == "fulfilled").count();
    let wanted_count = wanted
        .iter()
        .filter(|w| w.in_scope && w.status != "skipped")
        .count();

    let mut obj = serde_json::to_value(&sub).unwrap_or_else(|_| json!({}));
    if let Some(map) = obj.as_object_mut() {
        if let Some(ref m) = media {
            map.insert("kind".into(), json!(m.kind));
            map.insert("tmdb_id".into(), json!(m.tmdb_id));
            map.insert("title".into(), json!(m.title));
            map.insert("original_title".into(), json!(m.original_title));
            map.insert("year".into(), json!(m.year));
            map.insert("poster_path".into(), json!(m.poster_path));
            map.insert("backdrop_path".into(), json!(m.backdrop_path));
            map.insert("media_status".into(), json!(m.status));
            map.insert("release_date".into(), json!(m.release_date));
        }
        map.insert("media".into(), json!(media));
        map.insert("seasons".into(), json!(seasons));
        map.insert("wanted".into(), json!(wanted));
        map.insert("wanted_count".into(), json!(wanted_count));
        map.insert("fulfilled_count".into(), json!(fulfilled_count));
        map.insert("pinned_shares".into(), json!(pinned_shares));
        map.insert("episode_hints".into(), json!(episode_hints));
        map.insert("episode_floors".into(), json!(gap_meta.episode_floors));
        map.insert("episode_caps".into(), json!(gap_meta.episode_caps));
    }
    Some(obj)
}

#[derive(Deserialize, Default)]
struct ListSubsQuery {
    #[serde(default)]
    status: String,
}

async fn list_subscriptions(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<ListSubsQuery>,
) -> Response {
    let rows = match state.store.list_subscriptions().await {
        Ok(r) => r,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    let status_filter = q.status.trim().to_ascii_lowercase();
    let mut items = Vec::with_capacity(rows.len());
    for row in rows {
        if !status_filter.is_empty()
            && status_filter != "all"
            && !row.status.eq_ignore_ascii_case(&status_filter)
        {
            continue;
        }
        if let Some(detail) = hydrate_subscription_detail(&state, row.id).await {
            items.push(detail);
        }
    }
    api_ok(json!({
        "subscriptions": items,
        "searching_ids": [],
    }))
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

    api_ok(json!({
        "ok": true,
        "status": status,
        "narrative": narrative,
        "checks": checks,
        "subscription_count": subs.len(),
        "active_claims": claims.len(),
        "source_count": source_count,
        "downloader_count": downloader_count,
    }))
}

fn build_sub_settings_view(state: &AppState) -> Value {
    let cfg = state.config_snapshot();
    let sub = &cfg.subscription;
    let available_sources: Vec<Value> = state
        .sources
        .iter()
        .map(|e| json!({ "id": e.key(), "name": e.key(), "plugin_type": e.value().kind() }))
        .collect();
    let resolved_storage = if !sub.default_storage_id.trim().is_empty() {
        sub.default_storage_id.clone()
    } else {
        "115".into()
    };
    json!({
        "scheduler_enabled": sub.effective_scheduler_enabled(),
        "feed_poll_interval_minutes": sub.effective_feed_poll_interval_minutes(),
        "active_search_interval_minutes": sub.effective_active_search_interval_minutes(),
        "staging_dir": sub.staging_dir.trim(),
        "default_storage_id": sub.default_storage_id.trim(),
        "resolved_default_storage_id": resolved_storage,
        "default_downloader_id": sub.default_downloader_id.trim(),
        "available_sources": available_sources,
        "source_order": sub.source_order,
    })
}

async fn get_subscription_settings(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    api_ok(json!({ "data": build_sub_settings_view(&state) }))
}

#[derive(Deserialize)]
struct PutSubSettingsReq {
    #[serde(default)]
    scheduler_enabled: Option<bool>,
    #[serde(default)]
    feed_poll_interval_minutes: Option<u64>,
    #[serde(default)]
    active_search_interval_minutes: Option<u64>,
    #[serde(default)]
    staging_dir: Option<String>,
    #[serde(default)]
    default_storage_id: Option<String>,
    #[serde(default)]
    default_downloader_id: Option<String>,
}

async fn put_subscription_settings(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<PutSubSettingsReq>,
) -> Response {
    let mut next = state.config_snapshot();
    if let Some(en) = req.scheduler_enabled {
        next.subscription.scheduler_enabled = Some(en);
        next.subscription.enabled = en;
    }
    if let Some(iv) = req.feed_poll_interval_minutes.filter(|&v| v > 0) {
        next.subscription.feed_poll_interval_minutes = iv.min(1440);
    }
    if let Some(iv) = req.active_search_interval_minutes.filter(|&v| v > 0) {
        next.subscription.active_search_interval_minutes = iv.min(1440);
    }
    if let Some(s) = req.staging_dir {
        next.subscription.staging_dir = s.trim().to_owned();
    }
    if let Some(s) = req.default_storage_id {
        next.subscription.default_storage_id = s.trim().to_owned();
    }
    if let Some(s) = req.default_downloader_id {
        next.subscription.default_downloader_id = s.trim().to_owned();
    }
    match state.persist_config(None, next) {
        Ok(_) => api_ok(json!({
            "message": "订阅后台设置已保存",
            "data": build_sub_settings_view(&state),
        })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct PrepareSubReq {
    #[serde(default = "default_tv")]
    kind: String,
    tmdb_id: i64,
}

async fn prepare_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<PrepareSubReq>,
) -> Response {
    if req.tmdb_id <= 0 {
        return api_err(StatusCode::BAD_REQUEST, "valid tmdb_id is required");
    }
    let tmdb = state.tmdb_client();
    let details = if tmdb.is_configured() {
        tmdb.fetch_subscription_details(&req.kind, req.tmdb_id)
            .await
            .ok()
    } else {
        None
    };
    let rules = state
        .store
        .list_subscription_rule_sets()
        .await
        .unwrap_or_default();
    let sources: Vec<Value> = state
        .sources
        .iter()
        .map(|e| json!({ "id": e.key(), "name": e.key(), "plugin_type": e.value().kind() }))
        .collect();
    let cfg = state.config.read();
    api_ok(json!({
        "kind": req.kind,
        "tmdb_id": req.tmdb_id,
        "details": details,
        "rule_sets": rules,
        "available_sources": sources,
        "default_storage_id": if cfg.subscription.default_storage_id.is_empty() { "115" } else { &cfg.subscription.default_storage_id },
        "default_downloader_id": cfg.subscription.default_downloader_id,
    }))
}

#[derive(Deserialize)]
struct CreateSubReq {
    #[serde(default)]
    media: Option<MediaItemRow>,
    #[serde(default)]
    kind: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    title: String,
    #[serde(default = "default_storage_115")]
    target_storage_id: String,
    #[serde(default)]
    downloader_id: String,
    #[serde(default)]
    rule_set_id: Option<i64>,
    #[serde(default)]
    seasons: Vec<i64>,
    #[serde(default)]
    seasons_episodes: Vec<(i64, i64)>,
    #[serde(default)]
    follow_future: Option<bool>,
    #[serde(default)]
    upgrade_enabled: Option<bool>,
    #[serde(default)]
    source_ids: Vec<String>,
    #[serde(default)]
    pinned_shares: Vec<PinnedShare>,
}

async fn create_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateSubReq>,
) -> Response {
    let mut seasons_episodes = req.seasons_episodes.clone();
    let mut media_seasons_to_save: Vec<MediaSeasonRow> = Vec::new();

    let media = if let Some(m) = req.media {
        m
    } else {
        let kind = if req.kind.trim().is_empty() {
            "tv".to_owned()
        } else {
            req.kind.trim().to_ascii_lowercase()
        };
        if req.tmdb_id <= 0 && req.title.trim().is_empty() {
            return api_err(StatusCode::BAD_REQUEST, "media or tmdb_id is required");
        }
        let tmdb = state.tmdb_client();
        if req.tmdb_id > 0
            && tmdb.is_configured()
            && let Ok(det) = tmdb.fetch_subscription_details(&kind, req.tmdb_id).await
        {
            if seasons_episodes.is_empty() && kind == "tv" {
                let wanted_seasons: HashSet<i64> = req.seasons.iter().copied().collect();
                for s in &det.seasons {
                    if s.season_number <= 0 {
                        continue;
                    }
                    if !wanted_seasons.is_empty()
                        && !wanted_seasons.contains(&(s.season_number as i64))
                    {
                        continue;
                    }
                    let ep_count = s.episode_count.max(s.episodes.len() as i32).max(1) as i64;
                    seasons_episodes.push((s.season_number as i64, ep_count));
                    media_seasons_to_save.push(MediaSeasonRow {
                        id: 0,
                        media_item_id: 0,
                        season_number: s.season_number as i64,
                        name: s.name.clone(),
                        air_date: s.air_date.clone(),
                        episode_count: ep_count,
                        episodes_json: serde_json::to_string(&s.episodes).unwrap_or_else(|_| "[]".into()),
                        created_at: String::new(),
                        updated_at: String::new(),
                    });
                }
            }
            MediaItemRow {
                id: 0,
                kind,
                tmdb_id: det.tmdb_id,
                imdb_id: det.imdb_id,
                douban_id: String::new(),
                title: det.title,
                original_title: det.original_title,
                year: det.year.unwrap_or(0) as i64,
                status: det.status,
                release_date: det.release_date,
                poster_path: det.poster_path,
                backdrop_path: det.backdrop_path,
                created_at: String::new(),
                updated_at: String::new(),
            }
        } else {
            if seasons_episodes.is_empty() && kind == "tv" {
                for s in &req.seasons {
                    if *s > 0 {
                        seasons_episodes.push((*s, 1));
                    }
                }
            }
            MediaItemRow {
                id: 0,
                kind,
                tmdb_id: req.tmdb_id,
                imdb_id: String::new(),
                douban_id: String::new(),
                title: if req.title.trim().is_empty() {
                    format!("TMDB #{}", req.tmdb_id)
                } else {
                    req.title.trim().to_owned()
                },
                original_title: req.title.trim().to_owned(),
                year: 0,
                status: String::new(),
                release_date: String::new(),
                poster_path: String::new(),
                backdrop_path: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            }
        }
    };

    let target_storage = if req.target_storage_id.trim().is_empty() {
        "115"
    } else {
        req.target_storage_id.trim()
    };

    match state
        .subscription
        .subscribe_media(&media, &seasons_episodes, target_storage)
        .await
    {
        Ok(id) => {
            if !media_seasons_to_save.is_empty()
                && let Ok(Some(sub)) = state.store.get_subscription(id).await
            {
                for ms in &mut media_seasons_to_save {
                    ms.media_item_id = sub.media_item_id;
                }
                let _ = state
                    .store
                    .upsert_media_seasons(sub.media_item_id, &media_seasons_to_save)
                    .await;
            }
            // Apply optional extended subscription settings
            let now = Utc::now().to_rfc3339();
            if req.rule_set_id.is_some()
                || !req.downloader_id.trim().is_empty()
                || req.follow_future.is_some()
                || req.upgrade_enabled.is_some()
                || !req.source_ids.is_empty()
            {
                let src_json = if req.source_ids.is_empty() {
                    None
                } else {
                    Some(serde_json::to_string(&req.source_ids).unwrap_or_else(|_| "[]".into()))
                };
                let _ = sqlx::query(
                    r#"UPDATE subscriptions
                       SET rule_set_id = COALESCE(?, rule_set_id),
                           downloader_id = CASE WHEN ? <> '' THEN ? ELSE downloader_id END,
                           follow_future = COALESCE(?, follow_future),
                           upgrade_enabled = COALESCE(?, upgrade_enabled),
                           source_ids_json = COALESCE(?, source_ids_json),
                           updated_at = ?
                       WHERE id = ?"#,
                )
                .bind(req.rule_set_id)
                .bind(req.downloader_id.trim())
                .bind(req.downloader_id.trim())
                .bind(req.follow_future)
                .bind(req.upgrade_enabled)
                .bind(src_json)
                .bind(&now)
                .bind(id)
                .execute(state.store.pool())
                .await;
            }
            if !req.pinned_shares.is_empty() {
                let _ = save_pinned_shares(&state.store, id, &req.pinned_shares).await;
            }

            let detail = hydrate_subscription_detail(&state, id).await;
            state.emit_topic_event(
                "subscriptions",
                json!({ "action": "created", "subscription_id": id }),
            );
            api_ok(json!({
                "id": id,
                "subscription": detail,
                "reused": false,
                "search_queued": false,
                "search_running": false,
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_subscription_detail(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let Some(detail) = hydrate_subscription_detail(&state, id).await else {
        return api_err(StatusCode::NOT_FOUND, "subscription not found");
    };
    let wanted = state.store.list_wanted_items(id).await.unwrap_or_default();
    api_ok(json!({
        "subscription": detail,
        "wanted": wanted,
        "searching": false,
    }))
}

#[derive(Deserialize, Default)]
struct UpdateSubReq {
    #[serde(default)]
    rule_set_id: Option<i64>,
    #[serde(default)]
    selection_mode: Option<String>,
    #[serde(default)]
    target_storage_id: Option<String>,
    #[serde(default)]
    playback_storage_id: Option<String>,
    #[serde(default)]
    downloader_id: Option<String>,
    #[serde(default)]
    follow_future: Option<bool>,
    #[serde(default)]
    upgrade_enabled: Option<bool>,
    #[serde(default)]
    seasons: Option<Vec<i64>>,
    #[serde(default)]
    source_ids: Option<Vec<String>>,
    #[serde(default)]
    pinned_shares: Option<Vec<PinnedShare>>,
}

async fn update_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<UpdateSubReq>,
) -> Response {
    let Some(_) = state.store.get_subscription(id).await.ok().flatten() else {
        return api_err(StatusCode::NOT_FOUND, "subscription not found");
    };
    let seasons_json = req
        .seasons
        .map(|s| serde_json::to_string(&s).unwrap_or_else(|_| "[]".into()));
    let source_ids_json = req
        .source_ids
        .map(|s| serde_json::to_string(&s).unwrap_or_else(|_| "[]".into()));
    let now = Utc::now().to_rfc3339();
    if let Err(e) = sqlx::query(
        r#"UPDATE subscriptions
           SET rule_set_id = COALESCE(?, rule_set_id),
               selection_mode = COALESCE(?, selection_mode),
               target_storage_id = COALESCE(?, target_storage_id),
               playback_storage_id = COALESCE(?, playback_storage_id),
               downloader_id = COALESCE(?, downloader_id),
               follow_future = COALESCE(?, follow_future),
               upgrade_enabled = COALESCE(?, upgrade_enabled),
               seasons_json = COALESCE(?, seasons_json),
               source_ids_json = COALESCE(?, source_ids_json),
               updated_at = ?
           WHERE id = ?"#,
    )
    .bind(req.rule_set_id)
    .bind(req.selection_mode)
    .bind(req.target_storage_id)
    .bind(req.playback_storage_id)
    .bind(req.downloader_id)
    .bind(req.follow_future)
    .bind(req.upgrade_enabled)
    .bind(seasons_json)
    .bind(source_ids_json)
    .bind(&now)
    .bind(id)
    .execute(state.store.pool())
    .await
    {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }
    if let Some(shares) = req.pinned_shares {
        let _ = save_pinned_shares(&state.store, id, &shares).await;
    }
    let detail = hydrate_subscription_detail(&state, id).await;
    api_ok(json!({ "subscription": detail }))
}

async fn pause_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.pause_subscription(id).await {
        Ok(()) => {
            let detail = hydrate_subscription_detail(&state, id).await;
            api_ok(json!({ "status": "paused", "subscription": detail }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn resume_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.resume_subscription(id).await {
        Ok(()) => {
            let detail = hydrate_subscription_detail(&state, id).await;
            api_ok(json!({ "status": "active", "subscription": detail }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.delete_subscription(id).await {
        Ok(n) => api_ok(json!({ "ok": true, "deleted": n })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct EpisodeFloorReq {
    #[serde(alias = "season_number")]
    season: i64,
    #[serde(default, alias = "floor")]
    min_episode: i64,
    #[serde(default)]
    dismiss: bool,
}

async fn apply_episode_floor(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<EpisodeFloorReq>,
) -> Response {
    if req.dismiss {
        return match state.subscription.dismiss_episode_hint(id, req.season).await {
            Ok(()) => {
                let detail = hydrate_subscription_detail(&state, id).await;
                api_ok(json!({ "dismissed": true, "skipped": 0, "expanded": 0, "subscription": detail }))
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }
    match state
        .subscription
        .apply_episode_floor(id, req.season, req.min_episode)
        .await
    {
        Ok(expanded) => {
            let detail = hydrate_subscription_detail(&state, id).await;
            api_ok(json!({
                "skipped": expanded,
                "expanded": expanded,
                "subscription": detail,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

#[derive(Deserialize)]
struct EpisodeCapReq {
    #[serde(alias = "season_number")]
    season: i64,
    #[serde(default = "default_cap_start")]
    start: i64,
    #[serde(default)]
    end: Option<i64>,
}
fn default_cap_start() -> i64 {
    1
}

async fn apply_episode_cap(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<EpisodeCapReq>,
) -> Response {
    match state
        .subscription
        .apply_episode_cap(
            id,
            req.season,
            EpisodeCap {
                start: req.start.max(1),
                end: req.end,
            },
        )
        .await
    {
        Ok(affected) => {
            let detail = hydrate_subscription_detail(&state, id).await;
            api_ok(json!({
                "ok": true,
                "affected": affected,
                "subscription": detail,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn list_sub_episode_hints(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.pending_episode_hints(id).await {
        Ok(hints) => api_ok(json!({ "hints": hints, "data": hints })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct PostEpisodeHintReq {
    #[serde(alias = "season_number")]
    season: i64,
    #[serde(default)]
    dismiss: bool,
    #[serde(default)]
    site_episode: i64,
    #[serde(default)]
    site_title: String,
    #[serde(default)]
    douban_count: i64,
}

async fn post_sub_episode_hint(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<PostEpisodeHintReq>,
) -> Response {
    if req.dismiss {
        return match state.subscription.dismiss_episode_hint(id, req.season).await {
            Ok(()) => api_ok(json!({ "ok": true, "dismissed": true })),
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }
    match state
        .subscription
        .record_episode_evidence(
            id,
            req.season,
            req.site_episode,
            &req.site_title,
            req.douban_count,
        )
        .await
    {
        Ok(()) => {
            let hints = state
                .subscription
                .pending_episode_hints(id)
                .await
                .unwrap_or_default();
            api_ok(json!({ "ok": true, "hints": hints }))
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn dismiss_sub_episode_hint(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((id, season)): Path<(i64, i64)>,
) -> Response {
    match state.subscription.dismiss_episode_hint(id, season).await {
        Ok(()) => api_ok(json!({ "ok": true, "dismissed": true })),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn reconcile_subscription_now(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.reconcile_subscription(id, None).await {
        Ok(report) => {
            let detail = hydrate_subscription_detail(&state, id).await;
            api_ok(json!({
                "ok": true,
                "report": report,
                "subscription": detail,
            }))
        }
        Err(hexgate_core::HexError::NotFound(msg)) => api_err(StatusCode::NOT_FOUND, msg),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// --- Per-subscription & global Smart Memory ---

async fn get_sub_smart_memory(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let global = load_smart_memory(&state.store).await.unwrap_or_default();
    let pref = state
        .store
        .get_user_preference("sub_smart_memory", &id.to_string())
        .await
        .ok()
        .flatten()
        .and_then(|r| serde_json::from_str::<Value>(&r.value_json).ok());
    api_ok(json!({
        "subscription_id": id,
        "override": pref,
        "global": global,
    }))
}

async fn put_sub_smart_memory(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(payload): Json<Value>,
) -> Response {
    match state
        .store
        .put_user_preference("sub_smart_memory", &id.to_string(), &payload.to_string())
        .await
    {
        Ok(()) => api_ok(json!({ "ok": true, "subscription_id": id, "override": payload })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// --- Per-subscription Pinned Shares ---

async fn list_sub_pinned_shares(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match load_pinned_shares(&state.store, id).await {
        Ok(shares) => api_ok(json!({ "pinned_shares": shares, "data": shares })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct AddPinnedShareReq {
    url: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    provider: String,
    #[serde(default)]
    status: String,
}

async fn add_sub_pinned_share(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<AddPinnedShareReq>,
) -> Response {
    let url = req.url.trim();
    if url.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "url is required");
    }
    let mut shares = load_pinned_shares(&state.store, id)
        .await
        .unwrap_or_default();
    if !shares.iter().any(|s| s.url == url) {
        shares.push(PinnedShare {
            url: url.to_owned(),
            receive_code: req.receive_code.trim().to_owned(),
            provider: if req.provider.trim().is_empty() {
                "115".into()
            } else {
                req.provider.trim().to_owned()
            },
            status: if req.status.trim().is_empty() {
                "active".into()
            } else {
                req.status.trim().to_owned()
            },
            last_checked_at: String::new(),
            last_file_count: 0,
        });
    }
    match save_pinned_shares(&state.store, id, &shares).await {
        Ok(()) => api_ok(json!({ "ok": true, "pinned_shares": shares })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct DeletePinnedShareQuery {
    #[serde(default)]
    url: String,
}

async fn delete_sub_pinned_share(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Query(q): Query<DeletePinnedShareQuery>,
    body: Bytes,
) -> Response {
    let body_q: DeletePinnedShareQuery = serde_json::from_slice(&body).unwrap_or_default();
    let target_url = if !body_q.url.trim().is_empty() {
        body_q.url.trim()
    } else {
        q.url.trim()
    };
    let mut shares = load_pinned_shares(&state.store, id)
        .await
        .unwrap_or_default();
    let before = shares.len();
    if target_url.is_empty() {
        shares.clear();
    } else {
        shares.retain(|s| s.url != target_url);
    }
    let removed = before.saturating_sub(shares.len());
    match save_pinned_shares(&state.store, id, &shares).await {
        Ok(()) => api_ok(json!({ "ok": true, "removed": removed, "pinned_shares": shares })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn watch_sub_pinned_shares_now(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let shares = load_pinned_shares(&state.store, id)
        .await
        .unwrap_or_default();
    api_ok(json!({
        "ok": true,
        "subscription_id": id,
        "checked_shares": shares.len(),
        "transferred_units": 0,
    }))
}

// --- Per-subscription Attempts, Activities, Notices, Candidates, Schedules ---

#[derive(Deserialize, Default)]
struct SubLimitQuery {
    #[serde(default)]
    limit: Option<i64>,
    #[serde(default)]
    offset: Option<i64>,
}

async fn list_sub_attempts(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Query(q): Query<SubLimitQuery>,
) -> Response {
    let limit = q.limit.unwrap_or(50).clamp(1, 200);
    match state.store.list_subscription_attempts(id, limit).await {
        Ok(items) => api_ok(json!({ "attempts": items, "data": items })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_sub_activities(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Query(q): Query<SubLimitQuery>,
) -> Response {
    let limit = q.limit.unwrap_or(50).clamp(1, 200);
    let offset = q.offset.unwrap_or(0).max(0);
    match state
        .store
        .list_subscription_activities(id, limit, offset)
        .await
    {
        Ok((items, total)) => api_ok(json!({ "activities": items, "total": total, "data": items })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_sub_notices(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let all = state
        .store
        .list_active_subscription_notices(None)
        .await
        .unwrap_or_default();
    let id_str = id.to_string();
    let filtered: Vec<_> = all
        .into_iter()
        .filter(|n| n.target_id == id_str || n.dedupe_key.contains(&format!(":{id}:")))
        .collect();
    api_ok(json!({ "notices": filtered, "data": filtered }))
}

async fn list_sub_candidates(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Query(q): Query<SubLimitQuery>,
) -> Response {
    let Some(sub) = state.store.get_subscription(id).await.ok().flatten() else {
        return api_err(StatusCode::NOT_FOUND, "subscription not found");
    };
    let Some(media) = state
        .store
        .get_media_item(sub.media_item_id)
        .await
        .ok()
        .flatten()
    else {
        return api_ok(json!({ "candidates": [], "data": [] }));
    };
    let filter = hexgate_db::MediaCandidateFilter {
        tmdb_id: media.tmdb_id,
        imdb_id: media.imdb_id,
        douban_id: media.douban_id,
        titles: vec![media.title, media.original_title],
        now_iso: None,
    };
    let limit = q.limit.unwrap_or(50).clamp(1, 200);
    match state.store.list_candidates_for_media(&filter, limit).await {
        Ok(items) => api_ok(json!({ "candidates": items, "data": items })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_sub_schedules(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let obligations = state
        .store
        .list_schedule_obligations_by_subscription(id)
        .await
        .unwrap_or_default();
    let movie_schedule = state
        .store
        .get_movie_search_schedule(id)
        .await
        .ok()
        .flatten();
    api_ok(json!({
        "subscription_id": id,
        "obligations": obligations,
        "movie_schedule": movie_schedule,
    }))
}

async fn list_all_subscription_activities(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<SubLimitQuery>,
) -> Response {
    let limit = q.limit.unwrap_or(50).clamp(1, 200);
    let offset = q.offset.unwrap_or(0).max(0);
    let rows: Vec<SubscriptionActivityRow> = sqlx::query_as(
        "SELECT * FROM subscription_activities ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?",
    )
    .bind(limit)
    .bind(offset)
    .fetch_all(state.store.pool())
    .await
    .unwrap_or_default();
    let total: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM subscription_activities")
        .fetch_one(state.store.pool())
        .await
        .unwrap_or(0);
    api_ok(json!({ "activities": rows, "total": total, "data": rows }))
}

async fn list_all_subscription_notices(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<SubLimitQuery>,
) -> Response {
    let limit = q.limit.unwrap_or(100).clamp(1, 500) as usize;
    match state.store.list_active_subscription_notices(None).await {
        Ok(mut rows) => {
            rows.truncate(limit);
            api_ok(json!({ "notices": rows, "data": rows }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn mark_subscription_notice_read(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<String>,
) -> Response {
    let now = Utc::now().to_rfc3339();
    let affected = if let Ok(num_id) = id.trim().parse::<i64>() {
        sqlx::query("UPDATE subscription_notices SET status = 'resolved', updated_at = ? WHERE id = ?")
            .bind(&now)
            .bind(num_id)
            .execute(state.store.pool())
            .await
            .map(|r| r.rows_affected())
            .unwrap_or(0)
    } else {
        state
            .store
            .resolve_subscription_notice(id.trim())
            .await
            .unwrap_or(0)
    };
    api_ok(json!({ "ok": true, "resolved": affected }))
}

// --- Global Candidates, Feed Demand, Schedules & Polls ---

#[derive(Deserialize, Default)]
struct CandidatesQuery {
    #[serde(default)]
    q: String,
    #[serde(default)]
    source_kind: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    limit: Option<i64>,
}

async fn list_subscription_candidates(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<CandidatesQuery>,
) -> Response {
    let limit = q.limit.unwrap_or(50).clamp(1, 200);
    match state
        .store
        .list_resource_candidates(
            (!q.q.trim().is_empty()).then_some(q.q.trim()),
            (!q.source_kind.trim().is_empty()).then_some(q.source_kind.trim()),
            (q.tmdb_id > 0).then_some(q.tmdb_id),
            limit,
        )
        .await
    {
        Ok(items) => api_ok(json!({ "candidates": items, "data": items })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct IngestCandidatesReq {
    #[serde(default)]
    source_id: String,
    items: Vec<hexgate_sources::SourceItem>,
}

async fn ingest_subscription_candidates(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<IngestCandidatesReq>,
) -> Response {
    if req.items.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "items 不能为空");
    }
    let src_id = if req.source_id.trim().is_empty() {
        "manual_ingest"
    } else {
        req.source_id.trim()
    };
    let rows: Vec<hexgate_db::ResourceCandidateRow> = req
        .items
        .into_iter()
        .map(|it| {
            let fp = hexgate_sources::make_fingerprint(
                if it.provider.is_empty() { src_id } else { &it.provider },
                if !it.download_url.is_empty() { &it.download_url } else { &it.title },
            );
            hexgate_db::ResourceCandidateRow {
                fingerprint: fp,
                source_instance_id: src_id.to_owned(),
                source_kind: if it.source_kind.is_empty() {
                    "cloud_share".into()
                } else {
                    it.source_kind
                },
                provider: it.provider,
                category: it.category,
                external_id: it.external_id,
                title: it.title,
                subtitle: it.subtitle,
                detail_url: it.detail_url,
                download_url: it.download_url,
                receive_code: it.receive_code,
                ed2k: it.ed2k,
                info_hash: it.info_hash,
                imdb_id: it.imdb_id,
                douban_id: it.douban_id,
                tmdb_id: it.tmdb_id,
                size_bytes: it.size_bytes,
                seeders: it.seeders.map(i64::from),
                leechers: it.leechers.map(i64::from),
                download_factor: it.download_factor,
                hit_and_run: it.hit_and_run,
                requires_unlock: it.requires_unlock,
                unlock_cost: i64::from(it.unlock_cost),
                ..Default::default()
            }
        })
        .collect();
    match state.store.upsert_resource_candidates_batch(&rows).await {
        Ok(n) => api_ok(json!({ "ok": true, "ingested": n })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_subscription_feed_demand(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let sources: Vec<Value> = state
        .sources
        .iter()
        .map(|e| {
            json!({
                "source_id": e.key(),
                "plugin_type": e.value().kind(),
                "active": true,
                "demand_reason": "enabled",
            })
        })
        .collect();
    api_ok(json!({ "sources": sources }))
}

async fn poll_subscription_feeds(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let sources: Vec<(String, Arc<dyn hexgate_sources::ResourceSource>)> = state
        .sources
        .iter()
        .map(|e| (e.key().clone(), e.value().clone()))
        .collect();
    let mut fetched = 0usize;
    let mut polled = 0usize;
    for (_id, src) in sources {
        if let Ok(resp) = src.fetch_feed(0, 50).await {
            polled += 1;
            fetched += resp.items.len();
        }
    }
    api_ok(json!({ "ok": true, "polled_sources": polled, "fetched_items": fetched }))
}

async fn poll_subscription_pt(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let active = state
        .store
        .list_active_attempts_by_method(Some("pt"))
        .await
        .unwrap_or_default();
    api_ok(json!({ "ok": true, "checked_attempts": active.len() }))
}

async fn poll_subscription_organizing(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let (jobs, _) = state
        .store
        .query_media_pipeline_jobs(Some("pending"), None, 50, 0)
        .await
        .unwrap_or_default();
    api_ok(json!({ "ok": true, "pending_pipelines": jobs.len() }))
}

async fn get_subscription_schedule(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let subs = state.store.list_subscriptions().await.unwrap_or_default();
    let mut items = Vec::new();
    for s in subs {
        let obligations = state
            .store
            .list_schedule_obligations_by_subscription(s.id)
            .await
            .unwrap_or_default();
        for ob in obligations {
            items.push(ob);
        }
    }
    api_ok(json!({
        "items": items,
        "today": Utc::now().format("%Y-%m-%d").to_string(),
    }))
}

async fn get_subscription_schedule_reschedules(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<SubLimitQuery>,
) -> Response {
    let limit = q.limit.unwrap_or(50).clamp(1, 200);
    let rescheduled = state
        .store
        .list_rescheduled_obligations(limit)
        .await
        .unwrap_or_default();
    let mut movies = state
        .store
        .list_movie_search_schedules(&[])
        .await
        .unwrap_or_default();
    movies.truncate(limit as usize);
    api_ok(json!({
        "rescheduled": rescheduled,
        "movie_schedules": movies,
    }))
}

async fn refresh_subscription_metadata(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let tmdb = state.tmdb_client();
    if !tmdb.is_configured() {
        return api_ok(json!({ "refreshed": 0, "warning": "TMDB API key 未配置" }));
    }
    let subs = state.store.list_subscriptions().await.unwrap_or_default();
    let mut refreshed = 0usize;
    for sub in subs {
        let Some(media) = state
            .store
            .get_media_item(sub.media_item_id)
            .await
            .ok()
            .flatten()
        else {
            continue;
        };
        if media.tmdb_id <= 0 {
            continue;
        }
        if let Ok(det) = tmdb.fetch_subscription_details(&media.kind, media.tmdb_id).await {
            let seasons: Vec<MediaSeasonRow> = det
                .seasons
                .iter()
                .map(|s| MediaSeasonRow {
                    id: 0,
                    media_item_id: media.id,
                    season_number: s.season_number as i64,
                    name: s.name.clone(),
                    air_date: s.air_date.clone(),
                    episode_count: s.episode_count.max(s.episodes.len() as i32) as i64,
                    episodes_json: serde_json::to_string(&s.episodes).unwrap_or_else(|_| "[]".into()),
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .collect();
            let _ = state.store.upsert_media_seasons(media.id, &seasons).await;
            let _ = state.subscription.reconcile_subscription(sub.id, None).await;
            refreshed += 1;
        }
    }
    api_ok(json!({ "refreshed": refreshed, "warning": "" }))
}

async fn search_subscription_now(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let Some(sub) = state.store.get_subscription(id).await.ok().flatten() else {
        return api_err(StatusCode::NOT_FOUND, "subscription not found");
    };
    let Some(media) = state
        .store
        .get_media_item(sub.media_item_id)
        .await
        .ok()
        .flatten()
    else {
        return api_err(StatusCode::NOT_FOUND, "media item not found");
    };

    let query = SearchQuery {
        keyword: media.title.clone(),
        tmdb_id: (media.tmdb_id > 0).then_some(media.tmdb_id),
        imdb_id: (!media.imdb_id.is_empty()).then(|| media.imdb_id.clone()),
        media_type: media.kind.clone(),
        season: None,
        episode: None,
    };

    let sources: Vec<Arc<dyn hexgate_sources::ResourceSource>> =
        state.sources.iter().map(|e| e.value().clone()).collect();
    let mut candidates = Vec::new();
    for src in &sources {
        if let Ok(items) = src.search(&query).await {
            candidates.extend(items);
        }
    }

    let pref = QualityPreference::default();
    match execute_subscription_dispatch(&state, id, media.tmdb_id, &candidates, &pref).await {
        Ok(outcome) => api_ok(json!({
            "subscription_id": id,
            "title": media.title,
            "queried_sources": sources.len(),
            "fetched_items": candidates.len(),
            "matched_items": outcome.best_candidates.len(),
            "dispatched_units": outcome.delivered_count,
            "outcome": outcome,
        })),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn grab_wanted_now(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((sub_id, wanted_id)): Path<(i64, i64)>,
) -> Response {
    let Some(wanted) = state.store.get_wanted_item(wanted_id).await.ok().flatten() else {
        return api_err(StatusCode::NOT_FOUND, "wanted item not found");
    };
    if wanted.subscription_id != sub_id {
        return api_err(StatusCode::BAD_REQUEST, "wanted item does not belong to subscription");
    }
    let _ = sqlx::query(
        "UPDATE subscription_wanted_items SET status = 'wanted', updated_at = ? WHERE id = ?",
    )
    .bind(Utc::now().to_rfc3339())
    .bind(wanted_id)
    .execute(state.store.pool())
    .await;
    api_ok(json!({
        "ok": true,
        "subscription_id": sub_id,
        "wanted_id": wanted_id,
        "message": "已加入抓取队列",
    }))
}

async fn reselect_wanted_now(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((sub_id, wanted_id)): Path<(i64, i64)>,
) -> Response {
    let Some(wanted) = state.store.get_wanted_item(wanted_id).await.ok().flatten() else {
        return api_err(StatusCode::NOT_FOUND, "wanted item not found");
    };
    if wanted.subscription_id != sub_id {
        return api_err(StatusCode::BAD_REQUEST, "wanted item does not belong to subscription");
    }
    let _ = state
        .store
        .release_episode_claims_by_wanted_ids(&[wanted_id])
        .await;
    let _ = sqlx::query(
        "UPDATE subscription_wanted_items SET status = 'wanted', active_info_hash = '', updated_at = ? WHERE id = ?",
    )
    .bind(Utc::now().to_rfc3339())
    .bind(wanted_id)
    .execute(state.store.pool())
    .await;
    api_ok(json!({
        "ok": true,
        "subscription_id": sub_id,
        "wanted_id": wanted_id,
        "message": "已释放旧选源并重置为待抓状态",
    }))
}

async fn subscription_gaps(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.subscription.compute_gaps(id).await {
        Ok(gaps) => api_ok(gaps),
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
        if let Some(driver) = state
            .drivers
            .get(storage)
            .or_else(|| state.drivers.default_115())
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
        .ok_or_else(|| {
            hexgate_core::HexError::NotFound(format!("subscription {sub_id} not found"))
        })?;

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
    let fallback_dl: Option<Arc<dyn hexgate_sources::DownloaderClient>> = if explicit_dl.is_none()
    {
        state.downloaders.iter().next().map(|e| e.value().clone())
    } else {
        None
    };
    let has_target_driver = state.drivers.get(target_storage).is_some();

    let mut planned: Vec<(
        i64,
        i64,
        &hexgate_subscription::ScoredCandidate,
        PlannedDelivery,
    )> = Vec::with_capacity(plan.best_candidates.len());
    let mut needs_dir_id = false;
    let mut distinct_offline_urls: Vec<String> = Vec::new();
    let mut seen_offline_urls: HashSet<String> = HashSet::new();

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

    let resolved_dir_res: Option<std::result::Result<String, String>> = if needs_dir_id {
        Some(
            resolve_target_dir_id(state, target_storage, &default_save_dir)
                .await
                .map_err(|e| e.to_string()),
        )
    } else {
        None
    };

    let offline_batch_res: Option<std::result::Result<HashMap<String, String>, String>> =
        if !distinct_offline_urls.is_empty() {
            match resolved_dir_res.as_ref() {
                Some(Ok(dir_id)) => match state
                    .services
                    .filemanager
                    .add_offline_batch(target_storage, &distinct_offline_urls, dir_id)
                    .await
                {
                    Ok(ids) => {
                        let mut map = HashMap::with_capacity(distinct_offline_urls.len());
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

    let mut share_cache: HashMap<(String, String), std::result::Result<String, String>> =
        HashMap::new();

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
        state.emit_topic_event(
            "subscriptions",
            json!({
                "action": "dispatched",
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
        Ok(outcome) => api_ok(outcome),
        Err(hexgate_core::HexError::NotFound(msg)) => api_err(StatusCode::NOT_FOUND, msg),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_smart_memory(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match load_smart_memory(&state.store).await {
        Ok(mem) => api_ok(mem),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn update_smart_memory(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(raw): Json<Value>,
) -> Response {
    if let Ok(view) = serde_json::from_value::<SmartMemoryView>(raw.clone())
        && (raw.get("watchable_languages").is_some()
            || raw.get("defaults").is_some()
            || raw.get("habits").is_some())
    {
        return match save_smart_memory_optimistic(&state.store, &view).await {
            Ok(updated) => api_ok(updated),
            Err(e) if hexgate_db::is_smart_memory_conflict(&e) => {
                api_err(StatusCode::CONFLICT, "智能记忆已被其他会话更新，请刷新后重试")
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }

    let wl = raw
        .get("watchable_languages_json")
        .and_then(Value::as_str)
        .unwrap_or("[]");
    let def = raw
        .get("defaults_json")
        .and_then(Value::as_str)
        .unwrap_or("{}");
    let hab = raw
        .get("habits_json")
        .and_then(Value::as_str)
        .unwrap_or("{}");
    match state.store.update_smart_memory(wl, def, hab).await {
        Ok(mem) => api_ok(mem),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_subscription_claims(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_episode_claims(200).await {
        Ok(rows) => api_ok(json!({ "claims": rows, "total": rows.len() })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn release_subscription_claim(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.store.release_episode_claim_by_id(id).await {
        Ok(deleted) => api_ok(json!({ "ok": true, "released": deleted })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct EvaluateUpgradeReq {
    #[serde(default)]
    current_filename: String,
    #[serde(default)]
    candidate: Option<CandidateInput>,
    #[serde(default)]
    title: String,
    #[serde(default)]
    source_kind: String,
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
) -> Response {
    let cand = req.candidate.unwrap_or_else(|| CandidateInput {
        fingerprint: String::new(),
        source_kind: if req.source_kind.is_empty() {
            "cloud_share".into()
        } else {
            req.source_kind
        },
        title: req.title,
        download_url: String::new(),
        receive_code: String::new(),
        size_bytes: 0,
        seeders: None,
        hit_and_run: None,
        download_factor: None,
    });
    let decision = evaluate_upgrade(
        &req.current_filename,
        &cand,
        &req.pref,
        req.min_delta,
        req.cutoff_score,
    );
    api_ok(json!(decision))
}

async fn list_subscription_rules(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_subscription_rule_sets().await {
        Ok(rows) => api_ok(json!({ "rules": rows, "data": rows })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct SaveRuleSetReq {
    #[serde(default)]
    id: i64,
    name: String,
    #[serde(default)]
    is_default: bool,
    #[serde(default)]
    priority: i64,
    #[serde(default)]
    match_rules_json: Option<String>,
    #[serde(default)]
    match_rules: Option<Value>,
    #[serde(default)]
    spec_json: Option<String>,
    #[serde(default)]
    spec: Option<Value>,
    #[serde(default)]
    upgrade_enabled: bool,
    #[serde(default)]
    upgrade_ladder_json: Option<String>,
    #[serde(default)]
    upgrade_ladder: Option<Value>,
    #[serde(default)]
    cutoff_json: Option<String>,
    #[serde(default)]
    cutoff: Option<Value>,
}

impl SaveRuleSetReq {
    fn into_row(self, id_override: Option<i64>) -> SubscriptionRuleSetRow {
        let json_or = |s: Option<String>, v: Option<Value>, def: &str| {
            if let Some(val) = v {
                val.to_string()
            } else if let Some(raw) = s.filter(|r| !r.trim().is_empty()) {
                raw
            } else {
                def.to_owned()
            }
        };
        SubscriptionRuleSetRow {
            id: id_override.unwrap_or(self.id),
            name: self.name.trim().to_owned(),
            is_default: self.is_default,
            priority: self.priority,
            match_rules_json: json_or(self.match_rules_json, self.match_rules, "{}"),
            spec_json: json_or(self.spec_json, self.spec, "{}"),
            upgrade_enabled: self.upgrade_enabled,
            upgrade_ladder_json: json_or(self.upgrade_ladder_json, self.upgrade_ladder, "[]"),
            cutoff_json: json_or(self.cutoff_json, self.cutoff, "{}"),
            created_at: String::new(),
            updated_at: String::new(),
        }
    }
}

async fn save_subscription_rule(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SaveRuleSetReq>,
) -> Response {
    let row = req.into_row(None);
    match state.store.save_subscription_rule_set(&row).await {
        Ok(id) => {
            let saved = state.store.get_subscription_rule_set(id).await.ok().flatten();
            api_ok(json!({ "id": id, "rule": saved, "data": saved }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn update_subscription_rule(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<SaveRuleSetReq>,
) -> Response {
    let row = req.into_row(Some(id));
    match state.store.save_subscription_rule_set(&row).await {
        Ok(saved_id) => {
            let saved = state
                .store
                .get_subscription_rule_set(saved_id)
                .await
                .ok()
                .flatten();
            api_ok(json!({ "id": saved_id, "rule": saved, "data": saved }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_subscription_rule(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    match state.store.delete_subscription_rule_set(id).await {
        Ok(deleted) => api_ok(json!({ "ok": true, "deleted": deleted })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}
