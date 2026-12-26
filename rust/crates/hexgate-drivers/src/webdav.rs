use std::collections::{HashMap, VecDeque};
use std::path::Path;

use async_trait::async_trait;
use base64::Engine as _;
use hexgate_core::{
    normalize_cloud_path, BehaviorEvent, DownloadInfo, HexError, Result, SpaceInfo, StorageDriver,
    UploadOutcome, VfsFile, VfsKind,
};
use quick_xml::events::Event;
use quick_xml::Reader;

/// WebDAV storage driver supporting PROPFIND (Depth: 1), MKCOL, MOVE, DELETE, PUT, and direct URL resolution.
pub struct WebDavDriver {
    name: String,
    base_url: String,
    base_path: String,
    username: String,
    password: String,
    http: reqwest::Client,
}

impl WebDavDriver {
    pub fn new(
        name: impl Into<String>,
        base_url: impl Into<String>,
        username: impl Into<String>,
        password: impl Into<String>,
    ) -> Self {
        let http = reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        let trimmed_base = base_url.into().trim_end_matches('/').to_owned();
        let base_path = extract_url_path(&trimmed_base);
        Self {
            name: name.into(),
            base_url: trimmed_base,
            base_path,
            username: username.into(),
            password: password.into(),
            http,
        }
    }

    fn url_for_path(&self, path: &str) -> String {
        let norm = normalize_cloud_path(path);
        let encoded: Vec<String> = norm
            .trim_start_matches('/')
            .split('/')
            .filter(|s| !s.is_empty())
            .map(|s| urlencoding::encode(s).into_owned())
            .collect();
        if encoded.is_empty() {
            format!("{}/", self.base_url)
        } else {
            format!("{}/{}", self.base_url, encoded.join("/"))
        }
    }

    fn auth_header(&self) -> Option<String> {
        if self.username.is_empty() && self.password.is_empty() {
            return None;
        }
        let raw = format!("{}:{}", self.username, self.password);
        Some(format!(
            "Basic {}",
            base64::engine::general_purpose::STANDARD.encode(raw)
        ))
    }

    fn apply_auth(&self, req: reqwest::RequestBuilder) -> reqwest::RequestBuilder {
        if let Some(auth) = self.auth_header() {
            req.header("Authorization", auth)
        } else {
            req
        }
    }
}

fn extract_url_path(raw: &str) -> String {
    let trimmed = raw.trim();
    if let Some(after_scheme) = trimmed
        .strip_prefix("https://")
        .or_else(|| trimmed.strip_prefix("http://"))
    {
        match after_scheme.find('/') {
            Some(idx) => normalize_cloud_path(&after_scheme[idx..]),
            None => "/".to_owned(),
        }
    } else if trimmed.is_empty() {
        "/".to_owned()
    } else {
        normalize_cloud_path(trimmed)
    }
}

/// Parse WebDAV `<multistatus>` XML response into `VfsFile` entries.
pub fn parse_propfind_xml(xml: &str, parent_path: &str) -> Result<Vec<VfsFile>> {
    parse_propfind_xml_with_base(xml, parent_path, "")
}

