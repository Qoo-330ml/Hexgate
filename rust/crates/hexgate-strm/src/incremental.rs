use std::sync::Arc;

use hexgate_core::{Result, StorageDriver, StrmConfig, StrmTaskConfig};
use hexgate_db::Store;
use serde::{Deserialize, Serialize};
use tracing::info;

use crate::generator::{StrmGenerator, StrmRunReport};

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct IncrementalReport {
    pub account_key: String,
    pub polled_events: usize,
    pub new_events: usize,
    pub triggered_full_fallback: bool,
    pub strm_reports: Vec<StrmRunReport>,
}

/// 115 `/behavior/detail` incremental syncer: polls 1 API call per cycle, deduplicates by event_id
/// in SQLite, and only triggers STRM refresh when relevant cloud changes occur.
#[derive(Clone)]
pub struct IncrementalSyncer {
    store: Store,
    generator: Arc<StrmGenerator>,
}

impl IncrementalSyncer {
    pub fn new(store: Store, generator: Arc<StrmGenerator>) -> Self {
        Self { store, generator }
    }

    pub async fn poll_and_sync(
        &self,
        account_key: &str,
        binding_generation: i64,
        driver: Arc<dyn StorageDriver>,
        global_cfg: &StrmConfig,
        tasks: &[StrmTaskConfig],
    ) -> Result<IncrementalReport> {
        let mut report = IncrementalReport {
            account_key: account_key.to_owned(),
            ..Default::default()
        };

        let prev_cursor = self
            .store
            .get_life_event_state(account_key)
            .await?
            .map(|s| s.cursor)
            .unwrap_or_default();

        let events = match driver.list_changes(0, 200).await {
            Ok(ev) => ev,
            Err(e) => {
                let _ = self
                    .store
                    .upsert_life_event_state(
                        account_key,
                        binding_generation,
                        &prev_cursor,
                        0,
                        &e.to_string(),
                    )
                    .await;
                return Err(e);
            }
        };

        report.polled_events = events.len();
        let mut newest_cursor = prev_cursor.clone();
        let mut new_count = 0_usize;

        for ev in &events {
            let ev_id = ev.id.to_string();
            if newest_cursor.is_empty() || ev.update_time.to_string() > newest_cursor {
                newest_cursor = ev.update_time.to_string();
            }
            if !prev_cursor.is_empty() && ev.update_time.to_string() <= prev_cursor {
                continue;
            }
            let is_new = self
                .store
                .mark_life_event_processed(
                    account_key,
                    &ev_id,
                    &ev.event_type.to_string(),
                    &ev.file_id,
                    &ev.file_name,
                )
                .await?;
            if is_new {
                new_count += 1;
            }
        }

        report.new_events = new_count;
        self.store
            .upsert_life_event_state(
                account_key,
                binding_generation,
                &newest_cursor,
                new_count as i64,
                "",
            )
            .await?;

        if new_count == 0 && !prev_cursor.is_empty() {
            return Ok(report);
        }

        // First boot (empty cursor) or new changes detected -> run enabled STRM tasks
        report.triggered_full_fallback = prev_cursor.is_empty();
        for task in tasks.iter().filter(|t| t.enabled) {
            let r = self
                .generator
                .run_task(driver.clone(), global_cfg, task, binding_generation)
                .await?;
            report.strm_reports.push(r);
        }

        info!(
            account = account_key,
            new_events = new_count,
            tasks = report.strm_reports.len(),
            "incremental STRM sync cycle complete"
        );
        Ok(report)
    }
}
