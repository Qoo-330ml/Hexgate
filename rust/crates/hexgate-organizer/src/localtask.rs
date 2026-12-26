//! Local filesystem media organizer (aligned with Go `localtask.go`).
//!
//! Supports `move`, `hardlink` (with same-FS & cross-device policy), `copy` (atomic tmp+rename),
//! sidecar subtitle/NFO following with synced rename, `LocalSkipIndex`, metadata scraping,
//! and optional empty source directory cleanup.

use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::sync::Arc;

use hexgate_core::{
    CategoryPolicyConfig, EventBus, HexError, OrganizerTaskConfig, Result,
};
use hexgate_db::{normalize_organizer_correction_title, OrganizerRecordRow, Store};
use serde::{Deserialize, Serialize};

use crate::confidence::{assess_match_confidence, CONFIDENCE_CORRECTION, CONFIDENCE_DOUBAN_FALLBACK, CONFIDENCE_LOCKED};
use crate::douban::DoubanClient;
use crate::media_context::MediaHint;
use crate::metadata::MetadataScraper;
use crate::naming::{
    category_dest_path, format_episode_filename_with_fields, format_extra_filename_with_fields,
    format_movie_filename_with_fields, movie_base_name, season_dir_name,
};
use crate::parser::{
    contains_cjk, is_episode_name, is_extra_or_sample_video, is_generic_container_dir,
    is_hard_sample_or_trailer, is_parsed_episode, is_season_directory_name, is_sidecar_file,
    is_video_file, parse_media_with_context, should_archive_to_extras,
    should_ignore_local_entry_name, should_skip_episode, MediaKind, ParsedMedia,
};
use crate::tmdb::{normalized_tmdb_title, TmdbClient, TmdbMatch};
use crate::variety::normalize_episode_sequence_for_match;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum LocalTransferMode {
    Move,
    Hardlink,
    Copy,
}

impl LocalTransferMode {
    pub fn parse(raw: &str) -> Result<Self> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "move" => Ok(Self::Move),
            "hardlink" | "link" => Ok(Self::Hardlink),
            "copy" | "" => Ok(Self::Copy),
            other => Err(HexError::InvalidInput(format!(
                "不支持的本地整理方式: {other}（支持 move / hardlink / copy）"
            ))),
        }
    }

    pub fn label(self) -> &'static str {
        match self {
            Self::Move => "移动",
            Self::Hardlink => "硬链接",
            Self::Copy => "复制",
        }
    }
}

/// Strategy when `hardlink` encounters cross-filesystem (`EXDEV` / `CrossesDevices`).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CrossDevicePolicy {
    /// Fail explicitly when source and destination are on different filesystems.
    Error,
    /// Gracefully fall back to atomic copy when hardlinking across filesystems.
    #[default]
    CopyFallback,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct LocalOrganizerOptions {
    pub clean_empty_source_dirs: bool,
    pub follow_sidecars: bool,
    pub cross_device_policy: CrossDevicePolicy,
    pub overwrite_existing: bool,
}

