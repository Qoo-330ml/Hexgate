//! High-performance async SQLite repositories with batch transactions.

use chrono::Utc;
use hexgate_core::{HexError, Result};
use sqlx::SqlitePool;

use crate::models::*;

fn db_err(e: sqlx::Error) -> HexError {
    HexError::Other(format!("sqlite error: {e}"))
}

fn now_iso() -> String {
    Utc::now().to_rfc3339()
}

/// Unified repository facade backed by a single WAL-tuned `SqlitePool`.
#[derive(Clone)]
pub struct Store {
    pool: SqlitePool,
}

impl Store {
    pub fn new(pool: SqlitePool) -> Self {
        Self { pool }
    }

    pub fn pool(&self) -> &SqlitePool {
        &self.pool
    }

    // -------------------------------------------------------------------------
    // Path <-> PickCode Cache & Binding Generation
    // -------------------------------------------------------------------------

    pub async fn get_binding_generation(&self, scope_key: &str) -> Result<i64> {
        let row: Option<(i64,)> = sqlx::query_as(
            "SELECT generation FROM binding_generation_states WHERE scope_key = ?",
        )
        .bind(scope_key)
        .fetch_optional(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(row.map(|(g,)| g).unwrap_or(1))
    }

    pub async fn bump_binding_generation(
        &self,
        scope_key: &str,
        account_fingerprint: &str,
        root_path: &str,
        reason: &str,
    ) -> Result<i64> {
        let now = now_iso();
        let mut tx = self.pool.begin().await.map_err(db_err)?;
        let current: Option<(i64,)> = sqlx::query_as(
            "SELECT generation FROM binding_generation_states WHERE scope_key = ?",
        )
        .bind(scope_key)
        .fetch_optional(&mut *tx)
        .await
        .map_err(db_err)?;
        let next = current.map(|(g,)| g + 1).unwrap_or(1);
        sqlx::query(
            r#"INSERT INTO binding_generation_states
               (scope_key, generation, account_fingerprint, root_path, last_bump_reason, updated_at)
               VALUES (?, ?, ?, ?, ?, ?)
               ON CONFLICT(scope_key) DO UPDATE SET
                 generation = excluded.generation,
                 account_fingerprint = excluded.account_fingerprint,
                 root_path = excluded.root_path,
                 last_bump_reason = excluded.last_bump_reason,
                 updated_at = excluded.updated_at"#,
        )
        .bind(scope_key)
        .bind(next)
        .bind(account_fingerprint)
        .bind(root_path)
        .bind(reason)
        .bind(&now)
        .execute(&mut *tx)
        .await
        .map_err(db_err)?;
        tx.commit().await.map_err(db_err)?;
        Ok(next)
    }

    pub async fn upsert_path_pickcodes_batch(
        &self,
        entries: &[(String, String)],
        binding_generation: i64,
    ) -> Result<usize> {
        if entries.is_empty() {
            return Ok(0);
        }
        let now = now_iso();
        let mut tx = self.pool.begin().await.map_err(db_err)?;
        for (path, pick_code) in entries {
            sqlx::query(
                r#"INSERT INTO path_pickcode (path, pick_code, binding_generation, updated_at)
                   VALUES (?, ?, ?, ?)
                   ON CONFLICT(path) DO UPDATE SET
                     pick_code = excluded.pick_code,
                     binding_generation = excluded.binding_generation,
                     updated_at = excluded.updated_at"#,
            )
            .bind(path)
            .bind(pick_code)
            .bind(binding_generation)
            .bind(&now)
            .execute(&mut *tx)
            .await
            .map_err(db_err)?;
        }
        tx.commit().await.map_err(db_err)?;
        Ok(entries.len())
    }

    pub async fn get_pickcode_by_path(
        &self,
        path: &str,
        min_generation: i64,
    ) -> Result<Option<String>> {
        let row: Option<(String,)> = sqlx::query_as(
            "SELECT pick_code FROM path_pickcode WHERE path = ? AND binding_generation >= ?",
        )
        .bind(path)
        .bind(min_generation)
        .fetch_optional(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(row.map(|(pc,)| pc))
    }

    pub async fn get_path_by_pickcode(&self, pick_code: &str) -> Result<Option<String>> {
        let row: Option<(String,)> =
            sqlx::query_as("SELECT path FROM path_pickcode WHERE pick_code = ? ORDER BY id DESC LIMIT 1")
                .bind(pick_code)
                .fetch_optional(&self.pool)
                .await
                .map_err(db_err)?;
        Ok(row.map(|(p,)| p))
    }

    pub async fn upsert_remote_files_batch(&self, rows: &[RemoteFileCacheRow]) -> Result<usize> {
        if rows.is_empty() {
            return Ok(0);
        }
        let now = now_iso();
        let mut tx = self.pool.begin().await.map_err(db_err)?;
        for r in rows {
            sqlx::query(
                r#"INSERT INTO remote_file_cache
                   (driver_name, parent_path, path, file_id, parent_id, name, is_dir, size, modified_at, pick_code, sha1, updated_at)
                   VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                   ON CONFLICT(driver_name, path) DO UPDATE SET
                     parent_path = excluded.parent_path,
                     file_id = excluded.file_id,
                     parent_id = excluded.parent_id,
                     name = excluded.name,
                     is_dir = excluded.is_dir,
                     size = excluded.size,
                     modified_at = excluded.modified_at,
                     pick_code = excluded.pick_code,
                     sha1 = excluded.sha1,
                     updated_at = excluded.updated_at"#,
            )
            .bind(&r.driver_name)
            .bind(&r.parent_path)
            .bind(&r.path)
            .bind(&r.file_id)
            .bind(&r.parent_id)
            .bind(&r.name)
            .bind(r.is_dir)
            .bind(r.size)
            .bind(r.modified_at)
            .bind(&r.pick_code)
            .bind(&r.sha1)
            .bind(&now)
            .execute(&mut *tx)
            .await
            .map_err(db_err)?;
        }
        tx.commit().await.map_err(db_err)?;
        Ok(rows.len())
    }

    // -------------------------------------------------------------------------
    // STRM Task History, Life Events & Incremental Baselines
    // -------------------------------------------------------------------------

    pub async fn create_strm_task_record(
        &self,
        task_name: &str,
        binding_generation: i64,
    ) -> Result<i64> {
        let now = now_iso();
        let res = sqlx::query(
            r#"INSERT INTO strm_task_records
               (task_name, binding_generation, status, started_at, created_at, updated_at)
               VALUES (?, ?, 'running', ?, ?, ?)"#,
        )
        .bind(task_name)
        .bind(binding_generation)
        .bind(&now)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(res.last_insert_rowid())
    }

    pub async fn finish_strm_task_record(
        &self,
        id: i64,
        status: &str,
        total_files: i64,
        processed_files: i64,
        error_message: &str,
    ) -> Result<()> {
        let now = now_iso();
        sqlx::query(
            r#"UPDATE strm_task_records
               SET status = ?, total_files = ?, processed_files = ?, error_message = ?,
                   completed_at = ?, updated_at = ?
               WHERE id = ?"#,
        )
        .bind(status)
        .bind(total_files)
        .bind(processed_files)
        .bind(error_message)
        .bind(&now)
        .bind(&now)
        .bind(id)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(())
    }

    pub async fn list_strm_task_records(&self, limit: i64) -> Result<Vec<StrmTaskRecordRow>> {
        sqlx::query_as(
            "SELECT * FROM strm_task_records ORDER BY id DESC LIMIT ?",
        )
        .bind(limit.clamp(1, 500))
        .fetch_all(&self.pool)
        .await
        .map_err(db_err)
    }

    pub async fn get_life_event_state(&self, account_key: &str) -> Result<Option<StrmLifeEventStateRow>> {
        sqlx::query_as("SELECT * FROM strm_life_event_state WHERE account_key = ?")
            .bind(account_key)
            .fetch_optional(&self.pool)
            .await
            .map_err(db_err)
    }

    pub async fn upsert_life_event_state(
        &self,
        account_key: &str,
        binding_generation: i64,
        cursor: &str,
        events_delta: i64,
        last_error: &str,
    ) -> Result<()> {
        let now = now_iso();
        let failed = !last_error.is_empty();
        sqlx::query(
            r#"INSERT INTO strm_life_event_state
               (account_key, binding_generation, cursor, last_poll_at, last_event_at, last_error,
                consecutive_failures, events_processed_total, updated_at)
               VALUES (?, ?, ?, ?, CASE WHEN ? > 0 THEN ? ELSE NULL END, ?, ?, ?, ?)
               ON CONFLICT(account_key) DO UPDATE SET
                 binding_generation = excluded.binding_generation,
                 cursor = CASE WHEN excluded.cursor <> '' THEN excluded.cursor ELSE strm_life_event_state.cursor END,
                 last_poll_at = excluded.last_poll_at,
                 last_event_at = CASE WHEN ? > 0 THEN ? ELSE strm_life_event_state.last_event_at END,
                 last_error = excluded.last_error,
                 consecutive_failures = CASE WHEN ? THEN strm_life_event_state.consecutive_failures + 1 ELSE 0 END,
                 events_processed_total = strm_life_event_state.events_processed_total + ?,
                 updated_at = excluded.updated_at"#,
        )
        .bind(account_key)
        .bind(binding_generation)
        .bind(cursor)
        .bind(&now)
        .bind(events_delta)
        .bind(&now)
        .bind(last_error)
        .bind(if failed { 1_i64 } else { 0_i64 })
        .bind(events_delta)
        .bind(&now)
        .bind(events_delta)
        .bind(&now)
        .bind(failed)
        .bind(events_delta)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(())
    }

    /// Returns `true` if the event is newly marked processed (idempotent dedupe).
    pub async fn mark_life_event_processed(
        &self,
        account_key: &str,
        event_id: &str,
        event_kind: &str,
        remote_id: &str,
        file_name: &str,
    ) -> Result<bool> {
        let now = now_iso();
        let res = sqlx::query(
            r#"INSERT OR IGNORE INTO strm_life_event_processed
               (account_key, event_id, event_kind, remote_id, file_name, processed_at)
               VALUES (?, ?, ?, ?, ?, ?)"#,
        )
        .bind(account_key)
        .bind(event_id)
        .bind(event_kind)
        .bind(remote_id)
        .bind(file_name)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(res.rows_affected() > 0)
    }

    pub async fn save_strm_baseline(&self, row: &StrmIncrementalBaselineRow) -> Result<()> {
        let now = now_iso();
        sqlx::query(
            r#"INSERT INTO strm_incremental_baselines
               (task_key, account_key, root_path, output_dir, binding_generation, cursor, root_cid,
                last_full_sync_at, snapshot_gzip, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(task_key) DO UPDATE SET
                 account_key = excluded.account_key,
                 root_path = excluded.root_path,
                 output_dir = excluded.output_dir,
                 binding_generation = excluded.binding_generation,
                 cursor = excluded.cursor,
                 root_cid = excluded.root_cid,
                 last_full_sync_at = excluded.last_full_sync_at,
                 snapshot_gzip = excluded.snapshot_gzip,
                 updated_at = excluded.updated_at"#,
        )
        .bind(&row.task_key)
        .bind(&row.account_key)
        .bind(&row.root_path)
        .bind(&row.output_dir)
        .bind(row.binding_generation)
        .bind(&row.cursor)
        .bind(&row.root_cid)
        .bind(&row.last_full_sync_at)
        .bind(&row.snapshot_gzip)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(())
    }

    pub async fn get_strm_baseline(&self, task_key: &str) -> Result<Option<StrmIncrementalBaselineRow>> {
        sqlx::query_as("SELECT * FROM strm_incremental_baselines WHERE task_key = ?")
            .bind(task_key)
            .fetch_optional(&self.pool)
            .await
            .map_err(db_err)
    }

    // -------------------------------------------------------------------------
    // Upload Records & Pending Deletion Guard
    // -------------------------------------------------------------------------

    pub async fn insert_upload_record(&self, row: &UploadRecordRow) -> Result<i64> {
        let now = now_iso();
        let res = sqlx::query(
            r#"INSERT INTO upload_records
               (task_name, driver_name, binding_generation, file_name, file_path, remote_path,
                file_size, sha1, ed2k, status, upload_type, message, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"#,
        )
        .bind(&row.task_name)
        .bind(&row.driver_name)
        .bind(row.binding_generation)
        .bind(&row.file_name)
        .bind(&row.file_path)
        .bind(&row.remote_path)
        .bind(row.file_size)
        .bind(&row.sha1)
        .bind(&row.ed2k)
        .bind(&row.status)
        .bind(&row.upload_type)
        .bind(&row.message)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(res.last_insert_rowid())
    }

    pub async fn list_upload_records(&self, limit: i64) -> Result<Vec<UploadRecordRow>> {
        sqlx::query_as("SELECT * FROM upload_records ORDER BY id DESC LIMIT ?")
            .bind(limit.clamp(1, 500))
            .fetch_all(&self.pool)
            .await
            .map_err(db_err)
    }

    pub async fn enqueue_pending_deletion(&self, row: &PendingDeletionRow) -> Result<i64> {
        let now = now_iso();
        let res = sqlx::query(
            r#"INSERT INTO pending_deletions
               (source, driver_name, remote_file_id, remote_path, local_path, size_bytes,
                reason, status, purge_after, error_message, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', ?, '', ?, ?)"#,
        )
        .bind(&row.source)
        .bind(&row.driver_name)
        .bind(&row.remote_file_id)
        .bind(&row.remote_path)
        .bind(&row.local_path)
        .bind(row.size_bytes)
        .bind(&row.reason)
        .bind(&row.purge_after)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(res.last_insert_rowid())
    }

    pub async fn list_due_pending_deletions(&self, limit: i64) -> Result<Vec<PendingDeletionRow>> {
        let now = now_iso();
        sqlx::query_as(
            "SELECT * FROM pending_deletions WHERE status = 'pending' AND purge_after <= ? ORDER BY id ASC LIMIT ?",
        )
        .bind(&now)
        .bind(limit.clamp(1, 500))
        .fetch_all(&self.pool)
        .await
        .map_err(db_err)
    }

    // -------------------------------------------------------------------------
    // Organizer Records & Corrections
    // -------------------------------------------------------------------------

    pub async fn insert_organizer_record(&self, row: &OrganizerRecordRow) -> Result<i64> {
        let now = now_iso();
        let res = sqlx::query(
            r#"INSERT INTO organizer_records
               (pipeline_job_id, task_index, task_name, media_type, status, original_name,
                original_path, current_path, remote_file_id, pick_code, sha1, file_size,
                target_name, target_path, tmdb_id, tmdb_title, tmdb_year, season, episode,
                quality, source, video_codec, message, manual_override, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"#,
        )
        .bind(row.pipeline_job_id)
        .bind(row.task_index)
        .bind(&row.task_name)
        .bind(&row.media_type)
        .bind(&row.status)
        .bind(&row.original_name)
        .bind(&row.original_path)
        .bind(&row.current_path)
        .bind(&row.remote_file_id)
        .bind(&row.pick_code)
        .bind(&row.sha1)
        .bind(row.file_size)
        .bind(&row.target_name)
        .bind(&row.target_path)
        .bind(row.tmdb_id)
        .bind(&row.tmdb_title)
        .bind(row.tmdb_year)
        .bind(row.season)
        .bind(row.episode)
        .bind(&row.quality)
        .bind(&row.source)
        .bind(&row.video_codec)
        .bind(&row.message)
        .bind(row.manual_override)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(res.last_insert_rowid())
    }

    pub async fn list_organizer_records(&self, limit: i64) -> Result<Vec<OrganizerRecordRow>> {
        sqlx::query_as("SELECT * FROM organizer_records ORDER BY id DESC LIMIT ?")
            .bind(limit.clamp(1, 500))
            .fetch_all(&self.pool)
            .await
            .map_err(db_err)
    }

    pub async fn find_organizer_correction(
        &self,
        normalized_title: &str,
        media_year: i64,
        media_type: &str,
    ) -> Result<Option<OrganizerCorrectionRow>> {
        sqlx::query_as(
            r#"SELECT * FROM organizer_corrections
               WHERE normalized_title = ? AND media_year = ? AND media_type = ?
               ORDER BY id DESC LIMIT 1"#,
        )
        .bind(normalized_title)
        .bind(media_year)
        .bind(media_type)
        .fetch_optional(&self.pool)
        .await
        .map_err(db_err)
    }

    // -------------------------------------------------------------------------
    // Subscriptions, Wanted Items & Atomic Episode Claim Lock
    // -------------------------------------------------------------------------

    pub async fn upsert_media_item(&self, item: &MediaItemRow) -> Result<i64> {
        let now = now_iso();
        sqlx::query(
            r#"INSERT INTO media_items
               (kind, tmdb_id, imdb_id, douban_id, title, original_title, year, status,
                release_date, poster_path, backdrop_path, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(kind, tmdb_id) DO UPDATE SET
                 imdb_id = CASE WHEN excluded.imdb_id <> '' THEN excluded.imdb_id ELSE media_items.imdb_id END,
                 douban_id = CASE WHEN excluded.douban_id <> '' THEN excluded.douban_id ELSE media_items.douban_id END,
                 title = excluded.title,
                 original_title = excluded.original_title,
                 year = excluded.year,
                 status = excluded.status,
                 release_date = excluded.release_date,
                 poster_path = excluded.poster_path,
                 backdrop_path = excluded.backdrop_path,
                 updated_at = excluded.updated_at"#,
        )
        .bind(&item.kind)
        .bind(item.tmdb_id)
        .bind(&item.imdb_id)
        .bind(&item.douban_id)
        .bind(&item.title)
        .bind(&item.original_title)
        .bind(item.year)
        .bind(&item.status)
        .bind(&item.release_date)
        .bind(&item.poster_path)
        .bind(&item.backdrop_path)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;

        let (id,): (i64,) = sqlx::query_as("SELECT id FROM media_items WHERE kind = ? AND tmdb_id = ?")
            .bind(&item.kind)
            .bind(item.tmdb_id)
            .fetch_one(&self.pool)
            .await
            .map_err(db_err)?;
        Ok(id)
    }

    pub async fn create_subscription(&self, sub: &SubscriptionRow) -> Result<i64> {
        let now = now_iso();
        let res = sqlx::query(
            r#"INSERT INTO subscriptions
               (media_item_id, status, selection_mode, rule_set_id, seasons_json, follow_future,
                target_storage_id, playback_storage_id, organizer_task_index, strm_task_indexes_json,
                upgrade_enabled, source_ids_json, downloader_id, last_activity_at, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"#,
        )
        .bind(sub.media_item_id)
        .bind(&sub.status)
        .bind(&sub.selection_mode)
        .bind(sub.rule_set_id)
        .bind(&sub.seasons_json)
        .bind(sub.follow_future)
        .bind(&sub.target_storage_id)
        .bind(&sub.playback_storage_id)
        .bind(sub.organizer_task_index)
        .bind(&sub.strm_task_indexes_json)
        .bind(sub.upgrade_enabled)
        .bind(&sub.source_ids_json)
        .bind(&sub.downloader_id)
        .bind(&now)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(res.last_insert_rowid())
    }

    pub async fn list_subscriptions(&self) -> Result<Vec<SubscriptionRow>> {
        sqlx::query_as("SELECT * FROM subscriptions ORDER BY id DESC")
            .fetch_all(&self.pool)
            .await
            .map_err(db_err)
    }

    pub async fn upsert_wanted_item(&self, item: &SubscriptionWantedItemRow) -> Result<()> {
        let now = now_iso();
        sqlx::query(
            r#"INSERT INTO subscription_wanted_items
               (subscription_id, media_item_id, kind, season_number, episode_number, in_scope,
                air_date, status, search_attempts, current_file_path, current_storage_id,
                active_info_hash, emby_synced, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(subscription_id, season_number, episode_number) DO UPDATE SET
                 in_scope = excluded.in_scope,
                 air_date = excluded.air_date,
                 status = excluded.status,
                 search_attempts = excluded.search_attempts,
                 current_file_path = excluded.current_file_path,
                 current_storage_id = excluded.current_storage_id,
                 active_info_hash = excluded.active_info_hash,
                 emby_synced = excluded.emby_synced,
                 updated_at = excluded.updated_at"#,
        )
        .bind(item.subscription_id)
        .bind(item.media_item_id)
        .bind(&item.kind)
        .bind(item.season_number)
        .bind(item.episode_number)
        .bind(item.in_scope)
        .bind(&item.air_date)
        .bind(&item.status)
        .bind(item.search_attempts)
        .bind(&item.current_file_path)
        .bind(&item.current_storage_id)
        .bind(&item.active_info_hash)
        .bind(item.emby_synced)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(())
    }

    pub async fn list_wanted_items(
        &self,
        subscription_id: i64,
    ) -> Result<Vec<SubscriptionWantedItemRow>> {
        sqlx::query_as(
            "SELECT * FROM subscription_wanted_items WHERE subscription_id = ? ORDER BY season_number ASC, episode_number ASC",
        )
        .bind(subscription_id)
        .fetch_all(&self.pool)
        .await
        .map_err(db_err)
    }

    /// Atomic UNIQUE(scope_key, episode) episode claim lock to prevent multi-source duplicate downloads.
    pub async fn try_claim_episode(
        &self,
        scope_key: &str,
        episode: i64,
        subscription_id: i64,
        task_id: &str,
        source_type: &str,
        owner: &str,
        expires_at: Option<&str>,
    ) -> Result<bool> {
        let now = now_iso();
        // Clean up expired active claims for this (scope_key, episode) first.
        sqlx::query(
            "DELETE FROM download_episode_claims WHERE scope_key = ? AND episode = ? AND status = 'active' AND expires_at IS NOT NULL AND expires_at <= ?",
        )
        .bind(scope_key)
        .bind(episode)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;

        let res = sqlx::query(
            r#"INSERT OR IGNORE INTO download_episode_claims
               (scope_key, episode, subscription_id, task_id, source_type, owner, status, expires_at, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, 'active', ?, ?, ?)"#,
        )
        .bind(scope_key)
        .bind(episode)
        .bind(subscription_id)
        .bind(task_id)
        .bind(source_type)
        .bind(owner)
        .bind(expires_at)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(res.rows_affected() > 0)
    }

    pub async fn release_episode_claim(&self, scope_key: &str, episode: i64) -> Result<()> {
        sqlx::query("DELETE FROM download_episode_claims WHERE scope_key = ? AND episode = ?")
            .bind(scope_key)
            .bind(episode)
            .execute(&self.pool)
            .await
            .map_err(db_err)?;
        Ok(())
    }

    // -------------------------------------------------------------------------
    // Media Segments & Playback Stats
    // -------------------------------------------------------------------------

    pub async fn upsert_media_segment(&self, seg: &MediaSegmentRow) -> Result<()> {
        let now = now_iso();
        sqlx::query(
            r#"INSERT INTO media_segments
               (item_id, segment_type, series_id, series_key, series_name, episode_name,
                imdb_id, tmdb_id, season_number, episode_number, start_ms, end_ms,
                source, confidence, status, anomaly_reason, checked_at, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(item_id, segment_type) DO UPDATE SET
                 start_ms = excluded.start_ms,
                 end_ms = excluded.end_ms,
                 source = excluded.source,
                 confidence = excluded.confidence,
                 status = excluded.status,
                 anomaly_reason = excluded.anomaly_reason,
                 checked_at = excluded.checked_at,
                 updated_at = excluded.updated_at"#,
        )
        .bind(&seg.item_id)
        .bind(&seg.segment_type)
        .bind(&seg.series_id)
        .bind(&seg.series_key)
        .bind(&seg.series_name)
        .bind(&seg.episode_name)
        .bind(&seg.imdb_id)
        .bind(seg.tmdb_id)
        .bind(seg.season_number)
        .bind(seg.episode_number)
        .bind(seg.start_ms)
        .bind(seg.end_ms)
        .bind(&seg.source)
        .bind(seg.confidence)
        .bind(&seg.status)
        .bind(&seg.anomaly_reason)
        .bind(&now)
        .bind(&now)
        .bind(&now)
        .execute(&self.pool)
        .await
        .map_err(db_err)?;
        Ok(())
    }

    pub async fn get_media_segments(&self, item_id: &str) -> Result<Vec<MediaSegmentRow>> {
        sqlx::query_as("SELECT * FROM media_segments WHERE item_id = ? ORDER BY start_ms ASC")
            .bind(item_id)
            .fetch_all(&self.pool)
            .await
            .map_err(db_err)
    }

    pub async fn record_playback_daily_stat(&self, date: &str, dedupe_key: &str, ttl_iso: &str) -> Result<bool> {
        let now = now_iso();
        let mut tx = self.pool.begin().await.map_err(db_err)?;
        sqlx::query("DELETE FROM playback_stat_dedupes WHERE expires_at <= ?")
            .bind(&now)
            .execute(&mut *tx)
            .await
            .map_err(db_err)?;
        let inserted = sqlx::query(
            "INSERT OR IGNORE INTO playback_stat_dedupes (dedupe_key, expires_at) VALUES (?, ?)",
        )
        .bind(dedupe_key)
        .bind(ttl_iso)
        .execute(&mut *tx)
        .await
        .map_err(db_err)?
        .rows_affected()
            > 0;
        if inserted {
            sqlx::query(
                r#"INSERT INTO playback_daily_stats (date, count, updated_at)
                   VALUES (?, 1, ?)
                   ON CONFLICT(date) DO UPDATE SET count = playback_daily_stats.count + 1, updated_at = excluded.updated_at"#,
            )
            .bind(date)
            .bind(&now)
            .execute(&mut *tx)
            .await
            .map_err(db_err)?;
        }
        tx.commit().await.map_err(db_err)?;
        Ok(inserted)
    }

    // -------------------------------------------------------------------------
    // HexPool Published Allowlist (Batch Upsert preserving user_disabled)
    // -------------------------------------------------------------------------

    pub async fn upsert_hexpool_published_batch(
        &self,
        items: &[HexPoolPublishedFileRow],
    ) -> Result<usize> {
        if items.is_empty() {
            return Ok(0);
        }
        let now = now_iso();
        let mut tx = self.pool.begin().await.map_err(db_err)?;
        for item in items {
            let sha1 = item.sha1.trim().to_ascii_uppercase();
            sqlx::query(
                r#"INSERT INTO hexpool_published_files
                   (driver_name, sha1, file_size, file_name, file_path, pick_code, media_type,
                    tmdb_id, tmdb_title, tmdb_year, season, episode, quality, source, video_codec,
                    publish_origin, published_at, enabled, user_disabled, created_at, updated_at)
                   VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                   ON CONFLICT(driver_name, sha1) DO UPDATE SET
                     file_size = excluded.file_size,
                     file_name = excluded.file_name,
                     file_path = excluded.file_path,
                     pick_code = excluded.pick_code,
                     tmdb_id = CASE WHEN excluded.tmdb_id <> 0 THEN excluded.tmdb_id ELSE hexpool_published_files.tmdb_id END,
                     tmdb_title = CASE WHEN excluded.tmdb_id <> 0 THEN excluded.tmdb_title ELSE hexpool_published_files.tmdb_title END,
                     tmdb_year = CASE WHEN excluded.tmdb_id <> 0 THEN excluded.tmdb_year ELSE hexpool_published_files.tmdb_year END,
                     enabled = CASE WHEN hexpool_published_files.user_disabled = 1 THEN 0 ELSE excluded.enabled END,
                     updated_at = excluded.updated_at"#,
            )
            .bind(&item.driver_name)
            .bind(&sha1)
            .bind(item.file_size)
            .bind(&item.file_name)
            .bind(&item.file_path)
            .bind(&item.pick_code)
            .bind(&item.media_type)
            .bind(item.tmdb_id)
            .bind(&item.tmdb_title)
            .bind(item.tmdb_year)
            .bind(item.season)
            .bind(item.episode)
            .bind(&item.quality)
            .bind(&item.source)
            .bind(&item.video_codec)
            .bind(&item.publish_origin)
            .bind(&now)
            .bind(item.enabled)
            .bind(item.user_disabled)
            .bind(&now)
            .bind(&now)
            .execute(&mut *tx)
            .await
            .map_err(db_err)?;
        }
        tx.commit().await.map_err(db_err)?;
        Ok(items.len())
    }

    pub async fn find_hexpool_published_by_sha1(
        &self,
        sha1: &str,
    ) -> Result<Option<HexPoolPublishedFileRow>> {
        sqlx::query_as(
            "SELECT * FROM hexpool_published_files WHERE sha1 = ? AND enabled = 1 AND user_disabled = 0 LIMIT 1",
        )
        .bind(sha1.trim().to_ascii_uppercase())
        .fetch_optional(&self.pool)
        .await
        .map_err(db_err)
    }

    // -------------------------------------------------------------------------
    // Economy / Wallet Atomic Transaction
    // -------------------------------------------------------------------------

    pub async fn apply_wallet_delta(
        &self,
        emby_user_id: &str,
        delta: i64,
        tx_type: &str,
        note: &str,
        operator: &str,
        idempotency_key: &str,
    ) -> Result<i64> {
        let now = now_iso();
        let mut tx = self.pool.begin().await.map_err(db_err)?;
        if !idempotency_key.is_empty() {
            let existing: Option<(i64,)> = sqlx::query_as(
                "SELECT balance_after FROM wallet_transactions WHERE idempotency_key = ? LIMIT 1",
            )
            .bind(idempotency_key)
            .fetch_optional(&mut *tx)
            .await
            .map_err(db_err)?;
            if let Some((bal,)) = existing {
                return Ok(bal);
            }
        }
        let user: Option<(i64, String)> = sqlx::query_as(
            "SELECT granules, emby_user_name FROM emby_user_accounts WHERE emby_user_id = ?",
        )
        .bind(emby_user_id)
        .fetch_optional(&mut *tx)
        .await
        .map_err(db_err)?;
        let (current, user_name) = user.ok_or_else(|| {
            HexError::NotFound(format!("emby_user_account not found: {emby_user_id}"))
        })?;
        let next = current + delta;
        if next < 0 {
            return Err(HexError::InvalidInput("insufficient granules balance".into()));
        }
        sqlx::query("UPDATE emby_user_accounts SET granules = ?, updated_at = ? WHERE emby_user_id = ?")
            .bind(next)
            .bind(&now)
            .bind(emby_user_id)
            .execute(&mut *tx)
            .await
            .map_err(db_err)?;
        let tx_id = uuid::Uuid::now_v7().to_string();
        sqlx::query(
            r#"INSERT INTO wallet_transactions
               (id, emby_user_id, emby_user_name, amount_granules, balance_after, type,
                idempotency_key, note, operator, created_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"#,
        )
        .bind(&tx_id)
        .bind(emby_user_id)
        .bind(&user_name)
        .bind(delta)
        .bind(next)
        .bind(tx_type)
        .bind(idempotency_key)
        .bind(note)
        .bind(operator)
        .bind(&now)
        .execute(&mut *tx)
        .await
        .map_err(db_err)?;
        tx.commit().await.map_err(db_err)?;
        Ok(next)
    }

    // -------------------------------------------------------------------------
    // Batch Log Inserts (used by async LogBatcher)
    // -------------------------------------------------------------------------

    pub async fn insert_system_logs_batch(&self, entries: &[SystemLogEntry]) -> Result<()> {
        if entries.is_empty() {
            return Ok(());
        }
        let now = now_iso();
        let mut tx = self.pool.begin().await.map_err(db_err)?;
        for e in entries {
            sqlx::query(
                "INSERT INTO system_logs (level, category, message, metadata, created_at) VALUES (?, ?, ?, ?, ?)",
            )
            .bind(&e.level)
            .bind(&e.category)
            .bind(&e.message)
            .bind(&e.metadata)
            .bind(&now)
            .execute(&mut *tx)
            .await
            .map_err(db_err)?;
        }
        tx.commit().await.map_err(db_err)?;
        Ok(())
    }

    pub async fn insert_api_logs_batch(&self, entries: &[ApiRequestLogEntry]) -> Result<()> {
        if entries.is_empty() {
            return Ok(());
        }
        let now = now_iso();
        let mut tx = self.pool.begin().await.map_err(db_err)?;
        for e in entries {
            sqlx::query(
                r#"INSERT INTO api_request_logs
                   (event_type, category, method, url, status_code, driver_type, account_name,
                    duration, is_success, error_msg, request_size, response_size, client_ip, extra, created_at)
                   VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"#,
            )
            .bind(&e.event_type)
            .bind(&e.category)
            .bind(&e.method)
            .bind(&e.url)
            .bind(e.status_code)
            .bind(&e.driver_type)
            .bind(&e.account_name)
            .bind(e.duration_ms)
            .bind(e.is_success)
            .bind(&e.error_msg)
            .bind(e.request_size)
            .bind(e.response_size)
            .bind(&e.client_ip)
            .bind(&e.extra)
            .bind(&now)
            .execute(&mut *tx)
            .await
            .map_err(db_err)?;
        }
        tx.commit().await.map_err(db_err)?;
        Ok(())
    }

    pub async fn list_system_logs(&self, limit: i64) -> Result<Vec<(i64, String, String, String, String)>> {
        sqlx::query_as(
            "SELECT id, level, category, message, created_at FROM system_logs ORDER BY id DESC LIMIT ?",
        )
        .bind(limit.clamp(1, 500))
        .fetch_all(&self.pool)
        .await
        .map_err(db_err)
    }
}
