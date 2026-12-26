//! Telegram public channel scraper with concurrent error-tolerant multi-channel fetch,
//! `?before=` multi-page pagination (1–5 pages), HTTP/SOCKS5 proxy, 10+ cloud link extraction,
//! per-URL proximity-window password extraction (excluding archive passwords), TMDB/IMDb/Douban ID
//! extraction, and optional SQLite WAL + FTS5 local historical index
//! (aligned with Go `sources/tg/main.go`).

use std::collections::{HashMap, HashSet};
use std::path::PathBuf;
use std::sync::{Arc, OnceLock};
use std::time::Instant;

use async_trait::async_trait;
use chrono::DateTime;
use hexgate_core::{HexError, Result};
use hexgate_subscription::CandidateInput;
use regex::Regex;
use serde::{Deserialize, Serialize};
use sha2::{Digest as _, Sha256};
use tokio::sync::Semaphore;

use crate::bencode::extract_magnet_info_hash;
use crate::tg_index::{
    build_query_variants, extract_msg_id_from_detail_url, normalize_search_text,
    preset_channel_groups, TgCursorUpdate, TgFeedRingBuffer, TgHistoryIndex,
    TgHistorySearchOptions, TgHistoryStats,
};
use crate::{
    configure_http_client, make_fingerprint, DiagnoseCheck, ResourceSource, SearchQuery,
    SourceActionResponse, SourceDiagnoseResult, SourceItem, SourceItemsResponse,
};

const DEFAULT_CONCURRENCY: usize = 4;
const MAX_CONCURRENCY: usize = 10;
const DEFAULT_SEARCH_PAGES: usize = 2;
const MAX_SEARCH_PAGES: usize = 5;

fn re_msg_wrap() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r#"<div class="tgme_widget_message_wrap[^"]*""#).unwrap())
}

fn re_data_post() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r#"data-post="([^"]+)""#).unwrap())
}

fn re_msg_text() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r#"(?s)<div class="tgme_widget_message_text[^"]*"[^>]*>(.*?)</div>"#).unwrap()
    })
}

fn re_time_attr() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r#"<time[^>]*datetime="([^"]+)""#).unwrap())
}

fn re_href() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r#"href="([^"]+)""#).unwrap())
}

fn re_html_tags() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"<[^>]+>").unwrap())
}

fn re_br_tag() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)<br\s*/?>").unwrap())
}

/// Plain URL extractor supporting http(s), magnet, and ed2k (WITHOUT requiring trailing slash!).
fn re_plain_url() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r#"(?i)(?:https?://[^\s"'<>]+|magnet:\?xt=urn:btih:[a-z0-9]+[^\s"'<>]*|ed2k://\|file\|[^\s"'<>]+)"#)
            .unwrap()
    })
}

fn re_pwd_param() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)(?:password|pwd|code|receive_code)=([a-z0-9]{4,8})").unwrap())
}

fn re_pwd_fragment() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)#([a-z0-9]{4,8})(?:\s|$)").unwrap())
}

fn re_pwd_label() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)(?:提取码|密码|访问码|pwd)\s*[:：]?\s*([a-z0-9]{4,8})").unwrap())
}

fn re_archive_pwd() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)(?:解压密码|解压码|压缩密码|unzip\s*(?:pwd|pass|password)?)\s*[:：]?\s*[a-z0-9]{4,8}")
            .unwrap()
    })
}

fn re_imdb() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)\b(tt\d{7,9})\b").unwrap())
}

fn re_tmdb() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)(?:tmdb(?:\s*id)?\s*[:：#]?\s*|themoviedb\.org/(?:movie|tv)/)(\d{2,9})")
            .unwrap()
    })
}

fn re_douban() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)(?:(?:douban|豆瓣)(?:\s*id)?\s*[:：#]?\s*|movie\.douban\.com/subject/)(\d{5,10})")
            .unwrap()
    })
}

fn re_data_before() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r#"data-before="(\d+)""#).unwrap())
}

fn re_before_param() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"[?&]before=(\d+)").unwrap())
}

/// Classify 10+ cloud share providers + magnet + ed2k.
pub fn classify_tg_link(raw_url: &str) -> (&'static str, &'static str) {
    let u = raw_url.trim().to_ascii_lowercase();
    if u.starts_with("magnet:?") {
        return ("magnet", "magnet");
    }
    if u.starts_with("ed2k://") {
        return ("ed2k", "magnet");
    }
    if u.contains("115.com/s/") || u.contains("115cdn.com/s/") || u.contains("anxia.com/s/") {
        return ("115", "cloud_share");
    }
    if u.contains("pan.quark.cn/s/") {
        return ("quark", "cloud_share");
    }
    if u.contains("123pan.com/s/")
        || u.contains("123pan.cn/s/")
        || u.contains("123684.com/s/")
        || u.contains("123865.com/s/")
        || u.contains("123912.com/s/")
    {
        return ("123", "cloud_share");
    }
    if u.contains("alipan.com/s/") || u.contains("aliyundrive.com/s/") {
        return ("aliyun", "cloud_share");
    }
    if u.contains("pan.baidu.com/s/") {
        return ("baidu", "cloud_share");
    }
    if u.contains("drive.uc.cn/s/") {
        return ("uc", "cloud_share");
    }
    if u.contains("pan.xunlei.com/s/") {
        return ("xunlei", "cloud_share");
    }
    if u.contains("cloud.189.cn/") {
        return ("189", "cloud_share");
    }
    if u.contains("caiyun.139.com/") {
        return ("139", "cloud_share");
    }
    if u.contains("mypikpak.com/s/") {
        return ("pikpak", "cloud_share");
    }
    ("", "")
}

fn normalize_provider(raw: &str) -> String {
    match raw.trim().to_ascii_lowercase().as_str() {
        "115" | "115pan" | "115cdn" => "115".into(),
        "quark" | "夸克" => "quark".into(),
        "123" | "123pan" => "123".into(),
        "aliyun" | "alipan" | "aliyundrive" | "阿里" => "aliyun".into(),
        "baidu" | "百度" => "baidu".into(),
        "uc" => "uc".into(),
        "xunlei" | "迅雷" => "xunlei".into(),
        "189" | "tianyi" | "天翼" => "189".into(),
        "139" | "移动" => "139".into(),
        "pikpak" => "pikpak".into(),
        "magnet" => "magnet".into(),
        "ed2k" => "ed2k".into(),
        other => other.to_owned(),
    }
}

fn unescape_html(s: &str) -> String {
    s.replace("&amp;", "&")
        .replace("&lt;", "<")
        .replace("&gt;", ">")
        .replace("&quot;", "\"")
        .replace("&#39;", "'")
        .replace("&apos;", "'")
        .replace("&nbsp;", " ")
}

fn html_to_plain_lines(html: &str) -> String {
    let with_nl = re_br_tag().replace_all(html, "\n");
    let stripped = re_html_tags().replace_all(&with_nl, "");
    unescape_html(&stripped)
}

