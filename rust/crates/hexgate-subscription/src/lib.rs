//! Subscription scheduler, episode gap tracker, quality scorer, upgrade evaluator, link inspector, and multi-source dispatch engine.

pub mod engine;
pub mod scorer;
pub mod upgrade;

pub use engine::{EpisodeGap, SubscriptionDispatchReport, SubscriptionEngine};
pub use scorer::{score_candidate, CandidateInput, QualityPreference, ScoredCandidate};
pub use upgrade::{evaluate_upgrade, inspect_resource_links, InspectedLink, UpgradeDecision};
