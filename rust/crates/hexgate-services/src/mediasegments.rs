//! Media Segments (Intro / Credits / Recap) resolution service with IntroDB/TODB lookup,
//! per-source circuit breaker, and manual season-level override marks.

use std::time::{Duration, Instant};

use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::{HexError, Result};
use hexgate_db::{MediaSegmentRow, Store};
use serde::{Deserialize, Serialize};
use sqlx::FromRow;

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

#[derive(Debug, Clone, Serialize, Deserialize, FromRow)]
pub struct SeasonIntroMarkRow {
    pub id: i64,
    pub series_key: String,
    pub series_name: String,
    pub tmdb_id: i64,
    pub season_number: i64,
    pub from_episode: i64,
    pub intro_start_ms: i64,
    pub intro_end_ms: i64,
    pub note: String,
    pub created_at: String,
    pub updated_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SegmentStatusSummary {
    pub total_segments: i64,
    pub total_season_marks: i64,
    pub open_circuits: Vec<String>,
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
        let series_key = if !query.series_id.is_empty() {
            query.series_id.clone()
        } else if query.tmdb_id > 0 {
            format!("tmdb:{}", query.tmdb_id)
        } else {
            String::new()
        };
        if (!series_key.is_empty() || query.tmdb_id > 0) && query.season_number > 0
            && let Some(mark) = self
                .find_season_intro_mark(
                    &series_key,
                    query.tmdb_id,
                    query.season_number,
                    query.episode_number.max(1),
                )
                .await?
            {
                let row = MediaSegmentRow {
                    id: 0,
                    item_id: query.item_id.clone(),
                    segment_type: "intro".into(),
                    series_id: query.series_id.clone(),
                    series_key: format!("{series_key}:S{}", query.season_number),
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
                    status: "ok".into(),
                    anomaly_reason: String::new(),
                    checked_at: Utc::now().to_rfc3339(),
                    created_at: Utc::now().to_rfc3339(),
                    updated_at: Utc::now().to_rfc3339(),
                };
                self.store.upsert_media_segment(&row).await?;
                return Ok(vec![row]);
            }

        // Query IntroDB (/segments multi-segment API) if imdb_id is available and circuit is closed.
        let mut fetched: Vec<(String, i64, i64, f64, &'static str)> = Vec::new();
        if !query.imdb_id.is_empty()
            && query.season_number > 0
            && query.episode_number > 0
            && !self.is_circuit_open("introdb")
        {
            match self
                .fetch_introdb(&query.imdb_id, query.season_number, query.episode_number)
                .await
            {
                Ok(segs) => {
                    self.record_success("introdb");
                    for (seg_type, start_ms, end_ms, conf) in segs {
                        fetched.push((seg_type, start_ms, end_ms, conf, "introdb"));
                    }
                }
                Err(_) => self.record_failure("introdb"),
            }
        }

        // Fallback to TheIntroDB v4 (/v4/media) when IntroDB returned no segments.
        if fetched.is_empty()
            && (query.tmdb_id > 0 || !query.imdb_id.is_empty())
            && query.season_number > 0
            && query.episode_number > 0
            && !self.is_circuit_open("theintrodb")
        {
            match self
                .fetch_theintrodb(
                    query.tmdb_id,
                    &query.imdb_id,
                    query.season_number,
                    query.episode_number,
                )
                .await
            {
                Ok(segs) => {
                    self.record_success("theintrodb");
                    for (seg_type, start_ms, end_ms, conf) in segs {
                        fetched.push((seg_type, start_ms, end_ms, conf, "theintrodb"));
                    }
                }
                Err(_) => self.record_failure("theintrodb"),
            }
        }

        if !fetched.is_empty() {
            let now_iso = Utc::now().to_rfc3339();
            let mut rows = Vec::with_capacity(fetched.len());
            for (seg_type, start_ms, end_ms, confidence, source) in fetched {
                let row = MediaSegmentRow {
                    id: 0,
                    item_id: query.item_id.clone(),
                    segment_type: seg_type,
                    series_id: query.series_id.clone(),
                    series_key: format!("{series_key}:S{}", query.season_number),
                    series_name: query.series_name.clone(),
                    episode_name: query.episode_name.clone(),
                    imdb_id: query.imdb_id.clone(),
                    tmdb_id: query.tmdb_id,
                    season_number: query.season_number,
                    episode_number: query.episode_number,
                    start_ms,
                    end_ms,
                    source: source.into(),
                    confidence,
                    status: "ok".into(),
                    anomaly_reason: String::new(),
                    checked_at: now_iso.clone(),
                    created_at: now_iso.clone(),
                    updated_at: now_iso.clone(),
                };
                self.store.upsert_media_segment(&row).await?;
                rows.push(row);
            }
            return Ok(rows);
        }

        Ok(Vec::new())
    }

    pub async fn save_manual_segment(&self, row: &MediaSegmentRow) -> Result<()> {
        let mut normalized = row.clone();
        if !normalized.segment_type.trim().is_empty() {
            normalized.segment_type = normalized.segment_type.trim().to_ascii_lowercase();
        }
        let open_ended_trailing = normalized.end_ms == -1
            && matches!(normalized.segment_type.as_str(), "credits" | "outro");
        if !open_ended_trailing && normalized.end_ms <= normalized.start_ms {
            return Err(HexError::InvalidInput("segment end_ms must exceed start_ms".into()));
        }
        self.store.upsert_media_segment(&normalized).await
    }

    pub async fn list_segments(&self, limit: i64) -> Result<Vec<MediaSegmentRow>> {
        sqlx::query_as("SELECT * FROM media_segments ORDER BY updated_at DESC LIMIT ?")
            .bind(limit.clamp(1, 500))
            .fetch_all(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn status(&self) -> Result<SegmentStatusSummary> {
        let (total_segments,): (i64,) = sqlx::query_as("SELECT COUNT(*) FROM media_segments")
            .fetch_one(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        let (total_season_marks,): (i64,) =
            sqlx::query_as("SELECT COUNT(*) FROM media_season_intro_marks")
                .fetch_one(self.store.pool())
                .await
                .map_err(|e| HexError::Other(e.to_string()))?;
        let now = Instant::now();
        let open_circuits = self
            .circuits
            .iter()
            .filter(|e| e.value().open_until.is_some_and(|u| now < u))
            .map(|e| e.key().clone())
            .collect();
        Ok(SegmentStatusSummary {
            total_segments,
            total_season_marks,
            open_circuits,
        })
    }

    pub fn reset_circuit(&self, source: &str) {
        self.circuits.remove(source);
    }

    pub async fn clear_item_segments(&self, item_id: &str) -> Result<u64> {
        let res = sqlx::query("DELETE FROM media_segments WHERE item_id = ?")
            .bind(item_id)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }

    pub async fn list_season_intro_marks(&self) -> Result<Vec<SeasonIntroMarkRow>> {
        sqlx::query_as(
            "SELECT * FROM media_season_intro_marks ORDER BY series_key ASC, season_number ASC, from_episode ASC",
        )
        .fetch_all(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    pub async fn upsert_season_intro_mark(&self, mark: &SeasonIntroMarkRow) -> Result<i64> {
        if mark.intro_end_ms <= mark.intro_start_ms {
            return Err(HexError::InvalidInput(
                "intro_end_ms must exceed intro_start_ms".into(),
            ));
        }
        let now = Utc::now().to_rfc3339();
        let (id,): (i64,) = sqlx::query_as(
            r#"INSERT INTO media_season_intro_marks
               (series_key, series_name, tmdb_id, season_number, from_episode, intro_start_ms, intro_end_ms, note, created_at, updated_at)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(series_key, season_number, from_episode) DO UPDATE SET
                 series_name = excluded.series_name,
                 tmdb_id = excluded.tmdb_id,
                 intro_start_ms = excluded.intro_start_ms,
                 intro_end_ms = excluded.intro_end_ms,
                 note = excluded.note,
                 updated_at = excluded.updated_at
               RETURNING id"#,
        )
        .bind(&mark.series_key)
        .bind(&mark.series_name)
        .bind(mark.tmdb_id)
        .bind(mark.season_number)
        .bind(mark.from_episode.max(1))
        .bind(mark.intro_start_ms)
        .bind(mark.intro_end_ms)
        .bind(&mark.note)
        .bind(&now)
        .bind(&now)
        .fetch_one(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(id)
    }

    pub async fn delete_season_intro_mark(&self, id: i64) -> Result<u64> {
        let res = sqlx::query("DELETE FROM media_season_intro_marks WHERE id = ?")
            .bind(id)
            .execute(self.store.pool())
            .await
            .map_err(|e| HexError::Other(e.to_string()))?;
        Ok(res.rows_affected())
    }

    async fn find_season_intro_mark(
        &self,
        series_key: &str,
        tmdb_id: i64,
        season_number: i64,
        episode_number: i64,
    ) -> Result<Option<(i64, i64)>> {
        sqlx::query_as(
            r#"SELECT intro_start_ms, intro_end_ms
               FROM media_season_intro_marks
               WHERE ((? <> '' AND series_key = ?) OR (? > 0 AND tmdb_id = ?))
                 AND season_number = ? AND from_episode <= ? AND intro_end_ms > intro_start_ms
               ORDER BY from_episode DESC LIMIT 1"#,
        )
        .bind(series_key)
        .bind(series_key)
        .bind(tmdb_id)
        .bind(tmdb_id)
        .bind(season_number)
        .bind(episode_number)
        .fetch_optional(self.store.pool())
        .await
        .map_err(|e| HexError::Other(e.to_string()))
    }

    async fn fetch_introdb(
        &self,
        imdb_id: &str,
        season: i64,
        episode: i64,
    ) -> Result<Vec<(String, i64, i64, f64)>> {
        let url = format!(
            "https://api.introdb.app/segments?imdb_id={}&season={}&episode={}",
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
            return Ok(Vec::new());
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
        Ok(parse_introdb_segments(&body))
    }

    async fn fetch_theintrodb(
        &self,
        tmdb_id: i64,
        imdb_id: &str,
        season: i64,
        episode: i64,
    ) -> Result<Vec<(String, i64, i64, f64)>> {
        let id_param = if tmdb_id > 0 {
            format!("tmdbId={tmdb_id}")
        } else {
            format!("imdbId={}", urlencoding::encode(imdb_id.trim()))
        };
        let url = format!(
            "https://api.theintrodb.org/v4/media?{id_param}&season={season}&episode={episode}"
        );
        let resp = self
            .http
            .get(&url)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        if resp.status().as_u16() == 404 {
            return Ok(Vec::new());
        }
        if !resp.status().is_success() {
            return Err(HexError::Upstream {
                code: resp.status().as_u16() as i64,
                message: "theintrodb v4 error".into(),
            });
        }
        let body: serde_json::Value = resp
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;
        Ok(parse_theintrodb_v4_segments(&body))
    }

    fn is_circuit_open(&self, source: &str) -> bool {
        if let Some(state) = self.circuits.get(source)
            && let Some(until) = state.open_until {
                return Instant::now() < until;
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

fn normalize_segment_type(raw: &str) -> String {
    match raw.trim().to_ascii_lowercase().as_str() {
        "intro" | "opening" | "op" => "intro".into(),
        "recap" => "recap".into(),
        "credits" | "outro" | "ending" | "ed" => "credits".into(),
        "preview" => "preview".into(),
        other => other.to_owned(),
    }
}

fn extract_segment_range(
    obj: &serde_json::Value,
    seg_type: &str,
    allow_null_start: bool,
    allow_null_end_for_credits: bool,
) -> Option<(i64, i64, f64)> {
    let start_ms = if let Some(v) = obj.get("start_ms") {
        if v.is_null() && allow_null_start {
            0
        } else {
            v.as_i64().or_else(|| v.as_f64().map(|f| f as i64))?
        }
    } else if let Some(v) = obj.get("start_sec") {
        if v.is_null() && allow_null_start {
            0
        } else {
            (v.as_f64()? * 1000.0).round() as i64
        }
    } else if allow_null_start {
        0
    } else {
        return None;
    };

    let end_ms = if let Some(v) = obj.get("end_ms") {
        if v.is_null() && allow_null_end_for_credits && seg_type == "credits" {
            -1
        } else {
            v.as_i64().or_else(|| v.as_f64().map(|f| f as i64))?
        }
    } else {
        let v = obj.get("end_sec")?;
        if v.is_null() && allow_null_end_for_credits && seg_type == "credits" {
            -1
        } else {
            (v.as_f64()? * 1000.0).round() as i64
        }
    };

    let valid = (end_ms == -1 && allow_null_end_for_credits && seg_type == "credits")
        || (start_ms >= 0 && end_ms > start_ms);
    if !valid {
        return None;
    }
    let confidence = obj
        .get("confidence")
        .and_then(|v| v.as_f64())
        .unwrap_or(0.9);
    Some((start_ms, end_ms, confidence))
}

/// Parse IntroDB `/segments` (or legacy `/intro`) JSON into `(segment_type, start_ms, end_ms, confidence)`.
pub fn parse_introdb_segments(body: &serde_json::Value) -> Vec<(String, i64, i64, f64)> {
    let mut out = Vec::new();
    let mut push_one = |seg_type: &str, obj: &serde_json::Value| {
        let norm = normalize_segment_type(seg_type);
        if let Some((s, e, c)) = extract_segment_range(obj, &norm, false, false) {
            out.push((norm, s, e, c));
        }
    };

    // 1. Named top-level segment fields (`intro`, `recap`, `credits`, `outro`, `preview`)
    for key in ["intro", "recap", "credits", "outro", "preview"] {
        if let Some(val) = body.get(key) {
            if let Some(arr) = val.as_array() {
                for item in arr {
                    push_one(key, item);
                }
            } else if val.is_object() {
                push_one(key, val);
            }
        }
    }

    // 2. Explicit array of segments (`segments` / `items`)
    for key in ["segments", "items"] {
        if let Some(arr) = body.get(key).and_then(|v| v.as_array()) {
            for item in arr {
                let kind = item
                    .get("type")
                    .or_else(|| item.get("segment_type"))
                    .or_else(|| item.get("kind"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("intro");
                push_one(kind, item);
            }
        }
    }

    // 3. Legacy flat `/intro` object (`{start_sec, end_sec}`)
    if out.is_empty()
        && let Some((s, e, c)) = extract_segment_range(body, "intro", false, false)
    {
        out.push(("intro".into(), s, e, c));
    }

    out
}

/// Parse TheIntroDB v4 `/v4/media` JSON into `(segment_type, start_ms, end_ms, confidence)`.
/// Maps `start_ms: null` -> `0` and preserves open-ended trailing `credits`/`outro` (`end_ms: null` -> `-1`).
pub fn parse_theintrodb_v4_segments(body: &serde_json::Value) -> Vec<(String, i64, i64, f64)> {
    let mut out = Vec::new();
    let mut push_one = |seg_type: &str, obj: &serde_json::Value| {
        let norm = normalize_segment_type(seg_type);
        if let Some((s, e, c)) = extract_segment_range(obj, &norm, true, true) {
            out.push((norm, s, e, c));
        }
    };

    for key in ["intro", "recap", "credits", "outro", "preview"] {
        if let Some(val) = body.get(key) {
            if let Some(arr) = val.as_array() {
                for item in arr {
                    push_one(key, item);
                }
            } else if val.is_object() {
                push_one(key, val);
            }
        }
    }
    if let Some(arr) = body.get("segments").and_then(|v| v.as_array()) {
        for item in arr {
            let kind = item
                .get("type")
                .or_else(|| item.get("segment_type"))
                .and_then(|v| v.as_str())
                .unwrap_or("intro");
            push_one(kind, item);
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn parses_introdb_multi_segment_payload() {
        let body = json!({
            "intro": { "start_sec": 12.5, "end_sec": 95.0, "confidence": 0.95 },
            "recap": { "start_sec": 0.0, "end_sec": 12.0 },
            "outro": { "start_ms": 2400000, "end_ms": 2520000 }
        });
        let segs = parse_introdb_segments(&body);
        assert_eq!(segs.len(), 3);
        assert_eq!(segs[0].0, "intro");
        assert_eq!((segs[0].1, segs[0].2), (12500, 95000));
        assert_eq!(segs[1].0, "recap");
        assert_eq!(segs[2].0, "credits");
        assert_eq!((segs[2].1, segs[2].2), (2400000, 2520000));
    }

    #[test]
    fn parses_theintrodb_v4_with_null_start_and_open_ended_credits() {
        let body = json!({
            "intro": [{ "start_ms": null, "end_ms": 88000, "confidence": 0.88 }],
            "credits": [{ "start_ms": 2500000, "end_ms": null }]
        });
        let segs = parse_theintrodb_v4_segments(&body);
        assert_eq!(segs.len(), 2);
        assert_eq!(segs[0].0, "intro");
        assert_eq!((segs[0].1, segs[0].2), (0, 88000));
        assert_eq!(segs[1].0, "credits");
        assert_eq!((segs[1].1, segs[1].2), (2500000, -1));
    }
}
