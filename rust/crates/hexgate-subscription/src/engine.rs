use chrono::{Duration as ChronoDuration, Utc};
use hexgate_core::Result;
use hexgate_db::{MediaItemRow, Store, SubscriptionRow, SubscriptionWantedItemRow};
use serde::{Deserialize, Serialize};
use tracing::info;

use crate::scorer::{score_candidate, CandidateInput, QualityPreference, ScoredCandidate};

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

#[derive(Clone)]
pub struct SubscriptionEngine {
    store: Store,
}

impl SubscriptionEngine {
    pub fn new(store: Store) -> Self {
        Self { store }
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
        self.store.delete_subscription(subscription_id).await
    }

    /// Skip all episodes strictly below `min_episode` in a given season (episode floor).
    pub async fn apply_episode_floor(
        &self,
        subscription_id: i64,
        season: i64,
        min_episode: i64,
    ) -> Result<u64> {
        self.store
            .apply_wanted_episode_floor(subscription_id, season, min_episode)
            .await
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

    /// Match candidates against missing gaps, atomically claim episodes via SQLite UNIQUE lock,
    /// and return winning delivery picks ready for 115 share receive / offline / downloader.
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

        let mut scored: Vec<ScoredCandidate> = candidates
            .iter()
            .map(|c| score_candidate(c, pref))
            .collect();
        scored.sort_by_key(|a| std::cmp::Reverse(a.score));

        for gap in &gaps {
            let matched = scored.iter().find(|c| {
                if gap.season_number == 0 && gap.episode_number == 0 {
                    true
                } else {
                    c.season.map(|s| s as i64) == Some(gap.season_number)
                        && c.episode.map(|e| e as i64) == Some(gap.episode_number)
                }
            });
            let Some(best) = matched else {
                continue;
            };
            let scope_key = format!("tmdb:{tmdb_id}:s{}", gap.season_number);
            let expires_at = (Utc::now() + ChronoDuration::hours(24)).to_rfc3339();
            let claimed = self
                .store
                .try_claim_episode(
                    &scope_key,
                    gap.episode_number,
                    subscription_id,
                    &best.input.fingerprint,
                    &best.input.source_kind,
                    "subscription_engine",
                    Some(&expires_at),
                )
                .await?;
            if claimed {
                report
                    .claimed_episodes
                    .push((gap.season_number, gap.episode_number));
                report.best_candidates.push(best.clone());
            } else {
                report.skipped_already_claimed += 1;
            }
        }
        Ok(report)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use hexgate_db::Database;

    #[tokio::test]
    async fn subscribes_computes_gaps_and_prevents_double_claim() {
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

        // Pause / resume / episode floor / delete lifecycle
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

        let skipped = engine.apply_episode_floor(sub_id, 2, 3).await.unwrap();
        assert_eq!(skipped, 2); // episodes 1 and 2 skipped
        let remaining_gaps = engine.compute_gaps(sub_id).await.unwrap();
        assert_eq!(remaining_gaps.len(), 1);
        assert_eq!(remaining_gaps[0].episode_number, 3);

        let deleted = engine.delete_subscription(sub_id).await.unwrap();
        assert_eq!(deleted, 1);
    }
}
