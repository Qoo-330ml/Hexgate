use std::collections::BTreeMap;
use std::io::{Read, Seek, SeekFrom};

use base64::{Engine as _, engine::general_purpose::STANDARD};
use chrono::Utc;
use hexgate_core::{HexError, Result};
use hmac::{Hmac, Mac};
use md5::{Digest as _, Md5};
use reqwest::header::{AUTHORIZATION, CONTENT_TYPE, DATE, HeaderMap, HeaderName, HeaderValue, USER_AGENT};
use sha1::Sha1;

type HmacSha1 = Hmac<Sha1>;

pub const OSS_DEFAULT_ENDPOINT: &str = "cn-shenzhen.oss.aliyuncs.com";
pub const OSS_USER_AGENT: &str = "aliyun-sdk-android/2.9.1";
pub const OSS_SECURITY_TOKEN_HEADER: &str = "x-oss-security-token";
pub const OSS_MULTIPART_THRESHOLD: u64 = 4 * 1024 * 1024 * 1024; // 4 GiB
pub const OSS_DEFAULT_PART_SIZE: u64 = 16 * 1024 * 1024; // 16 MiB
const OSS_MAX_PARTS: u64 = 10_000;

#[derive(Debug, Clone)]
pub struct OssCredentials {
    pub access_key_id: String,
    pub access_key_secret: String,
    pub security_token: String,
}

#[derive(Debug, Clone)]
pub struct OssUploadParams {
    pub bucket: String,
    pub object: String,
    pub callback: String,
    pub callback_var: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MultipartChunk {
    pub part_number: usize,
    pub offset: u64,
    pub size: u64,
}

/// Plan sequential multipart chunks respecting Aliyun OSS's 10,000-part limit.
pub fn plan_multipart_chunks(file_size: u64, preferred_part_size: u64) -> Result<Vec<MultipartChunk>> {
    if file_size == 0 {
        return Ok(vec![MultipartChunk {
            part_number: 1,
            offset: 0,
            size: 0,
        }]);
    }
    let min_part = file_size.div_ceil(OSS_MAX_PARTS).max(100 * 1024);
    let part_size = preferred_part_size.max(min_part);
    let mut chunks = Vec::new();
    let mut offset = 0u64;
    let mut part_number = 1usize;
    while offset < file_size {
        let size = (file_size - offset).min(part_size);
        chunks.push(MultipartChunk {
            part_number,
            offset,
            size,
        });
        offset += size;
        part_number += 1;
    }
    Ok(chunks)
}

/// Compute Aliyun OSS v1 Authorization header (`OSS <AccessKeyId>:<Signature>`).
pub fn sign_oss_v1(
    creds: &OssCredentials,
    method: &str,
    content_md5: &str,
    content_type: &str,
    date: &str,
    oss_headers: &BTreeMap<String, String>,
    canonicalized_resource: &str,
) -> Result<String> {
    let mut string_to_sign = format!("{method}\n{content_md5}\n{content_type}\n{date}\n");
    for (k, v) in oss_headers {
        string_to_sign.push_str(&k.to_ascii_lowercase());
        string_to_sign.push(':');
        string_to_sign.push_str(v.trim());
        string_to_sign.push('\n');
    }
    string_to_sign.push_str(canonicalized_resource);

    let mut mac = HmacSha1::new_from_slice(creds.access_key_secret.as_bytes())
        .map_err(|e| HexError::Crypto(format!("invalid OSS HMAC key: {e}")))?;
    mac.update(string_to_sign.as_bytes());
    let sig = STANDARD.encode(mac.finalize().into_bytes());
    Ok(format!("OSS {}:{sig}", creds.access_key_id))
}

fn rfc1123_now() -> String {
    Utc::now().format("%a, %d %b %Y %H:%M:%S GMT").to_string()
}

pub fn encode_oss_object_path(object: &str) -> String {
    object
        .split('/')
        .map(|seg| urlencoding::encode(seg).into_owned())
        .collect::<Vec<_>>()
        .join("/")
}

/// Returns true if an error message corresponds to Aliyun OSS HTTP 203 CallbackFailed
/// (object uploaded successfully, only 115 callback timed out/failed).
pub fn is_oss_callback_failed(status: u16, body: &str) -> bool {
    status == 203 || body.contains("CallbackFailed")
}

/// Returns true only when an OSS failure looks like STS credential expiration/auth rejection,
/// so transient network hiccups do not needlessly burn 115 `gettoken.php` requests.
pub fn is_oss_auth_expired_error(err: &HexError) -> bool {
    if matches!(err, HexError::Upstream { code: 403, .. }) {
        return true;
    }
    let msg = err.to_string();
    msg.contains("SecurityTokenExpired")
        || msg.contains("InvalidAccessKeyId")
        || msg.contains("InvalidSecurityToken")
        || msg.contains("SignatureDoesNotMatch")
        || msg.contains("AccessDenied")
}

/// Pure-Rust Aliyun OSS uploader tailored for 115 Cloud (`PutObject` + `Sequential Multipart` + `Callback`).
pub struct OssUploader {
    client: reqwest::Client,
    endpoint: String,
}

impl OssUploader {
    pub fn new(client: reqwest::Client, endpoint: impl Into<String>) -> Self {
        let ep = endpoint.into();
        let cleaned = ep
            .trim()
            .trim_start_matches("https://")
            .trim_start_matches("http://")
            .trim_end_matches('/')
            .to_owned();
        Self {
            client,
            endpoint: if cleaned.is_empty() {
                OSS_DEFAULT_ENDPOINT.to_owned()
            } else {
                cleaned
            },
        }
    }

