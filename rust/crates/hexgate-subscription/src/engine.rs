//! Subscription engine: lifecycle, Go-aligned `apply_episode_floor` & `apply_episode_cap`,
//! 3-source gap reconciliation (`emby_shadow_episodes` + `organizer_records` + Emby movie library),
//! `active <-> completed` status state machine, and L1-identity-guarded dispatch planning.

use std::collections::{BTreeMap, HashMap, HashSet};

use async_trait::async_trait;
use chrono::{DateTime, Duration as ChronoDuration, Utc};
use hexgate_core::{HexError, Result};
use hexgate_db::{
    MediaItemRow, MediaSeasonRow, OrganizerRecordQuery, Store, SubscriptionActivityRow,
    SubscriptionRow, SubscriptionWantedItemRow,
};
use serde::{Deserialize, Serialize};
use tracing::info;

use crate::identity::{
    match_candidate_to_pending_units, match_prepared_identity, parse_candidate,
    prepare_media_identity, CandidateIdentityInput, IdentityTwin, MediaIdentity,
};
use crate::orchestrator::{classify_resource_link, is_third_party_cloud_share};
use crate::ruleset::{evaluate_rule_set_for_media, load_rule_set_by_id};
use crate::schedules::{sync_schedule_obligations, DEFAULT_MOVIE_GRACE_DAYS};
use crate::scorer::{score_candidate, CandidateInput, QualityPreference, ScoredCandidate};
use crate::shares::has_active_part_followup_window;

pub const MAX_EPISODE_FLOOR: i64 = 2000;
const SUB_META_USER_KEY: &str = "__subscription_meta__";

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct EpisodeGap {
    pub subscription_id: i64,
    pub media_item_id: i64,
    pub season_number: i64,
    pub episode_number: i64,
    pub status: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SubscriptionDispatchReport {
    pub subscription_id: i64,
    pub gaps_found: usize,
    pub claimed_episodes: Vec<(i64, i64)>,
    pub skipped_already_claimed: usize,
    pub best_candidates: Vec<ScoredCandidate>,
}

/// Optional per-season episode tracking window `[start, end]` (`end = None` means open-ended).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EpisodeCap {
    pub start: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub end: Option<i64>,
}

impl EpisodeCap {
    pub fn covers(&self, ep: i64) -> bool {
        let start = if self.start <= 0 { 1 } else { self.start };
        if ep < start {
            return false;
        }
        if let Some(end) = self.end
            && ep > end
        {
            return false;
        }
        true
    }
}

/// Observed episode count evidence exceeding TMDB metadata (e.g. domestic dramas).
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EpisodeEvidence {
    #[serde(default)]
    pub site_episode: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub site_title: String,
    #[serde(default)]
    pub douban_count: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub dismissed_at: String,
    #[serde(default)]
    pub dismissed_max: i64,
}

/// Un-dismissed user prompt indicating a season has more episodes than TMDB knows.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EpisodeHint {
    pub season_number: i64,
    pub known_count: i64,
    pub floor: i64,
    pub suggested: i64,
    pub site_episode: i64,
    pub site_title: String,
    pub douban_count: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct EpisodeSchedule {
    #[serde(default)]
    pub number: i64,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub air_date: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ExpectedUnit {
    pub season_number: i64,
    pub episode_number: i64,
    pub air_date: String,
    pub is_placeholder: bool,
}

/// Extended L1 identity metadata persisted for a `MediaItemRow`.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct MediaIdentityMeta {
    #[serde(default)]
    pub original_language: String,
    #[serde(default)]
    pub origin_countries: Vec<String>,
    #[serde(default)]
    pub genre_ids: Vec<i32>,
    #[serde(default)]
    pub aliases: Vec<String>,
    #[serde(default)]
    pub identity_twins: Vec<IdentityTwin>,
}

/// Extended per-subscription gap-tracking metadata (floors, caps, evidence).
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SubscriptionGapMeta {
    #[serde(default)]
    pub episode_floors: BTreeMap<i64, i64>,
    #[serde(default)]
    pub episode_caps: BTreeMap<i64, EpisodeCap>,
    #[serde(default)]
    pub episode_evidence: BTreeMap<i64, EpisodeEvidence>,
}

/// Summary of one 3-source reconciliation pass.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ReconcileReport {
    pub subscription_id: i64,
    pub total_in_scope: usize,
    pub fulfilled_count: usize,
    pub emby_fulfilled: usize,
    pub organizer_fulfilled: usize,
    pub missing_count: usize,
    pub previous_status: String,
    pub new_status: String,
    pub created_units: usize,
    pub updated_units: usize,
}

/// Optional Emby movie library existence lookup backend for 3-source reconciliation.
#[async_trait]
pub trait EmbyLibraryLookup: Send + Sync {
    async fn movie_in_emby_library(&self, tmdb_id: i64) -> Result<bool>;
}

/// Default no-op Emby movie lookup.
#[derive(Debug, Default, Clone, Copy)]
pub struct NoopEmbyLibraryLookup;

#[async_trait]
impl EmbyLibraryLookup for NoopEmbyLibraryLookup {
    async fn movie_in_emby_library(&self, _tmdb_id: i64) -> Result<bool> {
        Ok(false)
    }
}

