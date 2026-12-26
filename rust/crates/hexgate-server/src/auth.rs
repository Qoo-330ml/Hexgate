//! Authentication & authorization:
//! - Argon2 password hashing + Go-compatible HS256 JWT tokens (`sub`/`iat` optional)
//! - Trusted-proxy-enforced real client IP extraction (`hexgate_core::trusted_proxy::resolve_client_ip`)
//! - Bounded IP sliding-window rate limiter (`PublicRateLimiter`)
//! - 302 playback authentication (`sign_playback_url`, `verify_playback_hmac`, `verify_playback_auth`)
//!   with local `emby_user_accounts` / `emby_user_ban_states` expiry & ban enforcement.

use std::collections::VecDeque;
use std::net::{IpAddr, SocketAddr};
use std::sync::Arc;
use std::time::{Duration, Instant};

use argon2::password_hash::SaltString;
use argon2::{Argon2, PasswordHash, PasswordHasher, PasswordVerifier};
use axum::extract::FromRequestParts;
use axum::http::request::Parts;
use axum::http::{header, HeaderMap, StatusCode, Uri};
use axum::Json;
use chrono::{Duration as ChronoDuration, Utc};
use dashmap::DashMap;
use hexgate_core::trusted_proxy::{parse_trusted_proxy_prefixes, resolve_client_ip};
use hexgate_core::HexgateConfig;
use hexgate_db::is_timestamp_due;
use hmac::{Hmac, Mac};
use jsonwebtoken::{decode, encode, DecodingKey, EncodingKey, Header, Validation};
use rand::rngs::OsRng;
use reqwest::Url;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use sha2::{Digest as _, Sha256};

use crate::state::AppState;

type HmacSha256 = Hmac<Sha256>;

/// Default admin JWT lifetime (7 days, matching Go `auth.go`).
pub const DEFAULT_ADMIN_JWT_TTL_HOURS: i64 = 7 * 24;
/// Default Emby user portal JWT lifetime (24 hours, matching Go `auth.go`).
pub const DEFAULT_USER_JWT_TTL_HOURS: i64 = 24;
/// Default HMAC playback signature lifetime (6 hours, matching Go `strmSignatureTTL`).
pub const DEFAULT_PLAYBACK_SIGNATURE_TTL_SECS: i64 = 6 * 3600;

const EMBY_TOKEN_VALID_CACHE_TTL: Duration = Duration::from_secs(60);
const EMBY_TOKEN_INVALID_CACHE_TTL: Duration = Duration::from_secs(15);
const EMBY_HOST_DNS_CACHE_TTL: Duration = Duration::from_secs(60);
const EMBY_HOST_DNS_ERROR_TTL: Duration = Duration::from_secs(3);
const MAX_EMBY_TOKEN_CACHE_ENTRIES: usize = 2048;
const MAX_RATE_LIMITER_BUCKETS: usize = 4096;

/// HS256 JWT claims compatible with both Rust and Go (`sessionClaims` omits `sub` and `iat`).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct JwtClaims {
    #[serde(default)]
    pub sub: String,
    #[serde(default)]
    pub user: String,
    #[serde(default)]
    pub role: String,
    #[serde(default)]
    pub emby_user_id: String,
    pub exp: usize,
    #[serde(default)]
    pub iat: usize,
}

pub fn hash_password(plain: &str) -> Result<String, String> {
    let salt = SaltString::generate(&mut OsRng);
    Argon2::default()
        .hash_password(plain.as_bytes(), &salt)
        .map(|h| h.to_string())
        .map_err(|e| format!("argon2 hash error: {e}"))
}

/// Constant-time byte comparison to prevent timing side-channels on secrets/tokens.
pub fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff = 0u8;
    for (&x, &y) in a.iter().zip(b.iter()) {
        diff |= x ^ y;
    }
    diff == 0
}

/// Supports both Argon2 PHC hashes (`$argon2...`) and legacy plaintext config passwords.
pub fn verify_password(plain: &str, stored: &str) -> bool {
    if stored.starts_with("$argon2") {
        let Ok(parsed) = PasswordHash::new(stored) else {
            return false;
        };
        Argon2::default()
            .verify_password(plain.as_bytes(), &parsed)
            .is_ok()
    } else {
        !stored.is_empty() && constant_time_eq(plain.as_bytes(), stored.as_bytes())
    }
}

/// Issue an HS256 JWT token. If `ttl_hours <= 0`, defaults to 7 days for `"admin"` or 24 hours otherwise.
pub fn issue_token(
    secret: &str,
    subject: &str,
    role: &str,
    ttl_hours: i64,
) -> Result<String, String> {
    let effective_ttl = if ttl_hours <= 0 {
        if role == "admin" {
            DEFAULT_ADMIN_JWT_TTL_HOURS
        } else {
            DEFAULT_USER_JWT_TTL_HOURS
        }
    } else {
        ttl_hours
    };
    let now = Utc::now();
    let claims = JwtClaims {
        sub: subject.to_owned(),
        user: subject.to_owned(),
        role: role.to_owned(),
        emby_user_id: if role == "user" {
            subject.to_owned()
        } else {
            String::new()
        },
        iat: now.timestamp() as usize,
        exp: (now + ChronoDuration::hours(effective_ttl)).timestamp() as usize,
    };
    encode(
        &Header::default(),
        &claims,
        &EncodingKey::from_secret(secret.as_bytes()),
    )
    .map_err(|e| format!("jwt encode error: {e}"))
}

/// Issue an admin HS256 JWT with the Go-aligned 7-day default lifetime.
pub fn issue_admin_token(secret: &str, username: &str) -> Result<String, String> {
    issue_token(secret, username, "admin", DEFAULT_ADMIN_JWT_TTL_HOURS)
}

/// Issue an Emby user portal HS256 JWT (defaults to 24h if `ttl_hours <= 0`).
pub fn issue_user_token(
    secret: &str,
    emby_user_id: &str,
    emby_user_name: &str,
    ttl_hours: i64,
) -> Result<String, String> {
    let effective_ttl = if ttl_hours <= 0 {
        DEFAULT_USER_JWT_TTL_HOURS
    } else {
        ttl_hours
    };
    let now = Utc::now();
    let display_user = if emby_user_name.trim().is_empty() {
        emby_user_id.trim().to_owned()
    } else {
        emby_user_name.trim().to_owned()
    };
    let claims = JwtClaims {
        sub: emby_user_id.to_owned(),
        user: display_user,
        role: "user".to_owned(),
        emby_user_id: emby_user_id.to_owned(),
        iat: now.timestamp() as usize,
        exp: (now + ChronoDuration::hours(effective_ttl)).timestamp() as usize,
    };
    encode(
        &Header::default(),
        &claims,
        &EncodingKey::from_secret(secret.as_bytes()),
    )
    .map_err(|e| format!("jwt encode error: {e}"))
}

/// Decode and validate an HS256 JWT token, transparently normalizing Go-issued tokens that omit `sub` or `iat`.
pub fn decode_token(secret: &str, token: &str) -> Result<JwtClaims, String> {
    let mut validation = Validation::default();
    validation.required_spec_claims.clear();
    validation.validate_exp = true;
    let mut claims = decode::<JwtClaims>(
        token,
        &DecodingKey::from_secret(secret.as_bytes()),
        &validation,
    )
    .map(|data| data.claims)
    .map_err(|e| format!("jwt decode error: {e}"))?;

    // Go `sessionClaims` omits `sub` and sets `user` / `emby_user_id`.
    if claims.sub.trim().is_empty() {
        if claims.role == "user" && !claims.emby_user_id.trim().is_empty() {
            claims.sub = claims.emby_user_id.trim().to_owned();
        } else if !claims.user.trim().is_empty() {
            claims.sub = claims.user.trim().to_owned();
        }
    }
    if claims.user.trim().is_empty() && !claims.sub.trim().is_empty() {
        claims.user = claims.sub.clone();
    }
    Ok(claims)
}

