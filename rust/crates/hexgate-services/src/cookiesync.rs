//! CookieCloud client & CryptoJS AES-256-CBC (`Salted__` + MD5 EVP_BytesToKey) decryptor.
//!
//! Matches Go `internal/cookiesync/cookiecloud.go` wire compatibility 1:1.

use std::collections::BTreeMap;
use std::time::Duration;

use aes::Aes256;
use base64::Engine as _;
use cbc::cipher::{block_padding::Pkcs7, BlockDecryptMut, BlockEncryptMut, KeyIvInit};
use hexgate_core::{HexError, Result};
use md5::{Digest as _, Md5};
use rand::RngCore;
use serde::{Deserialize, Serialize};
use serde_json::Value;

type Aes256CbcDec = cbc::Decryptor<Aes256>;
type Aes256CbcEnc = cbc::Encryptor<Aes256>;

const OPENSSL_SALT_PREFIX: &[u8; 8] = b"Salted__";

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct CookieCloudItem {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub value: String,
    #[serde(default)]
    pub domain: String,
    #[serde(default)]
    pub path: String,
    #[serde(default, rename = "expirationDate")]
    pub expiration_date: Option<f64>,
    #[serde(default)]
    pub secure: bool,
    #[serde(default, rename = "httpOnly")]
    pub http_only: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct CookieCloudPayload {
    #[serde(default)]
    pub cookie_data: BTreeMap<String, Vec<CookieCloudItem>>,
    #[serde(default)]
    pub local_storage_data: Value,
    #[serde(default)]
    pub update_time: String,
}

/// Derive the 16-char CookieCloud passphrase: `hex(md5(format!("{uuid}-{password}")))[..16]`.
pub fn derive_cookiecloud_passphrase(uuid: &str, password: &str) -> String {
    let raw = format!("{}-{}", uuid.trim(), password);
    let digest = hex::encode(Md5::digest(raw.as_bytes()));
    digest[..16].to_owned()
}

/// OpenSSL `EVP_BytesToKey` with MD5 producing a 32-byte AES-256 key and 16-byte IV.
pub fn evp_bytes_to_key_md5(passphrase: &[u8], salt: &[u8]) -> ([u8; 32], [u8; 16]) {
    let mut derived = Vec::with_capacity(48);
    let mut prev: Vec<u8> = Vec::new();
    while derived.len() < 48 {
        let mut hasher = Md5::new();
        if !prev.is_empty() {
            hasher.update(&prev);
        }
        hasher.update(passphrase);
        hasher.update(salt);
        let block = hasher.finalize();
        prev.clear();
        prev.extend_from_slice(&block);
        derived.extend_from_slice(&block);
    }
    let mut key = [0u8; 32];
    let mut iv = [0u8; 16];
    key.copy_from_slice(&derived[0..32]);
    iv.copy_from_slice(&derived[32..48]);
    (key, iv)
}

/// Decrypt a base64-encoded CryptoJS AES-256-CBC `Salted__` CookieCloud payload.
pub fn decrypt_cookiecloud_payload(
    encrypted_b64: &str,
    uuid: &str,
    password: &str,
) -> Result<CookieCloudPayload> {
    let cleaned: String = encrypted_b64
        .chars()
        .filter(|c| !c.is_whitespace())
        .collect();
    let raw = base64::engine::general_purpose::STANDARD
        .decode(cleaned)
        .map_err(|e| HexError::Parse(format!("cookiecloud base64 decode failed: {e}")))?;
    if raw.len() <= 16 || &raw[..8] != OPENSSL_SALT_PREFIX {
        return Err(HexError::Parse(
            "cookiecloud payload missing OpenSSL Salted__ header".into(),
        ));
    }
    let salt = &raw[8..16];
    let ciphertext = &raw[16..];
    if ciphertext.is_empty() || !ciphertext.len().is_multiple_of(16) {
        return Err(HexError::Parse(
            "cookiecloud ciphertext length is not a multiple of AES block size".into(),
        ));
    }

    let passphrase = derive_cookiecloud_passphrase(uuid, password);
    let (key, iv) = evp_bytes_to_key_md5(passphrase.as_bytes(), salt);
    let plaintext = Aes256CbcDec::new(&key.into(), &iv.into())
        .decrypt_padded_vec_mut::<Pkcs7>(ciphertext)
        .map_err(|_| {
            HexError::Auth("cookiecloud AES-256-CBC decryption failed (check uuid/password)".into())
        })?;
    serde_json::from_slice(&plaintext)
        .map_err(|e| HexError::Parse(format!("cookiecloud JSON parse failed: {e}")))
}

/// Encrypt a `CookieCloudPayload` into a CryptoJS-compatible `Salted__` base64 string.
pub fn encrypt_cookiecloud_payload(
    payload: &CookieCloudPayload,
    uuid: &str,
    password: &str,
) -> Result<String> {
    let mut salt = [0u8; 8];
    rand::rngs::OsRng.fill_bytes(&mut salt);
    encrypt_cookiecloud_payload_with_salt(payload, uuid, password, &salt)
}

fn encrypt_cookiecloud_payload_with_salt(
    payload: &CookieCloudPayload,
    uuid: &str,
    password: &str,
    salt: &[u8; 8],
) -> Result<String> {
    let json = serde_json::to_vec(payload)
        .map_err(|e| HexError::Serialization(format!("serialize cookiecloud payload: {e}")))?;
    let passphrase = derive_cookiecloud_passphrase(uuid, password);
    let (key, iv) = evp_bytes_to_key_md5(passphrase.as_bytes(), salt);
    let ciphertext = Aes256CbcEnc::new(&key.into(), &iv.into()).encrypt_padded_vec_mut::<Pkcs7>(&json);
    let mut out = Vec::with_capacity(16 + ciphertext.len());
    out.extend_from_slice(OPENSSL_SALT_PREFIX);
    out.extend_from_slice(salt);
    out.extend_from_slice(&ciphertext);
    Ok(base64::engine::general_purpose::STANDARD.encode(out))
}

/// Fetch and decrypt cookies from a CookieCloud server (`GET {base_url}/get/{uuid}`).
pub async fn fetch_cookiecloud(
    base_url: &str,
    uuid: &str,
    password: &str,
    proxy: Option<&str>,
) -> Result<CookieCloudPayload> {
    let base = base_url.trim().trim_end_matches('/');
    let uuid = uuid.trim();
    if base.is_empty() || uuid.is_empty() {
        return Err(HexError::Config(
            "cookiecloud_url and cookiecloud_uuid are required".into(),
        ));
    }

    let mut builder = reqwest::Client::builder().timeout(Duration::from_secs(20));
    if let Some(p) = proxy.map(str::trim).filter(|s| !s.is_empty()) {
        let proxy_obj =
            reqwest::Proxy::all(p).map_err(|e| HexError::Config(format!("invalid proxy: {e}")))?;
        builder = builder.proxy(proxy_obj);
    }
    let http = builder
        .build()
        .map_err(|e| HexError::Network(format!("cookiecloud client init failed: {e}")))?;

    let url = format!("{base}/get/{}", urlencoding::encode(uuid));
    let resp = http
        .get(&url)
        .send()
        .await
        .map_err(|e| HexError::Network(format!("cookiecloud request failed: {e}")))?;
    if !resp.status().is_success() {
        return Err(HexError::Upstream {
            code: resp.status().as_u16() as i64,
            message: format!("cookiecloud returned HTTP {}", resp.status()),
        });
    }
    let body: Value = resp
        .json()
        .await
        .map_err(|e| HexError::Parse(format!("cookiecloud response JSON error: {e}")))?;

    if let Some(encrypted) = body
        .get("encrypted")
        .and_then(Value::as_str)
        .filter(|s| !s.trim().is_empty())
    {
        return decrypt_cookiecloud_payload(encrypted, uuid, password);
    }
    if body.get("cookie_data").is_some() {
        return serde_json::from_value(body)
            .map_err(|e| HexError::Parse(format!("cookiecloud plain JSON parse failed: {e}")));
    }
    Err(HexError::Parse(
        "cookiecloud response contains neither 'encrypted' nor 'cookie_data'".into(),
    ))
}

/// Normalize a host or URL into a lowercase hostname without port/leading dot.
pub fn normalize_host(host_or_url: &str) -> String {
    let trimmed = host_or_url.trim();
    if trimmed.is_empty() {
        return String::new();
    }
    let after_scheme = trimmed
        .split_once("://")
        .map(|(_, rest)| rest)
        .unwrap_or(trimmed);
    let host_port = after_scheme.split('/').next().unwrap_or(after_scheme);
    let host = host_port.split(':').next().unwrap_or(host_port);
    host.trim_start_matches('.').to_ascii_lowercase()
}

/// Match all CookieCloud items applicable to a target site domain (exact or parent cookie domain).
pub fn match_domain_cookies(
    payload: &CookieCloudPayload,
    site_host_or_url: &str,
) -> Vec<CookieCloudItem> {
    let target = normalize_host(site_host_or_url);
    if target.is_empty() {
        return Vec::new();
    }
    let mut matched = Vec::new();
    for (bucket_domain, items) in &payload.cookie_data {
        let bucket_host = normalize_host(bucket_domain);
        for item in items {
            if item.name.trim().is_empty() {
                continue;
            }
            let item_host = if !item.domain.trim().is_empty() {
                normalize_host(&item.domain)
            } else {
                bucket_host.clone()
            };
            if !item_host.is_empty()
                && (target == item_host || target.ends_with(&format!(".{item_host}")))
            {
                matched.push(item.clone());
            }
        }
    }
    matched
}

/// Serialize CookieCloud items into a standard HTTP `Cookie` header string (`k1=v1; k2=v2`),
/// deduplicating by cookie name (later items win).
pub fn format_cookie_header(items: &[CookieCloudItem]) -> String {
    let mut ordered: Vec<(String, String)> = Vec::new();
    for item in items {
        let name = item.name.trim();
        if name.is_empty() {
            continue;
        }
        if let Some(existing) = ordered.iter_mut().find(|(k, _)| k == name) {
            existing.1 = item.value.clone();
        } else {
            ordered.push((name.to_owned(), item.value.clone()));
        }
    }
    ordered
        .into_iter()
        .map(|(k, v)| format!("{k}={v}"))
        .collect::<Vec<_>>()
        .join("; ")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cookiecloud_cryptojs_aes256cbc_roundtrip_and_domain_matching() {
        let mut cookie_data = BTreeMap::new();
        cookie_data.insert(
            "kp.m-team.cc".into(),
            vec![
                CookieCloudItem {
                    name: "c_secure_uid".into(),
                    value: "12345".into(),
                    domain: ".m-team.cc".into(),
                    ..Default::default()
                },
                CookieCloudItem {
                    name: "c_secure_pass".into(),
                    value: "deadbeef".into(),
                    domain: ".m-team.cc".into(),
                    ..Default::default()
                },
            ],
        );
        cookie_data.insert(
            "other.example.com".into(),
            vec![CookieCloudItem {
                name: "sid".into(),
                value: "ignored".into(),
                domain: "other.example.com".into(),
                ..Default::default()
            }],
        );
        let payload = CookieCloudPayload {
            cookie_data,
            local_storage_data: Value::Null,
            update_time: "2026-12-26T00:00:00Z".into(),
        };

        let salt = *b"12345678";
        let encrypted =
            encrypt_cookiecloud_payload_with_salt(&payload, "uuid-abc", "secret-pass", &salt)
                .unwrap();
        let decoded_raw = base64::engine::general_purpose::STANDARD
            .decode(&encrypted)
            .unwrap();
        assert_eq!(&decoded_raw[..8], b"Salted__");
        assert_eq!(&decoded_raw[8..16], &salt);

        let decrypted =
            decrypt_cookiecloud_payload(&encrypted, "uuid-abc", "secret-pass").unwrap();
        assert_eq!(decrypted.cookie_data.len(), 2);

        // Wrong password must fail cleanly
        assert!(decrypt_cookiecloud_payload(&encrypted, "uuid-abc", "wrong-pass").is_err());

        // Subdomain matching
        let items = match_domain_cookies(&decrypted, "https://api.m-team.cc/v1");
        assert_eq!(items.len(), 2);
        let header = format_cookie_header(&items);
        assert_eq!(header, "c_secure_uid=12345; c_secure_pass=deadbeef");
    }
}