/// Extract per-URL receive code using a 64-char proximity window up to newline after the URL,
/// stripping archive/unzip passwords (`解压密码` etc.) and avoiding cross-contamination on multi-URL posts.
pub fn extract_proximity_receive_code(raw_url: &str, text: &str) -> String {
    if let Some(c) = re_pwd_param().captures(raw_url) {
        return c[1].to_owned();
    }
    if let Some(c) = re_pwd_fragment().captures(raw_url) {
        return c[1].to_owned();
    }
    let sanitized = re_archive_pwd().replace_all(text, " ");
    let multi_url = re_plain_url().find_iter(&sanitized).count() > 1;

    if let Some(idx) = sanitized.find(raw_url) {
        let after = &sanitized[idx + raw_url.len()..];
        let line_slice = after.split('\n').next().unwrap_or(after);
        let window: String = line_slice.chars().take(64).collect();
        if let Some(c) = re_pwd_label().captures(&window) {
            return c[1].to_owned();
        }
    }

    if multi_url {
        return String::new();
    }
    re_pwd_label()
        .captures(&sanitized)
        .map(|c| c[1].to_owned())
        .unwrap_or_default()
}

/// Extract 10+ cloud share links, magnet URIs, and ed2k links (with proximity passwords)
/// from Telegram message text or HTML (backwards-compatible export).
pub fn extract_cloud_and_magnet_links(text: &str) -> Vec<(String, String)> {
    let mut seen = HashSet::new();
    let mut urls = Vec::new();
    let mut add_url = |raw: &str| {
        let cleaned = unescape_html(raw.trim())
            .trim_end_matches(['.', ',', ';', ')', '>', ']', '】', '）'])
            .to_owned();
        if !cleaned.is_empty() && seen.insert(cleaned.clone()) {
            urls.push(cleaned);
        }
    };

    for caps in re_href().captures_iter(text) {
        add_url(&caps[1]);
    }
    let plain = html_to_plain_lines(text);
    for m in re_plain_url().find_iter(&plain) {
        add_url(m.as_str());
    }

    let mut out = Vec::new();
    for u in urls {
        let (provider, _) = classify_tg_link(&u);
        if provider.is_empty() {
            continue;
        }
        let pwd = if provider == "magnet" || provider == "ed2k" {
            String::new()
        } else {
            extract_proximity_receive_code(&u, &plain)
        };
        out.push((u, pwd));
    }
    out
}

/// Parsed page from `https://t.me/s/{channel}`.
#[derive(Debug, Clone, Default)]
pub struct TgChannelPage {
    pub items: Vec<SourceItem>,
    pub message_blocks: usize,
    pub min_msg_id: i64,
    pub max_msg_id: i64,
    pub next_before_id: i64,
}

fn extract_title_and_subtitle(plain: &str) -> (String, String) {
    let mut clean = Vec::new();
    for line in plain.lines() {
        let mut t = line.trim();
        if t.is_empty() {
            continue;
        }
        let low = t.to_ascii_lowercase();
        if low.starts_with("http://")
            || low.starts_with("https://")
            || low.starts_with("magnet:?")
            || low.starts_with("ed2k://")
        {
            continue;
        }
        for prefix in ["名称：", "名称:", "片名：", "片名:", "标题：", "标题:"] {
            if let Some(rest) = t.strip_prefix(prefix) {
                t = rest.trim();
            }
        }
        if !t.is_empty() {
            clean.push(t.to_owned());
        }
    }
    if clean.is_empty() {
        return (String::new(), String::new());
    }
    let title = clean[0].clone();
    if clean.len() == 1 {
        return (title, String::new());
    }
    let sub: String = clean[1..clean.len().min(3)]
        .join(" | ")
        .chars()
        .take(220)
        .collect();
    (title, sub)
}

fn tg_hash_key(channel: &str, post_id: &str, provider: &str, url: &str) -> String {
    let mut h = Sha256::new();
    for part in [channel, post_id, provider, url] {
        h.update(part.trim().as_bytes());
        h.update([0u8]);
    }
    hex::encode(&h.finalize()[..12])
}

/// Parse a full Telegram public channel HTML page (`t.me/s/{channel}`) extracting messages,
/// 10+ cloud links (`href` + plain text), proximity passwords, TMDB/IMDb/Douban IDs, timestamps,
/// and pagination `next_before_id`.
pub fn parse_tg_channel_html_page(channel: &str, doc: &str) -> TgChannelPage {
    let chunks: Vec<&str> = re_msg_wrap().split(doc).collect();
    if chunks.len() <= 1 {
        return TgChannelPage::default();
    }
    let message_blocks = chunks.len() - 1;
    let mut out = Vec::new();
    let mut min_msg_id: i64 = 0;
    let mut max_msg_id: i64 = 0;

    for chunk in &chunks[1..] {
        let post_id = re_data_post()
            .captures(chunk)
            .map(|c| c[1].trim().to_owned())
            .unwrap_or_default();
        if !post_id.is_empty() {
            let mid = extract_msg_id_from_detail_url(&format!("/{post_id}"));
            if mid > 0 {
                if min_msg_id == 0 || mid < min_msg_id {
                    min_msg_id = mid;
                }
                if mid > max_msg_id {
                    max_msg_id = mid;
                }
            }
        }

        let published_at = re_time_attr()
            .captures(chunk)
            .and_then(|c| DateTime::parse_from_rfc3339(c[1].trim()).ok())
            .map(|dt| dt.timestamp())
            .unwrap_or(0);

        let text_html = re_msg_text()
            .captures(chunk)
            .map(|c| c[1].to_owned())
            .unwrap_or_default();
        if text_html.trim().is_empty() {
            continue;
        }

        let mut url_set = HashSet::new();
        let mut raw_urls = Vec::new();
        let mut add_url = |raw: &str| {
            let cleaned = unescape_html(raw.trim())
                .trim_end_matches(['.', ',', ';', ')', '>', ']', '】', '）'])
                .to_owned();
            if !cleaned.is_empty() && url_set.insert(cleaned.clone()) {
                raw_urls.push(cleaned);
            }
        };
        for caps in re_href().captures_iter(&text_html) {
            add_url(&caps[1]);
        }
        let plain_text = html_to_plain_lines(&text_html);
        for m in re_plain_url().find_iter(&plain_text) {
            add_url(m.as_str());
        }
        if raw_urls.is_empty() {
            continue;
        }

        let (title, sub) = extract_title_and_subtitle(&plain_text);
        if title.is_empty() {
            continue;
        }
        let imdb_id = re_imdb()
            .captures(&plain_text)
            .map(|c| c[1].trim().to_ascii_lowercase())
            .unwrap_or_default();
        let douban_id = re_douban()
            .captures(&plain_text)
            .map(|c| c[1].trim().to_owned())
            .unwrap_or_default();
        let tmdb_id = re_tmdb()
            .captures(&plain_text)
            .and_then(|c| c[1].trim().parse::<i64>().ok())
            .unwrap_or(0);
        let detail_url = if !post_id.is_empty() {
            format!("https://t.me/{post_id}")
        } else {
            String::new()
        };
        let subtitle = if sub.is_empty() {
            format!("tg:@{channel}")
        } else {
            format!("{sub} · tg:@{channel}")
        };

        for u in raw_urls {
            let (provider, source_kind) = classify_tg_link(&u);
            if provider.is_empty() {
                continue;
            }
            let receive_code = if provider == "magnet" || provider == "ed2k" {
                String::new()
            } else {
                extract_proximity_receive_code(&u, &plain_text)
            };
            let ext_id = tg_hash_key(channel, &post_id, provider, &u);
            let ed2k = if u.to_ascii_lowercase().starts_with("ed2k://") {
                u.clone()
            } else {
                String::new()
            };
            let info_hash = extract_magnet_info_hash(&u).unwrap_or_default();

            out.push(SourceItem {
                external_id: ext_id,
                source_kind: source_kind.into(),
                provider: provider.into(),
                title: title.clone(),
                subtitle: subtitle.clone(),
                detail_url: detail_url.clone(),
                download_url: u,
                receive_code,
                ed2k,
                info_hash,
                imdb_id: imdb_id.clone(),
                douban_id: douban_id.clone(),
                tmdb_id,
                published_at,
                ..Default::default()
            });
        }
    }

    let mut next_before_id: i64 = 0;
    let mut consider = |raw: &str| {
        if let Ok(n) = raw.trim().parse::<i64>()
            && n > 0
            && (next_before_id == 0 || n < next_before_id)
        {
            next_before_id = n;
        }
    };
    for c in re_data_before().captures_iter(doc) {
        consider(&c[1]);
    }
    for c in re_before_param().captures_iter(doc) {
        consider(&c[1]);
    }

    TgChannelPage {
        items: out,
        message_blocks,
        min_msg_id,
        max_msg_id,
        next_before_id,
    }
}