pub fn extract_bearer_header(headers: &HeaderMap) -> Option<String> {
    if let Some(auth) = headers.get(header::AUTHORIZATION)
        && let Ok(s) = auth.to_str()
        && let Some(tok) = s
            .strip_prefix("Bearer ")
            .or_else(|| s.strip_prefix("bearer "))
    {
        let t = tok.trim();
        if !t.is_empty() {
            return Some(t.to_owned());
        }
    }
    None
}

fn extract_query_param_ci(query: Option<&str>, keys: &[&str]) -> Option<String> {
    let q = query?;
    for pair in q.split('&') {
        let Some((k, v)) = pair.split_once('=') else {
            continue;
        };
        if keys.iter().any(|cand| k.eq_ignore_ascii_case(cand)) && !v.is_empty() {
            let decoded = urlencoding::decode(v)
                .map(|c| c.into_owned())
                .unwrap_or_else(|_| v.to_owned());
            let trimmed = decoded.trim();
            if !trimmed.is_empty() {
                return Some(trimmed.to_owned());
            }
        }
    }
    None
}

fn extract_bearer_or_query(parts: &Parts) -> Option<String> {
    if let Some(tok) = extract_bearer_header(&parts.headers) {
        return Some(tok);
    }
    // Only allow ?token= query authentication on SSE (/api/events), where browser EventSource
    // cannot send custom Authorization headers.
    if parts.uri.path() == "/api/events" {
        return extract_query_param_ci(parts.uri.query(), &["token"]);
    }
    None
}

/// Axum extractor enforcing an authenticated Admin JWT (all `/api/*` management routes).
#[derive(Debug, Clone)]
pub struct AdminAuth(pub JwtClaims);

impl FromRequestParts<AppState> for AdminAuth {
    type Rejection = (StatusCode, Json<Value>);

    async fn from_request_parts(
        parts: &mut Parts,
        state: &AppState,
    ) -> Result<Self, Self::Rejection> {
        let token = extract_bearer_or_query(parts).ok_or_else(|| {
            (
                StatusCode::UNAUTHORIZED,
                Json(json!({ "error": "missing bearer token" })),
            )
        })?;
        let claims = decode_token(&state.jwt_secret(), &token).map_err(|_| {
            (
                StatusCode::UNAUTHORIZED,
                Json(json!({ "error": "invalid or expired token" })),
            )
        })?;
        if claims.role != "admin" {
            return Err((
                StatusCode::FORBIDDEN,
                Json(json!({ "error": "admin role required" })),
            ));
        }
        Ok(Self(claims))
    }
}

/// Axum extractor enforcing a valid Emby User Portal JWT (strictly scoped to `/api/my/*`).
#[derive(Debug, Clone)]
pub struct UserAuth(pub JwtClaims);

impl FromRequestParts<AppState> for UserAuth {
    type Rejection = (StatusCode, Json<Value>);

    async fn from_request_parts(
        parts: &mut Parts,
        state: &AppState,
    ) -> Result<Self, Self::Rejection> {
        let token = extract_bearer_or_query(parts).ok_or_else(|| {
            (
                StatusCode::UNAUTHORIZED,
                Json(json!({ "error": "missing bearer token" })),
            )
        })?;
        let claims = decode_token(&state.jwt_secret(), &token).map_err(|_| {
            (
                StatusCode::UNAUTHORIZED,
                Json(json!({ "error": "invalid or expired token" })),
            )
        })?;
        if claims.role != "user" || claims.emby_user_id.trim().is_empty() {
            return Err((
                StatusCode::UNAUTHORIZED,
                Json(json!({ "error": "valid Emby user portal token required" })),
            ));
        }
        Ok(Self(claims))
    }
}

// =============================================================================
// Trusted-Proxy-Enforced Real Client IP Extraction
// =============================================================================

/// Extract the real client IP strictly via `hexgate_core::trusted_proxy::resolve_client_ip`.
/// Never blindly trusts `X-Forwarded-For` or `X-Real-IP` unless `peer_addr` matches configured `trusted_proxies`.
pub fn extract_client_ip(
    cfg: &HexgateConfig,
    headers: &HeaderMap,
    peer_addr: Option<SocketAddr>,
) -> String {
    extract_client_ip_from_peer(
        &cfg.system.trusted_proxies,
        headers,
        peer_addr.map(|s| s.ip()),
    )
}

/// Lower-level helper accepting an optional peer `IpAddr` and trusted-proxy list.
pub fn extract_client_ip_from_peer(
    trusted_proxies: &[String],
    headers: &HeaderMap,
    peer_ip: Option<IpAddr>,
) -> String {
    let remote_str = peer_ip.map(|ip| ip.to_string()).unwrap_or_default();
    let xff_vals: Vec<&str> = headers
        .get_all("x-forwarded-for")
        .iter()
        .filter_map(|v| v.to_str().ok())
        .collect();
    let x_real_ip = headers.get("x-real-ip").and_then(|v| v.to_str().ok());
    let (prefixes, _) = parse_trusted_proxy_prefixes(trusted_proxies);
    let (resolved, _) = resolve_client_ip(&remote_str, &xff_vals, x_real_ip, &prefixes);
    resolved
}

// =============================================================================
// Public Endpoint IP Sliding-Window Rate Limiter
// =============================================================================

/// Bounded per-IP sliding-window rate limiter for login, `/api/public/*`, and `/api/my/login`.
#[derive(Debug, Clone)]
pub struct PublicRateLimiter {
    buckets: Arc<DashMap<String, VecDeque<Instant>>>,
    max_entries: usize,
}

impl Default for PublicRateLimiter {
    fn default() -> Self {
        Self::new()
    }
}

impl PublicRateLimiter {
    pub fn new() -> Self {
        Self {
            buckets: Arc::new(DashMap::new()),
            max_entries: MAX_RATE_LIMITER_BUCKETS,
        }
    }

    pub fn with_max_entries(max_entries: usize) -> Self {
        Self {
            buckets: Arc::new(DashMap::new()),
            max_entries: max_entries.max(16),
        }
    }

    /// Record a hit under `(scope, key)` and return `true` if within `max_requests` per `window`.
    pub fn allow(&self, scope: &str, key: &str, max_requests: usize, window: Duration) -> bool {
        if max_requests == 0 || window.is_zero() {
            return true;
        }
        let norm_key = {
            let k = key.trim();
            if k.is_empty() {
                format!("{scope}:_unknown")
            } else {
                format!("{scope}:{k}")
            }
        };
        let now = Instant::now();
        let cutoff = now.checked_sub(window).unwrap_or(now);

        if !self.buckets.contains_key(&norm_key) && self.buckets.len() >= self.max_entries {
            self.sweep_stale(now, Duration::from_secs(600));
            if self.buckets.len() >= self.max_entries {
                let to_drop: Vec<String> = self
                    .buckets
                    .iter()
                    .take((self.max_entries / 4).max(1))
                    .map(|e| e.key().clone())
                    .collect();
                for k in to_drop {
                    self.buckets.remove(&k);
                }
            }
        }

        let mut entry = self.buckets.entry(norm_key).or_default();
        while entry.front().is_some_and(|&ts| ts <= cutoff) {
            entry.pop_front();
        }
        if entry.len() >= max_requests {
            return false;
        }
        entry.push_back(now);
        true
    }

    /// Return remaining quota for `(scope, key)` without consuming a slot.
    pub fn remaining(&self, scope: &str, key: &str, max_requests: usize, window: Duration) -> usize {
        if max_requests == 0 {
            return usize::MAX;
        }
        let k = key.trim();
        let norm_key = if k.is_empty() {
            format!("{scope}:_unknown")
        } else {
            format!("{scope}:{k}")
        };
        let now = Instant::now();
        let cutoff = now.checked_sub(window).unwrap_or(now);
        match self.buckets.get(&norm_key) {
            Some(q) => {
                let active = q.iter().filter(|&&ts| ts > cutoff).count();
                max_requests.saturating_sub(active)
            }
            None => max_requests,
        }
    }