impl Default for LocalOrganizerOptions {
    fn default() -> Self {
        Self {
            clean_empty_source_dirs: false,
            follow_sidecars: true,
            cross_device_policy: CrossDevicePolicy::CopyFallback,
            overwrite_existing: false,
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct LocalOrganizeItemResult {
    pub source_path: PathBuf,
    pub target_path: PathBuf,
    pub media_type: String,
    pub status: String,
    pub sidecars_followed: usize,
    pub message: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct LocalOrganizeReport {
    pub task_name: String,
    pub mode: String,
    pub processed: usize,
    pub succeeded: usize,
    pub skipped: usize,
    pub needs_review: usize,
    pub failed: usize,
    pub sidecars_followed: usize,
    pub empty_dirs_removed: usize,
    pub movie_count: usize,
    pub tv_count: usize,
    pub strm_paths: Vec<String>,
    pub items: Vec<LocalOrganizeItemResult>,
    pub errors: Vec<String>,
}

/// Skip index preventing duplicate re-processing of already organized local files (Go `localSkipIndex`).
#[derive(Debug, Default)]
pub struct LocalSkipIndex {
    records: HashMap<String, String>,
    dir_entries: HashMap<PathBuf, HashSet<String>>,
}

impl LocalSkipIndex {
    pub async fn load(store: &Store, task_index: i64) -> Result<Self> {
        let rows = store.list_succeeded_organizer_records_by_task(task_index).await?;
        let mut records = HashMap::with_capacity(rows.len());
        for row in rows {
            let orig = clean_local_path(&row.original_path);
            if !orig.is_empty() && !row.target_path.trim().is_empty() {
                records.entry(orig).or_insert_with(|| row.target_path.clone());
            }
        }
        Ok(Self {
            records,
            dir_entries: HashMap::new(),
        })
    }

    pub fn should_skip(&mut self, source_path: &Path) -> bool {
        let key = clean_local_path(&source_path.to_string_lossy());
        let Some(target) = self.records.get(&key).cloned() else {
            return false;
        };
        let target_path = Path::new(target.trim());
        self.path_exists_cached(target_path)
    }

    fn path_exists_cached(&mut self, path: &Path) -> bool {
        let Some(dir) = path.parent() else {
            return path.exists();
        };
        let Some(name) = path.file_name().and_then(|s| s.to_str()) else {
            return path.exists();
        };
        let entries = self.dir_entries.entry(dir.to_path_buf()).or_insert_with(|| {
            let mut set = HashSet::new();
            if let Ok(rd) = std::fs::read_dir(dir) {
                for entry in rd.flatten() {
                    if let Some(n) = entry.file_name().to_str() {
                        set.insert(n.to_owned());
                    }
                }
            }
            set
        });
        entries.contains(name)
    }
}

pub struct LocalOrganizer {
    store: Store,
    events: EventBus,
    tmdb: Arc<TmdbClient>,
    douban: Arc<DoubanClient>,
    scraper: MetadataScraper,
}

impl LocalOrganizer {
    pub fn new(
        store: Store,
        events: EventBus,
        tmdb: Arc<TmdbClient>,
        douban: Arc<DoubanClient>,
    ) -> Self {
        let scraper = MetadataScraper::new(tmdb.clone());
        Self {
            store,
            events,
            tmdb,
            douban,
            scraper,
        }
    }

    /// Execute a local organizer task (`move` / `hardlink` / `copy`).
    pub async fn run_task(
        &self,
        task_index: usize,
        task: &OrganizerTaskConfig,
        movie_policy: &CategoryPolicyConfig,
        tv_policy: &CategoryPolicyConfig,
        hint: Option<&MediaHint>,
        opts: &LocalOrganizerOptions,
    ) -> Result<LocalOrganizeReport> {
        let mode = LocalTransferMode::parse(&task.local_mode)?;
        let src_root = PathBuf::from(task.source_path.trim());
        if !src_root.is_dir() {
            return Err(HexError::NotFound(format!(
                "来源路径不是有效目录: {}",
                task.source_path
            )));
        }
        if task.movie_dest_path.trim().is_empty() && task.tv_dest_path.trim().is_empty() {
            return Err(HexError::Config(format!(
                "任务 {} 至少需要配置一个目标目录",
                task.name
            )));
        }

        if let Some(h) = hint {
            h.effective_context().validate()?;
        }

        let mut report = LocalOrganizeReport {
            task_name: task.name.clone(),
            mode: mode.label().to_owned(),
            ..Default::default()
        };

        let mut skip_index = if opts.overwrite_existing || hint.is_some_and(|h| h.overwrite_existing)
        {
            None
        } else {
            LocalSkipIndex::load(&self.store, task_index as i64).await.ok()
        };

        let mut discovered_videos = Vec::new();
        collect_local_videos(&src_root, task.min_video_size_mb, &mut discovered_videos)?;

        if let Some(h) = hint {
            let paths: Vec<String> = discovered_videos
                .iter()
                .map(|(p, _)| p.to_string_lossy().into_owned())
                .collect();
            h.effective_context().validate_files(&paths)?;
        }

        // Partition discovered videos into movies and TV groups
        let mut movie_files: Vec<(PathBuf, i64, ParsedMedia)> = Vec::new();
        let mut tv_groups: HashMap<String, Vec<(PathBuf, i64, ParsedMedia)>> = HashMap::new();

        for (video_path, file_size) in discovered_videos {
            if let Some(ref mut idx) = skip_index
                && idx.should_skip(&video_path)
            {
                report.skipped += 1;
                continue;
            }
            let file_name = video_path
                .file_name()
                .and_then(|s| s.to_str())
                .unwrap_or("");
            if is_hard_sample_or_trailer(file_name) {
                report.skipped += 1;
                continue;
            }
            let mut parsed = parse_media_with_context(&video_path.to_string_lossy());
            if let Some(h) = hint {
                parsed = h
                    .effective_context()
                    .apply_season_fallback(&video_path.to_string_lossy(), parsed);
            }

            let is_tv = if let Some(h) = hint
                && h.effective_context().is_locked()
            {
                h.effective_context().media_type.eq_ignore_ascii_case("tv")
            } else {
                is_episode_name(file_name)
                    || parsed.season_explicit
                    || parsed.episode.is_some()
                    || matches!(parsed.kind, Some(MediaKind::Tv | MediaKind::Anime))
                    || video_path
                        .parent()
                        .and_then(|p| p.file_name())
                        .and_then(|s| s.to_str())
                        .is_some_and(is_season_directory_name)
            };

            if is_tv {
                let show_key = normalized_tmdb_title(&parsed.title);
                tv_groups
                    .entry(show_key)
                    .or_default()
                    .push((video_path, file_size, parsed));
            } else {
                movie_files.push((video_path, file_size, parsed));
            }
        }

        // Process Movies
        for (video_path, file_size, parsed) in movie_files {
            if task.movie_dest_path.trim().is_empty() {
                report.skipped += 1;
                continue;
            }
            report.processed += 1;
            let file_name = video_path
                .file_name()
                .and_then(|s| s.to_str())
                .unwrap_or("")
                .to_owned();
            let tmdb_match = self
                .resolve_match("movie", &parsed, hint)
                .await
                .unwrap_or(None);

            let assessment =
                assess_match_confidence(tmdb_match.as_ref(), &parsed, "movie", file_size);
            if assessment.needs_review {
                report.needs_review += 1;
                let rec_id = self
                    .record_local_result(
                        task_index as i64,
                        task,
                        "movie",
                        &file_name,
                        &video_path,
                        &video_path,
                        file_size,
                        &parsed,
                        tmdb_match.as_ref(),
                        "",
                        "needs_review",
                        &assessment.review_reason,
                        hint.map(|h| h.pipeline_job_id).unwrap_or(0),
                    )
                    .await;
                let _ = self
                    .store
                    .upsert_organizer_record_meta(
                        rec_id,
                        &assessment.confidence,
                        &assessment.review_reason,
                        assessment.ambiguous_count,
                    )
                    .await;
                report.items.push(LocalOrganizeItemResult {
                    source_path: video_path,
                    target_path: PathBuf::new(),
                    media_type: "movie".into(),
                    status: "needs_review".into(),
                    sidecars_followed: 0,
                    message: assessment.review_reason,
                });
                continue;
            }

            let title = tmdb_match
                .as_ref()
                .map(|m| m.title.as_str())
                .filter(|s| !s.is_empty())
                .unwrap_or(&parsed.title);
            let year = tmdb_match.as_ref().and_then(|m| m.year).or(parsed.year);
            let ext = video_path
                .extension()
                .and_then(|s| s.to_str())
                .map(|s| format!(".{s}"))
                .unwrap_or_else(|| parsed.ext.clone());
            let new_name = format_movie_filename_with_fields(
                title,
                year,
                &parsed,
                &ext,
                &task.movie_naming_fields,
            );
            let cat_dir =
                category_dest_path(&task.movie_dest_path, tmdb_match.as_ref(), movie_policy);
            let dest_dir = PathBuf::from(cat_dir).join(movie_base_name(title, year));
            let dest_path = dest_dir.join(&new_name);

            if task.dry_run {
                report.succeeded += 1;
                report.movie_count += 1;
                report.items.push(LocalOrganizeItemResult {
                    source_path: video_path,
                    target_path: dest_path,
                    media_type: "movie".into(),
                    status: "success".into(),
                    sidecars_followed: 0,
                    message: "dry-run".into(),
                });
                continue;
            }

            match transfer_local_file(&video_path, &dest_path, mode, opts.cross_device_policy) {
                Ok(()) => {
                    let sidecars = if opts.follow_sidecars {
                        follow_sidecar_files(
                            &video_path,
                            &dest_path,
                            mode,
                            opts.cross_device_policy,
                        )
                    } else {
                        0
                    };
                    report.succeeded += 1;
                    report.movie_count += 1;
                    report.sidecars_followed += sidecars;
                    report.strm_paths.push(dest_path.to_string_lossy().into_owned());

                    let rec_id = self
                        .record_local_result(
                            task_index as i64,
                            task,
                            "movie",
                            &file_name,
                            &video_path,
                            &dest_path,
                            file_size,
                            &parsed,
                            tmdb_match.as_ref(),
                            &new_name,
                            "success",
                            mode.label(),
                            hint.map(|h| h.pipeline_job_id).unwrap_or(0),
                        )
                        .await;
                    let _ = self
                        .store
                        .upsert_organizer_record_meta(
                            rec_id,
                            &assessment.confidence,
                            &assessment.review_reason,
                            assessment.ambiguous_count,
                        )
                        .await;

                    if task.metadata.enabled
                        && let Some(ref m) = tmdb_match
                    {
                        let _ = self
                            .scraper
                            .scrape_for_video(&task.metadata, m, &dest_path, &parsed)
                            .await;
                    }

                    report.items.push(LocalOrganizeItemResult {
                        source_path: video_path,
                        target_path: dest_path,
                        media_type: "movie".into(),
                        status: "success".into(),
                        sidecars_followed: sidecars,
                        message: mode.label().to_owned(),
                    });
                }
                Err(e) => {
                    let msg = e.to_string();
                    report.failed += 1;
                    report.errors.push(msg.clone());
                    let _ = self
                        .record_local_result(
                            task_index as i64,
                            task,
                            "movie",
                            &file_name,
                            &video_path,
                            &video_path,
                            file_size,
                            &parsed,
                            tmdb_match.as_ref(),
                            &new_name,
                            "failed",
                            &msg,
                            hint.map(|h| h.pipeline_job_id).unwrap_or(0),
                        )
                        .await;
                }
            }
        }

        // Process TV Groups (with batch variety alignment!)
        for (_group_key, mut group_items) in tv_groups {
            if task.tv_dest_path.trim().is_empty() {
                report.skipped += group_items.len();
                continue;
            }
            group_items.sort_by(|a, b| a.0.cmp(&b.0));
            let first_parsed = group_items[0].2.clone();
            let mut tmdb_match = self
                .resolve_match("tv", &first_parsed, hint)
                .await
                .unwrap_or(None);

            let parsed_batch: Vec<ParsedMedia> = group_items.iter().map(|(_, _, p)| p.clone()).collect();
            if let Some(ref mut m) = tmdb_match {
                self.tmdb.enrich_variety_seasons(m, &parsed_batch).await;
            }
            let aligned_batch =
                normalize_episode_sequence_for_match(&parsed_batch, tmdb_match.as_ref());

            let mut any_tv_ok = false;
            for ((video_path, file_size, _), ep) in group_items.into_iter().zip(aligned_batch) {
                let file_name = video_path
                    .file_name()
                    .and_then(|s| s.to_str())
                    .unwrap_or("")
                    .to_owned();
                let archive_extra = should_archive_to_extras(&ep, &file_name);
                if !archive_extra
                    && (should_skip_episode(&ep) || is_extra_or_sample_video(&file_name))
                {
                    report.skipped += 1;
                    continue;
                }
                if !archive_extra && !is_parsed_episode(&ep, &file_name) {
                    report.skipped += 1;
                    continue;
                }

                report.processed += 1;
                let assessment =
                    assess_match_confidence(tmdb_match.as_ref(), &ep, "tv", file_size);
                if assessment.needs_review {
                    report.needs_review += 1;
                    let rec_id = self
                        .record_local_result(
                            task_index as i64,
                            task,
                            "tv",
                            &file_name,
                            &video_path,
                            &video_path,
                            file_size,
                            &ep,
                            tmdb_match.as_ref(),
                            "",
                            "needs_review",
                            &assessment.review_reason,
                            hint.map(|h| h.pipeline_job_id).unwrap_or(0),
                        )
                        .await;
                    let _ = self
                        .store
                        .upsert_organizer_record_meta(
                            rec_id,
                            &assessment.confidence,
                            &assessment.review_reason,
                            assessment.ambiguous_count,
                        )
                        .await;
                    continue;
                }

                let title = tmdb_match
                    .as_ref()
                    .map(|m| m.title.as_str())
                    .filter(|s| !s.is_empty())
                    .unwrap_or(&ep.title);
                let year = tmdb_match.as_ref().and_then(|m| m.year).or(ep.year);
                let ext = video_path
                    .extension()
                    .and_then(|s| s.to_str())
                    .map(|s| format!(".{s}"))
                    .unwrap_or_else(|| ep.ext.clone());
                let cat_dir =
                    category_dest_path(&task.tv_dest_path, tmdb_match.as_ref(), tv_policy);
                let show_dir = PathBuf::from(cat_dir).join(movie_base_name(title, year));
                let (dest_dir, new_name) = if archive_extra {
                    (
                        show_dir.join("extras"),
                        format_extra_filename_with_fields(
                            title,
                            &ep,
                            &ext,
                            &task.tv_naming_fields,
                        ),
                    )
                } else {
                    (
                        show_dir.join(season_dir_name(ep.season.unwrap_or(1))),
                        format_episode_filename_with_fields(
                            title,
                            &ep,
                            &ext,
                            &task.tv_naming_fields,
                        ),
                    )
                };
                let dest_path = dest_dir.join(&new_name);

                if task.dry_run {
                    report.succeeded += 1;
                    any_tv_ok = true;
                    report.items.push(LocalOrganizeItemResult {
                        source_path: video_path,
                        target_path: dest_path,
                        media_type: "tv".into(),
                        status: "success".into(),
                        sidecars_followed: 0,
                        message: "dry-run".into(),
                    });
                    continue;
                }

                match transfer_local_file(&video_path, &dest_path, mode, opts.cross_device_policy) {
                    Ok(()) => {
                        let sidecars = if opts.follow_sidecars {
                            follow_sidecar_files(
                                &video_path,
                                &dest_path,
                                mode,
                                opts.cross_device_policy,
                            )
                        } else {
                            0
                        };
                        report.succeeded += 1;
                        any_tv_ok = true;
                        report.sidecars_followed += sidecars;
                        report.strm_paths.push(dest_path.to_string_lossy().into_owned());

                        let rec_id = self
                            .record_local_result(
                                task_index as i64,
                                task,
                                "tv",
                                &file_name,
                                &video_path,
                                &dest_path,
                                file_size,
                                &ep,
                                tmdb_match.as_ref(),
                                &new_name,
                                "success",
                                mode.label(),
                                hint.map(|h| h.pipeline_job_id).unwrap_or(0),
                            )
                            .await;
                        let _ = self
                            .store
                            .upsert_organizer_record_meta(
                                rec_id,
                                &assessment.confidence,
                                &assessment.review_reason,
                                assessment.ambiguous_count,
                            )
                            .await;

                        if task.metadata.enabled
                            && let Some(ref m) = tmdb_match
                        {
                            let _ = self
                                .scraper
                                .scrape_for_video(&task.metadata, m, &dest_path, &ep)
                                .await;
                        }

                        report.items.push(LocalOrganizeItemResult {
                            source_path: video_path,
                            target_path: dest_path,
                            media_type: "tv".into(),
                            status: "success".into(),
                            sidecars_followed: sidecars,
                            message: mode.label().to_owned(),
                        });
                    }
                    Err(e) => {
                        let msg = e.to_string();
                        report.failed += 1;
                        report.errors.push(msg.clone());
                        let _ = self
                            .record_local_result(
                                task_index as i64,
                                task,
                                "tv",
                                &file_name,
                                &video_path,
                                &video_path,
                                file_size,
                                &ep,
                                tmdb_match.as_ref(),
                                &new_name,
                                "failed",
                                &msg,
                                hint.map(|h| h.pipeline_job_id).unwrap_or(0),
                            )
                            .await;
                    }
                }
            }
            if any_tv_ok {
                report.tv_count += 1;
            }
        }

        // Optional cleanup of empty source subdirectories (never removes `src_root` itself)
        if !task.dry_run && opts.clean_empty_source_dirs && mode == LocalTransferMode::Move {
            report.empty_dirs_removed = cleanup_empty_subdirs(&src_root);
        }

        self.events.publish(
            "organize.local.completed",
            serde_json::json!({
                "task_name": task.name,
                "mode": mode.label(),
                "succeeded": report.succeeded,
                "skipped": report.skipped,
                "needs_review": report.needs_review,
                "failed": report.failed,
            }),
        );

        Ok(report)
    }

    async fn resolve_match(
        &self,
        media_type: &str,
        parsed: &ParsedMedia,
        hint: Option<&MediaHint>,
    ) -> Result<Option<TmdbMatch>> {
        if let Some(h) = hint {
            let ctx = h.effective_context();
            if ctx.is_locked() {
                if self.tmdb.is_configured()
                    && let Ok(Some(mut m)) = self.tmdb.get_by_id(&ctx.media_type, ctx.tmdb_id).await
                {
                    if !ctx.canonical_title.trim().is_empty() {
                        m.title = ctx.canonical_title.trim().to_owned();
                    }
                    if ctx.year.is_some() {
                        m.year = ctx.year;
                    }
                    m.confidence = CONFIDENCE_LOCKED.to_owned();
                    return Ok(Some(m));
                }
                return Ok(Some(TmdbMatch {
                    tmdb_id: ctx.tmdb_id,
                    title: ctx.canonical_title.clone(),
                    original_title: ctx.original_title.clone(),
                    year: ctx.year,
                    media_type: ctx.media_type.clone(),
                    confidence: CONFIDENCE_LOCKED.to_owned(),
                    ..Default::default()
                }));
            }
        }

        // Human correction table
        let norm_title = normalize_organizer_correction_title(&parsed.title);
        if !norm_title.is_empty()
            && let Ok(Some(corr)) = self
                .store
                .find_organizer_correction(&norm_title, parsed.year.unwrap_or(0) as i64, media_type)
                .await
        {
            if self.tmdb.is_configured()
                && corr.corrected_tmdb_id > 0
                && let Ok(Some(mut m)) = self
                    .tmdb
                    .get_by_id(media_type, corr.corrected_tmdb_id)
                    .await
            {
                m.confidence = CONFIDENCE_CORRECTION.to_owned();
                return Ok(Some(m));
            }
            return Ok(Some(TmdbMatch {
                tmdb_id: corr.corrected_tmdb_id,
                title: corr.corrected_title,
                original_title: parsed.title.clone(),
                year: parsed.year,
                media_type: media_type.to_owned(),
                confidence: CONFIDENCE_CORRECTION.to_owned(),
                ..Default::default()
            }));
        }

        // Explicit `{tmdb-123}` tag in filename/path
        if let Some(tid) = parsed.tmdb_id_hint
            && self.tmdb.is_configured()
            && let Ok(Some(mut m)) = self.tmdb.get_by_id(media_type, tid).await
        {
            m.confidence = CONFIDENCE_LOCKED.to_owned();
            return Ok(Some(m));
        }

        if !self.tmdb.is_configured() {
            return Ok(None);
        }

        let found = if media_type == "tv" {
            self.tmdb.search_tv(&parsed.title, parsed.year).await?
        } else {
            self.tmdb.search_parsed_movie(parsed).await?
        };
        if found.is_some() {
            return Ok(found);
        }

        // Douban fallback for CJK titles
        if contains_cjk(&parsed.title)
            && let Ok(Some(subj)) = self.douban.search_subject(&parsed.title, media_type).await
        {
            let y = parsed.year.or(subj.year);
            for cand in [subj.original_title.as_str(), subj.title.as_str()] {
                let c = cand.trim();
                if c.is_empty() || normalized_tmdb_title(c) == normalized_tmdb_title(&parsed.title) {
                    continue;
                }
                if let Ok(Some(mut m)) = self.tmdb.search(media_type, c, y).await {
                    m.confidence = CONFIDENCE_DOUBAN_FALLBACK.to_owned();
                    return Ok(Some(m));
                }
            }
        }

        Ok(None)
    }

    #[allow(clippy::too_many_arguments)]
    async fn record_local_result(
        &self,
        task_index: i64,
        task: &OrganizerTaskConfig,
        media_type: &str,
        original_name: &str,
        original_path: &Path,
        current_path: &Path,
        file_size: i64,
        parsed: &ParsedMedia,
        tmdb: Option<&TmdbMatch>,
        target_name: &str,
        status: &str,
        message: &str,
        pipeline_job_id: i64,
    ) -> i64 {
        let orig_str = clean_local_path(&original_path.to_string_lossy());
        let cur_str = clean_local_path(&current_path.to_string_lossy());
        self.store
            .insert_organizer_record(&OrganizerRecordRow {
                id: 0,
                pipeline_job_id,
                task_index,
                task_name: task.name.clone(),
                media_type: media_type.to_owned(),
                status: status.to_owned(),
                original_name: original_name.to_owned(),
                original_path: orig_str,
                current_path: cur_str.clone(),
                remote_file_id: String::new(),
                pick_code: String::new(),
                sha1: String::new(),
                file_size,
                target_name: target_name.to_owned(),
                target_path: cur_str,
                tmdb_id: tmdb.map(|m| m.tmdb_id).unwrap_or(0),
                tmdb_title: tmdb
                    .map(|m| m.title.clone())
                    .unwrap_or_else(|| parsed.title.clone()),
                tmdb_year: tmdb
                    .and_then(|m| m.year)
                    .or(parsed.year)
                    .unwrap_or(0) as i64,
                season: parsed.season.unwrap_or(0) as i64,
                episode: parsed.episode.unwrap_or(0) as i64,
                quality: parsed.resolution.clone(),
                source: parsed.source.clone(),
                video_codec: parsed.video_codec.clone(),
                message: message.to_owned(),
                manual_override: false,
                created_at: String::new(),
                updated_at: String::new(),
            })
            .await
            .unwrap_or(0)
    }
}

// =============================================================================
// Filesystem Primitives (Move / Hardlink / Atomic Copy / Sidecars / Empty Dir Cleanup)
// =============================================================================

pub fn transfer_local_file(
    src: &Path,
    dst: &Path,
    mode: LocalTransferMode,
    cross_device: CrossDevicePolicy,
) -> Result<()> {
    if let Some(parent) = dst.parent() {
        std::fs::create_dir_all(parent).map_err(HexError::Io)?;
    }
    if src == dst {
        return Ok(());
    }
    if is_same_inode(src, dst) {
        // In Move mode, when src and dst are distinct hardlinks to the same inode,
        // remove the source link so the move completes cleanly and source dirs can empty.
        if mode == LocalTransferMode::Move {
            return std::fs::remove_file(src).map_err(HexError::Io);
        }
        return Ok(());
    }
    match mode {
        LocalTransferMode::Move => match std::fs::rename(src, dst) {
            Ok(()) => Ok(()),
            Err(e) if is_cross_device_err(&e) => {
                atomic_copy_file(src, dst)?;
                std::fs::remove_file(src).map_err(HexError::Io)
            }
            Err(e) => Err(HexError::Io(e)),
        },
        LocalTransferMode::Hardlink => {
            if dst.exists() {
                if dst.is_dir() {
                    return Err(HexError::InvalidInput(format!(
                        "目标路径已存在且是目录: {}",
                        dst.display()
                    )));
                }
                std::fs::remove_file(dst).map_err(HexError::Io)?;
            }
            match std::fs::hard_link(src, dst) {
                Ok(()) => Ok(()),
                Err(e) if is_cross_device_err(&e) => match cross_device {
                    CrossDevicePolicy::CopyFallback => atomic_copy_file(src, dst),
                    CrossDevicePolicy::Error => Err(HexError::Io(e)),
                },
                Err(e) => Err(HexError::Io(e)),
            }
        }
        LocalTransferMode::Copy => atomic_copy_file(src, dst),
    }
}

pub fn atomic_copy_file(src: &Path, dst: &Path) -> Result<()> {
    let parent = dst.parent().unwrap_or_else(|| Path::new("."));
    std::fs::create_dir_all(parent).map_err(HexError::Io)?;
    let tmp_name = format!(
        ".hexgate-copy-{}-{}.tmp",
        std::process::id(),
        dst.file_name().and_then(|s| s.to_str()).unwrap_or("file")
    );
    let tmp_path = parent.join(tmp_name);
    if let Err(e) = std::fs::copy(src, &tmp_path) {
        let _ = std::fs::remove_file(&tmp_path);
        return Err(HexError::Io(e));
    }
    std::fs::rename(&tmp_path, dst).map_err(|e| {
        let _ = std::fs::remove_file(&tmp_path);
        HexError::Io(e)
    })
}

/// Move/hardlink/copy matching sidecar files (subtitles `.zh.srt`/`.chs.ass`, `.nfo`, etc.)
/// alongside the renamed main video, preserving language/track suffixes.
pub fn follow_sidecar_files(
    src_video: &Path,
    dst_video: &Path,
    mode: LocalTransferMode,
    cross_device: CrossDevicePolicy,
) -> usize {
    let (Some(src_dir), Some(dst_dir)) = (src_video.parent(), dst_video.parent()) else {
        return 0;
    };
    let (Some(src_stem), Some(dst_stem)) = (
        src_video.file_stem().and_then(|s| s.to_str()),
        dst_video.file_stem().and_then(|s| s.to_str()),
    ) else {
        return 0;
    };
    let Ok(entries) = std::fs::read_dir(src_dir) else {
        return 0;
    };

    let src_stem_lc = src_stem.to_lowercase();
    let mut followed = 0usize;
    for entry in entries.flatten() {
        let path = entry.path();
        if path.is_dir() || path == src_video {
            continue;
        }
        let Some(name) = path.file_name().and_then(|s| s.to_str()) else {
            continue;
        };
        if !is_sidecar_file(name) {
            continue;
        }
        let name_lc = name.to_lowercase();
        if !name_lc.starts_with(&src_stem_lc) {
            continue;
        }
        let suffix = &name[src_stem.len()..];
        if !suffix.starts_with('.') {
            continue;
        }
        let dst_sidecar = dst_dir.join(format!("{dst_stem}{suffix}"));
        if transfer_local_file(&path, &dst_sidecar, mode, cross_device).is_ok() {
            followed += 1;
        }
    }
    followed
}

/// Recursively remove empty subdirectories underneath `root` (never removes `root` itself).
pub fn cleanup_empty_subdirs(root: &Path) -> usize {
    cleanup_empty_subdirs_inner(root, true)
}

fn cleanup_empty_subdirs_inner(dir: &Path, is_root: bool) -> usize {
    let Ok(rd) = std::fs::read_dir(dir) else {
        return 0;
    };
    let mut removed = 0usize;
    let mut has_remaining = false;
    for entry in rd.flatten() {
        let path = entry.path();
        if path.is_dir() {
            removed += cleanup_empty_subdirs_inner(&path, false);
            if path.exists() {
                has_remaining = true;
            }
        } else {
            let name = entry.file_name();
            if !should_ignore_local_entry_name(&name.to_string_lossy()) {
                has_remaining = true;
            }
        }
    }
    if !is_root && !has_remaining && std::fs::remove_dir(dir).is_ok() {
        removed += 1;
    }
    removed
}

fn collect_local_videos(
    dir: &Path,
    min_video_size_mb: u64,
    out: &mut Vec<(PathBuf, i64)>,
) -> Result<()> {
    let min_bytes = (min_video_size_mb * 1024 * 1024) as i64;
    let mut entries: Vec<_> = std::fs::read_dir(dir)
        .map_err(HexError::Io)?
        .flatten()
        .collect();
    entries.sort_by_key(|e| e.file_name());

    for entry in entries {
        let name = entry.file_name().to_string_lossy().into_owned();
        if should_ignore_local_entry_name(&name) {
            continue;
        }
        let path = entry.path();
        if path.is_dir() {
            let _ = is_generic_container_dir(&name); // descend into all dirs recursively
            collect_local_videos(&path, min_video_size_mb, out)?;
        } else if is_video_file(&name) {
            let size = entry.metadata().map(|m| m.len() as i64).unwrap_or(0);
            if min_bytes > 0 && size > 0 && size < min_bytes {
                continue;
            }
            out.push((path, size));
        }
    }
    Ok(())
}

fn is_cross_device_err(err: &std::io::Error) -> bool {
    if err.kind() == std::io::ErrorKind::CrossesDevices {
        return true;
    }
    matches!(err.raw_os_error(), Some(18)) // EXDEV on Unix/macOS
}

#[cfg(unix)]
fn is_same_inode(a: &Path, b: &Path) -> bool {
    use std::os::unix::fs::MetadataExt;
    match (std::fs::metadata(a), std::fs::metadata(b)) {
        (Ok(ma), Ok(mb)) => ma.dev() == mb.dev() && ma.ino() == mb.ino(),
        _ => false,
    }
}

#[cfg(not(unix))]
fn is_same_inode(_a: &Path, _b: &Path) -> bool {
    false
}

fn clean_local_path(raw: &str) -> String {
    raw.trim().replace('\\', "/")
}

#[cfg(test)]
mod tests {
    use super::*;
    use hexgate_core::CategoryPolicyConfig;
    use hexgate_db::Database;

    #[tokio::test]
    async fn organizes_local_hardlink_move_with_sidecars_skip_index_and_empty_dir_cleanup() {
        let tmp_root = std::env::var_os("TMPDIR")
            .map(PathBuf::from)
            .unwrap_or_else(|| PathBuf::from("."))
            .join(format!("hexgate-localorg-test-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&tmp_root);
        let src_dir = tmp_root.join("inbox");
        let movie_src = src_dir.join("Inception.2010.2160p");
        let tv_src = src_dir.join("Severance (2022)").join("Season 1");
        let movie_dst = tmp_root.join("movies");
        let tv_dst = tmp_root.join("tv");
        std::fs::create_dir_all(&movie_src).unwrap();
        std::fs::create_dir_all(&tv_src).unwrap();

        std::fs::write(movie_src.join("Inception.2010.2160p.HEVC.mkv"), b"movie-data").unwrap();
        std::fs::write(movie_src.join("Inception.2010.2160p.HEVC.zh.srt"), b"sub-data").unwrap();
        std::fs::write(tv_src.join("01.1080p.mkv"), b"ep1-data").unwrap();
        std::fs::write(tv_src.join("01.1080p.chs.ass"), b"ass-data").unwrap();

        let db = Database::open_in_memory().await.unwrap();
        let org = LocalOrganizer::new(
            db.store().clone(),
            EventBus::new(16),
            Arc::new(TmdbClient::new("", "zh-CN")),
            Arc::new(DoubanClient::new()),
        );

        let task = OrganizerTaskConfig {
            name: "local-hardlink".into(),
            task_type: "local".into(),
            local_mode: "hardlink".into(),
            source_path: src_dir.to_string_lossy().into_owned(),
            movie_dest_path: movie_dst.to_string_lossy().into_owned(),
            tv_dest_path: tv_dst.to_string_lossy().into_owned(),
            min_video_size_mb: 0,
            ..Default::default()
        };

        let rep = org
            .run_task(
                0,
                &task,
                &CategoryPolicyConfig::default(),
                &CategoryPolicyConfig::default(),
                None,
                &LocalOrganizerOptions::default(),
            )
            .await
            .unwrap();
        assert_eq!(rep.succeeded, 2);
        assert_eq!(rep.sidecars_followed, 2);
        assert!(movie_dst.join("Inception (2010)/Inception (2010).mkv").exists());
        assert!(movie_dst.join("Inception (2010)/Inception (2010).zh.srt").exists());
        assert!(tv_dst.join("Severance (2022)/Season 1/Severance - S01E01.mkv").exists());
        assert!(tv_dst.join("Severance (2022)/Season 1/Severance - S01E01.chs.ass").exists());

        // Second run must skip already-organized files via LocalSkipIndex!
        let rep2 = org
            .run_task(
                0,
                &task,
                &CategoryPolicyConfig::default(),
                &CategoryPolicyConfig::default(),
                None,
                &LocalOrganizerOptions::default(),
            )
            .await
            .unwrap();
        assert_eq!(rep2.succeeded, 0);
        assert_eq!(rep2.skipped, 2);

        // Move mode with empty dir cleanup removes emptied source subdirs while keeping src_dir
        let move_task = OrganizerTaskConfig {
            local_mode: "move".into(),
            ..task
        };
        let move_opts = LocalOrganizerOptions {
            clean_empty_source_dirs: true,
            overwrite_existing: true,
            ..Default::default()
        };
        let rep3 = org
            .run_task(
                1,
                &move_task,
                &CategoryPolicyConfig::default(),
                &CategoryPolicyConfig::default(),
                None,
                &move_opts,
            )
            .await
            .unwrap();
        assert_eq!(rep3.succeeded, 2);
        assert!(rep3.empty_dirs_removed >= 2);
        assert!(src_dir.exists());

        let _ = std::fs::remove_dir_all(&tmp_root);
    }
}
