use hexgate_core::{EmbyConfig, HexError, LuxIntegrationConfig, Result};
use tracing::{info, warn};

/// Triggers Lux or Emby incremental library refresh right after STRM generation finishes.
#[derive(Clone)]
pub struct MediaServerNotifier {
    http: reqwest::Client,
}

impl MediaServerNotifier {
    pub fn new() -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(15))
            .build()
            .unwrap_or_default();
        Self { http }
    }

    pub async fn notify_lux(&self, cfg: &LuxIntegrationConfig, library_id: Option<&str>) -> Result<()> {
        if !cfg.enabled || cfg.url.trim().is_empty() {
            return Ok(());
        }
        let base = cfg.url.trim_end_matches('/');
        let url = match library_id {
            Some(id) if !id.is_empty() => format!("{base}/api/libraries/{id}/scan"),
            _ => format!("{base}/api/libraries/scan"),
        };
        let mut req = self.http.post(&url);
        if !cfg.api_token.trim().is_empty() {
            req = req.bearer_auth(cfg.api_token.trim());
        }
        let resp = req
            .send()
            .await
            .map_err(|e| HexError::Network(format!("lux scan notify failed: {e}")))?;
        if resp.status().is_success() {
            info!(url = %url, "triggered Lux library scan");
            Ok(())
        } else {
            let status = resp.status();
            warn!(url = %url, status = %status, "Lux scan trigger returned non-2xx");
            Err(HexError::upstream(format!("Lux scan HTTP {status}")))
        }
    }

    pub async fn notify_emby(&self, cfg: &EmbyConfig) -> Result<()> {
        if cfg.url.trim().is_empty() || cfg.api_key.trim().is_empty() {
            return Ok(());
        }
        let url = format!(
            "{}/emby/Library/Refresh?api_key={}",
            cfg.url.trim_end_matches('/'),
            urlencoding::encode(cfg.api_key.trim())
        );
        let resp = self
            .http
            .post(&url)
            .send()
            .await
            .map_err(|e| HexError::Network(format!("emby refresh failed: {e}")))?;
        if resp.status().is_success() {
            info!("triggered Emby library refresh");
            Ok(())
        } else {
            Err(HexError::upstream(format!(
                "Emby refresh HTTP {}",
                resp.status()
            )))
        }
    }
}

impl Default for MediaServerNotifier {
    fn default() -> Self {
        Self::new()
    }
}
