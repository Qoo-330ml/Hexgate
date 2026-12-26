//! Organizer, direct target planning, local organizer, episode plans, media pipelines,
//! TMDB/Douban media discovery, link inspection/transfer, subscriptions, rules & sources.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::future::Future;
use std::path::{Path as StdPath, PathBuf};
use std::pin::Pin;
use std::sync::Arc;

use axum::body::Bytes;
use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::Response;
use axum::routing::{delete, get, patch, post, put};
use axum::{Json, Router};
use chrono::{Duration as ChronoDuration, Utc};
use hexgate_core::config::{OrganizerTaskConfig, PluginInstanceConfig, DEFAULT_TRANSFER_INBOX_DIR};
use hexgate_core::{normalize_cloud_path, HexError, HexgateConfig, StorageDriver};
use hexgate_db::{
    binding_scope_for_strm_task, normalize_organizer_correction_title, DownloadEpisodePlanRow,
    MediaItemRow, MediaPipelineJobRow, MediaSeasonRow, OrganizerCorrectionRow,
    OrganizerRecordQuery, ShareTransferSnapshotRow, SubscriptionActivityRow,
    SubscriptionRuleSetRow,
};
use hexgate_organizer::{
    build_download_episode_plan, enrich_episode_plan_rows, parse_media_filename,
    plan_direct_targets, summarize_episode_plan_rows, summarize_single_episode_plan,
    DirectTargetInput, EpisodePlanBuildInput, EpisodePlanFileInput, LocalOrganizer,
    LocalOrganizerOptions, ManualReorganizeRequest, OrganizeRunOptions, OrganizerEngine,
    TmdbDiscoverItem,
};
use hexgate_sources::{
    extract_magnet_info_hash, parse_torrent_metadata, AnimeRssConfig, AnimeRssSource, AnimeSite,
    PtSource, PtSourceConfig, SearchQuery, TorrentMetadata,
};
use hexgate_strm::{resolve_strm_output_path, StrmRunOptions};
use hexgate_subscription::{
    decode_rule_set_row, evaluate_rule_set_for_media, evaluate_upgrade, extract_115_share_code,
    inspect_resource_links, load_pinned_shares, load_smart_memory, load_wanted_selection_state,
    match_prepared_identity, parse_candidate, pick_rule_set, prepare_media_identity,
    save_pinned_shares, save_smart_memory_optimistic, smart_eligible, watchable,
    CandidateEvalOptions, CandidateIdentityInput, CandidateInput, DeliveryDispatchRecordInput,
    EpisodeCap, MediaIdentity, MediaIdentityMeta, PinnedShare, PinnedShareWatcher,
    PostDeliveryOrchestrator, QualityPreference, ShareFileEntry, ShareListFetchStatus,
    ShareListFetcher, ShareTransferBackend, ShareTransferOutcome, ShareTransferRequest,
    SmartMemoryView, SmartPolicy, UnitEvalAction, DEFAULT_DELIVERY_ORDER,
};
use hexgate_upload::TaskKind;
use serde::Deserialize;
use serde_json::{json, Value};
use uuid::Uuid;

use crate::auth::AdminAuth;
use crate::routes::{api_err, api_ok};
use crate::state::AppState;

const MAX_TORRENT_FETCH_BYTES: usize = 8 * 1024 * 1024;
const PAYLOAD_TOKEN_PREFIX: &str = "hexgate-payload://";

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
        .route("/api/sources/preview", post(preview_source_share))
        .route("/api/sources/dispatch", post(dispatch_source_item))
        .route("/api/sources/submit", post(dispatch_source_item))
        // Subscriptions — global routes
        .route(
            "/api/subscriptions",
            get(list_subscriptions).post(create_subscription),
        )
        .route("/api/subscriptions/health", get(subscription_health))
        .route(
            "/api/subscriptions/share-watch-now",
            post(watch_all_pinned_shares_now),
        )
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

fn decode_base64_std(input: &str) -> Option<Vec<u8>> {
    let mut out = Vec::with_capacity(input.len() * 3 / 4);
    let mut buf: u32 = 0;
    let mut bits: u32 = 0;
    for b in input.bytes() {
        let val = match b {
            b'A'..=b'Z' => (b - b'A') as u32,
            b'a'..=b'z' => (b - b'a' + 26) as u32,
            b'0'..=b'9' => (b - b'0' + 52) as u32,
            b'+' | b'-' => 62,
            b'/' | b'_' => 63,
            b'=' | b'\r' | b'\n' | b' ' | b'\t' => continue,
            _ => return None,
        };
        buf = (buf << 6) | val;
        bits += 6;
        if bits >= 8 {
            bits -= 8;
            out.push(((buf >> bits) & 0xff) as u8);
        }
    }
    Some(out)
}

fn url_has_sensitive_credentials(raw: &str) -> bool {
    let lower = raw.trim().to_ascii_lowercase();
    lower.contains("passkey=")
        || lower.contains("authkey=")
        || lower.contains("rsskey=")
        || lower.contains("downhash=")
        || lower.contains("mteam-id://")
}

fn strip_sensitive_query_params(raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.is_empty() || !url_has_sensitive_credentials(trimmed) {
        return trimmed.to_owned();
    }
    let Ok(mut parsed) = reqwest::Url::parse(trimmed) else {
        return String::new();
    };
    let kept: Vec<(String, String)> = parsed
        .query_pairs()
        .filter(|(k, _)| {
            !matches!(
                k.to_ascii_lowercase().as_str(),
                "passkey" | "authkey" | "rsskey" | "downhash" | "token" | "key"
            )
        })
        .map(|(k, v)| (k.into_owned(), v.into_owned()))
        .collect();
    parsed.set_query(None);
    if !kept.is_empty() {
        let mut qp = parsed.query_pairs_mut();
        for (k, v) in kept {
            qp.append_pair(&k, &v);
        }
    }
    parsed.to_string()
}

fn is_pt_source_or_url(plugin_type: &str, source_kind: &str, url: &str) -> bool {
    let pt = plugin_type.trim().to_ascii_lowercase();
    let sk = source_kind.trim().to_ascii_lowercase();
    matches!(pt.as_str(), "pt" | "torznab")
        || sk == "pt"
        || url_has_sensitive_credentials(url)
}

fn sanitize_client_download_url(
    state: &AppState,
    plugin_type: &str,
    source_kind: &str,
    raw_url: &str,
) -> (String, String) {
    let trimmed = raw_url.trim();
    if trimmed.is_empty() {
        return (String::new(), String::new());
    }
    if is_pt_source_or_url(plugin_type, source_kind, trimmed) {
        let tok = state.issue_payload_token(trimmed.to_owned());
        return (tok.clone(), tok);
    }
    if source_kind.trim().eq_ignore_ascii_case("torrent") {
        let tok = state.issue_payload_token(trimmed.to_owned());
        return (trimmed.to_owned(), tok);
    }
    (trimmed.to_owned(), String::new())
}

fn redeem_download_url_token(
    state: &AppState,
    raw_url: &str,
    payload_token: &str,
) -> std::result::Result<String, &'static str> {
    let tok = payload_token.trim();
    if !tok.is_empty() {
        return state
            .resolve_payload_token(tok)
            .ok_or("种子检索令牌已过期，请重新点击搜索后再试");
    }
    let url = raw_url.trim();
    if url.starts_with(PAYLOAD_TOKEN_PREFIX) {
        return state
            .resolve_payload_token(url)
            .ok_or("种子检索令牌已过期，请重新点击搜索后再试");
    }
    Ok(url.to_owned())
}

fn resolve_effective_inbox_path(cfg: &HexgateConfig, requested: &str) -> String {
    let req = requested.trim();
    if !req.is_empty() && req != "0" && req != "/" {
        if req.starts_with('/') {
            return normalize_cloud_path(req);
        }
        return req.to_owned();
    }
    if !cfg.organizer.share_transfer.save_path.trim().is_empty() {
        return normalize_cloud_path(&cfg.organizer.share_transfer.save_path);
    }
    DEFAULT_TRANSFER_INBOX_DIR.to_owned()
}

fn path_under_root_os(path: &str, root: &str) -> bool {
    let norm_p = normalize_cloud_path(path);
    let norm_r = normalize_cloud_path(root);
    if norm_r == "/" {
        return true;
    }
    norm_p == norm_r || norm_p.starts_with(&format!("{norm_r}/"))
}

fn find_matching_cloud_organizer_task(
    cfg: &HexgateConfig,
    save_path: &str,
) -> (i64, Option<OrganizerTaskConfig>) {
    let matched = cfg
        .organizer
        .tasks
        .iter()
        .enumerate()
        .find(|(_, t)| {
            t.enabled
                && !t.task_type.eq_ignore_ascii_case("local")
                && !t.source_path.trim().is_empty()
                && path_under_root_os(save_path, &t.source_path)
        })
        .or_else(|| {
            cfg.organizer
                .tasks
                .iter()
                .enumerate()
                .find(|(_, t)| t.enabled && !t.task_type.eq_ignore_ascii_case("local"))
        });
    match matched {
        Some((idx, task)) => (idx as i64, Some(task.clone())),
        None => (0, None),
    }
}

fn matching_strm_tasks_for_org(
    cfg: &HexgateConfig,
    task_opt: Option<&OrganizerTaskConfig>,
    driver_name: &str,
    paths: &[String],
) -> Vec<(usize, hexgate_core::StrmTaskConfig)> {
    if let Some(task) = task_opt
        && let Some(explicit_idx) = task.explicit_strm_task_index()
    {
        return cfg
            .strm
            .tasks
            .get(explicit_idx)
            .filter(|t| !t.path.trim().is_empty())
            .cloned()
            .map(|t| vec![(explicit_idx, t)])
            .unwrap_or_default();
    }

    let is_115 = |name: &str| {
        let n = name.trim().to_ascii_lowercase();
        n.is_empty() || n == "115" || n == "p115" || n == "dual115"
    };
    let drv_norm = driver_name.trim().to_ascii_lowercase();
    let mut out = Vec::new();
    for (idx, strm_task) in cfg.strm.tasks.iter().enumerate() {
        if !strm_task.enabled || strm_task.path.trim().is_empty() {
            continue;
        }
        let task_drv = if !strm_task.storage_name.trim().is_empty() {
            strm_task.storage_name.trim()
        } else {
            strm_task.storage_type.trim()
        };
        let drv_ok = if is_115(&drv_norm) && is_115(task_drv) {
            true
        } else {
            task_drv.eq_ignore_ascii_case(&drv_norm)
        };
        if !drv_ok {
            continue;
        }
        let path_ok = paths.iter().any(|p| path_under_root_os(p, &strm_task.path))
            || task_opt.is_some_and(|ot| {
                (!ot.movie_dest_path.trim().is_empty()
                    && path_under_root_os(&ot.movie_dest_path, &strm_task.path))
                    || (!ot.tv_dest_path.trim().is_empty()
                        && path_under_root_os(&ot.tv_dest_path, &strm_task.path))
            })
            || (paths.is_empty() && task_opt.is_none());
        if path_ok {
            out.push((idx, strm_task.clone()));
        }
    }
    out
}

fn find_plugin_instance_for_source<'a>(
    cfg: &'a HexgateConfig,
    source_id: &str,
    url: &str,
) -> Option<&'a PluginInstanceConfig> {
    let sid = source_id.trim();
    if !sid.is_empty()
        && let Some(inst) = cfg
            .plugins
            .instances
            .iter()
            .find(|i| i.enabled && (i.id.eq_ignore_ascii_case(sid) || i.name.eq_ignore_ascii_case(sid)))
    {
        return Some(inst);
    }
    let url_host = reqwest::Url::parse(url.trim())
        .ok()
        .and_then(|u| u.host_str().map(|h| h.to_ascii_lowercase()));
    if let Some(host) = url_host {
        for inst in cfg.plugins.instances.iter().filter(|i| i.enabled) {
            if let Ok(base) = reqwest::Url::parse(inst.base_url.trim())
                && base
                    .host_str()
                    .is_some_and(|h| h.eq_ignore_ascii_case(&host))
            {
                return Some(inst);
            }
        }
    }
    None
}

enum FetchedTorrentPayload {
    Torrent { bytes: Vec<u8>, meta: TorrentMetadata },
    Magnet { url: String, info_hash: String },
}

fn build_pt_source_from_instance(
    inst: &PluginInstanceConfig,
    state_dir: &StdPath,
    global_proxy: &str,
) -> Option<PtSource> {
    let extra_str = |key: &str| -> String {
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
    };
    let extra_bool = |key: &str, def: bool| -> bool {
        inst.extra
            .get(key)
            .and_then(|v| v.as_bool())
            .unwrap_or(def)
    };
    let token = if !inst.token.trim().is_empty() {
        inst.token.clone()
    } else {
        let cookie = extra_str("cookie");
        if !cookie.is_empty() {
            cookie
        } else {
            extra_str("api_key")
        }
    };
    let proxy_url = {
        let p = extra_str("proxy_url");
        if !p.is_empty() {
            p
        } else {
            let p2 = extra_str("proxy");
            if !p2.is_empty() {
                p2
            } else {
                global_proxy.to_owned()
            }
        }
    };
    let id = if inst.id.trim().is_empty() {
        inst.name.trim().to_owned()
    } else {
        inst.id.trim().to_owned()
    };
    let cfg = PtSourceConfig {
        id: id.clone(),
        site_id: {
            let s = extra_str("site_id");
            if !s.is_empty() { s } else { id }
        },
        driver: extra_str("driver"),
        base_url: inst.base_url.clone(),
        api_url: extra_str("api_url"),
        token,
        passkey: extra_str("passkey"),
        rss_url: extra_str("rss_url"),
        feed_mode: extra_str("feed_mode"),
        auto_confirm_announcement: extra_bool("auto_confirm_announcement", true),
        user_agent: extra_str("user_agent"),
        proxy_url,
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state_dir.to_path_buf()),
        site_config_yaml: extra_str("site_config_yaml"),
    };
    PtSource::from_config(cfg).ok()
}

fn build_anime_source_from_instance(
    inst: &PluginInstanceConfig,
    global_proxy: &str,
) -> Option<AnimeRssSource> {
    let extra_str = |key: &str| -> String {
        inst.extra
            .get(key)
            .and_then(|v| v.as_str().map(str::to_owned))
            .unwrap_or_default()
            .trim()
            .to_owned()
    };
    let kind = inst.plugin_type.trim().to_ascii_lowercase();
    let site_hint = {
        let s = extra_str("site");
        if !s.is_empty() {
            s
        } else if matches!(kind.as_str(), "mikan" | "nyaa" | "dmhy") {
            kind
        } else {
            "mikan".to_owned()
        }
    };
    let proxy_url = {
        let p = extra_str("proxy_url");
        if !p.is_empty() { p } else { global_proxy.to_owned() }
    };
    AnimeRssSource::from_config(AnimeRssConfig {
        id: inst.id.clone(),
        site: AnimeSite::parse_str(&site_hint),
        base_url: inst.base_url.clone(),
        custom_rss_url: extra_str("custom_rss_url"),
        proxy_url,
        insecure_tls: inst.insecure_tls,
        ..Default::default()
    })
    .ok()
}

async fn fetch_torrent_payload_bytes(
    state: &AppState,
    source_id: &str,
    external_id: &str,
    download_url: &str,
) -> hexgate_core::Result<FetchedTorrentPayload> {
    let trimmed = download_url.trim();
    if trimmed.to_ascii_lowercase().starts_with("magnet:?") {
        return Ok(FetchedTorrentPayload::Magnet {
            info_hash: extract_magnet_info_hash(trimmed).unwrap_or_default(),
            url: trimmed.to_owned(),
        });
    }

    let cfg = state.config_snapshot();
    let global_proxy = cfg.system.proxy.trim().to_owned();
    let state_dir = state.data_dir().join("plugins").join("state");

    // 1. Prefer authoritative plugin-level fetch (handles M-Team API, site cookies, announcement confirm)
    if let Some(inst) = find_plugin_instance_for_source(&cfg, source_id, trimmed) {
        let kind = inst.plugin_type.trim().to_ascii_lowercase();
        if matches!(kind.as_str(), "pt" | "torznab")
            && let Some(pt) = build_pt_source_from_instance(inst, &state_dir, &global_proxy)
        {
            let payload = pt.fetch_torrent_payload(trimmed, external_id).await?;
            if payload.kind.eq_ignore_ascii_case("magnet") || !payload.magnet.trim().is_empty() {
                let mag = if !payload.magnet.trim().is_empty() {
                    payload.magnet
                } else {
                    payload.url
                };
                return Ok(FetchedTorrentPayload::Magnet {
                    info_hash: if !payload.info_hash.trim().is_empty() {
                        payload.info_hash
                    } else {
                        extract_magnet_info_hash(&mag).unwrap_or_default()
                    },
                    url: mag,
                });
            }
            if let Some(bytes) = decode_base64_std(&payload.payload_b64) {
                let meta = parse_torrent_metadata(&bytes)?;
                return Ok(FetchedTorrentPayload::Torrent { bytes, meta });
            }
            return Err(HexError::Parse("PT 插件返回的种子 Base64 载荷无效".into()));
        }
        if matches!(kind.as_str(), "anime" | "rss" | "mikan" | "nyaa" | "dmhy")
            && let Some(anime) = build_anime_source_from_instance(inst, &global_proxy)
        {
            let payload = anime.fetch_torrent_payload(trimmed).await?;
            if payload.kind.eq_ignore_ascii_case("magnet") || !payload.magnet.trim().is_empty() {
                let mag = if !payload.magnet.trim().is_empty() {
                    payload.magnet
                } else {
                    payload.url
                };
                return Ok(FetchedTorrentPayload::Magnet {
                    info_hash: if !payload.info_hash.trim().is_empty() {
                        payload.info_hash
                    } else {
                        extract_magnet_info_hash(&mag).unwrap_or_default()
                    },
                    url: mag,
                });
            }
            if let Some(bytes) = decode_base64_std(&payload.payload_b64) {
                let meta = parse_torrent_metadata(&bytes)?;
                return Ok(FetchedTorrentPayload::Torrent { bytes, meta });
            }
        }
    }

    // 2. Generic HTTP(S) .torrent binary fetch (honoring system proxy, 3xx -> magnet:?, 8 MiB cap)
    let parsed_url = reqwest::Url::parse(trimmed)
        .map_err(|_| HexError::InvalidInput("无效的种子下载 URL".into()))?;
    if !matches!(parsed_url.scheme(), "http" | "https") {
        return Err(HexError::InvalidInput("仅支持 http/https 协议的种子链接".into()));
    }

    let mut builder = reqwest::Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .timeout(std::time::Duration::from_secs(20));
    if !global_proxy.is_empty()
        && !matches!(
            global_proxy.to_ascii_lowercase().as_str(),
            "direct" | "none" | "off"
        )
        && let Ok(proxy) = reqwest::Proxy::all(&global_proxy)
    {
        builder = builder.proxy(proxy);
    }
    let client = builder
        .build()
        .map_err(|e| HexError::Network(format!("构建下载种子 HTTP 客户端失败: {e}")))?;

    let mut cur_url = trimmed.to_owned();
    for hop in 0..=8 {
        let resp = client
            .get(&cur_url)
            .header("User-Agent", "Hexgate/1.0")
            .send()
            .await
            .map_err(|e| HexError::Network(format!("下载种子文件失败: {e}")))?;
        let status = resp.status().as_u16();
        if (300..400).contains(&status) {
            let loc = resp
                .headers()
                .get("location")
                .and_then(|v| v.to_str().ok())
                .unwrap_or("")
                .trim();
            if loc.to_ascii_lowercase().starts_with("magnet:?") {
                return Ok(FetchedTorrentPayload::Magnet {
                    info_hash: extract_magnet_info_hash(loc).unwrap_or_default(),
                    url: loc.to_owned(),
                });
            }
            if hop >= 8 || loc.is_empty() {
                return Err(HexError::upstream(format!(
                    "下载种子重定向过多或缺少 Location (HTTP {status})"
                )));
            }
            cur_url = reqwest::Url::parse(&cur_url)
                .and_then(|b| b.join(loc))
                .map(|u| u.to_string())
                .unwrap_or_else(|_| loc.to_owned());
            continue;
        }
        if status == 401 || status == 403 {
            return Err(HexError::Auth(format!("站点拒绝下载种子: HTTP {status}")));
        }
        if status == 429 {
            return Err(HexError::RateLimited("下载种子触发站点限流: HTTP 429".into()));
        }
        if status >= 400 {
            return Err(HexError::upstream(format!("下载种子失败: HTTP {status}")));
        }
        let raw = resp
            .bytes()
            .await
            .map_err(|e| HexError::Network(format!("读取种子响应体失败: {e}")))?;
        if raw.len() > MAX_TORRENT_FETCH_BYTES {
            return Err(HexError::InvalidInput("种子文件超过 8 MiB 安全上限".into()));
        }
        let bytes = raw.to_vec();
        let meta = parse_torrent_metadata(&bytes)?;
        return Ok(FetchedTorrentPayload::Torrent { bytes, meta });
    }
    Err(HexError::upstream("下载种子失败：重定向未收敛"))
}