/// Backwards-compatible HTML candidate extractor returning `(title, url, receive_code)`.
pub fn extract_tg_html_candidates(
    html: &str,
    channel: &str,
    fallback_keyword: &str,
) -> Vec<(String, String, String)> {
    let page = parse_tg_channel_html_page(channel, html);
    if !page.items.is_empty() {
        let mut seen = HashSet::new();
        let mut out = Vec::new();
        for it in page.items {
            if seen.insert(it.download_url.clone()) {
                let truncated: String = it.title.chars().take(180).collect();
                out.push((
                    format!("{truncated} [@{channel}]"),
                    it.download_url,
                    it.receive_code,
                ));
            }
        }
        return out;
    }

    // Fallback when HTML lacks tgme_widget_message_wrap (minimal snippets)
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for (url, pwd) in extract_cloud_and_magnet_links(html) {
        if seen.insert(url.clone()) {
            out.push((format!("{fallback_keyword} [@{channel}]"), url, pwd));
        }
    }
    out
}

/// Configuration for a full-featured `TgChannelSource`.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct TgChannelConfig {
    pub id: String,
    #[serde(default)]
    pub channels: Vec<String>,
    /// Optional preset group: `"115_focus"` | `"multi_4k"` | `"all_recommended"`.
    #[serde(default)]
    pub channel_preset: String,
    /// Optional preview base URL (default `"https://t.me/s"`).
    #[serde(default)]
    pub base_url: String,
    /// Optional cloud provider whitelist (e.g. `["115", "quark"]`).
    #[serde(default)]
    pub cloud_types: Vec<String>,
    /// Number of `?before=` pages per channel on search (1–5, default 2).
    #[serde(default)]
    pub search_pages: usize,
    /// Concurrent channel fetches (1–10, default 4).
    #[serde(default)]
    pub concurrency: usize,
    /// Optional HTTP/SOCKS5 proxy URL (`"direct"` to force no proxy).
    #[serde(default)]
    pub proxy_url: String,
    #[serde(default)]
    pub insecure_tls: bool,
    #[serde(default)]
    pub timeout_sec: u64,
    /// Optional state directory for SQLite WAL + FTS5 local historical index.
    #[serde(default)]
    pub state_dir: Option<PathBuf>,
}

fn clean_channel_name(raw: &str) -> String {
    let mut p = raw.trim().trim_start_matches('@').to_owned();
    if let Some((_, after)) = p.split_once("t.me/") {
        let rest = after.strip_prefix("s/").unwrap_or(after);
        p = rest
            .split(['/', '?'])
            .next()
            .unwrap_or("")
            .to_owned();
    }
    p.trim_matches(['/', ' ']).to_owned()
}

/// Telegram public channel web scraper with concurrent fault-tolerant fetching,
/// `?before=` pagination, proxy, 10+ cloud link & proximity password extraction,
/// optional SQLite WAL + FTS5 historical index, and recent-feed ring buffer cache.
pub struct TgChannelSource {
    id: String,
    base_url: String,
    channels: Vec<String>,
    cloud_types: Vec<String>,
    search_pages: usize,
    concurrency: usize,
    http: reqwest::Client,
    history: Option<Arc<TgHistoryIndex>>,
    feed_ring: Arc<TgFeedRingBuffer>,
}

impl TgChannelSource {
    /// Backwards-compatible constructor.
    pub fn new(id: impl Into<String>, channels: Vec<String>) -> Self {
        let http = configure_http_client(
            20,
            None,
            false,
            Some("Mozilla/5.0 (compatible; Hexgate-Source-TG/0.5)"),
            false,
        )
        .unwrap_or_default();
        let cleaned = dedupe_channels(channels);
        Self {
            id: id.into(),
            base_url: "https://t.me/s".into(),
            channels: cleaned,
            cloud_types: Vec::new(),
            search_pages: DEFAULT_SEARCH_PAGES,
            concurrency: DEFAULT_CONCURRENCY,
            http,
            history: None,
            feed_ring: Arc::new(TgFeedRingBuffer::new(200)),
        }
    }

    /// Construct a full-featured `TgChannelSource` (synchronously, optionally attaching history via `with_history`).
    pub fn from_config(cfg: TgChannelConfig) -> Result<Self> {
        let mut raw_channels = cfg.channels;
        if !cfg.channel_preset.trim().is_empty() {
            let presets = preset_channel_groups();
            if let Some(list) = presets.get(cfg.channel_preset.trim().to_ascii_lowercase().as_str())
            {
                raw_channels.extend(list.iter().map(|s| (*s).to_owned()));
            }
        }
        let channels = dedupe_channels(raw_channels);
        if channels.is_empty() {
            return Err(HexError::InvalidInput(
                "请至少配置一个 Telegram 频道名称".into(),
            ));
        }
        let base_url = if cfg.base_url.trim().is_empty() {
            "https://t.me/s".into()
        } else {
            cfg.base_url.trim().trim_end_matches('/').to_owned()
        };
        let timeout = if cfg.timeout_sec == 0 {
            20
        } else {
            cfg.timeout_sec
        };
        let proxy = (!cfg.proxy_url.trim().is_empty()).then_some(cfg.proxy_url.as_str());
        let http = configure_http_client(
            timeout,
            proxy,
            cfg.insecure_tls,
            Some("Mozilla/5.0 (compatible; Hexgate-Source-TG/0.5)"),
            false,
        )?;
        let search_pages = if cfg.search_pages == 0 {
            DEFAULT_SEARCH_PAGES
        } else {
            cfg.search_pages.clamp(1, MAX_SEARCH_PAGES)
        };
        let concurrency = if cfg.concurrency == 0 {
            DEFAULT_CONCURRENCY
        } else {
            cfg.concurrency.clamp(1, MAX_CONCURRENCY)
        };
        let cloud_types = cfg
            .cloud_types
            .into_iter()
            .map(|p| normalize_provider(&p))
            .filter(|p| !p.is_empty())
            .collect();

        Ok(Self {
            id: if cfg.id.trim().is_empty() {
                "tg".into()
            } else {
                cfg.id.trim().to_owned()
            },
            base_url,
            channels,
            cloud_types,
            search_pages,
            concurrency,
            http,
            history: None,
            feed_ring: Arc::new(TgFeedRingBuffer::new(256)),
        })
    }