/// Expands `E = (selected_seasons ∩ EpisodeCap[s] ∪ EpisodeFloor[s])` for TV, or `(0, 0)` for movies.
pub fn compute_expected_units(
    media: &MediaItemRow,
    seasons: &[MediaSeasonRow],
    selected_seasons: &[i64],
    follow_future: bool,
    caps: &BTreeMap<i64, EpisodeCap>,
    floors: &BTreeMap<i64, i64>,
    today: DateTime<Utc>,
) -> Vec<ExpectedUnit> {
    if media.kind.eq_ignore_ascii_case("movie") {
        return vec![ExpectedUnit {
            season_number: 0,
            episode_number: 0,
            air_date: media.release_date.clone(),
            is_placeholder: false,
        }];
    }

    let mut season_map: HashMap<i64, &MediaSeasonRow> = HashMap::new();
    for sc in seasons {
        if sc.season_number >= 0 {
            season_map.insert(sc.season_number, sc);
        }
    }

    let mut target_seasons: HashSet<i64> = HashSet::new();
    for &sn in selected_seasons {
        if sn >= 0 {
            target_seasons.insert(sn);
        }
    }
    if follow_future {
        let today_str = today.format("%Y-%m-%d").to_string();
        for sc in seasons {
            if sc.season_number <= 0 {
                continue;
            }
            if !sc.air_date.is_empty() && sc.air_date >= today_str {
                target_seasons.insert(sc.season_number);
                continue;
            }
            for ep in parse_season_episodes(&sc.episodes_json) {
                if ep.air_date.is_empty() || ep.air_date >= today_str {
                    target_seasons.insert(sc.season_number);
                    break;
                }
            }
        }
    }
    for (&sn, &fl) in floors {
        if sn >= 0 && fl > 0 {
            target_seasons.insert(sn);
        }
    }
    if target_seasons.is_empty() && selected_seasons.is_empty() && !follow_future {
        for sc in seasons {
            if sc.season_number > 0 {
                target_seasons.insert(sc.season_number);
            }
        }
    }

    let mut sorted_seasons: Vec<i64> = target_seasons.into_iter().collect();
    sorted_seasons.sort_unstable();

    let mut units = Vec::new();
    for sn in sorted_seasons {
        let mut ep_map: HashMap<i64, EpisodeSchedule> = HashMap::new();
        let mut max_known = 0_i64;
        if let Some(sc) = season_map.get(&sn) {
            for ep in parse_season_episodes(&sc.episodes_json) {
                if ep.number > max_known {
                    max_known = ep.number;
                }
                ep_map.insert(ep.number, ep);
            }
            if sc.episode_count > max_known {
                max_known = sc.episode_count;
            }
        }
        if let Some(&fl) = floors.get(&sn) {
            let clamped = fl.min(MAX_EPISODE_FLOOR);
            if clamped > max_known {
                max_known = clamped;
            }
        }
        if max_known <= 0 {
            continue;
        }
        let cap_opt = caps.get(&sn);
        for ep_num in 1..=max_known {
            if let Some(cap) = cap_opt
                && !cap.covers(ep_num)
            {
                continue;
            }
            let known = ep_map.get(&ep_num);
            units.push(ExpectedUnit {
                season_number: sn,
                episode_number: ep_num,
                air_date: known.map(|e| e.air_date.clone()).unwrap_or_default(),
                is_placeholder: known.is_none(),
            });
        }
    }
    units
}

fn parse_season_episodes(raw: &str) -> Vec<EpisodeSchedule> {
    if raw.trim().is_empty() {
        return Vec::new();
    }
    serde_json::from_str(raw).unwrap_or_default()
}

fn is_ongoing_media_status(status: &str) -> bool {
    matches!(
        status.trim().to_ascii_lowercase().as_str(),
        "returning series" | "in production" | "planned"
    )
}

#[derive(Clone)]
pub struct SubscriptionEngine {
    store: Store,
}

impl SubscriptionEngine {
    pub fn new(store: Store) -> Self {
        Self { store }
    }

    pub fn store(&self) -> &Store {
        &self.store
    }

    /// Persist extended L1 identity metadata (aliases, genre_ids, origin_countries, language, twins)
    /// for a media item so `plan_dispatch` and reconciliation have full L1 matching precision.
    pub async fn save_media_identity_meta(
        &self,
        media_item_id: i64,
        meta: &MediaIdentityMeta,
    ) -> Result<()> {
        let json = serde_json::to_string(meta)
            .map_err(|e| HexError::Other(format!("encode media identity meta: {e}")))?;
        self.store
            .put_user_preference(
                SUB_META_USER_KEY,
                &format!("media:{media_item_id}:meta"),
                &json,
            )
            .await
    }

    pub async fn load_media_identity_meta(&self, media_item_id: i64) -> Result<MediaIdentityMeta> {
        let Some(row) = self
            .store
            .get_user_preference(SUB_META_USER_KEY, &format!("media:{media_item_id}:meta"))
            .await?
        else {
            return Ok(MediaIdentityMeta::default());
        };
        Ok(serde_json::from_str(&row.value_json).unwrap_or_default())
    }

    pub async fn save_gap_meta(
        &self,
        subscription_id: i64,
        meta: &SubscriptionGapMeta,
    ) -> Result<()> {
        let json = serde_json::to_string(meta)
            .map_err(|e| HexError::Other(format!("encode subscription gap meta: {e}")))?;
        self.store
            .put_user_preference(
                SUB_META_USER_KEY,
                &format!("sub:{subscription_id}:gap_meta"),
                &json,
            )
            .await
    }

    pub async fn load_gap_meta(&self, subscription_id: i64) -> Result<SubscriptionGapMeta> {
        let Some(row) = self
            .store
            .get_user_preference(SUB_META_USER_KEY, &format!("sub:{subscription_id}:gap_meta"))
            .await?
        else {
            return Ok(SubscriptionGapMeta::default());
        };
        Ok(serde_json::from_str(&row.value_json).unwrap_or_default())
    }

