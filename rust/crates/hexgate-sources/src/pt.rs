use async_trait::async_trait;
use hexgate_core::{HexError, Result};
use hexgate_subscription::CandidateInput;
use serde::{Deserialize, Serialize};

use crate::anime::parse_rss_items;
use crate::{ResourceSource, SearchQuery};

/// Declarative `.hexgate-site.json` v1 custom PT site adapter definition.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CustomPtAdapterDef {
    pub id: String,
    pub name: String,
    pub version: String,
    pub base_url: String,
    pub search_url: String,
    #[serde(default)]
    pub cookie: String,
    #[serde(default)]
    pub api_key: String,
    #[serde(default)]
    pub keepalive_url: String,
}

/// PT source supporting Torznab XML feeds, NexusPHP RSS, and site keepalive pings.
pub struct PtTorznabSource {
    id: String,
    endpoint: String,
    api_key: String,
    cookie: String,
    http: reqwest::Client,
}

impl PtTorznabSource {
    pub fn new(
        id: impl Into<String>,
        endpoint: impl Into<String>,
        api_key: impl Into<String>,
        cookie: impl Into<String>,
    ) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(25))
            .build()
            .unwrap_or_default();
        Self {
            id: id.into(),
            endpoint: endpoint.into().trim_end_matches('/').to_owned(),
            api_key: api_key.into(),
            cookie: cookie.into(),
            http,
        }
    }

    pub async fn keepalive_ping(&self, url: &str) -> Result<u16> {
        let mut req = self.http.get(url);
        if !self.cookie.is_empty() {
            req = req.header("Cookie", &self.cookie);
        }
        let resp = req
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        Ok(resp.status().as_u16())
    }
}

#[async_trait]
impl ResourceSource for PtTorznabSource {
    fn id(&self) -> &str {
        &self.id
    }

    fn kind(&self) -> &str {
        "pt"
    }

    async fn search(&self, query: &SearchQuery) -> Result<Vec<CandidateInput>> {
        let mut url = format!(
            "{}?t=search&q={}",
            self.endpoint,
            urlencoding::encode(&query.keyword)
        );
        if !self.api_key.is_empty() {
            url.push_str(&format!("&apikey={}", urlencoding::encode(&self.api_key)));
        }
        if let Some(imdb) = &query.imdb_id {
            if !imdb.is_empty() {
                url.push_str(&format!("&imdbid={}", urlencoding::encode(imdb)));
            }
        }
        let mut req = self.http.get(&url);
        if !self.cookie.is_empty() {
            req = req.header("Cookie", &self.cookie);
        }
        let xml = req
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .text()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        parse_rss_items(&xml, "pt")
    }
}