    /// Attach a local SQLite WAL + FTS5 `TgHistoryIndex` / `Arc<TgIndexStore>`.
    /// Accepts both owned `TgHistoryIndex` and `Arc<TgHistoryIndex>` (`Arc<TgIndexStore>`).
    pub fn with_history(mut self, history: impl Into<Arc<TgHistoryIndex>>) -> Self {
        self.history = Some(history.into());
        self
    }

    pub fn history(&self) -> Option<&TgHistoryIndex> {
        self.history.as_deref()
    }

    pub fn history_arc(&self) -> Option<Arc<TgHistoryIndex>> {
        self.history.clone()
    }

    pub fn feed_ring(&self) -> &TgFeedRingBuffer {
        &self.feed_ring
    }

    pub fn channels(&self) -> &[String] {
        &self.channels
    }

    async fn fetch_channel_page(
        http: &reqwest::Client,
        base_url: &str,
        channel: &str,
        query: &str,
        before_id: i64,
    ) -> Result<TgChannelPage> {
        let mut endpoint = format!("{}/{}", base_url, urlencoding::encode(channel));
        let mut qp = Vec::new();
        if !query.trim().is_empty() {
            qp.push(format!("q={}", urlencoding::encode(query.trim())));
        }
        if before_id > 0 {
            qp.push(format!("before={before_id}"));
        }
        if !qp.is_empty() {
            endpoint.push('?');
            endpoint.push_str(&qp.join("&"));
        }
        let resp = http
            .get(&endpoint)
            .header("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let status = resp.status().as_u16();
        if status >= 400 {
            return Err(HexError::upstream(format!("HTTP {status}")));
        }
        let html = resp
            .text()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        Ok(parse_tg_channel_html_page(channel, &html))
    }

    async fn fetch_channel_pages(
        http: &reqwest::Client,
        base_url: &str,
        channel: &str,
        query: &str,
        max_pages: usize,
    ) -> Result<(Vec<SourceItem>, usize, i64, i64)> {
        let pages = max_pages.clamp(1, MAX_SEARCH_PAGES);
        let mut seen = HashSet::new();
        let mut all = Vec::new();
        let mut total_blocks = 0usize;
        let mut min_id: i64 = 0;
        let mut max_id: i64 = 0;
        let mut before_id: i64 = 0;

        for page_idx in 0..pages {
            let res = Self::fetch_channel_page(http, base_url, channel, query, before_id).await;
            let page = match res {
                Ok(p) => p,
                Err(e) => {
                    if page_idx > 0 && !all.is_empty() {
                        break;
                    }
                    return Err(e);
                }
            };
            total_blocks += page.message_blocks;
            if page.min_msg_id > 0 && (min_id == 0 || page.min_msg_id < min_id) {
                min_id = page.min_msg_id;
            }
            if page.max_msg_id > max_id {
                max_id = page.max_msg_id;
            }
            for it in page.items {
                if seen.insert(it.external_id.clone()) {
                    all.push(it);
                }
            }
            if page.message_blocks == 0
                || page.next_before_id <= 0
                || (before_id > 0 && page.next_before_id >= before_id)
            {
                break;
            }
            before_id = page.next_before_id;
        }
        Ok((all, total_blocks, min_id, max_id))
    }

    /// Concurrently scrape all configured channels with fault tolerance:
    /// single-channel errors are collected as warnings and NEVER abort other channels!
    async fn collect_channels(
        &self,
        query: &str,
        since_unix: i64,
        limit: usize,
        max_pages: usize,
    ) -> Result<SourceItemsResponse> {
        let sem = Arc::new(Semaphore::new(self.concurrency.max(1)));
        let mut handles = Vec::with_capacity(self.channels.len());
        for ch in &self.channels {
            let sem_c = sem.clone();
            let http = self.http.clone();
            let base = self.base_url.clone();
            let ch_name = ch.clone();
            let q = query.to_owned();
            handles.push(tokio::spawn(async move {
                let _permit = sem_c.acquire().await;
                let res = Self::fetch_channel_pages(&http, &base, &ch_name, &q, max_pages).await;
                (ch_name, res)
            }));
        }

        let allowed: HashSet<String> = self
            .cloud_types
            .iter()
            .map(|p| normalize_provider(p))
            .filter(|p| !p.is_empty())
            .collect();

        let mut seen = HashSet::new();
        let mut out = Vec::new();
        let mut warnings = Vec::new();
        let mut failed_count = 0usize;

        for h in handles {
            let Ok((ch_name, res)) = h.await else {
                failed_count += 1;
                warnings.push("频道任务执行中止".into());
                continue;
            };
            match res {
                Err(e) => {
                    failed_count += 1;
                    warnings.push(format!("频道 @{ch_name} 拉取失败: {e}"));
                }
                Ok((items, _blocks, _min_id, max_id)) => {
                    if let Some(ref hist) = self.history
                        && !items.is_empty()
                    {
                        let _ = hist.upsert_items(&ch_name, &format!("@{ch_name}"), &items).await;
                        if query.trim().is_empty() && max_id > 0 {
                            let _ = hist
                                .update_cursor(&TgCursorUpdate {
                                    channel_key: ch_name.clone(),
                                    channel_label: format!("@{ch_name}"),
                                    newest_msg_id: max_id,
                                    ..Default::default()
                                })
                                .await;
                        }
                    }
                    for item in items {
                        if since_unix > 0
                            && item.published_at > 0
                            && item.published_at < since_unix
                        {
                            continue;
                        }
                        if !allowed.is_empty() && !allowed.contains(&item.provider) {
                            continue;
                        }
                        if seen.insert(item.external_id.clone()) {
                            out.push(item);
                        }
                    }
                }
            }
        }

        if out.is_empty() && failed_count == self.channels.len() && !self.channels.is_empty() {
            return Err(HexError::Network(format!(
                "所有 Telegram 频道拉取均失败: {}",
                warnings.join("; ")
            )));
        }

        out.sort_by_key(|a| std::cmp::Reverse(a.published_at));
        if query.trim().is_empty() && !out.is_empty() {
            self.feed_ring.push_items(&out);
        }
        if limit > 0 && out.len() > limit {
            out.truncate(limit);
        }
        Ok(SourceItemsResponse {
            items: out,
            warnings,
        })
    }

    /// Incrementally sync newest messages from all configured channels into the local FTS5 index.
    pub async fn sync_latest(&self, max_pages_per_channel: usize) -> Result<usize> {
        let Some(ref hist) = self.history else {
            return Err(HexError::Unsupported("未启用本地历史索引库".into()));
        };
        let pages = max_pages_per_channel.clamp(1, 10);
        let mut total_inserted = 0usize;
        for ch in &self.channels {
            let prev_newest = hist
                .get_cursor(ch)
                .await?
                .map(|c| c.newest_msg_id)
                .unwrap_or(0);
            let mut before_id = 0i64;
            let mut highest_seen = prev_newest;
            let mut scanned = 0i64;
            for _ in 0..pages {
                let Ok(page) =
                    Self::fetch_channel_page(&self.http, &self.base_url, ch, "", before_id).await
                else {
                    break;
                };
                scanned += page.message_blocks as i64;
                if page.max_msg_id > highest_seen {
                    highest_seen = page.max_msg_id;
                }
                if !page.items.is_empty() {
                    total_inserted += hist
                        .upsert_items(ch, &format!("@{ch}"), &page.items)
                        .await?;
                    self.feed_ring.push_items(&page.items);
                }
                if prev_newest > 0 && page.min_msg_id > 0 && page.min_msg_id <= prev_newest {
                    break;
                }
                if page.next_before_id <= 0 || (before_id > 0 && page.next_before_id >= before_id) {
                    break;
                }
                before_id = page.next_before_id;
            }
            let _ = hist
                .update_cursor(&TgCursorUpdate {
                    channel_key: ch.clone(),
                    channel_label: format!("@{ch}"),
                    newest_msg_id: highest_seen,
                    scanned_delta: scanned,
                    ..Default::default()
                })
                .await;
        }
        Ok(total_inserted)
    }

    /// Backfill older messages from one channel using its saved `oldest_msg_id` cursor.
    pub async fn backfill_channel(&self, channel: &str, max_pages: usize) -> Result<usize> {
        let Some(ref hist) = self.history else {
            return Err(HexError::Unsupported("未启用本地历史索引库".into()));
        };
        let ch = clean_channel_name(channel);
        let mut before_id = hist
            .get_cursor(&ch)
            .await?
            .map(|c| c.oldest_msg_id)
            .unwrap_or(0);
        let mut inserted = 0usize;
        let mut scanned = 0i64;
        let mut exhausted = false;

        for _ in 0..max_pages.clamp(1, 200) {
            let page = Self::fetch_channel_page(&self.http, &self.base_url, &ch, "", before_id).await?;
            scanned += page.message_blocks as i64;
            if !page.items.is_empty() {
                inserted += hist
                    .upsert_items(&ch, &format!("@{ch}"), &page.items)
                    .await?;
            }
            if page.min_msg_id > 0 {
                before_id = page.min_msg_id;
            }
            if page.message_blocks == 0 || page.next_before_id <= 0 {
                exhausted = true;
                break;
            }
            before_id = page.next_before_id;
        }
        hist.update_cursor(&TgCursorUpdate {
            channel_key: ch.clone(),
            channel_label: format!("@{ch}"),
            oldest_msg_id: before_id,
            scanned_delta: scanned,
            exhausted,
            mark_backfill_run: true,
            clear_error: true,
            ..Default::default()
        })
        .await?;
        Ok(inserted)
    }

    // ---- 7 Go TG Plugin Actions Helpers ----

    /// Action 1 (`sync_latest`): Incrementally sync all configured public channels into FTS5.
    pub async fn sync_public_channels(&self, max_pages_per_channel: usize) -> Result<SourceActionResponse> {
        let Some(ref hist) = self.history else {
            return Err(HexError::Unsupported(
                "当前实例未启用本地历史索引库，无法同步公开频道".into(),
            ));
        };
        let pages = if max_pages_per_channel == 0 {
            2
        } else {
            max_pages_per_channel.clamp(1, 10)
        };
        let inserted = self.sync_latest(pages).await?;
        let stats = hist.stats().await?;
        Ok(SourceActionResponse {
            ok: true,
            message: format!(
                "增量同步完成：检查 {} 个公开频道，新增 {} 条资源（历史库总计 {} 条）",
                self.channels.len(),
                inserted,
                stats.total_items
            ),
            data: serde_json::json!({
                "channels_checked": self.channels.len(),
                "new_items": inserted,
                "max_pages": pages,
                "mtproto_available": false,
                "stats": stats,
            }),
        })
    }

    /// Action 2 (`search_history`): Query local SQLite FTS5 history index directly.
    pub async fn search_history(&self, query: &str, limit: usize) -> Result<Vec<SourceItem>> {
        self.search_history_with_options(&TgHistorySearchOptions {
            query: query.to_owned(),
            providers: self.cloud_types.clone(),
            channel_keys: self.channels.clone(),
            include_all_channels: false,
            limit: if limit == 0 { 40 } else { limit },
            ..Default::default()
        })
        .await
    }

    /// Query local SQLite FTS5 history index with full filter options.
    pub async fn search_history_with_options(
        &self,
        opts: &TgHistorySearchOptions,
    ) -> Result<Vec<SourceItem>> {
        let Some(ref hist) = self.history else {
            return Err(HexError::Unsupported("当前实例未启用本地历史索引库".into()));
        };
        hist.search(opts).await
    }

    /// Action 3 (`history_status` / `index_stats`): Return SQLite FTS5 index statistics.
    pub async fn index_stats(&self) -> Result<TgHistoryStats> {
        let Some(ref hist) = self.history else {
            return Err(HexError::Unsupported("当前实例未启用本地历史索引库".into()));
        };
        hist.stats().await
    }

    /// Action 4 (`rebuild_fts`): Rebuild SQLite FTS5 trigram index inside `BEGIN IMMEDIATE`.
    pub async fn rebuild_fts(&self) -> Result<usize> {
        let Some(ref hist) = self.history else {
            return Err(HexError::Unsupported("当前实例未启用本地历史索引库".into()));
        };
        hist.rebuild_fts().await
    }

    /// Action 5 (`clear_history`): Clear history records for configured channels (or all when `clear_all=true`).
    pub async fn clear_history(&self, clear_all: bool) -> Result<u64> {
        let Some(ref hist) = self.history else {
            return Ok(0);
        };
        if clear_all {
            hist.clear().await
        } else {
            hist.clear_channels(&self.channels).await
        }
    }

    /// Action 6 (`list_channels`): List configured public channels and clearly report that
    /// MTProto private-channel discovery is unavailable in public web-preview mode.
    pub fn list_configured_channels(&self) -> SourceActionResponse {
        let channels: Vec<serde_json::Value> = self
            .channels
            .iter()
            .map(|ch| {
                serde_json::json!({
                    "username": ch,
                    "label": format!("@{ch}"),
                    "url": format!("{}/{}", self.base_url, ch),
                    "mode": "public_web",
                })
            })
            .collect();
        SourceActionResponse {
            ok: true,
            message: format!(
                "已配置 {} 个公开频道（MTProto 私有频道拉取当前不可用，仅支持公开频道网页预览抓取）",
                channels.len()
            ),
            data: serde_json::json!({
                "channels": channels,
                "count": channels.len(),
                "mtproto_available": false,
                "mtproto_reason": "当前 Rust TG 源仅支持公开频道网页预览与本地 FTS5 索引，未启用 MTProto 私有频道会话",
            }),
        }
    }

    /// Action 7 (`status` / `realtime_status`): Return full TG source, FTS5 index, and
    /// MTProto availability status snapshot.
    pub async fn status_snapshot(&self) -> Result<SourceActionResponse> {
        let stats = match self.history {
            Some(ref hist) => Some(hist.stats().await?),
            None => None,
        };
        let history_enabled = stats.is_some();
        let total_items = stats.as_ref().map(|s| s.total_items).unwrap_or(0);
        let msg = if history_enabled {
            format!(
                "公开频道源就绪（{} 个频道 · 本地 FTS5 索引 {} 条 · 环形缓存 {} 条）；MTProto 实时监听/私有频道不可用",
                self.channels.len(),
                total_items,
                self.feed_ring.len()
            )
        } else {
            format!(
                "公开频道源就绪（{} 个频道 · 未启用本地 FTS5 索引 · 环形缓存 {} 条）；MTProto 实时监听/私有频道不可用",
                self.channels.len(),
                self.feed_ring.len()
            )
        };
        Ok(SourceActionResponse {
            ok: true,
            message: msg,
            data: serde_json::json!({
                "mode": "public_web",
                "configured_channels": self.channels.len(),
                "channels": self.channels,
                "history_enabled": history_enabled,
                "fts_enabled": self.history.as_ref().is_some_and(|h| h.fts_enabled()),
                "feed_ring_count": self.feed_ring.len(),
                "mtproto_available": false,
                "realtime": {
                    "enabled": false,
                    "state": "unavailable",
                    "reason": "MTProto 私有频道与秒级实时监听当前不可用（需 MTProto 登录会话）",
                },
                "stats": stats,
            }),
        })
    }

    /// Unified dispatcher for all Go TG plugin actions (`sync_latest`, `search_history`,
    /// `history_status`/`index_stats`, `rebuild_fts`, `clear_history`, `list_channels`,
    /// `status`/`realtime_status`, `start_backfill`/`backfill_history`, `stop_backfill`).
    pub async fn execute_action(
        &self,
        action_id: &str,
        params: &serde_json::Value,
    ) -> Result<SourceActionResponse> {
        let act = action_id.trim().to_ascii_lowercase();
        match act.as_str() {
            "sync_latest" => {
                let max_pages = params
                    .get("max_pages")
                    .and_then(serde_json::Value::as_u64)
                    .unwrap_or(2) as usize;
                self.sync_public_channels(max_pages).await
            }
            "search_history" => {
                let query = params
                    .get("query")
                    .or_else(|| params.get("keyword"))
                    .and_then(serde_json::Value::as_str)
                    .unwrap_or("");
                let limit = params
                    .get("limit")
                    .and_then(serde_json::Value::as_u64)
                    .unwrap_or(40) as usize;
                let include_all = params
                    .get("all")
                    .and_then(serde_json::Value::as_bool)
                    .unwrap_or(false);
                let items = self
                    .search_history_with_options(&TgHistorySearchOptions {
                        query: query.to_owned(),
                        tmdb_id: params
                            .get("tmdb_id")
                            .and_then(serde_json::Value::as_i64)
                            .unwrap_or(0),
                        imdb_id: params
                            .get("imdb_id")
                            .and_then(serde_json::Value::as_str)
                            .unwrap_or("")
                            .to_owned(),
                        douban_id: params
                            .get("douban_id")
                            .and_then(serde_json::Value::as_str)
                            .unwrap_or("")
                            .to_owned(),
                        providers: self.cloud_types.clone(),
                        channel_keys: self.channels.clone(),
                        include_all_channels: include_all,
                        limit,
                    })
                    .await?;
                Ok(SourceActionResponse {
                    ok: true,
                    message: format!("本地历史库命中 {} 条资源", items.len()),
                    data: serde_json::json!({ "count": items.len(), "items": items }),
                })
            }
            "history_status" | "index_stats" => {
                if let Some(ref hist) = self.history {
                    let stats = hist.stats().await?;
                    Ok(SourceActionResponse {
                        ok: true,
                        message: format!(
                            "本地历史库共 {} 条资源（{} 个频道，FTS5={}）",
                            stats.total_items, stats.total_channels, stats.fts_enabled
                        ),
                        data: serde_json::json!({
                            "enabled": true,
                            "configured_channels": self.channels.len(),
                            "mtproto_available": false,
                            "stats": stats,
                        }),
                    })
                } else {
                    Ok(SourceActionResponse {
                        ok: true,
                        message: "当前实例未启用本地历史索引库".into(),
                        data: serde_json::json!({
                            "enabled": false,
                            "configured_channels": self.channels.len(),
                            "mtproto_available": false,
                        }),
                    })
                }
            }
            "rebuild_fts" => {
                let total = self.rebuild_fts().await?;
                Ok(SourceActionResponse {
                    ok: true,
                    message: format!("已重建 FTS5 索引（共 {total} 条记录）"),
                    data: serde_json::json!({ "rebuilt_items": total }),
                })
            }
            "clear_history" => {
                let all = params
                    .get("all")
                    .and_then(serde_json::Value::as_bool)
                    .unwrap_or(false);
                let removed = self.clear_history(all).await?;
                Ok(SourceActionResponse {
                    ok: true,
                    message: format!("已清空 {removed} 条本地历史索引记录并重置游标"),
                    data: serde_json::json!({ "removed": removed, "all": all }),
                })
            }
            "list_channels" => Ok(self.list_configured_channels()),
            "status" | "realtime_status" => self.status_snapshot().await,
            "start_backfill" | "backfill_history" => {
                if self.history.is_none() {
                    return Err(HexError::Unsupported("当前实例未启用本地历史索引库".into()));
                }
                let max_pages = params
                    .get("max_pages")
                    .and_then(serde_json::Value::as_u64)
                    .unwrap_or(5) as usize;
                let reset = params
                    .get("reset")
                    .and_then(serde_json::Value::as_bool)
                    .unwrap_or(false);
                if reset
                    && let Some(ref hist) = self.history
                {
                    hist.reset_cursors().await?;
                }
                let mut total_inserted = 0usize;
                let mut warnings = Vec::new();
                for ch in &self.channels {
                    match self.backfill_channel(ch, max_pages).await {
                        Ok(n) => total_inserted += n,
                        Err(e) => warnings.push(format!("@{ch}: {e}")),
                    }
                }
                Ok(SourceActionResponse {
                    ok: true,
                    message: format!(
                        "公开频道历史回溯完成：扫描 {} 个频道（每频道最多 {} 页），新增 {} 条",
                        self.channels.len(),
                        max_pages,
                        total_inserted
                    ),
                    data: serde_json::json!({
                        "channels": self.channels.len(),
                        "max_pages": max_pages,
                        "inserted": total_inserted,
                        "warnings": warnings,
                        "mtproto_available": false,
                    }),
                })
            }
            "stop_backfill" => Ok(SourceActionResponse {
                ok: true,
                message: "当前没有正在运行的后台回溯任务".into(),
                data: serde_json::json!({ "stopped": false, "mtproto_available": false }),
            }),
            other => Err(HexError::InvalidInput(format!(
                "unsupported TG action: {other}"
            ))),
        }
    }
}

fn dedupe_channels(raw: Vec<String>) -> Vec<String> {
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for ch in raw {
        let cleaned = clean_channel_name(&ch);
        if !cleaned.is_empty() && seen.insert(cleaned.to_ascii_lowercase()) {
            out.push(cleaned);
        }
    }
    out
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
        let resp = self.search_rich(query).await?;
        Ok(resp
            .items
            .into_iter()
            .map(|it| CandidateInput {
                fingerprint: make_fingerprint("tg", &it.download_url),
                source_kind: "tg".into(),
                title: it.title,
                download_url: it.download_url,
                receive_code: it.receive_code,
                size_bytes: it.size_bytes,
                seeders: None,
                hit_and_run: None,
                download_factor: None,
            })
            .collect())
    }

