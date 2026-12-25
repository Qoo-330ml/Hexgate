use std::collections::HashMap;
use std::path::Path;
use std::sync::Arc;

use hexgate_core::{
    normalize_cloud_path, EventBus, OrganizerConfig, Result, StorageDriver, VfsFile,
};
use hexgate_db::{OrganizerRecordRow, Store};
use serde::{Deserialize, Serialize};
use tracing::info;

use crate::parser::{parse_media_filename, MediaKind, ParsedMedia};
use crate::template::render_target_path;
use crate::tmdb::{TmdbClient, TmdbMatch};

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

            // 1. Check human correction memory before querying TMDB
            let mut tmdb_match = None;
            if let Ok(Some(corr)) = self
                .store
                .find_organizer_correction(
                    &parsed.title.to_ascii_lowercase(),
                    parsed.year.unwrap_or(0) as i64,
                    media_type,
                )
                .await
            {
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
            if tmdb_match.is_none() && self.tmdb.is_configured() {
                if let Ok(found) = self.tmdb.search(media_type, &parsed.title, parsed.year).await {
                    tmdb_match = found;
                }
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

        // Batch execute: group moves by target_dir and collect all renames into a single batch_rename call!
        let mut dir_cache: HashMap<String, String> = HashMap::new();
        let mut moves_by_dir: HashMap<String, Vec<String>> = HashMap::new();
        let mut renames: HashMap<String, String> = HashMap::new();

        for item in &report.items {
            let dst_dir_id = match ensure_cloud_dir(&driver, &mut dir_cache, &item.target_dir).await
            {
                Ok(id) => id,
                Err(e) => {
                    report.failed += 1;
                    report
                        .errors
                        .push(format!("mkdir {}: {e}", item.target_dir));
                    continue;
                }
            };
            moves_by_dir
                .entry(dst_dir_id)
                .or_default()
                .push(item.file.id.clone());
            if item.file.name != item.target_name {
                renames.insert(item.file.id.clone(), item.target_name.clone());
            }
        }

        for (dst_id, file_ids) in &moves_by_dir {
            if let Err(e) = driver.move_files(dst_id, file_ids).await {
                report.failed += file_ids.len();
                report.errors.push(format!("move to {dst_id}: {e}"));
            }
        }
        if !renames.is_empty() {
            if let Err(e) = driver.batch_rename(&renames).await {
                report.errors.push(format!("batch_rename: {e}"));
            }
        }

        for item in &report.items {
            report.succeeded += 1;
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
                    status: "succeeded".into(),
                    original_name: item.file.name.clone(),
                    original_path: item.file.path.clone(),
                    current_path: item.target_path.clone(),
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
                    message: String::new(),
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
}

async fn ensure_cloud_dir(
    driver: &Arc<dyn StorageDriver>,
    cache: &mut HashMap<String, String>,
    remote_path: &str,
) -> Result<String> {
    let norm = normalize_cloud_path(remote_path);
    if let Some(id) = cache.get(&norm) {
        return Ok(id.clone());
    }
    if norm == "/" {
        cache.insert("/".into(), "0".into());
        return Ok("0".into());
    }
    if let Ok(d) = driver.get_dir_by_path(&norm).await {
        cache.insert(norm, d.id.clone());
        return Ok(d.id);
    }
    let mut cur = "0".to_owned();
    let mut built = String::new();
    for seg in norm.trim_start_matches('/').split('/').filter(|s| !s.is_empty()) {
        built.push('/');
        built.push_str(seg);
        if let Some(c) = cache.get(&built) {
            cur = c.clone();
            continue;
        }
        cur = match driver.get_dir_by_path(&built).await {
            Ok(d) => d.id,
            Err(_) => driver.mkdir(&cur, seg).await?,
        };
        cache.insert(built.clone(), cur.clone());
    }
    Ok(cur)
}