struct RouteShareListFetcher {
    state: AppState,
}

impl ShareListFetcher for RouteShareListFetcher {
    fn list_share_files<'life0, 'life1, 'life2, 'life3, 'async_trait>(
        &'life0 self,
        storage_id: &'life1 str,
        share_url: &'life2 str,
        receive_code: &'life3 str,
    ) -> Pin<Box<dyn Future<Output = hexgate_core::Result<ShareListFetchStatus>> + Send + 'async_trait>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        'life2: 'async_trait,
        'life3: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let storage_id = storage_id.to_owned();
        let share_url = share_url.to_owned();
        let receive_code = receive_code.to_owned();
        Box::pin(async move {
            let Some(share_code) = extract_115_share_code(&share_url) else {
                return Ok(ShareListFetchStatus::TransientError(format!(
                    "unsupported share url: {share_url}"
                )));
            };
            let drv115 = (!storage_id.trim().is_empty())
                .then(|| state.pool115.driver_by_name(storage_id.trim()))
                .flatten()
                .or_else(|| state.pool115.primary_driver());
            let files_res = if let Some(d115) = drv115 {
                d115.list_share_files_recursive(&share_code, &receive_code, 4)
                    .await
            } else if let Some(drv) = state
                .drivers
                .get(storage_id.trim())
                .or_else(|| state.drivers.default_115())
            {
                drv.list_share_files(&share_code, &receive_code, "0").await
            } else {
                return Ok(ShareListFetchStatus::TransientError(
                    "no storage driver available for pinned share".into(),
                ));
            };

            match files_res {
                Ok(files) => {
                    let entries = files
                        .into_iter()
                        .map(|f| ShareFileEntry {
                            id: f.id,
                            name: f.name,
                            path: f.path,
                            size: f.size,
                            is_dir: f.is_dir,
                        })
                        .collect();
                    Ok(ShareListFetchStatus::Ok {
                        title: String::new(),
                        entries,
                    })
                }
                Err(e) => {
                    let msg = e.to_string();
                    let lower = msg.to_ascii_lowercase();
                    if lower.contains("expired") || msg.contains("过期") || msg.contains("取消") {
                        Ok(ShareListFetchStatus::Expired)
                    } else if lower.contains("forbid") || lower.contains("violat") || msg.contains("违规") {
                        Ok(ShareListFetchStatus::Banned)
                    } else {
                        Ok(ShareListFetchStatus::TransientError(msg))
                    }
                }
            }
        })
    }
}

struct RouteShareTransferBackend {
    state: AppState,
}

