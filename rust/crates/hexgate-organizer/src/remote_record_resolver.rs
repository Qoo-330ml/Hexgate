//! Remote organizer record file resolver & identity verifier
//! (aligned with Go `remote_record_resolver.go`).

use std::collections::HashSet;
use std::path::Path;
use std::sync::Arc;

use hexgate_core::{normalize_cloud_path, HexError, Result, StorageDriver, VfsFile, VfsKind};
use hexgate_db::OrganizerRecordRow;

/// Reports whether a file ID is path-keyed (e.g. Local / WebDAV / OpenList `/Media/...`)
/// rather than an opaque backend ID (e.g. 115 numeric `file_id`).
pub fn is_path_based_file_id(id: &str) -> bool {
    id.trim().starts_with('/')
}

/// Return deduplicated normalized candidate paths from an [`OrganizerRecordRow`]
/// in priority order: `current_path` -> `target_path` -> `original_path`.
pub fn organizer_record_paths(record: &OrganizerRecordRow) -> Vec<String> {
    let candidates = [
        record.current_path.as_str(),
        record.target_path.as_str(),
        record.original_path.as_str(),
    ];
    let mut seen = HashSet::new();
    let mut out = Vec::with_capacity(candidates.len());
    for raw in candidates {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            continue;
        }
        let norm = normalize_cloud_path(trimmed);
        if norm != "/" && seen.insert(norm.clone()) {
            out.push(norm);
        }
    }
    out
}

/// Validate that a remotely located [`VfsFile`] matches the recorded identity
/// (`remote_file_id`, `pick_code`, `sha1`, `file_size`).
pub fn validate_organizer_record_file_identity(
    record: &OrganizerRecordRow,
    file: &VfsFile,
) -> Result<()> {
    if file.id.trim().is_empty() || file.is_dir {
        return Err(HexError::InvalidInput("返回的文件身份无效".into()));
    }

    let expected_id = record.remote_file_id.trim();
    if !expected_id.is_empty()
        && file.id.trim() != expected_id
        && !(is_path_based_file_id(expected_id) && is_path_based_file_id(&file.id))
    {
        return Err(HexError::InvalidInput(format!(
            "file_id 不一致: got {}, want {expected_id}",
            file.id
        )));
    }

    let expected_pc = record.pick_code.trim();
    if !expected_pc.is_empty()
        && !file.pick_code.trim().is_empty()
        && file.pick_code.trim() != expected_pc
        && !(is_path_based_file_id(expected_pc) && is_path_based_file_id(&file.pick_code))
    {
        return Err(HexError::InvalidInput(format!(
            "pickcode 不一致: got {}, want {expected_pc}",
            file.pick_code
        )));
    }

    let expected_sha1 = record.sha1.trim();
    if !expected_sha1.is_empty()
        && !file.sha1.trim().is_empty()
        && !file.sha1.trim().eq_ignore_ascii_case(expected_sha1)
    {
        return Err(HexError::InvalidInput(format!(
            "SHA1 不一致: got {}, want {expected_sha1}",
            file.sha1
        )));
    }

    if record.file_size > 0 && file.size > 0 && file.size != record.file_size {
        return Err(HexError::InvalidInput(format!(
            "文件大小不一致: got {}, want {}",
            file.size, record.file_size
        )));
    }

    Ok(())
}

