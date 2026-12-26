use std::collections::{HashMap, HashSet};
use std::path::Path;
use std::sync::Arc;

use hexgate_core::{
    normalize_cloud_path, EventBus, HexError, OrganizerConfig, Result, StorageDriver, VfsFile,
    VfsKind,
};
use hexgate_db::{DownloadEpisodePlanRow, MediaPipelineJobRow, OrganizerRecordRow, Store};
use serde::{Deserialize, Serialize};
use tracing::info;

use crate::parser::{parse_media_filename, MediaKind, ParsedMedia};
use crate::template::render_target_path;
use crate::tmdb::{TmdbClient, TmdbMatch};

const BATCH_RENAME_CHUNK: usize = 100;

fn is_fatal_cloud_err(err: &HexError) -> bool {
    err.is_rate_limited_or_risk()
        || err.is_auth()
        || matches!(
            err,
            HexError::RateLimitCooldown { .. } | HexError::DailyBudgetExceeded { .. }
        )
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OrganizePlanItem {
    pub file: VfsFile,
    pub parsed: ParsedMedia,
    pub tmdb: Option<TmdbMatch>,
    pub target_path: String,
    pub target_dir: String,
    pub target_name: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OrganizeRunReport {
    pub task_name: String,
    pub scanned: usize,
    pub planned: usize,
    pub succeeded: usize,
    pub failed: usize,
    pub dry_run: bool,
    pub items: Vec<OrganizePlanItem>,
    pub errors: Vec<String>,
}

pub struct OrganizerEngine {
    store: Store,
    events: EventBus,
    tmdb: Arc<TmdbClient>,
    cfg: OrganizerConfig,
}

impl OrganizerEngine {
    pub fn new(store: Store, events: EventBus, cfg: OrganizerConfig) -> Self {
        let tmdb = Arc::new(TmdbClient::new(&cfg.tmdb_api_key, &cfg.tmdb_language));
        Self {
            store,
            events,
            tmdb,
            cfg,
        }
    }

    pub async fn organize_directory(
        &self,
        driver: Arc<dyn StorageDriver>,
        task_name: &str,
        source_dir: &str,
        dry_run: bool,
    ) -> Result<OrganizeRunReport> {
        let mut report = OrganizeRunReport {
            task_name: task_name.to_owned(),
            dry_run,
            ..Default::default()
        };

        let src_norm = normalize_cloud_path(source_dir);
        let root_dir = driver.get_dir_by_path(&src_norm).await?;
        let files = driver
            .list_flat_tree(&root_dir.id, &src_norm, Some(4))
            .await?;
        report.scanned = files.len();

        for file in files {
            if file.is_dir {
                continue;
            }
            let parsed = parse_media_filename(&file.name);
            let media_type = match parsed.kind.unwrap_or(MediaKind::Movie) {
                MediaKind::Movie => "movie",
                MediaKind::Tv | MediaKind::Anime => "tv",
                MediaKind::Unknown => "movie",
            };

            // 1. Check human correction memory before querying TMDB (exact year first, then year=0 fallback)
            let mut tmdb_match = None;
            let title_lc = parsed.title.to_ascii_lowercase();
            let parsed_year = parsed.year.unwrap_or(0) as i64;
            let corr_hit = match self
                .store
                .find_organizer_correction(&title_lc, parsed_year, media_type)
                .await
            {
                Ok(Some(c)) => Some(c),
                _ if parsed_year != 0 => self
                    .store
                    .find_organizer_correction(&title_lc, 0, media_type)
                    .await
                    .ok()
                    .flatten(),
                _ => None,
            };
            if let Some(corr) = corr_hit {
                tmdb_match = Some(TmdbMatch {
                    tmdb_id: corr.corrected_tmdb_id,
                    title: corr.corrected_title,
                    original_title: parsed.title.clone(),
                    year: parsed.year,
                    media_type: media_type.to_owned(),
                    poster_path: String::new(),
                    backdrop_path: String::new(),
                });
            }

            // 2. Fallback to TMDB search if configured
            if tmdb_match.is_none() && self.tmdb.is_configured()
                && let Ok(found) = self.tmdb.search(media_type, &parsed.title, parsed.year).await {
                    tmdb_match = found;
                }

            let (base_dir, template) = match parsed.kind.unwrap_or(MediaKind::Movie) {
                MediaKind::Movie | MediaKind::Unknown => (
                    if self.cfg.movie_target_dir.is_empty() {
                        "/Media/Movies"
                    } else {
                        self.cfg.movie_target_dir.as_str()
                    },
                    self.cfg.movie_template.as_str(),
                ),
                MediaKind::Anime => (
                    if !self.cfg.anime_target_dir.is_empty() {
                        self.cfg.anime_target_dir.as_str()
                    } else if !self.cfg.tv_target_dir.is_empty() {
                        self.cfg.tv_target_dir.as_str()
                    } else {
                        "/Media/Anime"
                    },
                    self.cfg.tv_template.as_str(),
                ),
                MediaKind::Tv => (
                    if self.cfg.tv_target_dir.is_empty() {
                        "/Media/TV"
                    } else {
                        self.cfg.tv_target_dir.as_str()
                    },
                    self.cfg.tv_template.as_str(),
                ),
            };

            let target_path = render_target_path(base_dir, template, &parsed, tmdb_match.as_ref());
            let target_dir = Path::new(&target_path)
                .parent()
                .map(|p| p.to_string_lossy().into_owned())
                .unwrap_or_else(|| "/".into());
            let target_name = Path::new(&target_path)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_else(|| file.name.clone());

            report.items.push(OrganizePlanItem {
                file,
                parsed,
                tmdb: tmdb_match,
                target_path,
                target_dir,
                target_name,
            });
        }
        report.planned = report.items.len();

        if dry_run || report.items.is_empty() {
            return Ok(report);
        }

        // Execute safely:
        // 1. Detect duplicate target paths inside the batch so we never overwrite another item.
        // 2. Check existing remote target directory entries (cached per dir, 0 list_dir calls for
        //    newly created dirs) to prevent silent overwrites of pre-existing remote files.
        // 3. Rename BEFORE moving (chunked <= 100/call) to avoid target-directory collisions.
        // 4. For path-keyed drivers (Local/WebDAV), update the file ID after rename so the
        //    subsequent move references the renamed path instead of failing with NotFound.
        let path_keyed_driver = matches!(driver.kind(), VfsKind::Local | VfsKind::WebDav);
        let mut dir_cache: HashMap<String, String> = HashMap::new();
        let mut target_entries_cache: HashMap<String, HashMap<String, String>> = HashMap::new();
        let mut failed_reasons: HashMap<String, String> = HashMap::new();
        let mut claimed_targets: HashSet<String> = HashSet::new();
        let mut prepared: Vec<(&OrganizePlanItem, String)> = Vec::new();

        for item in &report.items {
            let norm_target = normalize_cloud_path(&item.target_path);
            if !claimed_targets.insert(norm_target.clone()) {
                let msg = format!("target collision skipped: {norm_target}");
                report.errors.push(msg.clone());
                failed_reasons.insert(item.file.id.clone(), msg);
                continue;
            }
            let (dst_dir_id, newly_created) =
                match ensure_cloud_dir(&driver, &mut dir_cache, &item.target_dir).await {
                    Ok(res) => res,
                    Err(e) => {
                        let msg = format!("mkdir {}: {e}", item.target_dir);
                        report.errors.push(msg.clone());
                        failed_reasons.insert(item.file.id.clone(), msg);
                        continue;
                    }
                };

            // Remote target conflict check (skip list_dir completely for brand-new folders).
            if newly_created {
                target_entries_cache.entry(dst_dir_id.clone()).or_default();
            } else if !target_entries_cache.contains_key(&dst_dir_id) {
                let mut map = HashMap::new();
                match driver.list_dir(&dst_dir_id).await {
                    Ok(entries) => {
                        for e in entries {
                            if !e.is_dir {
                                map.insert(e.name.to_ascii_lowercase(), e.id);
                            }
                        }
                    }
                    Err(e) if is_fatal_cloud_err(&e) => {
                        let msg = format!("list target dir {}: {e}", item.target_dir);
                        report.errors.push(msg.clone());
                        failed_reasons.insert(item.file.id.clone(), msg);
                        continue;
                    }
                    Err(_) => {}
                }
                target_entries_cache.insert(dst_dir_id.clone(), map);
            }

            let target_lc = item.target_name.to_ascii_lowercase();
            if let Some(existing_id) = target_entries_cache
                .get(&dst_dir_id)
                .and_then(|m| m.get(&target_lc))
            {
                if existing_id != &item.file.id {
                    let msg = format!("remote target already exists: {norm_target}");
                    report.errors.push(msg.clone());
                    failed_reasons.insert(item.file.id.clone(), msg);
                    continue;
                }
                if item.file.name == item.target_name {
                    // Already at target directory with exact target name -> no remote write needed.
                    continue;
                }
            }
            if let Some(entries) = target_entries_cache.get_mut(&dst_dir_id) {
                entries.insert(target_lc, item.file.id.clone());
            }

            prepared.push((item, dst_dir_id));
        }

        if path_keyed_driver {
            for (item, dst_dir_id) in prepared {
                let mut current_id = item.file.id.clone();
                if item.file.name != item.target_name {
                    let mut single = HashMap::new();
                    single.insert(current_id.clone(), item.target_name.clone());
                    if let Err(e) = driver.batch_rename(&single).await {
                        let msg = format!("rename {}: {e}", item.file.name);
                        report.errors.push(msg.clone());
                        failed_reasons.insert(item.file.id.clone(), msg);
                        continue;
                    }
                    let parent = Path::new(&current_id)
                        .parent()
                        .map(|p| p.to_string_lossy().into_owned())
                        .unwrap_or_else(|| "/".into());
                    current_id = normalize_cloud_path(&format!("{parent}/{}", item.target_name));
                }
                let src_parent = Path::new(&current_id)
                    .parent()
                    .map(|p| normalize_cloud_path(&p.to_string_lossy()))
                    .unwrap_or_else(|| "/".into());
                if src_parent != normalize_cloud_path(&dst_dir_id)
                    && let Err(e) = driver.move_files(&dst_dir_id, &[current_id]).await
                {
                    let msg = format!("move to {dst_dir_id}: {e}");
                    report.errors.push(msg.clone());
                    failed_reasons.insert(item.file.id.clone(), msg);
                }
            }
        } else {
            let mut renames: Vec<(String, String)> = Vec::new();
            let mut moves_by_dir: HashMap<String, Vec<String>> = HashMap::new();
            for (item, dst_dir_id) in prepared {
                if item.file.name != item.target_name {
                    renames.push((item.file.id.clone(), item.target_name.clone()));
                }
                if item.file.parent_id != dst_dir_id {
                    moves_by_dir
                        .entry(dst_dir_id)
                        .or_default()
                        .push(item.file.id.clone());
                }
            }
            for chunk in renames.chunks(BATCH_RENAME_CHUNK) {
                let chunk_map: HashMap<String, String> = chunk.iter().cloned().collect();
                if let Err(e) = driver.batch_rename(&chunk_map).await {
                    let msg = format!("batch_rename: {e}");
                    report.errors.push(msg.clone());
                    for (fid, _) in chunk {
                        failed_reasons.insert(fid.clone(), msg.clone());
                    }
                    if is_fatal_cloud_err(&e) {
                        break;
                    }
                }
            }
            for (dst_id, file_ids) in &moves_by_dir {
                let pending_ids: Vec<String> = file_ids
                    .iter()
                    .filter(|fid| !failed_reasons.contains_key(*fid))
                    .cloned()
                    .collect();
                if pending_ids.is_empty() {
                    continue;
                }
                if let Err(e) = driver.move_files(dst_id, &pending_ids).await {
                    let msg = format!("move to {dst_id}: {e}");
                    report.errors.push(msg.clone());
                    for fid in pending_ids {
                        failed_reasons.insert(fid, msg.clone());
                    }
                    if is_fatal_cloud_err(&e) {
                        break;
                    }
                }
            }
        }

        report.failed = failed_reasons.len();
        for item in &report.items {
            let (status, current_path, message) = match failed_reasons.get(&item.file.id) {
                Some(err_msg) => ("failed".to_owned(), item.file.path.clone(), err_msg.clone()),
                None => {
                    report.succeeded += 1;
                    ("succeeded".to_owned(), item.target_path.clone(), String::new())
                }
            };
            let _ = self
                .store
                .insert_organizer_record(&OrganizerRecordRow {
                    id: 0,
                    pipeline_job_id: 0,
                    task_index: 0,
                    task_name: task_name.to_owned(),
                    media_type: item
                        .tmdb
                        .as_ref()
                        .map(|t| t.media_type.clone())
                        .unwrap_or_else(|| "movie".into()),
                    status,
                    original_name: item.file.name.clone(),
                    original_path: item.file.path.clone(),
                    current_path,
                    remote_file_id: item.file.id.clone(),
                    pick_code: item.file.pick_code.clone(),
                    sha1: item.file.sha1.clone(),
                    file_size: item.file.size,
                    target_name: item.target_name.clone(),
                    target_path: item.target_path.clone(),
                    tmdb_id: item.tmdb.as_ref().map(|t| t.tmdb_id).unwrap_or(0),
                    tmdb_title: item
                        .tmdb
                        .as_ref()
                        .map(|t| t.title.clone())
                        .unwrap_or_else(|| item.parsed.title.clone()),
                    tmdb_year: item
                        .tmdb
                        .as_ref()
                        .and_then(|t| t.year)
                        .or(item.parsed.year)
                        .unwrap_or(0) as i64,
                    season: item.parsed.season.unwrap_or(0) as i64,
                    episode: item.parsed.episode.unwrap_or(0) as i64,
                    quality: item.parsed.resolution.clone(),
                    source: item.parsed.source.clone(),
                    video_codec: item.parsed.video_codec.clone(),
                    message,
                    manual_override: false,
                    created_at: String::new(),
                    updated_at: String::new(),
                })
                .await;
        }

        self.events.publish(
            "organize.completed",
            serde_json::json!({
                "task_name": task_name,
                "succeeded": report.succeeded,
                "failed": report.failed,
            }),
        );

        info!(
            task = task_name,
            succeeded = report.succeeded,
            failed = report.failed,
            "organizer run completed"
        );
        Ok(report)
    }

    /// Persist a manual TMDB match correction so future runs remember the human override.
    pub async fn save_manual_correction(
        &self,
        raw_title: &str,
        year: i64,
        media_type: &str,
        bad_tmdb_id: i64,
        corrected_tmdb_id: i64,
        corrected_title: &str,
    ) -> Result<i64> {
        self.store
            .upsert_organizer_correction(
                raw_title,
                year,
                media_type,
                bad_tmdb_id,
                corrected_tmdb_id,
                corrected_title,
            )
            .await
    }

    /// Generate and persist a download episode plan preview for a set of files.
    pub async fn preview_episode_plan(
        &self,
        plan_key: &str,
        media_title: &str,
        tmdb_id: i64,
        media_type: &str,
        files: &[(String, i64)],
    ) -> Result<Vec<DownloadEpisodePlanRow>> {
        let mut plans = Vec::with_capacity(files.len());
        let base_dir = if media_type.eq_ignore_ascii_case("tv") {
            if self.cfg.tv_target_dir.is_empty() {
                "/Media/TV"
            } else {
                self.cfg.tv_target_dir.as_str()
            }
        } else if self.cfg.movie_target_dir.is_empty() {
            "/Media/Movies"
        } else {
            self.cfg.movie_target_dir.as_str()
        };
        let template = if media_type.eq_ignore_ascii_case("tv") {
            self.cfg.tv_template.as_str()
        } else {
            self.cfg.movie_template.as_str()
        };

        for (idx, (file_path, file_size)) in files.iter().enumerate() {
            let fname = Path::new(file_path)
                .file_name()
                .and_then(|n| n.to_str())
                .unwrap_or(file_path.as_str());
            let parsed = parse_media_filename(fname);
            let tmdb_hint = TmdbMatch {
                tmdb_id,
                title: media_title.to_owned(),
                original_title: media_title.to_owned(),
                year: parsed.year,
                media_type: media_type.to_owned(),
                poster_path: String::new(),
                backdrop_path: String::new(),
            };
            let target_path = render_target_path(base_dir, template, &parsed, Some(&tmdb_hint));
            let s = parsed.season.unwrap_or(1) as i64;
            let e = parsed.episode.unwrap_or((idx + 1) as i32) as i64;
            let row = DownloadEpisodePlanRow {
                id: 0,
                plan_key: plan_key.to_owned(),
                subscription_id: None,
                attempt_id: None,
                pipeline_job_id: None,
                organizer_record_id: None,
                tmdb_id,
                media_type: media_type.to_owned(),
                media_title: media_title.to_owned(),
                file_index: idx as i64,
                file_path: file_path.clone(),
                file_size: *file_size,
                source_season: s,
                source_episode: e,
                library_season: s,
                library_episode: e,
                canonical_season: s,
                canonical_episode: e,
                selected: true,
                organize_status: "planned".into(),
                target_path,
                split_package_detected: false,
                split_package_reason: String::new(),
                note: String::new(),
                created_at: String::new(),
                updated_at: String::new(),
            };
            let id = self.store.upsert_episode_plan(&row).await?;
            let mut saved = row;
            saved.id = id;
            plans.push(saved);
        }
        Ok(plans)
    }

    /// Manually reorganize an existing `organizer_records` entry with a corrected TMDB identity & episode.
    #[allow(clippy::too_many_arguments)]
    pub async fn reorganize_record(
        &self,
        driver: Arc<dyn StorageDriver>,
        record_id: i64,
        corrected_tmdb_id: i64,
        corrected_title: &str,
        season: Option<i32>,
        episode: Option<i32>,
    ) -> Result<String> {
        let rec = self
            .store
            .get_organizer_record(record_id)
            .await?
            .ok_or_else(|| HexError::NotFound(format!("organizer record {record_id} not found")))?;

        let mut parsed = parse_media_filename(&rec.original_name);
        if let Some(s) = season {
            parsed.season = Some(s);
            parsed.kind = Some(MediaKind::Tv);
        }
        if let Some(e) = episode {
            parsed.episode = Some(e);
            parsed.kind = Some(MediaKind::Tv);
        }
        let media_type = if parsed.kind == Some(MediaKind::Tv) || rec.media_type == "tv" {
            "tv"
        } else {
            "movie"
        };
        let tmdb_match = TmdbMatch {
            tmdb_id: corrected_tmdb_id,
            title: corrected_title.to_owned(),
            original_title: corrected_title.to_owned(),
            year: if rec.tmdb_year > 0 {
                Some(rec.tmdb_year as i32)
            } else {
                parsed.year
            },
            media_type: media_type.to_owned(),
            poster_path: String::new(),
            backdrop_path: String::new(),
        };
        let (base_dir, template) = if media_type == "tv" {
            (
                if self.cfg.tv_target_dir.is_empty() {
                    "/Media/TV"
                } else {
                    self.cfg.tv_target_dir.as_str()
                },
                self.cfg.tv_template.as_str(),
            )
        } else {
            (
                if self.cfg.movie_target_dir.is_empty() {
                    "/Media/Movies"
                } else {
                    self.cfg.movie_target_dir.as_str()
                },
                self.cfg.movie_template.as_str(),
            )
        };

        let new_target = render_target_path(base_dir, template, &parsed, Some(&tmdb_match));
        let new_dir = Path::new(&new_target)
            .parent()
            .map(|p| p.to_string_lossy().into_owned())
            .unwrap_or_else(|| "/".into());
        let new_name = Path::new(&new_target)
            .file_name()
            .map(|n| n.to_string_lossy().into_owned())
            .unwrap_or_else(|| rec.target_name.clone());

        if !rec.remote_file_id.is_empty() {
            let path_keyed = matches!(driver.kind(), VfsKind::Local | VfsKind::WebDav);
            let mut dir_cache = HashMap::new();
            let (dst_dir_id, _) = ensure_cloud_dir(&driver, &mut dir_cache, &new_dir).await?;
            let mut file_id = rec.remote_file_id.clone();
            if new_name != rec.target_name {
                let mut rename_map = HashMap::new();
                rename_map.insert(file_id.clone(), new_name.clone());
                driver.batch_rename(&rename_map).await?;
                if path_keyed {
                    let parent = Path::new(&file_id)
                        .parent()
                        .map(|p| p.to_string_lossy().into_owned())
                        .unwrap_or_else(|| "/".into());
                    file_id = normalize_cloud_path(&format!("{parent}/{new_name}"));
                }
            }
            driver.move_files(&dst_dir_id, &[file_id]).await?;
        }

        self.store
            .update_organizer_record_reorganized(
                record_id,
                &new_target,
                &new_name,
                &new_target,
                corrected_tmdb_id,
                corrected_title,
                parsed.season.unwrap_or(0) as i64,
                parsed.episode.unwrap_or(0) as i64,
                "succeeded",
                "reorganized manually",
            )
            .await?;

        let _ = self
            .save_manual_correction(
                &parsed.title,
                rec.tmdb_year,
                media_type,
                rec.tmdb_id,
                corrected_tmdb_id,
                corrected_title,
            )
            .await;

        Ok(new_target)
    }

    pub async fn create_pipeline_job(&self, job: &MediaPipelineJobRow) -> Result<i64> {
        self.store.create_media_pipeline_job(job).await
    }

    pub async fn retry_pipeline_job(&self, job_id: i64) -> Result<()> {
        self.store
            .update_media_pipeline_job_state(job_id, "organize", "queued", "", true)
            .await
    }

    pub async fn release_pipeline_job(&self, job_id: i64) -> Result<()> {
        self.store
            .update_media_pipeline_job_state(job_id, "released", "completed", "released by user", false)
            .await
    }
}

/// Ensure a cloud directory path exists, returning `(dir_id, was_newly_created)`.
/// - Stops issuing guaranteed-miss `get_dir_by_path` probes once any ancestor segment is created
/// - Propagates rate-limit, risk, auth, and budget errors instead of falling through to `mkdir`
async fn ensure_cloud_dir(
    driver: &Arc<dyn StorageDriver>,
    cache: &mut HashMap<String, String>,
    remote_path: &str,
) -> Result<(String, bool)> {
    let root_id = match driver.kind() {
        VfsKind::Local | VfsKind::WebDav => "/",
        _ => "0",
    };
    let norm = normalize_cloud_path(remote_path);
    if let Some(id) = cache.get(&norm) {
        return Ok((id.clone(), false));
    }
    if norm == "/" {
        cache.insert("/".into(), root_id.into());
        return Ok((root_id.into(), false));
    }
    match driver.get_dir_by_path(&norm).await {
        Ok(d) => {
            cache.insert(norm, d.id.clone());
            return Ok((d.id, false));
        }
        Err(e) if is_fatal_cloud_err(&e) => return Err(e),
        Err(_) => {}
    }

    let mut cur = root_id.to_owned();
    let mut built = String::new();
    let mut created_any = false;
    for seg in norm.trim_start_matches('/').split('/').filter(|s| !s.is_empty()) {
        built.push('/');
        built.push_str(seg);
        if let Some(c) = cache.get(&built) {
            cur = c.clone();
            continue;
        }
        if created_any {
            cur = driver.mkdir(&cur, seg).await?;
        } else {
            cur = match driver.get_dir_by_path(&built).await {
                Ok(d) => d.id,
                Err(e) if is_fatal_cloud_err(&e) => return Err(e),
                Err(_) => {
                    created_any = true;
                    driver.mkdir(&cur, seg).await?
                }
            };
        }
        cache.insert(built.clone(), cur.clone());
    }
    Ok((cur, created_any))
}

#[cfg(test)]
mod tests {
    use super::*;
    use async_trait::async_trait;
    use hexgate_core::{BehaviorEvent, DownloadInfo, SpaceInfo, UploadOutcome, VfsKind};
    use hexgate_db::Database;
    use std::sync::Mutex;

    struct MockOrgDriver {
        moves: Mutex<Vec<(String, Vec<String>)>>,
        renames: Mutex<HashMap<String, String>>,
    }

    #[async_trait]
    impl StorageDriver for MockOrgDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "mock115"
        }
        async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
            Ok(VfsFile {
                id: format!("dir:{path}"),
                name: "dir".into(),
                path: path.into(),
                is_dir: true,
                ..Default::default()
            })
        }
        async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
            Ok(vec![])
        }
        async fn list_flat_tree(&self, _d: &str, _r: &str, _t: Option<u8>) -> Result<Vec<VfsFile>> {
            Ok(vec![])
        }
        async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
            unreachable!()
        }
        async fn mkdir(&self, _p: &str, n: &str) -> Result<String> {
            Ok(format!("dir:{n}"))
        }
        async fn move_files(&self, d: &str, ids: &[String]) -> Result<()> {
            self.moves.lock().unwrap().push((d.to_owned(), ids.to_vec()));
            Ok(())
        }
        async fn batch_rename(&self, r: &HashMap<String, String>) -> Result<()> {
            self.renames.lock().unwrap().extend(r.clone());
            Ok(())
        }
        async fn delete_files(&self, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn upload_file(&self, _l: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
            unreachable!()
        }
        async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
            Ok(vec![])
        }
        async fn space_info(&self) -> Result<SpaceInfo> {
            Ok(SpaceInfo::default())
        }
    }

    #[tokio::test]
    async fn previews_episode_plans_reorganizes_with_correction_memory_and_manages_pipelines() {
        let db = Database::open_in_memory().await.unwrap();
        let engine = OrganizerEngine::new(
            db.store().clone(),
            EventBus::new(16),
            OrganizerConfig::default(),
        );

        let plans = engine
            .preview_episode_plan(
                "plan-sev-s02",
                "Severance",
                95396,
                "tv",
                &[
                    ("/downloads/Severance.S02E01.2160p.mkv".into(), 3_000_000_000),
                    ("/downloads/Severance.S02E02.2160p.mkv".into(), 3_200_000_000),
                ],
            )
            .await
            .unwrap();
        assert_eq!(plans.len(), 2);
        assert_eq!(plans[0].library_episode, 1);

        let patched = db
            .store()
            .patch_episode_plan(
                "plan-sev-s02",
                "/downloads/Severance.S02E02.2160p.mkv",
                false,
                2,
                3,
                "remap ep",
            )
            .await
            .unwrap();
        assert_eq!(patched, 1);

        let rec_id = db
            .store()
            .insert_organizer_record(&OrganizerRecordRow {
                id: 0,
                pipeline_job_id: 0,
                task_index: 0,
                task_name: "default".into(),
                media_type: "movie".into(),
                status: "succeeded".into(),
                original_name: "Wrong.Name.2020.1080p.mkv".into(),
                original_path: "/Inbox/Wrong.Name.2020.1080p.mkv".into(),
                current_path: "/Media/Movies/Wrong Name (2020)/Wrong Name (2020).mkv".into(),
                remote_file_id: "fid-99".into(),
                pick_code: "pc99".into(),
                sha1: "SHA".into(),
                file_size: 1234,
                target_name: "Wrong Name (2020).mkv".into(),
                target_path: "/Media/Movies/Wrong Name (2020)/Wrong Name (2020).mkv".into(),
                tmdb_id: 111,
                tmdb_title: "Wrong Name".into(),
                tmdb_year: 2020,
                season: 0,
                episode: 0,
                quality: "1080p".into(),
                source: String::new(),
                video_codec: String::new(),
                message: String::new(),
                manual_override: false,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();

        let driver = Arc::new(MockOrgDriver {
            moves: Mutex::new(vec![]),
            renames: Mutex::new(HashMap::new()),
        });
        let new_path = engine
            .reorganize_record(driver.clone(), rec_id, 27205, "Inception", None, None)
            .await
            .unwrap();
        assert!(new_path.contains("Inception"));
        assert_eq!(driver.moves.lock().unwrap().len(), 1);
        assert!(driver.renames.lock().unwrap().contains_key("fid-99"));

        let corr = db
            .store()
            .find_organizer_correction("wrong name", 2020, "movie")
            .await
            .unwrap()
            .unwrap();
        assert_eq!(corr.corrected_tmdb_id, 27205);

        let job_id = engine
            .create_pipeline_job(&MediaPipelineJobRow {
                id: 0,
                correlation_id: "corr-1".into(),
                identity_mode: "tmdb".into(),
                origin: "share".into(),
                subscription_id: 0,
                media_request_id: 0,
                media_type: "movie".into(),
                tmdb_id: 27205,
                canonical_title: "Inception".into(),
                original_title: "Inception".into(),
                media_year: 2010,
                season_number: None,
                start_episode_number: 0,
                total_episode_count: 1,
                organizer_task_index: 0,
                strm_task_indexes_json: "[0]".into(),
                auto_organize: true,
                auto_generate_strm: true,
                overwrite_existing: false,
                snapshot_id: 0,
                stage: "ingest".into(),
                status: "failed".into(),
                error_code: "E1".into(),
                error_message: "timeout".into(),
                attempts: 1,
                last_attempt_at: None,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap();
        engine.retry_pipeline_job(job_id).await.unwrap();
        let retried = db.store().get_media_pipeline_job(job_id).await.unwrap().unwrap();
        assert_eq!(retried.attempts, 2);
        assert_eq!(retried.status, "queued");

        engine.release_pipeline_job(job_id).await.unwrap();
        let released = db.store().get_media_pipeline_job(job_id).await.unwrap().unwrap();
        assert_eq!(released.stage, "released");
    }

    #[tokio::test]
    async fn organize_directory_counts_move_failure_and_marks_db_record_failed() {
        struct FailingMoveDriver {
            files: Vec<VfsFile>,
            renames: Mutex<HashMap<String, String>>,
        }

        #[async_trait]
        impl StorageDriver for FailingMoveDriver {
            fn kind(&self) -> VfsKind {
                VfsKind::P115
            }
            fn account_name(&self) -> &str {
                "fail115"
            }
            async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
                Ok(VfsFile {
                    id: format!("dir:{path}"),
                    name: "dir".into(),
                    path: path.into(),
                    is_dir: true,
                    ..Default::default()
                })
            }
            async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
                Ok(self.files.clone())
            }
            async fn list_flat_tree(
                &self,
                _d: &str,
                _r: &str,
                _t: Option<u8>,
            ) -> Result<Vec<VfsFile>> {
                Ok(self.files.clone())
            }
            async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
                unreachable!()
            }
            async fn mkdir(&self, _p: &str, n: &str) -> Result<String> {
                Ok(format!("dir:{n}"))
            }
            async fn move_files(&self, _d: &str, _ids: &[String]) -> Result<()> {
                Err(HexError::upstream("move denied by 115"))
            }
            async fn batch_rename(&self, r: &HashMap<String, String>) -> Result<()> {
                self.renames.lock().unwrap().extend(r.clone());
                Ok(())
            }
            async fn delete_files(&self, _ids: &[String]) -> Result<()> {
                Ok(())
            }
            async fn upload_file(&self, _l: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
                unreachable!()
            }
            async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
                Ok(vec![])
            }
            async fn space_info(&self) -> Result<SpaceInfo> {
                Ok(SpaceInfo::default())
            }
        }

        let db = Database::open_in_memory().await.unwrap();
        let engine = OrganizerEngine::new(
            db.store().clone(),
            EventBus::new(16),
            OrganizerConfig::default(),
        );
        let driver = Arc::new(FailingMoveDriver {
            files: vec![VfsFile {
                id: "fid-fail-1".into(),
                parent_id: "dir:/Inbox".into(),
                name: "Inception.2010.2160p.WEB-DL.mkv".into(),
                path: "/Inbox/Inception.2010.2160p.WEB-DL.mkv".into(),
                size: 5_000_000_000,
                is_dir: false,
                pick_code: "pc_fail".into(),
                ..Default::default()
            }],
            renames: Mutex::new(HashMap::new()),
        });

        let report = engine
            .organize_directory(driver.clone(), "fail-check", "/Inbox", false)
            .await
            .unwrap();
        assert_eq!(report.succeeded, 0);
        assert_eq!(report.failed, 1);
        assert!(report.errors.iter().any(|e| e.contains("move denied by 115")));
        assert!(
            driver.renames.lock().unwrap().contains_key("fid-fail-1"),
            "rename runs before move so target-dir filename collisions are avoided"
        );

        let records = db.store().list_organizer_records(10).await.unwrap();
        assert_eq!(records.len(), 1);
        assert_eq!(records[0].status, "failed");
        assert!(records[0].message.contains("move denied by 115"));
        assert_eq!(records[0].current_path, "/Inbox/Inception.2010.2160p.WEB-DL.mkv");
    }

    #[tokio::test]
    async fn organize_directory_path_keyed_driver_renames_updates_id_and_moves_cleanly() {
        struct PathKeyedMockDriver {
            files: Mutex<HashSet<String>>,
            dirs: Mutex<HashSet<String>>,
        }

        #[async_trait]
        impl StorageDriver for PathKeyedMockDriver {
            fn kind(&self) -> VfsKind {
                VfsKind::Local
            }
            fn account_name(&self) -> &str {
                "local-mock"
            }
            async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
                let norm = normalize_cloud_path(path);
                if norm == "/" || self.dirs.lock().unwrap().contains(&norm) {
                    Ok(VfsFile {
                        id: norm.clone(),
                        name: Path::new(&norm)
                            .file_name()
                            .map(|s| s.to_string_lossy().into_owned())
                            .unwrap_or_else(|| "/".into()),
                        path: norm,
                        is_dir: true,
                        ..Default::default()
                    })
                } else {
                    Err(HexError::NotFound(norm))
                }
            }
            async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
                Ok(vec![])
            }
            async fn list_flat_tree(
                &self,
                _d: &str,
                _r: &str,
                _t: Option<u8>,
            ) -> Result<Vec<VfsFile>> {
                Ok(self
                    .files
                    .lock()
                    .unwrap()
                    .iter()
                    .map(|p| VfsFile {
                        id: p.clone(),
                        name: Path::new(p)
                            .file_name()
                            .unwrap()
                            .to_string_lossy()
                            .into_owned(),
                        path: p.clone(),
                        size: 1024,
                        ..Default::default()
                    })
                    .collect())
            }
            async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
                unreachable!()
            }
            async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
                let p = normalize_cloud_path(&format!("{parent_id}/{name}"));
                self.dirs.lock().unwrap().insert(p.clone());
                Ok(p)
            }
            async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
                let mut set = self.files.lock().unwrap();
                for (old_id, new_name) in renames {
                    if !set.remove(old_id) {
                        return Err(HexError::NotFound(old_id.clone()));
                    }
                    let parent = Path::new(old_id)
                        .parent()
                        .map(|p| p.to_string_lossy().into_owned())
                        .unwrap_or_else(|| "/".into());
                    set.insert(normalize_cloud_path(&format!("{parent}/{new_name}")));
                }
                Ok(())
            }
            async fn move_files(&self, dst_dir_id: &str, ids: &[String]) -> Result<()> {
                let mut set = self.files.lock().unwrap();
                for id in ids {
                    if !set.remove(id) {
                        return Err(HexError::NotFound(id.clone()));
                    }
                    let fname = Path::new(id)
                        .file_name()
                        .unwrap()
                        .to_string_lossy()
                        .into_owned();
                    set.insert(normalize_cloud_path(&format!("{dst_dir_id}/{fname}")));
                }
                Ok(())
            }
            async fn delete_files(&self, _ids: &[String]) -> Result<()> {
                Ok(())
            }
            async fn upload_file(&self, _l: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
                unreachable!()
            }
            async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
                Ok(vec![])
            }
            async fn space_info(&self) -> Result<SpaceInfo> {
                Ok(SpaceInfo::default())
            }
        }

        let db = Database::open_in_memory().await.unwrap();
        let engine = OrganizerEngine::new(
            db.store().clone(),
            EventBus::new(16),
            OrganizerConfig::default(),
        );
        let driver = Arc::new(PathKeyedMockDriver {
            files: Mutex::new(HashSet::from([
                "/Inbox/Inception.2010.2160p.mkv".to_owned(),
            ])),
            dirs: Mutex::new(HashSet::from(["/Inbox".to_owned()])),
        });

        let report = engine
            .organize_directory(driver.clone(), "local-test", "/Inbox", false)
            .await
            .unwrap();
        assert_eq!(report.succeeded, 1);
        assert_eq!(report.failed, 0);
        assert!(
            driver
                .files
                .lock()
                .unwrap()
                .contains("/Media/Movies/Inception (2010)/Inception (2010).mkv")
        );
    }

    #[tokio::test]
    async fn organize_directory_skips_remote_conflict_and_avoids_redundant_dir_probes() {
        use std::sync::atomic::{AtomicUsize, Ordering};

        struct ConflictAndProbeDriver {
            dir_probes: AtomicUsize,
            mkdir_calls: AtomicUsize,
            list_calls: AtomicUsize,
            renames: Mutex<HashMap<String, String>>,
            moves: Mutex<Vec<(String, Vec<String>)>>,
            existing_target_dir: String,
            existing_target_files: Vec<VfsFile>,
            source_files: Vec<VfsFile>,
        }

        #[async_trait]
        impl StorageDriver for ConflictAndProbeDriver {
            fn kind(&self) -> VfsKind {
                VfsKind::P115
            }
            fn account_name(&self) -> &str {
                "probe115"
            }
            async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
                self.dir_probes.fetch_add(1, Ordering::SeqCst);
                let norm = normalize_cloud_path(path);
                if norm == "/Inbox" || norm == self.existing_target_dir {
                    Ok(VfsFile {
                        id: format!("dir:{norm}"),
                        name: norm.clone(),
                        path: norm,
                        is_dir: true,
                        ..Default::default()
                    })
                } else {
                    Err(HexError::NotFound(norm))
                }
            }
            async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
                self.list_calls.fetch_add(1, Ordering::SeqCst);
                if dir_id == format!("dir:{}", self.existing_target_dir) {
                    Ok(self.existing_target_files.clone())
                } else {
                    Ok(vec![])
                }
            }
            async fn list_flat_tree(
                &self,
                _d: &str,
                _r: &str,
                _t: Option<u8>,
            ) -> Result<Vec<VfsFile>> {
                Ok(self.source_files.clone())
            }
            async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
                unreachable!()
            }
            async fn mkdir(&self, _p: &str, n: &str) -> Result<String> {
                self.mkdir_calls.fetch_add(1, Ordering::SeqCst);
                Ok(format!("dir:new:{n}"))
            }
            async fn move_files(&self, dst: &str, ids: &[String]) -> Result<()> {
                self.moves
                    .lock()
                    .unwrap()
                    .push((dst.to_owned(), ids.to_vec()));
                Ok(())
            }
            async fn batch_rename(&self, r: &HashMap<String, String>) -> Result<()> {
                self.renames.lock().unwrap().extend(r.clone());
                Ok(())
            }
            async fn delete_files(&self, _ids: &[String]) -> Result<()> {
                Ok(())
            }
            async fn upload_file(&self, _l: &Path, _d: &str, _n: &str) -> Result<UploadOutcome> {
                unreachable!()
            }
            async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
                Ok(vec![])
            }
            async fn space_info(&self) -> Result<SpaceInfo> {
                Ok(SpaceInfo::default())
            }
        }

        let db = Database::open_in_memory().await.unwrap();
        let engine = OrganizerEngine::new(
            db.store().clone(),
            EventBus::new(16),
            OrganizerConfig::default(),
        );
        let driver = Arc::new(ConflictAndProbeDriver {
            dir_probes: AtomicUsize::new(0),
            mkdir_calls: AtomicUsize::new(0),
            list_calls: AtomicUsize::new(0),
            renames: Mutex::new(HashMap::new()),
            moves: Mutex::new(Vec::new()),
            existing_target_dir: "/Media/Movies/Inception (2010)".into(),
            existing_target_files: vec![VfsFile {
                id: "fid-existing".into(),
                parent_id: "dir:/Media/Movies/Inception (2010)".into(),
                name: "Inception (2010).mkv".into(),
                path: "/Media/Movies/Inception (2010)/Inception (2010).mkv".into(),
                size: 4_000_000_000,
                ..Default::default()
            }],
            source_files: vec![
                // Collides with pre-existing remote file -> must NOT be renamed or moved!
                VfsFile {
                    id: "fid-dup".into(),
                    parent_id: "dir:/Inbox".into(),
                    name: "Inception.2010.2160p.mkv".into(),
                    path: "/Inbox/Inception.2010.2160p.mkv".into(),
                    size: 5_000_000_000,
                    ..Default::default()
                },
                // Targets brand-new nested dir -> skips guaranteed-miss probes & skips list_dir!
                VfsFile {
                    id: "fid-fresh".into(),
                    parent_id: "dir:/Inbox".into(),
                    name: "Dune.2021.2160p.mkv".into(),
                    path: "/Inbox/Dune.2021.2160p.mkv".into(),
                    size: 6_000_000_000,
                    ..Default::default()
                },
            ],
        });

        let report = engine
            .organize_directory(driver.clone(), "wave5-check", "/Inbox", false)
            .await
            .unwrap();
        assert_eq!(report.succeeded, 1);
        assert_eq!(report.failed, 1);
        assert!(
            report
                .errors
                .iter()
                .any(|e| e.contains("remote target already exists"))
        );
        assert!(!driver.renames.lock().unwrap().contains_key("fid-dup"));
        assert!(driver.renames.lock().unwrap().contains_key("fid-fresh"));
        // Only 1 list_dir call (for pre-existing Inception dir); brand-new Dune dir makes 0 list_dir calls!
        assert_eq!(driver.list_calls.load(Ordering::SeqCst), 1);
        // mkdir created /Media, Movies, Dune (2021) without probing child segments after /Media missed.
        assert_eq!(driver.mkdir_calls.load(Ordering::SeqCst), 3);
    }
}
