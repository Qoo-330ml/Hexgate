use std::collections::HashMap;
use std::io::{Read, Write};

use flate2::read::GzDecoder;
use flate2::write::GzEncoder;
use flate2::Compression;
use hexgate_core::{HexError, Result};
use hexgate_db::{Store, StrmIncrementalBaselineRow};
use serde::{Deserialize, Serialize};
use tracing::warn;

/// Maximum age (7 days) for a persisted STRM baseline snapshot before incremental mode
/// falls back to a full flat-tree rebuild.
pub const BASELINE_MAX_AGE_SECS: i64 = 7 * 24 * 3600;

/// Lightweight observed remote file entry emitted during STRM scans.
/// Feeds both incremental baseline diffs AND HexPool publish allowlist without re-scanning 115!
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ObservedFile {
    pub file_id: String,
    pub path: String,
    pub name: String,
    pub size: i64,
    pub sha1: String,
    pub pick_code: String,
}

/// Compact file metadata indexed by `file_id` inside `BaselineSnapshot` so `/behavior/detail`
/// events can be applied in-memory with zero extra 115 API calls.
#[derive(Debug, Clone, PartialEq, Eq, Default, Serialize, Deserialize)]
pub struct BaselineFileEntry {
    pub path: String,
    pub pick_code: String,
    pub name: String,
    pub size: i64,
    pub sha1: String,
    pub is_media: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BaselineSnapshot {
    pub task_key: String,
    pub root_path: String,
    #[serde(default)]
    pub root_dir_id: String,
    pub cursor: String,
    #[serde(default)]
    pub captured_at: i64,
    pub files: Vec<ObservedFile>,
    /// `dir_id -> normalized cloud path` for every directory under `root_path` (including root).
    #[serde(default)]
    pub dir_map: HashMap<String, String>,
    /// `file_id -> BaselineFileEntry` for zero-API-call move/rename/delete resolution.
    #[serde(default)]
    pub file_map: HashMap<String, BaselineFileEntry>,
}

impl BaselineSnapshot {
    /// Returns `true` when this snapshot carries a populated directory map and is within the
    /// 7-day incremental freshness window.
    pub fn is_valid_for_incremental(&self, now_unix: i64) -> bool {
        if self.dir_map.is_empty() || self.root_dir_id.trim().is_empty() {
            return false;
        }
        if self.captured_at <= 0 {
            return false;
        }
        now_unix.saturating_sub(self.captured_at) <= BASELINE_MAX_AGE_SECS
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BaselineDiff {
    pub added: Vec<ObservedFile>,
    pub removed: Vec<ObservedFile>,
    pub modified: Vec<ObservedFile>,
}

impl BaselineDiff {
    pub fn is_empty(&self) -> bool {
        self.added.is_empty() && self.removed.is_empty() && self.modified.is_empty()
    }
}

/// Compute exact set diff between a previous STRM baseline snapshot and the current scan.
pub fn diff_baselines(prev: &[ObservedFile], curr: &[ObservedFile]) -> BaselineDiff {
    let prev_map: HashMap<&str, &ObservedFile> = prev.iter().map(|f| (f.path.as_str(), f)).collect();
    let curr_map: HashMap<&str, &ObservedFile> = curr.iter().map(|f| (f.path.as_str(), f)).collect();

    let mut diff = BaselineDiff::default();
    for f in curr {
        match prev_map.get(f.path.as_str()) {
            None => diff.added.push(f.clone()),
            Some(old) => {
                if old.size != f.size || old.pick_code != f.pick_code || old.sha1 != f.sha1 {
                    diff.modified.push(f.clone());
                }
            }
        }
    }
    for old in prev {
        if !curr_map.contains_key(old.path.as_str()) {
            diff.removed.push(old.clone());
        }
    }
    diff
}

/// Persist a baseline snapshot as gzip-compressed JSON into SQLite `strm_incremental_baselines`.
pub async fn save_baseline_snapshot(
    store: &Store,
    account_key: &str,
    output_dir: &str,
    binding_generation: i64,
    root_cid: &str,
    snapshot: &BaselineSnapshot,
) -> Result<()> {
    let raw_json = serde_json::to_vec(snapshot)
        .map_err(|e| HexError::Serialization(format!("encode baseline snapshot: {e}")))?;
    let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
    encoder
        .write_all(&raw_json)
        .map_err(|e| HexError::Serialization(format!("gzip baseline snapshot: {e}")))?;
    let payload = encoder
        .finish()
        .map_err(|e| HexError::Serialization(format!("finish gzip baseline snapshot: {e}")))?;
    let now = chrono::Utc::now().to_rfc3339();
    store
        .save_strm_baseline(&StrmIncrementalBaselineRow {
            task_key: snapshot.task_key.clone(),
            account_key: account_key.to_owned(),
            root_path: snapshot.root_path.clone(),
            output_dir: output_dir.to_owned(),
            binding_generation,
            cursor: snapshot.cursor.clone(),
            root_cid: root_cid.to_owned(),
            last_full_sync_at: now.clone(),
            snapshot_gzip: Some(payload),
            updated_at: now,
        })
        .await
}

/// Load a previously saved baseline snapshot from SQLite.
/// Supports both gzip-compressed blobs (`0x1f 0x8b`) and legacy raw JSON blobs, and degrades
/// gracefully to `Ok(None)` if an incompatible legacy Go baseline format is encountered.
pub async fn load_baseline_snapshot(
    store: &Store,
    task_key: &str,
) -> Result<Option<BaselineSnapshot>> {
    let Some(row) = store.get_strm_baseline(task_key).await? else {
        return Ok(None);
    };
    let Some(blob) = row.snapshot_gzip else {
        return Ok(None);
    };
    if blob.is_empty() {
        return Ok(None);
    }
    let raw_json = if blob.len() >= 2 && blob[0] == 0x1f && blob[1] == 0x8b {
        let mut decoder = GzDecoder::new(&blob[..]);
        let mut out = Vec::new();
        if let Err(err) = decoder.read_to_end(&mut out) {
            warn!(task_key, error = %err, "failed to gunzip baseline snapshot; rebuilding baseline");
            return Ok(None);
        }
        out
    } else {
        blob
    };
    match serde_json::from_slice::<BaselineSnapshot>(&raw_json) {
        Ok(snap) => Ok(Some(snap)),
        Err(err) => {
            warn!(
                task_key,
                error = %err,
                "legacy or incompatible baseline snapshot schema; falling back to full rebuild"
            );
            Ok(None)
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use hexgate_db::Database;

    #[tokio::test]
    async fn saves_loads_and_diffs_baseline_snapshots() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();

        let mut dir_map = HashMap::new();
        dir_map.insert("cid0".into(), "/Movies".into());
        let mut file_map = HashMap::new();
        file_map.insert(
            "1".into(),
            BaselineFileEntry {
                path: "/Movies/A.mkv".into(),
                pick_code: "pc1".into(),
                name: "A.mkv".into(),
                size: 1000,
                sha1: "AAA".into(),
                is_media: true,
            },
        );
        let prev = BaselineSnapshot {
            task_key: "task-movies".into(),
            root_path: "/Movies".into(),
            root_dir_id: "cid0".into(),
            cursor: "1700000100".into(),
            captured_at: 1_700_000_100,
            files: vec![
                ObservedFile {
                    file_id: "1".into(),
                    path: "/Movies/A.mkv".into(),
                    name: "A.mkv".into(),
                    size: 1000,
                    sha1: "AAA".into(),
                    pick_code: "pc1".into(),
                },
                ObservedFile {
                    file_id: "2".into(),
                    path: "/Movies/Old.mkv".into(),
                    name: "Old.mkv".into(),
                    size: 2000,
                    sha1: "BBB".into(),
                    pick_code: "pc2".into(),
                },
            ],
            dir_map,
            file_map,
        };
        save_baseline_snapshot(&store, "acc1", "/strm", 1, "cid0", &prev)
            .await
            .unwrap();

        let loaded = load_baseline_snapshot(&store, "task-movies")
            .await
            .unwrap()
            .unwrap();
        assert_eq!(loaded.files, prev.files);
        assert_eq!(loaded.root_dir_id, "cid0");
        assert_eq!(loaded.dir_map.get("cid0").map(String::as_str), Some("/Movies"));
        assert!(loaded.is_valid_for_incremental(1_700_000_200));
        assert!(!loaded.is_valid_for_incremental(1_700_000_100 + BASELINE_MAX_AGE_SECS + 1));

        let curr = vec![
            ObservedFile {
                file_id: "1".into(),
                path: "/Movies/A.mkv".into(),
                name: "A.mkv".into(),
                size: 1500, // modified
                sha1: "AAA2".into(),
                pick_code: "pc1b".into(),
            },
            ObservedFile {
                file_id: "3".into(),
                path: "/Movies/New.mkv".into(),
                name: "New.mkv".into(),
                size: 3000,
                sha1: "CCC".into(),
                pick_code: "pc3".into(),
            },
        ];

        let diff = diff_baselines(&loaded.files, &curr);
        assert_eq!(diff.added.len(), 1);
        assert_eq!(diff.added[0].name, "New.mkv");
        assert_eq!(diff.modified.len(), 1);
        assert_eq!(diff.modified[0].name, "A.mkv");
        assert_eq!(diff.removed.len(), 1);
        assert_eq!(diff.removed[0].name, "Old.mkv");

        // Verify stored blob has gzip magic header
        let raw_row = store.get_strm_baseline("task-movies").await.unwrap().unwrap();
        let bytes = raw_row.snapshot_gzip.unwrap();
        assert_eq!(&bytes[..2], &[0x1f, 0x8b]);

        // Verify incompatible legacy Go gzip payload degrades gracefully to Ok(None)
        let mut enc = GzEncoder::new(Vec::new(), Compression::default());
        enc.write_all(br#"{"legacy_go_map":{"id1":{"path":"/a.mkv"}}}"#).unwrap();
        let legacy_gz = enc.finish().unwrap();
        store
            .save_strm_baseline(&StrmIncrementalBaselineRow {
                task_key: "legacy-go".into(),
                account_key: "acc1".into(),
                root_path: "/Movies".into(),
                output_dir: "/strm".into(),
                binding_generation: 1,
                cursor: "1".into(),
                root_cid: "0".into(),
                last_full_sync_at: "2026-01-01T00:00:00Z".into(),
                snapshot_gzip: Some(legacy_gz),
                updated_at: "2026-01-01T00:00:00Z".into(),
            })
            .await
            .unwrap();
        assert!(load_baseline_snapshot(&store, "legacy-go").await.unwrap().is_none());
    }
}