    /// Check rate limit or return a `429 Too Many Requests` Axum rejection.
    pub fn check_or_reject(
        &self,
        scope: &str,
        client_ip: &str,
        max_requests: usize,
        window: Duration,
    ) -> Result<(), (StatusCode, Json<Value>)> {
        if self.allow(scope, client_ip, max_requests, window) {
            Ok(())
        } else {
            Err((
                StatusCode::TOO_MANY_REQUESTS,
                Json(json!({
                    "error": "rate limit exceeded, please retry later",
                    "scope": scope,
                })),
            ))
        }
    }

    /// Convenience guard for admin & portal login endpoints (20 attempts / 60s per IP).
    pub fn check_login(&self, client_ip: &str) -> Result<(), (StatusCode, Json<Value>)> {
        self.check_or_reject("login", client_ip, 20, Duration::from_secs(60))
    }

    /// Convenience guard for `/api/public/*` endpoints.
    pub fn check_public(
        &self,
        client_ip: &str,
        max_per_min: usize,
    ) -> Result<(), (StatusCode, Json<Value>)> {
        self.check_or_reject(
            "public",
            client_ip,
            max_per_min.max(1),
            Duration::from_secs(60),
        )
    }

    fn sweep_stale(&self, now: Instant, max_age: Duration) {
        let cutoff = now.checked_sub(max_age).unwrap_or(now);
        self.buckets
            .retain(|_, q| q.back().is_some_and(|&ts| ts > cutoff));
    }
}

// =============================================================================
// 302 Playback Authentication, HMAC URL Signing & User Expiry/Ban Checks
// =============================================================================

#[derive(Debug, Clone)]
pub struct EmbyTokenCacheEntry {
    pub valid: bool,
    pub user_id: String,
    pub expires_at: Instant,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum EmbyUserAccessStatus {
    Allowed {
        user_id: String,
        user_name: String,
        group_id: String,
    },
    Expired {
        user_id: String,
        user_name: String,
        reason: String,
    },
    Banned {
        user_id: String,
        user_name: String,
        reason: String,
    },
}

#[derive(Debug, Clone)]
pub struct PlaybackAuthIdentity {
    pub method: String,
    pub emby_user_id: String,
    pub emby_user_name: String,
    pub emby_group_id: String,
    pub normalized_path: Option<String>,
}

#[derive(Debug, Clone)]
pub enum PlaybackAuthRejection {
    Unauthorized(String),
    Forbidden(String),
    Expired {
        user_id: String,
        user_name: String,
        reason: String,
    },
    Banned {
        user_id: String,
        user_name: String,
        reason: String,
    },
}

fn emby_auth_param_from_header(value: &str, target_key: &str) -> Option<String> {
    let cleaned = value.replace("\\\"", "\"").replace("\\,", ",");
    for part in cleaned.split(',') {
        let Some((raw_k, raw_v)) = part.trim().split_once('=') else {
            continue;
        };
        let k = raw_k.trim();
        let matched = k.eq_ignore_ascii_case(target_key)
            || k.split_whitespace()
                .last()
                .is_some_and(|last| last.eq_ignore_ascii_case(target_key));
        if !matched {
            continue;
        }
        let val = raw_v
            .trim()
            .trim_matches('\\')
            .trim_matches('"')
            .trim();
        if !val.is_empty() {
            return Some(val.to_owned());
        }
    }
    None
}

/// Extract an Emby/Jellyfin token from query params or standard Emby headers.
pub fn extract_emby_token(headers: &HeaderMap, query: Option<&str>) -> Option<String> {
    if let Some(q) = extract_query_param_ci(
        query,
        &["api_key", "apikey", "x-emby-token", "x-mediabrowser-token"],
    ) {
        return Some(q);
    }
    for name in ["x-emby-token", "x-mediabrowser-token"] {
        if let Some(v) = headers.get(name).and_then(|v| v.to_str().ok()) {
            let trimmed = v.trim();
            if !trimmed.is_empty() {
                return Some(trimmed.to_owned());
            }
        }
    }
    for name in [
        "x-emby-authorization",
        "x-mediabrowser-authorization",
        "authorization",
    ] {
        if let Some(v) = headers.get(name).and_then(|v| v.to_str().ok())
            && let Some(tok) = emby_auth_param_from_header(v, "Token")
        {
            return Some(tok);
        }
    }
    None
}

/// Extract an Emby `UserId` / `uid` hint from query parameters or Emby Authorization headers.
pub fn extract_emby_user_id(headers: &HeaderMap, query: Option<&str>) -> Option<String> {
    if let Some(uid) = extract_query_param_ci(query, &["uid", "userid", "user_id"]) {
        return Some(uid);
    }
    for name in [
        "x-emby-authorization",
        "x-mediabrowser-authorization",
        "authorization",
    ] {
        if let Some(v) = headers.get(name).and_then(|v| v.to_str().ok())
            && let Some(uid) = emby_auth_param_from_header(v, "UserId")
        {
            return Some(uid);
        }
    }
    None
}

/// Extract an Emby `DeviceId` hint from query parameters or headers.
pub fn extract_emby_device_id(headers: &HeaderMap, query: Option<&str>) -> Option<String> {
    if let Some(dev) = extract_query_param_ci(query, &["deviceid", "x-emby-device-id"]) {
        return Some(dev);
    }
    if let Some(v) = headers.get("x-emby-device-id").and_then(|v| v.to_str().ok()) {
        let trimmed = v.trim();
        if !trimmed.is_empty() {
            return Some(trimmed.to_owned());
        }
    }
    for name in [
        "x-emby-authorization",
        "x-mediabrowser-authorization",
        "authorization",
    ] {
        if let Some(v) = headers.get(name).and_then(|v| v.to_str().ok())
            && let Some(dev) = emby_auth_param_from_header(v, "DeviceId")
        {
            return Some(dev);
        }
    }
    None
}

/// Zero-dependency RFC 4648 URL-safe Base64 without padding (matches Go `base64.RawURLEncoding`).
fn base64url_encode_no_pad(bytes: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
    let mut out = String::with_capacity(bytes.len().div_ceil(3) * 4);
    let mut i = 0;
    while i + 3 <= bytes.len() {
        let n = ((bytes[i] as u32) << 16) | ((bytes[i + 1] as u32) << 8) | (bytes[i + 2] as u32);
        out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 6) & 0x3f) as usize] as char);
        out.push(TABLE[(n & 0x3f) as usize] as char);
        i += 3;
    }
    let rem = bytes.len() - i;
    if rem == 1 {
        let n = (bytes[i] as u32) << 16;
        out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
    } else if rem == 2 {
        let n = ((bytes[i] as u32) << 16) | ((bytes[i + 1] as u32) << 8);
        out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 6) & 0x3f) as usize] as char);
    }
    out
}

/// Compute a 24-byte base64url HMAC-SHA256 signature matching Go `computeSTRMSignature`.
pub fn compute_playback_hmac(
    secret: &[u8],
    storage: &str,
    pick_code: &str,
    path: &str,
    uid: &str,
    exp: i64,
) -> String {
    let mut mac =
        HmacSha256::new_from_slice(secret).expect("HMAC-SHA256 accepts keys of any length");
    let msg = format!("{storage}\0{pick_code}\0{path}\0{uid}\0{exp}");
    mac.update(msg.as_bytes());
    let digest = mac.finalize().into_bytes();
    base64url_encode_no_pad(&digest[..24])
}