impl ShareTransferBackend for RouteShareTransferBackend {
    fn transfer_share<'life0, 'life1, 'async_trait>(
        &'life0 self,
        req: &'life1 ShareTransferRequest,
    ) -> Pin<Box<dyn Future<Output = hexgate_core::Result<ShareTransferOutcome>> + Send + 'async_trait>>
    where
        'life0: 'async_trait,
        'life1: 'async_trait,
        Self: 'async_trait,
    {
        let state = self.state.clone();
        let req = req.clone();
        Box::pin(async move {
            let share_code = extract_115_share_code(&req.share_url).ok_or_else(|| {
                HexError::InvalidInput(format!("invalid 115 share url: {}", req.share_url))
            })?;
            let cfg = state.config_snapshot();
            let save_path = resolve_effective_inbox_path(&cfg, "");
            let driver = state
                .drivers
                .get(req.storage_id.trim())
                .or_else(|| {
                    state
                        .pool115
                        .driver_by_name(req.storage_id.trim())
                        .map(|d| d as Arc<dyn StorageDriver>)
                })
                .or_else(|| state.drivers.default_115())
                .ok_or_else(|| HexError::NotFound("no storage driver available".into()))?;
            let dir_id = ensure_cloud_dir_chain(driver.as_ref(), &save_path).await?;
            let file_ids_opt = (!req.file_ids.is_empty()).then_some(req.file_ids.as_slice());
            driver
                .receive_share_selective(&share_code, &req.receive_code, &dir_id, file_ids_opt)
                .await?;

            let (org_idx, org_task_opt) = find_matching_cloud_organizer_task(&cfg, &save_path);
            let strm_indexes: Vec<i64> = matching_strm_tasks_for_org(
                &cfg,
                org_task_opt.as_ref(),
                req.storage_id.trim(),
                &[],
            )
            .into_iter()
            .map(|(i, _)| i as i64)
            .collect();

            let snap = ShareTransferSnapshotRow {
                share_code: share_code.clone(),
                receive_code: req.receive_code.clone(),
                save_path: save_path.clone(),
                task_index: org_idx,
                top_level_json: serde_json::to_string(&req.file_names)
                    .unwrap_or_else(|_| "[]".into()),
                files_json: "[]".into(),
                status: "pending".into(),
                ..Default::default()
            };
            let snapshot_id = state.store.create_share_transfer_snapshot(&snap).await?;

            let job_id = state
                .store
                .create_media_pipeline_job(&MediaPipelineJobRow {
                    id: 0,
                    correlation_id: format!(
                        "pinned-{}-{}-{}",
                        req.subscription_id,
                        share_code,
                        Uuid::now_v7().simple()
                    ),
                    identity_mode: if req.tmdb_id > 0 { "locked" } else { "infer" }.into(),
                    origin: "subscription".into(),
                    subscription_id: req.subscription_id,
                    media_request_id: 0,
                    media_type: req.media_type.clone(),
                    tmdb_id: req.tmdb_id,
                    canonical_title: req.canonical_title.clone(),
                    original_title: req.canonical_title.clone(),
                    media_year: 0,
                    season_number: None,
                    start_episode_number: 0,
                    total_episode_count: req.file_ids.len().max(1) as i64,
                    organizer_task_index: org_idx,
                    strm_task_indexes_json: serde_json::to_string(&strm_indexes)
                        .unwrap_or_else(|_| "[]".into()),
                    auto_organize: true,
                    auto_generate_strm: true,
                    overwrite_existing: false,
                    snapshot_id,
                    stage: "organize".into(),
                    status: "pending".into(),
                    error_code: String::new(),
                    error_message: String::new(),
                    attempts: 0,
                    last_attempt_at: None,
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await?;

            Ok(ShareTransferOutcome {
                remote_path: save_path,
                pipeline_job_id: Some(job_id),
                transferred_files: req.file_ids.len(),
            })
        })
    }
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

    let mut tmdb_err: Option<String> = None;
    if let Some(tmdb) = state.shared_tmdb_client() {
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
    let douban = state.shared_douban_client();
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
    let Some(tmdb) = state.shared_tmdb_client() else {
        return api_err(StatusCode::SERVICE_UNAVAILABLE, "TMDB API key is not configured");
    };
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
    let Some(tmdb) = state.shared_tmdb_client() else {
        return api_ok(json!({ "results": [], "data": [], "configured": false }));
    };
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
    let mut engine = OrganizerEngine::new(state.store.clone(), state.events.clone(), cfg.organizer)
        .with_policies(cfg.movie, cfg.tv)
        .with_douban_client(state.shared_douban_client());
    if let Some(tmdb) = state.shared_tmdb_client() {
        engine = engine.with_tmdb_client(tmdb);
    }
    engine
}

fn build_local_organizer(state: &AppState) -> LocalOrganizer {
    let tmdb = state
        .shared_tmdb_client()
        .unwrap_or_else(|| Arc::new(state.tmdb_client()));
    LocalOrganizer::new(
        state.store.clone(),
        state.events.clone(),
        tmdb,
        state.shared_douban_client(),
    )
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
    let cancel_flag = state.start_organizer_cancel_token(index);
    tokio::spawn(async move {
        if task.task_type.trim().eq_ignore_ascii_case("local") {
            let local_org = build_local_organizer(&st);
            let local_opts = LocalOrganizerOptions {
                cancel: Some(cancel_flag.clone()),
                ..Default::default()
            };
            match local_org
                .run_task(index, &task, &cfg.movie, &cfg.tv, None, &local_opts)
                .await
            {
                Ok(rep) => {
                    if rep.cancelled {
                        handle.mark_cancelled("本地整理任务已取消");
                    } else {
                        handle.complete(format!(
                            "本地整理完成：成功 {}，跳过 {}，失败 {}",
                            rep.succeeded, rep.skipped, rep.failed
                        ));
                    }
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
                st.finish_organizer_cancel_token(index);
                return;
            };
            let engine = build_organizer_engine(&st);
            let opts = OrganizeRunOptions {
                task_index: index as i64,
                task_config: Some(task.clone()),
                movie_policy: Some(cfg.movie.clone()),
                tv_policy: Some(cfg.tv.clone()),
                min_video_size_mb: task.min_video_size_mb,
                cancel: Some(cancel_flag.clone()),
                ..Default::default()
            };
            match engine
                .organize_with_options(driver, &task_label_bg, &task.source_path, task.dry_run, opts)
                .await
            {
                Ok(rep) => {
                    if rep.cancelled {
                        handle.mark_cancelled("云端整理任务已取消");
                    } else {
                        handle.complete(format!(
                            "云端整理完成：成功 {}，待复核 {}，失败 {}",
                            rep.succeeded, rep.needs_review, rep.failed
                        ));
                    }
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
        st.finish_organizer_cancel_token(index);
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
    let mut cancelled = state.runtime_tasks.cancel_kind(TaskKind::Organize);
    let active_indices: Vec<usize> = state
        .organizer_cancels
        .iter()
        .map(|e| *e.key())
        .collect();
    for idx in active_indices {
        if state.cancel_organizer_task(idx) && cancelled == 0 {
            cancelled = 1;
        }
    }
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
    let rt_hit = state.runtime_tasks.cancel(&task_id);
    let tok_hit = state.cancel_organizer_task(index);
    if !rt_hit && !tok_hit {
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

    let local_org = build_local_organizer(&state);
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
    let Some(client) = state.shared_tmdb_client() else {
        return api_ok(json!({ "configured": false, "results": [], "match": null }));
    };
    match client.search_results(&q.media_type, &q.query, q.year).await {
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

fn is_local_organizer_record(
    req_storage: &str,
    task_cfg: Option<&OrganizerTaskConfig>,
    orig: &hexgate_db::OrganizerRecordRow,
) -> bool {
    if req_storage.trim().eq_ignore_ascii_case("local") {
        return true;
    }
    if task_cfg.is_some_and(|t| t.task_type.trim().eq_ignore_ascii_case("local")) {
        return true;
    }
    if orig.remote_file_id.trim().is_empty() && orig.pick_code.trim().is_empty() {
        for cand in [
            orig.current_path.trim(),
            orig.target_path.trim(),
            orig.original_path.trim(),
        ] {
            if !cand.is_empty() && StdPath::new(cand).exists() {
                return true;
            }
        }
    }
    false
}

async fn remove_old_strm_files_for_path(
    state: &AppState,
    cfg: &HexgateConfig,
    driver_name: &str,
    old_path: &str,
) -> Vec<String> {
    let trimmed = old_path.trim();
    if trimmed.is_empty() {
        return Vec::new();
    }
    let norm_old = normalize_cloud_path(trimmed);
    let no_leading = norm_old.trim_start_matches('/');
    let mut removed = Vec::new();
    let mut seen = HashSet::new();

    for strm_task in &cfg.strm.tasks {
        if !driver_name.trim().is_empty()
            && !strm_task.storage_name.trim().is_empty()
            && !strm_task
                .storage_name
                .trim()
                .eq_ignore_ascii_case(driver_name.trim())
        {
            continue;
        }
        let out_dir = if !strm_task.output_dir.trim().is_empty() {
            strm_task.output_dir.trim()
        } else if !cfg.strm.output_dir.trim().is_empty() {
            cfg.strm.output_dir.trim()
        } else {
            continue;
        };
        let output_root = PathBuf::from(out_dir);
        let task_root = normalize_cloud_path(&strm_task.path);
        if let Ok(Some((_, local_p))) = resolve_strm_output_path(
            &output_root,
            &norm_old,
            &task_root,
            strm_task.strip_prefix,
        ) {
            let s = local_p.to_string_lossy().into_owned();
            if seen.insert(s.clone()) && tokio::fs::remove_file(&local_p).await.is_ok() {
                removed.push(s);
            }
        }
    }

    let _ = state.store.delete_path_pickcode_by_path(&norm_old).await;
    if no_leading != norm_old {
        let _ = state.store.delete_path_pickcode_by_path(no_leading).await;
    }
    let _ = state
        .store
        .delete_remote_file_by_path(driver_name, &norm_old)
        .await;
    if no_leading != norm_old {
        let _ = state
            .store
            .delete_remote_file_by_path(driver_name, no_leading)
            .await;
    }
    removed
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
    let is_local = is_local_organizer_record(&req.storage, task_cfg.as_ref(), &orig);

    let storage_name = if is_local {
        "local".to_owned()
    } else if !req.storage.trim().is_empty() {
        req.storage.trim().to_owned()
    } else if let Some(ref tc) = task_cfg
        && !tc.driver_name.trim().is_empty()
    {
        tc.driver_name.trim().to_owned()
    } else {
        "115".to_owned()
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

    let (result, cloud_driver_opt) = if is_local {
        let local_task = task_cfg.clone().unwrap_or_else(|| {
            let fallback_parent = [
                orig.current_path.trim(),
                orig.target_path.trim(),
                orig.original_path.trim(),
            ]
            .into_iter()
            .find(|p| !p.is_empty())
            .and_then(|p| StdPath::new(p).parent())
            .map(|p| p.to_string_lossy().into_owned())
            .unwrap_or_default();
            OrganizerTaskConfig {
                name: if orig.task_name.trim().is_empty() {
                    "local".into()
                } else {
                    orig.task_name.clone()
                },
                task_type: "local".into(),
                local_mode: "move".into(),
                movie_dest_path: if !cfg.organizer.movie_target_dir.trim().is_empty() {
                    cfg.organizer.movie_target_dir.clone()
                } else {
                    fallback_parent.clone()
                },
                tv_dest_path: if !cfg.organizer.tv_target_dir.trim().is_empty() {
                    cfg.organizer.tv_target_dir.clone()
                } else {
                    fallback_parent
                },
                ..Default::default()
            }
        });
        let local_org = build_local_organizer(&state);
        match local_org
            .reorganize_local_record(id, &local_task, &cfg.movie, &cfg.tv, &manual_req)
            .await
        {
            Ok(r) => (r, None),
            Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
        }
    } else {
        let Some(driver) = state
            .drivers
            .get(&storage_name)
            .or_else(|| {
                state
                    .pool115
                    .driver_by_name(&storage_name)
                    .map(|d| d as Arc<dyn StorageDriver>)
            })
            .or_else(|| state.drivers.default_115())
        else {
            return api_err(
                StatusCode::NOT_FOUND,
                format!("storage not found: {storage_name}"),
            );
        };
        let engine = build_organizer_engine(&state);
        match engine
            .reorganize_record_with_request(driver.clone(), id, &manual_req)
            .await
        {
            Ok(r) => (r, Some(driver)),
            Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
        }
    };

    // Downstream linkage:
    // 1. Update subscription wanted item paths & pipeline status
    let old_path = result.old_path.clone();
    let new_path = result.new_path.clone();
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
        .execute(state.store.pool())
        .await;
    }
    if orig.pipeline_job_id > 0 {
        let _ = state
            .store
            .update_media_pipeline_job_state(
                orig.pipeline_job_id,
                "completed",
                "succeeded",
                "",
                false,
            )
            .await;
    }

    // 2. Delete old .strm file(s) corresponding to old_path & clean stale caches
    let removed_strm_paths = if !old_path.is_empty() && old_path != new_path {
        remove_old_strm_files_for_path(&state, &cfg, &storage_name, &old_path).await
    } else {
        Vec::new()
    };

    // 3. Trigger targeted incremental STRM for new_path (cloud) with system_host
    let mut added_strm_paths = Vec::new();
    if !new_path.is_empty() {
        if is_local {
            added_strm_paths.push(new_path.clone());
        } else if let Some(drv) = cloud_driver_opt {
            let matching_strm = matching_strm_tasks_for_org(
                &cfg,
                task_cfg.as_ref(),
                &storage_name,
                std::slice::from_ref(&new_path),
            );
            let mut seen_added = HashSet::new();
            for (strm_idx, strm_task) in matching_strm {
                let strm_drv = if !strm_task.storage_name.trim().is_empty() {
                    state
                        .drivers
                        .get(strm_task.storage_name.trim())
                        .or_else(|| {
                            state
                                .pool115
                                .driver_by_name(strm_task.storage_name.trim())
                                .map(|d| d as Arc<dyn StorageDriver>)
                        })
                        .unwrap_or_else(|| drv.clone())
                } else {
                    drv.clone()
                };
                let scope = binding_scope_for_strm_task(strm_idx);
                let binding_gen = state
                    .store
                    .get_binding_generation(&scope)
                    .await
                    .unwrap_or(1);
                let opts = StrmRunOptions::default().with_system_host(cfg.system.host.clone());
                if let Ok(report) = state
                    .strm
                    .apply_targeted_paths_with_options(
                        strm_drv,
                        &cfg.strm,
                        &strm_task,
                        std::slice::from_ref(&new_path),
                        binding_gen,
                        opts,
                    )
                    .await
                {
                    let out_dir = if !strm_task.output_dir.trim().is_empty() {
                        strm_task.output_dir.trim()
                    } else if !cfg.strm.output_dir.trim().is_empty() {
                        cfg.strm.output_dir.trim()
                    } else {
                        "./data/strm"
                    };
                    let output_root = PathBuf::from(out_dir);
                    let task_root = normalize_cloud_path(&strm_task.path);
                    for obs in &report.observed_files {
                        if let Ok(Some((_, local_p))) = resolve_strm_output_path(
                            &output_root,
                            &obs.path,
                            &task_root,
                            strm_task.strip_prefix,
                        ) {
                            let s = local_p.to_string_lossy().into_owned();
                            if seen_added.insert(s.clone()) {
                                added_strm_paths.push(s);
                            }
                        }
                    }
                }
            }
        }
    }

    // 4. Notify Emby & Lux asynchronously + emit SSE
    let st_bg = state.clone();
    let emby_cfg = cfg.emby.clone();
    let lux_cfg = cfg.lux.clone();
    let added_bg = added_strm_paths.clone();
    let removed_bg = removed_strm_paths.clone();
    let old_bg = old_path.clone();
    let new_bg = new_path.clone();
    tokio::spawn(async move {
        if lux_cfg.enabled {
            let _ = st_bg.notifier.notify_lux(&lux_cfg, None).await;
        }
        let has_emby = (!emby_cfg.url.trim().is_empty() && !emby_cfg.api_key.trim().is_empty())
            || emby_cfg
                .additional_servers
                .iter()
                .any(|s| s.enabled && !s.url.trim().is_empty() && !s.api_key.trim().is_empty());
        if has_emby {
            let _ = if !added_bg.is_empty() || !removed_bg.is_empty() {
                st_bg
                    .notifier
                    .notify_emby_grouped(&emby_cfg, &added_bg, &removed_bg)
                    .await
            } else {
                st_bg.notifier.notify_emby(&emby_cfg).await
            };
        }
        st_bg.emit_topic_event(
            "strm",
            json!({
                "action": "reorganized",
                "record_id": id,
                "old_path": old_bg,
                "new_path": new_bg,
                "removed_strm": removed_bg.len(),
                "added_strm": added_bg.len(),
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
        Some(json!({
            "record_id": id,
            "old_path": result.old_path,
            "new_path": result.new_path,
            "local": is_local,
            "removed_strm_count": removed_strm_paths.len(),
            "added_strm_count": added_strm_paths.len(),
        })),
    );

    api_ok(json!({
        "ok": true,
        "message": "重新整理完成",
        "target_path": result.new_path,
        "removed_strm_paths": removed_strm_paths,
        "added_strm_paths": added_strm_paths,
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
    let tmdb_opt = state.shared_tmdb_client();
    plan_direct_targets(&input, tmdb_opt.as_deref())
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
        let detail = summarize_single_episode_plan(plan_key, &rows);
        return api_ok(detail);
    }

    let rows = match state.store.list_episode_plans(limit).await {
        Ok(r) => r,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let filtered: Vec<DownloadEpisodePlanRow> = rows
        .into_iter()
        .filter(|r| {
            q.subscription_id
                .filter(|&id| id > 0)
                .is_none_or(|sid| r.subscription_id == Some(sid))
        })
        .collect();
    let plans = summarize_episode_plan_rows(&filtered);
    let enriched_items = enrich_episode_plan_rows(&filtered);

    api_ok(json!({ "plans": plans, "items": enriched_items }))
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

async fn load_season_episodes_from_db(
    state: &AppState,
    media_type: &str,
    tmdb_id: i64,
) -> HashMap<i32, i32> {
    if tmdb_id <= 0 {
        return HashMap::new();
    }
    let kind = if media_type.trim().is_empty() {
        "tv"
    } else {
        media_type.trim()
    };
    let media_id_opt: Option<i64> = sqlx::query_scalar(
        "SELECT id FROM media_items WHERE LOWER(kind) = LOWER(?) AND tmdb_id = ? LIMIT 1",
    )
    .bind(kind)
    .bind(tmdb_id)
    .fetch_optional(state.store.pool())
    .await
    .ok()
    .flatten();
    let Some(media_id) = media_id_opt else {
        return HashMap::new();
    };
    let seasons = state
        .store
        .list_media_seasons(media_id)
        .await
        .unwrap_or_default();
    let mut map = HashMap::new();
    for s in seasons {
        if s.season_number > 0 && s.episode_count > 0 {
            map.insert(s.season_number as i32, s.episode_count as i32);
        }
    }
    map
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

    let mut season_episodes: HashMap<i32, i32> = req
        .season_episodes
        .into_iter()
        .map(|(k, v)| (k as i32, v as i32))
        .collect();
    if season_episodes.is_empty() && req.tmdb_id > 0 {
        season_episodes = load_season_episodes_from_db(&state, &req.media_type, req.tmdb_id).await;
    }

    let res = match build_download_episode_plan(&EpisodePlanBuildInput {
        plan_key: plan_key.clone(),
        subscription_id: req.subscription_id,
        attempt_id: req.attempt_id,
        pipeline_job_id: req.pipeline_job_id,
        tmdb_id: req.tmdb_id,
        media_type: req.media_type,
        media_title: req.media_title,
        season_hint: req.season_hint as i32,
        season_episodes,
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
        let saved: Vec<DownloadEpisodePlanRow> = sqlx::query_as(
            "SELECT * FROM download_episode_plans WHERE plan_key = ? ORDER BY file_index ASC, id ASC",
        )
        .bind(&plan_key)
        .fetch_all(state.store.pool())
        .await
        .unwrap_or_default();
        let detail = summarize_single_episode_plan(&plan_key, &saved);
        state.emit_topic_event(
            "downloads",
            json!({ "action": "episode_plan_saved", "plan_key": plan_key }),
        );
        return api_ok(json!({
            "plan_key": detail.plan_key,
            "media_type": res.media_type,
            "tmdb_id": res.tmdb_id,
            "media_title": res.media_title,
            "split_package_detected": detail.split_package_detected,
            "split_package_reasons": res.split_package_reasons,
            "split_package_reason": detail.split_package_reason,
            "total_files": detail.total_files,
            "selected_files": detail.selected_files,
            "completed_files": detail.completed_files,
            "total_count": detail.total_count,
            "selected_count": detail.selected_count,
            "items": detail.items,
            "item_metas": detail.item_metas,
            "persisted": true,
        }));
    }

    let enriched_items = res.to_enriched_items();
    api_ok(json!({
        "plan_key": res.plan_key,
        "media_type": res.media_type,
        "tmdb_id": res.tmdb_id,
        "media_title": res.media_title,
        "split_package_detected": res.split_package_detected,
        "split_package_reasons": res.split_package_reasons,
        "split_package_reason": res.split_package_reason,
        "total_files": res.total_files,
        "selected_files": res.selected_files,
        "completed_files": res.completed_files,
        "total_count": res.total_count,
        "selected_count": res.selected_count,
        "items": enriched_items,
        "item_metas": res.item_metas,
        "persisted": false,
    }))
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

    let rows: Vec<DownloadEpisodePlanRow> = sqlx::query_as(
        "SELECT * FROM download_episode_plans WHERE plan_key = ? ORDER BY file_index ASC, id ASC",
    )
    .bind(&plan_key)
    .fetch_all(state.store.pool())
    .await
    .unwrap_or_default();
    let detail = summarize_single_episode_plan(&plan_key, &rows);

    state.emit_topic_event(
        "downloads",
        json!({ "action": "episode_plan_updated", "plan_key": plan_key }),
    );
    api_ok(json!({
        "updated": updated_total,
        "plan_key": detail.plan_key,
        "items": detail.items,
        "item_metas": detail.item_metas,
        "meta": detail.item_metas,
        "total_files": detail.total_files,
        "selected_files": detail.selected_files,
        "completed_files": detail.completed_files,
        "total_count": detail.total_count,
        "selected_count": detail.selected_count,
        "split_package_detected": detail.split_package_detected,
        "split_package_reason": detail.split_package_reason,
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
    #[serde(default, alias = "input", alias = "url", alias = "link")]
    text: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    storage_id: String,
    #[serde(default, alias = "torrent_base64")]
    torrent_b64: String,
}

fn parse_ed2k_file_link(raw: &str) -> Option<(String, i64, String)> {
    let trimmed = raw.trim();
    let rest = trimmed
        .strip_prefix("ed2k://|file|")
        .or_else(|| trimmed.strip_prefix("ED2K://|file|"))
        .or_else(|| {
            let lower = trimmed.to_ascii_lowercase();
            lower
                .starts_with("ed2k://|file|")
                .then(|| &trimmed["ed2k://|file|".len()..])
        })?;
    let mut parts = rest.split('|');
    let raw_name = parts.next()?.trim();
    let size_str = parts.next()?.trim();
    let hash_str = parts.next()?.trim();
    let name = urlencoding::decode(raw_name)
        .map(|s| s.into_owned())
        .unwrap_or_else(|_| raw_name.to_owned());
    let size = size_str.parse::<i64>().unwrap_or(0).max(0);
    Some((name, size, hash_str.to_ascii_lowercase()))
}

fn extract_first_http_url(raw: &str) -> Option<String> {
    for tok in raw.split_whitespace() {
        let low = tok.to_ascii_lowercase();
        if low.starts_with("http://") || low.starts_with("https://") {
            return Some(tok.to_owned());
        }
    }
    None
}

async fn inspect_links(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<InspectLinkReq>,
) -> Response {
    let raw = req.text.trim();
    let has_torrent_b64 = !req.torrent_b64.trim().is_empty();
    if raw.is_empty() && !has_torrent_b64 {
        return api_err(
            StatusCode::BAD_REQUEST,
            "请输入磁力链接、ED2K、种子 URL 或 115 分享链接",
        );
    }

    let links = inspect_resource_links(raw);
    let primary = links.first();
    let kind = if has_torrent_b64 {
        "torrent_file"
    } else {
        match primary.map(|l| l.kind.as_str()) {
            Some("115_share") => "cloud_share",
            Some("magnet") => "magnet",
            Some("ed2k") => "ed2k",
            _ if extract_first_http_url(raw).is_some() => "torrent_url",
            _ => "unknown",
        }
    };
    let normalized_url = primary
        .map(|l| l.url.clone())
        .or_else(|| extract_first_http_url(raw))
        .unwrap_or_else(|| raw.to_owned());
    let receive_code = if !req.receive_code.trim().is_empty() {
        req.receive_code.trim().to_owned()
    } else {
        primary.map(|l| l.receive_code.clone()).unwrap_or_default()
    };

    let mut title = String::new();
    let mut info_hash = String::new();
    let mut total_size: i64 = 0;
    let mut tracker_count: usize = 0;
    let mut files: Vec<Value> = Vec::new();
    let mut warnings: Vec<String> = Vec::new();

    match kind {
        "cloud_share" => {
            let share_code = primary
                .map(|l| l.share_code.clone())
                .filter(|s| !s.is_empty())
                .or_else(|| extract_115_share_code(&normalized_url))
                .unwrap_or_default();
            if share_code.is_empty() {
                warnings.push("未能从链接中提取 115 分享码".into());
            } else {
                let drv115 = (!req.storage_id.trim().is_empty())
                    .then(|| state.pool115.driver_by_name(req.storage_id.trim()))
                    .flatten()
                    .or_else(|| state.pool115.primary_driver());
                let listed = if let Some(d115) = drv115 {
                    Some(d115.list_share_files_recursive(&share_code, &receive_code, 3).await)
                } else if let Some(drv) = state
                    .drivers
                    .get(req.storage_id.trim())
                    .or_else(|| state.drivers.default_115())
                {
                    Some(drv.list_share_files(&share_code, &receive_code, "0").await)
                } else {
                    warnings.push("尚未配置支持分享转存的 115 存储，暂无法在线预览文件列表".into());
                    None
                };

                if let Some(res) = listed {
                    match res {
                        Ok(entries) => {
                            let mut idx = 0i64;
                            for e in entries {
                                if e.is_dir {
                                    if title.is_empty() && !e.name.trim().is_empty() {
                                        title = e.name.trim().to_owned();
                                    }
                                    continue;
                                }
                                let p = if e.path.trim().is_empty() {
                                    e.name.trim().to_owned()
                                } else {
                                    e.path.trim().to_owned()
                                };
                                let name = e.name.trim().to_owned();
                                total_size += e.size.max(0);
                                files.push(json!({
                                    "index": idx,
                                    "id": e.id,
                                    "file_id": e.id,
                                    "name": name,
                                    "path": p,
                                    "size": e.size,
                                    "is_dir": false,
                                    "selected": true,
                                }));
                                idx += 1;
                            }
                            if title.is_empty()
                                && let Some(first_name) =
                                    files.first().and_then(|f| f.get("name")).and_then(Value::as_str)
                            {
                                title = first_name.to_owned();
                            }
                        }
                        Err(e) => {
                            warnings.push(format!("在线预览 115 分享文件失败: {e}"));
                        }
                    }
                }
            }
        }
        "torrent_file" => {
            let Some(bytes) = decode_base64_std(req.torrent_b64.trim()) else {
                return api_err(StatusCode::BAD_REQUEST, "种子 Base64 数据无效");
            };
            let meta = match parse_torrent_metadata(&bytes) {
                Ok(m) => m,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("解析种子元数据失败: {e}")),
            };
            title = meta.name.trim().to_owned();
            info_hash = meta.info_hash.to_ascii_lowercase();
            total_size = meta.total_size;
            tracker_count = meta.announce.len();
            for f in &meta.files {
                let leaf = StdPath::new(&f.path)
                    .file_name()
                    .and_then(|n| n.to_str())
                    .unwrap_or(&f.path);
                let fid = f.index.to_string();
                files.push(json!({
                    "index": f.index as i64,
                    "id": fid,
                    "file_id": fid,
                    "name": leaf,
                    "path": f.path,
                    "size": f.size,
                    "is_dir": false,
                    "selected": true,
                }));
            }
        }
        "torrent_url" => {
            match fetch_torrent_payload_bytes(&state, "", "", &normalized_url).await {
                Ok(FetchedTorrentPayload::Torrent { meta, .. }) => {
                    title = meta.name.trim().to_owned();
                    info_hash = meta.info_hash.to_ascii_lowercase();
                    total_size = meta.total_size;
                    tracker_count = meta.announce.len();
                    for f in &meta.files {
                        let leaf = StdPath::new(&f.path)
                            .file_name()
                            .and_then(|n| n.to_str())
                            .unwrap_or(&f.path);
                        let fid = f.index.to_string();
                        files.push(json!({
                            "index": f.index as i64,
                            "id": fid,
                            "file_id": fid,
                            "name": leaf,
                            "path": f.path,
                            "size": f.size,
                            "is_dir": false,
                            "selected": true,
                        }));
                    }
                }
                Ok(FetchedTorrentPayload::Magnet { url: mag, info_hash: ih }) => {
                    info_hash = ih;
                    if let Ok(u) = reqwest::Url::parse(&mag) {
                        for (k, v) in u.query_pairs() {
                            if k == "dn" && title.is_empty() {
                                title = v.into_owned();
                            } else if k == "xl" && total_size == 0 {
                                total_size = v.parse().unwrap_or(0);
                            } else if k == "tr" {
                                tracker_count += 1;
                            }
                        }
                    }
                    if !title.is_empty() {
                        files.push(json!({
                            "index": 0,
                            "id": info_hash,
                            "file_id": info_hash,
                            "name": title,
                            "path": title,
                            "size": total_size,
                            "is_dir": false,
                            "selected": true,
                        }));
                    }
                }
                Err(e) => {
                    let status = match e {
                        HexError::Parse(_) | HexError::InvalidInput(_) => StatusCode::BAD_REQUEST,
                        _ => StatusCode::BAD_GATEWAY,
                    };
                    return api_err(status, format!("拉取或解析种子失败: {e}"));
                }
            }
        }
        "ed2k" => {
            if let Some((ed_name, ed_size, ed_hash)) = parse_ed2k_file_link(&normalized_url) {
                title = ed_name.clone();
                total_size = ed_size;
                info_hash = ed_hash.clone();
                files.push(json!({
                    "index": 0,
                    "id": ed_hash,
                    "file_id": ed_hash,
                    "name": ed_name,
                    "path": ed_name,
                    "size": ed_size,
                    "is_dir": false,
                    "selected": true,
                }));
            } else {
                warnings.push("ED2K 链接未能解析出文件名与大小".into());
            }
        }
        "magnet" => {
            info_hash = extract_magnet_info_hash(&normalized_url).unwrap_or_default();
            if let Ok(u) = reqwest::Url::parse(&normalized_url) {
                for (k, v) in u.query_pairs() {
                    if k == "dn" && title.is_empty() {
                        title = v.into_owned();
                    } else if k == "xl" && total_size == 0 {
                        total_size = v.parse().unwrap_or(0);
                    } else if k == "tr" {
                        tracker_count += 1;
                    }
                }
            }
            if !title.is_empty() {
                files.push(json!({
                    "index": 0,
                    "id": info_hash,
                    "file_id": info_hash,
                    "name": title,
                    "path": title,
                    "size": total_size,
                    "is_dir": false,
                    "selected": true,
                }));
            }
        }
        _ => {}
    }

    let sample_name = if !title.trim().is_empty() {
        title.clone()
    } else {
        files
            .first()
            .and_then(|f| f.get("name"))
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_owned()
    };
    let mut parsed = parse_media_filename(&sample_name);
    let mut has_episode_files = parsed.season.is_some() || parsed.episode.is_some();
    let mut video_file_count = 0usize;
    for f in &files {
        let name = f.get("name").and_then(Value::as_str).unwrap_or("");
        if hexgate_organizer::is_video_file(name) {
            video_file_count += 1;
        }
        let fp = parse_media_filename(name);
        if parsed.title.trim().is_empty() && !fp.title.trim().is_empty() {
            parsed.title = fp.title;
        }
        if parsed.year.is_none() && fp.year.is_some() {
            parsed.year = fp.year;
        }
        if fp.season.is_some() || fp.episode.is_some() {
            has_episode_files = true;
            if parsed.season.is_none() && fp.season.is_some() {
                parsed.season = fp.season;
            }
            if parsed.episode.is_none() && fp.episode.is_some() {
                parsed.episode = fp.episode;
            }
            if parsed.resolution.is_empty() && !fp.resolution.is_empty() {
                parsed.resolution = fp.resolution;
            }
        }
    }
    let strong_tv = has_episode_files || video_file_count > 2;
    let mut parsed_media_type = if strong_tv { "tv" } else { "movie" }.to_owned();

    let mut tmdb_candidates = Vec::new();
    if let Some(tmdb) = state.shared_tmdb_client()
        && !parsed.title.trim().is_empty()
    {
        match tmdb
            .discover_search(&parsed_media_type, &parsed.title, parsed.year)
            .await
        {
            Ok(hits) => {
                tmdb_candidates = hits.into_iter().take(5).collect();
                if !strong_tv
                    && let Some(first) = tmdb_candidates.first()
                    && !first.kind.is_empty()
                {
                    parsed_media_type = first.kind.clone();
                }
            }
            Err(e) => warnings.push(format!("TMDB 识别预览暂不可用: {e}")),
        }
    }

    // Build 3-coordinate episode plan preview whenever files are present
    let mut episode_plan_val: Value = Value::Null;
    if !files.is_empty() {
        let plan_files: Vec<EpisodePlanFileInput> = files
            .iter()
            .enumerate()
            .map(|(i, f)| EpisodePlanFileInput {
                index: f.get("index").and_then(Value::as_i64).unwrap_or(i as i64),
                path: f
                    .get("path")
                    .and_then(Value::as_str)
                    .or_else(|| f.get("name").and_then(Value::as_str))
                    .unwrap_or("")
                    .to_owned(),
                size: f.get("size").and_then(Value::as_i64).unwrap_or(0),
            })
            .collect();
        let top_tmdb = tmdb_candidates
            .iter()
            .find(|c| c.kind.is_empty() || c.kind.eq_ignore_ascii_case(&parsed_media_type));
        let top_tmdb_id = top_tmdb.map(|c| c.tmdb_id).unwrap_or(0);
        let top_title = top_tmdb
            .map(|c| c.title.clone())
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| parsed.title.clone());
        let season_episodes = if top_tmdb_id > 0 {
            load_season_episodes_from_db(&state, &parsed_media_type, top_tmdb_id).await
        } else {
            HashMap::new()
        };
        let plan_key = format!(
            "link-preview:{}",
            if !info_hash.is_empty() {
                info_hash.clone()
            } else {
                Utc::now().timestamp_millis().to_string()
            }
        );
        if let Ok(plan) = build_download_episode_plan(&EpisodePlanBuildInput {
            plan_key,
            subscription_id: None,
            attempt_id: None,
            pipeline_job_id: None,
            tmdb_id: top_tmdb_id,
            media_type: parsed_media_type.clone(),
            media_title: top_title,
            season_hint: parsed.season.unwrap_or(0),
            season_episodes,
            library_season_offset: 0,
            library_episode_offset: 0,
            files: plan_files,
        }) {
            for (i, item) in plan.items.iter().enumerate() {
                if let Some(obj) = files.get_mut(i).and_then(Value::as_object_mut) {
                    obj.insert("selected".into(), json!(item.selected));
                }
            }
            let enriched = plan.to_enriched_items();
            episode_plan_val = json!({
                "plan_key": plan.plan_key,
                "media_type": plan.media_type,
                "tmdb_id": plan.tmdb_id,
                "media_title": plan.media_title,
                "split_package_detected": plan.split_package_detected,
                "split_package_reasons": plan.split_package_reasons,
                "split_package_reason": plan.split_package_reason,
                "total_files": plan.total_files,
                "selected_files": plan.selected_files,
                "completed_files": plan.completed_files,
                "total_count": plan.total_count,
                "selected_count": plan.selected_count,
                "items": enriched,
                "item_metas": plan.item_metas,
            });
        }
    }

    let available_downloaders: Vec<Value> = state
        .downloaders
        .iter()
        .map(|e| json!({ "id": e.key(), "name": e.key(), "type": e.value().kind() }))
        .collect();
    let has_115 = state.drivers.default_115().is_some() || state.pool115.primary_driver().is_some();
    let available_storages: Vec<Value> = state
        .drivers
        .list()
        .into_iter()
        .map(|d| {
            let is_115 = d.name == "115" || state.pool115.driver_by_name(&d.name).is_some();
            json!({
                "id": d.name,
                "name": d.name,
                "supports_share": is_115,
                "supports_offline": is_115,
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
            "available": (kind == "magnet" || kind == "torrent_url" || kind == "torrent_file") && !available_downloaders.is_empty(),
            "recommended": recommended_target == "downloader",
        }),
    ];

    let cfg = state.config.read();
    let default_save_path = resolve_effective_inbox_path(&cfg, "");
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
        "total_size": total_size,
        "tracker_count": tracker_count,
        "parsed_title": parsed.title,
        "parsed_year": parsed.year.unwrap_or(0),
        "parsed_season": parsed.season.unwrap_or(0),
        "parsed_episode": parsed.episode.unwrap_or(0),
        "parsed_media_type": parsed_media_type,
        "parsed_quality": parsed.resolution,
        "files": files,
        "tmdb_candidates": tmdb_candidates,
        "episode_plan": episode_plan_val,
        "targets": targets,
        "recommended_target": recommended_target,
        "default_downloader_id": default_dl,
        "default_storage_id": default_storage,
        "default_save_path": default_save_path,
        "available_downloaders": available_downloaders,
        "available_storages": available_storages,
        "warnings": warnings,
    }))
}

#[derive(Deserialize, Default, Clone)]
struct LinkSubmitMediaHint {
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    media_type: String,
    #[serde(default, alias = "canonical_title")]
    title: String,
    #[serde(default)]
    original_title: String,
    #[serde(default, alias = "media_year")]
    year: i64,
    #[serde(default, alias = "season")]
    season_number: Option<i64>,
}

#[derive(Deserialize)]
struct SubmitLinkReq {
    #[serde(default, alias = "url", alias = "input", alias = "link")]
    text: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    title: String,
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
    #[serde(default, alias = "selected_file_ids")]
    file_ids: Vec<String>,
    #[serde(default, alias = "selected_file_indices")]
    selected_files: Vec<Value>,
    #[serde(default)]
    media_hint: Option<LinkSubmitMediaHint>,
    // Flat top-level media hint aliases
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    media_type: String,
    #[serde(default, alias = "season_number")]
    season: Option<i64>,
    #[serde(default, alias = "media_year")]
    year: i64,
    #[serde(default)]
    create_subscription: bool,
    #[serde(default)]
    episode_plans: Vec<DownloadEpisodePlanRow>,
}

fn resolve_effective_media_hint(req: &SubmitLinkReq) -> LinkSubmitMediaHint {
    let mut hint = req.media_hint.clone().unwrap_or_default();
    if hint.tmdb_id <= 0 && req.tmdb_id > 0 {
        hint.tmdb_id = req.tmdb_id;
    }
    if hint.media_type.trim().is_empty() && !req.media_type.trim().is_empty() {
        hint.media_type = req.media_type.trim().to_ascii_lowercase();
    } else {
        hint.media_type = hint.media_type.trim().to_ascii_lowercase();
    }
    if hint.title.trim().is_empty() && !req.title.trim().is_empty() {
        hint.title = req.title.trim().to_owned();
    }
    if hint.original_title.trim().is_empty() {
        hint.original_title = hint.title.clone();
    }
    if hint.year <= 0 && req.year > 0 {
        hint.year = req.year;
    }
    if hint.season_number.is_none() && req.season.is_some() {
        hint.season_number = req.season;
    }
    hint
}

fn extract_selected_file_ids_and_indices(req: &SubmitLinkReq) -> (Vec<String>, Vec<usize>) {
    let mut file_ids: Vec<String> = req
        .file_ids
        .iter()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .collect();
    let mut file_indices: Vec<usize> = Vec::new();
    for v in &req.selected_files {
        if let Some(n) = v.as_u64() {
            file_indices.push(n as usize);
        } else if let Some(s) = v.as_str() {
            let trimmed = s.trim();
            if let Ok(idx) = trimmed.parse::<usize>() {
                file_indices.push(idx);
            }
            if !trimmed.is_empty() && !file_ids.contains(&trimmed.to_owned()) {
                file_ids.push(trimmed.to_owned());
            }
        }
    }
    (file_ids, file_indices)
}

struct LinkPipelineJobParams<'a> {
    storage: &'a str,
    save_path: &'a str,
    snapshot_id: i64,
    origin: &'a str,
    hint: &'a LinkSubmitMediaHint,
    stage: &'a str,
    status: &'a str,
    subscription_id: i64,
    episode_count: i64,
}

async fn create_link_submit_pipeline_job(
    state: &AppState,
    cfg: &HexgateConfig,
    params: LinkPipelineJobParams<'_>,
) -> Option<i64> {
    let (org_idx, org_task_opt) = find_matching_cloud_organizer_task(cfg, params.save_path);
    let strm_indexes: Vec<i64> =
        matching_strm_tasks_for_org(cfg, org_task_opt.as_ref(), params.storage, &[])
            .into_iter()
            .map(|(i, _)| i as i64)
            .collect();
    let auto_organize = cfg.organizer.share_transfer.auto_organize;
    let auto_generate_strm = cfg.organizer.share_transfer.auto_generate_strm
        || org_task_opt.is_some_and(|t| t.auto_generate_strm);

    state
        .store
        .create_media_pipeline_job(&MediaPipelineJobRow {
            id: 0,
            correlation_id: format!("link_{}", Uuid::now_v7().simple()),
            identity_mode: if params.hint.tmdb_id > 0 { "locked" } else { "infer" }.into(),
            origin: params.origin.to_owned(),
            subscription_id: params.subscription_id,
            media_request_id: 0,
            media_type: if params.hint.media_type == "movie" || params.hint.media_type == "tv" {
                params.hint.media_type.clone()
            } else {
                String::new()
            },
            tmdb_id: params.hint.tmdb_id,
            canonical_title: params.hint.title.clone(),
            original_title: params.hint.original_title.clone(),
            media_year: params.hint.year,
            season_number: params.hint.season_number.filter(|&s| s > 0),
            start_episode_number: 0,
            total_episode_count: params.episode_count.max(1),
            organizer_task_index: org_idx,
            strm_task_indexes_json: serde_json::to_string(&strm_indexes)
                .unwrap_or_else(|_| "[]".into()),
            auto_organize,
            auto_generate_strm,
            overwrite_existing: false,
            snapshot_id: params.snapshot_id,
            stage: params.stage.to_owned(),
            status: params.status.to_owned(),
            error_code: String::new(),
            error_message: String::new(),
            attempts: 0,
            last_attempt_at: None,
            created_at: String::new(),
            updated_at: String::new(),
        })
        .await
        .ok()
}

async fn submit_links(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SubmitLinkReq>,
) -> Response {
    let trimmed_input = req.text.trim();
    if trimmed_input.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "链接不能为空");
    }

    let cfg = state.config_snapshot();
    let hint = resolve_effective_media_hint(&req);
    let (selected_file_ids, selected_file_indices) = extract_selected_file_ids_and_indices(&req);
    let raw_text = if !req.receive_code.trim().is_empty() && !trimmed_input.contains("password=") {
        format!("{trimmed_input} 访问码: {}", req.receive_code.trim())
    } else {
        trimmed_input.to_owned()
    };

    let links = inspect_resource_links(&raw_text);
    let effective_target = {
        let t = req.target.trim().to_ascii_lowercase();
        if !t.is_empty() {
            t
        } else if links.iter().any(|l| l.kind == "115_share") {
            "share_transfer".to_owned()
        } else if links.iter().any(|l| l.kind == "ed2k") {
            "cloud_offline".to_owned()
        } else if extract_first_http_url(trimmed_input).is_some()
            && !state.downloaders.is_empty()
        {
            "downloader".to_owned()
        } else if links.iter().any(|l| l.kind == "magnet") {
            if state.drivers.default_115().is_some() {
                "cloud_offline".to_owned()
            } else {
                "downloader".to_owned()
            }
        } else {
            "share_transfer".to_owned()
        }
    };

    // Optional subscription creation before pipeline linkage
    let mut created_sub_id: i64 = 0;
    let mut sub_warning = String::new();
    if req.create_subscription && hint.tmdb_id > 0 {
        let sub_kind = if hint.media_type == "movie" { "movie" } else { "tv" };
        let seasons_eps = if sub_kind == "tv" {
            let s = hint.season_number.unwrap_or(1).max(1);
            vec![(s, 1)]
        } else {
            vec![]
        };
        let media_row = MediaItemRow {
            id: 0,
            kind: sub_kind.to_owned(),
            tmdb_id: hint.tmdb_id,
            imdb_id: String::new(),
            douban_id: String::new(),
            title: if hint.title.is_empty() {
                format!("TMDB #{}", hint.tmdb_id)
            } else {
                hint.title.clone()
            },
            original_title: hint.original_title.clone(),
            year: hint.year,
            status: String::new(),
            release_date: String::new(),
            poster_path: String::new(),
            backdrop_path: String::new(),
            created_at: String::new(),
            updated_at: String::new(),
        };
        let target_st = if req.storage.trim().is_empty() {
            "115"
        } else {
            req.storage.trim()
        };
        match state
            .subscription
            .subscribe_media(&media_row, &seasons_eps, target_st)
            .await
        {
            Ok(sid) => {
                created_sub_id = sid;
                let meta = build_identity_meta_for_media(&state, &media_row, None).await;
                let _ = state
                    .subscription
                    .save_subscription_identity_meta(sid, &meta)
                    .await;
            }
            Err(e) => sub_warning = format!("自动创建订阅失败: {e}"),
        }
    }

    let mut pipeline_job_id: i64 = 0;
    let task_ref: String;
    let mut info_hash = String::new();
    let effective_save_path = resolve_effective_inbox_path(&cfg, &req.target_dir);

    let (submitted, dispatch_msg) = match effective_target.as_str() {
        "downloader" => {
            let dl_id = if !req.downloader_id.trim().is_empty() {
                req.downloader_id.trim().to_owned()
            } else if !cfg.subscription.default_downloader_id.trim().is_empty() {
                cfg.subscription.default_downloader_id.trim().to_owned()
            } else {
                state
                    .downloaders
                    .iter()
                    .next()
                    .map(|e| e.key().clone())
                    .unwrap_or_default()
            };
            let Some(dl) = state.downloaders.get(&dl_id).map(|e| e.value().clone()) else {
                return api_err(StatusCode::BAD_REQUEST, "尚未配置并启用任何下载器");
            };
            let dl_url = links
                .iter()
                .find(|l| l.kind == "magnet")
                .map(|l| l.url.clone())
                .or_else(|| extract_first_http_url(trimmed_input))
                .unwrap_or_else(|| trimmed_input.to_owned());
            if dl_url.to_ascii_lowercase().starts_with("ed2k://") {
                return api_err(StatusCode::BAD_REQUEST, "BT 下载器不支持 ED2K 链接");
            }
            let opts = hexgate_sources::AddTorrentOptions {
                save_path: (!req.target_dir.trim().is_empty())
                    .then(|| req.target_dir.trim().to_owned()),
                tags: vec!["Hexgate".into(), "link-submit".into()],
                paused: req.paused || !selected_file_indices.is_empty(),
                ..Default::default()
            };

            let submit_res = if dl_url.to_ascii_lowercase().starts_with("magnet:?") {
                dl.add_url_with_options(&dl_url, &opts).await
            } else {
                match fetch_torrent_payload_bytes(&state, "", "", &dl_url).await {
                    Ok(FetchedTorrentPayload::Torrent { bytes, meta }) => {
                        info_hash = meta.info_hash.to_ascii_lowercase();
                        match dl.add_torrent_bytes(&bytes, &opts).await {
                            Ok(r) => Ok(r),
                            Err(HexError::Unsupported(_))
                                if !url_has_sensitive_credentials(&dl_url) =>
                            {
                                dl.add_url_with_options(&dl_url, &opts).await
                            }
                            Err(e) => Err(e),
                        }
                    }
                    Ok(FetchedTorrentPayload::Magnet { url: mag, info_hash: ih }) => {
                        info_hash = ih;
                        dl.add_url_with_options(&mag, &opts).await
                    }
                    Err(e) => {
                        return api_err(StatusCode::BAD_GATEWAY, format!("拉取种子文件失败: {e}"));
                    }
                }
            };

            match submit_res {
                Ok(res) => {
                    if !res.info_hash.trim().is_empty() {
                        info_hash = res.info_hash.trim().to_ascii_lowercase();
                    }
                    if !selected_file_indices.is_empty() && !info_hash.is_empty() {
                        let _ = dl
                            .set_file_selection(&info_hash, &selected_file_indices)
                            .await;
                        if !req.paused {
                            let _ = dl.resume(std::slice::from_ref(&info_hash)).await;
                        }
                    }
                    task_ref = format!(
                        "dl:{}",
                        if info_hash.is_empty() { &dl_id } else { &info_hash }
                    );
                    if hint.tmdb_id > 0 || !hint.title.is_empty() {
                        pipeline_job_id = create_link_submit_pipeline_job(
                            &state,
                            &cfg,
                            LinkPipelineJobParams {
                                storage: &req.storage,
                                save_path: &effective_save_path,
                                snapshot_id: 0,
                                origin: "link_submit",
                                hint: &hint,
                                stage: "ingest",
                                status: "queued",
                                subscription_id: created_sub_id,
                                episode_count: selected_file_indices.len().max(1) as i64,
                            },
                        )
                        .await
                        .unwrap_or(0);
                    }
                    (1usize, format!("已推送至下载器 {dl_id}"))
                }
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, format!("推送下载器失败: {e}")),
            }
        }
        "cloud_offline" => {
            let mut offline_urls: Vec<String> = Vec::new();
            let mut seen_offline: HashSet<String> = HashSet::new();
            for link in &links {
                if matches!(link.kind.as_str(), "magnet" | "ed2k") {
                    let u = link.url.trim().to_owned();
                    if url_has_sensitive_credentials(&u) {
                        return api_err(StatusCode::BAD_REQUEST, "私站 PT 资源禁止提交至 115 云端离线");
                    }
                    if !u.is_empty() && seen_offline.insert(u.clone()) {
                        offline_urls.push(u);
                    }
                }
            }
            if offline_urls.is_empty() {
                return api_err(StatusCode::BAD_REQUEST, "云端离线仅支持磁力链与 ED2K 链接");
            }
            let dir_id = match resolve_target_dir_id(&state, &req.storage, &effective_save_path).await
            {
                Ok(id) => id,
                Err(e) => {
                    return api_err(
                        StatusCode::BAD_GATEWAY,
                        format!("解析云端收件箱目录 {effective_save_path} 失败: {e}"),
                    );
                }
            };
            match state
                .services
                .filemanager
                .add_offline_batch(&req.storage, &offline_urls, &dir_id)
                .await
            {
                Ok(task_ids) => {
                    let tid = task_ids
                        .first()
                        .cloned()
                        .unwrap_or_else(|| "queued".into());
                    task_ref = format!("offline:{tid}");
                    pipeline_job_id = create_link_submit_pipeline_job(
                        &state,
                        &cfg,
                        LinkPipelineJobParams {
                            storage: &req.storage,
                            save_path: &effective_save_path,
                            snapshot_id: 0,
                            origin: "link_submit",
                            hint: &hint,
                            stage: "ingest",
                            status: "queued",
                            subscription_id: created_sub_id,
                            episode_count: offline_urls.len() as i64,
                        },
                    )
                    .await
                    .unwrap_or(0);
                    (
                        offline_urls.len(),
                        format!("已提交 {} 项至云端离线 ({effective_save_path})", offline_urls.len()),
                    )
                }
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, format!("提交云端离线失败: {e}")),
            }
        }
        "share_transfer" => {
            let share_links: Vec<_> = links
                .iter()
                .filter(|l| l.kind == "115_share")
                .collect();
            if share_links.is_empty() {
                return api_err(StatusCode::BAD_REQUEST, "未检测到有效的 115 分享链接");
            }
            let storage = if req.storage.trim().is_empty() {
                "115"
            } else {
                req.storage.trim()
            };
            let Some(driver) = state
                .drivers
                .get(storage)
                .or_else(|| {
                    state
                        .pool115
                        .driver_by_name(storage)
                        .map(|d| d as Arc<dyn StorageDriver>)
                })
                .or_else(|| state.drivers.default_115())
            else {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    format!("未找到支持分享转存的存储驱动: {storage}"),
                );
            };
            let dir_id = match ensure_cloud_dir_chain(driver.as_ref(), &effective_save_path).await {
                Ok(id) => id,
                Err(e) => {
                    return api_err(
                        StatusCode::BAD_GATEWAY,
                        format!("解析/创建收件箱目录 {effective_save_path} 失败: {e}"),
                    );
                }
            };

            let before_names: HashSet<String> = driver
                .list_dir(&dir_id)
                .await
                .unwrap_or_default()
                .into_iter()
                .map(|f| f.name)
                .collect();

            let mut transferred = 0usize;
            let mut errors = Vec::new();
            let mut seen_shares: HashSet<(String, String)> = HashSet::new();
            let mut last_share_code = String::new();
            let mut last_pwd = String::new();
            let file_ids_opt = (!selected_file_ids.is_empty()).then_some(selected_file_ids.as_slice());

            for link in share_links {
                let pwd = if !link.receive_code.is_empty() {
                    link.receive_code.clone()
                } else {
                    req.receive_code.trim().to_owned()
                };
                let key = (link.share_code.trim().to_owned(), pwd.clone());
                if !seen_shares.insert(key) {
                    continue;
                }
                match driver
                    .receive_share_selective(&link.share_code, &pwd, &dir_id, file_ids_opt)
                    .await
                {
                    Ok(()) => {
                        transferred += 1;
                        last_share_code = link.share_code.clone();
                        last_pwd = pwd;
                    }
                    Err(e) => errors.push(e.to_string()),
                }
            }

            if transferred == 0 {
                let err_msg = errors
                    .first()
                    .cloned()
                    .unwrap_or_else(|| "115 分享转存失败".into());
                let lower = err_msg.to_ascii_lowercase();
                let status = if lower.contains("expired")
                    || err_msg.contains("过期")
                    || err_msg.contains("取消")
                    || err_msg.contains("违规")
                {
                    StatusCode::BAD_REQUEST
                } else {
                    StatusCode::BAD_GATEWAY
                };
                return api_err(status, err_msg);
            }

            let after_names: Vec<String> = driver
                .list_dir(&dir_id)
                .await
                .unwrap_or_default()
                .into_iter()
                .map(|f| f.name)
                .filter(|n| !before_names.contains(n))
                .collect();
            let (org_idx, _) = find_matching_cloud_organizer_task(&cfg, &effective_save_path);
            let snapshot_id = state
                .store
                .create_share_transfer_snapshot(&ShareTransferSnapshotRow {
                    share_code: last_share_code,
                    receive_code: last_pwd,
                    save_path: effective_save_path.clone(),
                    task_index: org_idx,
                    top_level_json: serde_json::to_string(&after_names)
                        .unwrap_or_else(|_| "[]".into()),
                    files_json: "[]".into(),
                    status: "pending".into(),
                    ..Default::default()
                })
                .await
                .unwrap_or(0);

            let stage = if cfg.organizer.share_transfer.auto_organize {
                "organize"
            } else if cfg.organizer.share_transfer.auto_generate_strm {
                "strm"
            } else {
                "completed"
            };
            let status = if cfg.organizer.share_transfer.auto_organize
                || cfg.organizer.share_transfer.auto_generate_strm
            {
                "pending"
            } else {
                "done"
            };
            pipeline_job_id = create_link_submit_pipeline_job(
                &state,
                &cfg,
                LinkPipelineJobParams {
                    storage,
                    save_path: &effective_save_path,
                    snapshot_id,
                    origin: "link_submit",
                    hint: &hint,
                    stage,
                    status,
                    subscription_id: created_sub_id,
                    episode_count: selected_file_ids.len().max(transferred) as i64,
                },
            )
            .await
            .unwrap_or(0);
            task_ref = format!("share:{pipeline_job_id}");
            (
                transferred,
                format!("已转存 115 分享至 {effective_save_path}"),
            )
        }
        other => {
            return api_err(StatusCode::BAD_REQUEST, format!("不支持的投递目标: {other}"));
        }
    };

    // Persist optional 3-coordinate episode plans
    let mut plan_key = String::new();
    if !req.episode_plans.is_empty() {
        plan_key = if !task_ref.is_empty() {
            task_ref.clone()
        } else {
            format!("link:{}", Utc::now().timestamp_millis())
        };
        let _ = state.store.delete_episode_plan(&plan_key).await;
        for mut row in req.episode_plans {
            row.plan_key = plan_key.clone();
            if created_sub_id > 0 {
                row.subscription_id = Some(created_sub_id);
            }
            if pipeline_job_id > 0 {
                row.pipeline_job_id = Some(pipeline_job_id);
            }
            if row.tmdb_id <= 0 && hint.tmdb_id > 0 {
                row.tmdb_id = hint.tmdb_id;
            }
            if row.media_type.trim().is_empty() && !hint.media_type.is_empty() {
                row.media_type = hint.media_type.clone();
            }
            if row.media_title.trim().is_empty() && !hint.title.is_empty() {
                row.media_title = hint.title.clone();
            }
            let _ = state.store.upsert_episode_plan(&row).await;
        }
    }

    state.emit_topic_event(
        "downloads",
        json!({
            "action": "link_submitted",
            "target": effective_target,
            "pipeline_job_id": pipeline_job_id,
            "plan_key": plan_key,
        }),
    );

    api_ok(json!({
        "ok": true,
        "target": effective_target,
        "detected": links.len(),
        "submitted": submitted,
        "task_ref": task_ref,
        "info_hash": info_hash,
        "save_path": effective_save_path,
        "pipeline_job_id": pipeline_job_id,
        "subscription_id": created_sub_id,
        "plan_key": plan_key,
        "warning": sub_warning,
        "message": dispatch_msg,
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
        let plugin_type = src.kind();
        match src.search_rich(&query).await {
            Ok(resp) => {
                let count = resp.items.len();
                let latency_ms = start.elapsed().as_millis() as i64;
                for it in resp.items {
                    let is_pt = is_pt_source_or_url(plugin_type, &it.source_kind, &it.download_url);
                    let actions = if it.source_kind == "cloud_share"
                        || it.download_url.contains("115.com/s/")
                        || it.download_url.contains("115cdn.com/s/")
                        || it.download_url.contains("anxia.com/s/")
                    {
                        vec!["share_transfer", "share_preview", "copy_link"]
                    } else if is_pt || it.source_kind == "pt" || it.source_kind == "torrent" {
                        vec!["downloader_submit"]
                    } else {
                        vec!["cloud_offline", "downloader_submit", "copy_link"]
                    };
                    let fp = hexgate_sources::make_fingerprint(plugin_type, &it.download_url);
                    let (client_dl_url, payload_token) = sanitize_client_download_url(
                        &state,
                        plugin_type,
                        &it.source_kind,
                        &it.download_url,
                    );
                    let safe_detail_url = strip_sensitive_query_params(&it.detail_url);
                    items.push(json!({
                        "fingerprint": fp,
                        "source_instance_id": id,
                        "source_name": id,
                        "plugin_type": plugin_type,
                        "source_names": [id],
                        "external_id": it.external_id,
                        "source_kind": it.source_kind,
                        "provider": it.provider,
                        "category": it.category,
                        "title": it.title,
                        "subtitle": it.subtitle,
                        "detail_url": safe_detail_url,
                        "download_url": client_dl_url,
                        "payload_token": payload_token,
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
                    "plugin_type": plugin_type,
                    "count": count,
                    "latency_ms": latency_ms,
                    "warnings": resp.warnings,
                }));
            }
            Err(e) => {
                source_stats.push(json!({
                    "source_id": id,
                    "source_name": id,
                    "plugin_type": plugin_type,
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

    let mut all_items: Vec<Value> = Vec::new();
    let mut results = Vec::new();
    for (id, src) in sources {
        let plugin_type = src.kind();
        match src.fetch_feed(since_unix, limit).await {
            Ok(resp) => {
                let count = resp.items.len();
                for it in resp.items {
                    let (client_dl_url, payload_token) = sanitize_client_download_url(
                        &state,
                        plugin_type,
                        &it.source_kind,
                        &it.download_url,
                    );
                    let mut val = serde_json::to_value(&it).unwrap_or(Value::Null);
                    if let Some(obj) = val.as_object_mut() {
                        obj.insert("download_url".into(), json!(client_dl_url));
                        obj.insert("detail_url".into(), json!(strip_sensitive_query_params(&it.detail_url)));
                        if !payload_token.is_empty() {
                            obj.insert("payload_token".into(), json!(payload_token));
                        }
                        obj.insert("source_instance_id".into(), json!(id));
                        obj.insert("plugin_type".into(), json!(plugin_type));
                    }
                    all_items.push(val);
                }
                results.push(json!({
                    "source_id": id,
                    "kind": plugin_type,
                    "ok": true,
                    "count": count,
                    "warnings": resp.warnings,
                }));
            }
            Err(e) => {
                results.push(json!({
                    "source_id": id,
                    "kind": plugin_type,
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
    #[serde(default, alias = "url", alias = "download_url")]
    share_url: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    payload_token: String,
}

async fn preview_source_share(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SharePreviewReq>,
) -> Response {
    let resolved_url = match redeem_download_url_token(&state, &req.share_url, &req.payload_token) {
        Ok(u) => u,
        Err(msg) => return api_err(StatusCode::BAD_REQUEST, msg),
    };
    let share_url = resolved_url.trim();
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
    let drv115 = (!req.storage_id.trim().is_empty())
        .then(|| state.pool115.driver_by_name(req.storage_id.trim()))
        .flatten()
        .or_else(|| state.pool115.primary_driver());
    let listed = if let Some(d115) = drv115 {
        d115.list_share_files_recursive(&link.share_code, &pwd, 3)
            .await
    } else if let Some(drv) = state
        .drivers
        .get(req.storage_id.trim())
        .or_else(|| state.drivers.default_115())
    {
        drv.list_share_files(&link.share_code, &pwd, "0").await
    } else {
        return api_err(
            StatusCode::BAD_REQUEST,
            "未找到可用的 115 存储账号，请先在设置中配置",
        );
    };
    match listed {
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

#[derive(Deserialize, Default)]
struct SourceDispatchItem {
    #[serde(default)]
    source_instance_id: String,
    #[serde(default)]
    plugin_type: String,
    #[serde(default)]
    external_id: String,
    #[serde(default)]
    source_kind: String,
    #[serde(default)]
    provider: String,
    #[serde(default, alias = "payload_url")]
    download_url: String,
    #[serde(default)]
    payload_token: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    sha1: String,
    #[serde(default)]
    ed2k: String,
    #[serde(default)]
    info_hash: String,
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
    file_ids: Vec<String>,
    #[serde(default)]
    file_names: Vec<String>,
    #[serde(default)]
    downloader_id: String,
    #[serde(default)]
    paused: bool,
    #[serde(default)]
    media_hint: Option<LinkSubmitMediaHint>,
}

fn is_authoritative_pt_dispatch(
    state: &AppState,
    item: &SourceDispatchItem,
    resolved_url: &str,
) -> bool {
    if is_pt_source_or_url(&item.plugin_type, &item.source_kind, resolved_url)
        || item.provider.trim().eq_ignore_ascii_case("pt")
    {
        return true;
    }
    let sid = item.source_instance_id.trim();
    if !sid.is_empty() {
        if let Some(src) = state.sources.get(sid)
            && matches!(src.value().kind().to_ascii_lowercase().as_str(), "pt" | "torznab")
        {
            return true;
        }
        let cfg = state.config.read();
        if cfg.plugins.instances.iter().any(|i| {
            (i.id.eq_ignore_ascii_case(sid) || i.name.eq_ignore_ascii_case(sid))
                && matches!(
                    i.plugin_type.trim().to_ascii_lowercase().as_str(),
                    "pt" | "torznab"
                )
        }) {
            return true;
        }
    }
    false
}

async fn dispatch_source_item(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SourceDispatchReq>,
) -> Response {
    let cfg = state.config_snapshot();
    let resolved_url = match redeem_download_url_token(
        &state,
        &req.item.download_url,
        &req.item.payload_token,
    ) {
        Ok(u) => u,
        Err(msg) => return api_err(StatusCode::BAD_REQUEST, msg),
    };
    let effective_save_path = resolve_effective_inbox_path(&cfg, &req.save_path);

    match req.action.trim().to_ascii_lowercase().as_str() {
        "share_transfer" => {
            let inspected = inspect_resource_links(&resolved_url);
            let Some(link) = inspected.iter().find(|l| l.kind == "115_share") else {
                return api_err(StatusCode::BAD_REQUEST, "分享链接无效");
            };
            let pwd = if !req.item.receive_code.trim().is_empty() {
                req.item.receive_code.trim().to_owned()
            } else {
                link.receive_code.clone()
            };
            let Some(driver) = state
                .drivers
                .get(req.storage_id.trim())
                .or_else(|| {
                    state
                        .pool115
                        .driver_by_name(req.storage_id.trim())
                        .map(|d| d as Arc<dyn StorageDriver>)
                })
                .or_else(|| state.drivers.default_115())
            else {
                return api_err(StatusCode::BAD_REQUEST, "未找到支持分享转存的 115 存储账号");
            };
            let dir_id = match ensure_cloud_dir_chain(driver.as_ref(), &effective_save_path).await {
                Ok(id) => id,
                Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            };
            let file_ids_opt = (!req.file_ids.is_empty()).then_some(req.file_ids.as_slice());
            if let Err(e) = driver
                .receive_share_selective(&link.share_code, &pwd, &dir_id, file_ids_opt)
                .await
            {
                return api_err(StatusCode::BAD_GATEWAY, e.to_string());
            }
            let (org_idx, _) = find_matching_cloud_organizer_task(&cfg, &effective_save_path);
            let snapshot_id = state
                .store
                .create_share_transfer_snapshot(&ShareTransferSnapshotRow {
                    share_code: link.share_code.clone(),
                    receive_code: pwd.clone(),
                    save_path: effective_save_path.clone(),
                    task_index: org_idx,
                    top_level_json: serde_json::to_string(&req.file_names)
                        .unwrap_or_else(|_| "[]".into()),
                    files_json: "[]".into(),
                    status: "pending".into(),
                    ..Default::default()
                })
                .await
                .unwrap_or(0);
            let hint = req.media_hint.unwrap_or_default();
            let pipeline_job_id = create_link_submit_pipeline_job(
                &state,
                &cfg,
                LinkPipelineJobParams {
                    storage: &req.storage_id,
                    save_path: &effective_save_path,
                    snapshot_id,
                    origin: "active_search",
                    hint: &hint,
                    stage: if cfg.organizer.share_transfer.auto_organize {
                        "organize"
                    } else {
                        "strm"
                    },
                    status: "pending",
                    subscription_id: 0,
                    episode_count: req.file_ids.len().max(1) as i64,
                },
            )
            .await
            .unwrap_or(0);
            api_ok(json!({
                "ok": true,
                "action": "share_transfer",
                "save_path": effective_save_path,
                "received_file_ids": req.file_ids,
                "pipeline_job_id": pipeline_job_id,
                "message": format!("115 分享转存已提交至 {effective_save_path}"),
            }))
        }
        "cloud_offline" => {
            if is_authoritative_pt_dispatch(&state, &req.item, &resolved_url) {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    "私站 PT 资源禁止使用 115 云端离线，请改用本地 BT 下载器",
                );
            }
            let effective_offline_url = if !resolved_url.trim().is_empty() {
                resolved_url.trim().to_owned()
            } else if !req.item.ed2k.trim().is_empty() {
                req.item.ed2k.trim().to_owned()
            } else if !req.item.info_hash.trim().is_empty() {
                format!("magnet:?xt=urn:btih:{}", req.item.info_hash.trim())
            } else {
                String::new()
            };
            if effective_offline_url.is_empty() {
                return api_err(StatusCode::BAD_REQUEST, "下载链接不能为空");
            }
            let dir_id =
                match resolve_target_dir_id(&state, &req.storage_id, &effective_save_path).await {
                    Ok(id) => id,
                    Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
                };
            match state
                .services
                .filemanager
                .add_offline_batch(&req.storage_id, &[effective_offline_url], &dir_id)
                .await
            {
                Ok(ids) => api_ok(json!({
                    "ok": true,
                    "action": "cloud_offline",
                    "task_ids": ids,
                    "task_id": ids.first().cloned().unwrap_or_default(),
                    "save_path": effective_save_path,
                    "message": "云端离线下载已提交",
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "downloader_submit" => {
            let dl_id = if !req.downloader_id.trim().is_empty() {
                req.downloader_id.trim().to_owned()
            } else if !cfg.subscription.default_downloader_id.trim().is_empty() {
                cfg.subscription.default_downloader_id.trim().to_owned()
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
            if resolved_url.to_ascii_lowercase().starts_with("ed2k://") {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    "ED2K 链接不支持推送 BT 下载器，请使用 115 云端离线",
                );
            }
            let opts = hexgate_sources::AddTorrentOptions {
                save_path: (!req.save_path.trim().is_empty())
                    .then(|| req.save_path.trim().to_owned()),
                tags: vec!["Hexgate".into()],
                paused: req.paused,
                ..Default::default()
            };

            let submit_res = if resolved_url.to_ascii_lowercase().starts_with("magnet:?") {
                dl.add_url_with_options(&resolved_url, &opts).await
            } else if !resolved_url.trim().is_empty() || !req.item.external_id.trim().is_empty() {
                match fetch_torrent_payload_bytes(
                    &state,
                    &req.item.source_instance_id,
                    &req.item.external_id,
                    &resolved_url,
                )
                .await
                {
                    Ok(FetchedTorrentPayload::Torrent { bytes, .. }) => {
                        match dl.add_torrent_bytes(&bytes, &opts).await {
                            Ok(r) => Ok(r),
                            Err(HexError::Unsupported(_))
                                if !is_authoritative_pt_dispatch(&state, &req.item, &resolved_url) =>
                            {
                                dl.add_url_with_options(&resolved_url, &opts).await
                            }
                            Err(e) => Err(e),
                        }
                    }
                    Ok(FetchedTorrentPayload::Magnet { url: mag, .. }) => {
                        dl.add_url_with_options(&mag, &opts).await
                    }
                    Err(e) => return api_err(StatusCode::BAD_GATEWAY, format!("拉取种子载荷失败: {e}")),
                }
            } else if !req.item.info_hash.trim().is_empty() {
                let mag = format!("magnet:?xt=urn:btih:{}", req.item.info_hash.trim());
                dl.add_url_with_options(&mag, &opts).await
            } else {
                return api_err(StatusCode::BAD_REQUEST, "缺少可用的下载链接或种子令牌");
            };

            match submit_res {
                Ok(res) => api_ok(json!({
                    "ok": true,
                    "action": "downloader_submit",
                    "downloader_id": dl_id,
                    "info_hash": res.info_hash,
                    "name": res.name,
                    "already_exists": res.already_exists,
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
                    Some(effective_save_path.as_str()),
                )
                .await
            {
                Ok(res) => api_ok(json!({
                    "ok": res.failed == 0,
                    "action": "hexpool_receive",
                    "save_path": effective_save_path,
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

fn infer_fallback_language(title: &str, original_title: &str) -> String {
    let probe = if !original_title.trim().is_empty() {
        original_title.trim()
    } else {
        title.trim()
    };
    if probe.is_empty() {
        return String::new();
    }
    let has_cjk = probe.chars().any(|c| ('\u{4E00}'..='\u{9FFF}').contains(&c));
    let has_kana = probe
        .chars()
        .any(|c| ('\u{3040}'..='\u{30FF}').contains(&c));
    let has_hangul = probe
        .chars()
        .any(|c| ('\u{AC00}'..='\u{D7AF}').contains(&c));
    if has_kana {
        "ja".to_owned()
    } else if has_hangul {
        "ko".to_owned()
    } else if has_cjk {
        "zh".to_owned()
    } else if probe.is_ascii() {
        "en".to_owned()
    } else {
        String::new()
    }
}

async fn build_identity_meta_for_media(
    state: &AppState,
    media: &MediaItemRow,
    details: Option<&hexgate_organizer::TmdbSubscriptionDetails>,
) -> MediaIdentityMeta {
    if let Some(det) = details {
        return MediaIdentityMeta::from_tmdb_subscription_details(det);
    }
    if media.tmdb_id > 0
        && let Some(tmdb) = state.shared_tmdb_client()
    {
        if let Ok(det) = tmdb
            .fetch_subscription_details(&media.kind, media.tmdb_id)
            .await
        {
            return MediaIdentityMeta::from_tmdb_subscription_details(&det);
        }
        if let Ok(Some(m)) = tmdb.get_by_id(&media.kind, media.tmdb_id).await {
            return MediaIdentityMeta::from_tmdb_match(&m, &[]);
        }
    }
    let inferred_lang = infer_fallback_language(&media.title, &media.original_title);
    let mut meta = MediaIdentityMeta::from_parts(
        media.tmdb_id,
        &media.imdb_id,
        &media.title,
        &media.original_title,
        (media.year > 0).then_some(media.year as i32),
        Vec::new(),
    );
    if !inferred_lang.is_empty() {
        meta = meta.with_language(inferred_lang);
    }
    meta
}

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
    let smart_override = state
        .store
        .get_user_preference("sub_smart_memory", &sub_id.to_string())
        .await
        .ok()
        .flatten()
        .and_then(|r| serde_json::from_str::<SmartPolicy>(&r.value_json).ok());
    let effective_smart_policy = match smart_override {
        Some(pol) => pol,
        None => {
            let mem = load_smart_memory(&state.store).await.unwrap_or_default();
            mem.defaults
        }
    };

    let in_scope_wanted: Vec<_> = wanted
        .iter()
        .filter(|w| w.in_scope && w.status != "skipped")
        .collect();
    let total_units = in_scope_wanted.len();
    let fulfilled_count = in_scope_wanted
        .iter()
        .filter(|w| w.status == "fulfilled")
        .count();
    let waiting_units = in_scope_wanted
        .iter()
        .filter(|w| matches!(w.status.as_str(), "waiting" | "awaiting_subtitles"))
        .count();
    let missing_units = in_scope_wanted
        .iter()
        .filter(|w| matches!(w.status.as_str(), "wanted" | "waiting" | "awaiting_subtitles"))
        .count();
    let selection_mode = if sub.selection_mode.trim().is_empty() {
        "smart".to_owned()
    } else {
        sub.selection_mode.clone()
    };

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
        map.insert("selection_mode".into(), json!(selection_mode));
        map.insert("smart_policy".into(), json!(effective_smart_policy));
        map.insert("media".into(), json!(media));
        map.insert("seasons".into(), json!(seasons));
        map.insert("wanted".into(), json!(wanted));
        map.insert("wanted_items".into(), json!(wanted));
        map.insert("wanted_count".into(), json!(total_units));
        map.insert("total_units".into(), json!(total_units));
        map.insert("fulfilled_count".into(), json!(fulfilled_count));
        map.insert("fulfilled_units".into(), json!(fulfilled_count));
        map.insert("waiting_units".into(), json!(waiting_units));
        map.insert("missing_units".into(), json!(missing_units));
        map.insert("pinned_shares".into(), json!(pinned_shares));
        map.insert("episode_hints".into(), json!(episode_hints));
        map.insert("pending_hints".into(), json!(episode_hints));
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
    let kind_norm = if req.kind.trim().eq_ignore_ascii_case("movie") {
        "movie"
    } else {
        "tv"
    };
    let details = if let Some(tmdb) = state.shared_tmdb_client() {
        tmdb.fetch_subscription_details(kind_norm, req.tmdb_id)
            .await
            .ok()
    } else {
        None
    };

    let mem = load_smart_memory(&state.store).await.unwrap_or_default();
    let mut smart_policy = mem.defaults;
    if smart_policy.watchable_languages.is_empty() {
        smart_policy.watchable_languages = if mem.watchable_languages.is_empty() {
            vec!["zh".into(), "en".into()]
        } else {
            mem.watchable_languages
        };
    }

    let rules = state
        .store
        .list_subscription_rule_sets()
        .await
        .unwrap_or_default();
    let decoded_rules: Vec<_> = rules
        .iter()
        .filter_map(|r| decode_rule_set_row(r).ok())
        .collect();

    let shadow_rows = state
        .store
        .list_emby_shadow_episodes_by_tmdb(req.tmdb_id, None)
        .await
        .unwrap_or_default();
    let mut emby_by_season: HashMap<i32, usize> = HashMap::new();
    let mut emby_movie_owned = false;
    for ep in &shadow_rows {
        if kind_norm == "movie" && ep.season_number == 0 && ep.episode_number == 0 {
            emby_movie_owned = true;
        } else if ep.episode_number > 0 {
            *emby_by_season.entry(ep.season_number as i32).or_insert(0) += 1;
        }
    }
    let emby_owned_total: usize = if kind_norm == "movie" {
        usize::from(emby_movie_owned)
    } else {
        emby_by_season.values().sum()
    };

    let today_str = Utc::now().format("%Y-%m-%d").to_string();
    let seasons_summary: Vec<Value> = details
        .as_ref()
        .map(|det| {
            det.seasons
                .iter()
                .map(|s| {
                    let aired_count = if !s.episodes.is_empty() {
                        s.episodes
                            .iter()
                            .filter(|ep| {
                                !ep.air_date.trim().is_empty()
                                    && ep.air_date.trim() <= today_str.as_str()
                            })
                            .count()
                    } else if !s.air_date.trim().is_empty()
                        && s.air_date.trim() <= today_str.as_str()
                    {
                        s.episode_count.max(0) as usize
                    } else {
                        0
                    };
                    let emby_owned = emby_by_season.get(&s.season_number).copied().unwrap_or(0);
                    json!({
                        "season_number": s.season_number,
                        "name": s.name,
                        "air_date": s.air_date,
                        "episode_count": s.episode_count.max(s.episodes.len() as i32),
                        "aired_count": aired_count,
                        "emby_owned": emby_owned,
                    })
                })
                .collect()
        })
        .unwrap_or_default();

    let title = details
        .as_ref()
        .map(|d| d.title.clone())
        .filter(|s| !s.trim().is_empty())
        .unwrap_or_else(|| format!("TMDB #{}", req.tmdb_id));
    let original_title = details
        .as_ref()
        .map(|d| d.original_title.clone())
        .unwrap_or_default();
    let year = details.as_ref().and_then(|d| d.year).unwrap_or(0);
    let original_language = details
        .as_ref()
        .map(|d| d.original_language.clone())
        .unwrap_or_default();
    let origin_countries = details
        .as_ref()
        .map(|d| d.origin_countries.clone())
        .unwrap_or_default();
    let genre_ids = details
        .as_ref()
        .map(|d| d.genre_ids.clone())
        .unwrap_or_default();
    let status = details
        .as_ref()
        .map(|d| d.status.clone())
        .unwrap_or_default();
    let release_date = details
        .as_ref()
        .map(|d| d.release_date.clone())
        .unwrap_or_default();
    let poster_path = details
        .as_ref()
        .map(|d| d.poster_path.clone())
        .unwrap_or_default();

    let ident_for_rules = MediaIdentity {
        kind: kind_norm.to_owned(),
        tmdb_id: req.tmdb_id,
        title: title.clone(),
        original_title: original_title.clone(),
        year,
        original_language: original_language.clone(),
        origin_countries: origin_countries.clone(),
        genre_ids: genre_ids.clone(),
        ..Default::default()
    };
    let matched_rule = pick_rule_set(&ident_for_rules, &decoded_rules).map(|(r, _)| r);
    let matched_rule_set_id = matched_rule.map(|r| r.id);
    let matched_rule_set_name = matched_rule.map(|r| r.name.clone());

    let existing_subscription_id: Option<i64> = sqlx::query_scalar(
        r#"SELECT s.id FROM subscriptions s
           JOIN media_items m ON m.id = s.media_item_id
           WHERE LOWER(m.kind) = LOWER(?) AND m.tmdb_id = ?
           ORDER BY s.id DESC LIMIT 1"#,
    )
    .bind(kind_norm)
    .bind(req.tmdb_id)
    .fetch_optional(state.store.pool())
    .await
    .ok()
    .flatten();

    let wait_hours = if kind_norm == "movie" {
        smart_policy.movie_wait_hours
    } else {
        smart_policy.episode_wait_hours
    };
    let smart_explanation = format!(
        "目标画质 {} {}，允许最长等待 {}h 防生肉与择优入库{}",
        smart_policy.target_resolution,
        smart_policy.target_source.to_ascii_uppercase(),
        wait_hours,
        if smart_policy.allow_upgrade {
            "（支持自动洗版）"
        } else {
            ""
        }
    );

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
    let default_storage_id = if cfg.subscription.default_storage_id.trim().is_empty() {
        "115".to_owned()
    } else {
        cfg.subscription.default_storage_id.trim().to_owned()
    };
    let default_delivery_order: Vec<String> = if cfg.subscription.delivery_order.is_empty() {
        DEFAULT_DELIVERY_ORDER
            .iter()
            .map(|s| (*s).to_owned())
            .collect()
    } else {
        cfg.subscription.delivery_order.clone()
    };

    api_ok(json!({
        "kind": kind_norm,
        "tmdb_id": req.tmdb_id,
        "title": title,
        "original_title": original_title,
        "year": year,
        "original_language": original_language,
        "origin_countries": origin_countries,
        "genre_ids": genre_ids,
        "status": status,
        "release_date": release_date,
        "poster_path": poster_path,
        "existing_subscription_id": existing_subscription_id,
        "seasons": seasons_summary,
        "emby_owned_total": emby_owned_total,
        "matched_rule_set_id": matched_rule_set_id,
        "matched_rule_set_name": matched_rule_set_name,
        "selection_mode": "smart",
        "smart_policy": smart_policy,
        "smart_explanation": smart_explanation,
        "default_storage_id": default_storage_id,
        "default_downloader_id": cfg.subscription.default_downloader_id,
        "default_delivery_order": default_delivery_order,
        "available_sources": sources,
        "global_source_order": cfg.subscription.source_order,
        "details": details,
        "rule_sets": rules,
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
    selection_mode: Option<String>,
    #[serde(default)]
    rule_set_id: Option<i64>,
    #[serde(default)]
    smart_policy: Option<SmartPolicy>,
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
    #[serde(default)]
    aliases: Vec<String>,
    #[serde(default)]
    original_language: String,
    #[serde(default)]
    origin_countries: Vec<String>,
    #[serde(default)]
    genre_ids: Vec<i32>,
}

async fn create_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<CreateSubReq>,
) -> Response {
    let mut seasons_episodes = req.seasons_episodes.clone();
    let mut media_seasons_to_save: Vec<MediaSeasonRow> = Vec::new();
    let mut fetched_details: Option<hexgate_organizer::TmdbSubscriptionDetails> = None;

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
        if req.tmdb_id > 0
            && let Some(tmdb) = state.shared_tmdb_client()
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
                        episodes_json: serde_json::to_string(&s.episodes)
                            .unwrap_or_else(|_| "[]".into()),
                        created_at: String::new(),
                        updated_at: String::new(),
                    });
                }
            }
            let row = MediaItemRow {
                id: 0,
                kind,
                tmdb_id: det.tmdb_id,
                imdb_id: det.imdb_id.clone(),
                douban_id: String::new(),
                title: det.title.clone(),
                original_title: det.original_title.clone(),
                year: det.year.unwrap_or(0) as i64,
                status: det.status.clone(),
                release_date: det.release_date.clone(),
                poster_path: det.poster_path.clone(),
                backdrop_path: det.backdrop_path.clone(),
                created_at: String::new(),
                updated_at: String::new(),
            };
            fetched_details = Some(det);
            row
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
            // Persist L1 MediaIdentityMeta (aliases, language, countries, genre_ids) for identity verification!
            let mut ident_meta =
                build_identity_meta_for_media(&state, &media, fetched_details.as_ref()).await;
            if !req.aliases.is_empty() {
                ident_meta.aliases.extend(req.aliases.iter().cloned());
            }
            if !req.original_language.trim().is_empty() {
                ident_meta.original_language = req.original_language.trim().to_owned();
            }
            if !req.origin_countries.is_empty() {
                ident_meta.origin_countries = req.origin_countries.clone();
            }
            if !req.genre_ids.is_empty() {
                ident_meta.genre_ids = req.genre_ids.clone();
            }
            let _ = state
                .subscription
                .save_subscription_identity_meta(id, &ident_meta)
                .await;

            // Apply optional extended subscription settings
            let now = Utc::now().to_rfc3339();
            if req.rule_set_id.is_some()
                || req.selection_mode.is_some()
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
                           selection_mode = COALESCE(?, selection_mode),
                           downloader_id = CASE WHEN ? <> '' THEN ? ELSE downloader_id END,
                           follow_future = COALESCE(?, follow_future),
                           upgrade_enabled = COALESCE(?, upgrade_enabled),
                           source_ids_json = COALESCE(?, source_ids_json),
                           updated_at = ?
                       WHERE id = ?"#,
                )
                .bind(req.rule_set_id)
                .bind(req.selection_mode.as_deref().map(str::trim).filter(|s| !s.is_empty()))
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
            if let Some(ref pol) = req.smart_policy
                && let Ok(pol_json) = serde_json::to_string(pol)
            {
                let _ = state
                    .store
                    .put_user_preference("sub_smart_memory", &id.to_string(), &pol_json)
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
    #[serde(default)]
    smart_policy: Option<SmartPolicy>,
    #[serde(default)]
    aliases: Option<Vec<String>>,
    #[serde(default)]
    original_language: Option<String>,
    #[serde(default)]
    origin_countries: Option<Vec<String>>,
    #[serde(default)]
    genre_ids: Option<Vec<i32>>,
}

async fn update_subscription(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
    Json(req): Json<UpdateSubReq>,
) -> Response {
    let Some(sub) = state.store.get_subscription(id).await.ok().flatten() else {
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
    if let Some(ref pol) = req.smart_policy
        && let Ok(pol_json) = serde_json::to_string(pol)
    {
        let _ = state
            .store
            .put_user_preference("sub_smart_memory", &id.to_string(), &pol_json)
            .await;
    }
    if let Some(shares) = req.pinned_shares {
        let _ = save_pinned_shares(&state.store, id, &shares).await;
    }

    // Ensure L1 MediaIdentityMeta is refreshed/persisted on update
    if let Ok(Some(media)) = state.store.get_media_item(sub.media_item_id).await {
        let existing = state
            .subscription
            .load_subscription_identity_meta(id)
            .await
            .unwrap_or_default();
        let has_override = req.aliases.is_some()
            || req.original_language.is_some()
            || req.origin_countries.is_some()
            || req.genre_ids.is_some();
        if has_override || existing.title.trim().is_empty() {
            let mut next_meta = if existing.title.trim().is_empty() {
                build_identity_meta_for_media(&state, &media, None).await
            } else {
                existing
            };
            if let Some(aliases) = req.aliases {
                next_meta.aliases = aliases;
            }
            if let Some(lang) = req.original_language {
                next_meta.original_language = lang.trim().to_owned();
            }
            if let Some(countries) = req.origin_countries {
                next_meta.origin_countries = countries;
            }
            if let Some(genres) = req.genre_ids {
                next_meta.genre_ids = genres;
            }
            let _ = state
                .subscription
                .save_subscription_identity_meta(id, &next_meta)
                .await;
        }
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
    match state.subscription.reconcile_subscription_with_shadow(id).await {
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

async fn watch_all_pinned_shares_now(
    _auth: AdminAuth,
    State(state): State<AppState>,
) -> Response {
    let watcher = PinnedShareWatcher::new(state.store.clone());
    let fetcher = RouteShareListFetcher {
        state: state.clone(),
    };
    let transfer = RouteShareTransferBackend {
        state: state.clone(),
    };
    match watcher
        .watch_all_active_subscriptions(&fetcher, &transfer, true, Utc::now())
        .await
    {
        Ok(reports) => {
            let checked_shares: usize = reports.iter().map(|r| r.checked_shares).sum();
            let transferred_units: usize = reports.iter().map(|r| r.transferred_units).sum();
            let expired_shares: usize = reports.iter().map(|r| r.expired_shares).sum();
            api_ok(json!({
                "ok": true,
                "checked_subscriptions": reports.len(),
                "checked_shares": checked_shares,
                "transferred_units": transferred_units,
                "expired_shares": expired_shares,
                "reports": reports,
            }))
        }
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
}

async fn watch_sub_pinned_shares_now(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(id): Path<i64>,
) -> Response {
    let watcher = PinnedShareWatcher::new(state.store.clone());
    let fetcher = RouteShareListFetcher {
        state: state.clone(),
    };
    let transfer = RouteShareTransferBackend {
        state: state.clone(),
    };
    if id <= 0 {
        return match watcher
            .watch_all_active_subscriptions(&fetcher, &transfer, true, Utc::now())
            .await
        {
            Ok(reports) => {
                let checked_shares: usize = reports.iter().map(|r| r.checked_shares).sum();
                let transferred_units: usize = reports.iter().map(|r| r.transferred_units).sum();
                api_ok(json!({
                    "ok": true,
                    "checked_shares": checked_shares,
                    "transferred_units": transferred_units,
                    "reports": reports,
                }))
            }
            Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
        };
    }
    match watcher
        .watch_subscription_pinned_shares(id, &fetcher, &transfer, true, Utc::now())
        .await
    {
        Ok(report) => api_ok(json!({
            "ok": true,
            "subscription_id": report.subscription_id,
            "checked_shares": report.checked_shares,
            "cache_hits": report.cache_hits,
            "skipped_by_skip_table": report.skipped_by_skip_table,
            "transferred_units": report.transferred_units,
            "expired_shares": report.expired_shares,
            "warnings": report.warnings,
            "report": report,
        })),
        Err(e) => api_err(StatusCode::BAD_REQUEST, e.to_string()),
    }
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

#[derive(Deserialize, Default)]
struct ScheduleQuery {
    #[serde(default)]
    status: String,
}

async fn get_subscription_schedule(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<ScheduleQuery>,
) -> Response {
    let status_filter = q.status.trim().to_ascii_lowercase();
    let subs = state.store.list_subscriptions().await.unwrap_or_default();
    let mut items: Vec<Value> = Vec::new();

    for sub in subs {
        if !status_filter.is_empty()
            && status_filter != "all"
            && !sub.status.eq_ignore_ascii_case(&status_filter)
        {
            continue;
        }
        let Some(media) = state
            .store
            .get_media_item(sub.media_item_id)
            .await
            .ok()
            .flatten()
        else {
            continue;
        };
        let seasons = state
            .store
            .list_media_seasons(media.id)
            .await
            .unwrap_or_default();
        let mut ep_meta_map: HashMap<(i64, i64), (String, String)> = HashMap::new();
        for s in &seasons {
            if let Ok(eps) =
                serde_json::from_str::<Vec<hexgate_organizer::TmdbSubscriptionEpisode>>(
                    &s.episodes_json,
                )
            {
                for ep in eps {
                    ep_meta_map.insert(
                        (s.season_number, ep.number as i64),
                        (ep.name, ep.air_date),
                    );
                }
            }
        }
        let obligations = state
            .store
            .list_schedule_obligations_by_subscription(sub.id)
            .await
            .unwrap_or_default();
        let mut ob_air_dates: HashMap<(i64, i64), String> = HashMap::new();
        for ob in obligations {
            if !ob.air_date.trim().is_empty() {
                ob_air_dates.insert((ob.season_number, ob.episode_number), ob.air_date);
            }
        }

        let wanted = state.store.list_wanted_items(sub.id).await.unwrap_or_default();
        for w in wanted {
            let (ep_name, season_ep_air) = ep_meta_map
                .get(&(w.season_number, w.episode_number))
                .cloned()
                .unwrap_or_default();
            let air_date = if !w.air_date.trim().is_empty() {
                w.air_date.trim().to_owned()
            } else if let Some(oa) = ob_air_dates.get(&(w.season_number, w.episode_number)) {
                oa.trim().to_owned()
            } else if !season_ep_air.trim().is_empty() {
                season_ep_air.trim().to_owned()
            } else if media.kind.eq_ignore_ascii_case("movie")
                && !media.release_date.trim().is_empty()
            {
                media.release_date.trim().to_owned()
            } else {
                String::new()
            };
            if air_date.is_empty() {
                continue;
            }
            let selection_state = load_wanted_selection_state(&state.store, w.id)
                .await
                .ok()
                .flatten();
            items.push(json!({
                "subscription_id": sub.id,
                "media_item_id": media.id,
                "kind": media.kind,
                "tmdb_id": media.tmdb_id,
                "title": media.title,
                "poster_path": media.poster_path,
                "subscription_status": sub.status,
                "wanted_id": w.id,
                "season_number": w.season_number,
                "episode_number": w.episode_number,
                "episode_name": ep_name,
                "air_date": air_date,
                "status": w.status,
                "in_scope": w.in_scope,
                "emby_synced": w.emby_synced,
                "selection_state": selection_state,
            }));
        }
    }

    items.sort_by(|a, b| {
        let da = a.get("air_date").and_then(Value::as_str).unwrap_or("");
        let db = b.get("air_date").and_then(Value::as_str).unwrap_or("");
        let ta = a.get("title").and_then(Value::as_str).unwrap_or("");
        let tb = b.get("title").and_then(Value::as_str).unwrap_or("");
        let sa = a.get("season_number").and_then(Value::as_i64).unwrap_or(0);
        let sb = b.get("season_number").and_then(Value::as_i64).unwrap_or(0);
        let ea = a.get("episode_number").and_then(Value::as_i64).unwrap_or(0);
        let eb = b.get("episode_number").and_then(Value::as_i64).unwrap_or(0);
        da.cmp(db)
            .then_with(|| ta.cmp(tb))
            .then_with(|| sa.cmp(&sb))
            .then_with(|| ea.cmp(&eb))
    });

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
    let Some(tmdb) = state.shared_tmdb_client() else {
        return api_ok(json!({ "refreshed": 0, "warning": "TMDB API key 未配置" }));
    };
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
                    episodes_json: serde_json::to_string(&s.episodes)
                        .unwrap_or_else(|_| "[]".into()),
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .collect();
            let _ = state.store.upsert_media_seasons(media.id, &seasons).await;
            let meta = MediaIdentityMeta::from_tmdb_subscription_details(&det);
            let _ = state
                .subscription
                .save_subscription_identity_meta(sub.id, &meta)
                .await;
            let _ = state
                .subscription
                .reconcile_subscription_with_shadow(sub.id)
                .await;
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
    let cfg = state.config_snapshot();
    let effective = resolve_effective_inbox_path(&cfg, default_save_dir);
    let trimmed = effective.trim();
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
            .or_else(|| {
                state
                    .pool115
                    .driver_by_name(storage)
                    .map(|d| d as Arc<dyn StorageDriver>)
            })
            .or_else(|| state.drivers.default_115())
            .ok_or_else(|| {
                hexgate_core::HexError::NotFound(format!(
                    "storage driver not configured to resolve save dir {trimmed}"
                ))
            })?;
        return ensure_cloud_dir_chain(driver.as_ref(), trimmed).await;
    }
    Ok(trimmed.to_owned())
}

fn is_pt_protected_candidate(scored: &hexgate_subscription::ScoredCandidate, url: &str) -> bool {
    if scored.input.source_kind.eq_ignore_ascii_case("pt") {
        return true;
    }
    let lower = url.to_ascii_lowercase();
    lower.contains("passkey=")
        || lower.contains("authkey=")
        || lower.contains("rsskey=")
        || lower.contains("downhash=")
        || lower.contains("download.php?")
        || lower.contains("mteam-id://")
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

    let media_opt = state.store.get_media_item(sub.media_item_id).await?;
    let effective_tmdb_id = if tmdb_id > 0 {
        tmdb_id
    } else {
        media_opt.as_ref().map(|m| m.tmdb_id).unwrap_or(0)
    };

    // Load per-subscription smart policy override if present
    let sub_smart_override = state
        .store
        .get_user_preference("sub_smart_memory", &sub_id.to_string())
        .await
        .ok()
        .flatten()
        .and_then(|r| serde_json::from_str::<SmartPolicy>(&r.value_json).ok());

    let eval_opts = CandidateEvalOptions {
        pref: pref.clone(),
        smart_policy: sub_smart_override,
        ..Default::default()
    };
    let eval_report = state
        .subscription
        .evaluate_candidates_with_smart_and_upgrade(sub_id, candidates, &eval_opts)
        .await?;

    let gaps_found = eval_report.decisions.len();
    let now = Utc::now();
    let expires_at = (now + ChronoDuration::hours(24)).to_rfc3339();

    let mut claimed_episodes: Vec<(i64, i64)> = Vec::new();
    let mut best_candidates: Vec<hexgate_subscription::ScoredCandidate> = Vec::new();
    let mut skipped_already_claimed = 0usize;
    let mut actionable_decisions: Vec<hexgate_subscription::UnitCandidateDecision> = Vec::new();

    for decision in eval_report.decisions {
        if !matches!(
            decision.action,
            UnitEvalAction::Dispatch | UnitEvalAction::UpgradeWash
        ) {
            continue;
        }
        let Some(ref scored) = decision.selected_candidate else {
            continue;
        };
        let scope_key = format!("tmdb:{effective_tmdb_id}:s{}", decision.season_number);
        let claimed = state
            .store
            .try_claim_episode(
                &scope_key,
                decision.episode_number,
                sub_id,
                &scored.input.fingerprint,
                &scored.input.source_kind,
                "subscription_engine",
                Some(&expires_at),
            )
            .await?;
        if claimed {
            claimed_episodes.push((decision.season_number, decision.episode_number));
            best_candidates.push(scored.clone());
            actionable_decisions.push(decision);
        } else {
            skipped_already_claimed += 1;
        }
    }

    if actionable_decisions.is_empty() {
        return Ok(SubscriptionDispatchOutcome {
            subscription_id: sub_id,
            gaps_found,
            claimed_episodes,
            skipped_already_claimed,
            best_candidates,
            delivered_count: 0,
            failed_count: 0,
            deliveries: Vec::new(),
        });
    }

    let cfg = state.config_snapshot();
    let target_storage = if sub.target_storage_id.trim().is_empty() {
        "115"
    } else {
        sub.target_storage_id.trim()
    };
    let effective_inbox_path =
        resolve_effective_inbox_path(&cfg, &cfg.subscription.default_save_dir);
    let dl_save_dir_opt = (!cfg.subscription.default_save_dir.trim().is_empty())
        .then_some(cfg.subscription.default_save_dir.trim());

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
        if !cfg.subscription.default_downloader_id.trim().is_empty() {
            state
                .downloaders
                .get(cfg.subscription.default_downloader_id.trim())
                .map(|e| e.value().clone())
                .or_else(|| state.downloaders.iter().next().map(|e| e.value().clone()))
        } else {
            state.downloaders.iter().next().map(|e| e.value().clone())
        }
    } else {
        None
    };
    let has_target_driver = state.drivers.get(target_storage).is_some()
        || state.pool115.driver_by_name(target_storage).is_some()
        || state.drivers.default_115().is_some();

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
            is_pt: bool,
        },
        ImmediateErr {
            method: String,
            err: String,
        },
    }

    let mut planned: Vec<(
        hexgate_subscription::UnitCandidateDecision,
        hexgate_subscription::ScoredCandidate,
        PlannedDelivery,
    )> = Vec::with_capacity(actionable_decisions.len());
    let mut needs_dir_id = false;
    let mut distinct_offline_urls: Vec<String> = Vec::new();
    let mut seen_offline_urls: HashSet<String> = HashSet::new();

    for decision in actionable_decisions {
        let Some(scored) = decision.selected_candidate.clone() else {
            continue;
        };
        let redeemed_url = match redeem_download_url_token(state, &scored.input.download_url, "") {
            Ok(u) => u,
            Err(msg) => {
                planned.push((
                    decision,
                    scored,
                    PlannedDelivery::ImmediateErr {
                        method: "token_expired".into(),
                        err: msg.to_owned(),
                    },
                ));
                continue;
            }
        };
        let url = redeemed_url.trim();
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
            let is_pt = is_pt_protected_candidate(&scored, url);
            if let Some(dl) = explicit_dl.clone() {
                PlannedDelivery::Downloader {
                    dl,
                    url: url.to_owned(),
                    is_pt,
                }
            } else if is_pt {
                if let Some(dl) = fallback_dl.clone() {
                    PlannedDelivery::Downloader {
                        dl,
                        url: url.to_owned(),
                        is_pt: true,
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
                    is_pt: false,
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
        planned.push((decision, scored, action));
    }

    let resolved_dir_res: Option<std::result::Result<String, String>> = if needs_dir_id {
        Some(
            resolve_target_dir_id(state, target_storage, &effective_inbox_path)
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

    let mut share_cache: HashMap<(String, String), std::result::Result<(String, i64), String>> =
        HashMap::new();
    let mut dl_cache: HashMap<(String, String), std::result::Result<String, String>> =
        HashMap::new();

    let orchestrator = PostDeliveryOrchestrator::new(state.store.clone(), cfg.subscription.clone());
    let (org_task_idx, _) = find_matching_cloud_organizer_task(&cfg, &effective_inbox_path);

    let mut delivered_count = 0usize;
    let mut failed_count = 0usize;
    let mut deliveries = Vec::with_capacity(planned.len());

    // Group successful deliveries by `(fingerprint, channel, tracking_ref)` so season packs
    // covering multiple units create a single clean SubscriptionAttemptRow + MediaPipelineJobRow!
    struct RecordedBatch {
        channel: String,
        downloader_id: String,
        download_hash: String,
        offline_task_id: String,
        snapshot_id: i64,
        remote_path: String,
        save_path: String,
        fingerprint: String,
        title: String,
        units: Vec<(i64, i64)>,
        wanted_ids: Vec<i64>,
        target_quality: Option<hexgate_subscription::QualitySnapshot>,
        locked_series_key: String,
        is_upgrade: bool,
        upgrade_from_storage_id: String,
        upgrade_from_file_path: String,
        upgrade_from_quality: Option<hexgate_subscription::QualitySnapshot>,
    }
    let mut record_batches: BTreeMap<(String, String, String), RecordedBatch> = BTreeMap::new();

    struct DeliveredChannelInfo {
        channel: String,
        downloader_id: String,
        download_hash: String,
        offline_task_id: String,
        snapshot_id: i64,
    }

    for (decision, scored, action) in planned {
        let season = decision.season_number;
        let episode = decision.episode_number;
        let (method, delivery_info): (String, std::result::Result<DeliveredChannelInfo, String>) =
            match action {
            PlannedDelivery::Share { share_code, pwd } => {
                let key = (share_code.clone(), pwd.clone());
                let res = if let Some(cached) = share_cache.get(&key) {
                    cached.clone()
                } else {
                    let computed = match resolved_dir_res.as_ref() {
                        Some(Ok(dir_id)) => match state
                            .services
                            .filemanager
                            .share_transfer(target_storage, &share_code, &pwd, dir_id)
                            .await
                        {
                            Ok(()) => {
                                let snap_id = state
                                    .store
                                    .create_share_transfer_snapshot(&ShareTransferSnapshotRow {
                                        share_code: share_code.clone(),
                                        receive_code: pwd.clone(),
                                        save_path: effective_inbox_path.clone(),
                                        task_index: org_task_idx,
                                        top_level_json: "[]".into(),
                                        files_json: "[]".into(),
                                        status: "pending".into(),
                                        ..Default::default()
                                    })
                                    .await
                                    .unwrap_or(0);
                                Ok((format!("share:{share_code}"), snap_id))
                            }
                            Err(e) => Err(e.to_string()),
                        },
                        Some(Err(e)) => Err(e.clone()),
                        None => Err("target save dir unresolved".to_owned()),
                    };
                    share_cache.insert(key, computed.clone());
                    computed
                };
                (
                    "115_share".to_owned(),
                    res.map(|(detail, snap_id)| DeliveredChannelInfo {
                        channel: "cloud_share".into(),
                        downloader_id: String::new(),
                        download_hash: detail,
                        offline_task_id: String::new(),
                        snapshot_id: snap_id,
                    }),
                )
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
                (
                    "115_offline".to_owned(),
                    res.map(|tid| DeliveredChannelInfo {
                        channel: "cloud_offline".into(),
                        downloader_id: String::new(),
                        download_hash: String::new(),
                        offline_task_id: tid,
                        snapshot_id: 0,
                    }),
                )
            }
            PlannedDelivery::Downloader { dl, url, is_pt } => {
                let dl_id = dl.id().to_owned();
                let m = format!("downloader:{dl_id}");
                let cache_key = (dl_id.clone(), url.clone());
                let res = if let Some(cached) = dl_cache.get(&cache_key) {
                    cached.clone()
                } else {
                    let opts = hexgate_sources::AddTorrentOptions {
                        save_path: dl_save_dir_opt.map(str::to_owned),
                        category: Some("hexgate".into()),
                        tags: vec!["Hexgate".into(), "subscription".into()],
                        ..Default::default()
                    };
                    let submitted = if url.to_ascii_lowercase().starts_with("magnet:?") {
                        dl.add_url_with_options(&url, &opts)
                            .await
                            .map(|r| {
                                if !r.info_hash.is_empty() {
                                    r.info_hash
                                } else {
                                    extract_magnet_info_hash(&url)
                                        .unwrap_or_else(|| "queued".into())
                                }
                            })
                            .map_err(|e| e.to_string())
                    } else {
                        // Fetch binary .torrent bytes for PT/anime URLs instead of sending bare protected URLs!
                        match fetch_torrent_payload_bytes(state, "", "", &url).await {
                            Ok(FetchedTorrentPayload::Torrent { bytes, meta }) => {
                                match dl.add_torrent_bytes(&bytes, &opts).await {
                                    Ok(r) => Ok(if !r.info_hash.is_empty() {
                                        r.info_hash
                                    } else {
                                        meta.info_hash
                                    }),
                                    Err(HexError::Unsupported(_)) if !is_pt => dl
                                        .add_url_with_options(&url, &opts)
                                        .await
                                        .map(|r| {
                                            if !r.info_hash.is_empty() {
                                                r.info_hash
                                            } else {
                                                meta.info_hash
                                            }
                                        })
                                        .map_err(|e| e.to_string()),
                                    Err(e) => Err(e.to_string()),
                                }
                            }
                            Ok(FetchedTorrentPayload::Magnet {
                                url: mag,
                                info_hash,
                            }) => dl
                                .add_url_with_options(&mag, &opts)
                                .await
                                .map(|r| {
                                    if !r.info_hash.is_empty() {
                                        r.info_hash
                                    } else {
                                        info_hash
                                    }
                                })
                                .map_err(|e| e.to_string()),
                            Err(e) => Err(format!("拉取种子二进制载荷失败: {e}")),
                        }
                    };
                    dl_cache.insert(cache_key, submitted.clone());
                    submitted
                };
                (
                    m,
                    res.map(|ih| DeliveredChannelInfo {
                        channel: "pt_upload".into(),
                        downloader_id: dl_id,
                        download_hash: ih,
                        offline_task_id: String::new(),
                        snapshot_id: 0,
                    }),
                )
            }
            PlannedDelivery::ImmediateErr { method, err } => (method, Err(err)),
        };

        match delivery_info {
            Ok(DeliveredChannelInfo {
                channel,
                downloader_id: dl_id,
                download_hash: dl_hash,
                offline_task_id: off_tid,
                snapshot_id: snap_id,
            }) => {
                let detail = if !dl_hash.is_empty() {
                    dl_hash.clone()
                } else if !off_tid.is_empty() {
                    off_tid.clone()
                } else {
                    "queued".to_owned()
                };
                let batch_key = (
                    scored.input.fingerprint.clone(),
                    channel.clone(),
                    detail.clone(),
                );
                let is_upgrade = decision.action == UnitEvalAction::UpgradeWash;
                let wash = decision.wash_target.as_ref();
                let entry = record_batches.entry(batch_key).or_insert_with(|| RecordedBatch {
                    channel: channel.clone(),
                    downloader_id: dl_id.clone(),
                    download_hash: dl_hash.clone(),
                    offline_task_id: off_tid.clone(),
                    snapshot_id: snap_id,
                    remote_path: if channel == "pt_upload" {
                        String::new()
                    } else {
                        effective_inbox_path.clone()
                    },
                    save_path: if channel == "pt_upload" {
                        dl_save_dir_opt.unwrap_or("").to_owned()
                    } else {
                        String::new()
                    },
                    fingerprint: scored.input.fingerprint.clone(),
                    title: scored.input.title.clone(),
                    units: Vec::new(),
                    wanted_ids: Vec::new(),
                    target_quality: decision.target_quality.clone(),
                    locked_series_key: decision.locked_series_key.clone(),
                    is_upgrade,
                    upgrade_from_storage_id: wash
                        .map(|w| w.old_storage_id.clone())
                        .unwrap_or_default(),
                    upgrade_from_file_path: wash
                        .map(|w| w.old_remote_path.clone())
                        .unwrap_or_default(),
                    upgrade_from_quality: wash.and_then(|w| w.old_quality.clone()),
                });
                entry.units.push((season, episode));
                if decision.wanted_id > 0 {
                    entry.wanted_ids.push(decision.wanted_id);
                }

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

    // Persist every delivered batch atomically via PostDeliveryOrchestrator::record_delivery_dispatch
    // so subscription_attempts, WantedSelectionState, and locked MediaPipelineJobRow are recorded
    // and recover_stuck_deliveries NEVER triggers a 10-min grabbed -> wanted redownload loop!
    let dispatch_ts = Utc::now();
    for (_, batch) in record_batches {
        let input = DeliveryDispatchRecordInput {
            subscription_id: sub_id,
            units: batch.units.clone(),
            wanted_ids: batch.wanted_ids.clone(),
            delivery_channel: batch.channel.clone(),
            candidate_fingerprint: batch.fingerprint.clone(),
            candidate_id: None,
            candidate_title: batch.title.clone(),
            target_storage_id: target_storage.to_owned(),
            downloader_id: batch.downloader_id,
            download_hash: batch.download_hash,
            offline_task_id: batch.offline_task_id,
            remote_path: batch.remote_path,
            save_path: batch.save_path,
            snapshot_id: batch.snapshot_id,
            selected_files: Vec::new(),
            target_quality: batch.target_quality,
            locked_series_key: batch.locked_series_key,
            is_upgrade: batch.is_upgrade,
            upgrade_from_storage_id: batch.upgrade_from_storage_id,
            upgrade_from_file_path: batch.upgrade_from_file_path,
            upgrade_from_quality: batch.upgrade_from_quality,
            active_part_nums: Vec::new(),
            part_followup_pending: false,
            create_pipeline_job_for_cloud: batch.channel == "cloud_share",
        };
        if orchestrator
            .record_delivery_dispatch(&input, dispatch_ts)
            .await
            .is_err()
        {
            for (s, e) in &batch.units {
                let _ = state
                    .store
                    .mark_wanted_item_grabbed(sub_id, *s, *e, &batch.fingerprint)
                    .await;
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
        subscription_id: sub_id,
        gaps_found,
        claimed_episodes,
        skipped_already_claimed,
        best_candidates,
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
    subtitle: String,
    #[serde(default)]
    provider: String,
    #[serde(default)]
    source_kind: String,
    #[serde(default)]
    tmdb_id: i64,
    #[serde(default)]
    imdb_id: String,
    #[serde(default)]
    douban_id: String,
    #[serde(default)]
    size_bytes: i64,
    #[serde(default)]
    seeders: Option<i32>,
    #[serde(default)]
    hit_and_run: Option<bool>,
    #[serde(default)]
    download_factor: Option<f64>,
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
    State(state): State<AppState>,
    Json(req): Json<EvaluateUpgradeReq>,
) -> Response {
    let source_kind = if !req.source_kind.trim().is_empty() {
        req.source_kind.trim().to_owned()
    } else if let Some(ref c) = req.candidate
        && !c.source_kind.trim().is_empty()
    {
        c.source_kind.clone()
    } else {
        "cloud_share".to_owned()
    };
    let title = if !req.title.trim().is_empty() {
        req.title.trim().to_owned()
    } else if let Some(ref c) = req.candidate {
        c.title.clone()
    } else {
        String::new()
    };

    let cand_input = req.candidate.clone().unwrap_or_else(|| CandidateInput {
        fingerprint: String::new(),
        source_kind: source_kind.clone(),
        title: title.clone(),
        download_url: String::new(),
        receive_code: String::new(),
        size_bytes: req.size_bytes,
        seeders: req.seeders,
        hit_and_run: req.hit_and_run,
        download_factor: req.download_factor,
    });

    let cand_id_input = CandidateIdentityInput {
        fingerprint: cand_input.fingerprint.clone(),
        source_kind: source_kind.clone(),
        provider: req.provider.trim().to_owned(),
        category: String::new(),
        title: title.clone(),
        subtitle: req.subtitle.trim().to_owned(),
        imdb_id: req.imdb_id.trim().to_owned(),
        douban_id: req.douban_id.trim().to_owned(),
        tmdb_id: req.tmdb_id,
        season_hint: 0,
        episode_hint: 0,
        size_bytes: cand_input.size_bytes,
        seeders: cand_input.seeders,
        download_factor: cand_input.download_factor,
        hit_and_run: cand_input.hit_and_run,
        files_hint: Vec::new(),
        ..Default::default()
    };
    let parsed = parse_candidate(&cand_id_input);

    let mem = load_smart_memory(&state.store).await.unwrap_or_default();
    let mut default_smart_policy = mem.defaults;
    if default_smart_policy.watchable_languages.is_empty() {
        default_smart_policy.watchable_languages = if mem.watchable_languages.is_empty() {
            vec!["zh".into(), "en".into()]
        } else {
            mem.watchable_languages
        };
    }

    let subs = state.store.list_subscriptions().await.unwrap_or_default();
    let mut matches: Vec<Value> = Vec::new();

    for sub in subs.into_iter().filter(|s| s.status == "active") {
        let Some(media) = state
            .store
            .get_media_item(sub.media_item_id)
            .await
            .ok()
            .flatten()
        else {
            continue;
        };
        let seasons = state
            .store
            .list_media_seasons(media.id)
            .await
            .unwrap_or_default();
        let meta = state
            .subscription
            .load_subscription_identity_meta(sub.id)
            .await
            .unwrap_or_default();
        let mut ident = MediaIdentity::from_media_row(&media, &seasons);
        if !meta.original_language.trim().is_empty() {
            ident.original_language = meta.original_language;
        }
        if !meta.origin_countries.is_empty() {
            ident.origin_countries = meta.origin_countries;
        }
        if !meta.genre_ids.is_empty() {
            ident.genre_ids = meta.genre_ids;
        }
        if !meta.aliases.is_empty() {
            ident.aliases.extend(meta.aliases);
        }
        if !meta.identity_twins.is_empty() {
            ident.identity_twins = meta.identity_twins;
        }
        let prepared = prepare_media_identity(ident);
        let id_match = match_prepared_identity(&prepared, &cand_id_input, &parsed);
        if !id_match.matched {
            continue;
        }

        let verdict = if let Some(rs_id) = sub.rule_set_id
            && let Ok(Some(rs_row)) = state.store.get_subscription_rule_set(rs_id).await
            && let Ok(rs) = decode_rule_set_row(&rs_row)
        {
            Some(evaluate_rule_set_for_media(
                &media.kind,
                &cand_id_input,
                &parsed,
                &rs.spec,
            ))
        } else {
            None
        };

        let sub_policy = state
            .store
            .get_user_preference("sub_smart_memory", &sub.id.to_string())
            .await
            .ok()
            .flatten()
            .and_then(|r| serde_json::from_str::<SmartPolicy>(&r.value_json).ok())
            .unwrap_or_else(|| default_smart_policy.clone());

        let is_watchable = watchable(&prepared.media, &parsed, &sub_policy.watchable_languages);
        let (is_smart_ok, smart_reason) = match smart_eligible(&cand_id_input, &parsed, &sub_policy)
        {
            Ok(()) => (true, String::new()),
            Err(r) => (false, r.to_owned()),
        };

        matches.push(json!({
            "subscription_id": sub.id,
            "media_title": media.title,
            "selection_mode": if sub.selection_mode.trim().is_empty() { "smart" } else { sub.selection_mode.as_str() },
            "identity": id_match,
            "parsed": parsed,
            "verdict": verdict,
            "watchable": is_watchable,
            "smart_eligible": is_smart_ok,
            "smart_reason": smart_reason,
        }));
    }

    let upgrade_decision = evaluate_upgrade(
        &req.current_filename,
        &cand_input,
        &req.pref,
        req.min_delta,
        req.cutoff_score,
    );

    let mut payload = serde_json::to_value(&upgrade_decision).unwrap_or_else(|_| json!({}));
    if let Some(obj) = payload.as_object_mut() {
        obj.insert(
            "candidate".into(),
            json!({
                "source_kind": source_kind,
                "provider": req.provider,
                "title": title,
                "subtitle": req.subtitle,
                "parsed": parsed,
            }),
        );
        obj.insert("matches".into(), json!(matches));
    }
    api_ok(payload)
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

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex as StdMutex;

    use async_trait::async_trait;
    use axum::body::Body;
    use axum::http::{header, Request};
    use hexgate_core::config::StrmTaskConfig;
    use hexgate_core::{
        BehaviorEvent, DownloadInfo, Result as HexResult, SpaceInfo, UploadOutcome, VfsFile,
        VfsKind,
    };
    use hexgate_db::{Database, EmbyShadowEpisodeRow, OrganizerRecordRow};
    use hexgate_sources::{ResourceSource, SourceItem, SourceItemsResponse};
    use tower::ServiceExt;

    struct MockPtSource;

    #[async_trait]
    impl ResourceSource for MockPtSource {
        fn id(&self) -> &str {
            "pt-mock"
        }
        fn kind(&self) -> &str {
            "pt"
        }
        async fn search(&self, _query: &SearchQuery) -> HexResult<Vec<CandidateInput>> {
            Ok(Vec::new())
        }
        async fn search_rich(&self, _query: &SearchQuery) -> HexResult<SourceItemsResponse> {
            Ok(SourceItemsResponse {
                items: vec![SourceItem {
                    external_id: "99".into(),
                    source_kind: "torrent".into(),
                    provider: "pt".into(),
                    title: "Dune.Part.Two.2024.2160p.WEB-DL.mkv".into(),
                    detail_url: "https://pt.example.com/details.php?id=99&passkey=DETAILSECRET"
                        .into(),
                    download_url:
                        "https://pt.example.com/download.php?id=99&passkey=SUPERSECRET&authkey=AAA"
                            .into(),
                    size_bytes: 5_000_000_000,
                    seeders: Some(25),
                    ..Default::default()
                }],
                warnings: Vec::new(),
            })
        }
    }

    type ReceivedShareCall = (String, String, String, Option<Vec<String>>);

    struct MockShareDriver {
        fail_share: bool,
        dirs: StdMutex<BTreeMap<String, String>>,
        received: StdMutex<Vec<ReceivedShareCall>>,
    }

    impl MockShareDriver {
        fn new(fail_share: bool) -> Self {
            let mut dirs = BTreeMap::new();
            dirs.insert("/".into(), "0".into());
            Self {
                fail_share,
                dirs: StdMutex::new(dirs),
                received: StdMutex::new(Vec::new()),
            }
        }
    }

    #[async_trait]
    impl StorageDriver for MockShareDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "115"
        }
        async fn list_dir(&self, _dir_id: &str) -> HexResult<Vec<VfsFile>> {
            Ok(Vec::new())
        }
        async fn get_dir_by_path(&self, path: &str) -> HexResult<VfsFile> {
            let norm = normalize_cloud_path(path);
            let guard = self.dirs.lock().unwrap();
            if let Some(id) = guard.get(&norm) {
                return Ok(VfsFile {
                    id: id.clone(),
                    name: norm.rsplit('/').next().unwrap_or("").to_owned(),
                    path: norm,
                    is_dir: true,
                    ..Default::default()
                });
            }
            Err(HexError::NotFound(norm))
        }
        async fn mkdir(&self, _parent_id: &str, name: &str) -> HexResult<String> {
            let mut guard = self.dirs.lock().unwrap();
            let id = format!("dir_{name}");
            guard.insert(format!("/{name}"), id.clone());
            Ok(id)
        }
        async fn list_flat_tree(
            &self,
            _dir_id: &str,
            _root_path: &str,
            _max_depth: Option<u8>,
        ) -> HexResult<Vec<VfsFile>> {
            Ok(Vec::new())
        }
        async fn resolve_download(&self, _pick_code: &str, _ua: &str) -> HexResult<DownloadInfo> {
            Err(HexError::Unsupported("mock".into()))
        }
        async fn batch_rename(&self, _renames: &HashMap<String, String>) -> HexResult<()> {
            Ok(())
        }
        async fn move_files(&self, _target_dir_id: &str, _file_ids: &[String]) -> HexResult<()> {
            Ok(())
        }
        async fn copy_files(&self, _target_dir_id: &str, _file_ids: &[String]) -> HexResult<()> {
            Ok(())
        }
        async fn delete_files(&self, _file_ids: &[String]) -> HexResult<()> {
            Ok(())
        }
        async fn list_changes(&self, _limit: usize, _pages: usize) -> HexResult<Vec<BehaviorEvent>> {
            Ok(Vec::new())
        }
        async fn upload_file(
            &self,
            _local_path: &std::path::Path,
            _remote_dir_id: &str,
            _remote_name: &str,
        ) -> HexResult<UploadOutcome> {
            Err(HexError::Unsupported("mock".into()))
        }
        async fn space_info(&self) -> HexResult<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
        async fn receive_share(
            &self,
            share_code: &str,
            receive_code: &str,
            target_dir_id: &str,
        ) -> HexResult<()> {
            if self.fail_share {
                return Err(HexError::upstream("share transfer rejected"));
            }
            self.received.lock().unwrap().push((
                share_code.to_owned(),
                receive_code.to_owned(),
                target_dir_id.to_owned(),
                None,
            ));
            Ok(())
        }
        async fn receive_share_selective(
            &self,
            share_code: &str,
            receive_code: &str,
            target_dir_id: &str,
            file_ids: Option<&[String]>,
        ) -> HexResult<()> {
            if self.fail_share {
                return Err(HexError::upstream("share transfer rejected"));
            }
            self.received.lock().unwrap().push((
                share_code.to_owned(),
                receive_code.to_owned(),
                target_dir_id.to_owned(),
                file_ids.map(|s| s.to_vec()),
            ));
            Ok(())
        }
    }

    async fn setup() -> (tempfile::TempDir, AppState, Router, String) {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        let app = crate::routes::build_router(state.clone());
        let tok = crate::auth::issue_admin_token(&state.jwt_secret(), "admin").unwrap();
        (dir, state, app, tok)
    }

    async fn call_api(
        app: &Router,
        method: &str,
        uri: &str,
        token: &str,
        body: Option<Value>,
    ) -> (StatusCode, Value) {
        let mut req = Request::builder()
            .method(method)
            .uri(uri)
            .header(header::AUTHORIZATION, format!("Bearer {token}"));
        let req_body = if let Some(b) = body {
            req = req.header(header::CONTENT_TYPE, "application/json");
            Body::from(b.to_string())
        } else {
            Body::empty()
        };
        let resp = app.clone().oneshot(req.body(req_body).unwrap()).await.unwrap();
        let st = resp.status();
        let bytes = axum::body::to_bytes(resp.into_body(), 1024 * 1024)
            .await
            .unwrap();
        let val = serde_json::from_slice(&bytes).unwrap_or(Value::Null);
        (st, val)
    }

    #[tokio::test]
    async fn episode_plans_preview_list_patch_return_enriched_summary_and_real_ids() {
        let (_dir, state, app, tok) = setup().await;
        let media_id = state
            .store
            .upsert_media_item(&MediaItemRow {
                id: 0,
                kind: "tv".into(),
                tmdb_id: 95396,
                imdb_id: String::new(),
                douban_id: String::new(),
                title: "Severance".into(),
                original_title: "Severance".into(),
                year: 2022,
                status: "Returning Series".into(),
                release_date: "2022-02-18".into(),
                poster_path: String::new(),
                backdrop_path: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        state
            .store
            .upsert_media_seasons(
                media_id,
                &[
                    MediaSeasonRow {
                        id: 0,
                        media_item_id: media_id,
                        season_number: 1,
                        name: "Season 1".into(),
                        air_date: "2022-02-18".into(),
                        episode_count: 9,
                        episodes_json: "[]".into(),
                        created_at: String::new(),
                        updated_at: String::new(),
                    },
                    MediaSeasonRow {
                        id: 0,
                        media_item_id: media_id,
                        season_number: 2,
                        name: "Season 2".into(),
                        air_date: "2025-01-17".into(),
                        episode_count: 10,
                        episodes_json: "[]".into(),
                        created_at: String::new(),
                        updated_at: String::new(),
                    },
                ],
            )
            .await
            .unwrap();

        let (st, prev) = call_api(
            &app,
            "POST",
            "/api/organizer/plans/preview",
            &tok,
            Some(json!({
                "plan_key": "sev-full",
                "tmdb_id": 95396,
                "media_type": "tv",
                "media_title": "Severance",
                "persist": true,
                "files": [
                    { "index": 0, "path": "Severance.S02E01.2160p.mkv", "size": 4096 },
                    { "index": 1, "path": "Severance.S02E02.2160p.mkv", "size": 4096 }
                ]
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK, "prev={prev}");
        assert_eq!(prev["total_files"], 2);
        assert_eq!(prev["selected_files"], 2);
        assert_eq!(prev["completed_files"], 0);
        assert!(prev["item_metas"].as_array().unwrap().len() == 2);
        let first_id = prev["items"][0]["id"].as_i64().unwrap();
        assert!(first_id > 0);
        assert!(prev["items"][0]["content_kind"].is_string());

        let (st_list, list) = call_api(&app, "GET", "/api/organizer/plans", &tok, None).await;
        assert_eq!(st_list, StatusCode::OK);
        assert_eq!(list["plans"][0]["total_files"], 2);
        assert_eq!(list["plans"][0]["selected_files"], 2);
        assert_eq!(list["plans"][0]["completed_files"], 0);

        let (st_patch, patched) = call_api(
            &app,
            "PATCH",
            "/api/organizer/plans/sev-full",
            &tok,
            Some(json!({
                "patches": [{ "id": first_id, "selected": false }]
            })),
        )
        .await;
        assert_eq!(st_patch, StatusCode::OK, "patched={patched}");
        assert_eq!(patched["selected_files"], 1);
        assert!(patched["meta"].as_array().unwrap().len() == 2);
    }

    #[tokio::test]
    async fn reorganize_local_record_works_without_cloud_driver_and_deletes_old_strm() {
        let (dir, state, app, tok) = setup().await;
        let movies = dir.path().join("movies");
        let strm_dir = dir.path().join("strm");
        std::fs::create_dir_all(&movies).unwrap();
        std::fs::create_dir_all(&strm_dir).unwrap();
        let src_file = movies.join("Wrong.2020.mkv");
        std::fs::write(&src_file, vec![0u8; 64]).unwrap();

        let old_strm = strm_dir.join(
            src_file
                .to_string_lossy()
                .trim_start_matches('/')
                .replace(".mkv", ".strm"),
        );
        if let Some(par) = old_strm.parent() {
            std::fs::create_dir_all(par).unwrap();
        }
        std::fs::write(&old_strm, "http://127.0.0.1/d/local/Wrong.2020.mkv").unwrap();

        {
            let mut cfg = state.config.write();
            cfg.organizer.tasks = vec![OrganizerTaskConfig {
                name: "local-org".into(),
                enabled: true,
                task_type: "local".into(),
                local_mode: "move".into(),
                source_path: movies.to_string_lossy().into_owned(),
                movie_dest_path: movies.to_string_lossy().into_owned(),
                tv_dest_path: movies.to_string_lossy().into_owned(),
                ..Default::default()
            }];
            cfg.strm.output_dir = strm_dir.to_string_lossy().into_owned();
            cfg.strm.tasks = vec![StrmTaskConfig {
                name: "local-strm".into(),
                enabled: true,
                storage_name: "local".into(),
                path: "/".into(),
                output_dir: strm_dir.to_string_lossy().into_owned(),
                ..Default::default()
            }];
        }

        let rec_id = state
            .store
            .insert_organizer_record(&OrganizerRecordRow {
                id: 0,
                pipeline_job_id: 0,
                task_index: 0,
                task_name: "local-org".into(),
                media_type: "movie".into(),
                status: "success".into(),
                original_name: "Wrong.2020.mkv".into(),
                original_path: src_file.to_string_lossy().into_owned(),
                current_path: src_file.to_string_lossy().into_owned(),
                remote_file_id: String::new(),
                pick_code: String::new(),
                sha1: String::new(),
                file_size: 64,
                target_name: "Wrong.2020.mkv".into(),
                target_path: src_file.to_string_lossy().into_owned(),
                tmdb_id: 1,
                tmdb_title: "Wrong".into(),
                tmdb_year: 2020,
                season: 0,
                episode: 0,
                quality: String::new(),
                source: String::new(),
                video_codec: String::new(),
                message: String::new(),
                manual_override: false,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        let (st, res) = call_api(
            &app,
            "POST",
            &format!("/api/organizer/records/{rec_id}/reorganize"),
            &tok,
            Some(json!({
                "media_type": "movie",
                "tmdb_id": 438631,
                "corrected_title": "Dune"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK, "res={res}");
        let new_path = res["target_path"].as_str().unwrap();
        assert!(StdPath::new(new_path).exists());
        assert!(!src_file.exists());
        assert!(!old_strm.exists());
    }

    #[tokio::test]
    async fn link_inspect_and_submit_honor_files_hints_inbox_and_error_status() {
        let (_dir, state, app, tok) = setup().await;
        // 1. Inspect ED2K returns real files[] and episode plan
        let (st_ed, ed_res) = call_api(
            &app,
            "POST",
            "/api/link/inspect",
            &tok,
            Some(json!({
                "input": "ed2k://|file|Severance.S02E01.2160p.WEB-DL.mkv|4294967296|0123456789abcdef0123456789abcdef|/"
            })),
        )
        .await;
        assert_eq!(st_ed, StatusCode::OK, "ed_res={ed_res}");
        assert_eq!(ed_res["files"].as_array().unwrap().len(), 1);
        assert_eq!(ed_res["files"][0]["name"], "Severance.S02E01.2160p.WEB-DL.mkv");
        assert!(ed_res["episode_plan"]["items"].as_array().unwrap().len() == 1);

        // 2. Submit share with selected_file_ids & media_hint -> uses /HexGate收件箱 & creates pipeline job
        let drv = Arc::new(MockShareDriver::new(false));
        state.drivers.register("115", drv.clone());
        let (st_sub, sub_res) = call_api(
            &app,
            "POST",
            "/api/link/submit",
            &tok,
            Some(json!({
                "url": "https://115cdn.com/s/sw777?password=wxyz",
                "target": "share_transfer",
                "selected_file_ids": ["f1", "f2"],
                "media_hint": {
                    "tmdb_id": 95396,
                    "media_type": "tv",
                    "title": "Severance",
                    "season_number": 2
                }
            })),
        )
        .await;
        assert_eq!(st_sub, StatusCode::OK, "sub_res={sub_res}");
        assert_eq!(sub_res["save_path"], DEFAULT_TRANSFER_INBOX_DIR);
        let pipe_id = sub_res["pipeline_job_id"].as_i64().unwrap();
        assert!(pipe_id > 0);
        {
            let calls = drv.received.lock().unwrap();
            assert_eq!(calls.len(), 1);
            assert_eq!(calls[0].3, Some(vec!["f1".into(), "f2".into()]));
            assert_ne!(calls[0].2, "0");
        }

        // 3. Failed share transfer returns 502, NEVER 200 OK!
        state
            .drivers
            .register("115", Arc::new(MockShareDriver::new(true)));
        let (st_fail, _) = call_api(
            &app,
            "POST",
            "/api/link/submit",
            &tok,
            Some(json!({
                "url": "https://115cdn.com/s/sw888?password=wxyz",
                "target": "share_transfer"
            })),
        )
        .await;
        assert_eq!(st_fail, StatusCode::BAD_GATEWAY);
    }

    #[tokio::test]
    async fn active_source_search_sanitizes_pt_passkey_and_blocks_pt_115_offline() {
        let (_dir, state, app, tok) = setup().await;
        state.sources.insert("pt-mock".into(), Arc::new(MockPtSource));

        let (st, res) = call_api(
            &app,
            "POST",
            "/api/sources/search",
            &tok,
            Some(json!({ "query": "Dune" })),
        )
        .await;
        assert_eq!(st, StatusCode::OK, "res={res}");
        let raw_json = res.to_string();
        assert!(!raw_json.contains("SUPERSECRET"));
        assert!(!raw_json.contains("DETAILSECRET"));
        assert!(!raw_json.contains("passkey="));
        assert!(!raw_json.contains("authkey="));
        let tok_val = res["items"][0]["payload_token"].as_str().unwrap();
        assert!(tok_val.starts_with(PAYLOAD_TOKEN_PREFIX));
        assert_eq!(
            state.resolve_payload_token(tok_val).as_deref(),
            Some("https://pt.example.com/download.php?id=99&passkey=SUPERSECRET&authkey=AAA")
        );

        // PT candidate must be blocked from 115 cloud_offline!
        let (st_blk, _) = call_api(
            &app,
            "POST",
            "/api/sources/dispatch",
            &tok,
            Some(json!({
                "action": "cloud_offline",
                "item": {
                    "source_instance_id": "pt-mock",
                    "plugin_type": "pt",
                    "source_kind": "torrent",
                    "payload_token": tok_val
                }
            })),
        )
        .await;
        assert_eq!(st_blk, StatusCode::BAD_REQUEST);
    }

    #[tokio::test]
    async fn subscription_create_evaluate_reconcile_and_dispatch_closes_post_delivery_loop() {
        let (_dir, state, app, tok) = setup().await;
        let drv = Arc::new(MockShareDriver::new(false));
        state.drivers.register("115", drv);

        // 1. Create movie subscription -> persists MediaIdentityMeta
        let (st_c, created) = call_api(
            &app,
            "POST",
            "/api/subscriptions",
            &tok,
            Some(json!({
                "media": {
                    "id": 0,
                    "kind": "movie",
                    "tmdb_id": 693134,
                    "imdb_id": "tt15239678",
                    "douban_id": "",
                    "title": "Dune: Part Two",
                    "original_title": "Dune: Part Two",
                    "year": 2024,
                    "status": "Released",
                    "release_date": "2024-03-01",
                    "poster_path": "",
                    "backdrop_path": "",
                    "created_at": "",
                    "updated_at": ""
                },
                "target_storage_id": "115"
            })),
        )
        .await;
        assert_eq!(st_c, StatusCode::OK, "created={created}");
        let sub_id = created["id"].as_i64().unwrap();
        let meta = state
            .subscription
            .load_subscription_identity_meta(sub_id)
            .await
            .unwrap();
        assert_eq!(meta.tmdb_id, 693134);
        assert_eq!(meta.imdb_id, "tt15239678");

        // 2. /prepare, /schedule, /candidates/evaluate populate frontend fields
        let (st_p, prep) = call_api(
            &app,
            "POST",
            "/api/subscriptions/prepare",
            &tok,
            Some(json!({ "kind": "movie", "tmdb_id": 693134 })),
        )
        .await;
        assert_eq!(st_p, StatusCode::OK);
        assert!(prep["smart_policy"].is_object());
        assert_eq!(prep["selection_mode"], "smart");

        let (st_s, sched) =
            call_api(&app, "GET", "/api/subscriptions/schedule", &tok, None).await;
        assert_eq!(st_s, StatusCode::OK);
        assert_eq!(sched["items"][0]["title"], "Dune: Part Two");
        assert_eq!(sched["items"][0]["air_date"], "2024-03-01");

        let (st_e, ev) = call_api(
            &app,
            "POST",
            "/api/subscriptions/candidates/evaluate",
            &tok,
            Some(json!({
                "source_kind": "cloud_share",
                "title": "Dune.Part.Two.2024.2160p.WEB-DL.HEVC.mkv"
            })),
        )
        .await;
        assert_eq!(st_e, StatusCode::OK, "ev={ev}");
        assert_eq!(ev["matches"].as_array().unwrap().len(), 1);

        // 3. Dispatch 115 share candidate -> creates subscription_attempts + MediaPipelineJobRow!
        let cand = CandidateInput {
            fingerprint: "fp-dune2-share".into(),
            source_kind: "115_share".into(),
            title: "Dune.Part.Two.2024.2160p.WEB-DL.HEVC.mkv".into(),
            download_url: "https://115cdn.com/s/sw_dune2?password=abcd".into(),
            receive_code: "abcd".into(),
            size_bytes: 6_000_000_000,
            seeders: None,
            hit_and_run: None,
            download_factor: None,
        };
        let outcome = execute_subscription_dispatch(
            &state,
            sub_id,
            693134,
            &[cand],
            &QualityPreference::default(),
        )
        .await
        .unwrap();
        assert_eq!(outcome.delivered_count, 1);
        let attempts = state
            .store
            .list_subscription_attempts(sub_id, 10)
            .await
            .unwrap();
        assert_eq!(attempts.len(), 1);
        assert!(attempts[0].pipeline_job_id.unwrap_or(0) > 0);
        let wanted = state.store.list_wanted_items(sub_id).await.unwrap();
        assert_eq!(wanted[0].status, "organizing");

        // 4. Reconcile with Emby shadow movie row marks a movie subscription fulfilled via shadow lookup
        let now_iso = Utc::now().to_rfc3339();
        state
            .store
            .upsert_emby_shadow_episodes_batch(&[EmbyShadowEpisodeRow {
                id: 0,
                item_id: "emby-inception".into(),
                series_id: "tt1375666".into(),
                series_name: "Inception".into(),
                tmdb_id: 27205,
                season_number: 0,
                episode_number: 0,
                path: "/Movies/Inception (2010)/Inception.mkv".into(),
                emby_date_created: Some(now_iso.clone()),
                emby_date_last_saved: Some(now_iso.clone()),
                seen_at: now_iso.clone(),
                created_at: now_iso.clone(),
                updated_at: now_iso,
            }])
            .await
            .unwrap();
        let (st_c2, created2) = call_api(
            &app,
            "POST",
            "/api/subscriptions",
            &tok,
            Some(json!({
                "media": {
                    "id": 0,
                    "kind": "movie",
                    "tmdb_id": 27205,
                    "imdb_id": "tt1375666",
                    "douban_id": "",
                    "title": "Inception",
                    "original_title": "Inception",
                    "year": 2010,
                    "status": "Released",
                    "release_date": "2010-07-16",
                    "poster_path": "",
                    "backdrop_path": "",
                    "created_at": "",
                    "updated_at": ""
                },
                "target_storage_id": "115"
            })),
        )
        .await;
        assert_eq!(st_c2, StatusCode::OK, "created2={created2}");
        let sub_id2 = created2["id"].as_i64().unwrap();
        let (st_r, rec) = call_api(
            &app,
            "POST",
            &format!("/api/subscriptions/{sub_id2}/reconcile"),
            &tok,
            None,
        )
        .await;
        assert_eq!(st_r, StatusCode::OK, "rec={rec}");
        assert_eq!(rec["report"]["emby_fulfilled"], 1);
        assert_eq!(rec["report"]["new_status"], "completed");

        // 5. Global share-watch-now runs PinnedShareWatcher::watch_all_active_subscriptions
        let (st_w, wres) = call_api(
            &app,
            "POST",
            "/api/subscriptions/share-watch-now",
            &tok,
            None,
        )
        .await;
        assert_eq!(st_w, StatusCode::OK, "wres={wres}");
        assert_eq!(wres["ok"], true);
    }
}
