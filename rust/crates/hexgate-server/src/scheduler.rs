//! Unified Tokio background scheduler:
//! - Periodic 115 incremental life-event STRM sync (+ automatic Lux / Emby library refresh)
//! - Periodic active subscription source search & delivery sweep
//! - Due pending-deletion recycle bin purge
//! - Stale playback session GC

use std::collections::BTreeSet;
use std::sync::Arc;
use std::time::{Duration, Instant};

use hexgate_sources::{ResourceSource, SearchQuery};
use hexgate_strm::StrmRunReport;
use hexgate_subscription::QualityPreference;
use tokio::task::JoinHandle;
use tracing::{debug, info, warn};

use crate::routes::organizer_sub::execute_subscription_dispatch;
use crate::state::AppState;

/// Trigger best-effort Lux / Emby library notifications whenever STRM files were written or pruned.
pub(crate) async fn notify_media_servers_if_changed(state: &AppState, reports: &[StrmRunReport]) {
    let changed_tasks: BTreeSet<&str> = reports
        .iter()
        .filter(|r| r.strm_written > 0 || r.orphans_deleted > 0)
        .map(|r| r.task_name.as_str())
        .collect();
    if changed_tasks.is_empty() {
        return;
    }
    let (lux_cfg, emby_cfg, changed_dirs) = {
        let cfg = state.config.read();
        let dirs: Vec<String> = cfg
            .strm
            .tasks
            .iter()
            .filter(|t| changed_tasks.contains(t.name.as_str()) && !t.output_dir.trim().is_empty())
            .map(|t| t.output_dir.clone())
            .collect();
        (cfg.lux.clone(), cfg.emby.clone(), dirs)
    };
    if lux_cfg.enabled
        && let Err(e) = state.notifier.notify_lux(&lux_cfg, None).await
    {
        warn!(error = %e, "failed to notify Lux after incremental STRM sync");
    }
    if !emby_cfg.url.is_empty()
        && !emby_cfg.api_key.is_empty()
        && let Err(e) = state.notifier.notify_emby_paths(&emby_cfg, &changed_dirs).await
    {
        warn!(error = %e, "failed to notify Emby after incremental STRM sync");
    }
}

/// Poll registered resource sources for all active subscriptions with missing gaps and dispatch winners.
pub(crate) async fn run_subscription_sweep(state: &AppState) -> usize {
    if !state.config.read().subscription.enabled || state.sources.is_empty() {
        return 0;
    }
    let subs = match state.store.list_subscriptions().await {
        Ok(rows) => rows,
        Err(e) => {
            warn!(error = %e, "subscription sweep failed to list subscriptions");
            return 0;
        }
    };
    let sources: Vec<Arc<dyn ResourceSource>> =
        state.sources.iter().map(|e| e.value().clone()).collect();
    let pref = QualityPreference::default();
    let mut total_delivered = 0usize;

    for sub in subs.into_iter().filter(|s| s.status == "active") {
        let gaps = match state.subscription.compute_gaps(sub.id).await {
            Ok(g) if !g.is_empty() => g,
            _ => continue,
        };
        let Ok(Some(media)) = state.store.get_media_item(sub.media_item_id).await else {
            continue;
        };
        // Collect all distinct seasons that have gaps so an incomplete S01 never starves S02+.
        let distinct_seasons: Vec<Option<i32>> = {
            let seasons: BTreeSet<i32> = gaps
                .iter()
                .filter_map(|g| (g.season_number > 0).then_some(g.season_number as i32))
                .collect();
            if seasons.is_empty() {
                vec![None]
            } else {
                seasons.into_iter().map(Some).collect()
            }
        };

        let mut candidates = Vec::new();
        for season in distinct_seasons {
            let query = SearchQuery {
                keyword: media.title.clone(),
                tmdb_id: (media.tmdb_id > 0).then_some(media.tmdb_id),
                imdb_id: (!media.imdb_id.trim().is_empty()).then_some(media.imdb_id.clone()),
                media_type: media.kind.clone(),
                season,
                episode: None,
            };
            for src in &sources {
                match src.search(&query).await {
                    Ok(mut found) => candidates.append(&mut found),
                    Err(e) => {
                        warn!(source = src.id(), ?season, error = %e, "subscription source search failed");
                    }
                }
            }
        }
        if candidates.is_empty() {
            continue;
        }
        match execute_subscription_dispatch(state, sub.id, media.tmdb_id, &candidates, &pref).await
        {
            Ok(outcome) => {
                total_delivered += outcome.delivered_count;
                if outcome.delivered_count > 0 || outcome.failed_count > 0 {
                    info!(
                        subscription_id = sub.id,
                        delivered = outcome.delivered_count,
                        failed = outcome.failed_count,
                        "subscription sweep dispatched candidates"
                    );
                }
            }
            Err(e) => warn!(subscription_id = sub.id, error = %e, "subscription sweep dispatch failed"),
        }
    }
    total_delivered
}