fn extract_targets_from_url(url: &Url) -> (String, String, String) {
    let mut storage = String::new();
    let mut pick_code = String::new();
    let mut path = String::new();

    for (k, v) in url.query_pairs() {
        if k.eq_ignore_ascii_case("storage") {
            storage = v.into_owned();
        } else if k.eq_ignore_ascii_case("pickcode") || k.eq_ignore_ascii_case("pick_code") {
            pick_code = v.into_owned();
        } else if k.eq_ignore_ascii_case("path") {
            path = v.into_owned();
        }
    }

    let url_path = url.path();
    if pick_code.is_empty() && path.is_empty() {
        if let Some(rest) = url_path.strip_prefix("/d/pickcode/") {
            let pc = rest.split('/').next().unwrap_or("");
            pick_code = urlencoding::decode(pc)
                .map(|c| c.into_owned())
                .unwrap_or_else(|_| pc.to_owned());
            if storage.is_empty() {
                storage = "115".to_owned();
            }
        } else if let Some(rest) = url_path.strip_prefix("/d/")
            && let Some((st, file_path)) = rest.split_once('/')
        {
            storage = urlencoding::decode(st)
                .map(|c| c.into_owned())
                .unwrap_or_else(|_| st.to_owned());
            path = urlencoding::decode(file_path)
                .map(|c| c.into_owned())
                .unwrap_or_else(|_| file_path.to_owned());
        } else if let Some(pc) = url_path.strip_prefix("/api/v1/hls/") {
            pick_code = urlencoding::decode(pc)
                .map(|c| c.into_owned())
                .unwrap_or_else(|_| pc.to_owned());
            if storage.is_empty() {
                storage = "115".to_owned();
            }
        }
    }
    (storage, pick_code, path)
}

/// Sign a playback URL (`/strm/api/302`, `/d/pickcode/...`, `/d/{storage}/...`, `/api/v1/resolve`,
/// `/api/v1/hls/{pick_code}`) with `exp`, optional `uid`, and HMAC-SHA256 `sig`.
pub fn sign_playback_url(secret: &[u8], raw_url: &str, user_id: &str, ttl_secs: i64) -> String {
    let trimmed = raw_url.trim();
    if trimmed.is_empty() {
        return String::new();
    }
    let is_relative = trimmed.starts_with('/');
    let parse_input = if is_relative {
        format!("http://hexgate.local{trimmed}")
    } else {
        trimmed.to_owned()
    };
    let Ok(mut parsed) = Url::parse(&parse_input) else {
        return trimmed.to_owned();
    };

    let (storage, pick_code, path) = extract_targets_from_url(&parsed);
    let ttl = if ttl_secs <= 0 {
        DEFAULT_PLAYBACK_SIGNATURE_TTL_SECS
    } else {
        ttl_secs
    };
    let exp = Utc::now().timestamp() + ttl;
    let uid = user_id.trim();
    let sig = compute_playback_hmac(secret, &storage, &pick_code, &path, uid, exp);

    let existing_pairs: Vec<(String, String)> = parsed
        .query_pairs()
        .filter(|(k, _)| {
            !k.eq_ignore_ascii_case("sig")
                && !k.eq_ignore_ascii_case("exp")
                && !(k.eq_ignore_ascii_case("uid") && !uid.is_empty())
        })
        .map(|(k, v)| (k.into_owned(), v.into_owned()))
        .collect();

    {
        let mut qp = parsed.query_pairs_mut();
        qp.clear();
        for (k, v) in existing_pairs {
            qp.append_pair(&k, &v);
        }
        if !uid.is_empty() {
            qp.append_pair("uid", uid);
        }
        qp.append_pair("exp", &exp.to_string());
        qp.append_pair("sig", &sig);
    }

    if is_relative {
        let mut out = parsed.path().to_owned();
        if let Some(q) = parsed.query() {
            out.push('?');
            out.push_str(q);
        }
        out
    } else {
        parsed.to_string()
    }
}

/// Verify HMAC `sig` + `exp` for a playback target. Returns `Some(normalized_path)` on match.
/// Supports Go's single-layer double-encoding recovery (`%2F` -> `%252F`) and `storage=""` vs `"115"` alias.
pub fn verify_playback_hmac(
    secret: &[u8],
    storage: &str,
    pick_code: &str,
    path: &str,
    uid: &str,
    exp_raw: &str,
    sig: &str,
) -> Option<String> {
    let sig = sig.trim();
    let exp_raw = exp_raw.trim();
    if sig.is_empty() || exp_raw.is_empty() {
        return None;
    }
    let exp = exp_raw.parse::<i64>().ok()?;
    if Utc::now().timestamp() > exp {
        return None;
    }
    let uid = uid.trim();

    let storage_candidates: Vec<&str> = if storage.is_empty() {
        vec!["", "115"]
    } else if storage.eq_ignore_ascii_case("115") {
        vec![storage, ""]
    } else {
        vec![storage]
    };

    for st in &storage_candidates {
        let expected = compute_playback_hmac(secret, st, pick_code, path, uid, exp);
        if constant_time_eq(sig.as_bytes(), expected.as_bytes()) {
            return Some(path.to_owned());
        }
    }

    if path.contains('%')
        && let Ok(unescaped) = urlencoding::decode(path)
        && unescaped.as_ref() != path
    {
        for st in &storage_candidates {
            let expected =
                compute_playback_hmac(secret, st, pick_code, unescaped.as_ref(), uid, exp);
            if constant_time_eq(sig.as_bytes(), expected.as_bytes()) {
                return Some(unescaped.into_owned());
            }
        }
    }

    None
}

/// Check local SQLite `emby_user_accounts`, `emby_user_ban_states`, and `emby_user_group_members`
/// to determine whether an Emby user is allowed to play, expired, or banned.
pub async fn check_emby_user_playback_access(
    state: &AppState,
    user_id_or_name: &str,
) -> EmbyUserAccessStatus {
    let key = user_id_or_name.trim();
    if key.is_empty() {
        return EmbyUserAccessStatus::Allowed {
            user_id: String::new(),
            user_name: String::new(),
            group_id: String::new(),
        };
    }

    let pool = state.store.pool();

    // 1. Lookup account by emby_user_id or emby_user_name (case-insensitive)
    let account_row: Option<(String, String, i64, Option<String>, i64)> = sqlx::query_as(
        "SELECT emby_user_id, emby_user_name, enabled, expires_at, never_expires \
         FROM emby_user_accounts \
         WHERE emby_user_id = ? OR LOWER(emby_user_name) = LOWER(?) \
         LIMIT 1",
    )
    .bind(key)
    .bind(key)
    .fetch_optional(pool)
    .await
    .ok()
    .flatten();

    let (resolved_uid, resolved_name, enabled, expires_at, never_expires) = match account_row {
        Some(row) => row,
        None => (key.to_owned(), String::new(), 1, None, 0),
    };

    // 2. Check active ban state in `emby_user_ban_states`
    let ban_row: Option<(String, String)> = sqlx::query_as(
        "SELECT reason, message FROM emby_user_ban_states \
         WHERE active = 1 AND (emby_user_id = ? OR (? != '' AND LOWER(emby_user_name) = LOWER(?))) \
         LIMIT 1",
    )
    .bind(&resolved_uid)
    .bind(&resolved_name)
    .bind(&resolved_name)
    .fetch_optional(pool)
    .await
    .ok()
    .flatten();

    if let Some((reason, message)) = ban_row {
        let detail = if !message.trim().is_empty() {
            message
        } else if !reason.trim().is_empty() {
            reason.clone()
        } else {
            "account banned".to_owned()
        };
        if reason.eq_ignore_ascii_case("expired_grace")
            || reason.to_ascii_lowercase().contains("expired")
        {
            return EmbyUserAccessStatus::Expired {
                user_id: resolved_uid,
                user_name: resolved_name,
                reason: detail,
            };
        }
        return EmbyUserAccessStatus::Banned {
            user_id: resolved_uid,
            user_name: resolved_name,
            reason: detail,
        };
    }

    // 3. Check disabled account flag
    if enabled == 0 {
        return EmbyUserAccessStatus::Banned {
            user_id: resolved_uid,
            user_name: resolved_name,
            reason: "account disabled".to_owned(),
        };
    }

    // 4. Check expiry timestamp (`never_expires == 0` and `expires_at <= now`)
    if never_expires == 0
        && let Some(ref exp_str) = expires_at
        && !exp_str.trim().is_empty()
        && is_timestamp_due(exp_str, Utc::now())
    {
        return EmbyUserAccessStatus::Expired {
            user_id: resolved_uid,
            user_name: resolved_name,
            reason: format!("account expired at {exp_str}"),
        };
    }

    // 5. Lookup group membership for V2 4-tier routing
    let group_id: String = sqlx::query_scalar(
        "SELECT group_id FROM emby_user_group_members WHERE user_id = ? ORDER BY id ASC LIMIT 1",
    )
    .bind(&resolved_uid)
    .fetch_optional(pool)
    .await
    .ok()
    .flatten()
    .unwrap_or_default();

    EmbyUserAccessStatus::Allowed {
        user_id: resolved_uid,
        user_name: resolved_name,
        group_id,
    }
}

