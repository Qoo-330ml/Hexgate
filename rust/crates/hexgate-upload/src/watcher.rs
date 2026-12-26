use std::collections::HashSet;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use hexgate_core::{HexError, Result};
use notify::{Event, EventKind, RecommendedWatcher, RecursiveMode, Watcher};
use tokio::sync::mpsc;
use tracing::{debug, warn};

/// Filesystem watcher with non-blocking, per-path deduplicated file-size stability check
/// so actively downloading files are only emitted once writes settle, without blocking other files.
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
            if let Ok(event) = res
                && matches!(event.kind, EventKind::Create(_) | EventKind::Modify(_))
            {
                for p in event.paths {
                    let _ = raw_tx.try_send(p);
                }
            }
        })
        .map_err(|e| HexError::Other(format!("create fs watcher failed: {e}")))?;

        watcher
            .watch(dir.as_ref(), RecursiveMode::Recursive)
            .map_err(|e| HexError::Other(format!("watch dir failed: {e}")))?;

        let in_flight: Arc<Mutex<HashSet<PathBuf>>> = Arc::new(Mutex::new(HashSet::new()));

        tokio::spawn(async move {
            while let Some(path) = raw_rx.recv().await {
                {
                    let mut guard = in_flight.lock().unwrap_or_else(|e| e.into_inner());
                    if !guard.insert(path.clone()) {
                        continue;
                    }
                }
                let ready_tx = ready_tx.clone();
                let in_flight = in_flight.clone();
                tokio::spawn(async move {
                    let stabilized = check_file_stability(&path, stability_delay).await;
                    {
                        let mut guard = in_flight.lock().unwrap_or_else(|e| e.into_inner());
                        guard.remove(&path);
                    }
                    if stabilized {
                        let _ = ready_tx.send(path).await;
                    }
                });
            }
        });

        Ok((Self { _watcher: watcher }, ready_rx))
    }
}

async fn check_file_stability(path: &Path, stability_delay: Duration) -> bool {
    let meta1 = match tokio::fs::metadata(path).await {
        Ok(m) if m.is_file() => m,
        _ => return false,
    };
    let size1 = meta1.len();
    tokio::time::sleep(stability_delay).await;
    let meta2 = match tokio::fs::metadata(path).await {
        Ok(m) if m.is_file() => m,
        _ => return false,
    };
    let size2 = meta2.len();
    if size1 == size2 && size2 > 0 {
        debug!(path = %path.display(), size = size2, "watched file stabilized");
        true
    } else {
        warn!(path = %path.display(), "watched file still changing, deferring");
        false
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Instant;

    #[tokio::test]
    async fn watcher_stabilizes_multiple_files_concurrently_without_serial_blocking() {
        let dir = tempfile::tempdir().unwrap();
        let (_watcher, mut rx) =
            DirectoryWatcher::watch(dir.path(), Duration::from_millis(250)).unwrap();

        let start = Instant::now();
        tokio::fs::write(dir.path().join("a.mkv"), b"video-a")
            .await
            .unwrap();
        tokio::fs::write(dir.path().join("b.mkv"), b"video-b")
            .await
            .unwrap();

        let mut seen = HashSet::new();
        let deadline = tokio::time::sleep(Duration::from_secs(3));
        tokio::pin!(deadline);
        while seen.len() < 2 {
            tokio::select! {
                Some(p) = rx.recv() => {
                    if let Some(name) = p.file_name().and_then(|n| n.to_str()) {
                        seen.insert(name.to_owned());
                    }
                }
                _ = &mut deadline => break,
            }
        }
        assert!(seen.contains("a.mkv"));
        assert!(seen.contains("b.mkv"));
        // Concurrent stability tasks should finish well before 2x serial blocking overhead plus slack.
        assert!(start.elapsed() < Duration::from_secs(2));
    }
}
