use std::collections::{HashMap, VecDeque};
use std::path::{Path, PathBuf};

use async_trait::async_trait;
use hexgate_core::{
    normalize_cloud_path, BehaviorEvent, DownloadInfo, HexError, Result, SpaceInfo, StorageDriver,
    UploadOutcome, VfsFile, VfsKind,
};
use tokio::fs;

/// Local filesystem driver implementing `StorageDriver` for hybrid local/cloud workflows & testing.
pub struct LocalFsDriver {
    name: String,
    root: PathBuf,
}

fn validate_single_name(name: &str) -> Result<()> {
    let trimmed = name.trim();
    if trimmed.is_empty()
        || trimmed == "."
        || trimmed == ".."
        || name.contains('/')
        || name.contains('\\')
        || name.contains('\0')
    {
        return Err(HexError::InvalidInput(format!(
            "invalid file or directory name: {name}"
        )));
    }
    Ok(())
}

impl LocalFsDriver {
    pub fn new(name: impl Into<String>, root: impl Into<PathBuf>) -> Self {
        Self {
            name: name.into(),
            root: root.into(),
        }
    }

    fn canonical_root(&self) -> PathBuf {
        std::fs::canonicalize(&self.root).unwrap_or_else(|_| self.root.clone())
    }

    fn verify_within_root(&self, candidate: &Path) -> Result<()> {
        let canon_root = self.canonical_root();
        // Walk up until we find an existing ancestor to resolve symlinks safely.
        let mut probe = candidate.to_path_buf();
        while !probe.exists() {
            match probe.parent() {
                Some(p) if p != probe => probe = p.to_path_buf(),
                _ => break,
            }
        }
        if probe.exists() {
            let canon_probe = std::fs::canonicalize(&probe)
                .map_err(|e| HexError::InvalidInput(format!("cannot resolve local path: {e}")))?;
            if !canon_probe.starts_with(&canon_root) {
                return Err(HexError::InvalidInput(
                    "path escapes configured root directory".into(),
                ));
            }
        }
        Ok(())
    }

    fn resolve_local(&self, cloud_path: &str) -> Result<PathBuf> {
        if cloud_path.contains('\0')
            || cloud_path
                .replace('\\', "/")
                .split('/')
                .any(|seg| seg == "..")
        {
            return Err(HexError::InvalidInput("path traversal rejected".into()));
        }
        let norm = normalize_cloud_path(cloud_path);
        let rel = norm.trim_start_matches('/');
        if rel.split('/').any(|s| s == "..") {
            return Err(HexError::InvalidInput("path traversal rejected".into()));
        }
        let resolved = if rel.is_empty() {
            self.root.clone()
        } else {
            self.root.join(rel)
        };
        self.verify_within_root(&resolved)?;
        Ok(resolved)
    }

    fn resolve_non_root(&self, cloud_path: &str) -> Result<PathBuf> {
        let lp = self.resolve_local(cloud_path)?;
        if lp == self.root {
            return Err(HexError::InvalidInput(
                "operation on root directory is forbidden".into(),
            ));
        }
        let canon_root = self.canonical_root();
        if let Ok(canon_lp) = std::fs::canonicalize(&lp)
            && canon_lp == canon_root
        {
            return Err(HexError::InvalidInput(
                "operation on root directory is forbidden".into(),
            ));
        }
        Ok(lp)
    }
}

#[async_trait]
impl StorageDriver for LocalFsDriver {
    fn kind(&self) -> VfsKind {
        VfsKind::Local
    }