    fn object_url(&self, bucket: &str, object: &str) -> String {
        format!(
            "https://{}.{}/{}",
            bucket,
            self.endpoint,
            encode_oss_object_path(object)
        )
    }

    /// Single-shot PutObject (used for files <= 4 GiB) with 115 callback headers and Content-MD5.
    pub async fn put_object(
        &self,
        creds: &OssCredentials,
        params: &OssUploadParams,
        body: Vec<u8>,
    ) -> Result<String> {
        let md5_b64 = STANDARD.encode(Md5::digest(&body));
        let date = rfc1123_now();
        let content_type = "application/octet-stream";

        let mut oss_headers = BTreeMap::new();
        oss_headers.insert(OSS_SECURITY_TOKEN_HEADER.to_owned(), creds.security_token.clone());
        if !params.callback.is_empty() {
            oss_headers.insert(
                "x-oss-callback".to_owned(),
                STANDARD.encode(params.callback.as_bytes()),
            );
        }
        if !params.callback_var.is_empty() {
            oss_headers.insert(
                "x-oss-callback-var".to_owned(),
                STANDARD.encode(params.callback_var.as_bytes()),
            );
        }

        let canonical_resource = format!("/{}/{}", params.bucket, params.object);
        let auth = sign_oss_v1(
            creds,
            "PUT",
            &md5_b64,
            content_type,
            &date,
            &oss_headers,
            &canonical_resource,
        )?;

        let mut headers = HeaderMap::new();
        headers.insert(DATE, HeaderValue::from_str(&date).unwrap());
        headers.insert(CONTENT_TYPE, HeaderValue::from_static(content_type));
        headers.insert(
            HeaderName::from_static("content-md5"),
            HeaderValue::from_str(&md5_b64).unwrap(),
        );
        headers.insert(AUTHORIZATION, HeaderValue::from_str(&auth).unwrap());
        headers.insert(USER_AGENT, HeaderValue::from_static(OSS_USER_AGENT));
        for (k, v) in &oss_headers {
            headers.insert(
                HeaderName::from_bytes(k.as_bytes()).unwrap(),
                HeaderValue::from_str(v).unwrap(),
            );
        }

        let url = self.object_url(&params.bucket, &params.object);
        let resp = self
            .client
            .put(&url)
            .headers(headers)
            .body(body)
            .send()
            .await
            .map_err(|e| HexError::Network(format!("OSS PutObject failed: {e}")))?;

        let status = resp.status().as_u16();
        let text = resp.text().await.unwrap_or_default();
        if (200..300).contains(&status) && !is_oss_callback_failed(status, &text) {
            return Ok(text);
        }
        if is_oss_callback_failed(status, &text) {
            return Err(HexError::Upstream {
                code: 203,
                message: format!("OSS CallbackFailed (203): {text}"),
            });
        }
        Err(HexError::Upstream {
            code: status as i64,
            message: format!("OSS PutObject HTTP {status}: {text}"),
        })
    }