    async fn search_rich(&self, query: &SearchQuery) -> Result<SourceItemsResponse> {
        let limit = 40usize;
        let variants = build_query_variants(&query.keyword);
        let primary_q = variants
            .first()
            .cloned()
            .unwrap_or_else(|| query.keyword.trim().to_owned());

        let mut merged: HashMap<String, (SourceItem, i32)> = HashMap::new();
        let mut local_hits = 0usize;

        // 1. Local FTS5 index first (millisecond latency)
        if let Some(ref hist) = self.history {
            let hist_opts = TgHistorySearchOptions {
                query: query.keyword.clone(),
                tmdb_id: query.tmdb_id.unwrap_or(0),
                imdb_id: query.imdb_id.clone().unwrap_or_default(),
                douban_id: String::new(),
                providers: self.cloud_types.clone(),
                channel_keys: self.channels.clone(),
                include_all_channels: false,
                limit: limit * 2,
            };
            if let Ok(hist_items) = hist.search(&hist_opts).await {
                for it in hist_items {
                    merged.insert(it.external_id.clone(), (it, 30));
                    local_hits += 1;
                }
            }
        }

        // 2. Concurrent paginated online channel fetch (fault-tolerant!)
        let mut warnings = Vec::new();
        let online_res = self
            .collect_channels(&primary_q, 0, limit * 2, self.search_pages)
            .await;
        match online_res {
            Ok(resp) => {
                warnings.extend(resp.warnings);
                let norm_kw = normalize_search_text(&primary_q);
                for it in resp.items {
                    let boost = if !norm_kw.is_empty()
                        && normalize_search_text(&it.title).contains(&norm_kw)
                    {
                        60
                    } else {
                        20
                    };
                    let replace = merged
                        .get(&it.external_id)
                        .is_none_or(|(_, sc)| boost > *sc);
                    if replace {
                        merged.insert(it.external_id.clone(), (it, boost));
                    }
                }
            }
            Err(e) => {
                if local_hits == 0 {
                    return Err(e);
                }
                warnings.push(e.to_string());
            }
        }

        let mut ranked: Vec<(SourceItem, i32)> = merged.into_values().collect();
        ranked.sort_by(|a, b| {
            b.1.cmp(&a.1)
                .then_with(|| b.0.published_at.cmp(&a.0.published_at))
        });
        // Secondary deduplication by normalized download_url so live + historical hits pointing
        // to the same share URL never appear twice even if external_ids differ.
        let mut seen_urls = HashSet::new();
        let mut deduped = Vec::with_capacity(ranked.len().min(limit));
        for (it, _) in ranked {
            let url_key = it.download_url.trim().to_ascii_lowercase();
            if url_key.is_empty() || seen_urls.insert(url_key) {
                deduped.push(it);
                if deduped.len() >= limit {
                    break;
                }
            }
        }
        Ok(SourceItemsResponse {
            items: deduped,
            warnings,
        })
    }

