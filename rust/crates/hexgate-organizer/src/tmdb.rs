use std::collections::HashMap;
use std::sync::RwLock;

use hexgate_core::{HexError, Result};
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TmdbMatch {
    pub tmdb_id: i64,
    pub title: String,
    pub original_title: String,
    pub year: Option<i32>,
    pub media_type: String,
    pub poster_path: String,
    pub backdrop_path: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TmdbEpisodeInfo {
    pub season_number: i32,
    pub episode_number: i32,
    pub name: String,
    pub air_date: String,
}

pub struct TmdbClient {
    api_key: String,
    language: String,
    base_url: String,
    http: reqwest::Client,
    cache: RwLock<HashMap<String, Option<TmdbMatch>>>,
}

impl TmdbClient {
    pub fn new(api_key: impl Into<String>, language: impl Into<String>) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(15))
            .build()
            .unwrap_or_default();
        Self {
            api_key: api_key.into(),
            language: language.into(),
            base_url: "https://api.themoviedb.org/3".to_owned(),
            http,
            cache: RwLock::new(HashMap::new()),
        }
    }

    pub fn is_configured(&self) -> bool {
        !self.api_key.trim().is_empty()
    }

    pub async fn search(
        &self,
        media_type: &str,
        query: &str,
        year: Option<i32>,
    ) -> Result<Option<TmdbMatch>> {
        if !self.is_configured() || query.trim().is_empty() {
            return Ok(None);
        }
        let cache_key = format!("{media_type}:{}:{:?}", query.to_ascii_lowercase(), year);
        if let Ok(guard) = self.cache.read() {
            if let Some(hit) = guard.get(&cache_key) {
                return Ok(hit.clone());
            }
        }

        let endpoint = if media_type == "tv" {
            "search/tv"
        } else {
            "search/movie"
        };
        let mut url = format!(
            "{}/{endpoint}?api_key={}&language={}&query={}",
            self.base_url,
            urlencoding::encode(self.api_key.trim()),
            urlencoding::encode(&self.language),
            urlencoding::encode(query.trim())
        );
        if let Some(y) = year {
            let param = if media_type == "tv" {
                "first_air_date_year"
            } else {
                "year"
            };
            url.push_str(&format!("&{param}={y}"));
        }

        let val: serde_json::Value = self
            .http
            .get(&url)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;

        let first = val
            .get("results")
            .and_then(|v| v.as_array())
            .and_then(|arr| arr.first())
            .map(|item| {
                let title = item
                    .get("title")
                    .or_else(|| item.get("name"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_owned();
                let original_title = item
                    .get("original_title")
                    .or_else(|| item.get("original_name"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_owned();
                let date_str = item
                    .get("release_date")
                    .or_else(|| item.get("first_air_date"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("");
                let parsed_year = date_str.get(0..4).and_then(|s| s.parse::<i32>().ok());
                TmdbMatch {
                    tmdb_id: item.get("id").and_then(|v| v.as_i64()).unwrap_or(0),
                    title,
                    original_title,
                    year: parsed_year,
                    media_type: media_type.to_owned(),
                    poster_path: item
                        .get("poster_path")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .to_owned(),
                    backdrop_path: item
                        .get("backdrop_path")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .to_owned(),
                }
            });

        if let Ok(mut guard) = self.cache.write() {
            guard.insert(cache_key, first.clone());
        }
        Ok(first)
    }

    pub async fn season_episodes(
        &self,
        tmdb_id: i64,
        season_number: i32,
    ) -> Result<Vec<TmdbEpisodeInfo>> {
        if !self.is_configured() || tmdb_id <= 0 {
            return Ok(vec![]);
        }
        let url = format!(
            "{}/tv/{tmdb_id}/season/{season_number}?api_key={}&language={}",
            self.base_url,
            urlencoding::encode(self.api_key.trim()),
            urlencoding::encode(&self.language),
        );
        let val: serde_json::Value = self
            .http
            .get(&url)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;

        let mut out = Vec::new();
        if let Some(arr) = val.get("episodes").and_then(|v| v.as_array()) {
            for ep in arr {
                out.push(TmdbEpisodeInfo {
                    season_number,
                    episode_number: ep
                        .get("episode_number")
                        .and_then(|v| v.as_i64())
                        .unwrap_or(0) as i32,
                    name: ep
                        .get("name")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .to_owned(),
                    air_date: ep
                        .get("air_date")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .to_owned(),
                });
            }
        }
        Ok(out)
    }
}