    /// Initiate a sequential SHA1-enabled multipart upload required by 115.
    pub async fn initiate_multipart(
        &self,
        creds: &OssCredentials,
        params: &OssUploadParams,
    ) -> Result<String> {
        let date = rfc1123_now();
        let mut oss_headers = BTreeMap::new();
        oss_headers.insert(OSS_SECURITY_TOKEN_HEADER.to_owned(), creds.security_token.clone());
        oss_headers.insert("x-oss-enable-sha1".to_owned(), "true".to_owned());

        let canonical_resource = format!(
            "/{}/{}?sequential&uploads",
            params.bucket, params.object
        );
        let auth = sign_oss_v1(
            creds,
            "POST",
            "",
            "",
            &date,
            &oss_headers,
            &canonical_resource,
        )?;

        let mut headers = HeaderMap::new();
        headers.insert(DATE, HeaderValue::from_str(&date).unwrap());
        headers.insert(AUTHORIZATION, HeaderValue::from_str(&auth).unwrap());
        headers.insert(USER_AGENT, HeaderValue::from_static(OSS_USER_AGENT));
        for (k, v) in &oss_headers {
            headers.insert(
                HeaderName::from_bytes(k.as_bytes()).unwrap(),
                HeaderValue::from_str(v).unwrap(),
            );
        }

        let url = format!("{}?uploads&sequential", self.object_url(&params.bucket, &params.object));
        let resp = self
            .client
            .post(&url)
            .headers(headers)
            .send()
            .await
            .map_err(|e| HexError::Network(format!("OSS InitiateMultipart failed: {e}")))?;

        let status = resp.status().as_u16();
        let xml = resp.text().await.unwrap_or_default();
        if !(200..300).contains(&status) {
            return Err(HexError::Upstream {
                code: status as i64,
                message: format!("OSS InitiateMultipart HTTP {status}: {xml}"),
            });
        }

        extract_xml_tag(&xml, "UploadId")
            .ok_or_else(|| HexError::Upstream {
                code: status as i64,
                message: format!("OSS InitiateMultipart missing UploadId in XML: {xml}"),
            })
    }

    pub async fn upload_part(
        &self,
        creds: &OssCredentials,
        params: &OssUploadParams,
        upload_id: &str,
        part_number: usize,
        chunk_data: Vec<u8>,
    ) -> Result<String> {
        let md5_b64 = STANDARD.encode(Md5::digest(&chunk_data));
        let date = rfc1123_now();

        let mut oss_headers = BTreeMap::new();
        oss_headers.insert(OSS_SECURITY_TOKEN_HEADER.to_owned(), creds.security_token.clone());

        let canonical_resource = format!(
            "/{}/{}?partNumber={part_number}&uploadId={upload_id}",
            params.bucket, params.object
        );
        let auth = sign_oss_v1(
            creds,
            "PUT",
            &md5_b64,
            "application/octet-stream",
            &date,
            &oss_headers,
            &canonical_resource,
        )?;

        let mut headers = HeaderMap::new();
        headers.insert(DATE, HeaderValue::from_str(&date).unwrap());
        headers.insert(CONTENT_TYPE, HeaderValue::from_static("application/octet-stream"));
        headers.insert(
            HeaderName::from_static("content-md5"),
            HeaderValue::from_str(&md5_b64).unwrap(),
        );
        headers.insert(AUTHORIZATION, HeaderValue::from_str(&auth).unwrap());
        headers.insert(USER_AGENT, HeaderValue::from_static(OSS_USER_AGENT));
        headers.insert(
            HeaderName::from_static(OSS_SECURITY_TOKEN_HEADER),
            HeaderValue::from_str(&creds.security_token).unwrap(),
        );

        let url = format!(
            "{}?partNumber={part_number}&uploadId={}",
            self.object_url(&params.bucket, &params.object),
            urlencoding::encode(upload_id)
        );
        let resp = self
            .client
            .put(&url)
            .headers(headers)
            .body(chunk_data)
            .send()
            .await
            .map_err(|e| HexError::Network(format!("OSS UploadPart #{part_number} failed: {e}")))?;

        let status = resp.status().as_u16();
        let etag = resp
            .headers()
            .get("etag")
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default()
            .to_owned();
        if !(200..300).contains(&status) {
            let text = resp.text().await.unwrap_or_default();
            return Err(HexError::Upstream {
                code: status as i64,
                message: format!("OSS UploadPart #{part_number} HTTP {status}: {text}"),
            });
        }
        Ok(etag)
    }

