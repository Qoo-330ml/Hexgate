//! Multi-channel notification dispatcher (Telegram, Bark, ServerChan, DingTalk, WeCom, Webhook)
//! with anomaly throttle deduplication.

use std::sync::Arc;
use std::time::{Duration, Instant};

use dashmap::DashMap;
use hexgate_core::{HexError, Result};
use serde::{Deserialize, Serialize};
use serde_json::json;

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum NotificationChannel {
    Telegram { bot_token: String, chat_id: String },
    Bark { endpoint: String },
    ServerChan { send_key: String },
    DingTalk { webhook_url: String },
    WeCom { webhook_url: String },
    Webhook { url: String, secret: Option<String> },
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct NotificationMessage {
    pub title: String,
    pub body: String,
    #[serde(default)]
    pub throttle_key: Option<String>,
    #[serde(default)]
    pub throttle_secs: u64,
}

#[derive(Clone)]
pub struct NotificationService {
    http: reqwest::Client,
    throttle: Arc<DashMap<String, Instant>>,
}

impl Default for NotificationService {
    fn default() -> Self {
        Self::new()
    }
}

impl NotificationService {
    pub fn new() -> Self {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(15))
            .build()
            .unwrap_or_default();
        Self {
            http,
            throttle: Arc::new(DashMap::new()),
        }
    }

    pub fn should_suppress(&self, key: &str, window_secs: u64) -> bool {
        if key.is_empty() || window_secs == 0 {
            return false;
        }
        let now = Instant::now();
        if let Some(prev) = self.throttle.get(key) {
            if now.saturating_duration_since(*prev) < Duration::from_secs(window_secs) {
                return true;
            }
        }
        self.throttle.insert(key.to_owned(), now);
        false
    }

    pub async fn send(
        &self,
        channel: &NotificationChannel,
        msg: &NotificationMessage,
    ) -> Result<bool> {
        if let Some(key) = msg.throttle_key.as_deref() {
            if self.should_suppress(key, msg.throttle_secs.max(60)) {
                return Ok(false);
            }
        }
        let text = format!("{}\n{}", msg.title, msg.body);
        match channel {
            NotificationChannel::Telegram { bot_token, chat_id } => {
                let url = format!("https://api.telegram.org/bot{bot_token}/sendMessage");
                self.post_json(&url, &json!({ "chat_id": chat_id, "text": text }))
                    .await?;
            }
            NotificationChannel::Bark { endpoint } => {
                let url = format!(
                    "{}/{}/{}",
                    endpoint.trim_end_matches('/'),
                    urlencoding::encode(&msg.title),
                    urlencoding::encode(&msg.body)
                );
                let resp = self
                    .http
                    .get(&url)
                    .send()
                    .await
                    .map_err(|e| HexError::Network(e.to_string()))?;
                if !resp.status().is_success() {
                    return Err(HexError::Upstream {
                        code: resp.status().as_u16() as i64,
                        message: "bark notification failed".into(),
                    });
                }
            }
            NotificationChannel::ServerChan { send_key } => {
                let url = format!("https://sctapi.ftqq.com/{send_key}.send");
                self.post_json(&url, &json!({ "title": msg.title, "desp": msg.body }))
                    .await?;
            }
            NotificationChannel::DingTalk { webhook_url } => {
                self.post_json(
                    webhook_url,
                    &json!({ "msgtype": "text", "text": { "content": text } }),
                )
                .await?;
            }
            NotificationChannel::WeCom { webhook_url } => {
                self.post_json(
                    webhook_url,
                    &json!({ "msgtype": "text", "text": { "content": text } }),
                )
                .await?;
            }
            NotificationChannel::Webhook { url, secret } => {
                let mut req = self.http.post(url).json(msg);
                if let Some(s) = secret.as_deref().filter(|s| !s.is_empty()) {
                    req = req.header("X-Hexgate-Secret", s);
                }
                let resp = req
                    .send()
                    .await
                    .map_err(|e| HexError::Network(e.to_string()))?;
                if !resp.status().is_success() {
                    return Err(HexError::Upstream {
                        code: resp.status().as_u16() as i64,
                        message: "webhook notification failed".into(),
                    });
                }
            }
        }
        Ok(true)
    }

    async fn post_json(&self, url: &str, payload: &serde_json::Value) -> Result<()> {
        let resp = self
            .http
            .post(url)
            .json(payload)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        if !resp.status().is_success() {
            return Err(HexError::Upstream {
                code: resp.status().as_u16() as i64,
                message: format!("notification failed for {url}"),
            });
        }
        Ok(())
    }
}
