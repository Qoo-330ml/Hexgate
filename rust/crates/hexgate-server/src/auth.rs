//! Authentication & authorization: Argon2 password hashing + HS256 JWT tokens.

use argon2::password_hash::SaltString;
use argon2::{Argon2, PasswordHash, PasswordHasher, PasswordVerifier};
use axum::extract::FromRequestParts;
use axum::http::request::Parts;
use axum::http::{header, StatusCode};
use axum::Json;
use chrono::{Duration, Utc};
use jsonwebtoken::{decode, encode, DecodingKey, EncodingKey, Header, Validation};
use rand::rngs::OsRng;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::state::AppState;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct JwtClaims {
    pub sub: String,
    #[serde(default)]
    pub user: String,
    pub role: String,
    #[serde(default)]
    pub emby_user_id: String,
    pub exp: usize,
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

pub fn issue_token(secret: &str, subject: &str, role: &str, ttl_hours: i64) -> Result<String, String> {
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
        exp: (now + Duration::hours(ttl_hours.max(1))).timestamp() as usize,
    };
    encode(
        &Header::default(),
        &claims,
        &EncodingKey::from_secret(secret.as_bytes()),
    )
    .map_err(|e| format!("jwt encode error: {e}"))
}

pub fn issue_user_token(
    secret: &str,
    emby_user_id: &str,
    emby_user_name: &str,
    ttl_hours: i64,
) -> Result<String, String> {
    let now = Utc::now();
    let claims = JwtClaims {
        sub: emby_user_id.to_owned(),
        user: if emby_user_name.trim().is_empty() {
            emby_user_id.to_owned()
        } else {
            emby_user_name.trim().to_owned()
        },
        role: "user".to_owned(),
        emby_user_id: emby_user_id.to_owned(),
        iat: now.timestamp() as usize,
        exp: (now + Duration::hours(ttl_hours.max(1))).timestamp() as usize,
    };
    encode(
        &Header::default(),
        &claims,
        &EncodingKey::from_secret(secret.as_bytes()),
    )
    .map_err(|e| format!("jwt encode error: {e}"))
}

pub fn decode_token(secret: &str, token: &str) -> Result<JwtClaims, String> {
    decode::<JwtClaims>(
        token,
        &DecodingKey::from_secret(secret.as_bytes()),
        &Validation::default(),
    )
    .map(|data| data.claims)
    .map_err(|e| format!("jwt decode error: {e}"))
}

pub fn extract_bearer_header(headers: &axum::http::HeaderMap) -> Option<String> {
    if let Some(auth) = headers.get(header::AUTHORIZATION)
        && let Ok(s) = auth.to_str()
        && let Some(tok) = s.strip_prefix("Bearer ").or_else(|| s.strip_prefix("bearer "))
    {
        let t = tok.trim();
        if !t.is_empty() {
            return Some(t.to_owned());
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
    if parts.uri.path() == "/api/events"
        && let Some(query) = parts.uri.query()
    {
        for pair in query.split('&') {
            if let Some(val) = pair.strip_prefix("token=")
                && !val.is_empty()
            {
                return Some(
                    urlencoding::decode(val)
                        .map(|c| c.into_owned())
                        .unwrap_or_else(|_| val.to_owned()),
                );
            }
        }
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
