//! Subscription scheduler, episode gap tracker, quality scorer, and multi-source dispatch engine.

pub mod engine;
pub mod scorer;

pub use engine::{EpisodeGap, SubscriptionDispatchReport, SubscriptionEngine};
pub use scorer::{score_candidate, CandidateInput, QualityPreference, ScoredCandidate};