fn is_safe_emby_user_id(uid: &str) -> bool {
    let trimmed = uid.trim();
    !trimmed.is_empty()
        && !trimmed.eq_ignore_ascii_case("me")
        && !trimmed.contains("..")
        && !trimmed.contains(['/', '\\', '?', '#', ' ', '\t', '\r', '\n'])
}

/// Verify an Emby/Jellyfin token against an upstream Emby server with a bounded 60s/15s cache.
/// Returns `Some(resolved_user_id)` if valid (where `resolved_user_id` may be empty if unknown),
/// or `None` if invalid/unreachable.
pub async fn verify_emby_token_for_upstream(
    state: &AppState,
    emby_url: &str,
    emby_api_key: &str,
    token: &str,
    candidate_uid: Option<&str>,
    device_id: Option<&str>,
) -> Option<String> {
    let token = token.trim();
    if token.is_empty() {
        return None;
    }
    let admin_key = emby_api_key.trim();
    if !admin_key.is_empty() && constant_time_eq(token.as_bytes(), admin_key.as_bytes()) {
        return Some(candidate_uid.unwrap_or("").trim().to_owned());
    }

    let base = emby_url.trim().trim_end_matches('/');
    if base.is_empty() {
        return None;
    }

    let cache_key = {
        let mut h = Sha256::new();
        h.update(base.as_bytes());
        h.update([0u8]);
        h.update(token.as_bytes());
        hex::encode(h.finalize())
    };

    let now = Instant::now();
    if let Some(entry) = state.emby_token_cache.get(&cache_key)
        && now < entry.expires_at
    {
        if entry.valid {
            // If cached token had no resolved UID yet and caller supplied a safe candidate UID,
            // verify candidate UID against upstream `/Users/{id}` (never blindly trust claimed UID).
            if entry.user_id.is_empty()
                && let Some(cand) = candidate_uid.filter(|u| is_safe_emby_user_id(u))
            {
                let endpoint = if base.ends_with("/emby") {
                    format!("{base}/Users/{}", urlencoding::encode(cand.trim()))
                } else {
                    format!("{base}/emby/Users/{}", urlencoding::encode(cand.trim()))
                };
                match state
                    .proxy_http
                    .get(&endpoint)
                    .header("X-Emby-Token", token)
                    .timeout(Duration::from_secs(5))
                    .send()
                    .await
                {
                    Ok(resp) if resp.status() == StatusCode::OK => {
                        if let Ok(v) = resp.json::<Value>().await
                            && let Some(id) = v.get("Id").and_then(Value::as_str).map(str::trim)
                            && !id.is_empty()
                        {
                            let verified = id.to_owned();
                            drop(entry);
                            state.emby_token_cache.insert(
                                cache_key,
                                EmbyTokenCacheEntry {
                                    valid: true,
                                    user_id: verified.clone(),
                                    expires_at: now + EMBY_TOKEN_VALID_CACHE_TTL,
                                },
                            );
                            return Some(verified);
                        }
                    }
                    Ok(resp) if resp.status() == StatusCode::UNAUTHORIZED => {
                        drop(entry);
                        state.emby_token_cache.insert(
                            cache_key,
                            EmbyTokenCacheEntry {
                                valid: false,
                                user_id: String::new(),
                                expires_at: now + EMBY_TOKEN_INVALID_CACHE_TTL,
                            },
                        );
                        return None;
                    }
                    _ => {}
                }
            }
            return Some(entry.user_id.clone());
        }
        return None;
    }

    let (valid, resolved_uid, cacheable) =
        probe_emby_token_upstream(&state.proxy_http, base, token, candidate_uid, device_id).await;

    if cacheable {
        if state.emby_token_cache.len() >= MAX_EMBY_TOKEN_CACHE_ENTRIES {
            state.emby_token_cache.retain(|_, v| now < v.expires_at);
        }
        let ttl = if valid {
            EMBY_TOKEN_VALID_CACHE_TTL
        } else {
            EMBY_TOKEN_INVALID_CACHE_TTL
        };
        state.emby_token_cache.insert(
            cache_key,
            EmbyTokenCacheEntry {
                valid,
                user_id: resolved_uid.clone(),
                expires_at: now + ttl,
            },
        );
    }

    valid.then_some(resolved_uid)
}

async fn probe_emby_token_upstream(
    http: &reqwest::Client,
    emby_url: &str,
    token: &str,
    candidate_uid: Option<&str>,
    device_id: Option<&str>,
) -> (bool, String, bool) {
    let endpoint = |suffix: &str| {
        if emby_url.ends_with("/emby") {
            format!("{emby_url}{suffix}")
        } else {
            format!("{emby_url}/emby{suffix}")
        }
    };

    // 1. Verify token + candidate UserId together via GET /emby/Users/{id}
    if let Some(uid) = candidate_uid.filter(|u| is_safe_emby_user_id(u)) {
        let url = endpoint(&format!("/Users/{}", urlencoding::encode(uid.trim())));
        match http
            .get(&url)
            .header("X-Emby-Token", token)
            .timeout(Duration::from_secs(5))
            .send()
            .await
        {
            Ok(resp) if resp.status() == StatusCode::OK => {
                if let Ok(v) = resp.json::<Value>().await
                    && let Some(id) = v.get("Id").and_then(Value::as_str).map(str::trim)
                    && !id.is_empty()
                {
                    return (true, id.to_owned(), true);
                }
            }
            Ok(resp) if resp.status() == StatusCode::UNAUTHORIZED => {
                return (false, String::new(), true);
            }
            Err(_) => return (false, String::new(), false),
            _ => {}
        }
    }

    // 2. Verify token via GET /emby/Sessions and extract UserId by DeviceId or sole session
    match http
        .get(endpoint("/Sessions"))
        .header("X-Emby-Token", token)
        .timeout(Duration::from_secs(5))
        .send()
        .await
    {
        Ok(resp) if resp.status() == StatusCode::OK => {
            if let Ok(sessions) = resp.json::<Vec<Value>>().await {
                let target_dev = device_id.unwrap_or("").trim();
                let mut matched_uid = String::new();
                if !target_dev.is_empty() {
                    for s in &sessions {
                        let dev = s.get("DeviceId").and_then(Value::as_str).unwrap_or("").trim();
                        if !dev.eq_ignore_ascii_case(target_dev) {
                            continue;
                        }
                        let uid = s.get("UserId").and_then(Value::as_str).unwrap_or("").trim();
                        if uid.is_empty() {
                            continue;
                        }
                        if matched_uid.is_empty() {
                            matched_uid = uid.to_owned();
                        } else if matched_uid != uid {
                            matched_uid.clear();
                            break;
                        }
                    }
                }
                if matched_uid.is_empty() {
                    let mut sole = String::new();
                    for s in &sessions {
                        let uid = s.get("UserId").and_then(Value::as_str).unwrap_or("").trim();
                        if uid.is_empty() {
                            continue;
                        }
                        if sole.is_empty() {
                            sole = uid.to_owned();
                        } else if sole != uid {
                            sole.clear();
                            break;
                        }
                    }
                    matched_uid = sole;
                }
                return (true, matched_uid, true);
            }
        }
        Ok(resp) if resp.status() == StatusCode::UNAUTHORIZED => {
            return (false, String::new(), true);
        }
        Err(_) => return (false, String::new(), false),
        _ => {}
    }

    // 3. Emby 4.8+ / Jellyfin fallback: GET /emby/System/Endpoint
    match http
        .get(endpoint("/System/Endpoint"))
        .header("X-Emby-Token", token)
        .timeout(Duration::from_secs(5))
        .send()
        .await
    {
        Ok(resp) if resp.status() == StatusCode::OK => {
            if let Ok(v) = resp.json::<Value>().await
                && (v.get("IsLocal").is_some() || v.get("IsInNetwork").is_some())
            {
                return (true, String::new(), true);
            }
        }
        Ok(resp)
            if resp.status() == StatusCode::UNAUTHORIZED
                || resp.status() == StatusCode::FORBIDDEN =>
        {
            return (false, String::new(), true);
        }
        Err(_) => return (false, String::new(), false),
        _ => {}
    }

    // 4. Jellyfin fallback: GET /emby/Users/Me
    match http
        .get(endpoint("/Users/Me"))
        .header("X-Emby-Token", token)
        .timeout(Duration::from_secs(5))
        .send()
        .await
    {
        Ok(resp) if resp.status() == StatusCode::OK => {
            if let Ok(v) = resp.json::<Value>().await
                && let Some(id) = v.get("Id").and_then(Value::as_str).map(str::trim)
                && !id.is_empty()
            {
                return (true, id.to_owned(), true);
            }
        }
        Ok(resp)
            if resp.status() == StatusCode::UNAUTHORIZED
                || resp.status() == StatusCode::FORBIDDEN =>
        {
            return (false, String::new(), true);
        }
        _ => {}
    }

    (false, String::new(), false)
}

