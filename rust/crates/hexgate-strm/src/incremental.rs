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
    pub ignored_events: usize,
    pub triggered_full_fallback: bool,
    pub strm_reports: Vec<StrmRunReport>,
}

/// Returns `true` if a 115 `/behavior/detail` `event_type` represents a file/directory mutation
/// that can affect STRM generation (upload, copy, move, share receive, mkdir, rename, extract,
/// offline download completion, delete). Includes 23 (copy) and 24 (rename). Non-mutation events
/// (e.g. playback, browse, star) are ignored so they do not trigger redundant full STRM rescans.
pub fn is_strm_relevant_event_type(event_type: i32) -> bool {
    matches!(
        event_type,
        1 | 2 | 5 | 6 | 7 | 14 | 17 | 18 | 19 | 20 | 22 | 23 | 24
    )
}

/// 115 `/behavior/detail` incremental syncer: polls 1 API call per cycle, deduplicates by event_id
/// in SQLite, filters non-mutation events, compares cursors numerically as `i64`, and only triggers
/// STRM refresh when relevant cloud changes occur.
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

        let prev_cursor_raw = self
            .store
            .get_life_event_state(account_key)
            .await?
            .map(|s| s.cursor)
            .unwrap_or_default();
        let has_prev_cursor = !prev_cursor_raw.trim().is_empty();
        let prev_cursor_ts = prev_cursor_raw.trim().parse::<i64>().unwrap_or(0);

        let events = match driver.list_changes(0, 200).await {
            Ok(ev) => ev,
            Err(e) => {
                let _ = self
                    .store
                    .upsert_life_event_state(
                        account_key,
                        binding_generation,
                        &prev_cursor_raw,
                        0,
                        &e.to_string(),
                    )
                    .await;
                return Err(e);
            }
        };

        report.polled_events = events.len();
        let mut newest_ts = prev_cursor_ts;
        let mut relevant_new_count = 0_usize;
        let mut ignored_count = 0_usize;

        let mut pending_relevant_events = Vec::new();
        for ev in &events {
            if ev.update_time > newest_ts {
                newest_ts = ev.update_time;
            }
            // Use strict `<` (not `<=`) so multiple events occurring within the same second are
            // never skipped; exact per-event deduplication is enforced by `mark_life_event_processed`.
            if has_prev_cursor && ev.update_time < prev_cursor_ts {
                continue;
            }
            let ev_id = if ev.id > 0 {
                ev.id.to_string()
            } else {
                format!("{}:{}:{}", ev.update_time, ev.event_type, ev.file_id)
            };
            if is_strm_relevant_event_type(ev.event_type) {
                pending_relevant_events.push((ev_id, ev));
            } else {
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
                    ignored_count += 1;
                }
            }
        }

        // Check which relevant events have not been processed yet (without committing cursor before STRM succeeds).
        let mut unprocessed_relevant = Vec::new();
        for (ev_id, ev) in pending_relevant_events {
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
                relevant_new_count += 1;
                unprocessed_relevant.push((ev_id, ev));
            }
        }

        let newest_cursor = if newest_ts > 0 {
            newest_ts.to_string()
        } else {
            prev_cursor_raw.clone()
        };

        report.new_events = relevant_new_count;
        report.ignored_events = ignored_count;

        if relevant_new_count == 0 && has_prev_cursor {
            self.store
                .upsert_life_event_state(
                    account_key,
                    binding_generation,
                    &newest_cursor,
                    0,
                    "",
                )
                .await?;
            return Ok(report);
        }

        // First boot (empty cursor) or relevant file mutations detected -> run enabled STRM tasks
        // BEFORE advancing cursor so transient task failures retry on the next tick without losing events.
        report.triggered_full_fallback = !has_prev_cursor;
        for task in tasks.iter().filter(|t| t.enabled) {
            match self
                .generator
                .run_task(driver.clone(), global_cfg, task, binding_generation)
                .await
            {
                Ok(r) => report.strm_reports.push(r),
                Err(e) => {
                    // Roll back processed markers for relevant events in this cycle so they are retried.
                    let rollback_ids: Vec<String> = unprocessed_relevant
                        .iter()
                        .map(|(ev_id, _)| ev_id.clone())
                        .collect();
                    let _ = self
                        .store
                        .unmark_life_events_processed(account_key, &rollback_ids)
                        .await;
                    let _ = self
                        .store
                        .upsert_life_event_state(
                            account_key,
                            binding_generation,
                            &prev_cursor_raw,
                            0,
                            &e.to_string(),
                        )
                        .await;
                    return Err(e);
                }
            }
        }

        self.store
            .upsert_life_event_state(
                account_key,
                binding_generation,
                &newest_cursor,
                relevant_new_count as i64,
                "",
            )
            .await?;

        info!(
            account = account_key,
            new_events = relevant_new_count,
            ignored_events = ignored_count,
            tasks = report.strm_reports.len(),
            "incremental STRM sync cycle complete"
        );
        Ok(report)
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;
    use std::path::Path;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Mutex;

    use async_trait::async_trait;
    use hexgate_core::{
        BehaviorEvent, DownloadInfo, EventBus, HexError, SpaceInfo, UploadOutcome, VfsFile, VfsKind,
    };
    use hexgate_db::Database;

    use super::*;

    struct MockIncrementalDriver {
        events: Mutex<Vec<BehaviorEvent>>,
        scan_calls: AtomicUsize,
    }

    #[async_trait]
    impl StorageDriver for MockIncrementalDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "mock-115"
        }
        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            Ok(VfsFile {
                id: "cid-1".into(),
                name: "Movies".into(),
                path: path.into(),
                is_dir: true,
                ..Default::default()
            })
        }
        async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
            Ok(vec![])
        }
        async fn list_flat_tree(
            &self,
            _dir_id: &str,
            _root_path: &str,
            _file_type: Option<u8>,
        ) -> Result<Vec<VfsFile>> {
            self.scan_calls.fetch_add(1, Ordering::SeqCst);
            Ok(vec![VfsFile {
                id: "f1".into(),
                name: "Demo.mkv".into(),
                path: "/Movies/Demo.mkv".into(),
                size: 1024,
                is_dir: false,
                pick_code: "pc1".into(),
                ..Default::default()
            }])
        }
        async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
            Err(HexError::Unsupported("unused".into()))
        }
        async fn mkdir(&self, _parent_id: &str, _name: &str) -> Result<String> {
            Ok("d1".into())
        }
        async fn move_files(&self, _dst: &str, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn batch_rename(&self, _renames: &HashMap<String, String>) -> Result<()> {
            Ok(())
        }
        async fn delete_files(&self, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn upload_file(&self, _p: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
            Err(HexError::Unsupported("unused".into()))
        }
        async fn list_changes(&self, _offset: usize, _limit: usize) -> Result<Vec<BehaviorEvent>> {
            Ok(self.events.lock().unwrap().clone())
        }
        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
    }

    #[tokio::test]
    async fn numeric_cursor_comparison_and_event_type_filtering() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();
        let generator = Arc::new(StrmGenerator::new(store.clone(), EventBus::new(16)));
        let syncer = IncrementalSyncer::new(store.clone(), generator);

        // Seed previous cursor right before 10-digit epoch rollover ("999999999")
        store
            .upsert_life_event_state("acct1", 1, "999999999", 0, "")
            .await
            .unwrap();

        let out_dir = tempfile::tempdir().unwrap();
        let tasks = vec![StrmTaskConfig {
            name: "movies".into(),
            path: "/Movies".into(),
            output_dir: out_dir.path().to_string_lossy().into_owned(),
            enabled: true,
            ..Default::default()
        }];
        let cfg = StrmConfig::default();

        // 1. Non-mutation event (event_type = 8) at ts=1000000000 must advance cursor numerically
        //    without triggering a STRM scan.
        let driver = Arc::new(MockIncrementalDriver {
            events: Mutex::new(vec![BehaviorEvent {
                id: 101,
                event_type: 8,
                file_id: "f1".into(),
                file_name: "Demo.mkv".into(),
                update_time: 1_000_000_000,
                ..Default::default()
            }]),
            scan_calls: AtomicUsize::new(0),
        });
        let r1 = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert_eq!(r1.new_events, 0);
        assert_eq!(r1.ignored_events, 1);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 0);
        let state = store.get_life_event_state("acct1").await.unwrap().unwrap();
        assert_eq!(state.cursor, "1000000000");

        // 2. Real upload event (event_type = 2) at ts=1000000005 MUST trigger STRM sync
        *driver.events.lock().unwrap() = vec![BehaviorEvent {
            id: 102,
            event_type: 2,
            file_id: "f2".into(),
            file_name: "New.mkv".into(),
            update_time: 1_000_000_005,
            ..Default::default()
        }];
        let r2 = syncer
            .poll_and_sync("acct1", 1, driver.clone(), &cfg, &tasks)
            .await
            .unwrap();
        assert_eq!(r2.new_events, 1);
        assert_eq!(driver.scan_calls.load(Ordering::SeqCst), 1);
        assert_eq!(r2.strm_reports.len(), 1);
    }
}
