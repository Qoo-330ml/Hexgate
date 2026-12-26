//! Emby/Lux monitor, 6-linkage Emby Webhook (`POST /api/emby/event`), risk events,
//! local-only user deletion (P0-01), password-enforced invites (P0-02), ops/media proxy,
//! shadow library sync, and Media Segments (intro/credits + backfill + circuit breaker).

use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::OnceLock;
use std::time::{Duration, Instant};

use axum::body::Bytes;
use axum::extract::{ConnectInfo, Path as AxumPath, Query, State};
use axum::http::header::{CACHE_CONTROL, CONTENT_TYPE};
use axum::http::{HeaderMap, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use chrono::{Duration as ChronoDuration, Utc};
use dashmap::DashMap;
use hexgate_core::config::EmbyConfig;
use hexgate_db::{
    EmbyPlaybackSessionQuery, EmbyRiskEventQuery, EmbyShadowEpisodeRow, MediaSegmentQuery,
    MediaSegmentRow, PendingDeletionRow, PlaybackStatEvent,
};
use hexgate_p115::PlaybackRouteContext;
use hexgate_services::{
    ActivePlaybackSession, EmbyHttpClient, MediaSegmentBackfillWorker, NotificationMessage,
    RichNotificationMessage, RiskAlert, SeasonIntroMarkRow, SegmentItemMeta, SegmentLookupQuery,
};
use parking_lot::Mutex;
use rand::rngs::OsRng;
use rand::RngCore;
use serde::Deserialize;
use serde_json::{json, Value};
use sha2::{Digest as _, Sha256};
use tracing::{info, warn};

use crate::auth::{extract_client_ip, AdminAuth};
use crate::routes::{api_err, verify_webhook_or_admin};
use crate::state::AppState;

static SHADOW_SYNC_RUNNING: AtomicBool = AtomicBool::new(false);
static NEXT_PREHEAT_DEDUPE: OnceLock<DashMap<String, Instant>> = OnceLock::new();
static SELF_HEAL_DEDUPE: OnceLock<DashMap<String, Instant>> = OnceLock::new();
static WEBHOOK_NOTIFY_DEDUPE: OnceLock<Mutex<HashMap<String, (String, Instant)>>> = OnceLock::new();

fn next_preheat_dedupe() -> &'static DashMap<String, Instant> {
    NEXT_PREHEAT_DEDUPE.get_or_init(DashMap::new)
}

fn self_heal_dedupe() -> &'static DashMap<String, Instant> {
    SELF_HEAL_DEDUPE.get_or_init(DashMap::new)
}

fn webhook_notify_dedupe() -> &'static Mutex<HashMap<String, (String, Instant)>> {
    WEBHOOK_NOTIFY_DEDUPE.get_or_init(|| Mutex::new(HashMap::new()))
}

pub fn routes() -> Router<AppState> {
    Router::new()
        // Public Emby webhook (P0-11) & invites (P0-02)
        .route("/api/emby/event", post(emby_webhook_event))
        .route("/api/public/emby-invites/{token}", get(inspect_public_invite))
        .route(
            "/api/public/emby-invites/{token}/register",
            post(register_public_invite),
        )
        // Emby Ops: Libraries, Fanart, Avatars, Posters & Shadow Library Sync
        .route("/api/emby/libraries", get(list_emby_libraries))
        .route("/api/emby/fanart", get(serve_emby_fanart))
        .route("/api/emby/user-avatar/{user_id}", get(proxy_emby_user_avatar))
        .route(
            "/api/emby/monitor/poster/{item_id}",
            get(proxy_emby_item_poster),
        )
        .route("/api/emby/shadow/sync", post(trigger_emby_shadow_sync))
        .route("/api/emby/shadow/status", get(emby_shadow_status))
        // Monitor, Risk, Playback Sessions & Client Candidates
        .route("/api/emby/monitor/status", get(emby_monitor_status))
        .route("/api/emby/risk-events", get(emby_risk_events))
        .route("/api/emby/playback-sessions", get(emby_playback_sessions))
        .route("/api/emby/client-candidates", get(emby_client_candidates))
        .route(
            "/api/emby/client-candidates/{id}/ignore",
            post(ignore_client_candidate),
        )
        .route("/api/emby/invites", get(list_invites).post(create_invite))
        .route("/api/emby/invites/{code}", delete(delete_invite))
        // Emby Users & Groups (P0-01 local-only delete!)
        .route("/api/users/emby", get(list_emby_users))
        .route("/api/users/emby/batch-expiry", post(batch_add_expiry))
        .route("/api/users/emby/batch-clear-expiry", post(batch_clear_expiry))
        .route(
            "/api/users/emby/batch-never-expire",
            post(batch_set_never_expire),
        )
        .route(
            "/api/users/emby/groups",
            get(list_user_groups).post(create_user_group),
        )
        .route(
            "/api/users/emby/groups/{group_id}",
            delete(delete_user_group),
        )
        .route(
            "/api/users/emby/groups/{group_id}/members",
            post(add_group_member),
        )
        .route(
            "/api/users/emby/groups/{group_id}/members/{user_id}",
            delete(remove_group_member),
        )
        .route(
            "/api/users/emby/groups/{group_id}/disabled",
            put(set_group_disabled),
        )
        .route("/api/users/emby/{user_id}", delete(delete_emby_user))
        .route(
            "/api/users/emby/{user_id}/disabled",
            put(set_emby_user_disabled),
        )
        .route(
            "/api/users/emby/{user_id}/expiry",
            put(set_emby_user_expiry),
        )
        .route(
            "/api/users/emby/{user_id}/ip-threshold",
            put(set_emby_user_ip_threshold),
        )
        // Media Segments, Config, Recheck, Circuit Breakers & Season Intro Marks
        .route(
            "/api/emby/segments",
            get(emby_segments_get).post(emby_segments_save),
        )
        .route("/api/emby/segments/status", get(emby_segments_status))
        .route("/api/emby/segments/config", put(emby_segments_config_put))
        .route("/api/emby/segments/items", get(emby_segments_items))
        .route("/api/emby/segments/recheck", post(emby_segments_recheck))
        .route("/api/emby/segments/circuits", get(emby_segments_circuits))
        .route(
            "/api/emby/segments/circuit/{source}/reset",
            post(emby_segments_circuit_reset),
        )
        .route(
            "/api/emby/segments/marks",
            get(list_season_marks).post(upsert_season_mark),
        )
        .route(
            "/api/emby/segments/marks/{id}",
            delete(delete_season_mark),
        )
}

// =============================================================================
// Shared Emby Helpers & Provisioning Rollback (NEVER used for admin delete!)
// =============================================================================

fn emby_http_client() -> reqwest::Client {
    reqwest::Client::builder()
        .timeout(Duration::from_secs(12))
        .build()
        .unwrap_or_default()
}

fn emby_endpoint(base_url: &str, path: &str) -> String {
    let base = base_url.trim().trim_end_matches('/');
    if base.ends_with("/emby") {
        format!("{base}{path}")
    } else {
        format!("{base}/emby{path}")
    }
}

/// ONLY used to roll back a half-provisioned remote Emby account when invite registration
/// fails immediately after `POST /Users/New` (e.g., library policy or DB transaction error).
/// **NEVER** called by `DELETE /api/users/emby/{user_id}` (P0-01 redline!).
async fn rollback_provisioned_emby_user(cfg: &EmbyConfig, user_id: &str) {
    let base = cfg.url.trim();
    let key = cfg.api_key.trim();
    let uid = user_id.trim();
    if base.is_empty() || key.is_empty() || uid.is_empty() {
        return;
    }
    let http = emby_http_client();
    let url = emby_endpoint(base, &format!("/Users/{}", urlencoding::encode(uid)));
    if let Err(e) = http.delete(&url).header("X-Emby-Token", key).send().await {
        warn!(user_id = %uid, error = %e, "invite provisioning rollback delete failed");
    }
}

/// Optional peer socket address extractor so routes work seamlessly under both live TCP
/// connections and `tower::ServiceExt::oneshot` in-memory tests.
struct OptionalPeerAddr(Option<std::net::SocketAddr>);

impl<S: Send + Sync> axum::extract::FromRequestParts<S> for OptionalPeerAddr {
    type Rejection = std::convert::Infallible;

    async fn from_request_parts(
        parts: &mut axum::http::request::Parts,
        _state: &S,
    ) -> Result<Self, Self::Rejection> {
        let addr = parts
            .extensions
            .get::<ConnectInfo<std::net::SocketAddr>>()
            .map(|c| c.0);
        Ok(Self(addr))
    }
}

fn base64url_encode(input: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
    let mut out = String::with_capacity((input.len() * 4).div_ceil(3));
    for chunk in input.chunks(3) {
        let b0 = chunk[0];
        let b1 = *chunk.get(1).unwrap_or(&0);
        let b2 = *chunk.get(2).unwrap_or(&0);
        out.push(TABLE[(b0 >> 2) as usize] as char);
        out.push(TABLE[(((b0 & 0x03) << 4) | (b1 >> 4)) as usize] as char);
        if chunk.len() > 1 {
            out.push(TABLE[(((b1 & 0x0f) << 2) | (b2 >> 6)) as usize] as char);
        }
        if chunk.len() > 2 {
            out.push(TABLE[(b2 & 0x3f) as usize] as char);
        }
    }
    out
}

fn generate_invite_token() -> String {
    let mut buf = [0u8; 24];
    OsRng.fill_bytes(&mut buf);
    base64url_encode(&buf)
}

fn generate_invite_code() -> String {
    let mut buf = [0u8; 6];
    OsRng.fill_bytes(&mut buf);
    format!("inv_{}", hex::encode(buf))
}

fn hash_invite_token(raw: &str) -> String {
    hex::encode(Sha256::digest(raw.trim().as_bytes()))
}

async fn effective_ip_threshold(state: &AppState, user_id: &str) -> usize {
    if let Ok(Some(acc)) = state.services.monitor.get_user_by_id(user_id).await
        && acc.ip_threshold > 0
    {
        return acc.ip_threshold as usize;
    }
    state
        .config
        .read()
        .emby_monitor
        .max_concurrent_ips
        .max(1)
}

/// Enforce configured Emby monitor risk action (`alert` | `kick` | `ban`) and send alert notifications.
async fn enforce_risk_action_and_notify(
    state: &AppState,
    session: &ActivePlaybackSession,
    alert: &RiskAlert,
) {
    let (emby_cfg, action) = {
        let cfg = state.config.read();
        (
            cfg.emby.clone(),
            cfg.emby_monitor.action.trim().to_ascii_lowercase(),
        )
    };
    if let Some(client) = EmbyHttpClient::from_config(&emby_cfg) {
        match action.as_str() {
            "kick" => {
                if let Err(e) = client.stop_session_verified(&session.session_id).await {
                    warn!(session_id = %session.session_id, error = %e, "failed to kick Emby session on risk alert");
                }
            }
            "ban" => {
                if let Err(e) = state
                    .services
                    .monitor
                    .set_user_disabled(&alert.user_id, true)
                    .await
                {
                    warn!(user_id = %alert.user_id, error = %e, "failed to ban Emby user on risk alert");
                }
            }
            _ => {}
        }
    }

    let msg = NotificationMessage {
        title: format!("Emby 风控告警：{} ({})", alert.user_name, alert.risk_type),
        body: format!("{}（策略：{}）", alert.detail, action),
        throttle_key: Some(format!("emby_risk:{}:{}", alert.user_id, alert.risk_type)),
        throttle_secs: 300,
    };
    let _ = state.notify_configured_channels(&msg).await;
}

/// Backward-compatible Emby `/Sessions` single-pass poller (delegates to Stage 2E `EmbyMonitorService`).
#[allow(dead_code)]
pub(crate) async fn poll_emby_sessions_once(state: &AppState) -> usize {
    if !state.config.read().emby_monitor.enabled {
        return 0;
    }
    match state.services.monitor.poll_sessions_once().await {
        Ok(summary) => summary.live_sessions,
        Err(e) => {
            warn!(error = %e, "Emby /Sessions poll failed");
            0
        }
    }
}

// =============================================================================
// P0-11: Complete 6-Linkage Emby Webhook (`POST /api/emby/event`)
// =============================================================================