    async fn fetch_feed(&self, since_unix: i64, limit: usize) -> Result<SourceItemsResponse> {
        let cap = if limit == 0 { 60 } else { limit };
        let cached = self.feed_ring.recent(&self.cloud_types, since_unix, cap);
        match self.collect_channels("", since_unix, cap, 1).await {
            Ok(mut res) => {
                if !cached.is_empty() {
                    let mut seen: HashSet<String> =
                        res.items.iter().map(|i| i.external_id.clone()).collect();
                    for it in cached {
                        if seen.insert(it.external_id.clone()) {
                            res.items.push(it);
                        }
                    }
                    res.items.sort_by_key(|a| std::cmp::Reverse(a.published_at));
                    res.items.truncate(cap);
                }
                Ok(res)
            }
            Err(e) => {
                if !cached.is_empty() {
                    Ok(SourceItemsResponse {
                        items: cached,
                        warnings: vec![format!("频道拉取失败（返回环形缓存）: {e}")],
                    })
                } else {
                    Err(e)
                }
            }
        }
    }

    async fn diagnose(&self) -> Result<SourceDiagnoseResult> {
        let start = Instant::now();
        let probe_channels: Vec<String> = self.channels.iter().take(8).cloned().collect();
        let mut checks = Vec::new();
        let mut ok_count = 0usize;
        let mut total_samples = 0usize;

        for ch in &probe_channels {
            match Self::fetch_channel_page(&self.http, &self.base_url, ch, "", 0).await {
                Ok(page) if page.message_blocks > 0 => {
                    ok_count += 1;
                    total_samples += page.items.len();
                    checks.push(DiagnoseCheck {
                        name: format!("@{ch}"),
                        ok: true,
                        message: format!(
                            "解析到 {} 条网盘资源（{} 条消息）",
                            page.items.len(),
                            page.message_blocks
                        ),
                    });
                }
                Ok(_) => {
                    checks.push(DiagnoseCheck {
                        name: format!("@{ch}"),
                        ok: false,
                        message: "未检测到公开预览消息".into(),
                    });
                }
                Err(e) => {
                    checks.push(DiagnoseCheck {
                        name: format!("@{ch}"),
                        ok: false,
                        message: e.to_string(),
                    });
                }
            }
        }
        let latency_ms = start.elapsed().as_millis() as i64;
        Ok(SourceDiagnoseResult {
            ok: ok_count > 0,
            latency_ms,
            sample_count: total_samples,
            message: if ok_count > 0 {
                format!(
                    "{}/{} 个探测频道连通正常，解析 {} 条资源",
                    ok_count,
                    checks.len(),
                    total_samples
                )
            } else {
                "所有探测频道均访问失败或无可见消息".into()
            },
            checks,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpListener;

    #[test]
    fn extracts_ten_plus_cloud_links_and_proximity_passwords_without_archive_pwd() {
        let msg = r#"
        片名：三体 2023 4K TMDB:123456 tt12345678 douban.com/subject/26647087
        解压密码：9999
        115网盘：https://115cdn.com/s/sw3aaa 提取码: ab12
        夸克：https://pan.quark.cn/s/q111 密码: qk88
        123云盘：https://www.123865.com/s/p123#z9x8
        阿里云盘：https://www.alipan.com/s/ali123
        百度：https://pan.baidu.com/s/bd123?pwd=bd99
        UC：https://drive.uc.cn/s/uc123
        迅雷：https://pan.xunlei.com/s/xl123
        天翼：https://cloud.189.cn/t/ty123
        移动：https://caiyun.139.com/m/i?123
        PikPak：https://mypikpak.com/s/pk123
        磁力：magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567
        电驴：ed2k://|file|ThreeBody.S01E01.mkv|123456789|ABCDEF0123456789ABCDEF0123456789|
        "#;
        let links = extract_cloud_and_magnet_links(msg);
        assert_eq!(links.len(), 12);
        assert_eq!(links[0].1, "ab12"); // 115 proximity pwd, NOT archive pwd 9999!
        assert_eq!(links[1].1, "qk88"); // quark proximity pwd, no cross-contamination!
        assert_eq!(links[2].1, "z9x8"); // 123 fragment pwd
        assert_eq!(links[3].1, "");     // aliyun has no pwd -> must NOT grab 9999 or ab12!
        assert_eq!(links[4].1, "bd99"); // baidu query pwd
        assert!(links[11].0.starts_with("ed2k://|file|")); // ed2k without trailing slash!
    }

    #[test]
    fn parses_tg_html_page_metadata_ids_time_and_pagination() {
        let html = r#"
        <a class="tme_messages_more" data-before="1040" href="/s/pan115?before=1040">Older</a>
        <div class="tgme_widget_message_wrap">
          <div class="tgme_widget_message" data-post="pan115/1045">
            <div class="tgme_widget_message_text">
              名称：Severance S02E03 2160p HDR<br/>
              TMDB: 95396 tt11280740<br/>
              <a href="https://115cdn.com/s/sw3ep03?password=ab12">点我转存</a>
            </div>
            <time datetime="2025-02-01T10:00:00+00:00"></time>
          </div>
        </div>"#;
        let page = parse_tg_channel_html_page("pan115", html);
        assert_eq!(page.message_blocks, 1);
        assert_eq!(page.next_before_id, 1040);
        assert_eq!(page.min_msg_id, 1045);
        assert_eq!(page.items.len(), 1);
        assert_eq!(page.items[0].tmdb_id, 95396);
        assert_eq!(page.items[0].imdb_id, "tt11280740");
        assert_eq!(page.items[0].receive_code, "ab12");
        assert!(page.items[0].published_at > 0);
    }

    #[tokio::test]
    async fn single_channel_failure_does_not_abort_other_channels() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();

        tokio::spawn(async move {
            for _ in 0..4 {
                let Ok((mut sock, _)) = listener.accept().await else {
                    break;
                };
                let mut buf = vec![0u8; 2048];
                let n = sock.read(&mut buf).await.unwrap_or(0);
                let req = String::from_utf8_lossy(&buf[..n]).to_string();
                let path = req
                    .lines()
                    .next()
                    .and_then(|l| l.split_whitespace().nth(1))
                    .unwrap_or("");
                if path.contains("badchan") {
                    let resp = "HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
                    let _ = sock.write_all(resp.as_bytes()).await;
                } else {
                    let body = r#"<div class="tgme_widget_message_wrap"><div data-post="goodchan/10"><div class="tgme_widget_message_text">Good Movie 4K<br/>https://115cdn.com/s/sw3good?password=1234</div></div></div>"#;
                    let resp = format!(
                        "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                        body.len(),
                        body
                    );
                    let _ = sock.write_all(resp.as_bytes()).await;
                }
            }
        });

        let src = TgChannelSource::from_config(TgChannelConfig {
            id: "tg-test".into(),
            base_url: format!("http://{addr}"),
            channels: vec!["badchan".into(), "goodchan".into()],
            search_pages: 1,
            concurrency: 2,
            ..Default::default()
        })
        .unwrap();

        let res = src
            .search_rich(&SearchQuery {
                keyword: "Good".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(res.items.len(), 1);
        assert_eq!(res.items[0].provider, "115");
        assert!(!res.warnings.is_empty());
    }

    #[tokio::test]
    async fn with_arc_history_indexes_merges_dedups_and_supports_all_seven_actions() {
        use crate::tg_index::TgIndexStore;

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();

        tokio::spawn(async move {
            for _ in 0..8 {
                let Ok((mut sock, _)) = listener.accept().await else {
                    break;
                };
                let mut buf = vec![0u8; 2048];
                let _ = sock.read(&mut buf).await;
                let body = r#"
                <div class="tgme_widget_message_wrap">
                  <div data-post="pan115/200">
                    <div class="tgme_widget_message_text">
                      沙丘2 4K REMUX 直播新资源<br/>
                      https://115cdn.com/s/sw3live?password=aaaa
                    </div>
                    <time datetime="2025-03-01T10:00:00+00:00"></time>
                  </div>
                </div>
                <div class="tgme_widget_message_wrap">
                  <div data-post="pan115/199">
                    <div class="tgme_widget_message_text">
                      沙丘2 4K 同链去重测试<br/>
                      https://115cdn.com/s/sw3dup?password=bbbb
                    </div>
                    <time datetime="2025-02-28T10:00:00+00:00"></time>
                  </div>
                </div>"#;
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                    body.len(),
                    body
                );
                let _ = sock.write_all(resp.as_bytes()).await;
            }
        });

        let store = Arc::new(TgIndexStore::open_in_memory().await.unwrap());
        // Pre-seed two historical items: one unique historical hit, one sharing URL with live post!
        store
            .upsert_items(
                "pan115",
                "@pan115",
                &[
                    SourceItem {
                        external_id: "hist-old-only".into(),
                        source_kind: "cloud_share".into(),
                        provider: "115".into(),
                        title: "沙丘2 历史索引旧资源 4K".into(),
                        download_url: "https://115cdn.com/s/sw3histonly".into(),
                        published_at: 1_730_000_000,
                        ..Default::default()
                    },
                    SourceItem {
                        external_id: "hist-dup-different-ext-id".into(),
                        source_kind: "cloud_share".into(),
                        provider: "115".into(),
                        title: "沙丘2 历史同链".into(),
                        download_url: "https://115cdn.com/s/sw3dup?password=bbbb".into(),
                        published_at: 1_730_000_100,
                        ..Default::default()
                    },
                ],
            )
            .await
            .unwrap();

        let src = TgChannelSource::from_config(TgChannelConfig {
            id: "tg-hist".into(),
            base_url: format!("http://{addr}"),
            channels: vec!["pan115".into()],
            search_pages: 1,
            concurrency: 2,
            ..Default::default()
        })
        .unwrap()
        .with_history(store.clone());

        // Search merges live + historical AND deduplicates shared URL (`sw3dup`) AND indexes live!
        let hits = src
            .search(&SearchQuery {
                keyword: "沙丘2".into(),
                ..Default::default()
            })
            .await
            .unwrap();
        assert_eq!(hits.len(), 3); // sw3live + sw3dup (deduped!) + sw3histonly
        let urls: Vec<&str> = hits.iter().map(|c| c.download_url.as_str()).collect();
        assert!(urls.contains(&"https://115cdn.com/s/sw3live?password=aaaa"));
        assert!(urls.contains(&"https://115cdn.com/s/sw3dup?password=bbbb"));
        assert!(urls.contains(&"https://115cdn.com/s/sw3histonly"));

        // Verify all 7 Go TG plugin actions work cleanly & report mtproto_available=false:
        // 1. sync_latest
        let sync_res = src
            .execute_action("sync_latest", &serde_json::json!({ "max_pages": 1 }))
            .await
            .unwrap();
        assert!(sync_res.ok);

        // 2. search_history
        let sh_res = src
            .execute_action("search_history", &serde_json::json!({ "query": "沙丘2", "limit": 10 }))
            .await
            .unwrap();
        assert!(sh_res.ok);
        assert!(sh_res.data["count"].as_u64().unwrap_or(0) >= 3);

        // 3. history_status / index_stats
        let st_res = src
            .execute_action("history_status", &serde_json::json!({}))
            .await
            .unwrap();
        assert!(st_res.ok);
        assert_eq!(st_res.data["enabled"], true);
        assert_eq!(st_res.data["mtproto_available"], false);

        // 4. rebuild_fts
        let rb_res = src
            .execute_action("rebuild_fts", &serde_json::json!({}))
            .await
            .unwrap();
        assert!(rb_res.ok);
        assert!(rb_res.data["rebuilt_items"].as_u64().unwrap_or(0) >= 3);

        // 5. list_channels
        let lc_res = src
            .execute_action("list_channels", &serde_json::json!({}))
            .await
            .unwrap();
        assert!(lc_res.ok);
        assert_eq!(lc_res.data["count"], 1);
        assert_eq!(lc_res.data["mtproto_available"], false);

        // 6. status / realtime_status
        let rt_res = src
            .execute_action("realtime_status", &serde_json::json!({}))
            .await
            .unwrap();
        assert!(rt_res.ok);
        assert_eq!(rt_res.data["mtproto_available"], false);
        assert_eq!(rt_res.data["realtime"]["state"], "unavailable");

        // 7. clear_history
        let clr_res = src
            .execute_action("clear_history", &serde_json::json!({ "all": false }))
            .await
            .unwrap();
        assert!(clr_res.ok);
        assert!(clr_res.data["removed"].as_u64().unwrap_or(0) >= 3);
        assert_eq!(src.index_stats().await.unwrap().total_items, 0);
    }
}