    pub async fn complete_multipart(
        &self,
        creds: &OssCredentials,
        params: &OssUploadParams,
        upload_id: &str,
        parts: &[(usize, String)],
    ) -> Result<String> {
        let mut xml = String::from("<CompleteMultipartUpload>");
        for (num, etag) in parts {
            let clean_etag = etag.trim_matches('"');
            xml.push_str(&format!(
                "<Part><PartNumber>{num}</PartNumber><ETag>\"{clean_etag}\"</ETag></Part>"
            ));
        }
        xml.push_str("</CompleteMultipartUpload>");

        let date = rfc1123_now();
        let content_type = "application/xml";
        let mut oss_headers = BTreeMap::new();
        oss_headers.insert(OSS_SECURITY_TOKEN_HEADER.to_owned(), creds.security_token.clone());
        if !params.callback.is_empty() {
            oss_headers.insert(
                "x-oss-callback".to_owned(),
                STANDARD.encode(params.callback.as_bytes()),
            );
        }
        if !params.callback_var.is_empty() {
            oss_headers.insert(
                "x-oss-callback-var".to_owned(),
                STANDARD.encode(params.callback_var.as_bytes()),
            );
        }

        let canonical_resource = format!(
            "/{}/{}?uploadId={upload_id}",
            params.bucket, params.object
        );
        let auth = sign_oss_v1(
            creds,
            "POST",
            "",
            content_type,
            &date,
            &oss_headers,
            &canonical_resource,
        )?;

        let mut headers = HeaderMap::new();
        headers.insert(DATE, HeaderValue::from_str(&date).unwrap());
        headers.insert(CONTENT_TYPE, HeaderValue::from_static(content_type));
        headers.insert(AUTHORIZATION, HeaderValue::from_str(&auth).unwrap());
        headers.insert(USER_AGENT, HeaderValue::from_static(OSS_USER_AGENT));
        for (k, v) in &oss_headers {
            headers.insert(
                HeaderName::from_bytes(k.as_bytes()).unwrap(),
                HeaderValue::from_str(v).unwrap(),
            );
        }

        let url = format!(
            "{}?uploadId={}",
            self.object_url(&params.bucket, &params.object),
            urlencoding::encode(upload_id)
        );
        let resp = self
            .client
            .post(&url)
            .headers(headers)
            .body(xml)
            .send()
            .await
            .map_err(|e| HexError::Network(format!("OSS CompleteMultipart failed: {e}")))?;

        let status = resp.status().as_u16();
        let text = resp.text().await.unwrap_or_default();
        if (200..300).contains(&status) && !is_oss_callback_failed(status, &text) {
            return Ok(text);
        }
        if is_oss_callback_failed(status, &text) {
            return Err(HexError::Upstream {
                code: 203,
                message: format!("OSS CallbackFailed (203): {text}"),
            });
        }
        Err(HexError::Upstream {
            code: status as i64,
            message: format!("OSS CompleteMultipart HTTP {status}: {text}"),
        })
    }

    pub async fn abort_multipart(
        &self,
        creds: &OssCredentials,
        params: &OssUploadParams,
        upload_id: &str,
    ) {
        let date = rfc1123_now();
        let mut oss_headers = BTreeMap::new();
        oss_headers.insert(OSS_SECURITY_TOKEN_HEADER.to_owned(), creds.security_token.clone());
        let canonical_resource = format!("/{}/{}?uploadId={upload_id}", params.bucket, params.object);
        let Ok(auth) = sign_oss_v1(creds, "DELETE", "", "", &date, &oss_headers, &canonical_resource) else {
            return;
        };
        let url = format!(
            "{}?uploadId={}",
            self.object_url(&params.bucket, &params.object),
            urlencoding::encode(upload_id)
        );
        let _ = self
            .client
            .delete(&url)
            .header(DATE, date)
            .header(AUTHORIZATION, auth)
            .header(USER_AGENT, OSS_USER_AGENT)
            .header(OSS_SECURITY_TOKEN_HEADER, &creds.security_token)
            .send()
            .await;
    }