fn is_private_non_loopback_ip(ip: IpAddr) -> bool {
    match ip.to_canonical() {
        IpAddr::V4(v4) => {
            if v4.is_loopback() || v4.is_unspecified() || v4.is_multicast() || v4.is_link_local() {
                return false;
            }
            let octets = v4.octets();
            // RFC1918 (10/8, 172.16/12, 192.168/16) or CGNAT (100.64/10)
            v4.is_private() || (octets[0] == 100 && (octets[1] & 0b1100_0000) == 64)
        }
        IpAddr::V6(v6) => {
            if v6.is_loopback() || v6.is_unspecified() || v6.is_multicast() {
                return false;
            }
            // Unique Local Address fc00::/7
            (v6.segments()[0] & 0xfe00) == 0xfc00
        }
    }
}

fn is_docker_bridge_private_ip(ip: IpAddr) -> bool {
    match ip.to_canonical() {
        IpAddr::V4(v4) => {
            let [a, b, _, _] = v4.octets();
            (a == 172 && (16..=31).contains(&b))
                || a == 10
                || (a == 192 && b == 168)
        }
        IpAddr::V6(v6) => (v6.segments()[0] & 0xfe00) == 0xfc00,
    }
}

fn is_running_in_container() -> bool {
    std::path::Path::new("/.dockerenv").exists()
        || std::path::Path::new("/run/.containerenv").exists()
}

fn parse_proc_net_route_default_gateways(raw: &str) -> Vec<IpAddr> {
    let mut out = Vec::new();
    for (idx, line) in raw.lines().enumerate() {
        if idx == 0 {
            continue;
        }
        let fields: Vec<&str> = line.split_whitespace().collect();
        if fields.len() < 4 || fields[1] != "00000000" {
            continue;
        }
        let Ok(flags) = u64::from_str_radix(fields[3], 16) else {
            continue;
        };
        if (flags & 0x3) != 0x3 {
            continue;
        }
        let Ok(gw_val) = u32::from_str_radix(fields[2], 16) else {
            continue;
        };
        if gw_val == 0 {
            continue;
        }
        let b = gw_val.to_ne_bytes();
        let addr = IpAddr::V4(std::net::Ipv4Addr::from(b));
        if !out.contains(&addr) {
            out.push(addr);
        }
    }
    out
}

fn is_direct_emby_server_ip_match(
    peer_ip: IpAddr,
    emby_hosts: &[String],
    resolved_emby_ips: &[IpAddr],
    in_container: bool,
    default_gateways: &[IpAddr],
) -> bool {
    let canonical = peer_ip.to_canonical();
    if canonical.is_loopback() {
        return true;
    }
    if resolved_emby_ips
        .iter()
        .any(|srv| srv.to_canonical() == canonical)
    {
        return true;
    }
    if !is_private_non_loopback_ip(canonical) {
        return false;
    }
    // Docker container bridge hairpin scenario 1: Hexgate inside container bridge, host Emby hits
    // hostIP:2083 via hairpin NAT so peer IP becomes the container default gateway (e.g. 172.17.0.1).
    if in_container
        && default_gateways
            .iter()
            .any(|gw| gw.to_canonical() == canonical)
        && resolved_emby_ips
            .iter()
            .any(|srv| is_private_non_loopback_ip(*srv))
    {
        return true;
    }
    // Docker bridge hairpin scenario 2: Emby configured on localhost / host.docker.internal /
    // loopback or private Docker bridge host, while peer arrives from Docker bridge RFC1918 subnet.
    let emby_points_local_or_docker_host = emby_hosts.iter().any(|h| {
        let low = h.trim().trim_end_matches('.').to_ascii_lowercase();
        low == "localhost"
            || low == "host.docker.internal"
            || low == "gateway.docker.internal"
            || low.ends_with(".localhost")
    }) || resolved_emby_ips.iter().any(|ip| ip.to_canonical().is_loopback());
    emby_points_local_or_docker_host && is_docker_bridge_private_ip(canonical)
}

