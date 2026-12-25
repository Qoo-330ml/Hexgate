//! Authentication & authorization: Argon2 password hashing + HS256 JWT tokens.

use argon2::password_hash::SaltString;
use argon2::{Argon2, PasswordHash, PasswordHasher, PasswordVerifier};
use axum::extract::FromRequestParts;
use axum::http::request::Parts;
use axum::http::{header, StatusCode};
use chrono::{Duration, Utc};
use jsonwebtoken::{decode, encode, DecodingKey, EncodingKey, Header, Validation};
use rand::rngs::OsRng;
use serde::{Deserialize, Serialize};

use crate::state::AppState;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct JwtClaims {
    pub sub: String,
    pub role: String,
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
        !stored.is_empty() && plain == stored
    }
}

pub fn issue_token(secret: &str, subject: &str, role: &str, ttl_hours: i64) -> Result<String, String> {
    let now = Utc::now();
    let claims = JwtClaims {
        sub: subject.to_owned(),
        role: role.to_owned(),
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

fn extract_bearer_or_query(parts: &Parts) -> Option<String> {
    if let Some(auth) = parts.headers.get(header::AUTHORIZATION) {
        if let Ok(s) = auth.to_str() {
            if let Some(tok) = s.strip_prefix("Bearer ").or_else(|| s.strip_prefix("bearer ")) {
                let t = tok.trim();
                if !t.is_empty() {
                    return Some(t.to_owned());
                }
            }
        }
    }
    if let Some(query) = parts.uri.query() {
        for pair in query.split('&') {
            if let Some(val) = pair.strip_prefix("token=") {
                if !val.is_empty() {
                    return Some(
                        urlencoding::decode(val)
                            .map(|c| c.into_owned())
                            .unwrap_or_else(|_| val.to_owned()),
                    );
                }
            }
        }
    }
    None
}

/// Axum extractor enforcing an authenticated Admin JWT.
#[derive(Debug, Clone)]
pub struct AdminAuth(pub JwtClaims);

impl FromRequestParts<AppState> for AdminAuth {
    type Rejection = (StatusCode, &'static str);

    async fn from_request_parts(
        parts: &mut Parts,
        state: &AppState,
    ) -> Result<Self, Self::Rejection> {
        let token = extract_bearer_or_query(parts)
            .ok_or((StatusCode::UNAUTHORIZED, "missing bearer token"))?;
        let claims = decode_token(&state.jwt_secret, &token)
            .map_err(|_| (StatusCode::UNAUTHORIZED, "invalid or expired token"))?;
        if claims.role != "admin" {
            return Err((StatusCode::FORBIDDEN, "admin role required"));
        }
        Ok(Self(claims))
    }
}

/// Axum extractor enforcing any valid user or admin JWT (used by `/api/my/*`).
#[derive(Debug, Clone)]
pub struct UserAuth(pub JwtClaims);

impl FromRequestParts<AppState> for UserAuth {
    type Rejection = (StatusCode, &'static str);

    async fn from_request_parts(
        parts: &mut Parts,
        state: &AppState,
    ) -> Result<Self, Self::Rejection> {
        let token = extract_bearer_or_query(parts)
            .ok_or((StatusCode::UNAUTHORIZED, "missing bearer token"))?;
        let claims = decode_token(&state.jwt_secret, &token)
            .map_err(|_| (StatusCode::UNAUTHORIZED, "invalid or expired token"))?;
        Ok(Self(claims))
    }
}
