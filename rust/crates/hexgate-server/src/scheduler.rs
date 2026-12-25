//! Unified Tokio background scheduler:
//! - Periodic 115 incremental life-event STRM sync
//! - Due pending-deletion recycle bin purge
//! - Stale playback session GC

use std::time::Duration;

use tokio::task::JoinHandle;
use tracing::{debug, warn};

use crate::state::AppState;

pub fn spawn_background_scheduler(state: AppState) -> JoinHandle<()> {
    tokio::spawn(async move {
        let mut tick_gc = tokio::time::interval(Duration::from_secs(60));
        let mut tick_incremental = tokio::time::interval(Duration::from_secs(120));
        let mut tick_purge = tokio::time::interval(Duration::from_secs(600));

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
                                Ok(rep) if rep.new_events > 0 => {
                                    debug!(events = rep.new_events, "incremental 115 sync processed events");
                                }
                                Err(e) => warn!(error = %e, "incremental 115 sync tick failed"),
                                _ => {}
                            }
                        }
                    }
                }
                _ = tick_purge.tick() => {
                    if let Ok(purged) = state.services.filemanager.purge_due_deletions(100).await {
                        if purged > 0 {
                            debug!(purged, "purged due pending deletions");
                        }
                    }
                }
            }
        }
    })
}