/// Match Go `isDirectEmbyServerRequest` (P0 #3): returns `true` when the request has NO
/// `X-Forwarded-For` and NO `X-Real-Ip` headers AND the TCP peer IP is loopback, matches a
/// 60-second cached DNS resolution of a configured Emby server host, or matches Docker bridge
/// hairpin NAT for the configured Emby server.
pub async fn is_direct_emby_server_request(
    state: &AppState,
    headers: &HeaderMap,
    peer_addr: Option<SocketAddr>,
) -> bool {
    if headers
        .get("x-forwarded-for")
        .and_then(|v| v.to_str().ok())
        .is_some_and(|s| !s.trim().is_empty())
        || headers
            .get("x-real-ip")
            .and_then(|v| v.to_str().ok())
            .is_some_and(|s| !s.trim().is_empty())
    {
        return false;
    }
    let Some(peer) = peer_addr else {
        return false;
    };
    let canonical = peer.ip().to_canonical();
    if canonical.is_loopback() {
        return true;
    }

    let urls: Vec<String> = {
        let cfg = state.config.read();
        let mut list = Vec::with_capacity(1 + cfg.emby.additional_servers.len());
        if !cfg.emby.url.trim().is_empty() {
            list.push(cfg.emby.url.trim().to_owned());
        }
        for srv in &cfg.emby.additional_servers {
            if srv.enabled && !srv.url.trim().is_empty() {
                list.push(srv.url.trim().to_owned());
            }
        }
        list
    };
    if urls.is_empty() {
        return false;
    }

    let mut hosts = Vec::new();
    let mut resolved_ips: Vec<IpAddr> = Vec::new();
    let now = Instant::now();

    for raw_url in urls {
        let Ok(parsed) = Url::parse(&raw_url) else {
            continue;
        };
        let Some(host) = parsed.host_str().map(str::trim).filter(|s| !s.is_empty()) else {
            continue;
        };
        let host_clean = host.trim_matches(['[', ']']);
        hosts.push(host_clean.to_owned());
        if let Ok(ip) = host_clean.parse::<IpAddr>() {
            let c = ip.to_canonical();
            if !resolved_ips.contains(&c) {
                resolved_ips.push(c);
            }
            continue;
        }
        if let Some(cached) = state.emby_host_dns_cache.get(host_clean)
            && now < cached.value().1
        {
            for &ip in &cached.value().0 {
                if !resolved_ips.contains(&ip) {
                    resolved_ips.push(ip);
                }
            }
            continue;
        }
        let lookup = tokio::time::timeout(
            Duration::from_secs(2),
            tokio::net::lookup_host((host_clean, 80)),
        )
        .await;
        let (addrs, ttl) = match lookup {
            Ok(Ok(iter)) => {
                let mut list = Vec::new();
                for sa in iter {
                    let c = sa.ip().to_canonical();
                    if !list.contains(&c) {
                        list.push(c);
                    }
                }
                (list, EMBY_HOST_DNS_CACHE_TTL)
            }
            _ => (Vec::new(), EMBY_HOST_DNS_ERROR_TTL),
        };
        if state.emby_host_dns_cache.len() >= 256 {
            state.emby_host_dns_cache.retain(|_, (_, exp)| now < *exp);
        }
        for &ip in &addrs {
            if !resolved_ips.contains(&ip) {
                resolved_ips.push(ip);
            }
        }
        state
            .emby_host_dns_cache
            .insert(host_clean.to_owned(), (addrs, now + ttl));
    }

    let in_container = is_running_in_container();
    let default_gateways = if in_container {
        std::fs::read_to_string("/proc/net/route")
            .map(|raw| parse_proc_net_route_default_gateways(&raw))
            .unwrap_or_default()
    } else {
        Vec::new()
    };

    is_direct_emby_server_ip_match(
        canonical,
        &hosts,
        &resolved_ips,
        in_container,
        &default_gateways,
    )
}

fn is_playback_auth_compat_open(cfg: &HexgateConfig) -> bool {
    if let Ok(env_val) = std::env::var("HEXGATE_PLAYBACK_AUTH") {
        let low = env_val.trim().to_ascii_lowercase();
        if matches!(low.as_str(), "off" | "false" | "0" | "open" | "disabled") {
            return true;
        }
    }
    for map in [&cfg.server.extra, &cfg.system.extra] {
        if let Some(val) = map.get("playback_auth_mode").and_then(|v| v.as_str())
            && matches!(
                val.trim().to_ascii_lowercase().as_str(),
                "off" | "open" | "compat" | "disabled"
            )
        {
            return true;
        }
        if let Some(false) = map.get("playback_auth_enabled").and_then(|v| v.as_bool()) {
            return true;
        }
    }
    false
}