    fn account_name(&self) -> &str {
        &self.name
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        let norm = normalize_cloud_path(path);
        let lp = self.resolve_local(&norm)?;
        let meta = fs::metadata(&lp)
            .await
            .map_err(|_| HexError::NotFound(format!("local dir not found: {norm}")))?;
        Ok(VfsFile {
            id: norm.clone(),
            parent_id: Path::new(&norm)
                .parent()
                .map(|p| p.to_string_lossy().into_owned())
                .unwrap_or_else(|| "/".into()),
            name: Path::new(&norm)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_else(|| "/".into()),
            path: norm,
            size: meta.len() as i64,
            is_dir: meta.is_dir(),
            ..Default::default()
        })
    }

    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        let norm = normalize_cloud_path(dir_id);
        let lp = self.resolve_local(&norm)?;
        let mut rd = fs::read_dir(&lp).await?;
        let mut out = Vec::new();
        while let Some(entry) = rd.next_entry().await? {
            let meta = entry.metadata().await?;
            let name = entry.file_name().to_string_lossy().into_owned();
            let path = normalize_cloud_path(&format!("{norm}/{name}"));
            out.push(VfsFile {
                id: path.clone(),
                parent_id: norm.clone(),
                name,
                path: path.clone(),
                size: if meta.is_dir() { 0 } else { meta.len() as i64 },
                is_dir: meta.is_dir(),
                pick_code: path,
                ..Default::default()
            });
        }
        Ok(out)
    }

    async fn list_flat_tree(
        &self,
        dir_id: &str,
        root_path: &str,
        _file_type: Option<u8>,
    ) -> Result<Vec<VfsFile>> {
        let start = if dir_id.is_empty() || dir_id == "0" {
            normalize_cloud_path(root_path)
        } else {
            normalize_cloud_path(dir_id)
        };
        let mut queue = VecDeque::from([start]);
        let mut out = Vec::new();
        while let Some(dir) = queue.pop_front() {
            for entry in self.list_dir(&dir).await? {
                if entry.is_dir {
                    queue.push_back(entry.path);
                } else {
                    out.push(entry);
                }
            }
        }
        Ok(out)
    }

    async fn resolve_download(&self, pick_code: &str, _user_agent: &str) -> Result<DownloadInfo> {
        let lp = self.resolve_local(pick_code)?;
        let meta = fs::metadata(&lp)
            .await
            .map_err(|_| HexError::NotFound(format!("local file not found: {pick_code}")))?;
        Ok(DownloadInfo {
            url: format!("file://{}", lp.display()),
            file_name: lp
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_default(),
            file_size: meta.len() as i64,
            pick_code: pick_code.to_owned(),
            headers: HashMap::new(),
        })
    }

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        validate_single_name(name)?;
        let parent = self.resolve_local(parent_id)?;
        let lp = parent.join(name);
        self.verify_within_root(&lp)?;
        let child = normalize_cloud_path(&format!("{parent_id}/{name}"));
        fs::create_dir_all(&lp).await?;
        Ok(child)
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let dst_dir = self.resolve_local(dst_dir_id)?;
        fs::create_dir_all(&dst_dir).await?;
        for id in file_ids {
            let src = self.resolve_non_root(id)?;
            if let Some(name) = src.file_name() {
                let dst = dst_dir.join(name);
                self.verify_within_root(&dst)?;
                fs::rename(&src, dst).await?;
            }
        }
        Ok(())
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        for (old_id, new_name) in renames {
            validate_single_name(new_name)?;
            let src = self.resolve_non_root(old_id)?;
            if let Some(parent) = src.parent() {
                let dst = parent.join(new_name);
                self.verify_within_root(&dst)?;
                fs::rename(&src, dst).await?;
            }
        }
        Ok(())
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        for id in file_ids {
            let lp = self.resolve_non_root(id)?;
            if lp.is_dir() {
                fs::remove_dir_all(&lp).await?;
            } else if lp.exists() {
                fs::remove_file(&lp).await?;
            }
        }
        Ok(())
    }

    async fn upload_file(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        validate_single_name(remote_name)?;
        let dst_dir = self.resolve_local(remote_dir_id)?;
        fs::create_dir_all(&dst_dir).await?;
        let dst = dst_dir.join(remote_name);
        self.verify_within_root(&dst)?;
        let bytes = fs::copy(local_path, &dst).await? as i64;
        let pick = normalize_cloud_path(&format!("{remote_dir_id}/{remote_name}"));
        Ok(UploadOutcome {
            rapid: true,
            file_name: remote_name.to_owned(),
            file_size: bytes,
            sha1: String::new(),
            remote_dir_id: remote_dir_id.to_owned(),
            pick_code: Some(pick),
        })
    }

    async fn list_changes(&self, _offset: usize, _limit: usize) -> Result<Vec<BehaviorEvent>> {
        Ok(vec![])
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        Ok(SpaceInfo::default())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn rejects_traversal_absolute_rename_and_root_delete() {
        let root = std::env::temp_dir().join(format!(
            "hexgate_local_sec_{}",
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        fs::create_dir_all(&root).await.unwrap();
        let sample = root.join("movie.mkv");
        fs::write(&sample, b"video").await.unwrap();
        let drv = LocalFsDriver::new("local", &root);

        // Traversal in raw path rejected before normalization
        assert!(drv.resolve_local("/../etc/passwd").is_err());
        assert!(drv.mkdir("/", "..").await.is_err());
        assert!(drv.mkdir("/", "a/b").await.is_err());

        // Absolute or traversal target in batch_rename rejected
        let mut bad_rename = HashMap::new();
        bad_rename.insert("/movie.mkv".into(), "/tmp/pwned.mkv".into());
        assert!(drv.batch_rename(&bad_rename).await.is_err());
        bad_rename.insert("/movie.mkv".into(), "../escape.mkv".into());
        assert!(drv.batch_rename(&bad_rename).await.is_err());

        // Root directory deletion forbidden
        assert!(drv.delete_files(&["/".into()]).await.is_err());
        assert!(sample.exists());

        let _ = fs::remove_dir_all(&root).await;
    }
}
