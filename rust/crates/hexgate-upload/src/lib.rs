//! Upload engine: rapid-upload-first queue, remote dedup, local cleanup, and directory watcher.

pub mod queue;
pub mod watcher;

pub use queue::{UploadJobResult, UploadQueue, UploadTaskSummary};
pub use watcher::DirectoryWatcher;