/// Authenticate a 302 playback / resolve / HLS request and enforce local Emby user expiry & ban checks.
///
/// Accepted credentials (when strict playback auth is enabled — the default):
/// 1. Valid HMAC-SHA256 `sig` + `exp` query parameters (`sign_playback_url`)
/// 2. Direct Emby server request (`is_direct_emby_server_request`: loopback / Emby host DNS / Docker hairpin, no XFF/X-Real-Ip)
/// 3. Valid Admin or Emby User Portal JWT (`Authorization: Bearer ...` or `?token=...`)
/// 4. Valid Emby `api_key` / `X-Emby-Token` / `X-MediaBrowser-Token` (matching configured Emby API key
///    or verified against upstream Emby), or configured `system.webhook_api_key`
pub async fn verify_playback_auth(
    state: &AppState,
    headers: &HeaderMap,
    uri: &Uri,
    peer_addr: Option<SocketAddr>,
    storage: &str,
    pick_code: &str,
    path: &str,
) -> Result<PlaybackAuthIdentity, PlaybackAuthRejection> {
    let query = uri.query();
    let claimed_uid = extract_emby_user_id(headers, query).unwrap_or_default();
    let device_id = extract_emby_device_id(headers, query);

    let mut authed_method: Option<&'static str> = None;
    let mut verified_uid = String::new();
    let mut normalized_path: Option<String> = None;
    let mut is_admin_bypass = false;

    // 1. HMAC `sig` + `exp`
    let sig_param = extract_query_param_ci(query, &["sig"]);
    let exp_param = extract_query_param_ci(query, &["exp"]);
    if let (Some(sig), Some(exp_raw)) = (sig_param.as_deref(), exp_param.as_deref()) {
        if let Some(norm) = verify_playback_hmac(
            &state.strm_sign_secret_bytes(),
            storage,
            pick_code,
            path,
            &claimed_uid,
            exp_raw,
            sig,
        ) {
            authed_method = Some("hmac");
            verified_uid = claimed_uid.clone();
            normalized_path = Some(norm);
        } else {
            return Err(PlaybackAuthRejection::Forbidden(
                "invalid or expired playback signature".into(),
            ));
        }
    }

    // 2. Direct Emby server request (P0 #3: allows Emby ffprobe/media-info probing on `.strm` URLs)
    if authed_method.is_none() && is_direct_emby_server_request(state, headers, peer_addr).await {
        authed_method = Some("direct_emby_server");
        verified_uid.clear();
    }

    // 3. Bearer JWT (Admin or Emby User Portal)
    if authed_method.is_none() {
        let jwt_candidate = extract_bearer_header(headers)
            .or_else(|| extract_query_param_ci(query, &["token"]));
        if let Some(tok) = jwt_candidate
            && let Ok(claims) = decode_token(&state.jwt_secret(), &tok)
        {
            if claims.role == "admin" {
                authed_method = Some("admin_jwt");
                verified_uid = claimed_uid.clone();
                is_admin_bypass = claimed_uid.is_empty();
            } else if claims.role == "user" && !claims.emby_user_id.trim().is_empty() {
                authed_method = Some("user_jwt");
                verified_uid = claims.emby_user_id.clone();
            }
        }
    }

    // 4. Emby API key / Token or webhook API key
    if authed_method.is_none()
        && let Some(tok) = extract_emby_token(headers, query)
    {
        let (primary_url, primary_key, additional, webhook_key) = {
            let cfg = state.config.read();
            let add: Vec<(String, String)> = cfg
                .emby
                .additional_servers
                .iter()
                .filter(|s| s.enabled)
                .map(|s| (s.url.clone(), s.api_key.clone()))
                .collect();
            (
                cfg.emby.url.clone(),
                cfg.emby.api_key.clone(),
                add,
                cfg.system.webhook_api_key.clone(),
            )
        };

        let matches_emby_api_key = (!primary_key.trim().is_empty()
            && constant_time_eq(tok.as_bytes(), primary_key.trim().as_bytes()))
            || additional.iter().any(|(_, k)| {
                !k.trim().is_empty() && constant_time_eq(tok.as_bytes(), k.trim().as_bytes())
            });

        if matches_emby_api_key {
            authed_method = Some("emby_api_key");
            verified_uid = claimed_uid.clone();
        } else if !webhook_key.trim().is_empty()
            && constant_time_eq(tok.as_bytes(), webhook_key.trim().as_bytes())
        {
            authed_method = Some("webhook_api_key");
            verified_uid = claimed_uid.clone();
        } else if !primary_url.trim().is_empty()
            && let Some(uid) = verify_emby_token_for_upstream(
                state,
                &primary_url,
                &primary_key,
                &tok,
                (!claimed_uid.is_empty()).then_some(claimed_uid.as_str()),
                device_id.as_deref(),
            )
            .await
        {
            // P0 #7: NEVER fall back to unverified `claimed_uid` when upstream returned empty uid!
            authed_method = Some("emby_token");
            verified_uid = uid;
        } else {
            for (extra_url, extra_key) in &additional {
                if !extra_url.trim().is_empty()
                    && let Some(uid) = verify_emby_token_for_upstream(
                        state,
                        extra_url,
                        extra_key,
                        &tok,
                        (!claimed_uid.is_empty()).then_some(claimed_uid.as_str()),
                        device_id.as_deref(),
                    )
                    .await
                {
                    authed_method = Some("emby_token");
                    verified_uid = uid;
                    break;
                }
            }
        }
    }

    // 5. Optional explicit compatibility open mode (default: strict auth enforced!)
    if authed_method.is_none() {
        let compat_open = {
            let cfg = state.config.read();
            is_playback_auth_compat_open(&cfg)
        };
        if compat_open {
            authed_method = Some("compat_open");
            verified_uid = claimed_uid.clone();
        } else {
            return Err(PlaybackAuthRejection::Unauthorized(
                "playback authentication required (valid HMAC sig+exp, Emby token/api_key, or JWT)"
                    .into(),
            ));
        }
    }

    let method = authed_method.unwrap_or("unknown").to_owned();
    if is_admin_bypass || verified_uid.trim().is_empty() {
        return Ok(PlaybackAuthIdentity {
            method,
            emby_user_id: String::new(),
            emby_user_name: String::new(),
            emby_group_id: String::new(),
            normalized_path,
        });
    }

    // 6. Enforce local Emby user expiry & ban checks and enrich real user_name / group_id
    match check_emby_user_playback_access(state, &verified_uid).await {
        EmbyUserAccessStatus::Allowed {
            user_id,
            user_name,
            group_id,
        } => Ok(PlaybackAuthIdentity {
            method,
            emby_user_id: user_id,
            emby_user_name: user_name,
            emby_group_id: group_id,
            normalized_path,
        }),
        EmbyUserAccessStatus::Expired {
            user_id,
            user_name,
            reason,
        } => Err(PlaybackAuthRejection::Expired {
            user_id,
            user_name,
            reason,
        }),
        EmbyUserAccessStatus::Banned {
            user_id,
            user_name,
            reason,
        } => Err(PlaybackAuthRejection::Banned {
            user_id,
            user_name,
            reason,
        }),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn go_jwt_without_sub_or_iat_decodes_cleanly() {
        let secret = "test-go-compat-secret";
        let exp = (Utc::now() + ChronoDuration::hours(24)).timestamp() as usize;
        // Exact Go `sessionClaims` JSON structure (no `sub`, no `iat`)
        let go_claims = json!({
            "user": "admin",
            "role": "admin",
            "exp": exp
        });
        let tok = encode(
            &Header::default(),
            &go_claims,
            &EncodingKey::from_secret(secret.as_bytes()),
        )
        .unwrap();

        let decoded = decode_token(secret, &tok).unwrap();
        assert_eq!(decoded.role, "admin");
        assert_eq!(decoded.user, "admin");
        assert_eq!(decoded.sub, "admin");
        assert_eq!(decoded.iat, 0);

        // User portal Go JWT
        let go_user = json!({
            "user": "alice",
            "role": "user",
            "emby_user_id": "emby-u-77",
            "exp": exp
        });
        let utok = encode(
            &Header::default(),
            &go_user,
            &EncodingKey::from_secret(secret.as_bytes()),
        )
        .unwrap();
        let udecoded = decode_token(secret, &utok).unwrap();
        assert_eq!(udecoded.role, "user");
        assert_eq!(udecoded.emby_user_id, "emby-u-77");
        assert_eq!(udecoded.sub, "emby-u-77");
        assert_eq!(udecoded.user, "alice");
    }

    #[test]
    fn playback_hmac_sign_and_verify_supports_double_encoded_path_and_expiry() {
        let secret = b"super-secret-strm-key-32-bytes!!";
        let signed = sign_playback_url(
            secret,
            "http://example.com:2083/strm/api/302?storage=115&path=%2FMovies%2FDune.mkv",
            "emby-42",
            3600,
        );
        let parsed = Url::parse(&signed).unwrap();
        let params: std::collections::HashMap<String, String> =
            parsed.query_pairs().into_owned().collect();

        assert_eq!(params.get("uid").map(String::as_str), Some("emby-42"));
        let verified = verify_playback_hmac(
            secret,
            params.get("storage").map(String::as_str).unwrap_or(""),
            params.get("pickcode").map(String::as_str).unwrap_or(""),
            params.get("path").map(String::as_str).unwrap_or(""),
            params.get("uid").map(String::as_str).unwrap_or(""),
            params.get("exp").map(String::as_str).unwrap_or(""),
            params.get("sig").map(String::as_str).unwrap_or(""),
        );
        assert_eq!(verified.as_deref(), Some("/Movies/Dune.mkv"));

        // Tampered path must fail
        let bad = verify_playback_hmac(
            secret,
            "115",
            "",
            "/Movies/Other.mkv",
            "emby-42",
            params.get("exp").unwrap(),
            params.get("sig").unwrap(),
        );
        assert!(bad.is_none());

        // Expired timestamp must fail
        let past_exp = Utc::now().timestamp() - 10;
        let past_sig = compute_playback_hmac(secret, "115", "pc1", "", "u1", past_exp);
        assert!(
            verify_playback_hmac(secret, "115", "pc1", "", "u1", &past_exp.to_string(), &past_sig)
                .is_none()
        );
    }

    #[test]
    fn public_rate_limiter_enforces_window() {
        let limiter = PublicRateLimiter::new();
        assert!(limiter.allow("login", "1.2.3.4", 2, Duration::from_secs(60)));
        assert!(limiter.allow("login", "1.2.3.4", 2, Duration::from_secs(60)));
        assert!(!limiter.allow("login", "1.2.3.4", 2, Duration::from_secs(60)));
        // Different IP is unaffected
        assert!(limiter.allow("login", "5.6.7.8", 2, Duration::from_secs(60)));
    }

    #[test]
    fn direct_emby_server_ip_matching_handles_loopback_dns_and_docker_hairpin() {
        // Loopback IPv4, IPv6, and IPv4-mapped IPv6 always match
        assert!(is_direct_emby_server_ip_match(
            "127.0.0.1".parse().unwrap(),
            &[],
            &[],
            false,
            &[]
        ));
        assert!(is_direct_emby_server_ip_match(
            "::1".parse().unwrap(),
            &[],
            &[],
            false,
            &[]
        ));
        assert!(is_direct_emby_server_ip_match(
            "::ffff:127.0.0.1".parse().unwrap(),
            &[],
            &[],
            false,
            &[]
        ));

        // Matches resolved Emby server IP
        let emby_ip: IpAddr = "192.168.1.50".parse().unwrap();
        assert!(is_direct_emby_server_ip_match(
            emby_ip,
            &["emby.lan".into()],
            &[emby_ip],
            false,
            &[]
        ));
        // Unrelated LAN client rejected
        assert!(!is_direct_emby_server_ip_match(
            "192.168.1.99".parse().unwrap(),
            &["emby.lan".into()],
            &[emby_ip],
            false,
            &[]
        ));

        // Container hairpin NAT via default gateway when Emby is private non-loopback
        let gw: IpAddr = "172.17.0.1".parse().unwrap();
        assert!(is_direct_emby_server_ip_match(
            gw,
            &["192.168.1.50".into()],
            &[emby_ip],
            true,
            &[gw]
        ));

        // Docker bridge peer when Emby points at host.docker.internal
        assert!(is_direct_emby_server_ip_match(
            "172.18.0.2".parse().unwrap(),
            &["host.docker.internal".into()],
            &[],
            false,
            &[]
        ));
    }
}