    /// Create or ensure a subscription + initial wanted units (movie = S0E0, tv = S{season}E1..=ep_count).
    pub async fn subscribe_media(
        &self,
        media: &MediaItemRow,
        seasons_episodes: &[(i64, i64)],
        target_storage_id: &str,
    ) -> Result<i64> {
        let media_id = self.store.upsert_media_item(media).await?;
        let sub_id = self
            .store
            .create_subscription(&SubscriptionRow {
                id: 0,
                media_item_id: media_id,
                status: "active".into(),
                selection_mode: "smart".into(),
                rule_set_id: None,
                seasons_json: serde_json::to_string(
                    &seasons_episodes.iter().map(|(s, _)| *s).collect::<Vec<_>>(),
                )
                .unwrap_or_else(|_| "[]".into()),
                follow_future: true,
                target_storage_id: target_storage_id.to_owned(),
                playback_storage_id: target_storage_id.to_owned(),
                organizer_task_index: Some(0),
                strm_task_indexes_json: "[0]".into(),
                upgrade_enabled: false,
                source_ids_json: "[]".into(),
                downloader_id: String::new(),
                last_activity_at: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await?;

        if media.kind == "movie" || seasons_episodes.is_empty() {
            self.store
                .upsert_wanted_item(&SubscriptionWantedItemRow {
                    id: 0,
                    subscription_id: sub_id,
                    media_item_id: media_id,
                    kind: media.kind.clone(),
                    season_number: 0,
                    episode_number: 0,
                    in_scope: true,
                    air_date: media.release_date.clone(),
                    status: "wanted".into(),
                    search_attempts: 0,
                    current_file_path: String::new(),
                    current_storage_id: String::new(),
                    active_info_hash: String::new(),
                    emby_synced: false,
                    grabbed_at: None,
                    fulfilled_at: None,
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await?;
        } else {
            let season_rows: Vec<MediaSeasonRow> = seasons_episodes
                .iter()
                .map(|&(season, ep_count)| MediaSeasonRow {
                    id: 0,
                    media_item_id: media_id,
                    season_number: season,
                    name: format!("Season {season}"),
                    air_date: media.release_date.clone(),
                    episode_count: ep_count,
                    episodes_json: "[]".into(),
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .collect();
            let _ = self
                .store
                .upsert_media_seasons(media_id, &season_rows)
                .await;

            for &(season, ep_count) in seasons_episodes {
                for ep in 1..=ep_count {
                    self.store
                        .upsert_wanted_item(&SubscriptionWantedItemRow {
                            id: 0,
                            subscription_id: sub_id,
                            media_item_id: media_id,
                            kind: media.kind.clone(),
                            season_number: season,
                            episode_number: ep,
                            in_scope: true,
                            air_date: String::new(),
                            status: "wanted".into(),
                            search_attempts: 0,
                            current_file_path: String::new(),
                            current_storage_id: String::new(),
                            active_info_hash: String::new(),
                            emby_synced: false,
                            grabbed_at: None,
                            fulfilled_at: None,
                            created_at: String::new(),
                            updated_at: String::new(),
                        })
                        .await?;
                }
            }
        }

        info!(subscription_id = sub_id, title = %media.title, "subscription created");
        Ok(sub_id)
    }

    pub async fn pause_subscription(&self, subscription_id: i64) -> Result<()> {
        self.store
            .update_subscription_status(subscription_id, "paused")
            .await
    }

    pub async fn resume_subscription(&self, subscription_id: i64) -> Result<()> {
        self.store
            .update_subscription_status(subscription_id, "active")
            .await
    }

    pub async fn delete_subscription(&self, subscription_id: i64) -> Result<u64> {
        let _ = self
            .store
            .delete_user_preference(SUB_META_USER_KEY, &format!("sub:{subscription_id}:gap_meta"))
            .await;
        let _ = self
            .store
            .delete_user_preference(
                SUB_META_USER_KEY,
                &format!("sub:{subscription_id}:pinned_shares"),
            )
            .await;
        self.store.delete_subscription(subscription_id).await
    }

    /// Confirms a season has AT LEAST `min_episode` (floor) episodes (Go `ApplyEpisodeFloor` semantics — FIX P0-13).
    ///
    /// Never deletes or skips existing valid episodes below `min_episode`!
    /// Instead, expands missing placeholder `wanted` items `1..=min_episode` (reconciling against
    /// `emby_shadow_episodes` and `organizer_records` so already-owned episodes stay `fulfilled`),
    /// persists the floor, re-activates `completed` subscriptions if new gaps open, and returns
    /// the number of newly expanded placeholder wanted items.
    pub async fn apply_episode_floor(
        &self,
        subscription_id: i64,
        season: i64,
        min_episode: i64,
    ) -> Result<u64> {
        if season < 0 {
            return Err(HexError::InvalidInput("invalid season number".into()));
        }
        if min_episode <= 0 || min_episode > MAX_EPISODE_FLOOR {
            return Err(HexError::InvalidInput(format!(
                "episode floor must be in 1..={MAX_EPISODE_FLOOR}"
            )));
        }
        let sub = self
            .store
            .get_subscription(subscription_id)
            .await?
            .ok_or_else(|| {
                HexError::NotFound(format!("subscription {subscription_id} not found"))
            })?;
        let media = self
            .store
            .get_media_item(sub.media_item_id)
            .await?
            .ok_or_else(|| {
                HexError::NotFound(format!("media_item {} not found", sub.media_item_id))
            })?;

        let mut meta = self.load_gap_meta(subscription_id).await?;
        meta.episode_floors.insert(season, min_episode);
        self.save_gap_meta(subscription_id, &meta).await?;

        let existing = self.store.list_wanted_items(subscription_id).await?;
        let existing_set: HashSet<(i64, i64)> = existing
            .iter()
            .map(|w| (w.season_number, w.episode_number))
            .collect();

        // Check Emby shadow + organizer records so newly expanded placeholders already in library become fulfilled.
        let emby_owned = self.load_emby_owned_map(&media, None).await?;
        let org_owned = self.load_organizer_owned_map(&media).await?;
        let now_str = Utc::now().to_rfc3339();
        let cap_opt = meta.episode_caps.get(&season);

        let mut expanded = 0_u64;
        for ep in 1..=min_episode {
            if let Some(cap) = cap_opt
                && !cap.covers(ep)
            {
                continue;
            }
            if existing_set.contains(&(season, ep)) {
                continue;
            }
            let (status, emby_synced, file_path, fulfilled_at) =
                if let Some(sh_path) = emby_owned.get(&(season, ep)) {
                    (
                        "fulfilled".to_owned(),
                        true,
                        sh_path.clone(),
                        Some(now_str.clone()),
                    )
                } else if let Some(org_path) = org_owned.get(&(season, ep)) {
                    (
                        "fulfilled".to_owned(),
                        false,
                        org_path.clone(),
                        Some(now_str.clone()),
                    )
                } else {
                    ("wanted".to_owned(), false, String::new(), None)
                };

            self.store
                .upsert_wanted_item(&SubscriptionWantedItemRow {
                    id: 0,
                    subscription_id,
                    media_item_id: media.id,
                    kind: media.kind.clone(),
                    season_number: season,
                    episode_number: ep,
                    in_scope: true,
                    air_date: String::new(),
                    status,
                    search_attempts: 0,
                    current_file_path: file_path,
                    current_storage_id: sub.target_storage_id.clone(),
                    active_info_hash: String::new(),
                    emby_synced,
                    grabbed_at: None,
                    fulfilled_at,
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await?;
            expanded += 1;
        }

        self.recompute_subscription_status(subscription_id).await?;
        let _ = self
            .store
            .record_subscription_activity(&SubscriptionActivityRow {
                subscription_id,
                event_type: "episode_floor".into(),
                summary: format!(
                    "确认第 {season} 季至少 {min_episode} 集，向上展开 {expanded} 个占位追踪工单"
                ),
                ..Default::default()
            })
            .await;

        Ok(expanded)
    }

    /// Applies an explicit per-season tracking window `[cap.start, cap.end]` (Go `EpisodeCap` semantics):
    /// marks out-of-window episodes `< start` (or `> end`) as `in_scope = false` (skipping open wanted ones
    /// without destroying fulfilled history), and expands missing episodes inside the window when `cap.end` is set.
    pub async fn apply_episode_cap(
        &self,
        subscription_id: i64,
        season: i64,
        cap: EpisodeCap,
    ) -> Result<u64> {
        let sub = self
            .store
            .get_subscription(subscription_id)
            .await?
            .ok_or_else(|| {
                HexError::NotFound(format!("subscription {subscription_id} not found"))
            })?;
        let media = self
            .store
            .get_media_item(sub.media_item_id)
            .await?
            .ok_or_else(|| {
                HexError::NotFound(format!("media_item {} not found", sub.media_item_id))
            })?;

        let mut meta = self.load_gap_meta(subscription_id).await?;
        meta.episode_caps.insert(season, cap);
        self.save_gap_meta(subscription_id, &meta).await?;

        let existing = self.store.list_wanted_items(subscription_id).await?;
        let mut affected = 0_u64;
        let mut seen_eps = HashSet::new();

        for mut w in existing {
            if w.season_number != season || w.episode_number <= 0 {
                continue;
            }
            seen_eps.insert(w.episode_number);
            let should_be_in_scope = cap.covers(w.episode_number);
            if !should_be_in_scope && w.in_scope {
                w.in_scope = false;
                if w.status == "wanted" || w.status == "waiting" || w.status == "awaiting_subtitles"
                {
                    w.status = "skipped".into();
                }
                self.store.upsert_wanted_item(&w).await?;
                affected += 1;
            } else if should_be_in_scope && !w.in_scope {
                w.in_scope = true;
                if w.status == "skipped" {
                    w.status = "wanted".into();
                }
                self.store.upsert_wanted_item(&w).await?;
                affected += 1;
            }
        }

        if let Some(end) = cap.end {
            let start = cap.start.max(1);
            let upper = end.min(MAX_EPISODE_FLOOR);
            for ep in start..=upper {
                if !seen_eps.contains(&ep) {
                    self.store
                        .upsert_wanted_item(&SubscriptionWantedItemRow {
                            id: 0,
                            subscription_id,
                            media_item_id: media.id,
                            kind: media.kind.clone(),
                            season_number: season,
                            episode_number: ep,
                            in_scope: true,
                            air_date: String::new(),
                            status: "wanted".into(),
                            search_attempts: 0,
                            current_file_path: String::new(),
                            current_storage_id: sub.target_storage_id.clone(),
                            active_info_hash: String::new(),
                            emby_synced: false,
                            grabbed_at: None,
                            fulfilled_at: None,
                            created_at: String::new(),
                            updated_at: String::new(),
                        })
                        .await?;
                    affected += 1;
                }
            }
        }

        self.recompute_subscription_status(subscription_id).await?;
        Ok(affected)
    }

    /// Records observed higher episode evidence (from PT/Douban) without mutating wanted items automatically.
    pub async fn record_episode_evidence(
        &self,
        subscription_id: i64,
        season: i64,
        site_ep: i64,
        site_title: &str,
        douban_count: i64,
    ) -> Result<()> {
        if season < 0 || (site_ep <= 0 && douban_count <= 0) {
            return Ok(());
        }
        let mut meta = self.load_gap_meta(subscription_id).await?;
        let ev = meta.episode_evidence.entry(season).or_default();
        let mut changed = false;
        if site_ep > ev.site_episode {
            ev.site_episode = site_ep;
            ev.site_title = site_title.to_owned();
            changed = true;
        }
        if douban_count > ev.douban_count {
            ev.douban_count = douban_count;
            changed = true;
        }
        if changed {
            self.save_gap_meta(subscription_id, &meta).await?;
            self.recompute_subscription_status(subscription_id).await?;
        }
        Ok(())
    }

    /// Dismisses a season's over-episode hint so completed subscriptions can settle cleanly.
    pub async fn dismiss_episode_hint(&self, subscription_id: i64, season: i64) -> Result<()> {
        let mut meta = self.load_gap_meta(subscription_id).await?;
        if let Some(ev) = meta.episode_evidence.get_mut(&season) {
            ev.dismissed_max = ev.site_episode.max(ev.douban_count);
            ev.dismissed_at = Utc::now().to_rfc3339();
            self.save_gap_meta(subscription_id, &meta).await?;
            self.recompute_subscription_status(subscription_id).await?;
        }
        Ok(())
    }

    /// Returns un-dismissed hints where site/douban evidence exceeds known season counts + floors.
    pub async fn pending_episode_hints(&self, subscription_id: i64) -> Result<Vec<EpisodeHint>> {
        let Some(sub) = self.store.get_subscription(subscription_id).await? else {
            return Ok(Vec::new());
        };
        let seasons = self.store.list_media_seasons(sub.media_item_id).await?;
        let meta = self.load_gap_meta(subscription_id).await?;
        Ok(compute_pending_hints(&seasons, &meta))
    }

    /// Full 3-source gap reconciliation (`emby_shadow_episodes` + `organizer_records` [`success`/`succeeded`] + Emby movie library)
    /// and derived `active <-> completed` status state machine (never touches `paused`).
    pub async fn reconcile_subscription(
        &self,
        subscription_id: i64,
        emby_lookup: Option<&dyn EmbyLibraryLookup>,
    ) -> Result<ReconcileReport> {
        let sub = self
            .store
            .get_subscription(subscription_id)
            .await?
            .ok_or_else(|| {
                HexError::NotFound(format!("subscription {subscription_id} not found"))
            })?;
        let media = self
            .store
            .get_media_item(sub.media_item_id)
            .await?
            .ok_or_else(|| {
                HexError::NotFound(format!("media_item {} not found", sub.media_item_id))
            })?;
        let seasons = self.store.list_media_seasons(media.id).await?;
        let meta = self.load_gap_meta(subscription_id).await?;
        let selected_seasons: Vec<i64> =
            serde_json::from_str(&sub.seasons_json).unwrap_or_default();

        let now = Utc::now();
        let now_str = now.to_rfc3339();
        let expected = compute_expected_units(
            &media,
            &seasons,
            &selected_seasons,
            sub.follow_future,
            &meta.episode_caps,
            &meta.episode_floors,
            now,
        );
        let expected_map: HashMap<(i64, i64), ExpectedUnit> = expected
            .iter()
            .map(|u| ((u.season_number, u.episode_number), u.clone()))
            .collect();

        let existing = self.store.list_wanted_items(subscription_id).await?;
        let existing_map: HashMap<(i64, i64), SubscriptionWantedItemRow> = existing
            .into_iter()
            .map(|w| ((w.season_number, w.episode_number), w))
            .collect();

        let emby_owned = self.load_emby_owned_map(&media, emby_lookup).await?;
        let org_owned = self.load_organizer_owned_map(&media).await?;

        let mut created_units = 0_usize;
        let mut updated_units = 0_usize;

        // 1. Non-destructive update of existing wanted items.
        for (&key, orig) in &existing_map {
            let mut row = orig.clone();
            let u_opt = expected_map.get(&key);
            let in_expected = u_opt.is_some();
            let mut changed = false;

            if row.in_scope != in_expected {
                row.in_scope = in_expected;
                changed = true;
            }
            if let Some(u) = u_opt
                && !u.air_date.is_empty()
                && row.air_date != u.air_date
            {
                row.air_date = u.air_date.clone();
                changed = true;
            }
            if in_expected && row.status == "wanted" {
                if let Some(emby_path) = emby_owned.get(&key) {
                    row.status = "fulfilled".into();
                    row.emby_synced = true;
                    if !emby_path.is_empty() {
                        row.current_file_path = emby_path.clone();
                    }
                    row.fulfilled_at = Some(now_str.clone());
                    changed = true;
                } else if let Some(org_path) = org_owned.get(&key) {
                    row.status = "fulfilled".into();
                    if !org_path.is_empty() {
                        row.current_file_path = org_path.clone();
                    }
                    row.fulfilled_at = Some(now_str.clone());
                    changed = true;
                }
            } else if in_expected
                && row.status == "fulfilled"
                && !row.emby_synced
                && let Some(emby_path) = emby_owned.get(&key)
            {
                row.emby_synced = true;
                if row.current_file_path.is_empty() && !emby_path.is_empty() {
                    row.current_file_path = emby_path.clone();
                }
                changed = true;
            }

            if changed {
                self.store.upsert_wanted_item(&row).await?;
                updated_units += 1;
            }
        }

        // 2. Create missing expected wanted items.
        for u in &expected {
            let key = (u.season_number, u.episode_number);
            if existing_map.contains_key(&key) {
                continue;
            }
            let (status, emby_synced, current_file_path, fulfilled_at) =
                if let Some(emby_path) = emby_owned.get(&key) {
                    (
                        "fulfilled".to_owned(),
                        true,
                        emby_path.clone(),
                        Some(now_str.clone()),
                    )
                } else if let Some(org_path) = org_owned.get(&key) {
                    (
                        "fulfilled".to_owned(),
                        false,
                        org_path.clone(),
                        Some(now_str.clone()),
                    )
                } else {
                    ("wanted".to_owned(), false, String::new(), None)
                };

            self.store
                .upsert_wanted_item(&SubscriptionWantedItemRow {
                    id: 0,
                    subscription_id,
                    media_item_id: media.id,
                    kind: media.kind.clone(),
                    season_number: u.season_number,
                    episode_number: u.episode_number,
                    in_scope: true,
                    air_date: u.air_date.clone(),
                    status,
                    search_attempts: 0,
                    current_file_path,
                    current_storage_id: sub.target_storage_id.clone(),
                    active_info_hash: String::new(),
                    emby_synced,
                    grabbed_at: None,
                    fulfilled_at,
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await?;
            created_units += 1;
        }

        let all_wanted = self.store.list_wanted_items(subscription_id).await?;
        let new_status = self.recompute_subscription_status(subscription_id).await?;

        // 3. Sync schedule obligations / movie search schedules.
        let _ = sync_schedule_obligations(
            &self.store,
            &sub,
            &media,
            &seasons,
            &all_wanted,
            DEFAULT_MOVIE_GRACE_DAYS,
            now,
        )
        .await;

        let mut total_in_scope = 0_usize;
        let mut fulfilled_count = 0_usize;
        let mut emby_fulfilled = 0_usize;
        let mut organizer_fulfilled = 0_usize;
        let mut missing_count = 0_usize;
        for w in &all_wanted {
            if !w.in_scope {
                continue;
            }
            total_in_scope += 1;
            if w.status == "fulfilled" {
                fulfilled_count += 1;
                if w.emby_synced {
                    emby_fulfilled += 1;
                } else if org_owned.contains_key(&(w.season_number, w.episode_number)) {
                    organizer_fulfilled += 1;
                }
            } else if w.status != "skipped" {
                missing_count += 1;
            }
        }

        Ok(ReconcileReport {
            subscription_id,
            total_in_scope,
            fulfilled_count,
            emby_fulfilled,
            organizer_fulfilled,
            missing_count,
            previous_status: sub.status,
            new_status,
            created_units,
            updated_units,
        })
    }

    /// Recomputes derived `active <-> completed` status (strictly preserves `paused`).
    pub async fn recompute_subscription_status(&self, subscription_id: i64) -> Result<String> {
        let Some(sub) = self.store.get_subscription(subscription_id).await? else {
            return Ok(String::new());
        };
        if sub.status == "paused" {
            return Ok("paused".to_owned());
        }
        let Some(media) = self.store.get_media_item(sub.media_item_id).await? else {
            return Ok(sub.status);
        };
        let seasons = self.store.list_media_seasons(media.id).await?;
        let wanted = self.store.list_wanted_items(subscription_id).await?;
        let meta = self.load_gap_meta(subscription_id).await?;

        let now = Utc::now();
        let mut has_open = false;
        let mut in_scope_count = 0_usize;
        for w in &wanted {
            if !w.in_scope {
                continue;
            }
            in_scope_count += 1;
            if w.status != "fulfilled" {
                has_open = true;
                break;
            }
            let sel = crate::orchestrator::load_wanted_selection_state(&self.store, w.id).await?;
            if has_active_part_followup_window(&w.status, sel.as_ref(), now) {
                has_open = true;
                break;
            }
        }
        let hints = compute_pending_hints(&seasons, &meta);
        let is_ongoing_tv = media.kind.eq_ignore_ascii_case("tv")
            && sub.follow_future
            && is_ongoing_media_status(&media.status);

        let next_status = if has_open || !hints.is_empty() || is_ongoing_tv || in_scope_count == 0 {
            "active"
        } else {
            "completed"
        };
        if sub.status != next_status {
            self.store
                .update_subscription_status(subscription_id, next_status)
                .await?;
        }
        Ok(next_status.to_owned())
    }

    async fn load_emby_owned_map(
        &self,
        media: &MediaItemRow,
        emby_lookup: Option<&dyn EmbyLibraryLookup>,
    ) -> Result<HashMap<(i64, i64), String>> {
        let mut map = HashMap::new();
        if media.tmdb_id <= 0 {
            return Ok(map);
        }
        if media.kind.eq_ignore_ascii_case("tv") {
            let rows = self
                .store
                .list_emby_shadow_episodes_by_tmdb(media.tmdb_id, None)
                .await?;
            for ep in rows {
                map.insert((ep.season_number, ep.episode_number), ep.path);
            }
        } else if media.kind.eq_ignore_ascii_case("movie")
            && let Some(lookup) = emby_lookup
            && lookup.movie_in_emby_library(media.tmdb_id).await.unwrap_or(false)
        {
            map.insert((0, 0), String::new());
        }
        Ok(map)
    }

    async fn load_organizer_owned_map(
        &self,
        media: &MediaItemRow,
    ) -> Result<HashMap<(i64, i64), String>> {
        let mut map = HashMap::new();
        if media.tmdb_id <= 0 {
            return Ok(map);
        }
        // `query_organizer_records_with_meta` with status="success" matches IN ('success', 'succeeded').
        let (rows, _) = self
            .store
            .query_organizer_records_with_meta(&OrganizerRecordQuery {
                status: Some("success".into()),
                media_type: Some(media.kind.clone()),
                tmdb_id: Some(media.tmdb_id),
                limit: Some(500),
                ..Default::default()
            })
            .await?;
        for r in rows {
            if r.record.message.trim().eq_ignore_ascii_case("dry-run") {
                continue;
            }
            let path = if !r.record.current_path.trim().is_empty() {
                r.record.current_path.trim().to_owned()
            } else {
                r.record.target_path.trim().to_owned()
            };
            if media.kind.eq_ignore_ascii_case("movie") {
                map.entry((0, 0)).or_insert(path);
            } else if r.record.season >= 0 && r.record.episode > 0 {
                map.entry((r.record.season, r.record.episode)).or_insert(path);
            }
        }
        Ok(map)
    }

    pub async fn compute_gaps(&self, subscription_id: i64) -> Result<Vec<EpisodeGap>> {
        let items = self.store.list_wanted_items(subscription_id).await?;
        Ok(items
            .into_iter()
            .filter(|i| i.in_scope && (i.status == "wanted" || i.status == "waiting"))
            .map(|i| EpisodeGap {
                subscription_id: i.subscription_id,
                media_item_id: i.media_item_id,
                season_number: i.season_number,
                episode_number: i.episode_number,
                status: i.status,
            })
            .collect())
    }

    /// Match candidates against missing gaps with full Level-1 identity validation (FIX P0-13:
    /// eliminates blind movie matching!), optional RuleSet hard filtering, Cloud-First link safety,
    /// multi-episode / season-pack expansion with 7-day future air-date guard, and atomic SQLite claims.
    pub async fn plan_dispatch(
        &self,
        subscription_id: i64,
        tmdb_id: i64,
        candidates: &[CandidateInput],
        pref: &QualityPreference,
    ) -> Result<SubscriptionDispatchReport> {
        let gaps = self.compute_gaps(subscription_id).await?;
        let mut report = SubscriptionDispatchReport {
            subscription_id,
            gaps_found: gaps.len(),
            ..Default::default()
        };
        if gaps.is_empty() || candidates.is_empty() {
            return Ok(report);
        }

        let Some(sub) = self.store.get_subscription(subscription_id).await? else {
            return Ok(report);
        };
        let Some(media) = self.store.get_media_item(sub.media_item_id).await? else {
            return Ok(report);
        };
        let seasons = self.store.list_media_seasons(media.id).await?;
        let media_meta = self.load_media_identity_meta(media.id).await?;

        let mut ident = MediaIdentity::from_media_row(&media, &seasons);
        ident.original_language = media_meta.original_language;
        ident.origin_countries = media_meta.origin_countries;
        ident.genre_ids = media_meta.genre_ids;
        ident.aliases = media_meta.aliases;
        ident.identity_twins = media_meta.identity_twins;
        let prepared = prepare_media_identity(ident);

        let bound_rule_set = if let Some(rs_id) = sub.rule_set_id {
            load_rule_set_by_id(&self.store, rs_id).await?
        } else {
            None
        };

        let pending_wanted: Vec<SubscriptionWantedItemRow> = self
            .store
            .list_wanted_items(subscription_id)
            .await?
            .into_iter()
            .filter(|i| i.in_scope && (i.status == "wanted" || i.status == "waiting"))
            .collect();

        let now = Utc::now();
        let target_is_115 = sub.target_storage_id.trim().is_empty()
            || sub.target_storage_id.to_ascii_lowercase().contains("115");

        struct ValidatedCandidate {
            scored: ScoredCandidate,
            matched_coords: HashSet<(i64, i64)>,
            is_cloud: bool,
        }

        let mut validated = Vec::new();
        for c in candidates {
            // Strict link safety: block unsupported third-party cloud shares on 115 target storage.
            let link_kind = classify_resource_link(&c.download_url, &c.source_kind);
            if target_is_115 && is_third_party_cloud_share(link_kind) {
                continue;
            }

            let cand_in = CandidateIdentityInput::from(c);
            let parsed = parse_candidate(&cand_in);
            let id_match = match_prepared_identity(&prepared, &cand_in, &parsed);
            if !id_match.matched {
                continue;
            }

            if let Some(ref rs) = bound_rule_set {
                let verdict = evaluate_rule_set_for_media(&media.kind, &cand_in, &parsed, &rs.spec);
                if !verdict.accepted {
                    continue;
                }
            }

            let matched_units = match_candidate_to_pending_units(
                now,
                &media.kind,
                media.year as i32,
                &cand_in,
                &parsed,
                &id_match,
                &seasons,
                &pending_wanted,
            );
            if matched_units.is_empty() {
                continue;
            }

            let coords: HashSet<(i64, i64)> = matched_units
                .iter()
                .map(|w| (w.season_number, w.episode_number))
                .collect();
            let scored = score_candidate(c, pref);
            let is_cloud = matches!(
                c.source_kind.trim().to_ascii_lowercase().as_str(),
                "hexpool" | "hexpool_rapid" | "115_share" | "cloud_share" | "pansou" | "dian115" | "tg"
            );
            validated.push(ValidatedCandidate {
                scored,
                matched_coords: coords,
                is_cloud,
            });
        }

        // Cloud-First ordering, then descending quality score.
        validated.sort_by(|a, b| {
            b.is_cloud
                .cmp(&a.is_cloud)
                .then_with(|| b.scored.score.cmp(&a.scored.score))
        });

        for gap in &gaps {
            let matched = validated
                .iter()
                .find(|v| v.matched_coords.contains(&(gap.season_number, gap.episode_number)));
            let Some(best) = matched else {
                continue;
            };
            let scope_key = format!("tmdb:{tmdb_id}:s{}", gap.season_number);
            let expires_at = (now + ChronoDuration::hours(24)).to_rfc3339();
            let claimed = self
                .store
                .try_claim_episode(
                    &scope_key,
                    gap.episode_number,
                    subscription_id,
                    &best.scored.input.fingerprint,
                    &best.scored.input.source_kind,
                    "subscription_engine",
                    Some(&expires_at),
                )
                .await?;
            if claimed {
                report
                    .claimed_episodes
                    .push((gap.season_number, gap.episode_number));
                report.best_candidates.push(best.scored.clone());
            } else {
                report.skipped_already_claimed += 1;
            }
        }
        Ok(report)
    }
}

fn compute_pending_hints(
    seasons: &[MediaSeasonRow],
    meta: &SubscriptionGapMeta,
) -> Vec<EpisodeHint> {
    if meta.episode_evidence.is_empty() {
        return Vec::new();
    }
    let mut known_max: HashMap<i64, i64> = HashMap::new();
    for sc in seasons {
        if sc.season_number < 0 {
            continue;
        }
        let mut m = sc.episode_count;
        for ep in parse_season_episodes(&sc.episodes_json) {
            if ep.number > m {
                m = ep.number;
            }
        }
        known_max.insert(sc.season_number, m);
    }

    let mut hints = Vec::new();
    for (&sn, ev) in &meta.episode_evidence {
        let suggested = ev.site_episode.max(ev.douban_count);
        if suggested <= 0 {
            continue;
        }
        let known = known_max.get(&sn).copied().unwrap_or(0);
        let floor = meta.episode_floors.get(&sn).copied().unwrap_or(0);
        let current_cap = known.max(floor);
        if suggested <= current_cap || ev.dismissed_max >= suggested {
            continue;
        }
        hints.push(EpisodeHint {
            season_number: sn,
            known_count: known,
            floor,
            suggested,
            site_episode: ev.site_episode,
            site_title: ev.site_title.clone(),
            douban_count: ev.douban_count,
        });
    }
    hints.sort_by_key(|h| h.season_number);
    hints
}

#[cfg(test)]
mod tests {
    use super::*;
    use hexgate_db::{Database, EmbyShadowEpisodeRow, OrganizerRecordRow};

    struct StaticEmbyMovieLookup {
        has_movie: bool,
    }

    #[async_trait]
    impl EmbyLibraryLookup for StaticEmbyMovieLookup {
        async fn movie_in_emby_library(&self, _tmdb_id: i64) -> Result<bool> {
            Ok(self.has_movie)
        }
    }

    #[tokio::test]
    async fn subscribes_computes_gaps_prevents_double_claim_and_applies_positive_episode_floor() {
        let db = Database::open_in_memory().await.unwrap();
        let engine = SubscriptionEngine::new(db.store().clone());

        let media = MediaItemRow {
            id: 0,
            kind: "tv".into(),
            tmdb_id: 95396,
            imdb_id: "tt11280740".into(),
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
        };
        let sub_id = engine
            .subscribe_media(&media, &[(2, 3)], "115-main")
            .await
            .unwrap();
        let gaps = engine.compute_gaps(sub_id).await.unwrap();
        assert_eq!(gaps.len(), 3);

        let candidates = vec![CandidateInput {
            fingerprint: "fp1".into(),
            source_kind: "tg".into(),
            title: "Severance.S02E01.2160p.WEB-DL.HEVC.中字.mkv".into(),
            download_url: "https://115cdn.com/s/test".into(),
            receive_code: "abcd".into(),
            size_bytes: 3_500_000_000,
            seeders: None,
            hit_and_run: None,
            download_factor: None,
        }];
        let r1 = engine
            .plan_dispatch(sub_id, 95396, &candidates, &QualityPreference::default())
            .await
            .unwrap();
        assert_eq!(r1.claimed_episodes, vec![(2, 1)]);

        // Second concurrent dispatch must skip already claimed episode
        let r2 = engine
            .plan_dispatch(sub_id, 95396, &candidates, &QualityPreference::default())
            .await
            .unwrap();
        assert!(r2.claimed_episodes.is_empty());
        assert_eq!(r2.skipped_already_claimed, 1);

        // Pause / resume lifecycle
        engine.pause_subscription(sub_id).await.unwrap();
        assert_eq!(
            db.store().get_subscription(sub_id).await.unwrap().unwrap().status,
            "paused"
        );
        engine.resume_subscription(sub_id).await.unwrap();
        assert_eq!(
            db.store().get_subscription(sub_id).await.unwrap().unwrap().status,
            "active"
        );

        // Positive Go episode_floor semantics: floor=6 EXPANDS S02E04..S02E06 without deleting E01..E03!
        let expanded = engine.apply_episode_floor(sub_id, 2, 6).await.unwrap();
        assert_eq!(expanded, 3);
        let gaps_after_floor = engine.compute_gaps(sub_id).await.unwrap();
        assert_eq!(gaps_after_floor.len(), 6);
        assert_eq!(
            gaps_after_floor
                .iter()
                .map(|g| g.episode_number)
                .collect::<Vec<_>>(),
            vec![1, 2, 3, 4, 5, 6]
        );

        // EpisodeCap skips episodes below start without deleting valid higher episodes
        let cap_changed = engine
            .apply_episode_cap(
                sub_id,
                2,
                EpisodeCap {
                    start: 3,
                    end: Some(6),
                },
            )
            .await
            .unwrap();
        assert_eq!(cap_changed, 2);
        let remaining_gaps = engine.compute_gaps(sub_id).await.unwrap();
        assert_eq!(
            remaining_gaps
                .iter()
                .map(|g| g.episode_number)
                .collect::<Vec<_>>(),
            vec![3, 4, 5, 6]
        );

        let deleted = engine.delete_subscription(sub_id).await.unwrap();
        assert_eq!(deleted, 1);
    }

    #[tokio::test]
    async fn movie_dispatch_rejects_unrelated_candidate_instead_of_blind_matching() {
        let db = Database::open_in_memory().await.unwrap();
        let engine = SubscriptionEngine::new(db.store().clone());

        let movie = MediaItemRow {
            id: 0,
            kind: "movie".into(),
            tmdb_id: 693134,
            imdb_id: "tt15239678".into(),
            douban_id: String::new(),
            title: "沙丘2".into(),
            original_title: "Dune: Part Two".into(),
            year: 2024,
            status: "Released".into(),
            release_date: "2024-03-01".into(),
            poster_path: String::new(),
            backdrop_path: String::new(),
            created_at: String::new(),
            updated_at: String::new(),
        };
        let sub_id = engine
            .subscribe_media(&movie, &[], "115-main")
            .await
            .unwrap();

        // Completely unrelated movie + wrong year + trailer + quark share must ALL be rejected!
        let bad_candidates = vec![
            CandidateInput {
                fingerprint: "wrong-movie".into(),
                source_kind: "tg".into(),
                title: "Oppenheimer.2023.2160p.BluRay.REMUX.HEVC.中字.mkv".into(),
                download_url: "https://115cdn.com/s/wrong1".into(),
                receive_code: "1234".into(),
                size_bytes: 50_000_000_000,
                seeders: None,
                hit_and_run: None,
                download_factor: None,
            },
            CandidateInput {
                fingerprint: "trailer".into(),
                source_kind: "tg".into(),
                title: "Dune.Part.Two.2024.Trailer.2160p.mkv".into(),
                download_url: "https://115cdn.com/s/tr1".into(),
                receive_code: "1234".into(),
                size_bytes: 500_000_000,
                seeders: None,
                hit_and_run: None,
                download_factor: None,
            },
            CandidateInput {
                fingerprint: "quark".into(),
                source_kind: "pansou".into(),
                title: "Dune.Part.Two.2024.2160p.WEB-DL.HEVC.中字.mkv".into(),
                download_url: "https://pan.quark.cn/s/abc12345".into(),
                receive_code: String::new(),
                size_bytes: 15_000_000_000,
                seeders: None,
                hit_and_run: None,
                download_factor: None,
            },
        ];
        let r_bad = engine
            .plan_dispatch(sub_id, 693134, &bad_candidates, &QualityPreference::default())
            .await
            .unwrap();
        assert!(r_bad.claimed_episodes.is_empty());

        // Real matching 115 candidate succeeds
        let good_candidate = vec![CandidateInput {
            fingerprint: "dune2-ok".into(),
            source_kind: "tg".into(),
            title: "Dune.Part.Two.2024.2160p.WEB-DL.HEVC.中字.mkv".into(),
            download_url: "https://115cdn.com/s/dune2ok".into(),
            receive_code: "8888".into(),
            size_bytes: 18_000_000_000,
            seeders: None,
            hit_and_run: None,
            download_factor: None,
        }];
        let r_good = engine
            .plan_dispatch(sub_id, 693134, &good_candidate, &QualityPreference::default())
            .await
            .unwrap();
        assert_eq!(r_good.claimed_episodes, vec![(0, 0)]);
        assert_eq!(r_good.best_candidates[0].input.fingerprint, "dune2-ok");
    }

    #[tokio::test]
    async fn reconciles_three_sources_emby_shadow_organizer_and_transitions_status() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store().clone();
        let engine = SubscriptionEngine::new(store.clone());

        let tv = MediaItemRow {
            id: 0,
            kind: "tv".into(),
            tmdb_id: 7001,
            imdb_id: String::new(),
            douban_id: String::new(),
            title: "国产热剧".into(),
            original_title: "国产热剧".into(),
            year: 2026,
            status: "Ended".into(),
            release_date: "2026-01-01".into(),
            poster_path: String::new(),
            backdrop_path: String::new(),
            created_at: String::new(),
            updated_at: String::new(),
        };
        let sub_id = engine
            .subscribe_media(&tv, &[(1, 3)], "115")
            .await
            .unwrap();

        // Ep1 & Ep2 in Emby shadow; Ep3 in organizer_records with status="succeeded"
        store
            .upsert_emby_shadow_episodes_batch(&[
                EmbyShadowEpisodeRow {
                    item_id: "emby-1".into(),
                    tmdb_id: 7001,
                    season_number: 1,
                    episode_number: 1,
                    path: "/tv/国产热剧/S01E01.strm".into(),
                    ..Default::default()
                },
                EmbyShadowEpisodeRow {
                    item_id: "emby-2".into(),
                    tmdb_id: 7001,
                    season_number: 1,
                    episode_number: 2,
                    path: "/tv/国产热剧/S01E02.strm".into(),
                    ..Default::default()
                },
            ])
            .await
            .unwrap();
        store
            .insert_organizer_record(&OrganizerRecordRow {
                id: 0,
                pipeline_job_id: 1,
                task_index: 0,
                task_name: "default".into(),
                media_type: "tv".into(),
                status: "succeeded".into(),
                original_name: "S01E03.mkv".into(),
                original_path: "/inbox/S01E03.mkv".into(),
                current_path: "/tv/国产热剧/S01E03.mkv".into(),
                remote_file_id: "fid3".into(),
                pick_code: String::new(),
                sha1: String::new(),
                file_size: 1_000_000,
                target_name: "S01E03.mkv".into(),
                target_path: "/tv/国产热剧/S01E03.mkv".into(),
                tmdb_id: 7001,
                tmdb_title: "国产热剧".into(),
                tmdb_year: 2026,
                season: 1,
                episode: 3,
                quality: "2160p".into(),
                source: "WEB-DL".into(),
                video_codec: "HEVC".into(),
                message: String::new(),
                manual_override: false,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        // All 3 episodes satisfied across Emby shadow + organizer_records -> auto-transitions to completed!
        let rep = engine.reconcile_subscription(sub_id, None).await.unwrap();
        assert_eq!(rep.fulfilled_count, 3);
        assert_eq!(rep.emby_fulfilled, 2);
        assert_eq!(rep.organizer_fulfilled, 1);
        assert_eq!(rep.missing_count, 0);
        assert_eq!(rep.new_status, "completed");

        // Expanding episode floor to 5 re-activates subscription and adds 2 wanted placeholders!
        let expanded = engine.apply_episode_floor(sub_id, 1, 5).await.unwrap();
        assert_eq!(expanded, 2);
        assert_eq!(
            store.get_subscription(sub_id).await.unwrap().unwrap().status,
            "active"
        );
        assert_eq!(engine.compute_gaps(sub_id).await.unwrap().len(), 2);

        // Movie library lookup fulfills movie subscription and marks completed!
        let movie = MediaItemRow {
            id: 0,
            kind: "movie".into(),
            tmdb_id: 88888,
            imdb_id: String::new(),
            douban_id: String::new(),
            title: "Inception".into(),
            original_title: "Inception".into(),
            year: 2010,
            status: "Released".into(),
            release_date: "2010-07-16".into(),
            poster_path: String::new(),
            backdrop_path: String::new(),
            created_at: String::new(),
            updated_at: String::new(),
        };
        let m_sub = engine.subscribe_media(&movie, &[], "115").await.unwrap();
        let lookup = StaticEmbyMovieLookup { has_movie: true };
        let m_rep = engine
            .reconcile_subscription(m_sub, Some(&lookup))
            .await
            .unwrap();
        assert_eq!(m_rep.fulfilled_count, 1);
        assert_eq!(m_rep.new_status, "completed");

        // Paused subscription must remain paused during reconcile & apply_episode_floor
        engine.pause_subscription(sub_id).await.unwrap();
        let paused_rep = engine.reconcile_subscription(sub_id, None).await.unwrap();
        assert_eq!(paused_rep.new_status, "paused");
        let _ = engine.apply_episode_floor(sub_id, 1, 6).await.unwrap();
        assert_eq!(
            store.get_subscription(sub_id).await.unwrap().unwrap().status,
            "paused"
        );
    }
}
