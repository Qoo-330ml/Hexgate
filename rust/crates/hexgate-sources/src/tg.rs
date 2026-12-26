use std::sync::OnceLock;

use async_trait::async_trait;
use hexgate_core::{HexError, Result};
use hexgate_subscription::CandidateInput;
use regex::Regex;

use crate::{make_fingerprint, ResourceSource, SearchQuery};

fn re_115_share() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"https?://(?:115\.com|115cdn\.com|anxia\.com)/s/[a-zA-Z0-9]+(?:\?password=[a-zA-Z0-9]+)?")
            .unwrap()
    })
}

fn re_magnet() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"magnet:\?xt=urn:btih:[a-zA-Z0-9]{32,40}[^\s<>'\x22]*").unwrap())
}

fn re_ed2k() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"ed2k://\|file\|[^\s<>'\x22]+/").unwrap())
}

fn re_pwd() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)(?:password=|访问码[:：\s]*|提取码[:：\s]*)([a-zA-Z0-9]{4})").unwrap())
}

/// Extract 115 share links, magnet URIs, and ed2k links from Telegram message text or HTML.
pub fn extract_cloud_and_magnet_links(text: &str) -> Vec<(String, String)> {
    let mut out = Vec::new();
    let fallback_pwd = re_pwd()
        .captures(text)
        .map(|c| c[1].to_owned())
        .unwrap_or_default();

    for m in re_115_share().find_iter(text) {
        let url = m.as_str().to_owned();
        let pwd = re_pwd()
            .captures(&url)
            .map(|c| c[1].to_owned())
            .unwrap_or_else(|| fallback_pwd.clone());
        out.push((url, pwd));
    }
    for m in re_magnet().find_iter(text) {
        out.push((m.as_str().to_owned(), String::new()));
    }
    for m in re_ed2k().find_iter(text) {
        out.push((m.as_str().to_owned(), String::new()));
    }
    out
}

fn re_html_tags() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"<[^>]+>").unwrap())
}

fn strip_html_to_text(html: &str) -> String {
    let with_newlines = html
        .replace("<br/>", "\n")
        .replace("<br />", "\n")
        .replace("<br>", "\n")
        .replace("</p>", "\n");
    let stripped = re_html_tags().replace_all(&with_newlines, " ");
    stripped
        .replace("&amp;", "&")
        .replace("&lt;", "<")
        .replace("&gt;", ">")
        .replace("&quot;", "\"")
        .replace("&#39;", "'")
        .replace("&nbsp;", " ")
}

/// Extract per-message `(title, url, receive_code)` candidates from Telegram public channel HTML,
/// preserving episode/quality metadata (e.g. `S01E02`, `2160p`, `中字`) inside each message block.
pub fn extract_tg_html_candidates(
    html: &str,
    channel: &str,
    fallback_keyword: &str,
) -> Vec<(String, String, String)> {
    let marker = "tgme_widget_message_text";
    let mut results = Vec::new();
    let mut seen_urls = std::collections::HashSet::new();

    if html.contains(marker) {
        for block in html.split(marker).skip(1) {
            let chunk = block.split("tgme_widget_message_wrap").next().unwrap_or(block);
            let links = extract_cloud_and_magnet_links(chunk);
            if links.is_empty() {
                continue;
            }
            let text_body = chunk.split_once('>').map(|(_, rest)| rest).unwrap_or(chunk);
            let plain = strip_html_to_text(text_body);
            let cleaned_title = plain
                .lines()
                .map(|l| l.trim())
                .filter(|l| {
                    !l.is_empty()
                        && !l.starts_with("http://")
                        && !l.starts_with("https://")
                        && !l.starts_with("magnet:")
                        && !l.starts_with("ed2k://")
                })
                .take(2)
                .collect::<Vec<_>>()
                .join(" ");
            let title: String = if cleaned_title.is_empty() {
                format!("{fallback_keyword} [@{channel}]")
            } else {
                let truncated: String = cleaned_title.chars().take(180).collect();
                format!("{truncated} [@{channel}]")
            };
            for (link, pwd) in links {
                if seen_urls.insert(link.clone()) {
                    results.push((title.clone(), link, pwd));
                }
            }
        }
    }

    if results.is_empty() {
        for (link, pwd) in extract_cloud_and_magnet_links(html) {
            if seen_urls.insert(link.clone()) {
                results.push((format!("{fallback_keyword} [@{channel}]"), link, pwd));
            }
        }
    }
    results
}
/// Telegram public channel web scraper (`https://t.me/s/{channel}?q={keyword}`).
pub struct TgChannelSource {
    id: String,
    channels: Vec<String>,
    http: reqwest::Client,
}

impl TgChannelSource {
    pub fn new(id: impl Into<String>, channels: Vec<String>) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(20))
            .user_agent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36")
            .build()
            .unwrap_or_default();
        Self {
            id: id.into(),
            channels,
            http,
        }
    }
}

#[async_trait]
impl ResourceSource for TgChannelSource {
    fn id(&self) -> &str {
        &self.id
    }

    fn kind(&self) -> &str {
        "tg"
    }

    async fn search(&self, query: &SearchQuery) -> Result<Vec<CandidateInput>> {
        let mut out = Vec::new();
        for ch in &self.channels {
            let channel = ch.trim().trim_start_matches('@');
            if channel.is_empty() {
                continue;
            }
            let url = format!(
                "https://t.me/s/{channel}?q={}",
                urlencoding::encode(&query.keyword)
            );
            let html = match self.http.get(&url).send().await {
                Ok(r) => r.text().await.unwrap_or_default(),
                Err(e) => return Err(HexError::Network(e.to_string())),
            };
            for (title, link, pwd) in extract_tg_html_candidates(&html, channel, &query.keyword) {
                out.push(CandidateInput {
                    fingerprint: make_fingerprint("tg", &link),
                    source_kind: "tg".into(),
                    title,
                    download_url: link,
                    receive_code: pwd,
                    size_bytes: 0,
                    seeders: None,
                    hit_and_run: None,
                    download_factor: None,
                });
            }
        }
        Ok(out)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn extracts_115_and_magnet_links_with_password() {
        let msg = "资源分享 https://115cdn.com/s/sw3abc123?password=9x8z 备用 magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567";
        let links = extract_cloud_and_magnet_links(msg);
        assert_eq!(links.len(), 2);
        assert_eq!(links[0].1, "9x8z");
        assert!(links[1].0.starts_with("magnet:?xt=urn:btih:"));
    }

    #[test]
    fn extracts_per_message_titles_preserving_season_episode_and_quality() {
        let html = r#"
        <div class="tgme_widget_message_wrap">
          <div class="tgme_widget_message_text js-message_text">
            Severance S02E03 2160p WEB-DL HDR 中字<br/>
            <a href="https://115cdn.com/s/sw3ep03?password=ab12">https://115cdn.com/s/sw3ep03?password=ab12</a>
          </div>
        </div>
        <div class="tgme_widget_message_wrap">
          <div class="tgme_widget_message_text js-message_text">
            Severance S02E04 1080p<br/>
            magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567
          </div>
        </div>"#;
        let parsed = extract_tg_html_candidates(html, "pan115", "Severance");
        assert_eq!(parsed.len(), 2);
        assert!(parsed[0].0.contains("S02E03"));
        assert!(parsed[0].0.contains("2160p"));
        assert_eq!(parsed[0].2, "ab12");
        assert!(parsed[1].0.contains("S02E04"));
        assert!(parsed[1].1.starts_with("magnet:?"));
    }
}