/// Locate the remote file for an organizer record and verify its identity (`file_id`, `pick_code`, `sha1`, `size`).
///
/// - Probes `current_path`, `target_path`, and `original_path` via parent directory lookup + `search_file_in_dir`.
/// - Immediately fails with `HexError::InvalidInput` if a file exists at the path with a mismatched SHA1,
///   size, pickcode, or opaque file ID (preventing destructive moves of the wrong file).
/// - Returns `HexError::NotFound` if the file cannot be located at any recorded path.
pub async fn resolve_remote_organizer_record_file(
    driver: &Arc<dyn StorageDriver>,
    record: &OrganizerRecordRow,
) -> Result<VfsFile> {
    let paths = organizer_record_paths(record);
    if paths.is_empty() {
        return Err(HexError::NotFound(
            "file not found: empty organizer record path".into(),
        ));
    }

    let mut last_err: Option<HexError> = None;
    for path in &paths {
        let parent = Path::new(path)
            .parent()
            .map(|p| normalize_cloud_path(&p.to_string_lossy()))
            .unwrap_or_else(|| "/".to_owned());
        let file_name = Path::new(path)
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or("");
        if file_name.is_empty() {
            continue;
        }

        let dir = match driver.get_dir_by_path(&parent).await {
            Ok(d) => d,
            Err(e) => {
                last_err = Some(e);
                continue;
            }
        };

        let found = match driver.search_file_in_dir(&dir.id, file_name).await {
            Ok(Some(f)) => f,
            Ok(None) => {
                // Fallback: if opaque remote_file_id is known, scan parent dir entries for matching file ID
                if !record.remote_file_id.trim().is_empty()
                    && !matches!(driver.kind(), VfsKind::Local | VfsKind::WebDav)
                    && let Ok(entries) = driver.list_dir(&dir.id).await
                    && let Some(by_id) = entries
                        .into_iter()
                        .find(|e| !e.is_dir && e.id == record.remote_file_id.trim())
                {
                    by_id
                } else {
                    last_err = Some(HexError::NotFound(format!("file not found: {path}")));
                    continue;
                }
            }
            Err(e) => {
                last_err = Some(e);
                continue;
            }
        };

        // File found at recorded path — identity MUST match!
        validate_organizer_record_file_identity(record, &found)?;
        let mut resolved = found;
        if resolved.path.trim().is_empty() {
            resolved.path = path.clone();
        }
        return Ok(resolved);
    }

    Err(last_err.unwrap_or_else(|| {
        HexError::NotFound(format!(
            "file not found in organizer record paths: {}",
            paths.join(", ")
        ))
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use async_trait::async_trait;
    use hexgate_core::{BehaviorEvent, DownloadInfo, SpaceInfo, UploadOutcome};
    use std::collections::HashMap;

    struct StaticFileDriver {
        file: Option<VfsFile>,
    }

    #[async_trait]
    impl StorageDriver for StaticFileDriver {
        fn kind(&self) -> VfsKind {
            VfsKind::P115
        }
        fn account_name(&self) -> &str {
            "test115"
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
            Ok(self.file.clone().into_iter().collect())
        }
        async fn list_flat_tree(&self, _d: &str, _r: &str, _t: Option<u8>) -> Result<Vec<VfsFile>> {
            Ok(vec![])
        }
        async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
            unreachable!()
        }
        async fn mkdir(&self, _p: &str, _n: &str) -> Result<String> {
            unreachable!()
        }
        async fn move_files(&self, _d: &str, _ids: &[String]) -> Result<()> {
            Ok(())
        }
        async fn batch_rename(&self, _r: &HashMap<String, String>) -> Result<()> {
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

    fn sample_record() -> OrganizerRecordRow {
        OrganizerRecordRow {
            id: 1,
            pipeline_job_id: 0,
            task_index: 0,
            task_name: "t".into(),
            media_type: "movie".into(),
            status: "success".into(),
            original_name: "Demo.mkv".into(),
            original_path: "/Inbox/Demo.mkv".into(),
            current_path: "/Media/Movies/Demo (2020)/Demo (2020).mkv".into(),
            remote_file_id: "fid-100".into(),
            pick_code: "pc100".into(),
            sha1: "AABBCCDD".into(),
            file_size: 2048,
            target_name: "Demo (2020).mkv".into(),
            target_path: "/Media/Movies/Demo (2020)/Demo (2020).mkv".into(),
            tmdb_id: 10,
            tmdb_title: "Demo".into(),
            tmdb_year: 2020,
            season: 0,
            episode: 0,
            quality: String::new(),
            source: String::new(),
            video_codec: String::new(),
            message: String::new(),
            manual_override: false,
            created_at: String::new(),
            updated_at: String::new(),
        }
    }

    #[tokio::test]
    async fn verifies_sha1_and_size_and_rejects_mismatched_remote_file() {
        let rec = sample_record();

        let ok_drv: Arc<dyn StorageDriver> = Arc::new(StaticFileDriver {
            file: Some(VfsFile {
                id: "fid-100".into(),
                name: "Demo (2020).mkv".into(),
                size: 2048,
                pick_code: "pc100".into(),
                sha1: "aabbccdd".into(),
                ..Default::default()
            }),
        });
        let resolved = resolve_remote_organizer_record_file(&ok_drv, &rec)
            .await
            .unwrap();
        assert_eq!(resolved.id, "fid-100");

        let bad_sha_drv: Arc<dyn StorageDriver> = Arc::new(StaticFileDriver {
            file: Some(VfsFile {
                id: "fid-100".into(),
                name: "Demo (2020).mkv".into(),
                size: 2048,
                pick_code: "pc100".into(),
                sha1: "DEADBEEF".into(),
                ..Default::default()
            }),
        });
        let err = resolve_remote_organizer_record_file(&bad_sha_drv, &rec)
            .await
            .unwrap_err();
        assert!(err.to_string().contains("SHA1"));

        let bad_size_drv: Arc<dyn StorageDriver> = Arc::new(StaticFileDriver {
            file: Some(VfsFile {
                id: "fid-100".into(),
                name: "Demo (2020).mkv".into(),
                size: 9999,
                pick_code: "pc100".into(),
                sha1: "aabbccdd".into(),
                ..Default::default()
            }),
        });
        let err2 = resolve_remote_organizer_record_file(&bad_size_drv, &rec)
            .await
            .unwrap_err();
        assert!(err2.to_string().contains("大小"));
    }
}