/// Parse WebDAV `<multistatus>` XML response stripping an optional `base_path` prefix (e.g. `"/dav"`).
pub fn parse_propfind_xml_with_base(
    xml: &str,
    parent_path: &str,
    base_path: &str,
) -> Result<Vec<VfsFile>> {
    let mut reader = Reader::from_str(xml);
    reader.config_mut().trim_text(true);
    let mut out = Vec::new();
    let norm_parent = normalize_cloud_path(parent_path);
    let norm_base = if base_path.trim().is_empty() {
        "/".to_owned()
    } else {
        normalize_cloud_path(base_path)
    };

    let mut in_response = false;
    let mut cur_tag = String::new();
    let mut href = String::new();
    let mut size: i64 = 0;
    let mut is_dir = false;

    let mut buf = Vec::new();
    loop {
        match reader.read_event_into(&mut buf) {
            Ok(Event::Start(e)) => {
                let local = local_name(e.name().as_ref());
                if local.eq_ignore_ascii_case("response") {
                    in_response = true;
                    href.clear();
                    size = 0;
                    is_dir = false;
                } else if in_response {
                    if local.eq_ignore_ascii_case("collection") {
                        is_dir = true;
                    }
                    cur_tag = local;
                }
            }
            Ok(Event::Empty(e)) => {
                let local = local_name(e.name().as_ref());
                if in_response && local.eq_ignore_ascii_case("collection") {
                    is_dir = true;
                }
            }
            Ok(Event::Text(e)) => {
                if in_response {
                    let raw = e.decode().unwrap_or_default();
                    let txt = quick_xml::escape::unescape(&raw)
                        .map(|c| c.into_owned())
                        .unwrap_or_else(|_| raw.into_owned());
                    if cur_tag.eq_ignore_ascii_case("href") {
                        href.push_str(&txt);
                    } else if cur_tag.eq_ignore_ascii_case("getcontentlength") {
                        size = txt.trim().parse::<i64>().unwrap_or(0);
                    }
                }
            }
            Ok(Event::End(e)) => {
                let local = local_name(e.name().as_ref());
                if local.eq_ignore_ascii_case("response") && in_response {
                    in_response = false;
                    let raw_href_path = extract_url_path(href.trim());
                    let decoded = urlencoding::decode(&raw_href_path)
                        .map(|c| c.into_owned())
                        .unwrap_or(raw_href_path);
                    let norm_href = normalize_cloud_path(&decoded);
                    let rel_href = if norm_base != "/" {
                        if norm_href == norm_base {
                            "/".to_owned()
                        } else if let Some(rest) = norm_href.strip_prefix(&format!("{norm_base}/"))
                        {
                            normalize_cloud_path(rest)
                        } else {
                            norm_href.clone()
                        }
                    } else {
                        norm_href.clone()
                    };

                    // Skip the self-directory entry returned by PROPFIND Depth: 1
                    if rel_href == norm_parent || rel_href == "/" {
                        cur_tag.clear();
                        continue;
                    }

                    let name = rel_href
                        .trim_end_matches('/')
                        .rsplit('/')
                        .next()
                        .unwrap_or("")
                        .to_owned();
                    let full_path = if norm_parent == "/" {
                        format!("/{name}")
                    } else {
                        format!("{norm_parent}/{name}")
                    };
                    let norm_full = normalize_cloud_path(&full_path);
                    if !name.is_empty() {
                        out.push(VfsFile {
                            id: norm_full.clone(),
                            parent_id: norm_parent.clone(),
                            name,
                            path: norm_full.clone(),
                            size: if is_dir { 0 } else { size },
                            is_dir,
                            pick_code: norm_full,
                            ..Default::default()
                        });
                    }
                }
                cur_tag.clear();
            }
            Ok(Event::Eof) => break,
            Err(e) => return Err(HexError::Parse(format!("webdav xml parse: {e}"))),
            _ => {}
        }
        buf.clear();
    }
    Ok(out)
}

fn local_name(raw: &[u8]) -> String {
    let s = String::from_utf8_lossy(raw);
    s.rsplit(':').next().unwrap_or(&s).to_owned()
}

#[async_trait]
impl StorageDriver for WebDavDriver {
    fn kind(&self) -> VfsKind {
        VfsKind::WebDav
    }

