use std::path::{Path, PathBuf};
use std::time::Duration;

use hexgate_core::{HexError, Result};
use notify::{Event, EventKind, RecommendedWatcher, RecursiveMode, Watcher};
use tokio::sync::mpsc;
use tracing::{debug, warn};

/// Filesystem watcher with file-size stability check so actively downloading files
/// are only emitted once writes settle.
pub struct DirectoryWatcher {
    _watcher: RecommendedWatcher,
}

impl DirectoryWatcher {
    pub fn watch(
        dir: impl AsRef<Path>,
        stability_delay: Duration,
    ) -> Result<(Self, mpsc::Receiver<PathBuf>)> {
        let (raw_tx, mut raw_rx) = mpsc::channel::<PathBuf>(512);
        let (ready_tx, ready_rx) = mpsc::channel::<PathBuf>(512);

        let mut watcher = notify::recommended_watcher(move |res: notify::Result<Event>| {
            if let Ok(event) = res {
                if matches!(event.kind, EventKind::Create(_) | EventKind::Modify(_)) {
                    for p in event.paths {
                        let _ = raw_tx.try_send(p);
                    }
                }
            }
        })
        .map_err(|e| HexError::Other(format!("create fs watcher failed: {e}")))?;

        watcher
            .watch(dir.as_ref(), RecursiveMode::Recursive)
            .map_err(|e| HexError::Other(format!("watch dir failed: {e}")))?;

        tokio::spawn(async move {
            while let Some(path) = raw_rx.recv().await {
                if !path.is_file() {
                    continue;
                }
                let size1 = match tokio::fs::metadata(&path).await {
                    Ok(m) => m.len(),
                    Err(_) => continue,
                };
                tokio::time::sleep(stability_delay).await;
                let size2 = match tokio::fs::metadata(&path).await {
                    Ok(m) => m.len(),
                    Err(_) => continue,
                };
                if size1 == size2 && size2 > 0 {
                    debug!(path = %path.display(), size = size2, "watched file stabilized");
                    if ready_tx.send(path).await.is_err() {
                        break;
                    }
                } else {
                    warn!(path = %path.display(), "watched file still changing, deferring");
                }
            }
        });

        Ok((Self { _watcher: watcher }, ready_rx))
    }
}
