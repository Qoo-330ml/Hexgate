use std::time::Duration;

use hexgate_core::vfs::SpaceInfo;
use hexgate_core::{HexError, Result};
use reqwest::header::{AUTHORIZATION, HeaderMap, HeaderValue};
use serde::{Deserialize, Serialize};
use serde_json::Value;

pub const OPEN_API_BASE: &str = "https://proapi.115.com";
pub const OPEN_PASSPORT_BASE: &str = "https://passportapi.115.com";
pub const OPEN_USER_INFO: &str = "https://proapi.115.com/open/user/info";
pub const OPEN_VIDEO_PLAY: &str = "https://proapi.115.com/open/video/play";
pub const OPEN_UFILE_DOWNURL: &str = "https://proapi.115.com/open/ufile/downurl";
pub const OPEN_TOKEN_REFRESH: &str = "https://passportapi.115.com/open/refreshToken";

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenUserInfo {
    pub user_id: String,
    pub user_name: String,
    pub space: SpaceInfo,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenVideoStream {
    pub title: String,
    pub definition: i32,
    pub width: i32,
    pub height: i32,
    pub url: String,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct OpenVideoPlayInfo {
    pub file_id: String,
    pub file_name: String,
    pub duration_secs: f64,
    pub width: i32,
    pub height: i32,
    pub streams: Vec<OpenVideoStream>,
}

/// 115 Open Platform client supporting OAuth2 token refresh, user info, and cloud M3U8 transcode streams
/// (critical for zero-FFmpeg Web playback of MKV/HEVC sources!).
#[derive(Clone)]
pub struct Open115Client {
    http: reqwest::Client,
    access_token: String,
    refresh_token: String,
}

impl Open115Client {
    pub fn new(access_token: impl Into<String>, refresh_token: impl Into<String>) -> Result<Self> {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(20))
            .build()
            .map_err(|e| HexError::Network(e.to_string()))?;
        Ok(Self {
            http,
            access_token: access_token.into(),
            refresh_token: refresh_token.into(),
        })
    }

    fn bearer_headers(&self) -> Result<HeaderMap> {
        let mut h = HeaderMap::new();
        let val = HeaderValue::from_str(&format!("Bearer {}", self.access_token))
            .map_err(|e| HexError::Auth(format!("invalid open access_token: {e}")))?;
        h.insert(AUTHORIZATION, val);
        Ok(h)
    }

    pub async fn refresh_access_token(&mut self) -> Result<(String, String)> {
        if self.refresh_token.trim().is_empty() {
            return Err(HexError::Auth("115 open refresh_token is empty".into()));
        }
        let resp = self
            .http
            .post(OPEN_TOKEN_REFRESH)
            .form(&[("refresh_token", self.refresh_token.as_str())])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let json: Value = resp
            .json()
            .await
            .map_err(|e| HexError::Serialization(e.to_string()))?;
        let data = json.get("data").unwrap_or(&json);
        let access = data
            .get("access_token")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned();
        let refresh = data
            .get("refresh_token")
            .and_then(Value::as_str)
            .unwrap_or(&self.refresh_token)
            .to_owned();
        if access.is_empty() {
            return Err(HexError::Auth(format!(
                "115 open token refresh failed: {json}"
            )));
        }
        self.access_token = access.clone();
        self.refresh_token = refresh.clone();
        Ok((access, refresh))
    }

    pub async fn user_info(&self) -> Result<OpenUserInfo> {
        let resp = self
            .http
            .get(OPEN_USER_INFO)
            .headers(self.bearer_headers()?)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let json: Value = resp
            .json()
            .await
            .map_err(|e| HexError::Serialization(e.to_string()))?;
        let data = json.get("data").unwrap_or(&json);
        let total = data
            .pointer("/rt_space_info/all_total/size")
            .and_then(Value::as_u64)
            .unwrap_or(0);
        let used = data
            .pointer("/rt_space_info/all_use/size")
            .and_then(Value::as_u64)
            .unwrap_or(0);
        let free = data
            .pointer("/rt_space_info/all_remain/size")
            .and_then(Value::as_u64)
            .unwrap_or_else(|| total.saturating_sub(used));
        Ok(OpenUserInfo {
            user_id: data
                .get("user_id")
                .map(|v| v.to_string().trim_matches('"').to_owned())
                .unwrap_or_default(),
            user_name: data
                .get("user_name")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_owned(),
            space: SpaceInfo {
                total_bytes: total,
                used_bytes: used,
                free_bytes: free,
            },
        })
    }

    /// Query 115 cloud M3U8 HLS playback streams and video metadata (duration/width/height).
    pub async fn video_play(&self, pick_code: &str) -> Result<OpenVideoPlayInfo> {
        let resp = self
            .http
            .get(OPEN_VIDEO_PLAY)
            .headers(self.bearer_headers()?)
            .query(&[("pick_code", pick_code)])
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let json: Value = resp
            .json()
            .await
            .map_err(|e| HexError::Serialization(e.to_string()))?;
        let data = json.get("data").unwrap_or(&json);
        let mut streams = Vec::new();
        if let Some(arr) = data.get("video_url").and_then(Value::as_array) {
            for item in arr {
                let url = item
                    .get("url")
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned();
                if url.is_empty() {
                    continue;
                }
                streams.push(OpenVideoStream {
                    title: item
                        .get("title")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_owned(),
                    definition: item.get("definition").and_then(Value::as_i64).unwrap_or(0) as i32,
                    width: item.get("width").and_then(Value::as_i64).unwrap_or(0) as i32,
                    height: item.get("height").and_then(Value::as_i64).unwrap_or(0) as i32,
                    url,
                });
            }
        }
        Ok(OpenVideoPlayInfo {
            file_id: data
                .get("file_id")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_owned(),
            file_name: data
                .get("file_name")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_owned(),
            duration_secs: data
                .get("play_long")
                .and_then(|v| v.as_f64().or_else(|| v.as_str()?.parse().ok()))
                .unwrap_or(0.0),
            width: data.get("width").and_then(Value::as_i64).unwrap_or(0) as i32,
            height: data.get("height").and_then(Value::as_i64).unwrap_or(0) as i32,
            streams,
        })
    }
}
