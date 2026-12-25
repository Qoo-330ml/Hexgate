//! Media Segments (Intro / Credits / Recap) resolution service with IntroDB/TODB lookup,
//! per-source circuit breaker, and manual season-level override marks.

use std::time::{Duration, Instant};

use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::{HexError, Result};
use hexgate_db::{MediaSegmentRow, Store};
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SegmentLookupQuery {
    pub item_id: String,
    #[serde(default)]
    pub series_id: String,
    #[serde(default)]
    pub series_name: String,
    #[serde(default)]
    pub episode_name: String,
    #[serde(default)]
    pub imdb_id: String,
    #[serde(default)]
    pub tmdb_id: i64,
    #[serde(default)]
    pub season_number: i64,
    #[serde(default)]
    pub episode_number: i64,
}

#[derive(Debug, Clone)]
struct CircuitState {
    consecutive_failures: u32,
    open_until: Option<Instant>,
}

#[derive(Clone)]
pub struct MediaSegmentsService {
    store: Store,
    http: reqwest::Client,
    circuits: std::sync::Arc<DashMap<String, CircuitState>>,
}

impl MediaSegmentsService {
    pub fn new(store: Store) -> Self {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(10))
            .build()
            .unwrap_or_default();
        Self {
            store,
            http,
            circuits: std::sync::Arc::new(DashMap::new()),
        }
    }

    /// Return cached DB segments or fetch from IntroDB / season manual marks.
    pub async fn get_or_fetch(&self, query: &SegmentLookupQuery) -> Result<Vec<MediaSegmentRow>> {
        let existing = self.store.get_media_segments(&query.item_id).await?;
        if !existing.is_empty() {
            return Ok(existing);
        }

        // Check season-level manual override marks first (zero external requests).
        if !query.series_id.is_empty() && query.season_number > 0 {
            if let Some(mark) = self
                .find_season_intro_mark(&query.series_id, query.season_number)
                .await?
            {
                let row = MediaSegmentRow {
                    id: 0,
                    item_id: query.item_id.clone(),
                    segment_type: "Intro".into(),
                    series_id: query.series_id.clone(),
                    series_key: format!("{}:S{}", query.series_id, query.season_number),
                    series_name: query.series_name.clone(),
                    episode_name: query.episode_name.clone(),
                    imdb_id: query.imdb_id.clone(),
                    tmdb_id: query.tmdb_id,
                    season_number: query.season_number,
                    episode_number: query.episode_number,
                    start_ms: mark.0,
                    end_ms: mark.1,
                    source: "manual_season".into(),
                    confidence: 1.0,
                    status: "verified".into(),
                    anomaly_reason: String::new(),
                    checked_at: Utc::now().to_rfc3339(),
                    created_at: Utc::now().to_rfc3339(),
                    updated_at: Utc::now().to_rfc3339(),
                };
                self.store.upsert_media_segment(&row).await?;
                return Ok(vec![row]);
            }
        }

        // Query IntroDB if imdb_id is available and circuit is closed.
        if !query.imdb_id.is_empty()
            && query.season_number > 0
            && query.episode_number > 0
            && !self.is_circuit_open("introdb")
        {
            match self
                .fetch_introdb(&query.imdb_id, query.season_number, query.episode_number)
                .await
            {
                Ok(Some((start_ms, end_ms))) => {
                    self.record_success("introdb");
                    let row = MediaSegmentRow {
                        id: 0,
                        item_id: query.item_id.clone(),
                        segment_type: "Intro".into(),
                        series_id: query.series_id.clone(),
                        series_key: format!("{}:S{}", query.series_id, query.season_number),
                        series_name: query.series_name.clone(),
                        episode_name: query.episode_name.clone(),
                        imdb_id: query.imdb_id.clone(),
                        tmdb_id: query.tmdb_id,
                        season_number: query.season_number,
                        episode_number: query.episode_number,
                        start_ms,
                        end_ms,
                        source: "introdb".into(),
                        confidence: 0.9,
                        status: "active".into(),
                        anomaly_reason: String::new(),
                        checked_at: Utc::now().to_rfc3339(),
                        created_at: Utc::now().to_rfc3339(),
                        updated_at: Utc::now().to_rfc3339(),
                    };
                    self.store.upsert_media_segment(&row).await?;
                    return Ok(vec![row]);
                }
                Ok(None) => self.record_success("introdb"),
                Err(_) => self.record_failure("introdb"),
            }
        }

        Ok(Vec::new())
    }

    pub async fn save_manual_segment(&self, row: &MediaSegmentRow) -> Result<()> {
        if row.end_ms <= row.start_ms {
            return Err(HexError::InvalidInput("segment end_ms must exceed start_ms".into()));
        }
        self.store.upsert_media_segment(row).await
    }

    async fn find_season_intro_mark(
        &self,
        series_id: &str,
        season_number: i64,
    ) -> Result<Option<(i64, i64)>> {
        sqlx::query_as(
            "SELECT intro_start_ms, intro_end_ms FROM media_season_intro_marks WHERE series_id = ? AND season_number = ? AND intro_end_ms > intro_start_ms LIMIT 1",
        )
        .bind(series_id)
        .bind(season_number)
        .fetch_optional(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    async fn fetch_introdb(
        &self,
        imdb_id: &str,
        season: i64,
        episode: i64,
    ) -> Result<Option<(i64, i64)>> {
        let url = format!(
            "https://api.introdb.app/intro?imdb_id={}&season={}&episode={}",
            urlencoding::encode(imdb_id),
            season,
            episode
        );
        let resp = self
            .http
            .get(&url)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        if resp.status().as_u16() == 404 {
            return Ok(None);
        }
        if !resp.status().is_success() {
            return Err(HexError::Upstream {
                code: resp.status().as_u16() as i64,
                message: "introdb error".into(),
            });
        }
        let body: serde_json::Value = resp
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;
        let start_s = body.get("start_sec").and_then(|v| v.as_f64()).unwrap_or(0.0);
        let end_s = body.get("end_sec").and_then(|v| v.as_f64()).unwrap_or(0.0);
        if end_s > start_s {
            Ok(Some(((start_s * 1000.0) as i64, (end_s * 1000.0) as i64)))
        } else {
            Ok(None)
        }
    }

    fn is_circuit_open(&self, source: &str) -> bool {
        if let Some(state) = self.circuits.get(source) {
            if let Some(until) = state.open_until {
                return Instant::now() < until;
            }
        }
        false
    }

    fn record_success(&self, source: &str) {
        self.circuits.insert(
            source.to_owned(),
            CircuitState {
                consecutive_failures: 0,
                open_until: None,
            },
        );
    }

    fn record_failure(&self, source: &str) {
        let mut entry = self.circuits.entry(source.to_owned()).or_insert(CircuitState {
            consecutive_failures: 0,
            open_until: None,
        });
        entry.consecutive_failures += 1;
        if entry.consecutive_failures >= 3 {
            entry.open_until = Some(Instant::now() + Duration::from_secs(300));
        }
    }
}
