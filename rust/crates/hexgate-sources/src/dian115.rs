use async_trait::async_trait;
use hexgate_core::{HexError, Result};
use hexgate_subscription::CandidateInput;
use serde_json::Value;

use crate::{make_fingerprint, ResourceSource, SearchQuery};

/// Dian115 / Nullbr 115 share index source (supports TMDB-ID lookup & keyword search).
pub struct Dian115Source {
    id: String,
    base_url: String,
    app_id: String,
    api_key: String,
    http: reqwest::Client,
}

impl Dian115Source {
    pub fn new(
        id: impl Into<String>,
        base_url: impl Into<String>,
        app_id: impl Into<String>,
        api_key: impl Into<String>,
    ) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(20))
            .build()
            .unwrap_or_default();
        Self {
            id: id.into(),
            base_url: base_url.into().trim_end_matches('/').to_owned(),
            app_id: app_id.into(),
            api_key: api_key.into(),
            http,
        }
    }
}

#[async_trait]
impl ResourceSource for Dian115Source {
    fn id(&self) -> &str {
        &self.id
    }

    fn kind(&self) -> &str {
        "dian115"
    }

    async fn search(&self, query: &SearchQuery) -> Result<Vec<CandidateInput>> {
        let url = if let Some(tmdb_id) = query.tmdb_id {
            let kind = if query.media_type == "tv" { "tv" } else { "movie" };
            format!("{}/{kind}/{tmdb_id}/115", self.base_url)
        } else {
            format!(
                "{}/search?query={}",
                self.base_url,
                urlencoding::encode(&query.keyword)
            )
        };
        let mut req = self.http.get(&url);
        if !self.app_id.is_empty() {
            req = req.header("X-APP-ID", &self.app_id);
        }
        if !self.api_key.is_empty() {
            req = req.header("X-API-KEY", &self.api_key);
        }
        let val: Value = req
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .json()
            .await
            .map_err(|e| HexError::Parse(e.to_string()))?;

        let mut out = Vec::new();
        let arr = val
            .get("115")
            .or_else(|| val.get("items"))
            .or_else(|| val.get("data").and_then(|d| d.get("items")))
            .or_else(|| val.get("data").and_then(|d| d.get("list")))
            .or_else(|| val.get("data"))
            .and_then(|v| v.as_array());
        if let Some(items) = arr {
            for item in items {
                let link = item
                    .get("share_link")
                    .or_else(|| item.get("url"))
                    .or_else(|| item.get("link"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .trim();
                if link.is_empty() {
                    continue;
                }
                let title = item
                    .get("title")
                    .or_else(|| item.get("name"))
                    .and_then(|v| v.as_str())
                    .unwrap_or(&query.keyword)
                    .to_owned();
                let size = item.get("size").and_then(|v| v.as_i64()).unwrap_or(0);
                let receive_code = item
                    .get("receive_code")
                    .or_else(|| item.get("access_code"))
                    .or_else(|| item.get("password"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_owned();
                out.push(CandidateInput {
                    fingerprint: make_fingerprint("dian115", link),
                    source_kind: "dian115".into(),
                    title,
                    download_url: link.to_owned(),
                    receive_code,
                    size_bytes: size,
                    seeders: None,
                    hit_and_run: None,
                    download_factor: None,
                });
            }
        }
        Ok(out)
    }
}