#[derive(Deserialize, Default)]
struct WebhookKeyQuery {
    #[serde(default, alias = "key", alias = "token")]
    api_key: String,
    #[serde(default)]
    event: String,
    #[serde(default)]
    path: String,
}

fn verify_emby_webhook_auth(
    state: &AppState,
    headers: &HeaderMap,
    query_key: &str,
) -> Result<(), Response> {
    let effective_key = headers
        .get("x-hexgate-emby-key")
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .or_else(|| {
            let q = query_key.trim();
            (!q.is_empty()).then_some(q)
        });
    verify_webhook_or_admin(state, headers, effective_key)
}

fn first_nested_str(val: &Value, pointers: &[&str]) -> String {
    for ptr in pointers {
        if let Some(v) = val.pointer(ptr) {
            if let Some(s) = v.as_str() {
                let t = s.trim();
                if !t.is_empty() {
                    return t.to_owned();
                }
            } else if let Some(n) = v.as_i64() {
                return n.to_string();
            }
        }
    }
    String::new()
}

fn first_nested_i64(val: &Value, pointers: &[&str]) -> i64 {
    for ptr in pointers {
        if let Some(v) = val.pointer(ptr) {
            if let Some(n) = v.as_i64() {
                return n;
            }
            if let Some(f) = v.as_f64() {
                return f as i64;
            }
            if let Some(s) = v.as_str()
                && let Ok(n) = s.trim().parse::<i64>()
            {
                return n;
            }
        }
    }
    0
}

fn normalize_emby_event_name(raw: &str) -> String {
    let s = raw.trim().to_ascii_lowercase();
    match s.as_str() {
        "playbackstart" | "playback.start" | "playback_start" => "playback.start".into(),
        "playbackprogress" | "playback.progress" | "playback_progress" => {
            "playback.progress".into()
        }
        "playbackpause" | "playback.pause" | "playback_pause" => "playback.pause".into(),
        "playbackunpause" | "playback.unpause" | "playback_unpause" => "playback.unpause".into(),
        "playbackstop" | "playback.stop" | "playback_stop" | "playback.end" => {
            "playback.stop".into()
        }
        "library.new" | "item.added" | "itemadded" | "librarynew" => "library.new".into(),
        "library.scan" | "libraryscan" => "library.scan".into(),
        "library.deleted" | "item.deleted" | "item.removed" | "itemdeleted" | "librarydeleted" => {
            "library.deleted".into()
        }
        _ => s,
    }
}

fn is_delete_event(ev: &str) -> bool {
    matches!(ev, "library.deleted" | "item.deleted" | "item.removed")
        || ev.contains("delete")
        || ev.contains("remove")
}

fn is_library_new_event(ev: &str) -> bool {
    matches!(ev, "library.new" | "library.scan" | "item.added")
}

fn emby_event_allowed(configured: &[String], event_name: &str) -> bool {
    if event_name.is_empty() {
        return false;
    }
    if configured.is_empty() {
        return matches!(
            event_name,
            "playback.start" | "playback.stop" | "library.new" | "library.deleted"
        );
    }
    configured.iter().any(|allowed| {
        let a = normalize_emby_event_name(allowed);
        a == "*" || a == "all" || a == event_name
    })
}

fn emby_path_to_hexgate(cfg: &EmbyConfig, emby_path: &str) -> String {
    let raw = emby_path.trim();
    if raw.is_empty() {
        return String::new();
    }
    let from = cfg.emby_strm_path.trim().trim_end_matches('/');
    let to = cfg.hexgate_strm_path.trim().trim_end_matches('/');
    if from.is_empty() || to.is_empty() {
        return raw.to_owned();
    }
    if let Some(rest) = raw.strip_prefix(from)
        && (rest.is_empty() || rest.starts_with('/'))
    {
        return format!("{to}{rest}");
    }
    raw.to_owned()
}

fn is_path_within_strm_dirs(state: &AppState, candidate: &Path) -> bool {
    let dirs: Vec<PathBuf> = {
        let cfg = state.config.read();
        let mut out = Vec::new();
        if !cfg.strm.output_dir.trim().is_empty() {
            out.push(PathBuf::from(cfg.strm.output_dir.trim()));
        }
        if !cfg.emby.hexgate_strm_path.trim().is_empty() {
            out.push(PathBuf::from(cfg.emby.hexgate_strm_path.trim()));
        }
        for t in &cfg.strm.tasks {
            if !t.output_dir.trim().is_empty() {
                out.push(PathBuf::from(t.output_dir.trim()));
            }
        }
        out
    };
    let clean_cand = candidate
        .canonicalize()
        .unwrap_or_else(|_| candidate.to_path_buf());
    dirs.into_iter().any(|root| {
        let clean_root = root.canonicalize().unwrap_or(root);
        !clean_root.as_os_str().is_empty() && clean_cand.starts_with(&clean_root)
    })
}

fn extract_segment_meta_from_webhook(val: &Value) -> Option<SegmentItemMeta> {
    let item_id = first_nested_str(
        val,
        &[
            "/Item/Id",
            "/Item/ID",
            "/NowPlayingItem/Id",
            "/Session/NowPlayingItem/Id",
            "/item_id",
        ],
    );
    if item_id.is_empty() {
        return None;
    }
    let item_type = first_nested_str(
        val,
        &[
            "/Item/Type",
            "/NowPlayingItem/Type",
            "/Session/NowPlayingItem/Type",
        ],
    );
    let series_id = first_nested_str(
        val,
        &[
            "/Item/SeriesId",
            "/NowPlayingItem/SeriesId",
            "/Session/NowPlayingItem/SeriesId",
        ],
    );
    let season_number = first_nested_i64(
        val,
        &[
            "/Item/ParentIndexNumber",
            "/NowPlayingItem/ParentIndexNumber",
            "/Session/NowPlayingItem/ParentIndexNumber",
        ],
    );
    let episode_number = first_nested_i64(
        val,
        &[
            "/Item/IndexNumber",
            "/NowPlayingItem/IndexNumber",
            "/Session/NowPlayingItem/IndexNumber",
        ],
    );

    let is_episode = item_type.eq_ignore_ascii_case("episode")
        || (!series_id.is_empty() && season_number > 0 && episode_number > 0);
    if !is_episode {
        return None;
    }

    let series_name = first_nested_str(
        val,
        &[
            "/Item/SeriesName",
            "/NowPlayingItem/SeriesName",
            "/Session/NowPlayingItem/SeriesName",
        ],
    );
    let episode_name = first_nested_str(
        val,
        &[
            "/Item/Name",
            "/NowPlayingItem/Name",
            "/Session/NowPlayingItem/Name",
        ],
    );
    let imdb_id = first_nested_str(
        val,
        &[
            "/Item/ProviderIds/Imdb",
            "/Item/ProviderIds/IMDB",
            "/Item/ProviderIds/imdb",
            "/NowPlayingItem/ProviderIds/Imdb",
        ],
    );
    let tmdb_id = first_nested_i64(
        val,
        &[
            "/Item/ProviderIds/Tmdb",
            "/Item/ProviderIds/TMDB",
            "/Item/ProviderIds/tmdb",
            "/NowPlayingItem/ProviderIds/Tmdb",
        ],
    );
    let tvdb_id = first_nested_i64(
        val,
        &[
            "/Item/ProviderIds/Tvdb",
            "/Item/ProviderIds/TVDB",
            "/Item/ProviderIds/tvdb",
            "/NowPlayingItem/ProviderIds/Tvdb",
        ],
    );
    let run_time_ticks = first_nested_i64(
        val,
        &[
            "/Item/RunTimeTicks",
            "/NowPlayingItem/RunTimeTicks",
            "/Session/NowPlayingItem/RunTimeTicks",
        ],
    );

    let mut meta = SegmentItemMeta {
        item_id,
        item_type: "Episode".into(),
        series_id: series_id.clone(),
        series_key: String::new(),
        series_name,
        episode_name,
        imdb_id,
        tmdb_id,
        tvdb_id,
        season_number,
        episode_number,
        run_time_ms: if run_time_ticks > 0 {
            run_time_ticks / 10_000
        } else {
            0
        },
    };
    meta.series_key = meta.canonical_series_key();
    Some(meta)
}

fn should_send_webhook_notification(event_name: &str, dedupe_key: &str) -> bool {
    if !event_name.starts_with("playback.") || dedupe_key.is_empty() {
        return true;
    }
    let now = Instant::now();
    let mut guard = webhook_notify_dedupe().lock();
    guard.retain(|_, (_, exp)| *exp > now);
    if let Some((prev_ev, exp)) = guard.get_mut(dedupe_key)
        && prev_ev == event_name
    {
        *exp = now + Duration::from_secs(7200);
        return false;
    }
    guard.insert(
        dedupe_key.to_owned(),
        (event_name.to_owned(), now + Duration::from_secs(7200)),
    );
    true
}

fn parse_strm_source_target(strm_content: &str) -> Option<(Option<String>, Option<String>)> {
    let line = strm_content
        .lines()
        .map(str::trim)
        .find(|l| !l.is_empty() && !l.starts_with('#'))?;
    if let Some(pos) = line.find("/d/pickcode/") {
        let rest = &line[pos + "/d/pickcode/".len()..];
        let pc = rest
            .split(['/', '?', '#'])
            .next()
            .unwrap_or("")
            .trim()
            .to_owned();
        if !pc.is_empty() {
            return Some((Some(pc), None));
        }
    }
    if let Some(pos) = line.find("pickcode=") {
        let rest = &line[pos + "pickcode=".len()..];
        let pc = rest
            .split(['&', '#'])
            .next()
            .unwrap_or("")
            .trim()
            .to_owned();
        if !pc.is_empty() {
            return Some((Some(pc), None));
        }
    }
    if let Some(pos) = line.find("/d/115/") {
        let rest = &line[pos + "/d/115/".len()..];
        let raw_path = rest.split(['?', '#']).next().unwrap_or("");
        let decoded = urlencoding::decode(raw_path)
            .map(|s| s.into_owned())
            .unwrap_or_else(|_| raw_path.to_owned());
        if !decoded.trim().is_empty() {
            return Some((None, Some(format!("/{}", decoded.trim_start_matches('/')))));
        }
    }
    None
}

async fn prewarm_next_episode_task(
    state: AppState,
    emby_cfg: EmbyConfig,
    user_id: String,
    series_id: String,
    current_item_id: String,
    client_ip: String,
) {
    let base = emby_cfg.url.trim();
    let api_key = emby_cfg.api_key.trim();
    if base.is_empty() || api_key.is_empty() {
        return;
    }
    let http = emby_http_client();
    let url = if !series_id.is_empty() && !user_id.is_empty() {
        format!(
            "{}?SeriesId={}&UserId={}&Limit=2&Fields=Path",
            emby_endpoint(base, "/Shows/NextUp"),
            urlencoding::encode(&series_id),
            urlencoding::encode(&user_id)
        )
    } else if !series_id.is_empty() {
        format!(
            "{}?Fields=Path&Limit=20",
            emby_endpoint(base, &format!("/Shows/{}/Episodes", urlencoding::encode(&series_id)))
        )
    } else {
        return;
    };

    let Ok(resp) = http.get(&url).header("X-Emby-Token", api_key).send().await else {
        return;
    };
    if !resp.status().is_success() {
        return;
    }
    let body: Value = match resp.json().await {
        Ok(v) => v,
        Err(_) => return,
    };
    let Some(items) = body.get("Items").and_then(Value::as_array) else {
        return;
    };

    let next_item = items.iter().find(|it| {
        it.get("Id")
            .and_then(Value::as_str)
            .is_some_and(|id| !id.is_empty() && id != current_item_id)
    });
    let Some(next) = next_item else {
        return;
    };
    let next_id = next.get("Id").and_then(Value::as_str).unwrap_or("").trim();
    let next_path = next.get("Path").and_then(Value::as_str).unwrap_or("").trim();
    if next_id.is_empty() || next_path.is_empty() {
        return;
    }

    let Some(sf_key) = state
        .services
        .playbackstate
        .try_begin_detail_preheat(next_id, "Mozilla/5.0", &user_id)
    else {
        return;
    };

    let local_strm = emby_path_to_hexgate(&emby_cfg, next_path);
    let content = tokio::fs::read_to_string(&local_strm).await.ok();
    if let Some(txt) = content
        && let Some((pick_code, cloud_path)) = parse_strm_source_target(&txt)
    {
        let resolved_pc = if let Some(pc) = pick_code {
            Some(pc)
        } else if let Some(ref p) = cloud_path {
            let binding_gen = state
                .store
                .get_binding_generation_high_water()
                .await
                .unwrap_or(1);
            state
                .store
                .get_pickcode_by_path(p, binding_gen)
                .await
                .ok()
                .flatten()
        } else {
            None
        };

        if let Some(pc) = resolved_pc {
            let route_ctx = PlaybackRouteContext {
                emby_user_id: user_id.clone(),
                client_ip: client_ip.clone(),
                user_agent: "Mozilla/5.0".into(),
                ..Default::default()
            };
            let req = hexgate_core::StreamRequest {
                path: cloud_path.unwrap_or_default(),
                pick_code: Some(pc.clone()),
                user_agent: "Mozilla/5.0".into(),
                client_ip,
                force_refresh: false,
            };
            match state
                .pool115
                .resolve_download_with_context(&req, &route_ctx)
                .await
            {
                Ok(_) => {
                    info!(next_item_id = %next_id, pick_code = %pc, "next episode direct link preheated");
                    state.emit_system_log(
                        "info",
                        "playback",
                        format!("已预热下一集直链缓存 (item={next_id})"),
                        Some(json!({ "action": "emby.next_preheat", "next_item_id": next_id })),
                    );
                }
                Err(e) => {
                    warn!(next_item_id = %next_id, error = %e, "next episode preheat resolve failed");
                }
            }
        }
    }
    state
        .services
        .playbackstate
        .finish_detail_preheat(&sf_key);
}