    fn account_name(&self) -> &str {
        &self.name
    }

    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        let norm = normalize_cloud_path(path);
        Ok(VfsFile {
            id: norm.clone(),
            name: Path::new(&norm)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_else(|| "/".into()),
            path: norm,
            is_dir: true,
            ..Default::default()
        })
    }

    async fn list_dir(&self, dir_id: &str) -> Result<Vec<VfsFile>> {
        let method = reqwest::Method::from_bytes(b"PROPFIND").unwrap();
        let req = self.apply_auth(
            self.http
                .request(method, self.url_for_path(dir_id))
                .header("Depth", "1")
                .header("Content-Type", "application/xml; charset=utf-8")
                .body(r#"<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>"#),
        );
        let xml = req
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?
            .text()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        parse_propfind_xml_with_base(&xml, dir_id, &self.base_path)
    }

    async fn list_flat_tree(
        &self,
        dir_id: &str,
        root_path: &str,
        _file_type: Option<u8>,
    ) -> Result<Vec<VfsFile>> {
        let start = if dir_id.is_empty() || dir_id == "0" {
            normalize_cloud_path(root_path)
        } else {
            normalize_cloud_path(dir_id)
        };
        let mut queue = VecDeque::from([start]);
        let mut out = Vec::new();
        while let Some(dir) = queue.pop_front() {
            for entry in self.list_dir(&dir).await? {
                if entry.is_dir {
                    queue.push_back(entry.path);
                } else {
                    out.push(entry);
                }
            }
        }
        Ok(out)
    }

    async fn resolve_download(&self, pick_code: &str, _user_agent: &str) -> Result<DownloadInfo> {
        let mut headers = HashMap::new();
        if let Some(auth) = self.auth_header() {
            headers.insert("Authorization".into(), auth);
        }
        Ok(DownloadInfo {
            url: self.url_for_path(pick_code),
            file_name: Path::new(pick_code)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_default(),
            file_size: 0,
            pick_code: pick_code.to_owned(),
            headers,
        })
    }

    async fn mkdir(&self, parent_id: &str, name: &str) -> Result<String> {
        let child = normalize_cloud_path(&format!("{parent_id}/{name}"));
        let method = reqwest::Method::from_bytes(b"MKCOL").unwrap();
        let resp = self
            .apply_auth(self.http.request(method, self.url_for_path(&child)))
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?;
        let status = resp.status();
        // RFC 4918: 201 Created, 405 Method Not Allowed when collection already exists
        if !status.is_success() && status.as_u16() != 405 {
            return Err(HexError::upstream(format!("webdav MKCOL HTTP {status}")));
        }
        Ok(child)
    }

    async fn move_files(&self, dst_dir_id: &str, file_ids: &[String]) -> Result<()> {
        let method = reqwest::Method::from_bytes(b"MOVE").unwrap();
        for id in file_ids {
            let name = Path::new(id)
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_default();
            let dst = self.url_for_path(&format!("{dst_dir_id}/{name}"));
            self.apply_auth(
                self.http
                    .request(method.clone(), self.url_for_path(id))
                    .header("Destination", dst)
                    .header("Overwrite", "T"),
            )
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?;
        }
        Ok(())
    }

    async fn batch_rename(&self, renames: &HashMap<String, String>) -> Result<()> {
        let method = reqwest::Method::from_bytes(b"MOVE").unwrap();
        for (old_path, new_name) in renames {
            let parent = Path::new(old_path)
                .parent()
                .map(|p| p.to_string_lossy().into_owned())
                .unwrap_or_else(|| "/".into());
            let dst = self.url_for_path(&format!("{parent}/{new_name}"));
            self.apply_auth(
                self.http
                    .request(method.clone(), self.url_for_path(old_path))
                    .header("Destination", dst)
                    .header("Overwrite", "T"),
            )
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?;
        }
        Ok(())
    }

    async fn delete_files(&self, file_ids: &[String]) -> Result<()> {
        for id in file_ids {
            self.apply_auth(self.http.delete(self.url_for_path(id)))
                .send()
                .await
                .map_err(|e| HexError::Network(e.to_string()))?
                .error_for_status()
                .map_err(|e| HexError::upstream(e.to_string()))?;
        }
        Ok(())
    }

    async fn upload_file(
        &self,
        local_path: &Path,
        remote_dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        let data = tokio::fs::read(local_path).await?;
        let size = data.len() as i64;
        let dst = normalize_cloud_path(&format!("{remote_dir_id}/{remote_name}"));
        self.apply_auth(self.http.put(self.url_for_path(&dst)).body(data))
            .send()
            .await
            .map_err(|e| HexError::Network(e.to_string()))?
            .error_for_status()
            .map_err(|e| HexError::upstream(e.to_string()))?;
        Ok(UploadOutcome {
            rapid: false,
            file_name: remote_name.to_owned(),
            file_size: size,
            sha1: String::new(),
            remote_dir_id: remote_dir_id.to_owned(),
            pick_code: Some(dst),
        })
    }

    async fn list_changes(&self, _offset: usize, _limit: usize) -> Result<Vec<BehaviorEvent>> {
        Ok(vec![])
    }

    async fn space_info(&self) -> Result<SpaceInfo> {
        Ok(SpaceInfo::default())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_webdav_propfind_xml() {
        let xml = r#"<?xml version="1.0" encoding="utf-8"?>
        <D:multistatus xmlns:D="DAV:">
          <D:response>
            <D:href>/Media/</D:href>
            <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat>
          </D:response>
          <D:response>
            <D:href>/Media/Movie%202024.mkv</D:href>
            <D:propstat><D:prop><D:getcontentlength>4294967296</D:getcontentlength><D:resourcetype/></D:prop></D:propstat>
          </D:response>
        </D:multistatus>"#;
        let items = parse_propfind_xml(xml, "/Media").unwrap();
        assert_eq!(items.len(), 1);
        assert_eq!(items[0].name, "Movie 2024.mkv");
        assert_eq!(items[0].size, 4294967296);
        assert!(!items[0].is_dir);
    }

    #[test]
    fn parses_webdav_propfind_xml_at_root_and_with_base_prefix() {
        let root_xml = r#"<?xml version="1.0" encoding="utf-8"?>
        <D:multistatus xmlns:D="DAV:">
          <D:response>
            <D:href>/</D:href>
            <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat>
          </D:response>
          <D:response>
            <D:href>/Movies/</D:href>
            <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat>
          </D:response>
          <D:response>
            <D:href>/Sample.mkv</D:href>
            <D:propstat><D:prop><D:getcontentlength>1024</D:getcontentlength><D:resourcetype/></D:prop></D:propstat>
          </D:response>
        </D:multistatus>"#;
        let root_items = parse_propfind_xml(root_xml, "/").unwrap();
        assert_eq!(root_items.len(), 2);
        assert_eq!(root_items[0].name, "Movies");
        assert!(root_items[0].is_dir);
        assert_eq!(root_items[1].name, "Sample.mkv");
        assert_eq!(root_items[1].size, 1024);

        let prefixed_xml = r#"<?xml version="1.0" encoding="utf-8"?>
        <D:multistatus xmlns:D="DAV:">
          <D:response>
            <D:href>/dav/</D:href>
            <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat>
          </D:response>
          <D:response>
            <D:href>/dav/TV/</D:href>
            <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat>
          </D:response>
        </D:multistatus>"#;
        let prefixed_items = parse_propfind_xml_with_base(prefixed_xml, "/", "/dav").unwrap();
        assert_eq!(prefixed_items.len(), 1);
        assert_eq!(prefixed_items[0].path, "/TV");
    }
}
