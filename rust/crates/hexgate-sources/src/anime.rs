use async_trait::async_trait;
use hexgate_core::{HexError, Result};
use hexgate_subscription::CandidateInput;
use quick_xml::events::Event;
use quick_xml::Reader;

use crate::{make_fingerprint, ResourceSource, SearchQuery};

/// Anime RSS / Mikan / DMHY / Nyaa feed source.
pub struct AnimeRssSource {
    id: String,
    search_url_template: String,
    http: reqwest::Client,
}

impl AnimeRssSource {
    /// `search_url_template` example: `"https://mikanani.me/RSS/Search?searchstr={query}"`
    pub fn new(id: impl Into<String>, search_url_template: impl Into<String>) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(20))
            .build()
            .unwrap_or_default();
        Self {
            id: id.into(),
            search_url_template: search_url_template.into(),
            http,
        }
    }
}

pub fn parse_rss_items(xml: &str, source_kind: &str) -> Result<Vec<CandidateInput>> {
    let mut reader = Reader::from_str(xml);
    reader.config_mut().trim_text(true);
    let mut out = Vec::new();
    let mut in_item = false;
    let mut cur_tag = String::new();
    let mut title = String::new();
    let mut link = String::new();
    let mut enclosure_url = String::new();
    let mut enclosure_len: i64 = 0;

    let mut buf = Vec::new();
    loop {
        match reader.read_event_into(&mut buf) {
            Ok(Event::Start(e)) => {
                let tag = String::from_utf8_lossy(e.name().as_ref()).to_ascii_lowercase();
                if tag == "item" {
                    in_item = true;
                    title.clear();
                    link.clear();
                    enclosure_url.clear();
                    enclosure_len = 0;
                } else if in_item {
                    if tag == "enclosure" {
                        for attr in e.attributes().flatten() {
                            let k = String::from_utf8_lossy(attr.key.as_ref());
                            let v = String::from_utf8_lossy(&attr.value);
                            if k == "url" {
                                enclosure_url = v.into_owned();
                            } else if k == "length" {
                                enclosure_len = v.parse::<i64>().unwrap_or(0);
                            }
                        }
                    }
                    cur_tag = tag;
                }
            }
            Ok(Event::Empty(e)) => {
                let tag = String::from_utf8_lossy(e.name().as_ref()).to_ascii_lowercase();
                if in_item && tag == "enclosure" {
                    for attr in e.attributes().flatten() {
                        let k = String::from_utf8_lossy(attr.key.as_ref());
                        let v = String::from_utf8_lossy(&attr.value);
                        if k == "url" {
                            enclosure_url = v.into_owned();
                        } else if k == "length" {
                            enclosure_len = v.parse::<i64>().unwrap_or(0);
                        }
                    }
                }
            }
            Ok(Event::Text(e)) => {
                if in_item {
                    let raw = e.decode().unwrap_or_default();
                    let txt = quick_xml::escape::unescape(&raw)
                        .map(|c| c.into_owned())
                        .unwrap_or_else(|_| raw.into_owned());
                    if cur_tag == "title" {
                        title.push_str(&txt);
                    } else if cur_tag == "link" {
                        link.push_str(&txt);
                    }
                }
            }
            Ok(Event::CData(e)) => {
                if in_item && cur_tag == "title" {
                    title.push_str(&String::from_utf8_lossy(&e));
                }
            }
            Ok(Event::End(e)) => {
                let tag = String::from_utf8_lossy(e.name().as_ref()).to_ascii_lowercase();
                if tag == "item" && in_item {
                    in_item = false;
                    let url = if !enclosure_url.is_empty() {
                        enclosure_url.clone()
                    } else {
                        link.clone()
                    };
                    if !url.is_empty() && !title.is_empty() {
                        out.push(CandidateInput {
                            fingerprint: make_fingerprint(source_kind, &url),
                            source_kind: source_kind.to_owned(),
                            title: title.trim().to_owned(),
                            download_url: url,
                            receive_code: String::new(),
                            size_bytes: enclosure_len,
                            seeders: None,
                            hit_and_run: None,
                            download_factor: None,
                        });
                    }
                }
                cur_tag.clear();
            }
            Ok(Event::Eof) => break,
            Err(e) => return Err(HexError::Parse(format!("rss xml parse: {e}"))),
            _ => {}
        }
        buf.clear();
    }
    Ok(out)
}

#[async_trait]
impl ResourceSource for AnimeRssSource {
    fn id(&self) -> &str {
        &self.id
    }

    fn kind(&self) -> &str {
        "anime"
    }

    async fn search(&self, query: &SearchQuery) -> Result<Vec<CandidateInput>> {
        let url = self
            .search_url_template
            .replace("{query}", &urlencoding::encode(&query.keyword));
        let xml = self
            .http
            .get(&url)
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .text()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        parse_rss_items(&xml, "anime")
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_mikan_anime_rss() {
        let xml = r#"<?xml version="1.0" encoding="utf-8"?>
        <rss version="2.0"><channel>
          <item>
            <title>[ANi] Frieren - 12 [1080P][CHT].mp4</title>
            <link>https://mikanani.me/Home/Episode/abc</link>
            <enclosure url="https://mikanani.me/Download/abc.torrent" length="524288000" type="application/x-bittorrent" />
          </item>
        </channel></rss>"#;
        let items = parse_rss_items(xml, "anime").unwrap();
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].size_bytes, 524288000);
        assert!(items[0].download_url.ends_with(".torrent"));
    }
}