pub fn spawn_background_scheduler(state: AppState) -> JoinHandle<()> {
    tokio::spawn(async move {
        let mut tick_gc = tokio::time::interval(Duration::from_secs(60));
        let mut tick_incremental = tokio::time::interval(Duration::from_secs(120));
        let mut tick_purge = tokio::time::interval(Duration::from_secs(600));
        let mut last_sub_sweep = Instant::now();

        // Skip immediate startup ticks to keep boot fast and minimal-request friendly.
        tick_gc.tick().await;
        tick_incremental.tick().await;
        tick_purge.tick().await;

        loop {
            tokio::select! {
                _ = tick_gc.tick() => {
                    let evicted = state.services.monitor.gc_stale_sessions();
                    if evicted > 0 {
                        debug!(evicted, "gc evicted stale playback sessions");
                    }
                    if let Ok(expired_orders) = state.services.payment.expire_unpaid_orders(100).await
                        && expired_orders > 0
                    {
                        debug!(expired_orders, "expired unpaid payment orders and released holds");
                    }
                    if let Ok(refunded_coupons) = state.services.economy.refund_expired_coupons(100).await
                        && refunded_coupons > 0
                    {
                        debug!(refunded_coupons, "refunded expired user red packets");
                    }
                    let (sub_enabled, interval_mins) = {
                        let cfg = state.config.read();
                        (cfg.subscription.enabled, cfg.subscription.check_interval_minutes.max(1))
                    };
                    if sub_enabled
                        && last_sub_sweep.elapsed() >= Duration::from_secs(interval_mins * 60)
                    {
                        last_sub_sweep = Instant::now();
                        let delivered = run_subscription_sweep(&state).await;
                        if delivered > 0 {
                            debug!(delivered, "periodic subscription sweep delivered episodes");
                        }
                    }
                }
                _ = tick_incremental.tick() => {
                    if let Some(driver) = state.pool115.primary_driver() {
                        let (strm_cfg, tasks) = {
                            let cfg = state.config.read();
                            (cfg.strm.clone(), cfg.strm.tasks.clone())
                        };
                        if !tasks.is_empty() {
                            match state
                                .incremental
                                .poll_and_sync("primary", 1, driver, &strm_cfg, &tasks)
                                .await
                            {
                                Ok(rep) => {
                                    if rep.new_events > 0 {
                                        debug!(
                                            events = rep.new_events,
                                            ignored = rep.ignored_events,
                                            "incremental 115 sync processed events"
                                        );
                                    }
                                    notify_media_servers_if_changed(&state, &rep.strm_reports).await;
                                }
                                Err(e) => warn!(error = %e, "incremental 115 sync tick failed"),
                            }
                        }
                    }
                }
                _ = tick_purge.tick() => {
                    if let Ok(purged) = state.services.filemanager.purge_due_deletions(100).await
                        && purged > 0 {
                            debug!(purged, "purged due pending deletions");
                        }
                }
            }
        }
    })
}
