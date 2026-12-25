//! Upload engine: rapid-upload-first queue, ignore filters, retry, remote dedup, local cleanup, and directory watcher.

pub mod queue;
pub mod watcher;

pub use queue::{UploadFilterRules, UploadJobResult, UploadQueue, UploadTaskSummary};
pub use watcher::DirectoryWatcher;