    /// Stream a file from disk into OSS using sequential multipart upload with automatic token refresh.
    pub async fn upload_file_multipart<F, Fut>(
        &self,
        initial_creds: OssCredentials,
        params: &OssUploadParams,
        file: &mut std::fs::File,
        file_size: u64,
        mut refresh_creds: F,
    ) -> Result<String>
    where
        F: FnMut() -> Fut,
        Fut: std::future::Future<Output = Result<OssCredentials>>,
    {
        let chunks = plan_multipart_chunks(file_size, OSS_DEFAULT_PART_SIZE)?;
        let mut creds = initial_creds;
        let mut token_at = std::time::Instant::now();
        let upload_id = self.initiate_multipart(&creds, params).await?;
        let mut completed = Vec::with_capacity(chunks.len());

        for chunk in chunks {
            if token_at.elapsed() >= std::time::Duration::from_secs(45 * 60) {
                match refresh_creds().await {
                    Ok(next) => {
                        creds = next;
                        token_at = std::time::Instant::now();
                    }
                    Err(e) => {
                        self.abort_multipart(&creds, params, &upload_id).await;
                        return Err(e);
                    }
                }
            }
            let mut cloned = file.try_clone()?;
            let offset = chunk.offset;
            let size = chunk.size as usize;
            let buf = tokio::task::spawn_blocking(move || -> std::io::Result<Vec<u8>> {
                cloned.seek(SeekFrom::Start(offset))?;
                let mut b = vec![0u8; size];
                cloned.read_exact(&mut b)?;
                Ok(b)
            })
            .await
            .map_err(|e| HexError::Other(format!("multipart read join error: {e}")))??;

            // Retry transient per-part failures up to 3 attempts with exponential backoff before aborting.
            let mut last_err = None;
            let mut uploaded_etag = None;
            for attempt in 0..3u32 {
                match self
                    .upload_part(&creds, params, &upload_id, chunk.part_number, buf.clone())
                    .await
                {
                    Ok(etag) => {
                        uploaded_etag = Some(etag);
                        break;
                    }
                    Err(e) => {
                        let should_refresh = is_oss_auth_expired_error(&e)
                            || token_at.elapsed() >= std::time::Duration::from_secs(45 * 60);
                        last_err = Some(e);
                        if attempt < 2 {
                            // Only refresh STS token when credentials actually expired/rejected,
                            // avoiding unnecessary 115 `gettoken.php` calls on transient network drops.
                            if should_refresh
                                && let Ok(next) = refresh_creds().await
                            {
                                creds = next;
                                token_at = std::time::Instant::now();
                            }
                            let backoff_ms = 500u64 * (1u64 << attempt);
                            tokio::time::sleep(std::time::Duration::from_millis(backoff_ms)).await;
                        }
                    }
                }
            }

            match uploaded_etag {
                Some(etag) => completed.push((chunk.part_number, etag)),
                None => {
                    self.abort_multipart(&creds, params, &upload_id).await;
                    return Err(last_err.unwrap_or_else(|| {
                        HexError::Other(format!("multipart part {} failed", chunk.part_number))
                    }));
                }
            }
        }

        self.complete_multipart(&creds, params, &upload_id, &completed)
            .await
    }
}

fn extract_xml_tag(xml: &str, tag: &str) -> Option<String> {
    let open = format!("<{tag}>");
    let close = format!("</{tag}>");
    let start = xml.find(&open)? + open.len();
    let end = xml[start..].find(&close)?;
    Some(xml[start..start + end].trim().to_owned())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn plans_multipart_chunks_respecting_limit() {
        let chunks = plan_multipart_chunks(50 * 1024 * 1024, OSS_DEFAULT_PART_SIZE).unwrap();
        assert_eq!(chunks.len(), 4);
        assert_eq!(chunks[0].offset, 0);
        assert_eq!(chunks[3].size, 2 * 1024 * 1024);
    }

    #[test]
    fn signs_oss_v1_deterministically() {
        let creds = OssCredentials {
            access_key_id: "STS.demo".into(),
            access_key_secret: "secret123".into(),
            security_token: "tok".into(),
        };
        let mut h = BTreeMap::new();
        h.insert("x-oss-security-token".into(), "tok".into());
        let auth = sign_oss_v1(
            &creds,
            "PUT",
            "abc",
            "application/octet-stream",
            "Fri, 25 Dec 2026 00:00:00 GMT",
            &h,
            "/bucket/obj",
        )
        .unwrap();
        assert!(auth.starts_with("OSS STS.demo:"));
    }
}