async fn emby_webhook_event(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(q): Query<WebhookKeyQuery>,
    body: Bytes,
) -> Response {
    if let Err(resp) = verify_emby_webhook_auth(&state, &headers, &q.api_key) {
        return resp;
    }
    let val: Value = match serde_json::from_slice(&body) {
        Ok(v) => v,
        Err(e) => {
            return api_err(
                StatusCode::UNPROCESSABLE_ENTITY,
                format!("invalid JSON body: {e}"),
            );
        }
    };

    let raw_event = {
        let from_body = first_nested_str(
            &val,
            &[
                "/Event",
                "/EventName",
                "/event",
                "/eventName",
                "/NotificationType",
                "/Type",
            ],
        );
        if from_body.is_empty() {
            q.event.clone()
        } else {
            from_body
        }
    };
    let event_name = normalize_emby_event_name(&raw_event);

    let has_native_shape = !event_name.is_empty()
        || val.get("User").is_some()
        || val.get("Session").is_some()
        || val.get("Item").is_some()
        || val.get("NowPlayingItem").is_some();

    let cfg_snapshot = state.config.read().clone();
    let emby_cfg = cfg_snapshot.emby.clone();

    let user_id = first_nested_str(
        &val,
        &["/User/Id", "/User/ID", "/Session/UserId", "/user_id"],
    );
    let user_name = first_nested_str(
        &val,
        &["/User/Name", "/Session/UserName", "/user_name"],
    );
    let item_id = first_nested_str(
        &val,
        &[
            "/Item/Id",
            "/Item/ID",
            "/NowPlayingItem/Id",
            "/Session/NowPlayingItem/Id",
            "/item_id",
        ],
    );
    let item_name = first_nested_str(
        &val,
        &[
            "/Item/Name",
            "/NowPlayingItem/Name",
            "/Session/NowPlayingItem/Name",
            "/item_name",
        ],
    );
    let series_id = first_nested_str(
        &val,
        &[
            "/Item/SeriesId",
            "/NowPlayingItem/SeriesId",
            "/Session/NowPlayingItem/SeriesId",
        ],
    );
    let series_name = first_nested_str(
        &val,
        &[
            "/Item/SeriesName",
            "/NowPlayingItem/SeriesName",
            "/Session/NowPlayingItem/SeriesName",
        ],
    );
    let client_ip = first_nested_str(&val, &["/Session/RemoteEndPoint", "/client_ip"]);
    let client_name = first_nested_str(&val, &["/Session/Client", "/client_name"]);
    let device_name = first_nested_str(&val, &["/Session/DeviceName", "/device_name"]);
    let emby_path = {
        let p = first_nested_str(
            &val,
            &[
                "/Item/Path",
                "/NowPlayingItem/Path",
                "/Session/NowPlayingItem/Path",
                "/path",
            ],
        );
        if p.is_empty() { q.path.clone() } else { p }
    };
    let position_ticks = first_nested_i64(
        &val,
        &[
            "/PlaybackInfo/PositionTicks",
            "/Session/PlayState/PositionTicks",
            "/PositionTicks",
        ],
    );
    let runtime_ticks = first_nested_i64(
        &val,
        &[
            "/Item/RunTimeTicks",
            "/NowPlayingItem/RunTimeTicks",
            "/Session/NowPlayingItem/RunTimeTicks",
            "/RunTimeTicks",
        ],
    );
    let played_to_completion = val
        .pointer("/PlaybackInfo/PlayedToCompletion")
        .and_then(Value::as_bool)
        .unwrap_or(false);
    let progress_pct = if runtime_ticks > 0 && position_ticks > 0 {
        ((position_ticks as f64 / runtime_ticks as f64) * 100.0).clamp(0.0, 100.0)
    } else {
        0.0
    };

    let session_id = {
        let sid = first_nested_str(
            &val,
            &[
                "/Session/Id",
                "/PlaybackInfo/PlaySessionId",
                "/PlaySessionId",
                "/session_id",
            ],
        );
        if sid.is_empty() {
            format!("{user_id}:{device_name}:{client_ip}")
        } else {
            sid
        }
    };

    // Track linkage outcomes for response telemetry
    let mut self_healed = false;
    let mut next_preheated = false;
    let mut segment_enqueued = false;
    let mut shadow_synced = false;
    let mut delete_action: Option<Value> = None;
    let mut notified = false;

    // -------------------------------------------------------------------------
    // Linkage 2: Progress >= 90% -> Next Episode Direct-Link Preheat
    // -------------------------------------------------------------------------
    if emby_cfg.playback_preheat_enabled
        && !item_id.is_empty()
        && progress_pct >= 90.0
        && !emby_cfg.url.trim().is_empty()
        && !emby_cfg.api_key.trim().is_empty()
    {
        let dedupe_key = format!("next|{user_id}|{item_id}");
        let now = Instant::now();
        let should_preheat = match next_preheat_dedupe().get(&dedupe_key) {
            Some(entry) if *entry.value() > now => false,
            _ => {
                next_preheat_dedupe().insert(dedupe_key, now + Duration::from_secs(600));
                true
            }
        };
        if should_preheat {
            next_preheated = true;
            tokio::spawn(prewarm_next_episode_task(
                state.clone(),
                emby_cfg.clone(),
                user_id.clone(),
                series_id.clone(),
                item_id.clone(),
                client_ip.clone(),
            ));
        }
    }

    // -------------------------------------------------------------------------
    // Linkage 4: New Episode / Playback Start -> Enqueue Media Segment Backfill
    // -------------------------------------------------------------------------
    if emby_cfg.media_segments.enabled
        && (is_library_new_event(&event_name)
            || event_name == "playback.start"
            || event_name == "playback.progress")
        && let Some(meta) = extract_segment_meta_from_webhook(&val)
    {
        let worker = MediaSegmentBackfillWorker::new(state.services.segments.clone());
        let priority = if event_name == "playback.start" { 10 } else { 5 };
        let reason = if is_library_new_event(&event_name) {
            "webhook_library_new"
        } else {
            "webhook_playback"
        };
        if worker.enqueue(&meta, reason, priority, false).await.is_ok() {
            segment_enqueued = true;
            tokio::spawn(async move {
                let _ = worker.drain_once(2).await;
            });
        }
    }

    // -------------------------------------------------------------------------
    // Linkage 5: Shadow Library Incremental Sync on Library New / Scan
    // -------------------------------------------------------------------------
    if is_library_new_event(&event_name) {
        if let Some(meta) = extract_segment_meta_from_webhook(&val)
            && meta.tmdb_id > 0
            && meta.season_number > 0
            && meta.episode_number > 0
        {
            let now_iso = Utc::now().to_rfc3339();
            let row = EmbyShadowEpisodeRow {
                id: 0,
                item_id: meta.item_id,
                series_id: meta.series_id,
                series_name: meta.series_name,
                tmdb_id: meta.tmdb_id,
                season_number: meta.season_number,
                episode_number: meta.episode_number,
                path: emby_path.clone(),
                emby_date_created: Some(now_iso.clone()),
                emby_date_last_saved: Some(now_iso.clone()),
                seen_at: now_iso.clone(),
                created_at: now_iso.clone(),
                updated_at: now_iso,
            };
            let _ = state.store.upsert_emby_shadow_episodes_batch(&[row]).await;
        }
        if !emby_cfg.url.trim().is_empty()
            && !emby_cfg.api_key.trim().is_empty()
            && SHADOW_SYNC_RUNNING
                .compare_exchange(false, true, Ordering::SeqCst, Ordering::SeqCst)
                .is_ok()
        {
            shadow_synced = true;
            let bg_state = state.clone();
            tokio::spawn(async move {
                let res = bg_state
                    .services
                    .monitor
                    .sync_emby_shadow_episodes(false)
                    .await;
                SHADOW_SYNC_RUNNING.store(false, Ordering::SeqCst);
                if let Err(e) = res {
                    warn!(error = %e, "webhook incremental shadow sync failed");
                } else {
                    bg_state.emit_topic_event("emby", json!({ "shadow_synced": true }));
                }
            });
        }
    }

    // -------------------------------------------------------------------------
    // Linkage 6: Rich Notification Push (Sanitized)
    // -------------------------------------------------------------------------
    if emby_cfg.event_notify_enabled && emby_event_allowed(&emby_cfg.event_notify_events, &event_name)
    {
        let dedupe_key = format!("{user_id}|{item_id}|{session_id}");
        if should_send_webhook_notification(&event_name, &dedupe_key) {
            let media_title = if !series_name.is_empty() && !item_name.is_empty() {
                format!("{series_name} - {item_name}")
            } else if !item_name.is_empty() {
                item_name.clone()
            } else {
                "未知媒体".into()
            };
            let who = if !user_name.is_empty() {
                user_name.clone()
            } else {
                user_id.clone()
            };
            let (title, content) = match event_name.as_str() {
                "playback.start" => (
                    format!("Emby 开始播放：{media_title}"),
                    format!(
                        "用户：{who}\n客户端：{client_name} / {device_name}\nIP：{client_ip}"
                    ),
                ),
                "playback.stop" => (
                    format!("Emby 停止播放：{media_title}"),
                    format!(
                        "用户：{who}\n进度：{progress_pct:.1}%\n客户端：{client_name} / {device_name}"
                    ),
                ),
                "library.new" => (
                    format!("Emby 新媒体入库：{media_title}"),
                    format!("已触发影子库同步与片头片尾补全：{media_title}"),
                ),
                ev if is_delete_event(ev) => (
                    format!("Emby 媒体删除：{media_title}"),
                    format!("事件：{ev}\n媒体：{media_title}"),
                ),
                other => (
                    format!("Emby 事件 ({other})：{media_title}"),
                    format!("用户：{who}\n媒体：{media_title}"),
                ),
            };
            let bg_state = state.clone();
            let ev_cat = event_name.clone();
            tokio::spawn(async move {
                let go_cfg = bg_state.config.read().notification.clone();
                if go_cfg.enabled {
                    let rich = RichNotificationMessage {
                        title: title.clone(),
                        content: content.clone(),
                        ..Default::default()
                    };
                    let _ = bg_state
                        .services
                        .notifications
                        .send_go_config(&go_cfg, Some(&ev_cat), &rich)
                        .await;
                }
                let legacy = NotificationMessage {
                    title,
                    body: content,
                    throttle_key: Some(format!("emby_webhook:{ev_cat}:{dedupe_key}")),
                    throttle_secs: 60,
                };
                let _ = bg_state.notify_configured_channels(&legacy).await;
            });
            notified = true;
        }
    }

    // -------------------------------------------------------------------------
    // Linkage 3: Media Delete Event -> Delayed Deletion Queue or Safe STRM Cleanup
    // -------------------------------------------------------------------------
    if is_delete_event(&event_name) {
        if !item_id.is_empty() {
            let _ = state
                .store
                .delete_emby_shadow_episodes_by_item_id(&item_id)
                .await;
        }
        let hexgate_path = emby_path_to_hexgate(&emby_cfg, &emby_path);
        if !emby_path.is_empty() || !hexgate_path.is_empty() {
            let _ = sqlx::query("DELETE FROM emby_shadow_episodes WHERE path = ? OR path = ?")
                .bind(&emby_path)
                .bind(&hexgate_path)
                .execute(state.store.pool())
                .await;
        }

        if emby_cfg.delete_sync_enabled && !hexgate_path.is_empty() {
            let local_path = PathBuf::from(&hexgate_path);
            let within_strm = is_path_within_strm_dirs(&state, &local_path);
            if emby_cfg.delayed_delete_enabled {
                let purge_after = (Utc::now()
                    + ChronoDuration::hours(emby_cfg.effective_delayed_delete_hours() as i64))
                .to_rfc3339();
                let row = PendingDeletionRow {
                    id: 0,
                    source: "emby_webhook".into(),
                    driver_name: "115".into(),
                    remote_file_id: item_id.clone(),
                    remote_path: emby_path.clone(),
                    local_path: if within_strm {
                        hexgate_path.clone()
                    } else {
                        String::new()
                    },
                    size_bytes: 0,
                    reason: format!("emby:{event_name}"),
                    status: "pending".into(),
                    purge_after: purge_after.clone(),
                    error_message: String::new(),
                    created_at: String::new(),
                    updated_at: String::new(),
                };
                if let Ok(id) = state.store.enqueue_pending_deletion(&row).await {
                    delete_action = Some(json!({
                        "mode": "delayed",
                        "pending_deletion_id": id,
                        "purge_after": purge_after,
                        "local_path": hexgate_path,
                    }));
                    state.emit_system_log(
                        "info",
                        "emby",
                        format!("Emby 删片已加入延迟清理队列 #{id}（到期 {purge_after}）"),
                        Some(json!({ "pending_deletion_id": id, "item_id": item_id })),
                    );
                }
            } else if within_strm
                && local_path
                    .extension()
                    .and_then(|e| e.to_str())
                    .is_some_and(|ext| ext.eq_ignore_ascii_case("strm"))
                && local_path.is_file()
            {
                let removed = tokio::fs::remove_file(&local_path).await.is_ok();
                delete_action = Some(json!({
                    "mode": "immediate_strm",
                    "local_path": hexgate_path,
                    "removed": removed,
                }));
                state.emit_system_log(
                    "info",
                    "emby",
                    format!("Emby 删片已同步清理本地 STRM: {hexgate_path}"),
                    Some(json!({ "item_id": item_id, "removed": removed })),
                );
            }
        }
        state.emit_topic_event("emby", json!({ "event": event_name, "item_id": item_id }));
        return Json(json!({
            "ok": true,
            "event": event_name,
            "notified": notified,
            "delete_action": delete_action,
            "shadow_synced": shadow_synced,
        }))
        .into_response();
    }

    if is_library_new_event(&event_name) {
        state.emit_topic_event("emby", json!({ "event": event_name, "item_id": item_id }));
        return Json(json!({
            "ok": true,
            "event": event_name,
            "notified": notified,
            "segment_enqueued": segment_enqueued,
            "shadow_synced": shadow_synced,
        }))
        .into_response();
    }

    // -------------------------------------------------------------------------
    // Linkage 1: Playback Start / Progress / Stop + <5s Early-Stop Cache Self-Heal
    // -------------------------------------------------------------------------
    if event_name.contains("stop") || event_name.contains("end") {
        // Compute elapsed session duration before removing active session
        let prev_started_at = state
            .store
            .get_active_playback_session(&session_id)
            .await
            .ok()
            .flatten()
            .map(|r| r.started_at);
        let elapsed_secs = prev_started_at
            .as_deref()
            .and_then(hexgate_db::parse_compat_timestamp)
            .map(|st| (Utc::now() - st).num_seconds().max(0))
            .unwrap_or(0);

        let stopped = state
            .services
            .monitor
            .stop_session_and_persist(&session_id)
            .await
            .unwrap_or_else(|_| state.services.monitor.stop_session(&session_id));

        if progress_pct > 0.0 {
            let _ = sqlx::query(
                "UPDATE emby_playback_sessions SET last_progress_percent = ? WHERE session_id = ?",
            )
            .bind(progress_pct)
            .bind(&session_id)
            .execute(state.store.pool())
            .await;
        }

        // <5s early-stop self-heal: evict direct-link cache for this item so retry fetches a fresh URL
        let early_stop_by_ticks = position_ticks > 0 && position_ticks < 50_000_000;
        let early_stop_by_elapsed = position_ticks == 0 && elapsed_secs < 5;
        if !played_to_completion
            && !item_id.is_empty()
            && (early_stop_by_ticks || early_stop_by_elapsed)
        {
            let now = Instant::now();
            let allow_heal = match self_heal_dedupe().get(&item_id) {
                Some(ts) if *ts.value() > now => false,
                _ => {
                    self_heal_dedupe().insert(item_id.clone(), now + Duration::from_secs(30));
                    true
                }
            };
            if allow_heal {
                let evicted_src = state.emby_source_cache.remove(&item_id);
                let _ = state.store.delete_emby_path_cache(&item_id).await;
                if let Some((_, (src, _))) = evicted_src
                    && let Some(pc) = src.strip_prefix("pickcode:")
                {
                    let _ = sqlx::query("DELETE FROM path_pickcode WHERE pick_code = ?")
                        .bind(pc.trim())
                        .execute(state.store.pool())
                        .await;
                }
                self_healed = true;
                state.emit_system_log(
                    "warn",
                    "playback",
                    format!("检测到播放 <5s 早退，已自愈驱逐条目 {item_id} 的直链缓存"),
                    Some(json!({
                        "action": "playback.early_stop_self_heal",
                        "item_id": item_id,
                        "session_id": session_id,
                        "elapsed_secs": elapsed_secs,
                    })),
                );
            }
        }

        state.emit_topic_event(
            "playback",
            json!({ "event": "playback.stop", "session_id": session_id, "self_healed": self_healed }),
        );
        return Json(json!({
            "stopped": stopped,
            "session_id": session_id,
            "event": event_name,
            "self_healed": self_healed,
            "next_preheated": next_preheated,
            "notified": notified,
        }))
        .into_response();
    }

    // Play / Progress / Flat ActivePlaybackSession payload
    let session = if has_native_shape {
        if user_id.is_empty() && session_id.trim_matches(':').is_empty() {
            return api_err(
                StatusCode::UNPROCESSABLE_ENTITY,
                "native Emby webhook missing User.Id and Session.Id",
            );
        }
        ActivePlaybackSession {
            session_id: session_id.clone(),
            user_id: user_id.clone(),
            user_name: user_name.clone(),
            item_id: item_id.clone(),
            item_name: item_name.clone(),
            client_ip: client_ip.clone(),
            device_name: device_name.clone(),
            client_name: client_name.clone(),
            started_at: String::new(),
            last_seen_at: String::new(),
            last_seen_instant: None,
        }
    } else {
        match serde_json::from_value::<ActivePlaybackSession>(val.clone()) {
            Ok(s) => s,
            Err(e) => {
                return api_err(
                    StatusCode::UNPROCESSABLE_ENTITY,
                    format!("invalid session payload: {e}"),
                );
            }
        }
    };

    if event_name == "playback.start" || !has_native_shape {
        let _ = state
            .store
            .record_playback_stat(&PlaybackStatEvent {
                at: None,
                source: "emby_webhook".into(),
                session_id: session.session_id.clone(),
                user_id: session.user_id.clone(),
                item_id: session.item_id.clone(),
                media_key: if !emby_path.is_empty() {
                    emby_path_to_hexgate(&emby_cfg, &emby_path)
                } else {
                    session.item_name.clone()
                },
                client_ip: session.client_ip.clone(),
                ttl_seconds: None,
            })
            .await;
    }

    let threshold = effective_ip_threshold(&state, &session.user_id).await;
    match state
        .services
        .monitor
        .record_playback(session.clone(), threshold)
        .await
    {
        Ok(alert) => {
            if progress_pct > 0.0 {
                let _ = sqlx::query(
                    "UPDATE emby_playback_sessions SET last_progress_percent = ? WHERE session_id = ? AND ended_at IS NULL",
                )
                .bind(progress_pct)
                .bind(&session.session_id)
                .execute(state.store.pool())
                .await;
            }
            if let Some(ref a) = alert {
                enforce_risk_action_and_notify(&state, &session, a).await;
            }
            state.emit_topic_event(
                "playback",
                json!({
                    "event": if event_name.is_empty() { "playback.start" } else { &event_name },
                    "session_id": session.session_id,
                    "user_id": session.user_id,
                }),
            );
            Json(json!({
                "recorded": true,
                "risk_alert": alert,
                "event": event_name,
                "next_preheated": next_preheated,
                "segment_enqueued": segment_enqueued,
                "notified": notified,
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Emby Ops: Libraries, Fanart, Avatars, Posters & Shadow Library Sync
// =============================================================================

async fn list_emby_libraries(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let (base, api_key) = {
        let cfg = state.config.read();
        (cfg.emby.url.clone(), cfg.emby.api_key.clone())
    };
    if base.trim().is_empty() || api_key.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "Emby 未配置");
    }
    let http = emby_http_client();
    let resp = match http
        .get(emby_endpoint(&base, "/Library/MediaFolders"))
        .header("X-Emby-Token", api_key.trim())
        .send()
        .await
    {
        Ok(r) if r.status().is_success() => r,
        Ok(r) => {
            return api_err(
                StatusCode::BAD_GATEWAY,
                format!("获取 Emby 媒体库失败: HTTP {}", r.status()),
            );
        }
        Err(e) => {
            return api_err(
                StatusCode::BAD_GATEWAY,
                format!("获取 Emby 媒体库失败: {e}"),
            );
        }
    };
    let val: Value = match resp.json().await {
        Ok(v) => v,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, format!("Emby 媒体库响应解析失败: {e}")),
    };
    let items: Vec<Value> = val
        .get("Items")
        .and_then(Value::as_array)
        .map(|arr| {
            arr.iter()
                .filter_map(|it| {
                    let id = it.get("Id").and_then(Value::as_str)?.trim();
                    if id.is_empty() {
                        return None;
                    }
                    let name = it.get("Name").and_then(Value::as_str).unwrap_or("").trim();
                    let path = it
                        .get("Path")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .trim();
                    let collection_type = it
                        .get("CollectionType")
                        .and_then(Value::as_str)
                        .unwrap_or("");
                    Some(json!({
                        "id": id,
                        "name": name,
                        "path": path,
                        "collection_type": collection_type,
                    }))
                })
                .collect()
        })
        .unwrap_or_default();
    Json(json!({ "items": items })).into_response()
}

#[derive(Deserialize, Default)]
struct FanartQuery {
    #[serde(default)]
    path: String,
}

async fn serve_emby_fanart(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<FanartQuery>,
) -> Response {
    let raw = q.path.trim();
    if raw.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "path is required");
    }
    let path = PathBuf::from(raw);
    let file_name = path
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or("")
        .to_ascii_lowercase();
    if !matches!(
        file_name.as_str(),
        "fanart.jpg" | "fanart.png" | "poster.jpg" | "poster.png" | "backdrop.jpg"
    ) {
        return api_err(StatusCode::FORBIDDEN, "only fanart/poster image files are allowed");
    }
    let canonical = match path.canonicalize() {
        Ok(p) => p,
        Err(_) => return api_err(StatusCode::NOT_FOUND, "fanart not found"),
    };
    if !is_path_within_strm_dirs(&state, &canonical) {
        return api_err(StatusCode::FORBIDDEN, "path outside STRM output directories");
    }
    match tokio::fs::read(&canonical).await {
        Ok(bytes) => {
            let ct = if file_name.ends_with(".png") {
                "image/png"
            } else {
                "image/jpeg"
            };
            (
                StatusCode::OK,
                [
                    (CONTENT_TYPE, HeaderValue::from_static(ct)),
                    (
                        CACHE_CONTROL,
                        HeaderValue::from_static("public, max-age=3600"),
                    ),
                ],
                bytes,
            )
                .into_response()
        }
        Err(_) => api_err(StatusCode::NOT_FOUND, "fanart not found"),
    }
}

async fn proxy_emby_image(
    state: &AppState,
    rel_path: &str,
    cache_control: &'static str,
) -> Response {
    let (base, api_key) = {
        let cfg = state.config.read();
        (cfg.emby.url.clone(), cfg.emby.api_key.clone())
    };
    if base.trim().is_empty() || api_key.trim().is_empty() {
        return api_err(StatusCode::NOT_FOUND, "Emby not configured");
    }
    let http = emby_http_client();
    let resp = match http
        .get(emby_endpoint(&base, rel_path))
        .header("X-Emby-Token", api_key.trim())
        .send()
        .await
    {
        Ok(r) => r,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    };
    if !resp.status().is_success() {
        return api_err(
            StatusCode::from_u16(resp.status().as_u16()).unwrap_or(StatusCode::NOT_FOUND),
            "emby image not found",
        );
    }
    let ct = resp
        .headers()
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("image/jpeg")
        .to_owned();
    let bytes = match resp.bytes().await {
        Ok(b) => b,
        Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    };
    let ct_val = HeaderValue::from_str(&ct).unwrap_or_else(|_| HeaderValue::from_static("image/jpeg"));
    (
        StatusCode::OK,
        [
            (CONTENT_TYPE, ct_val),
            (CACHE_CONTROL, HeaderValue::from_static(cache_control)),
        ],
        bytes,
    )
        .into_response()
}

async fn proxy_emby_user_avatar(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(user_id): AxumPath<String>,
) -> Response {
    let rel = format!(
        "/Users/{}/Images/Primary?maxWidth=160&quality=90",
        urlencoding::encode(user_id.trim())
    );
    proxy_emby_image(&state, &rel, "public, max-age=300").await
}

async fn proxy_emby_item_poster(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(item_id): AxumPath<String>,
) -> Response {
    let rel = format!(
        "/Items/{}/Images/Primary?maxWidth=400&quality=90",
        urlencoding::encode(item_id.trim())
    );
    proxy_emby_image(&state, &rel, "public, max-age=600").await
}

#[derive(Deserialize, Default)]
struct ShadowSyncReq {
    #[serde(default)]
    full: bool,
}

async fn trigger_emby_shadow_sync(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<ShadowSyncReq>,
    body: Bytes,
) -> Response {
    let body_req: ShadowSyncReq = if body.is_empty() {
        ShadowSyncReq::default()
    } else {
        serde_json::from_slice(&body).unwrap_or_default()
    };
    let full = q.full || body_req.full;

    if SHADOW_SYNC_RUNNING
        .compare_exchange(false, true, Ordering::SeqCst, Ordering::SeqCst)
        .is_err()
    {
        return api_err(StatusCode::CONFLICT, "Emby 影子库正在同步中，请稍后再试");
    }

    let result = state.services.monitor.sync_emby_shadow_episodes(full).await;
    SHADOW_SYNC_RUNNING.store(false, Ordering::SeqCst);

    match result {
        Ok(summary) => {
            let total_episodes = state
                .store
                .count_emby_shadow_episodes()
                .await
                .unwrap_or(0);
            state.emit_system_log(
                "info",
                "emby",
                format!(
                    "Emby 影子库{}同步完成：剧集 {} 部，更新 {} 集，清理过期 {} 集",
                    if full { "全量" } else { "增量" },
                    summary.series_count,
                    summary.episodes_upserted,
                    summary.stale_deleted
                ),
                Some(json!({ "action": "emby.shadow.sync", "full": full })),
            );
            state.emit_topic_event("emby", json!({ "shadow_synced": true }));
            Json(json!({
                "ok": true,
                "full": summary.full,
                "series_count": summary.series_count,
                "episodes_upserted": summary.episodes_upserted,
                "stale_deleted": summary.stale_deleted,
                "synced_at": summary.synced_at,
                "total_episodes": total_episodes,
                "summary": summary,
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn emby_shadow_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let total_episodes = state
        .store
        .count_emby_shadow_episodes()
        .await
        .unwrap_or(0);
    let sync_state = state
        .store
        .get_emby_shadow_sync_state("emby_shadow_episodes")
        .await
        .ok()
        .flatten();
    let last_synced = sync_state.as_ref().and_then(|s| s.last_synced.clone());
    Json(json!({
        "syncing": SHADOW_SYNC_RUNNING.load(Ordering::SeqCst),
        "total_episodes": total_episodes,
        "last_synced": last_synced,
        "state": sync_state,
    }))
    .into_response()
}

// =============================================================================
// Monitor Status, Paginated Risk Events & Playback Sessions
// =============================================================================

async fn emby_monitor_status(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let st = state.services.monitor.status();
    let mon_cfg = state.config.read().emby_monitor.clone();
    Json(json!({
        "enabled": mon_cfg.enabled,
        "action": mon_cfg.action,
        "max_concurrent_ips": mon_cfg.max_concurrent_ips,
        "active_sessions": st.active_sessions,
        "active_users": st.active_users,
        "sessions": st.sessions,
    }))
}

#[derive(Deserialize, Default)]
struct RiskEventsParams {
    #[serde(default)]
    user: Option<String>,
    #[serde(default)]
    rule_type: Option<String>,
    #[serde(default)]
    result: Option<String>,
    #[serde(default)]
    action: Option<String>,
    #[serde(default)]
    from: Option<String>,
    #[serde(default)]
    to: Option<String>,
    #[serde(default)]
    page: Option<i64>,
    #[serde(default, alias = "limit")]
    page_size: Option<i64>,
}

async fn emby_risk_events(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(p): Query<RiskEventsParams>,
) -> Response {
    let page = p.page.unwrap_or(1).max(1);
    let page_size = p.page_size.unwrap_or(50).clamp(1, 200);
    let q = EmbyRiskEventQuery {
        user: p.user,
        rule_type: p.rule_type,
        result: p.result,
        action: p.action,
        from: p.from,
        to: p.to,
        page: Some(page),
        page_size: Some(page_size),
    };
    match state.store.query_risk_events(&q).await {
        Ok((rows, total)) => Json(json!({
            "data": rows,
            "items": rows,
            "total": total,
            "page": page,
            "page_size": page_size,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct PlaybackSessionsParams {
    #[serde(default)]
    user: Option<String>,
    #[serde(default)]
    media: Option<String>,
    #[serde(default)]
    client: Option<String>,
    #[serde(default)]
    ip: Option<String>,
    #[serde(default)]
    from: Option<String>,
    #[serde(default)]
    to: Option<String>,
    #[serde(default)]
    active_only: bool,
    #[serde(default)]
    page: Option<i64>,
    #[serde(default, alias = "limit")]
    page_size: Option<i64>,
}

async fn emby_playback_sessions(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(p): Query<PlaybackSessionsParams>,
) -> Response {
    let page = p.page.unwrap_or(1).max(1);
    let page_size = p.page_size.unwrap_or(50).clamp(1, 200);
    let q = EmbyPlaybackSessionQuery {
        user: p.user,
        media: p.media,
        client: p.client,
        ip: p.ip,
        from: p.from,
        to: p.to,
        active_only: p.active_only,
        page: Some(page),
        page_size: Some(page_size),
    };
    match state.store.query_playback_sessions(&q).await {
        Ok((rows, total)) => Json(json!({
            "data": rows,
            "items": rows,
            "total": total,
            "page": page,
            "page_size": page_size,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn emby_client_candidates(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.monitor.list_client_candidates().await {
        Ok(rows) => {
            let candidates: Vec<Value> = rows
                .into_iter()
                .map(|(client, device, count)| {
                    json!({
                        "id": format!("{client}|{device}"),
                        "client": client,
                        "device": device,
                        "count": count,
                    })
                })
                .collect();
            Json(json!({ "candidates": candidates, "items": candidates })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct IgnoreCandidateReq {
    #[serde(default)]
    client: String,
    #[serde(default)]
    device: String,
}

async fn ignore_client_candidate(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(id): AxumPath<String>,
    body: Bytes,
) -> Response {
    let req: IgnoreCandidateReq = if body.is_empty() {
        IgnoreCandidateReq::default()
    } else {
        serde_json::from_slice(&body).unwrap_or_default()
    };
    match state
        .services
        .monitor
        .ignore_client_candidate(&id, &req.client, &req.device)
        .await
    {
        Ok(()) => Json(json!({ "ignored": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Emby Users & Groups (P0-01 REDLINE: DELETE is strictly LOCAL-ONLY!)
// =============================================================================

async fn list_emby_users(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let local_users = match state.services.monitor.list_users().await {
        Ok(u) => u,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let memberships: Vec<(String, String)> = sqlx::query_as(
        "SELECT user_id, group_id FROM emby_user_group_members ORDER BY created_at ASC",
    )
    .fetch_all(state.store.pool())
    .await
    .unwrap_or_default();
    let mut group_by_user: HashMap<String, Vec<String>> = HashMap::new();
    for (uid, gid) in memberships {
        group_by_user.entry(uid).or_default().push(gid);
    }

    let bans: HashMap<String, String> = sqlx::query_as::<_, (String, String)>(
        "SELECT emby_user_id, reason FROM emby_user_ban_states WHERE active = 1",
    )
    .fetch_all(state.store.pool())
    .await
    .unwrap_or_default()
    .into_iter()
    .collect();

    let enriched: Vec<Value> = local_users
        .into_iter()
        .map(|u| {
            let mut val = serde_json::to_value(&u).unwrap_or(Value::Null);
            if let Some(obj) = val.as_object_mut() {
                let gids = group_by_user
                    .get(&u.emby_user_id)
                    .cloned()
                    .unwrap_or_default();
                let ban_reason = bans.get(&u.emby_user_id).cloned().unwrap_or_default();
                obj.insert("id".into(), json!(u.emby_user_id));
                obj.insert("name".into(), json!(u.emby_user_name));
                obj.insert("disabled".into(), json!(!u.enabled));
                obj.insert("group_ids".into(), json!(gids));
                obj.insert("banned".into(), json!(!ban_reason.is_empty()));
                obj.insert("ban_reason".into(), json!(ban_reason));
            }
            val
        })
        .collect();

    Json(json!({
        "data": enriched,
        "items": enriched,
        "total": enriched.len(),
    }))
    .into_response()
}

#[derive(Deserialize)]
struct DisabledReq {
    disabled: bool,
}

async fn set_emby_user_disabled(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(user_id): AxumPath<String>,
    Json(req): Json<DisabledReq>,
) -> Response {
    match state
        .services
        .monitor
        .set_user_disabled(&user_id, req.disabled)
        .await
    {
        Ok(()) => {
            state.emit_topic_event(
                "emby",
                json!({ "user_id": user_id, "disabled": req.disabled }),
            );
            Json(json!({ "ok": true, "disabled": req.disabled })).into_response()
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

/// **P0-01 REDLINE**: Delete an Emby user record ONLY from local SQLite (and local config guest bindings).
/// **STRICTLY FORBIDDEN** from ever calling any remote Emby `DELETE /Users/{id}` API!
async fn delete_emby_user(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(user_id): AxumPath<String>,
) -> Response {
    let uid = user_id.trim();
    if uid.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "user_id is required");
    }

    match state.services.monitor.delete_user_local(uid).await {
        Ok(deleted) => {
            // Also prune any local config references to this user_id (never touches remote Emby!)
            let mut cfg_changed = false;
            let mut next_cfg = state.config.read().clone();
            let before_direct = next_cfg.cookies.direct_main_emby_users.len();
            next_cfg
                .cookies
                .direct_main_emby_users
                .retain(|u| u.id.trim() != uid);
            if next_cfg.cookies.direct_main_emby_users.len() != before_direct {
                cfg_changed = true;
            }
            for guest in &mut next_cfg.cookies.guest_cookies {
                let before = guest.bound_emby_users.len();
                guest.bound_emby_users.retain(|u| u.id.trim() != uid);
                if guest.bound_emby_users.len() != before {
                    cfg_changed = true;
                }
                if guest.owner_emby_user_id.trim() == uid {
                    guest.owner_emby_user_id.clear();
                    guest.owner_emby_user_name.clear();
                    cfg_changed = true;
                }
            }
            if cfg_changed {
                let _ = state.persist_config(None, next_cfg);
            }

            state.emit_system_log(
                "info",
                "emby",
                format!("已从本地数据库移除 Emby 用户记录 {uid}（未删除远端 Emby 账号）"),
                Some(json!({ "action": "emby.user.delete_local", "user_id": uid, "deleted": deleted })),
            );
            state.emit_topic_event("emby", json!({ "user_deleted_local": uid }));
            Json(json!({
                "ok": true,
                "deleted": deleted,
                "local_only": true,
            }))
            .into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct ExpiryReq {
    expires_at: Option<String>,
    #[serde(default)]
    never_expires: bool,
}

async fn set_emby_user_expiry(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(user_id): AxumPath<String>,
    Json(req): Json<ExpiryReq>,
) -> Response {
    match state
        .services
        .monitor
        .set_user_expiry(&user_id, req.expires_at.as_deref(), req.never_expires)
        .await
    {
        Ok(()) => {
            state.emit_topic_event("emby", json!({ "user_expiry_updated": user_id }));
            Json(json!({ "ok": true })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct IpThresholdReq {
    threshold: i64,
}

async fn set_emby_user_ip_threshold(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(user_id): AxumPath<String>,
    Json(req): Json<IpThresholdReq>,
) -> Response {
    match state
        .services
        .monitor
        .set_user_ip_threshold(&user_id, req.threshold)
        .await
    {
        Ok(()) => Json(json!({ "ok": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct BatchExpiryReq {
    user_ids: Vec<String>,
    #[serde(default = "default_30")]
    days: i64,
}
fn default_30() -> i64 {
    30
}

async fn batch_add_expiry(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<BatchExpiryReq>,
) -> Response {
    match state
        .services
        .monitor
        .batch_add_expiry(&req.user_ids, req.days)
        .await
    {
        Ok(updated) => {
            state.emit_topic_event("emby", json!({ "batch_expiry_updated": updated }));
            Json(json!({ "updated": updated })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct BatchUsersReq {
    user_ids: Vec<String>,
    #[serde(default)]
    never_expires: bool,
}

async fn batch_clear_expiry(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<BatchUsersReq>,
) -> Response {
    match state
        .services
        .monitor
        .batch_clear_expiry(&req.user_ids)
        .await
    {
        Ok(updated) => Json(json!({ "updated": updated })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn batch_set_never_expire(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<BatchUsersReq>,
) -> Response {
    match state
        .services
        .monitor
        .batch_set_never_expire(&req.user_ids, req.never_expires)
        .await
    {
        Ok(updated) => Json(json!({ "updated": updated })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_user_groups(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let groups = match state.services.monitor.list_groups().await {
        Ok(g) => g,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    let memberships: Vec<(String, String)> = sqlx::query_as(
        "SELECT group_id, user_id FROM emby_user_group_members ORDER BY created_at ASC",
    )
    .fetch_all(state.store.pool())
    .await
    .unwrap_or_default();
    let mut members_by_group: HashMap<String, Vec<String>> = HashMap::new();
    for (gid, uid) in memberships {
        members_by_group.entry(gid).or_default().push(uid);
    }

    let views: Vec<Value> = groups
        .into_iter()
        .map(|g| {
            let members = members_by_group.remove(&g.id).unwrap_or_default();
            json!({
                "id": g.id,
                "name": g.name,
                "members": members,
                "member_count": members.len(),
                "created_at": g.created_at,
                "updated_at": g.updated_at,
            })
        })
        .collect();
    Json(json!({ "data": views, "items": views })).into_response()
}

#[derive(Deserialize)]
struct CreateGroupReq {
    name: String,
}

async fn create_user_group(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateGroupReq>,
) -> Response {
    match state.services.monitor.create_group(&req.name).await {
        Ok(g) => {
            state.emit_topic_event("emby", json!({ "group_created": g.id }));
            Json(g).into_response()
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn delete_user_group(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(group_id): AxumPath<String>,
) -> Response {
    match state.services.monitor.delete_group(&group_id).await {
        Ok(n) => {
            state.emit_topic_event("emby", json!({ "group_deleted": group_id }));
            Json(json!({ "deleted": n })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize)]
struct AddMemberReq {
    user_id: String,
}

async fn add_group_member(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(group_id): AxumPath<String>,
    Json(req): Json<AddMemberReq>,
) -> Response {
    match state
        .services
        .monitor
        .add_group_member(&group_id, &req.user_id)
        .await
    {
        Ok(()) => Json(json!({ "added": true })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn remove_group_member(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath((group_id, user_id)): AxumPath<(String, String)>,
) -> Response {
    match state
        .services
        .monitor
        .remove_group_member(&group_id, &user_id)
        .await
    {
        Ok(n) => Json(json!({ "removed": n })).into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

/// Enable or disable all members of a group via Stage 2E `set_group_disabled`, which
/// synchronously updates Emby `POST /Users/{id}/Policy` (`IsDisabled`) AND local SQLite!
async fn set_group_disabled(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(group_id): AxumPath<String>,
    Json(req): Json<DisabledReq>,
) -> Response {
    match state
        .services
        .monitor
        .set_group_disabled(&group_id, req.disabled)
        .await
    {
        Ok(n) => {
            state.emit_system_log(
                "info",
                "emby",
                format!(
                    "已批量{}用户组 {group_id} 下的 {n} 个 Emby 账号",
                    if req.disabled { "停用" } else { "启用" }
                ),
                Some(json!({ "group_id": group_id, "disabled": req.disabled, "updated": n })),
            );
            state.emit_topic_event(
                "emby",
                json!({ "group_id": group_id, "disabled": req.disabled }),
            );
            Json(json!({ "ok": true, "updated": n, "disabled": req.disabled })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// Emby Invites (Admin + Public — P0-02 Password & Library Policy Enforced!)
// =============================================================================

#[derive(sqlx::FromRow)]
struct FullEmbyInviteRow {
    code: String,
    token_prefix: String,
    expires_at: String,
    max_uses: i64,
    used_count: i64,
    group_id: String,
    library_scope: String,
    allowed_library_ids_json: String,
    allowed_library_names_json: String,
    account_valid_days: i64,
    account_expiry_date: Option<String>,
    inviter_emby_user_id: String,
    invitee_emby_user_id: String,
    invitee_emby_user_name: String,
    note: String,
    is_active: bool,
    created_by: String,
    created_at: String,
    used_at: Option<String>,
}

fn compute_invite_status(inv: &FullEmbyInviteRow) -> &'static str {
    if inv.max_uses > 0 && inv.used_count >= inv.max_uses {
        return "used";
    }
    if !inv.is_active {
        return "revoked";
    }
    if !inv.expires_at.trim().is_empty()
        && hexgate_db::is_timestamp_due(&inv.expires_at, Utc::now())
    {
        return "expired";
    }
    "active"
}

fn parse_string_vec_json(raw: &str) -> Vec<String> {
    serde_json::from_str::<Vec<String>>(raw.trim()).unwrap_or_default()
}

fn invite_row_to_view(inv: &FullEmbyInviteRow) -> Value {
    let status = compute_invite_status(inv);
    let remaining = (inv.max_uses - inv.used_count).max(0);
    let scope = if inv.library_scope.trim().eq_ignore_ascii_case("selected") {
        "selected"
    } else {
        "all"
    };
    let lib_ids = parse_string_vec_json(&inv.allowed_library_ids_json);
    let lib_names = parse_string_vec_json(&inv.allowed_library_names_json);
    json!({
        "code": inv.code,
        "token_prefix": inv.token_prefix,
        "status": status,
        "valid": status == "active",
        "expires_at": inv.expires_at,
        "max_uses": inv.max_uses,
        "used_count": inv.used_count,
        "remaining_uses": remaining,
        "group_id": inv.group_id,
        "library_scope": scope,
        "allowed_library_ids": lib_ids,
        "allowed_library_names": lib_names,
        "account_valid_days": inv.account_valid_days,
        "account_expiry_date": inv.account_expiry_date,
        "inviter_emby_user_id": inv.inviter_emby_user_id,
        "invitee_emby_user_id": inv.invitee_emby_user_id,
        "invitee_emby_user_name": inv.invitee_emby_user_name,
        "note": inv.note,
        "is_active": inv.is_active,
        "created_by": inv.created_by,
        "created_at": inv.created_at,
        "used_at": inv.used_at,
    })
}

async fn load_full_invite(state: &AppState, token_or_code: &str) -> Result<Option<FullEmbyInviteRow>, String> {
    let trimmed = token_or_code.trim();
    if trimmed.is_empty() {
        return Ok(None);
    }
    let token_hash = hash_invite_token(trimmed);
    sqlx::query_as::<_, FullEmbyInviteRow>(
        r#"SELECT code, token_prefix, expires_at, max_uses, used_count, group_id,
                  library_scope, allowed_library_ids_json, allowed_library_names_json,
                  account_valid_days, account_expiry_date, inviter_emby_user_id,
                  invitee_emby_user_id, invitee_emby_user_name, note, is_active,
                  created_by, created_at, used_at
           FROM emby_invites
           WHERE code = ? OR (token_hash <> '' AND token_hash = ?)
           LIMIT 1"#,
    )
    .bind(trimmed)
    .bind(&token_hash)
    .fetch_optional(state.store.pool())
    .await
    .map_err(|e| e.to_string())
}

async fn list_invites(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let rows = sqlx::query_as::<_, FullEmbyInviteRow>(
        r#"SELECT code, token_prefix, expires_at, max_uses, used_count, group_id,
                  library_scope, allowed_library_ids_json, allowed_library_names_json,
                  account_valid_days, account_expiry_date, inviter_emby_user_id,
                  invitee_emby_user_id, invitee_emby_user_name, note, is_active,
                  created_by, created_at, used_at
           FROM emby_invites
           ORDER BY created_at DESC
           LIMIT 200"#,
    )
    .fetch_all(state.store.pool())
    .await;

    match rows {
        Ok(list) => {
            let views: Vec<Value> = list.iter().map(invite_row_to_view).collect();
            Json(json!({ "items": views, "total": views.len() })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct CreateInviteReq {
    #[serde(default = "default_one")]
    max_uses: i64,
    #[serde(default = "default_24", alias = "expires_in_hours")]
    valid_hours: i64,
    #[serde(default)]
    account_valid_days: i64,
    #[serde(default)]
    account_expiry_date: Option<String>,
    #[serde(default)]
    group_id: String,
    #[serde(default)]
    library_scope: String,
    #[serde(default)]
    allowed_library_ids: Vec<String>,
    #[serde(default)]
    allowed_library_names: Vec<String>,
    #[serde(default)]
    note: String,
}

fn default_one() -> i64 {
    1
}
fn default_24() -> i64 {
    24
}

async fn create_invite(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateInviteReq>,
) -> Response {
    let expires_hours = req.valid_hours.clamp(1, 720);
    let max_uses = req.max_uses.clamp(1, 50);
    let scope = {
        let s = req.library_scope.trim().to_ascii_lowercase();
        if s.is_empty() { "all".to_owned() } else { s }
    };
    if scope != "all" && scope != "selected" {
        return api_err(
            StatusCode::BAD_REQUEST,
            "library_scope 仅支持 all 或 selected",
        );
    }

    let mut clean_ids = Vec::new();
    let mut clean_names = Vec::new();
    let mut seen = HashSet::new();
    for (idx, raw_id) in req.allowed_library_ids.iter().enumerate() {
        let id = raw_id.trim();
        if id.is_empty() || !seen.insert(id.to_owned()) {
            continue;
        }
        clean_ids.push(id.to_owned());
        let name = req
            .allowed_library_names
            .get(idx)
            .map(|s| s.trim())
            .filter(|s| !s.is_empty())
            .unwrap_or(id);
        clean_names.push(name.to_owned());
    }
    if scope == "selected" && clean_ids.is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            "指定媒体库模式必须至少选择一个媒体库",
        );
    }

    let raw_token = generate_invite_token();
    let code = generate_invite_code();
    let token_hash = hash_invite_token(&raw_token);
    let token_prefix: String = raw_token.chars().take(8).collect();
    let now = Utc::now();
    let now_iso = now.to_rfc3339();
    let expires_at = (now + ChronoDuration::hours(expires_hours)).to_rfc3339();
    let ids_json = serde_json::to_string(&clean_ids).unwrap_or_else(|_| "[]".into());
    let names_json = serde_json::to_string(&clean_names).unwrap_or_else(|_| "[]".into());
    let account_expiry_date = req
        .account_expiry_date
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);

    let insert_res = sqlx::query(
        r#"INSERT INTO emby_invites
           (code, token_hash, token_prefix, expires_at, max_uses, used_count, group_id,
            library_scope, allowed_library_ids_json, allowed_library_names_json,
            account_valid_days, account_expiry_date, inviter_emby_user_id, note,
            is_active, created_by, created_at, updated_at)
           VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, '', ?, 1, ?, ?, ?)"#,
    )
    .bind(&code)
    .bind(&token_hash)
    .bind(&token_prefix)
    .bind(&expires_at)
    .bind(max_uses)
    .bind(req.group_id.trim())
    .bind(&scope)
    .bind(&ids_json)
    .bind(&names_json)
    .bind(req.account_valid_days.max(0))
    .bind(&account_expiry_date)
    .bind(req.note.trim())
    .bind(&claims.sub)
    .bind(&now_iso)
    .bind(&now_iso)
    .execute(state.store.pool())
    .await;

    if let Err(e) = insert_res {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }

    let view = match load_full_invite(&state, &code).await {
        Ok(Some(row)) => invite_row_to_view(&row),
        _ => json!({ "code": code, "status": "active" }),
    };

    let invite_path = format!("/invite/{raw_token}");
    let public_base = {
        let cfg = state.config.read();
        let host = if !cfg.system.public_host.trim().is_empty() {
            cfg.system.public_host.trim().to_owned()
        } else {
            cfg.system.host.trim().to_owned()
        };
        if host.is_empty() {
            String::new()
        } else if host.starts_with("http://") || host.starts_with("https://") {
            host.trim_end_matches('/').to_owned()
        } else {
            format!("http://{}", host.trim_end_matches('/'))
        }
    };
    let invite_url = if public_base.is_empty() {
        invite_path.clone()
    } else {
        format!("{public_base}{invite_path}")
    };

    state.emit_topic_event("emby", json!({ "invite_created": code }));
    Json(json!({
        "code": code,
        "data": view,
        "invite_token": raw_token,
        "invite_path": invite_path,
        "invite_url": invite_url,
        "message": "邀请链接已生成",
    }))
    .into_response()
}

async fn delete_invite(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(code): AxumPath<String>,
) -> Response {
    match state.services.monitor.delete_invite(&code).await {
        Ok(n) => {
            state.emit_topic_event("emby", json!({ "invite_deleted": code }));
            Json(json!({ "deleted": n })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn inspect_public_invite(
    State(state): State<AppState>,
    OptionalPeerAddr(peer): OptionalPeerAddr,
    headers: HeaderMap,
    AxumPath(token): AxumPath<String>,
) -> Response {
    let client_ip = extract_client_ip(&state.config.read(), &headers, peer);
    if let Err(rej) = state.rate_limiter.check_public(&client_ip, 30) {
        return rej.into_response();
    }

    let inv = match load_full_invite(&state, &token).await {
        Ok(Some(r)) => r,
        Ok(None) => {
            return (
                StatusCode::NOT_FOUND,
                Json(json!({
                    "valid": false,
                    "status": "invalid",
                    "error": "邀请链接无效或不存在",
                })),
            )
                .into_response();
        }
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    };

    let status = compute_invite_status(&inv);
    let remaining = (inv.max_uses - inv.used_count).max(0);
    let scope = if inv.library_scope.trim().eq_ignore_ascii_case("selected") {
        "selected"
    } else {
        "all"
    };
    let emby_url = state.config.read().emby.url.clone();

    Json(json!({
        "valid": status == "active",
        "status": status,
        "code": inv.code,
        "expires_at": inv.expires_at,
        "remaining_uses": remaining,
        "max_uses": inv.max_uses,
        "library_scope": scope,
        "allowed_library_ids": parse_string_vec_json(&inv.allowed_library_ids_json),
        "allowed_library_names": parse_string_vec_json(&inv.allowed_library_names_json),
        "account_valid_days": inv.account_valid_days,
        "account_expiry_date": inv.account_expiry_date,
        "note": inv.note,
        "emby_url": emby_url,
    }))
    .into_response()
}

fn is_valid_invite_username(name: &str) -> bool {
    let count = name.chars().count();
    if !(2..=40).contains(&count) {
        return false;
    }
    name.chars().all(|c| {
        c.is_ascii_alphanumeric()
            || matches!(c, '.' | '_' | '-')
            || ('\u{4E00}'..='\u{9FFF}').contains(&c)
    })
}

#[derive(Deserialize)]
struct RegisterInviteReq {
    username: String,
    #[serde(default)]
    password: String,
}

/// **P0-02 FIX**: Enforce non-empty password (6..=128 chars), provision remote Emby user via
/// `/Users/New` -> `/Users/{id}/Password` -> `/Users/{id}/Policy` (auto-rollback on any error),
/// and store PBKDF2 hash in `emby_user_accounts.portal_pass_hash`!
async fn register_public_invite(
    State(state): State<AppState>,
    OptionalPeerAddr(peer): OptionalPeerAddr,
    headers: HeaderMap,
    AxumPath(token): AxumPath<String>,
    Json(req): Json<RegisterInviteReq>,
) -> Response {
    let client_ip = extract_client_ip(&state.config.read(), &headers, peer);
    if let Err(rej) = state.rate_limiter.check_public(&client_ip, 15) {
        return rej.into_response();
    }

    let username = req.username.trim();
    if !is_valid_invite_username(username) {
        return api_err(
            StatusCode::BAD_REQUEST,
            "用户名需为 2-40 位字母、数字、汉字或 ._-"
                .to_owned(),
        );
    }
    let password = req.password.trim();
    if password.len() < 6 || password.len() > 128 {
        return api_err(
            StatusCode::BAD_REQUEST,
            "密码不能为空且长度须在 6-128 位之间",
        );
    }

    let inv = match load_full_invite(&state, &token).await {
        Ok(Some(r)) => r,
        Ok(None) => return api_err(StatusCode::NOT_FOUND, "邀请链接无效或不存在"),
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    };
    let status = compute_invite_status(&inv);
    if status != "active" {
        return api_err(StatusCode::BAD_REQUEST, format!("邀请链接不可用 ({status})"));
    }

    let enable_all_folders = !inv.library_scope.trim().eq_ignore_ascii_case("selected");
    let allowed_lib_ids = parse_string_vec_json(&inv.allowed_library_ids_json);
    let allowed_lib_names = parse_string_vec_json(&inv.allowed_library_names_json);
    let emby_cfg = state.config.read().emby.clone();

    let created_remote_id = if let Some(client) = EmbyHttpClient::from_config(&emby_cfg) {
        // Check duplicate Emby username first
        if let Ok(existing_users) = client.list_users().await
            && existing_users
                .iter()
                .any(|u| u.name.eq_ignore_ascii_case(username))
        {
            return api_err(StatusCode::CONFLICT, "该 Emby 用户名已存在，请更换用户名");
        }

        // Step 1 & 2: `/Users/New` + `/Users/{id}/Password` (auto-rolls back on password error)
        let emby_user = match client.create_user(username, password).await {
            Ok(u) => u,
            Err(e) => {
                return api_err(
                    StatusCode::BAD_GATEWAY,
                    format!("创建 Emby 账号失败: {e}"),
                );
            }
        };

        // Step 3: Apply invite library policy `/Users/{id}/Policy` (auto-rollback on error!)
        if let Err(e) = client
            .set_user_library_policy(&emby_user.id, enable_all_folders, &allowed_lib_ids)
            .await
        {
            rollback_provisioned_emby_user(&emby_cfg, &emby_user.id).await;
            return api_err(
                StatusCode::BAD_GATEWAY,
                format!("设置 Emby 媒体库权限失败，已回滚: {e}"),
            );
        }
        Some(emby_user.id)
    } else {
        None
    };

    let account = match state
        .services
        .monitor
        .register_with_invite_and_id(&token, username, created_remote_id.as_deref())
        .await
    {
        Ok(acc) => acc,
        Err(e) => {
            if let Some(ref rid) = created_remote_id {
                rollback_provisioned_emby_user(&emby_cfg, rid).await;
            }
            return api_err(StatusCode::BAD_REQUEST, e.to_string());
        }
    };

    // Apply explicit account_expiry_date if configured on the invite
    let final_expiry = if let Some(ref explicit_exp) = inv.account_expiry_date
        && !explicit_exp.trim().is_empty()
    {
        let _ = state
            .services
            .monitor
            .set_user_expiry(&account.emby_user_id, Some(explicit_exp.trim()), false)
            .await;
        Some(explicit_exp.trim().to_owned())
    } else {
        account.expires_at.clone()
    };

    // Persist PBKDF2 password hash into `emby_user_accounts.portal_pass_hash` for `/my` portal login
    if let Err(e) = state
        .services
        .economy
        .set_portal_password(&account.emby_user_id, password)
        .await
    {
        warn!(user_id = %account.emby_user_id, error = %e, "failed to persist portal_pass_hash");
    }

    state.emit_system_log(
        "info",
        "emby",
        format!(
            "用户「{username}」通过邀请链接 {} 完成注册",
            inv.code
        ),
        Some(json!({
            "action": "emby.invite.register",
            "invite_code": inv.code,
            "user_id": account.emby_user_id,
            "client_ip": client_ip,
        })),
    );
    state.emit_topic_event("emby", json!({ "invite_registered": account.emby_user_id }));

    Json(json!({
        "message": "Emby 账号注册成功",
        "user_id": account.emby_user_id,
        "username": account.emby_user_name,
        "emby_user_id": account.emby_user_id,
        "emby_user_name": account.emby_user_name,
        "emby_url": emby_cfg.url,
        "library_scope": if enable_all_folders { "all" } else { "selected" },
        "allowed_library_names": allowed_lib_names,
        "account_expiry_date": final_expiry,
    }))
    .into_response()
}

// =============================================================================
// Media Segments, Config, Recheck, Circuit Breakers & Season Intro Marks
// =============================================================================

#[derive(Deserialize, Default)]
struct SegmentsGetQuery {
    #[serde(default)]
    item_id: String,
    #[serde(default)]
    series_id: String,
    #[serde(default)]
    series_name: String,
    #[serde(default)]
    episode_name: String,
    #[serde(default)]
    imdb_id: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    season_number: i64,
    #[serde(default)]
    episode_number: i64,
    #[serde(default)]
    status: Option<String>,
    #[serde(default, alias = "query")]
    q: Option<String>,
    #[serde(default)]
    limit: Option<i64>,
    #[serde(default)]
    offset: Option<i64>,
}

async fn emby_segments_get(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<SegmentsGetQuery>,
) -> Response {
    if !q.item_id.trim().is_empty() {
        let lookup = SegmentLookupQuery {
            item_id: q.item_id.trim().to_owned(),
            series_id: q.series_id,
            series_name: q.series_name,
            episode_name: q.episode_name,
            imdb_id: q.imdb_id,
            tmdb_id: q.tmdb_id,
            season_number: q.season_number,
            episode_number: q.episode_number,
        };
        return match state.services.segments.get_or_fetch(&lookup).await {
            Ok(segs) => Json(json!({
                "items": segs,
                "total": segs.len(),
                "item_id": lookup.item_id,
            }))
            .into_response(),
            Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
        };
    }

    let limit = q.limit.unwrap_or(80).clamp(1, 200);
    let offset = q.offset.unwrap_or(0).max(0);
    let db_q = MediaSegmentQuery {
        status: q.status,
        query: q.q,
        limit: Some(limit),
        offset: Some(offset),
    };
    match state.store.query_media_segments(&db_q).await {
        Ok((items, total)) => Json(json!({
            "items": items,
            "total": total,
            "limit": limit,
            "offset": offset,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn emby_segments_save(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(row): Json<MediaSegmentRow>,
) -> Response {
    match state.services.segments.save_manual_segment(&row).await {
        Ok(()) => {
            state.emit_topic_event("emby", json!({ "segment_saved": row.item_id }));
            Json(json!({ "saved": true })).into_response()
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn build_circuit_views(state: &AppState) -> Vec<Value> {
    let seg_cfg = state.config.read().emby.media_segments.clone();
    let db_states: HashMap<String, hexgate_db::SegmentSourceCircuitStateRow> = state
        .services
        .segments
        .list_circuit_states()
        .await
        .unwrap_or_default()
        .into_iter()
        .map(|s| (s.source.to_ascii_lowercase(), s))
        .collect();
    let now = Utc::now();

    let sources = [
        ("introdb", seg_cfg.enabled && seg_cfg.introdb_enabled),
        ("todb", seg_cfg.is_todb_enabled()),
    ];
    let mut views = Vec::with_capacity(sources.len());
    for (src, enabled) in sources {
        if let Some(st) = db_states.get(src) {
            let open_dt = st
                .open_until
                .as_deref()
                .and_then(hexgate_db::parse_compat_timestamp);
            let rem_secs = open_dt
                .map(|dt| (dt - now).num_seconds().max(0))
                .unwrap_or(0);
            views.push(json!({
                "source": src,
                "enabled": enabled,
                "is_open": rem_secs > 0,
                "category": st.category,
                "consecutive_failures": st.consecutive_failures,
                "open_until": st.open_until,
                "remaining_seconds": rem_secs,
                "last_error": st.last_error,
                "last_status_code": st.last_status_code,
                "last_failure_at": st.last_failure_at,
                "last_success_at": st.last_success_at,
            }));
        } else {
            views.push(json!({
                "source": src,
                "enabled": enabled,
                "is_open": false,
                "category": "",
                "consecutive_failures": 0,
                "open_until": Value::Null,
                "remaining_seconds": 0,
                "last_error": "",
                "last_status_code": 0,
            }));
        }
    }
    views
}

fn segment_config_view(cfg: &hexgate_core::MediaSegmentsConfig) -> Value {
    json!({
        "enabled": cfg.enabled,
        "introdb_enabled": cfg.introdb_enabled,
        "introdb_base_url": cfg.effective_introdb_base_url(),
        "todb_enabled": cfg.todb_enabled,
        "todb_base_url": cfg.effective_theintrodb_base_url(),
        "todb_api_key_set": !cfg.todb_api_key.trim().is_empty(),
        "merge_chapters": cfg.merge_chapters,
    })
}

async fn emby_segments_status(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let stats = match state.store.get_media_segment_stats().await {
        Ok(s) => s,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };
    let circuits = build_circuit_views(&state).await;
    let seg_cfg = state.config.read().emby.media_segments.clone();
    let open_circuits: Vec<String> = circuits
        .iter()
        .filter(|c| c.get("is_open").and_then(Value::as_bool).unwrap_or(false))
        .filter_map(|c| c.get("source").and_then(Value::as_str).map(str::to_owned))
        .collect();
    Json(json!({
        "stats": stats,
        "circuits": circuits,
        "config": segment_config_view(&seg_cfg),
        "total_segments": stats.total_segments,
        "total_season_marks": stats.manual_marks,
        "open_circuits": open_circuits,
    }))
    .into_response()
}

#[derive(Deserialize, Default)]
struct SegmentConfigPatchReq {
    enabled: Option<bool>,
    introdb_enabled: Option<bool>,
    introdb_base_url: Option<String>,
    todb_enabled: Option<bool>,
    todb_base_url: Option<String>,
    todb_api_key: Option<String>,
    merge_chapters: Option<bool>,
}

async fn emby_segments_config_put(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SegmentConfigPatchReq>,
) -> Response {
    let mut next = state.config.read().clone();
    if let Some(v) = req.enabled {
        next.emby.media_segments.enabled = v;
    }
    if let Some(v) = req.introdb_enabled {
        next.emby.media_segments.introdb_enabled = v;
    }
    if let Some(v) = req.introdb_base_url {
        next.emby.media_segments.introdb_base_url = v.trim().to_owned();
    }
    if let Some(v) = req.todb_enabled {
        next.emby.media_segments.todb_enabled = v;
    }
    if let Some(v) = req.todb_base_url {
        next.emby.media_segments.theintrodb_base_url = v.trim().to_owned();
    }
    if let Some(v) = req.todb_api_key {
        let trimmed = v.trim();
        if !trimmed.contains("***") {
            next.emby.media_segments.todb_api_key = trimmed.to_owned();
        }
    }
    if let Some(v) = req.merge_chapters {
        next.emby.media_segments.merge_chapters = v;
    }
    let view = segment_config_view(&next.emby.media_segments);
    match state.persist_config(None, next) {
        Ok(rev) => {
            state.emit_topic_event("emby", json!({ "segments_config_updated": true }));
            Json(json!({ "ok": true, "config": view, "revision": rev })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct SegmentItemsParams {
    #[serde(default)]
    status: Option<String>,
    #[serde(default, alias = "query")]
    q: Option<String>,
    #[serde(default)]
    limit: Option<i64>,
    #[serde(default)]
    offset: Option<i64>,
}

async fn emby_segments_items(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(p): Query<SegmentItemsParams>,
) -> Response {
    let limit = p.limit.unwrap_or(80).clamp(1, 200);
    let offset = p.offset.unwrap_or(0).max(0);
    let q = MediaSegmentQuery {
        status: p.status,
        query: p.q,
        limit: Some(limit),
        offset: Some(offset),
    };
    match state.store.query_media_segments(&q).await {
        Ok((items, total)) => Json(json!({
            "items": items,
            "total": total,
            "limit": limit,
            "offset": offset,
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct RecheckReq {
    #[serde(default)]
    item_id: String,
    #[serde(default)]
    item_ids: Vec<String>,
    #[serde(default)]
    anomalies_only: bool,
    #[serde(default)]
    missing_only: bool,
}

/// Real segment recheck: clears old cached rows AND immediately enqueues every targeted item into
/// Stage 1B `segment_backfill_queue` (`force_reset = true`) AND kicks `MediaSegmentBackfillWorker`!
async fn emby_segments_recheck(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Bytes,
) -> Response {
    let req: RecheckReq = if body.is_empty() {
        RecheckReq::default()
    } else {
        match serde_json::from_slice(&body) {
            Ok(v) => v,
            Err(e) => {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    format!("invalid recheck payload: {e}"),
                );
            }
        }
    };

    // Build list of target SegmentItemMeta to clear & re-enqueue
    let mut targets: HashMap<String, SegmentItemMeta> = HashMap::new();
    let mut explicit_ids: Vec<String> = req
        .item_ids
        .into_iter()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .collect();
    if !req.item_id.trim().is_empty() {
        explicit_ids.push(req.item_id.trim().to_owned());
    }

    if !explicit_ids.is_empty() {
        let existing_map = state
            .store
            .list_media_segments_by_item_ids(&explicit_ids)
            .await
            .unwrap_or_default();
        for id in explicit_ids {
            let meta = if let Some(first) = existing_map.get(&id).and_then(|v| v.first()) {
                SegmentItemMeta {
                    item_id: id.clone(),
                    item_type: "Episode".into(),
                    series_id: first.series_id.clone(),
                    series_key: first.series_key.clone(),
                    series_name: first.series_name.clone(),
                    episode_name: first.episode_name.clone(),
                    imdb_id: first.imdb_id.clone(),
                    tmdb_id: first.tmdb_id,
                    tvdb_id: 0,
                    season_number: first.season_number,
                    episode_number: first.episode_number,
                    run_time_ms: 0,
                }
            } else {
                SegmentItemMeta {
                    item_id: id.clone(),
                    item_type: "Episode".into(),
                    ..Default::default()
                }
            };
            targets.insert(id, meta);
        }
    } else if req.anomalies_only || req.missing_only {
        let status_filter = if req.anomalies_only {
            "anomaly"
        } else {
            "missing"
        };
        let (rows, _) = state
            .store
            .query_media_segments(&MediaSegmentQuery {
                status: Some(status_filter.into()),
                query: None,
                limit: Some(200),
                offset: Some(0),
            })
            .await
            .unwrap_or_default();
        for row in rows {
            targets.entry(row.item_id.clone()).or_insert_with(|| SegmentItemMeta {
                item_id: row.item_id,
                item_type: "Episode".into(),
                series_id: row.series_id,
                series_key: row.series_key,
                series_name: row.series_name,
                episode_name: row.episode_name,
                imdb_id: row.imdb_id,
                tmdb_id: row.tmdb_id,
                tvdb_id: 0,
                season_number: row.season_number,
                episode_number: row.episode_number,
                run_time_ms: 0,
            });
        }
    } else {
        return api_err(
            StatusCode::BAD_REQUEST,
            "item_id, item_ids, anomalies_only, or missing_only is required",
        );
    }

    let worker = MediaSegmentBackfillWorker::new(state.services.segments.clone());
    let mut cleared: u64 = 0;
    let mut enqueued: usize = 0;
    let mut rechecked_ids: Vec<String> = Vec::with_capacity(targets.len());

    for (id, meta) in targets {
        if let Ok(n) = state.services.segments.clear_item_segments(&id).await {
            cleared += n;
        }
        if worker.enqueue(&meta, "manual_recheck", 20, true).await.is_ok() {
            enqueued += 1;
            rechecked_ids.push(id);
        }
    }

    // Kick background worker immediately so rechecked episodes start fetching without waiting for scheduler tick
    if enqueued > 0 {
        let drain_limit = enqueued.min(20);
        let bg_state = state.clone();
        tokio::spawn(async move {
            let _ = worker.drain_once(drain_limit).await;
            bg_state.emit_topic_event("emby", json!({ "segments_rechecked": drain_limit }));
        });
    }

    Json(json!({
        "cleared": cleared,
        "enqueued": enqueued,
        "item_ids": rechecked_ids,
        "message": format!("已清除 {cleared} 条旧缓存并入队 {enqueued} 个条目重新抓取片头片尾"),
    }))
    .into_response()
}

async fn emby_segments_circuits(_auth: AdminAuth, State(state): State<AppState>) -> Json<Value> {
    let circuits = build_circuit_views(&state).await;
    Json(json!({ "circuits": circuits }))
}

async fn emby_segments_circuit_reset(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(source): AxumPath<String>,
) -> Response {
    let src = source.trim().to_ascii_lowercase();
    if src.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "source is required");
    }
    if let Err(e) = state.services.segments.reset_circuit_persistent(&src).await {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }

    // Wake backfill worker immediately after resetting a circuit breaker
    let worker = MediaSegmentBackfillWorker::new(state.services.segments.clone());
    tokio::spawn(async move {
        let _ = worker.drain_once(5).await;
    });
    state.emit_topic_event("emby", json!({ "segment_circuit_reset": src }));
    Json(json!({ "ok": true, "reset": src })).into_response()
}

async fn list_season_marks(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.services.segments.list_season_intro_marks().await {
        Ok(marks) => Json(json!({
            "items": marks,
            "total": marks.len(),
        }))
        .into_response(),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn upsert_season_mark(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(mark): Json<SeasonIntroMarkRow>,
) -> Response {
    match state.services.segments.upsert_season_intro_mark(&mark).await {
        Ok(id) => {
            state.emit_topic_event("emby", json!({ "season_mark_saved": id }));
            Json(json!({ "id": id, "saved": true })).into_response()
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn delete_season_mark(
    _auth: AdminAuth,
    State(state): State<AppState>,
    AxumPath(id): AxumPath<i64>,
) -> Response {
    match state.services.segments.delete_season_intro_mark(id).await {
        Ok(deleted) => {
            state.emit_topic_event("emby", json!({ "season_mark_deleted": id }));
            Json(json!({ "deleted": deleted })).into_response()
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}
