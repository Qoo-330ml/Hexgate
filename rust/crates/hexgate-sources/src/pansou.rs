use async_trait::async_trait;
use hexgate_core::{HexError, Result};
use hexgate_subscription::CandidateInput;
use serde_json::{json, Value};

use crate::{make_fingerprint, ResourceSource, SearchQuery};

/// PanSou cloud-share aggregator source (returns 115 / 123 / Aliyun / Quark share links).
pub struct PanSouSource {
    id: String,
    base_url: String,
    token: String,
    http: reqwest::Client,
}

impl PanSouSource {
    pub fn new(id: impl Into<String>, base_url: impl Into<String>, token: impl Into<String>) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(20))
            .build()
            .unwrap_or_default();
        Self {
            id: id.into(),
            base_url: base_url.into().trim_end_matches('/').to_owned(),
            token: token.into(),
            http,
        }
    }
}

#[async_trait]
impl ResourceSource for PanSouSource {
    fn id(&self) -> &str {
        &self.id
    }

    fn kind(&self) -> &str {
        "pansou"
    }

    async fn search(&self, query: &SearchQuery) -> Result<Vec<CandidateInput>> {
        let mut req = self
            .http
            .post(format!("{}/api/search", self.base_url))
            .json(&json!({
                "kw": query.keyword,
                "cloud_types": ["115", "123", "aliyun", "quark"],
                "res": "merge"
            }));
        if !self.token.is_empty() {
            req = req.bearer_auth(&self.token);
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
        if let Some(merged) = val.pointer("/data/merged_by_type").and_then(|v| v.as_object()) {
            for (_ctype, arr) in merged {
                if let Some(list) = arr.as_array() {
                    for item in list {
                        let url = item.get("url").and_then(|v| v.as_str()).unwrap_or("").trim();
                        if url.is_empty() {
                            continue;
                        }
                        let title = item
                            .get("note")
                            .or_else(|| item.get("title"))
                            .and_then(|v| v.as_str())
                            .unwrap_or(&query.keyword)
                            .to_owned();
                        let pwd = item.get("password").and_then(|v| v.as_str()).unwrap_or("").to_owned();
                        out.push(CandidateInput {
                            fingerprint: make_fingerprint("pansou", url),
                            source_kind: "pansou".into(),
                            title,
                            download_url: url.to_owned(),
                            receive_code: pwd,
                            size_bytes: 0,
                            seeders: None,
                            hit_and_run: None,
                            download_factor: None,
                        });
                    }
                }
            }
        }
        Ok(out)
    }
}
