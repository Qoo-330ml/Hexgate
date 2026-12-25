//! High-throughput STRM generator, incremental 115 life-event sync, baseline snapshots, and Lux/Emby scan notifier.

pub mod baseline;
pub mod generator;
pub mod incremental;
pub mod notifier;

pub use baseline::{
    diff_baselines, load_baseline_snapshot, save_baseline_snapshot, BaselineDiff, BaselineSnapshot,
    ObservedFile,
};
pub use generator::{StrmGenerator, StrmRunReport};
pub use incremental::{IncrementalReport, IncrementalSyncer};
pub use notifier::MediaServerNotifier;
