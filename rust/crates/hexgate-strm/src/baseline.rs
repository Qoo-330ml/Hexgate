use std::collections::HashMap;

use hexgate_core::{HexError, Result};
use hexgate_db::{Store, StrmIncrementalBaselineRow};
use serde::{Deserialize, Serialize};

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

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct BaselineSnapshot {
    pub task_key: String,
    pub root_path: String,
    pub cursor: String,
    pub files: Vec<ObservedFile>,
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

/// Persist a baseline snapshot into SQLite `strm_incremental_baselines`.
pub async fn save_baseline_snapshot(
    store: &Store,
    account_key: &str,
    output_dir: &str,
    binding_generation: i64,
    root_cid: &str,
    snapshot: &BaselineSnapshot,
) -> Result<()> {
    let payload = serde_json::to_vec(snapshot)
        .map_err(|e| HexError::Serialization(format!("encode baseline snapshot: {e}")))?;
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
    let snap = serde_json::from_slice::<BaselineSnapshot>(&blob)
        .map_err(|e| HexError::Serialization(format!("decode baseline snapshot: {e}")))?;
    Ok(Some(snap))
}

#[cfg(test)]
mod tests {
    use super::*;
    use hexgate_db::Database;

    #[tokio::test]
    async fn saves_loads_and_diffs_baseline_snapshots() {
        let db = Database::open_in_memory().await.unwrap();
        let store = db.store();

        let prev = BaselineSnapshot {
            task_key: "task-movies".into(),
            root_path: "/Movies".into(),
            cursor: "1700000100".into(),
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
        };
        save_baseline_snapshot(&store, "acc1", "/strm", 1, "cid0", &prev)
            .await
            .unwrap();

        let loaded = load_baseline_snapshot(&store, "task-movies")
            .await
            .unwrap()
            .unwrap();
        assert_eq!(loaded.files, prev.files);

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
    }
}
