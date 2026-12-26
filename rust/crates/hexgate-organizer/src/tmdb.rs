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

const TMDB_ENDPOINTS: &[&str] = &[
    "https://api.themoviedb.org/3",
    "https://api.tmdb.org/3",
];
const MAX_TMDB_CACHE_ENTRIES: usize = 2048;

pub struct TmdbClient {
    api_key: String,
    language: String,
    base_urls: Vec<String>,
    http: reqwest::Client,
    cache: RwLock<HashMap<String, Option<TmdbMatch>>>,
}

impl TmdbClient {
    pub fn new(api_key: impl Into<String>, language: impl Into<String>) -> Self {
        Self::with_proxy(api_key, language, None)
    }

    pub fn with_proxy(
        api_key: impl Into<String>,
        language: impl Into<String>,
        proxy_url: Option<&str>,
    ) -> Self {
        let mut builder = reqwest::Client::builder().timeout(std::time::Duration::from_secs(15));
        if let Some(proxy) = proxy_url.map(str::trim).filter(|s| !s.is_empty())
            && let Ok(p) = reqwest::Proxy::all(proxy)
        {
            builder = builder.proxy(p);
        }
        let http = builder.build().unwrap_or_default();
        Self {
            api_key: api_key.into(),
            language: language.into(),
            base_urls: TMDB_ENDPOINTS.iter().map(|s| (*s).to_owned()).collect(),
            http,
            cache: RwLock::new(HashMap::new()),
        }
    }

    pub fn is_configured(&self) -> bool {
        !self.api_key.trim().is_empty()
    }

    async fn get_json_with_failover(&self, path_and_query: &str) -> Result<serde_json::Value> {
        let mut last_err = None;
        for base in &self.base_urls {
            let url = format!("{base}{path_and_query}");
            match self.http.get(&url).send().await {
                Ok(resp) => {
                    let status = resp.status();
                    if status.is_server_error() {
                        last_err = Some(HexError::upstream(format!(
                            "tmdb {base} returned {status}"
                        )));
                        continue;
                    }
                    let resp = resp
                        .error_for_status()
                        .map_err(|e| HexError::upstream(e.to_string()))?;
                    return resp
                        .json()
                        .await
                        .map_err(|e| HexError::Parse(e.to_string()));
                }
                Err(e) => {
                    last_err = Some(HexError::Network(e.to_string()));
                }
            }
        }
        Err(last_err.unwrap_or_else(|| HexError::Network("all TMDB endpoints failed".into())))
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
        if let Ok(guard) = self.cache.read()
            && let Some(hit) = guard.get(&cache_key) {
                return Ok(hit.clone());
            }

        let endpoint = if media_type == "tv" {
            "search/tv"
        } else {
            "search/movie"
        };
        let mut path_and_query = format!(
            "/{endpoint}?api_key={}&language={}&query={}",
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
            path_and_query.push_str(&format!("&{param}={y}"));
        }

        let val = self.get_json_with_failover(&path_and_query).await?;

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
            if guard.len() >= MAX_TMDB_CACHE_ENTRIES {
                guard.clear();
            }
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
        let path_and_query = format!(
            "/tv/{tmdb_id}/season/{season_number}?api_key={}&language={}",
            urlencoding::encode(self.api_key.trim()),
            urlencoding::encode(&self.language),
        );
        let val = self.get_json_with_failover(&path_and_query).await?;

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
