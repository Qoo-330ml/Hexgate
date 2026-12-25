//! Typed database models for Hexgate.

use serde::{Deserialize, Serialize};
use sqlx::FromRow;

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct PathPickCodeRow {
    pub id: i64,
    pub path: String,
    pub pick_code: String,
    pub binding_generation: i64,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct RemoteFileCacheRow {
    pub id: i64,
    pub driver_name: String,
    pub parent_path: String,
    pub path: String,
    pub file_id: String,
    pub parent_id: String,
    pub name: String,
    pub is_dir: bool,
    pub size: i64,
    pub modified_at: i64,
    pub pick_code: String,
    pub sha1: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct BindingGenerationRow {
    pub scope_key: String,
    pub generation: i64,
    pub account_fingerprint: String,
    pub root_path: String,
    pub last_bump_reason: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct StrmTaskRecordRow {
    pub id: i64,
    pub task_name: String,
    pub binding_generation: i64,
    pub status: String,
    pub total_files: i64,
    pub processed_files: i64,
    pub error_message: String,
    pub started_at: Option<String>,
    pub completed_at: Option<String>,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct StrmLifeEventStateRow {
    pub account_key: String,
    pub binding_generation: i64,
    pub cursor: String,
    pub init_mode: String,
    pub last_poll_at: Option<String>,
    pub last_event_at: Option<String>,
    pub last_error: String,
    pub consecutive_failures: i64,
    pub events_processed_total: i64,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct StrmIncrementalBaselineRow {
    pub task_key: String,
    pub account_key: String,
    pub root_path: String,
    pub output_dir: String,
    pub binding_generation: i64,
    pub cursor: String,
    pub root_cid: String,
    pub last_full_sync_at: String,
    pub snapshot_gzip: Option<Vec<u8>>,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct UploadRecordRow {
    pub id: i64,
    pub task_name: String,
    pub driver_name: String,
    pub binding_generation: i64,
    pub file_name: String,
    pub file_path: String,
    pub remote_path: String,
    pub file_size: i64,
    pub sha1: String,
    pub ed2k: String,
    pub status: String,
    pub upload_type: String,
    pub message: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct OrganizerRecordRow {
    pub id: i64,
    pub pipeline_job_id: i64,
    pub task_index: i64,
    pub task_name: String,
    pub media_type: String,
    pub status: String,
    pub original_name: String,
    pub original_path: String,
    pub current_path: String,
    pub remote_file_id: String,
    pub pick_code: String,
    pub sha1: String,
    pub file_size: i64,
    pub target_name: String,
    pub target_path: String,
    pub tmdb_id: i64,
    pub tmdb_title: String,
    pub tmdb_year: i64,
    pub season: i64,
    pub episode: i64,
    pub quality: String,
    pub source: String,
    pub video_codec: String,
    pub message: String,
    pub manual_override: bool,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct OrganizerCorrectionRow {
    pub id: i64,
    pub normalized_title: String,
    pub media_year: i64,
    pub media_type: String,
    pub bad_tmdb_id: i64,
    pub corrected_tmdb_id: i64,
    pub corrected_title: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct MediaItemRow {
    pub id: i64,
    pub kind: String,
    pub tmdb_id: i64,
    pub imdb_id: String,
    pub douban_id: String,
    pub title: String,
    pub original_title: String,
    pub year: i64,
    pub status: String,
    pub release_date: String,
    pub poster_path: String,
    pub backdrop_path: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct SubscriptionRow {
    pub id: i64,
    pub media_item_id: i64,
    pub status: String,
    pub selection_mode: String,
    pub rule_set_id: Option<i64>,
    pub seasons_json: String,
    pub follow_future: bool,
    pub target_storage_id: String,
    pub playback_storage_id: String,
    pub organizer_task_index: Option<i64>,
    pub strm_task_indexes_json: String,
    pub upgrade_enabled: bool,
    pub source_ids_json: String,
    pub downloader_id: String,
    pub last_activity_at: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct SubscriptionWantedItemRow {
    pub id: i64,
    pub subscription_id: i64,
    pub media_item_id: i64,
    pub kind: String,
    pub season_number: i64,
    pub episode_number: i64,
    pub in_scope: bool,
    pub air_date: String,
    pub status: String,
    pub search_attempts: i64,
    pub current_file_path: String,
    pub current_storage_id: String,
    pub active_info_hash: String,
    pub emby_synced: bool,
    pub grabbed_at: Option<String>,
    pub fulfilled_at: Option<String>,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct DownloadEpisodeClaimRow {
    pub id: i64,
    pub scope_key: String,
    pub episode: i64,
    pub subscription_id: i64,
    pub task_id: String,
    pub source_type: String,
    pub owner: String,
    pub status: String,
    pub expires_at: Option<String>,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct MediaSegmentRow {
    pub id: i64,
    pub item_id: String,
    pub segment_type: String,
    pub series_id: String,
    pub series_key: String,
    pub series_name: String,
    pub episode_name: String,
    pub imdb_id: String,
    pub tmdb_id: i64,
    pub season_number: i64,
    pub episode_number: i64,
    pub start_ms: i64,
    pub end_ms: i64,
    pub source: String,
    pub confidence: f64,
    pub status: String,
    pub anomaly_reason: String,
    pub checked_at: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct EmbyUserAccountRow {
    pub id: i64,
    pub emby_user_id: String,
    pub emby_user_name: String,
    pub display_name: String,
    pub email: String,
    pub role: String,
    pub enabled: bool,
    pub expires_at: Option<String>,
    pub never_expires: bool,
    pub ip_threshold: i64,
    pub granules: i64,
    pub invite_quota: i64,
    pub checkin_streak: i64,
    pub last_checkin_date: String,
    pub account_name: String,
    pub account_user_id: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct HexPoolPublishedFileRow {
    pub id: i64,
    pub driver_name: String,
    pub sha1: String,
    pub file_size: i64,
    pub file_name: String,
    pub file_path: String,
    pub pick_code: String,
    pub media_type: String,
    pub tmdb_id: i64,
    pub tmdb_title: String,
    pub tmdb_year: i64,
    pub season: i64,
    pub episode: i64,
    pub quality: String,
    pub source: String,
    pub video_codec: String,
    pub publish_origin: String,
    pub enabled: bool,
    pub user_disabled: bool,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct PendingDeletionRow {
    pub id: i64,
    pub source: String,
    pub driver_name: String,
    pub remote_file_id: String,
    pub remote_path: String,
    pub local_path: String,
    pub size_bytes: i64,
    pub reason: String,
    pub status: String,
    pub purge_after: String,
    pub error_message: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct SystemLogEntry {
    pub level: String,
    pub category: String,
    pub message: String,
    pub metadata: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct ApiRequestLogEntry {
    pub event_type: String,
    pub category: String,
    pub method: String,
    pub url: String,
    pub status_code: i64,
    pub driver_type: String,
    pub account_name: String,
    pub duration_ms: i64,
    pub is_success: bool,
    pub error_msg: String,
    pub request_size: i64,
    pub response_size: i64,
    pub client_ip: String,
    pub extra: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct MediaPipelineJobRow {
    pub id: i64,
    pub correlation_id: String,
    pub identity_mode: String,
    pub origin: String,
    pub subscription_id: i64,
    pub media_request_id: i64,
    pub media_type: String,
    pub tmdb_id: i64,
    pub canonical_title: String,
    pub original_title: String,
    pub media_year: i64,
    pub season_number: Option<i64>,
    pub start_episode_number: i64,
    pub total_episode_count: i64,
    pub organizer_task_index: i64,
    pub strm_task_indexes_json: String,
    pub auto_organize: bool,
    pub auto_generate_strm: bool,
    pub overwrite_existing: bool,
    pub snapshot_id: i64,
    pub stage: String,
    pub status: String,
    pub error_code: String,
    pub error_message: String,
    pub attempts: i64,
    pub last_attempt_at: Option<String>,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct DownloadEpisodePlanRow {
    pub id: i64,
    pub plan_key: String,
    pub subscription_id: Option<i64>,
    pub attempt_id: Option<i64>,
    pub pipeline_job_id: Option<i64>,
    pub organizer_record_id: Option<i64>,
    pub tmdb_id: i64,
    pub media_type: String,
    pub media_title: String,
    pub file_index: i64,
    pub file_path: String,
    pub file_size: i64,
    pub source_season: i64,
    pub source_episode: i64,
    pub library_season: i64,
    pub library_episode: i64,
    pub canonical_season: i64,
    pub canonical_episode: i64,
    pub selected: bool,
    pub organize_status: String,
    pub target_path: String,
    pub split_package_detected: bool,
    pub split_package_reason: String,
    pub note: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct SubscriptionRuleSetRow {
    pub id: i64,
    pub name: String,
    pub is_default: bool,
    pub priority: i64,
    pub match_rules_json: String,
    pub spec_json: String,
    pub upgrade_enabled: bool,
    pub upgrade_ladder_json: String,
    pub cutoff_json: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct SmartSubscriptionMemoryRow {
    pub id: i64,
    pub watchable_languages_json: String,
    pub defaults_json: String,
    pub habits_json: String,
    pub revision: i64,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct UserPreferenceRow {
    pub id: i64,
    pub user_key: String,
    pub pref_key: String,
    pub value_json: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct CustomPtAdapterRow {
    pub id: String,
    pub name: String,
    pub version: String,
    pub description: String,
    pub enabled: bool,
    pub package_json: String,
    pub previous_package_json: String,
    pub previous_version: String,
    pub settings_json: String,
    pub created_at: String,
    pub updated_at: String,
}
