//! Auth, session, SSE events, user preferences, profile/avatar/password, dashboard overview,
//! optimistic-lock config, real proxy probe, paginated logs/anomalies/export, 115 debug,
//! host metadata, WeChat Work callback, and shortcut APIs.

use std::collections::HashSet;
use std::convert::Infallible;
use std::net::{IpAddr, SocketAddr, UdpSocket};
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

use axum::body::Bytes;
use axum::extract::{ConnectInfo, FromRequestParts, Path, Query, State};
use axum::http::request::Parts;
use axum::http::{header, HeaderMap, HeaderValue, StatusCode};
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use chrono::{Datelike, Duration as ChronoDuration, Local, NaiveDate, Utc};
use futures_util::stream::Stream;
use hexgate_core::config::{AdminConfig, GoNotificationConfig, MASKED_SECRET_SENTINEL};
use hexgate_core::hexlog::{format_narrative_export, HexLogExportEntry};
use hexgate_core::{HexError, HexgateConfig};
use hexgate_db::SystemLogQuery;
use hexgate_services::{
    decrypt_wechat_work_callback, extract_wechat_work_xml_encrypt, NotificationChannel,
    NotificationMessage, TestNotificationRequest,
};
use hexgate_sources::SearchQuery;
use serde::Deserialize;
use serde_json::{json, Value};
use sha2::{Digest as _, Sha256};
use uuid::Uuid;

use crate::auth::{
    constant_time_eq, extract_bearer_header, extract_client_ip, hash_password, issue_admin_token,
    verify_password, AdminAuth,
};
use crate::routes::{api_err, api_ok, verify_webhook_or_admin};
use crate::state::AppState;

const CONFIG_REVISION_HEADER: &str = "x-hexgate-config-revision";
const MAX_AVATAR_BYTES: usize = 5 * 1024 * 1024;
const MAX_PREF_VALUE_BYTES: usize = 64 * 1024;
const MAX_WECOM_CALLBACK_BODY_BYTES: usize = 2 * 1024 * 1024;
const EMBY_STATS_CACHE_TTL: Duration = Duration::from_secs(45);
const EMBY_STATS_FAILURE_TTL: Duration = Duration::from_secs(30);

static PROCESS_STARTED_AT: OnceLock<Instant> = OnceLock::new();
static DEBUG_115_ENABLED: AtomicBool = AtomicBool::new(false);

fn process_uptime_secs() -> u64 {
    PROCESS_STARTED_AT
        .get_or_init(Instant::now)
        .elapsed()
        .as_secs()
}

/// Optional peer `SocketAddr` extractor that works in both live TCP servers and `oneshot` tests.
struct OptionalPeerAddr(Option<SocketAddr>);

impl<S: Send + Sync> FromRequestParts<S> for OptionalPeerAddr {
    type Rejection = Infallible;

    async fn from_request_parts(parts: &mut Parts, _state: &S) -> Result<Self, Self::Rejection> {
        let addr = parts
            .extensions
            .get::<ConnectInfo<SocketAddr>>()
            .map(|c| c.0);
        Ok(Self(addr))
    }
}

pub fn routes() -> Router<AppState> {
    let _ = PROCESS_STARTED_AT.get_or_init(Instant::now);
    Router::new()
        .route("/healthz", get(healthz))
        .route("/api/login", post(admin_login))
        .route("/api/session", get(get_session))
        .route("/api/events", get(sse_events))
        .route("/api/profile", get(get_profile).put(put_profile))
        .route("/api/profile/avatar", post(upload_profile_avatar))
        .route("/api/profile/password", put(update_profile_password))
        .route(
            "/api/user/preferences",
            get(list_user_preferences).put(put_user_preferences_bulk),
        )
        .route(
            "/api/user/preferences/{key}",
            get(get_user_preference)
                .put(put_user_preference)
                .delete(delete_user_preference),
        )
        .route("/api/dashboard/overview", get(dashboard_overview))
        .route("/api/config", get(get_config).put(update_config))
        .route("/api/config/proxy/test", post(test_config_proxy))
        .route("/api/notification/test", post(test_notification))
        .route("/api/system/host", get(get_system_host))
        .route("/api/logs", get(list_logs))
        .route("/api/logs/categories", get(list_log_categories))
        .route("/api/logs/anomalies", get(list_log_anomalies))
        .route("/api/logs/export", get(export_logs))
        .route("/api/logs/clear", post(clear_logs))
        .route("/api/debug/115", get(get_debug_115).post(set_debug_115))
        .route("/api/ip/{ip}", get(lookup_ip))
        .route(
            "/api/wechatwork/callback/{index}",
            get(wechatwork_callback_get).post(wechatwork_callback_post),
        )
        .route("/api/shortcut/search", get(shortcut_search))
        .route("/api/shortcut/transfer", post(shortcut_transfer))
        .route("/api/shortcut/token/rotate", post(rotate_shortcut_token))
        .route("/api/shortcut/token", delete(revoke_shortcut_token))
}

async fn healthz(State(state): State<AppState>) -> Response {
    api_ok(json!({
        "status": "ok",
        "engine": "hexgate-rs",
        "version": env!("CARGO_PKG_VERSION"),
        "uptime_seconds": process_uptime_secs(),
        "pool": state.pool115.stats(),
    }))
}

// =============================================================================
// Admin Login & Session
// =============================================================================

#[derive(Deserialize)]
struct LoginReq {
    username: String,
    password: String,
}

async fn admin_login(
    State(state): State<AppState>,
    OptionalPeerAddr(peer_addr): OptionalPeerAddr,
    headers: HeaderMap,
    Json(req): Json<LoginReq>,
) -> Response {
    let cfg = state.config_snapshot();
    let client_ip = extract_client_ip(&cfg, &headers, peer_addr);
    if let Err(rejected) = state.rate_limiter.check_login(&client_ip) {
        state.emit_system_log(
            "warn",
            "system",
            format!("管理员登录频率超限（来源 IP {client_ip}）"),
            Some(json!({
                "action": "auth.login_rate_limited",
                "username": req.username,
                "client_ip": client_ip,
            })),
        );
        return rejected.into_response();
    }

    let expected_user = cfg.server.admin_username.clone();
    let expected_pass = cfg.server.admin_password.clone();
    let alt_admin_pass = cfg
        .admin
        .as_ref()
        .map(|a| a.password.clone())
        .unwrap_or_default();

    let user_ok = constant_time_eq(req.username.as_bytes(), expected_user.as_bytes());
    let pass_ok = verify_password(&req.password, &expected_pass)
        || (!alt_admin_pass.is_empty() && verify_password(&req.password, &alt_admin_pass));

    if !user_ok || !pass_ok {
        state.emit_system_log(
            "warn",
            "system",
            format!(
                "管理员账号「{}」登录失败（用户名或密码错误），来源 IP {}",
                if req.username.trim().is_empty() {
                    "空"
                } else {
                    req.username.trim()
                },
                if client_ip.is_empty() {
                    "unknown"
                } else {
                    &client_ip
                }
            ),
            Some(json!({
                "action": "auth.login_failed",
                "username": req.username,
                "client_ip": client_ip,
            })),
        );
        return api_err(StatusCode::UNAUTHORIZED, "用户名或密码错误");
    }

    match issue_admin_token(&state.jwt_secret(), &req.username) {
        Ok(token) => {
            state.emit_system_log(
                "success",
                "system",
                format!(
                    "管理员「{}」已登录管理控制台（来源 IP {}）",
                    req.username,
                    if client_ip.is_empty() {
                        "local"
                    } else {
                        &client_ip
                    }
                ),
                Some(json!({
                    "action": "auth.login_ok",
                    "username": req.username,
                    "client_ip": client_ip,
                })),
            );
            api_ok(json!({
                "token": token,
                "user": req.username,
                "username": req.username,
                "role": "admin",
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    }
}

async fn get_session(AdminAuth(claims): AdminAuth) -> Response {
    let user = if claims.user.is_empty() {
        claims.sub.clone()
    } else {
        claims.user.clone()
    };
    api_ok(json!({
        "authenticated": true,
        "user": user,
        "username": claims.sub,
        "role": claims.role,
        "emby_user_id": claims.emby_user_id,
    }))
}

// =============================================================================
// Profile, Avatar Upload & Password Update
// =============================================================================

fn resolve_avatars_dir(state: &AppState) -> PathBuf {
    if let Ok(env_dir) = std::env::var("HEXGATE_AVATARS_DIR")
        && !env_dir.trim().is_empty()
    {
        return PathBuf::from(env_dir.trim());
    }
    let legacy = PathBuf::from("data/uploads/avatars");
    if legacy.is_dir() {
        return legacy;
    }
    state.data_dir().join("avatars")
}

fn sanitize_theme(raw: &str) -> String {
    match raw.trim().to_ascii_lowercase().as_str() {
        "light" => "light".to_owned(),
        "system" => "system".to_owned(),
        _ => "dark".to_owned(),
    }
}

fn limit_chars(value: &str, max_chars: usize) -> String {
    value.trim().chars().take(max_chars).collect()
}

fn is_valid_email(email: &str) -> bool {
    let s = email.trim();
    if s.is_empty() {
        return true;
    }
    let Some((local, domain)) = s.split_once('@') else {
        return false;
    };
    !local.is_empty()
        && !domain.is_empty()
        && domain.contains('.')
        && !s.chars().any(char::is_whitespace)
}

fn decode_base64_flex(input: &str) -> Result<Vec<u8>, String> {
    let cleaned: Vec<u8> = input
        .bytes()
        .filter(|b| !b.is_ascii_whitespace())
        .collect();
    if cleaned.is_empty() {
        return Err("empty base64 payload".into());
    }
    let mut out = Vec::with_capacity(cleaned.len() * 3 / 4);
    let mut buf: u32 = 0;
    let mut bits: u8 = 0;
    for b in cleaned {
        if b == b'=' {
            break;
        }
        let val: u8 = match b {
            b'A'..=b'Z' => b - b'A',
            b'a'..=b'z' => b - b'a' + 26,
            b'0'..=b'9' => b - b'0' + 52,
            b'+' | b'-' => 62,
            b'/' | b'_' => 63,
            _ => return Err("invalid base64 character".into()),
        };
        buf = (buf << 6) | u32::from(val);
        bits += 6;
        if bits >= 8 {
            bits -= 8;
            out.push(((buf >> bits) & 0xff) as u8);
        }
    }
    Ok(out)
}

fn detect_image_ext(content_type_or_name: &str, bytes: &[u8]) -> &'static str {
    let low = content_type_or_name.to_ascii_lowercase();
    if low.contains("png") || bytes.starts_with(b"\x89PNG\r\n\x1a\n") {
        ".png"
    } else if low.contains("webp")
        || (bytes.len() >= 12 && &bytes[0..4] == b"RIFF" && &bytes[8..12] == b"WEBP")
    {
        ".webp"
    } else if low.contains("gif") || bytes.starts_with(b"GIF8") {
        ".gif"
    } else if low.contains("jpeg") || low.contains("jpg") || bytes.starts_with(&[0xff, 0xd8, 0xff])
    {
        ".jpg"
    } else {
        ".png"
    }
}

fn save_avatar_bytes(
    state: &AppState,
    bytes: &[u8],
    hint: &str,
) -> Result<(String, String), String> {
    if bytes.is_empty() {
        return Err("头像文件不能为空".into());
    }
    if bytes.len() > MAX_AVATAR_BYTES {
        return Err("头像文件不能超过 5 MB".into());
    }
    let ext = detect_image_ext(hint, bytes);
    let digest = hex::encode(Sha256::digest(bytes));
    let filename = format!("{}{}", &digest[..32], ext);
    let dir = resolve_avatars_dir(state);
    std::fs::create_dir_all(&dir).map_err(|e| format!("创建头像目录失败: {e}"))?;
    let target = dir.join(&filename);
    std::fs::write(&target, bytes).map_err(|e| format!("保存头像文件失败: {e}"))?;
    Ok((format!("/uploads/avatars/{filename}"), filename))
}

fn save_avatar_from_data_url(state: &AppState, data_url: &str) -> Result<(String, String), String> {
    let trimmed = data_url.trim();
    if !trimmed.starts_with("data:image/") {
        return Err("不是有效的图片 data URL".into());
    }
    let Some((header_part, b64_part)) = trimmed.split_once(',') else {
        return Err("无效的 data URL 格式".into());
    };
    let decoded = decode_base64_flex(b64_part)?;
    save_avatar_bytes(state, &decoded, header_part)
}

fn extract_multipart_file(content_type: &str, body: &[u8]) -> Result<(Vec<u8>, String), String> {
    let boundary = content_type
        .split(';')
        .map(str::trim)
        .find_map(|part| {
            let (k, v) = part.split_once('=')?;
            k.trim()
                .eq_ignore_ascii_case("boundary")
                .then(|| v.trim().trim_matches('"').to_owned())
        })
        .filter(|b| !b.is_empty())
        .ok_or_else(|| "multipart/form-data 缺少 boundary".to_owned())?;

    let delim = format!("--{boundary}");
    let delim_bytes = delim.as_bytes();

    let mut pos = 0usize;
    while let Some(rel) = find_subslice(&body[pos..], delim_bytes) {
        let mut part_start = pos + rel + delim_bytes.len();
        if body[part_start..].starts_with(b"--") {
            break;
        }
        if body[part_start..].starts_with(b"\r\n") {
            part_start += 2;
        } else if body[part_start..].starts_with(b"\n") {
            part_start += 1;
        }

        let next_delim_rel = find_subslice(&body[part_start..], delim_bytes)
            .ok_or_else(|| "multipart 报文不完整".to_owned())?;
        let mut part_end = part_start + next_delim_rel;
        if part_end >= 2 && &body[part_end - 2..part_end] == b"\r\n" {
            part_end -= 2;
        } else if part_end >= 1 && body[part_end - 1] == b'\n' {
            part_end -= 1;
        }

        let part = &body[part_start..part_end];
        let header_split = find_subslice(part, b"\r\n\r\n")
            .map(|idx| (idx, 4))
            .or_else(|| find_subslice(part, b"\n\n").map(|idx| (idx, 2)));
        if let Some((h_end, sep_len)) = header_split {
            let headers_text = String::from_utf8_lossy(&part[..h_end]).to_string();
            let payload = &part[h_end + sep_len..];
            let lower = headers_text.to_ascii_lowercase();
            if lower.contains("filename=")
                || lower.contains("name=\"file\"")
                || lower.contains("name=\"avatar\"")
                || lower.contains("content-type: image/")
            {
                return Ok((payload.to_vec(), headers_text));
            }
        }
        pos = part_start + next_delim_rel;
    }
    Err("未在 multipart 请求中找到头像文件字段".into())
}

fn find_subslice(haystack: &[u8], needle: &[u8]) -> Option<usize> {
    if needle.is_empty() || needle.len() > haystack.len() {
        return None;
    }
    haystack.windows(needle.len()).position(|w| w == needle)
}

fn profile_response_json(cfg: &HexgateConfig, fallback_user: &str) -> Value {
    let admin_user = if !cfg.server.admin_username.trim().is_empty() {
        cfg.server.admin_username.trim().to_owned()
    } else if let Some(ref a) = cfg.admin
        && !a.user.trim().is_empty()
    {
        a.user.trim().to_owned()
    } else {
        fallback_user.to_owned()
    };
    let display_name = if !cfg.profile.nickname.trim().is_empty() {
        cfg.profile.nickname.trim().to_owned()
    } else {
        admin_user.clone()
    };
    let avatar_url = if !cfg.profile.avatar_url.trim().is_empty() {
        cfg.profile.avatar_url.trim().to_owned()
    } else {
        "/avater.jpg".to_owned()
    };
    let theme = sanitize_theme(&cfg.profile.theme);

    json!({
        "data": {
            "display_name": display_name,
            "nickname": display_name,
            "email": cfg.profile.email.trim(),
            "avatar_url": avatar_url,
            "bio": cfg.profile.bio.trim(),
            "theme": theme,
            "ui_theme": "default",
        },
        "default_avatar_url": "/avater.jpg",
        "admin": {
            "user": admin_user,
            "password": "",
        },
        "username": admin_user,
        "role": "admin",
    })
}

async fn get_profile(AdminAuth(claims): AdminAuth, State(state): State<AppState>) -> Response {
    let cfg = state.config_snapshot();
    let prefs: Vec<_> = state
        .store
        .list_user_preferences(&claims.sub)
        .await
        .unwrap_or_default()
        .into_iter()
        .filter(|row| !is_reserved_pref_key(&row.pref_key))
        .collect();
    let mut body = profile_response_json(&cfg, &claims.sub);
    if let Some(obj) = body.as_object_mut() {
        obj.insert("preferences".into(), json!(prefs));
    }
    api_ok(body)
}

#[derive(Deserialize, Default)]
struct ProfilePatchData {
    #[serde(default, alias = "nickname")]
    display_name: Option<String>,
    #[serde(default)]
    email: Option<String>,
    #[serde(default)]
    avatar_url: Option<String>,
    #[serde(default)]
    bio: Option<String>,
    #[serde(default)]
    theme: Option<String>,
    #[serde(default)]
    ui_theme: Option<String>,
}

#[derive(Deserialize, Default)]
struct AdminPatchData {
    #[serde(default)]
    user: String,
    #[serde(default)]
    password: String,
}

#[derive(Deserialize)]
struct PutProfileReq {
    #[serde(default)]
    data: Option<ProfilePatchData>,
    #[serde(default)]
    admin: Option<AdminPatchData>,
    // Legacy flat fields fallback
    #[serde(default)]
    display_name: Option<String>,
    #[serde(default)]
    nickname: Option<String>,
    #[serde(default)]
    email: Option<String>,
    #[serde(default)]
    avatar_url: Option<String>,
    #[serde(default)]
    bio: Option<String>,
    #[serde(default)]
    theme: Option<String>,
}

async fn put_profile(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<PutProfileReq>,
) -> Response {
    let mut cfg = state.config_snapshot();
    let patch = req.data.unwrap_or(ProfilePatchData {
        display_name: req.display_name.or(req.nickname),
        email: req.email,
        avatar_url: req.avatar_url,
        bio: req.bio,
        theme: req.theme,
        ui_theme: None,
    });

    if let Some(name) = patch.display_name {
        cfg.profile.nickname = limit_chars(&name, 64);
    }
    if let Some(email) = patch.email {
        let clean = limit_chars(&email, 254);
        if !is_valid_email(&clean) {
            return api_err(StatusCode::BAD_REQUEST, "邮箱格式不正确");
        }
        cfg.profile.email = clean;
    }
    if let Some(bio) = patch.bio {
        cfg.profile.bio = limit_chars(&bio, 512);
    }
    if let Some(theme) = patch.theme {
        cfg.profile.theme = sanitize_theme(&theme);
    }
    if patch.ui_theme.is_some() {
        cfg.profile.ui_theme = "default".to_owned();
    }
    if let Some(avatar_raw) = patch.avatar_url {
        let trimmed = avatar_raw.trim();
        if trimmed.starts_with("data:image/") {
            match save_avatar_from_data_url(&state, trimmed) {
                Ok((url, _)) => cfg.profile.avatar_url = url,
                Err(e) => {
                    state.emit_system_log(
                        "warn",
                        "system",
                        format!("保存管理员头像文件失败: {e}"),
                        None,
                    );
                    return api_err(StatusCode::BAD_REQUEST, format!("头像保存失败: {e}"));
                }
            }
        } else {
            cfg.profile.avatar_url = limit_chars(trimmed, 2048);
        }
    }

    if let Some(admin_patch) = req.admin {
        let next_user = limit_chars(&admin_patch.user, 64);
        if !next_user.is_empty() {
            cfg.server.admin_username = next_user.clone();
            cfg.admin.get_or_insert_with(AdminConfig::default).user = next_user;
        }
        let raw_pw = admin_patch.password.trim();
        if !raw_pw.is_empty() && raw_pw != MASKED_SECRET_SENTINEL {
            if raw_pw.len() > 128 {
                return api_err(StatusCode::BAD_REQUEST, "密码长度不能超过 128 位");
            }
            let hashed = match hash_password(raw_pw) {
                Ok(h) => h,
                Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
            };
            cfg.server.admin_password = hashed.clone();
            let admin = cfg.admin.get_or_insert_with(|| AdminConfig {
                user: cfg.server.admin_username.clone(),
                ..Default::default()
            });
            admin.user = cfg.server.admin_username.clone();
            admin.password = hashed;
        }
    }

    if let Err(e) = state.persist_config(None, cfg.clone()) {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }

    state.emit_system_log("success", "system", "管理员个人信息已更新并保存", None);
    let mut resp = profile_response_json(&cfg, &claims.sub);
    if let Some(obj) = resp.as_object_mut() {
        obj.insert("updated".into(), json!(true));
        obj.insert("message".into(), json!("个人信息已保存"));
    }
    api_ok(resp)
}

#[derive(Deserialize)]
struct AvatarBase64Req {
    #[serde(default, alias = "data_url", alias = "avatar_url")]
    avatar: String,
    #[serde(default)]
    base64: String,
    #[serde(default)]
    content_type: String,
    #[serde(default)]
    filename: String,
}

async fn upload_profile_avatar(
    _auth: AdminAuth,
    State(state): State<AppState>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let ct = headers
        .get(header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_owned();
    let ct_lower = ct.to_ascii_lowercase();

    let saved = if ct_lower.starts_with("multipart/form-data") {
        match extract_multipart_file(&ct, &body) {
            Ok((file_bytes, part_headers)) => save_avatar_bytes(&state, &file_bytes, &part_headers),
            Err(e) => Err(e),
        }
    } else if ct_lower.starts_with("image/") {
        save_avatar_bytes(&state, &body, &ct_lower)
    } else {
        match serde_json::from_slice::<AvatarBase64Req>(&body) {
            Ok(req) => {
                if req.avatar.trim().starts_with("data:image/") {
                    save_avatar_from_data_url(&state, &req.avatar)
                } else if !req.base64.trim().is_empty() {
                    let hint = format!("{} {}", req.content_type, req.filename);
                    decode_base64_flex(&req.base64)
                        .and_then(|bytes| save_avatar_bytes(&state, &bytes, &hint))
                } else if !req.avatar.trim().is_empty() {
                    let hint = format!("{} {}", req.content_type, req.filename);
                    decode_base64_flex(&req.avatar)
                        .and_then(|bytes| save_avatar_bytes(&state, &bytes, &hint))
                } else {
                    Err("请提供 multipart 头像文件或 base64/data_url 图片数据".into())
                }
            }
            Err(_) => {
                let text = String::from_utf8_lossy(&body);
                if text.trim().starts_with("data:image/") {
                    save_avatar_from_data_url(&state, text.trim())
                } else {
                    Err("不支持的头像上传格式，请使用 multipart/form-data 或 JSON base64".into())
                }
            }
        }
    };

    let (avatar_url, filename) = match saved {
        Ok(pair) => pair,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e),
    };

    let mut cfg = state.config_snapshot();
    cfg.profile.avatar_url = avatar_url.clone();
    if let Err(e) = state.persist_config(None, cfg) {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }

    state.emit_system_log(
        "success",
        "system",
        format!("管理员头像已更新：{avatar_url}"),
        None,
    );
    api_ok(json!({
        "avatar_url": avatar_url,
        "url": avatar_url,
        "filename": filename,
        "message": "头像已上传",
    }))
}

#[derive(Deserialize)]
struct UpdatePasswordReq {
    #[serde(default, alias = "old_password")]
    current_password: Option<String>,
    #[serde(default, alias = "password")]
    new_password: String,
    #[serde(default, alias = "user")]
    username: Option<String>,
}

async fn update_profile_password(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<UpdatePasswordReq>,
) -> Response {
    let mut cfg = state.config_snapshot();
    if let Some(ref current_pw) = req.current_password {
        let stored_main = cfg.server.admin_password.clone();
        let stored_admin = cfg
            .admin
            .as_ref()
            .map(|a| a.password.clone())
            .unwrap_or_default();
        let matched = verify_password(current_pw, &stored_main)
            || (!stored_admin.is_empty() && verify_password(current_pw, &stored_admin));
        if !matched {
            return api_err(StatusCode::UNAUTHORIZED, "当前密码不正确");
        }
    }

    let next_pw = req.new_password.trim();
    if next_pw.len() < 4 || next_pw.len() > 128 {
        return api_err(StatusCode::BAD_REQUEST, "新密码长度需在 4–128 位之间");
    }
    let hashed = match hash_password(next_pw) {
        Ok(h) => h,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e),
    };

    if let Some(ref u) = req.username {
        let clean = limit_chars(u, 64);
        if !clean.is_empty() {
            cfg.server.admin_username = clean;
        }
    }
    let effective_user = if !cfg.server.admin_username.trim().is_empty() {
        cfg.server.admin_username.clone()
    } else {
        claims.sub.clone()
    };
    cfg.server.admin_username = effective_user.clone();
    cfg.server.admin_password = hashed.clone();
    let admin = cfg.admin.get_or_insert_with(AdminConfig::default);
    admin.user = effective_user.clone();
    admin.password = hashed;

    if let Err(e) = state.persist_config(None, cfg) {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }

    state.emit_system_log(
        "success",
        "system",
        format!("管理员「{effective_user}」已修改登录密码"),
        Some(json!({ "action": "profile.password_updated", "username": effective_user })),
    );
    api_ok(json!({
        "updated": true,
        "username": effective_user,
        "message": "密码已更新",
    }))
}

// =============================================================================
// User Preferences (Full & Scoped Key Compatibility)
// =============================================================================

#[derive(Deserialize, Default)]
struct PrefScopeQuery {
    #[serde(default)]
    scope: String,
}

fn is_valid_pref_key(key: &str) -> bool {
    let k = key.trim();
    !k.is_empty()
        && k.len() <= 64
        && k.bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-'))
}

fn is_reserved_pref_scope(scope: &str) -> bool {
    let low = scope.trim().to_ascii_lowercase();
    low.starts_with("__")
        || matches!(
            low.as_str(),
            "system"
                | "internal"
                | "secrets"
                | "tokens"
                | "scheduler"
                | "pt_extension"
                | "pt_cookie_sync"
                | "pt_manual_login"
                | "sub_smart_memory"
                | "plugin_ui_config"
        )
}

fn is_reserved_pref_key(key: &str) -> bool {
    let low = key.trim().to_ascii_lowercase();
    low.starts_with("__")
        || matches!(
            low.as_str(),
            "shortcut_token"
                | "jwt_secret"
                | "strm_sign_secret"
                | "payment_secret"
                | "webhook_api_key"
                | "cookie_sync_token"
                | "pt_extension_token"
                | "extension_token"
                | "admin_password"
                | "api_key"
                | "node_token"
                | "callback_secret"
                | "apply_secret"
        )
}

fn resolve_pref_scope(claims_user: &str, requested_scope: &str) -> Result<String, Response> {
    let owner = if !claims_user.trim().is_empty() {
        claims_user.trim().to_owned()
    } else {
        "admin".to_owned()
    };
    let req = requested_scope.trim();
    if req.is_empty() {
        if is_reserved_pref_scope(&owner) {
            return Err(api_err(
                StatusCode::FORBIDDEN,
                "禁止通过用户偏好接口访问系统内部作用域",
            ));
        }
        return Ok(owner);
    }
    if is_reserved_pref_scope(req) {
        return Err(api_err(
            StatusCode::FORBIDDEN,
            "禁止通过用户偏好接口访问系统内部作用域",
        ));
    }
    if req.len() > 64 || req.contains(['/', '\\', '\0']) {
        return Err(api_err(StatusCode::BAD_REQUEST, "偏好作用域格式无效"));
    }
    if !req.eq_ignore_ascii_case(&owner) {
        return Err(api_err(
            StatusCode::FORBIDDEN,
            "禁止跨作用域访问其他用户或系统偏好",
        ));
    }
    Ok(owner)
}

async fn list_user_preferences(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<PrefScopeQuery>,
) -> Response {
    let scope = match resolve_pref_scope(&claims.sub, &q.scope) {
        Ok(s) => s,
        Err(resp) => return resp,
    };
    match state.store.list_user_preferences(&scope).await {
        Ok(rows) => {
            let visible_rows: Vec<_> = rows
                .into_iter()
                .filter(|row| !is_reserved_pref_key(&row.pref_key))
                .collect();
            let mut data_map = serde_json::Map::new();
            for row in &visible_rows {
                if let Ok(parsed) = serde_json::from_str::<Value>(&row.value_json) {
                    data_map.insert(row.pref_key.clone(), parsed);
                }
            }
            api_ok(json!({
                "scope": scope,
                "data": Value::Object(data_map),
                "items": visible_rows,
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn put_user_preferences_bulk(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<PrefScopeQuery>,
    Json(raw): Json<Value>,
) -> Response {
    let body_scope = raw
        .get("scope")
        .and_then(Value::as_str)
        .unwrap_or(&q.scope);
    let scope = match resolve_pref_scope(&claims.sub, body_scope) {
        Ok(s) => s,
        Err(resp) => return resp,
    };

    // Support { key, value, scope? } single-key update
    if let Some(key) = raw
        .get("key")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        if is_reserved_pref_key(key) {
            return api_err(
                StatusCode::FORBIDDEN,
                "禁止通过用户偏好接口读写系统内部敏感键",
            );
        }
        if !is_valid_pref_key(key) {
            return api_err(StatusCode::BAD_REQUEST, "偏好键名格式无效");
        }
        let val = raw.get("value").cloned().unwrap_or(Value::Null);
        let serialized = val.to_string();
        if serialized.len() > MAX_PREF_VALUE_BYTES {
            return api_err(StatusCode::BAD_REQUEST, "偏好数据超过大小上限（64KB）");
        }
        if let Err(e) = state
            .store
            .put_user_preference(&scope, key, &serialized)
            .await
        {
            return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
        }
        state.emit_topic_event("preferences", json!({ "key": key, "scope": scope }));
        return api_ok(json!({
            "saved": true,
            "scope": scope,
            "key": key,
            "pref_key": key,
            "exists": true,
            "value": val,
        }));
    }

    // Support { data: { k: v } } or { preferences: { k: v } } or flat map { k: v }
    let map = raw
        .get("data")
        .or_else(|| raw.get("preferences"))
        .and_then(Value::as_object)
        .or_else(|| raw.as_object());
    let Some(map) = map else {
        return api_err(StatusCode::BAD_REQUEST, "偏好请求必须为 JSON 对象");
    };

    // Validate all keys and payload sizes before persisting any row.
    let mut pending = Vec::with_capacity(map.len());
    for (k, v) in map {
        if k == "scope" {
            continue;
        }
        if is_reserved_pref_key(k) {
            return api_err(
                StatusCode::FORBIDDEN,
                format!("禁止通过用户偏好接口读写系统内部敏感键: {k}"),
            );
        }
        if !is_valid_pref_key(k) {
            return api_err(StatusCode::BAD_REQUEST, format!("偏好键名格式无效: {k}"));
        }
        let serialized = v.to_string();
        if serialized.len() > MAX_PREF_VALUE_BYTES {
            return api_err(StatusCode::BAD_REQUEST, "偏好数据超过大小上限（64KB）");
        }
        pending.push((k.clone(), serialized));
    }

    let mut saved_keys = Vec::with_capacity(pending.len());
    for (k, serialized) in pending {
        if let Err(e) = state
            .store
            .put_user_preference(&scope, &k, &serialized)
            .await
        {
            return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
        }
        saved_keys.push(k);
    }
    state.emit_topic_event(
        "preferences",
        json!({ "keys": saved_keys, "scope": scope }),
    );
    api_ok(json!({
        "saved": true,
        "scope": scope,
        "keys": saved_keys,
    }))
}

async fn get_user_preference(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Path(key): Path<String>,
    Query(q): Query<PrefScopeQuery>,
) -> Response {
    let key = key.trim().to_owned();
    if is_reserved_pref_key(&key) {
        return api_err(
            StatusCode::FORBIDDEN,
            "禁止通过用户偏好接口读取系统内部敏感键",
        );
    }
    if !is_valid_pref_key(&key) {
        return api_err(StatusCode::BAD_REQUEST, "偏好键名格式无效");
    }
    let scope = match resolve_pref_scope(&claims.sub, &q.scope) {
        Ok(s) => s,
        Err(resp) => return resp,
    };
    match state.store.get_user_preference(&scope, &key).await {
        Ok(Some(row)) => {
            let decoded: Value = serde_json::from_str(&row.value_json)
                .unwrap_or_else(|_| Value::String(row.value_json.clone()));
            api_ok(json!({
                "key": row.pref_key,
                "pref_key": row.pref_key,
                "user_key": row.user_key,
                "exists": true,
                "value": decoded,
                "value_json": row.value_json,
                "updated_at": row.updated_at,
            }))
        }
        Ok(None) => api_ok(json!({
            "key": key,
            "pref_key": key,
            "exists": false,
            "value": Value::Null,
        })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn put_user_preference(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Path(key): Path<String>,
    Query(q): Query<PrefScopeQuery>,
    Json(raw): Json<Value>,
) -> Response {
    let key = key.trim().to_owned();
    if is_reserved_pref_key(&key) {
        return api_err(
            StatusCode::FORBIDDEN,
            "禁止通过用户偏好接口修改系统内部敏感键",
        );
    }
    if !is_valid_pref_key(&key) {
        return api_err(StatusCode::BAD_REQUEST, "偏好键名格式无效");
    }
    let scope = match resolve_pref_scope(&claims.sub, &q.scope) {
        Ok(s) => s,
        Err(resp) => return resp,
    };
    let effective_value = match raw {
        Value::Object(ref obj) if obj.contains_key("value") && obj.len() <= 2 => {
            obj.get("value").cloned().unwrap_or(Value::Null)
        }
        other => other,
    };
    let serialized = effective_value.to_string();
    if serialized.len() > MAX_PREF_VALUE_BYTES {
        return api_err(StatusCode::BAD_REQUEST, "偏好数据超过大小上限（64KB）");
    }
    match state
        .store
        .put_user_preference(&scope, &key, &serialized)
        .await
    {
        Ok(()) => {
            state.emit_topic_event("preferences", json!({ "key": key, "scope": scope }));
            api_ok(json!({
                "saved": true,
                "key": key,
                "pref_key": key,
                "exists": true,
                "value": effective_value,
                "updated_at": Utc::now().to_rfc3339(),
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_user_preference(
    AdminAuth(claims): AdminAuth,
    State(state): State<AppState>,
    Path(key): Path<String>,
    Query(q): Query<PrefScopeQuery>,
) -> Response {
    let key = key.trim().to_owned();
    if is_reserved_pref_key(&key) {
        return api_err(
            StatusCode::FORBIDDEN,
            "禁止通过用户偏好接口删除系统内部敏感键",
        );
    }
    if !is_valid_pref_key(&key) {
        return api_err(StatusCode::BAD_REQUEST, "偏好键名格式无效");
    }
    let scope = match resolve_pref_scope(&claims.sub, &q.scope) {
        Ok(s) => s,
        Err(resp) => return resp,
    };
    match state.store.delete_user_preference(&scope, &key).await {
        Ok(n) => {
            state.emit_topic_event(
                "preferences",
                json!({ "key": key, "scope": scope, "deleted": true }),
            );
            api_ok(json!({ "deleted": n, "message": "已删除" }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// SSE Event Stream (P0-08 Graceful Shutdown + Go Flat Topic Filter + ms TS)
// =============================================================================

#[derive(Deserialize, Default)]
struct SseQuery {
    #[serde(default)]
    topics: String,
}

async fn sse_events(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<SseQuery>,
) -> Sse<impl Stream<Item = Result<Event, Infallible>>> {
    let topic_filter: HashSet<String> = q
        .topics
        .split(',')
        .map(|s| s.trim().to_ascii_lowercase())
        .filter(|s| !s.is_empty())
        .collect();

    let rx = state.events.subscribe();
    let shutdown_rx = state.shutdown_rx();

    let stream = futures_util::stream::unfold(
        (rx, shutdown_rx, topic_filter, false),
        |(mut rx, mut shutdown_rx, filter, sent_ready)| async move {
            if *shutdown_rx.borrow() {
                return None;
            }
            if !sent_ready {
                let ready = json!({ "ts": Utc::now().timestamp_millis() }).to_string();
                let ev = Event::default().event("ready").data(ready);
                return Some((Ok(ev), (rx, shutdown_rx, filter, true)));
            }
            loop {
                tokio::select! {
                    biased;
                    changed = shutdown_rx.changed() => {
                        if changed.is_err() || *shutdown_rx.borrow() {
                            return None;
                        }
                    }
                    recv = rx.recv() => {
                        match recv {
                            Ok(ev) => {
                                let norm = ev.topic.trim().to_ascii_lowercase();
                                if !filter.is_empty() && !filter.contains(&norm) {
                                    continue;
                                }
                                let payload = json!({
                                    "topic": norm,
                                    "topics": [norm],
                                    "detail": ev.payload,
                                    "ts": ev.timestamp.timestamp_millis(),
                                })
                                .to_string();
                                let sse_ev = Event::default().event("change").data(payload);
                                return Some((Ok(sse_ev), (rx, shutdown_rx, filter, true)));
                            }
                            Err(tokio::sync::broadcast::error::RecvError::Lagged(_)) => continue,
                            Err(tokio::sync::broadcast::error::RecvError::Closed) => return None,
                        }
                    }
                }
            }
        },
    );

    Sse::new(stream).keep_alive(
        KeepAlive::new()
            .interval(Duration::from_secs(25))
            .text("heartbeat"),
    )
}

// =============================================================================
// Dashboard Overview (System Stats, Emby Stats, Heatmap, Calendar, Activities)
// =============================================================================

#[derive(Debug, Clone, Default)]
struct CachedEmbyStats {
    key: String,
    available: bool,
    movies: i64,
    series: i64,
    users: i64,
    expires_at: Option<Instant>,
}

static EMBY_STATS_CACHE: OnceLock<Mutex<CachedEmbyStats>> = OnceLock::new();

async fn fetch_emby_stats_cached(state: &AppState, emby_url: &str, api_key: &str) -> (bool, i64, i64, i64) {
    let base = emby_url.trim().trim_end_matches('/');
    let key = api_key.trim();
    if base.is_empty() || key.is_empty() {
        return (false, 0, 0, 0);
    }
    let cache_key = format!("{base}\0{key}");
    let cache = EMBY_STATS_CACHE.get_or_init(|| Mutex::new(CachedEmbyStats::default()));
    if let Ok(g) = cache.lock()
        && g.key == cache_key
        && g.expires_at.is_some_and(|exp| Instant::now() < exp)
    {
        return (g.available, g.movies, g.series, g.users);
    }

    let counts_url = format!("{base}/Items/Counts?api_key={}", urlencoding::encode(key));
    let users_url = format!("{base}/Users?api_key={}", urlencoding::encode(key));
    let http = &state.proxy_http;

    let (counts_res, users_res) = tokio::join!(
        http.get(&counts_url).timeout(Duration::from_secs(5)).send(),
        http.get(&users_url).timeout(Duration::from_secs(5)).send(),
    );

    let mut available = false;
    let mut movies = 0i64;
    let mut series = 0i64;
    let mut users = 0i64;
    let mut counts_ok = false;
    let mut users_ok = false;

    if let Ok(resp) = counts_res
        && resp.status().is_success()
        && let Ok(v) = resp.json::<Value>().await
    {
        movies = v.get("MovieCount").and_then(Value::as_i64).unwrap_or(0);
        series = v.get("SeriesCount").and_then(Value::as_i64).unwrap_or(0);
        available = true;
        counts_ok = true;
    }
    if let Ok(resp) = users_res
        && resp.status().is_success()
        && let Ok(arr) = resp.json::<Vec<Value>>().await
    {
        users = arr.len() as i64;
        available = true;
        users_ok = true;
    }

    let ttl = if counts_ok && users_ok {
        EMBY_STATS_CACHE_TTL
    } else {
        EMBY_STATS_FAILURE_TTL
    };
    if let Ok(mut g) = cache.lock() {
        *g = CachedEmbyStats {
            key: cache_key,
            available,
            movies,
            series,
            users,
            expires_at: Some(Instant::now() + ttl),
        };
    }
    (available, movies, series, users)
}

fn collect_disk_path_options(cfg: &HexgateConfig) -> Vec<Value> {
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    let mut push = |kind: &str, label: String, path: &str| {
        let p = path.trim();
        if p.is_empty() || p.contains("请填写") {
            return;
        }
        if seen.insert(p.to_owned()) {
            out.push(json!({ "kind": kind, "label": label, "path": p }));
        }
    };
    for (i, t) in cfg.strm.tasks.iter().enumerate() {
        let label = if t.name.trim().is_empty() {
            format!("STRM 任务 #{}", i + 1)
        } else {
            t.name.clone()
        };
        push("strm", label, &t.output_dir);
    }
    for (i, t) in cfg.upload.tasks.iter().enumerate() {
        let label = if t.name.trim().is_empty() {
            format!("文件监控 #{}", i + 1)
        } else {
            t.name.clone()
        };
        push("upload", label, &t.local_dir);
    }
    out
}

fn sample_disk_usage(path: &str) -> (u64, u64, u64, f64, String) {
    let target = if path.trim().is_empty() {
        "/"
    } else {
        path.trim()
    };
    let output = std::process::Command::new("df")
        .args(["-kP", target])
        .output()
        .ok();
    if let Some(out) = output
        && out.status.success()
    {
        let stdout = String::from_utf8_lossy(&out.stdout);
        if let Some(line) = stdout.lines().nth(1) {
            let cols: Vec<&str> = line.split_whitespace().collect();
            if cols.len() >= 6 {
                let total = cols[1].parse::<u64>().unwrap_or(0).saturating_mul(1024);
                let used = cols[2].parse::<u64>().unwrap_or(0).saturating_mul(1024);
                let free = cols[3].parse::<u64>().unwrap_or(0).saturating_mul(1024);
                let pct = if total > 0 {
                    (used as f64 / total as f64) * 100.0
                } else {
                    0.0
                };
                let mount = cols[5..].join(" ");
                return (total, used, free, pct, mount);
            }
        }
    }
    (0, 0, 0, 0.0, target.to_owned())
}

fn sample_memory_bytes() -> (u64, u64, u64, f64) {
    #[cfg(target_os = "linux")]
    {
        if let Ok(raw) = std::fs::read_to_string("/proc/meminfo") {
            let mut total = 0u64;
            let mut avail = 0u64;
            for line in raw.lines() {
                if let Some(rest) = line.strip_prefix("MemTotal:") {
                    total = rest
                        .split_whitespace()
                        .next()
                        .and_then(|s| s.parse::<u64>().ok())
                        .unwrap_or(0)
                        * 1024;
                } else if let Some(rest) = line.strip_prefix("MemAvailable:") {
                    avail = rest
                        .split_whitespace()
                        .next()
                        .and_then(|s| s.parse::<u64>().ok())
                        .unwrap_or(0)
                        * 1024;
                }
            }
            if total > 0 {
                let used = total.saturating_sub(avail);
                let pct = (used as f64 / total as f64) * 100.0;
                return (total, used, avail, pct);
            }
        }
    }
    #[cfg(target_os = "macos")]
    {
        let total = std::process::Command::new("sysctl")
            .args(["-n", "hw.memsize"])
            .output()
            .ok()
            .filter(|o| o.status.success())
            .and_then(|o| String::from_utf8_lossy(&o.stdout).trim().parse::<u64>().ok())
            .unwrap_or(0);
        if total > 0 {
            let mut avail = 0u64;
            if let Ok(out) = std::process::Command::new("vm_stat").output()
                && out.status.success()
            {
                let text = String::from_utf8_lossy(&out.stdout);
                let page_size = text
                    .lines()
                    .next()
                    .and_then(|l| l.split("page size of ").nth(1))
                    .and_then(|r| r.split_whitespace().next())
                    .and_then(|n| n.parse::<u64>().ok())
                    .unwrap_or(4096);
                let mut free_pages = 0u64;
                let mut inactive_pages = 0u64;
                for line in text.lines() {
                    let val = || {
                        line.split(':')
                            .nth(1)
                            .map(|s| s.trim().trim_end_matches('.'))
                            .and_then(|s| s.parse::<u64>().ok())
                            .unwrap_or(0)
                    };
                    if line.starts_with("Pages free:") {
                        free_pages = val();
                    } else if line.starts_with("Pages inactive:") {
                        inactive_pages = val();
                    }
                }
                avail = (free_pages + inactive_pages).saturating_mul(page_size);
            }
            let used = total.saturating_sub(avail);
            let pct = (used as f64 / total as f64) * 100.0;
            return (total, used, avail, pct);
        }
    }
    (0, 0, 0, 0.0)
}

fn collect_system_stats(cfg: &HexgateConfig, requested_disk_path: &str) -> Value {
    let cores = std::thread::available_parallelism()
        .map(|n| n.get())
        .unwrap_or(1);
    let (mem_total, mem_used, mem_avail, mem_pct) = sample_memory_bytes();
    let default_disk = cfg
        .strm
        .tasks
        .iter()
        .find(|t| t.enabled && !t.output_dir.trim().is_empty())
        .map(|t| t.output_dir.as_str())
        .unwrap_or("/");
    let disk_target = if !requested_disk_path.trim().is_empty() {
        requested_disk_path.trim()
    } else {
        default_disk
    };
    let (disk_total, disk_used, disk_free, disk_pct, mount_point) = sample_disk_usage(disk_target);

    json!({
        "cpu": {
            "usage": 0.0,
            "cores": cores,
        },
        "mem": {
            "total": mem_total,
            "used": mem_used,
            "used_percent": mem_pct,
            "available": mem_avail,
        },
        "disk": {
            "total": disk_total,
            "used": disk_used,
            "used_percent": disk_pct,
            "free": disk_free,
            "mount_point": mount_point,
            "paths": collect_disk_path_options(cfg),
        },
        "network": {
            "bytes_sent": 0u64,
            "bytes_recv": 0u64,
            "interfaces": [],
        },
    })
}

async fn build_playback_heatmap(state: &AppState) -> Value {
    const WEEKS: i64 = 12;
    const TOTAL_DAYS: i64 = WEEKS * 7;

    let today: NaiveDate = Local::now().date_naive();
    let days_from_monday = today.weekday().num_days_from_monday() as i64;
    let current_week_start = today - ChronoDuration::days(days_from_monday);
    let start = current_week_start - ChronoDuration::days((WEEKS - 1) * 7);
    let end = current_week_start + ChronoDuration::days(6);

    let start_str = start.format("%Y-%m-%d").to_string();
    let end_str = end.format("%Y-%m-%d").to_string();

    let daily_map = state
        .store
        .list_playback_daily_stats_map(&start_str, &end_str)
        .await
        .unwrap_or_default();

    let mut points = Vec::with_capacity(TOTAL_DAYS as usize);
    let mut day_labels = Vec::with_capacity(TOTAL_DAYS as usize);
    let mut total = 0i64;
    let mut max_count = 0i64;

    for offset in 0..TOTAL_DAYS {
        let d = (start + ChronoDuration::days(offset))
            .format("%Y-%m-%d")
            .to_string();
        let cnt = daily_map.get(&d).copied().unwrap_or(0);
        total += cnt;
        if cnt > max_count {
            max_count = cnt;
        }
        day_labels.push(d.clone());
        points.push(json!({ "date": d, "count": cnt }));
    }

    let mut weeks = Vec::with_capacity(WEEKS as usize);
    for w in 0..(WEEKS as usize) {
        weeks.push(json!({
            "start_date": day_labels[w * 7],
            "end_date": day_labels[w * 7 + 6],
        }));
    }

    json!({
        "points": points,
        "weeks": weeks,
        "total": total,
        "max_count": max_count,
    })
}

fn build_scheduled_tasks_summary(cfg: &HexgateConfig) -> Vec<Value> {
    let mut tasks = Vec::new();
    let mut next_id = 1i64;
    let now_utc = Utc::now();

    for (idx, t) in cfg.strm.tasks.iter().enumerate() {
        if !t.enabled || !t.schedule || t.cron_expr.trim().is_empty() {
            continue;
        }
        let next_at = hexgate_core::cron::CronSchedule::parse(&t.cron_expr)
            .ok()
            .and_then(|s| s.next_after(now_utc))
            .map(|dt| dt.to_rfc3339())
            .unwrap_or_default();
        tasks.push(json!({
            "id": next_id,
            "kind": "strm",
            "task_index": idx,
            "name": format!("STRM · {}", if t.name.is_empty() { format!("#{}", idx + 1) } else { t.name.clone() }),
            "cron_expr": t.cron_expr,
            "next_at": next_at,
        }));
        next_id += 1;
    }

    for (idx, t) in cfg.organizer.tasks.iter().enumerate() {
        if !t.enabled || !t.schedule || t.cron_expr.trim().is_empty() {
            continue;
        }
        let next_at = hexgate_core::cron::CronSchedule::parse(&t.cron_expr)
            .ok()
            .and_then(|s| s.next_after(now_utc))
            .map(|dt| dt.to_rfc3339())
            .unwrap_or_default();
        tasks.push(json!({
            "id": next_id,
            "kind": "organizer",
            "task_index": idx,
            "name": format!("整理 · {}", if t.name.is_empty() { format!("#{}", idx + 1) } else { t.name.clone() }),
            "cron_expr": t.cron_expr,
            "next_at": next_at,
        }));
        next_id += 1;
    }

    if cfg.subscription.enabled {
        let mins = cfg.subscription.check_interval_minutes.max(1) as i64;
        tasks.push(json!({
            "id": next_id,
            "kind": "subscription",
            "name": "订阅自动巡检",
            "next_at": (now_utc + ChronoDuration::minutes(mins)).to_rfc3339(),
        }));
    }

    tasks
}

#[derive(Deserialize, Default)]
struct DashboardQuery {
    #[serde(default)]
    scope: String,
    #[serde(default)]
    disk_path: String,
}

async fn dashboard_overview(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<DashboardQuery>,
) -> Response {
    let cfg = state.config_snapshot();
    let scope = q.scope.trim().to_ascii_lowercase();

    if scope == "system" {
        return api_ok(json!({
            "system_stats": collect_system_stats(&cfg, &q.disk_path),
        }));
    }

    let pool = state.pool115.stats();
    let monitor_snapshots = state.services.monitor.active_session_snapshots();
    let active_playback_sessions = monitor_snapshots.len();
    let active_playback_users = monitor_snapshots
        .iter()
        .map(|s| s.user_id.as_str())
        .filter(|uid| !uid.is_empty())
        .collect::<HashSet<_>>()
        .len();
    let drivers = state.drivers.list();
    let hexpool = state.services.hexpool.stats().await.ok();
    let subscriptions = state.store.list_subscriptions().await.unwrap_or_default();
    let emby_configured = !cfg.emby.url.trim().is_empty() && !cfg.emby.api_key.trim().is_empty();

    let (emby_avail, movies, series, users) =
        fetch_emby_stats_cached(&state, &cfg.emby.url, &cfg.emby.api_key).await;

    let seven_days_cutoff = (Utc::now() - ChronoDuration::days(7)).to_rfc3339();
    let seven_days_added: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM emby_shadow_episodes WHERE created_at >= ?",
    )
    .bind(&seven_days_cutoff)
    .fetch_one(state.store.pool())
    .await
    .unwrap_or(0);

    let playback_heatmap = build_playback_heatmap(&state).await;
    let recent_logs = state
        .store
        .query_system_logs(SystemLogQuery {
            limit: Some(10),
            page: Some(1),
            include_total: Some(false),
            ..Default::default()
        })
        .await
        .map(|p| p.entries)
        .unwrap_or_default();

    let monitor_sessions: Vec<Value> = monitor_snapshots
        .iter()
        .map(|s| {
            let poster_url = if !s.item_id.is_empty() {
                format!("/api/emby/monitor/poster/{}", urlencoding::encode(&s.item_id))
            } else {
                String::new()
            };
            let ip_type = if !s.ip_type.is_empty() {
                s.ip_type.clone()
            } else if s.ip.contains(':') {
                "IPv6".to_owned()
            } else if !s.ip.is_empty() {
                "IPv4".to_owned()
            } else {
                String::new()
            };
            let network = if !s.network.is_empty() {
                s.network.as_str()
            } else {
                s.ip.as_str()
            };
            json!({
                "session_id": s.session_id,
                "user_id": s.user_id,
                "user_name": s.user_name,
                "item_id": s.item_id,
                "series_name": s.series_name,
                "ip": s.ip,
                "ip_type": ip_type,
                "network": network,
                "location": s.location,
                "device": s.device_name,
                "device_name": s.device_name,
                "client": s.client,
                "media": s.item_name,
                "driver": s.driver,
                "play_method": s.play_method,
                "poster_url": poster_url,
                "position_ticks": s.position_ticks,
                "runtime_ticks": s.runtime_ticks,
                "progress": s.progress,
                "progress_percent": s.progress,
                "started_at": s.started_at,
                "last_seen_at": s.last_seen_at,
            })
        })
        .collect();

    let scheduler_bridge = state.scheduler_bridge();
    let monitor_running = cfg.emby_monitor.enabled
        && emby_configured
        && (state.services.monitor.is_running() || scheduler_bridge.is_none());
    let scheduled_tasks = scheduler_bridge
        .map(|bridge| bridge.list_jobs())
        .unwrap_or_else(|| build_scheduled_tasks_summary(&cfg));

    let strm_running = state
        .runtime_tasks
        .is_kind_running(hexgate_upload::TaskKind::Strm);
    let main_enabled = cfg
        .cookies
        .main_cookies
        .iter()
        .filter(|c| c.enabled && !c.cookie.trim().is_empty())
        .count();
    let guest_enabled = cfg
        .cookies
        .guest_cookies
        .iter()
        .filter(|c| c.enabled && !c.cookie.trim().is_empty())
        .count();
    let host_configured = !cfg.system.host.trim().is_empty() && !cfg.system.host.contains("请填写");

    let mut payload = json!({
        "status": {
            "caddy": "running",
            "engine": "hexgate-rs",
            "configured": main_enabled > 0 || !drivers.is_empty(),
            "warnings": [],
            "strm_running": strm_running,
            "host_configured": host_configured,
            "emby_configured": emby_configured,
        },
        "emby_stats": {
            "available": emby_avail,
            "movies": movies,
            "series": series,
            "users": users,
            "seven_days_added": seven_days_added,
        },
        "emby_monitor": {
            "enabled": cfg.emby_monitor.enabled,
            "running": monitor_running,
            "emby_configured": emby_configured,
            "sessions": monitor_sessions,
        },
        "watch_calendar": {
            "calendar": {
                "events": [],
            },
        },
        "scheduled_tasks": scheduled_tasks,
        "playback_heatmap": playback_heatmap,
        "recent_activities": recent_logs,
        "storage_summary": {
            "drivers": drivers,
            "driver_count": drivers.len(),
            "main_115_accounts": main_enabled,
            "guest_115_accounts": guest_enabled,
            "active_115_accounts": pool.active_accounts,
            "cached_urls": pool.cached_urls,
        },
        // Backward-compatible top-level summary fields
        "pool": pool,
        "active_playback_sessions": active_playback_sessions,
        "active_playback_users": active_playback_users,
        "drivers": drivers,
        "strm_task_count": cfg.strm.tasks.len(),
        "upload_task_count": cfg.upload.tasks.len(),
        "subscription_count": subscriptions.len(),
        "hexpool": hexpool,
    });

    if scope != "panels"
        && let Some(obj) = payload.as_object_mut()
    {
        obj.insert(
            "system_stats".into(),
            collect_system_stats(&cfg, &q.disk_path),
        );
    }

    api_ok(payload)
}

// =============================================================================
// Config Read/Write with SHA-256 Optimistic Lock (P0-04, P0-05)
// =============================================================================

fn attach_config_headers(resp: &mut Response, rev: &str) {
    let clean = rev.trim();
    if clean.is_empty() {
        return;
    }
    let etag = format!("\"{clean}\"");
    if let Ok(val) = HeaderValue::from_str(&etag) {
        resp.headers_mut().insert(header::ETAG, val);
    }
    if let Ok(val) = HeaderValue::from_str(clean) {
        resp.headers_mut().insert(CONFIG_REVISION_HEADER, val);
    }
}

async fn get_config(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let cfg = state.config_snapshot();
    let rev = state.config_revision();
    let masked = cfg.masked_for_api();
    let mut resp = api_ok(json!({
        "data": masked,
        "revision": rev,
    }));
    attach_config_headers(&mut resp, &rev);
    resp
}

async fn update_config(
    _auth: AdminAuth,
    State(state): State<AppState>,
    headers: HeaderMap,
    Json(raw): Json<Value>,
) -> Response {
    let existing = state.config_snapshot();

    let expected_rev = headers
        .get(CONFIG_REVISION_HEADER)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .or_else(|| {
            headers
                .get(header::IF_MATCH)
                .and_then(|v| v.to_str().ok())
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(str::to_owned)
        })
        .or_else(|| {
            raw.get("revision")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(str::to_owned)
        });

    let payload = match raw.get("data") {
        Some(inner) if inner.is_object() => inner.clone(),
        None if raw.is_object() && !raw.as_object().is_none_or(|m| m.is_empty()) => raw,
        _ => {
            return api_err(
                StatusCode::BAD_REQUEST,
                "config payload must be a non-empty object or {\"data\": {...}}",
            );
        }
    };

    let mut next: HexgateConfig = match serde_json::from_value(payload) {
        Ok(cfg) => cfg,
        Err(e) => {
            return api_err(
                StatusCode::BAD_REQUEST,
                format!("invalid config payload: {e}"),
            );
        }
    };

    if let Err(e) = next.system.validate_trusted_proxies() {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("前置可信代理格式无效: {e}"),
        );
    }

    // Resolve masked ("********") secrets BEFORE normalization so explicit "" clears a secret
    // and explicit server.admin_password updates are never shadowed by legacy admin.password.
    next.merge_secrets_from(&existing);

    let masked = next.masked_for_api();
    match state.persist_config(expected_rev.as_deref(), next.clone()) {
        Ok(new_rev) => {
            state.after_config_saved(&existing, &next).await;
            state.emit_topic_event("dashboard", json!({ "source": "config" }));
            state.emit_system_log(
                "info",
                "config",
                "系统配置已保存并热生效",
                Some(json!({ "action": "config.saved", "revision": new_rev })),
            );
            let mut resp = api_ok(json!({
                "saved": true,
                "message": "配置已保存",
                "revision": new_rev,
                "data": masked,
                "pool": state.pool115.stats(),
            }));
            attach_config_headers(&mut resp, &new_rev);
            resp
        }
        Err(e) => {
            let msg = e.to_string();
            if msg.contains("config revision conflict") {
                let current_rev = state.config_revision();
                let mut resp = (
                    StatusCode::PRECONDITION_FAILED,
                    Json(json!({
                        "error": "配置已在其他页面或终端被修改，请刷新最新配置后再保存",
                        "code": "CONFIG_REVISION_CONFLICT",
                        "revision": current_rev,
                        "current_revision": current_rev,
                    })),
                )
                    .into_response();
                attach_config_headers(&mut resp, &current_rev);
                resp
            } else {
                api_err(StatusCode::INTERNAL_SERVER_ERROR, msg)
            }
        }
    }
}

// =============================================================================
// Real Proxy Connectivity Probe (Zero False-Positive Stub)
// =============================================================================

#[derive(Deserialize)]
struct ProxyTestReq {
    #[serde(default)]
    proxy: String,
    #[serde(default, alias = "url", alias = "test_url")]
    target: String,
}

async fn test_config_proxy(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<ProxyTestReq>,
) -> Response {
    let proxy_addr = if !req.proxy.trim().is_empty() {
        req.proxy.trim().to_owned()
    } else {
        state.config.read().system.proxy.trim().to_owned()
    };
    if proxy_addr.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "请先填写代理地址");
    }

    let parsed_proxy = match reqwest::Url::parse(&proxy_addr) {
        Ok(u) if !u.scheme().is_empty() && u.host_str().is_some() => u,
        _ => {
            return api_err(
                StatusCode::BAD_REQUEST,
                "代理地址格式无效，请填写完整地址，例如 http://127.0.0.1:7890",
            );
        }
    };

    let target_url = {
        let raw = req.target.trim();
        if raw.is_empty() {
            "https://api.themoviedb.org/3/configuration".to_owned()
        } else {
            raw.to_owned()
        }
    };
    match reqwest::Url::parse(&target_url) {
        Ok(u) if matches!(u.scheme(), "http" | "https") && u.host_str().is_some() => {}
        _ => {
            return api_err(StatusCode::BAD_REQUEST, "目标探测 URL 格式无效");
        }
    }

    let proxy = match reqwest::Proxy::all(parsed_proxy.as_str()) {
        Ok(p) => p,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("代理配置无效: {e}")),
    };
    let client = match reqwest::Client::builder()
        .proxy(proxy)
        .connect_timeout(Duration::from_secs(5))
        .timeout(Duration::from_secs(8))
        .build()
    {
        Ok(c) => c,
        Err(e) => {
            return api_err(
                StatusCode::INTERNAL_SERVER_ERROR,
                format!("创建代理测试客户端失败: {e}"),
            );
        }
    };

    let started = Instant::now();
    match client.get(&target_url).send().await {
        Ok(resp) => {
            let status_code = resp.status().as_u16();
            let _ = resp.bytes().await;
            let latency_ms = started.elapsed().as_millis() as u64;
            api_ok(json!({
                "ok": true,
                "proxy": proxy_addr,
                "target": target_url,
                "latency": latency_ms,
                "latency_ms": latency_ms,
                "status_code": status_code,
            }))
        }
        Err(e) => {
            let latency_ms = started.elapsed().as_millis() as u64;
            (
                StatusCode::BAD_GATEWAY,
                Json(json!({
                    "ok": false,
                    "error": e.to_string(),
                    "proxy": proxy_addr,
                    "target": target_url,
                    "latency": latency_ms,
                    "latency_ms": latency_ms,
                })),
            )
                .into_response()
        }
    }
}

// =============================================================================
// Notification Test
// =============================================================================

#[derive(Deserialize, Default)]
struct NotifyTestReq {
    #[serde(default)]
    title: String,
    #[serde(default, alias = "body")]
    content: String,
    #[serde(default)]
    image: String,
    #[serde(default)]
    icon: String,
    #[serde(default)]
    link: String,
    #[serde(default)]
    channel: Option<NotificationChannel>,
    #[serde(default)]
    channel_id: String,
    #[serde(default, alias = "type")]
    channel_type: String,
    #[serde(default, alias = "config")]
    notification: Option<GoNotificationConfig>,
}

fn notification_public_base_url(cfg: &HexgateConfig) -> Option<String> {
    let mut base = cfg.system.public_host.trim().to_owned();
    if base.is_empty() || base.contains("请填写") {
        base = cfg.system.host.trim().to_owned();
        if base.is_empty() || base.contains("请填写") {
            return None;
        }
        if !base.contains("://") && !base.contains(':') && !base.starts_with('[') {
            let port = parse_port_from_addr(&cfg.server.listen_addr);
            if port > 0 {
                base = format!("{base}:{port}");
            }
        }
    }
    if !base.contains("://") {
        base = format!("http://{base}");
    }
    let trimmed = base.trim_end_matches('/').to_owned();
    (!trimmed.is_empty()).then_some(trimmed)
}

async fn test_notification(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<NotifyTestReq>,
) -> Response {
    let effective_title = if req.title.trim().is_empty() {
        "测试通知".to_owned()
    } else {
        req.title.trim().to_owned()
    };
    let effective_content = if req.content.trim().is_empty() {
        "这是一条来自 Hexgate 的测试通知".to_owned()
    } else {
        req.content.trim().to_owned()
    };

    let legacy_msg = NotificationMessage {
        title: effective_title.clone(),
        body: effective_content.clone(),
        throttle_key: None,
        throttle_secs: 0,
    };

    if let Some(ch) = req.channel {
        return match state.services.notifications.send(&ch, &legacy_msg).await {
            Ok(sent) => {
                let message = if sent {
                    "测试通知已发送"
                } else {
                    "测试通知已跳过（限流中）"
                };
                api_ok(json!({
                    "sent": sent,
                    "delivered": usize::from(sent),
                    "title": legacy_msg.title,
                    "message": message,
                }))
            }
            Err(e) => api_err(
                StatusCode::BAD_GATEWAY,
                format!("notification send failed: {e}"),
            ),
        };
    }

    let cfg = state.config_snapshot();
    let target_channel_id = req.channel_id.trim();
    let target_channel_type = req.channel_type.trim();
    let has_inline_go = req.notification.is_some();

    // Direct single-channel test matching a Rust `notifications.channels` entry by id/name.
    if !target_channel_id.is_empty()
        && !has_inline_go
        && let Some(matched) = cfg.notifications.channels.iter().find(|c| {
            c.id.trim().eq_ignore_ascii_case(target_channel_id)
                || c.name.trim().eq_ignore_ascii_case(target_channel_id)
        })
    {
        let Some(ch) = AppState::build_notification_channel(matched) else {
            return api_err(StatusCode::BAD_REQUEST, "目标通知通道配置不完整");
        };
        return match state.services.notifications.send(&ch, &legacy_msg).await {
            Ok(sent) => api_ok(json!({
                "sent": sent,
                "delivered": usize::from(sent),
                "title": legacy_msg.title,
                "message": if sent { "测试通知已发送" } else { "测试通知已跳过（限流中）" },
            })),
            Err(e) => api_err(
                StatusCode::BAD_GATEWAY,
                format!("notification send failed: {e}"),
            ),
        };
    }

    let mut go_cfg = if let Some(inline_go) = req.notification {
        let mut merged_cfg = cfg.clone();
        merged_cfg.notification = inline_go;
        merged_cfg.merge_secrets_from(&cfg);
        merged_cfg.notification
    } else {
        cfg.notification.clone()
    };

    if !target_channel_type.is_empty() {
        go_cfg.channel_type = target_channel_type.to_owned();
    }
    if !target_channel_id.is_empty() {
        go_cfg
            .barks
            .retain(|b| b.name.trim().eq_ignore_ascii_case(target_channel_id));
        go_cfg
            .webhooks
            .retain(|w| w.name.trim().eq_ignore_ascii_case(target_channel_id));
        go_cfg
            .serverchans
            .retain(|s| s.name.trim().eq_ignore_ascii_case(target_channel_id));
        go_cfg
            .wechat_work_apps
            .retain(|wc| wc.name.trim().eq_ignore_ascii_case(target_channel_id));
    }

    let rust_channels: Vec<(String, NotificationChannel)> =
        if !has_inline_go && target_channel_id.is_empty() && target_channel_type.is_empty() {
            cfg.notifications
                .channels
                .iter()
                .filter(|c| c.enabled)
                .filter_map(|c| {
                    let ch = AppState::build_notification_channel(c)?;
                    let label = if !c.name.is_empty() {
                        c.name.clone()
                    } else if !c.id.is_empty() {
                        c.id.clone()
                    } else {
                        c.kind.clone()
                    };
                    Some((label, ch))
                })
                .collect()
        } else {
            Vec::new()
        };

    if !go_cfg.enabled && rust_channels.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "通知未启用或未配置可用通知通道");
    }

    let mut image = req.image.trim().to_owned();
    let mut icon = req.icon.trim().to_owned();
    if let Some(base) = notification_public_base_url(&cfg) {
        if image.is_empty() {
            image = format!("{base}/notification-default.png");
        }
        if icon.is_empty() {
            icon = format!("{base}/icons.png");
        }
    }

    let test_req = TestNotificationRequest {
        title: effective_title.clone(),
        content: effective_content,
        image,
        icon,
        link: req.link.trim().to_owned(),
    };

    let mut delivered = 0usize;
    let mut go_sent = 0usize;
    let mut go_message: Option<String> = None;
    let mut errors: Vec<String> = Vec::new();
    let mut config_error: Option<String> = None;

    if go_cfg.enabled {
        match state
            .services
            .notifications
            .send_test_notification(&go_cfg, &test_req)
            .await
        {
            Ok(res) => {
                go_sent = res.sent;
                delivered += res.sent;
                go_message = Some(res.message);
            }
            Err(HexError::InvalidInput(msg) | HexError::Config(msg)) => {
                config_error = Some(msg);
            }
            Err(e) => errors.push(e.to_string()),
        }
    }

    let rust_count = rust_channels.len();
    for (label, ch) in rust_channels {
        match state.services.notifications.send(&ch, &legacy_msg).await {
            Ok(true) => delivered += 1,
            Ok(false) => {}
            Err(e) => errors.push(format!("{label}: {e}")),
        }
    }

    if delivered > 0 {
        let message = if !errors.is_empty() {
            format!("测试通知已发送到 {delivered} 个通道（部分通道失败）")
        } else if delivered == go_sent
            && let Some(msg) = go_message
        {
            msg
        } else if delivered == 1 {
            "测试通知已发送".to_owned()
        } else {
            format!("测试通知已发送到 {delivered} 个通道")
        };
        api_ok(json!({
            "sent": true,
            "delivered": delivered,
            "total": rust_count + go_sent,
            "errors": errors,
            "title": effective_title,
            "message": message,
        }))
    } else if !errors.is_empty() {
        api_err(
            StatusCode::BAD_GATEWAY,
            format!("notification send failed: {}", errors.join("; ")),
        )
    } else {
        api_err(
            StatusCode::BAD_REQUEST,
            config_error.unwrap_or_else(|| "通知未启用或未配置可用通知通道".to_owned()),
        )
    }
}

// =============================================================================
// System Host & Runtime Metadata
// =============================================================================

fn detect_local_ipv4() -> String {
    if let Ok(sock) = UdpSocket::bind("0.0.0.0:0")
        && sock.connect("8.8.8.8:80").is_ok()
        && let Ok(local) = sock.local_addr()
        && let IpAddr::V4(v4) = local.ip()
        && !v4.is_loopback()
        && !v4.is_unspecified()
        && !v4.is_link_local()
    {
        return v4.to_string();
    }
    String::new()
}

fn candidate_request_host(headers: &HeaderMap) -> String {
    let raw = headers
        .get("x-forwarded-host")
        .or_else(|| headers.get(header::HOST))
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .trim();
    if raw.is_empty() {
        return String::new();
    }
    let first = raw.split(',').next().unwrap_or("").trim();
    let host_only = if let Some(rest) = first.strip_prefix('[') {
        rest.split(']').next().unwrap_or("")
    } else {
        first.split(':').next().unwrap_or(first)
    }
    .trim();
    if host_only.is_empty() || host_only.eq_ignore_ascii_case("localhost") {
        return String::new();
    }
    if let Ok(ip) = host_only.parse::<IpAddr>()
        && (ip.is_loopback() || ip.is_unspecified())
    {
        return String::new();
    }
    host_only.to_owned()
}

fn parse_port_from_addr(addr: &str) -> u16 {
    addr.trim()
        .rsplit_once(':')
        .and_then(|(_, p)| p.parse::<u16>().ok())
        .unwrap_or(0)
}

async fn get_system_host(
    _auth: AdminAuth,
    State(state): State<AppState>,
    headers: HeaderMap,
) -> Response {
    let (listen_addr, playback_addr) = {
        let cfg = state.config.read();
        (
            cfg.server.listen_addr.clone(),
            cfg.server.playback_listen_addr.clone(),
        )
    };
    let request_host = candidate_request_host(&headers);
    let detected_host = detect_local_ipv4();
    let host = if !request_host.is_empty() {
        request_host.clone()
    } else {
        detected_host.clone()
    };
    let hostname = std::env::var("HOSTNAME")
        .ok()
        .filter(|s| !s.trim().is_empty())
        .or_else(|| {
            std::fs::read_to_string("/etc/hostname")
                .ok()
                .map(|s| s.trim().to_owned())
                .filter(|s| !s.is_empty())
        })
        .unwrap_or_else(|| "hexgate".to_owned());

    api_ok(json!({
        "host": host,
        "request_host": request_host,
        "detected_host": detected_host,
        "hostname": hostname,
        "engine": "hexgate-rs",
        "version": env!("CARGO_PKG_VERSION"),
        "os": std::env::consts::OS,
        "arch": std::env::consts::ARCH,
        "listen_addr": listen_addr,
        "port": parse_port_from_addr(&listen_addr),
        "playback_listen_addr": playback_addr,
        "playback_port": parse_port_from_addr(&playback_addr),
        "uptime_seconds": process_uptime_secs(),
    }))
}

// =============================================================================
// System Logs (Paginated, Categories, Anomalies, Export, Clear) & 115 Debug
// =============================================================================

#[derive(Deserialize, Default)]
struct LogsListQuery {
    #[serde(default)]
    level: Option<String>,
    #[serde(default)]
    category: Option<String>,
    #[serde(default)]
    search: Option<String>,
    #[serde(default)]
    days: Option<i64>,
    #[serde(default)]
    after_id: Option<i64>,
    #[serde(default)]
    limit: Option<i64>,
    #[serde(default)]
    page: Option<i64>,
    #[serde(default)]
    include_total: Option<String>,
}

async fn list_logs(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<LogsListQuery>,
) -> Response {
    state.logs.flush().await;
    let include_total = q
        .include_total
        .as_deref()
        .map(|s| !s.eq_ignore_ascii_case("false") && s != "0")
        .unwrap_or(true);
    let query = SystemLogQuery {
        level: q.level,
        category: q.category,
        search: q.search,
        days: q.days,
        after_id: q.after_id,
        limit: q.limit,
        page: q.page,
        include_total: Some(include_total),
    };
    match state.store.query_system_logs(query).await {
        Ok(page) => api_ok(page),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_log_categories(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_log_categories().await {
        Ok(raw) => {
            let mut seen = HashSet::new();
            let mut categories = Vec::new();
            for cat in raw {
                let norm = cat.trim().to_ascii_lowercase();
                if norm.is_empty() || norm == "playback_route" {
                    continue;
                }
                if seen.insert(norm.clone()) {
                    categories.push(norm);
                }
            }
            categories.sort();
            api_ok(json!({ "categories": categories }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn list_log_anomalies(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    match state.store.list_recent_log_anomaly_throttles(50).await {
        Ok(items) => api_ok(json!({ "data": items, "items": items })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct ExportLogsQuery {
    #[serde(default)]
    level: Option<String>,
    #[serde(default)]
    category: Option<String>,
    #[serde(default)]
    search: Option<String>,
    #[serde(default)]
    days: Option<i64>,
    #[serde(default)]
    limit: Option<i64>,
    #[serde(default)]
    format: String,
}

async fn export_logs(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<ExportLogsQuery>,
) -> Response {
    state.logs.flush().await;
    let query = SystemLogQuery {
        level: q.level,
        category: q.category,
        search: q.search,
        days: q.days,
        limit: q.limit,
        ..Default::default()
    };
    let entries = match state.store.export_system_logs(&query).await {
        Ok(rows) => rows,
        Err(e) => return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    };

    let stamp = Local::now().format("%Y%m%d-%H%M%S").to_string();
    if q.format.trim().eq_ignore_ascii_case("json") {
        let disposition = format!("attachment; filename=\"hexgate-logs-{stamp}.json\"");
        let mut resp = api_ok(json!({
            "exported_at": Utc::now().to_rfc3339(),
            "count": entries.len(),
            "entries": entries,
        }));
        if let Ok(val) = HeaderValue::from_str(&disposition) {
            resp.headers_mut().insert(header::CONTENT_DISPOSITION, val);
        }
        return resp;
    }

    let out = format_narrative_export(entries.iter().map(|entry| HexLogExportEntry {
        timestamp: &entry.time,
        level: &entry.level,
        category: &entry.category,
        message: &entry.message,
        metadata_json: &entry.metadata,
    }));
    let disposition = format!("attachment; filename=\"hexgate-logs-{stamp}.log\"");
    (
        StatusCode::OK,
        [
            (header::CONTENT_TYPE, "text/plain; charset=utf-8".to_owned()),
            (header::CONTENT_DISPOSITION, disposition),
        ],
        out,
    )
        .into_response()
}

async fn clear_logs(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    state.logs.flush().await;
    match state.store.clear_system_logs().await {
        Ok(deleted) => {
            state.emit_system_log(
                "info",
                "system",
                "已清空系统历史日志，记录从此刻重新开始",
                None,
            );
            api_ok(json!({ "deleted": deleted, "message": "日志已清空" }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_debug_115(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let mut snapshot = state.pool115.debug_snapshot();
    let enabled = DEBUG_115_ENABLED.load(Ordering::Relaxed);
    if let Some(obj) = snapshot.as_object_mut() {
        obj.insert("enabled".into(), json!(enabled));
    }
    api_ok(snapshot)
}

#[derive(Deserialize)]
struct SetDebug115Req {
    enabled: bool,
}

async fn set_debug_115(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(req): Json<SetDebug115Req>,
) -> Response {
    DEBUG_115_ENABLED.store(req.enabled, Ordering::Relaxed);
    let msg = if req.enabled {
        "已开启 115 接口调试模式"
    } else {
        "已关闭 115 接口调试模式"
    };
    state.emit_system_log("info", "system", msg, Some(json!({ "enabled": req.enabled })));
    let mut snapshot = state.pool115.debug_snapshot();
    if let Some(obj) = snapshot.as_object_mut() {
        obj.insert("enabled".into(), json!(req.enabled));
    }
    api_ok(snapshot)
}

async fn lookup_ip(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(ip): Path<String>,
) -> Response {
    match state.services.iplocation.lookup(&ip).await {
        Ok(loc) => api_ok(loc),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

// =============================================================================
// WeChat Work Callback Verification & AES-256-CBC Decryption
// =============================================================================

#[derive(Deserialize, Default)]
struct WeComCallbackQuery {
    #[serde(default)]
    key: String,
    #[serde(default)]
    msg_signature: String,
    #[serde(default)]
    timestamp: String,
    #[serde(default)]
    nonce: String,
    #[serde(default)]
    echostr: String,
}

fn load_wecom_app(
    state: &AppState,
    index: usize,
) -> Result<hexgate_core::config::WeChatWorkAppNotificationConfig, Response> {
    let cfg = state.config.read();
    let Some(app) = cfg.notification.wechat_work_apps.get(index).cloned() else {
        return Err((StatusCode::NOT_FOUND, "wechat work app not found").into_response());
    };
    if app.token.trim().is_empty() || app.encoding_aes_key.trim().is_empty() {
        return Err((
            StatusCode::BAD_REQUEST,
            "Token or EncodingAESKey not configured",
        )
            .into_response());
    }
    Ok(app)
}

async fn wechatwork_callback_get(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(index): Path<usize>,
    Query(q): Query<WeComCallbackQuery>,
) -> Response {
    if let Err(resp) = verify_webhook_or_admin(&state, &headers, Some(&q.key)) {
        return resp;
    }
    let app = match load_wecom_app(&state, index) {
        Ok(a) => a,
        Err(resp) => return resp,
    };
    match decrypt_wechat_work_callback(
        &app.token,
        &app.encoding_aes_key,
        &q.msg_signature,
        &q.timestamp,
        &q.nonce,
        &q.echostr,
    ) {
        Ok(plain) => (StatusCode::OK, plain).into_response(),
        Err(e) => (StatusCode::BAD_REQUEST, e.to_string()).into_response(),
    }
}

async fn wechatwork_callback_post(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(index): Path<usize>,
    Query(q): Query<WeComCallbackQuery>,
    body: Bytes,
) -> Response {
    if let Err(resp) = verify_webhook_or_admin(&state, &headers, Some(&q.key)) {
        return resp;
    }
    let app = match load_wecom_app(&state, index) {
        Ok(a) => a,
        Err(resp) => return resp,
    };
    if body.len() > MAX_WECOM_CALLBACK_BODY_BYTES {
        return (StatusCode::PAYLOAD_TOO_LARGE, "request body too large").into_response();
    }
    let xml_str = String::from_utf8_lossy(&body);
    let encrypted = match extract_wechat_work_xml_encrypt(&xml_str) {
        Ok(enc) => enc,
        Err(e) => return (StatusCode::BAD_REQUEST, e.to_string()).into_response(),
    };
    match decrypt_wechat_work_callback(
        &app.token,
        &app.encoding_aes_key,
        &q.msg_signature,
        &q.timestamp,
        &q.nonce,
        &encrypted,
    ) {
        Ok(plain) => {
            let app_name = if app.name.trim().is_empty() {
                index.to_string()
            } else {
                app.name.trim().to_owned()
            };
            state.emit_system_log(
                "info",
                "wechatwork",
                format!(
                    "已接收企业微信应用「{app_name}」回调消息（{} 字节）",
                    plain.len()
                ),
                Some(json!({
                    "action": "wecom.callback_received",
                    "app_index": index,
                    "app_name": app_name,
                    "bytes": plain.len(),
                })),
            );
            (StatusCode::OK, "success").into_response()
        }
        Err(e) => (StatusCode::BAD_REQUEST, e.to_string()).into_response(),
    }
}

// =============================================================================
// Shortcuts (Search / Share Transfer / Token Rotate & Revoke)
// =============================================================================

#[derive(Deserialize)]
struct ShortcutSearchQuery {
    #[serde(default)]
    q: String,
    #[serde(default)]
    token: String,
}

fn verify_shortcut_token(
    state: &AppState,
    headers: &HeaderMap,
    query_or_body_token: &str,
) -> Result<(), Response> {
    // Strictly read from config.yaml (`system.shortcut_token`) — never fall back to
    // `user_preferences`, preventing revoked tokens from continuing to work.
    let expected = state.config.read().system.shortcut_token.trim().to_owned();
    let presented = headers
        .get("x-shortcut-token")
        .or_else(|| headers.get("x-api-key"))
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .or_else(|| extract_bearer_header(headers))
        .or_else(|| {
            let t = query_or_body_token.trim();
            (!t.is_empty()).then(|| t.to_owned())
        });

    if expected.is_empty() {
        return match presented {
            Some(_) => Err(api_err(
                StatusCode::UNAUTHORIZED,
                "快捷指令令牌无效或已吊销",
            )),
            None => Err(api_err(
                StatusCode::SERVICE_UNAVAILABLE,
                "shortcut token is not configured",
            )),
        };
    }

    match presented {
        Some(t) if constant_time_eq(t.as_bytes(), expected.as_bytes()) => Ok(()),
        _ => Err(api_err(
            StatusCode::UNAUTHORIZED,
            "快捷指令令牌无效或已吊销",
        )),
    }
}

async fn shortcut_search(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(q): Query<ShortcutSearchQuery>,
) -> Response {
    if let Err(resp) = verify_shortcut_token(&state, &headers, &q.token) {
        return resp;
    }
    let query = SearchQuery {
        keyword: q.q,
        ..Default::default()
    };
    let mut results = Vec::new();
    let sources: Vec<_> = state.sources.iter().map(|e| e.value().clone()).collect();
    for src in sources {
        if let Ok(items) = src.search(&query).await {
            results.extend(items);
        }
    }
    api_ok(json!({ "count": results.len(), "items": results }))
}

#[derive(Deserialize)]
struct ShareTransferReq {
    #[serde(default)]
    storage: String,
    share_code: String,
    #[serde(default)]
    receive_code: String,
    #[serde(default)]
    target_dir: String,
    #[serde(default)]
    token: String,
}

async fn shortcut_transfer(
    State(state): State<AppState>,
    headers: HeaderMap,
    Json(req): Json<ShareTransferReq>,
) -> Response {
    if let Err(resp) = verify_shortcut_token(&state, &headers, &req.token) {
        return resp;
    }
    match state
        .services
        .filemanager
        .share_transfer(
            &req.storage,
            &req.share_code,
            &req.receive_code,
            &req.target_dir,
        )
        .await
    {
        Ok(()) => api_ok(json!({ "ok": true })),
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn rotate_shortcut_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let token = format!("hxsc_{}", Uuid::new_v4().simple());
    let mut cfg = state.config_snapshot();
    cfg.system.shortcut_token = token.clone();
    if let Err(e) = state.persist_config(None, cfg) {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }
    // Clear any legacy user_preferences row so config.yaml is the sole source of truth.
    let _ = state
        .store
        .delete_user_preference("system", "shortcut_token")
        .await;
    state.emit_system_log(
        "info",
        "system",
        "已轮换 iOS 快捷指令专用令牌，旧令牌已即时失效",
        Some(json!({ "action": "shortcut.token_rotated" })),
    );
    api_ok(json!({
        "token": token,
        "message": "快捷指令令牌已轮换",
    }))
}

async fn revoke_shortcut_token(_auth: AdminAuth, State(state): State<AppState>) -> Response {
    let mut cfg = state.config_snapshot();
    cfg.system.shortcut_token = String::new();
    if let Err(e) = state.persist_config(None, cfg) {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }
    if let Err(e) = state
        .store
        .delete_user_preference("system", "shortcut_token")
        .await
    {
        return api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    }
    state.emit_system_log(
        "info",
        "system",
        "已吊销 iOS 快捷指令专用令牌",
        Some(json!({ "action": "shortcut.token_revoked" })),
    );
    api_ok(json!({
        "revoked": true,
        "message": "快捷指令令牌已吊销",
    }))
}

#[cfg(test)]
mod tests {
    use std::future::Future;
    use std::pin::Pin;
    use std::sync::{Arc, Mutex};

    use axum::body::Body;
    use axum::http::{header, Request, StatusCode};
    use hexgate_core::config::{BarkNotificationConfig, CookieAccount};
    use hexgate_core::hexlog::{HexLogEvent, HexLogFact};
    use hexgate_db::Database;
    use hexgate_services::ActivePlaybackSession;
    use tokio::net::TcpListener;
    use tower::ServiceExt;

    use super::*;
    use crate::state::SchedulerBridge;

    async fn setup_app() -> (tempfile::TempDir, AppState, Router, String) {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        let app = routes().with_state(state.clone());
        let token = issue_admin_token(&state.jwt_secret(), "admin").unwrap();
        (dir, state, app, token)
    }

    async fn send_req(
        app: &Router,
        method: &str,
        uri: &str,
        token: Option<&str>,
        extra_headers: &[(&str, &str)],
        body: Option<Value>,
    ) -> (StatusCode, HeaderMap, Vec<u8>) {
        let mut builder = Request::builder().method(method).uri(uri);
        if let Some(tok) = token {
            builder = builder.header(header::AUTHORIZATION, format!("Bearer {tok}"));
        }
        for (k, v) in extra_headers {
            builder = builder.header(*k, *v);
        }
        let req = match body {
            Some(v) => builder
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(v.to_string()))
                .unwrap(),
            None => builder.body(Body::empty()).unwrap(),
        };
        let resp = app.clone().oneshot(req).await.unwrap();
        let status = resp.status();
        let headers = resp.headers().clone();
        let bytes = axum::body::to_bytes(resp.into_body(), 1024 * 1024)
            .await
            .unwrap()
            .to_vec();
        (status, headers, bytes)
    }

    #[tokio::test]
    async fn config_get_put_preserves_cookies_clears_empty_secret_and_runs_after_config_saved() {
        let (_dir, state, app, tok) = setup_app().await;

        {
            let mut cfg = state.config_snapshot();
            cfg.emby.url = "http://127.0.0.1:8096".into();
            cfg.emby.api_key = "emby-real-secret".into();
            cfg.system.payment_secret = "pay-real-secret".into();
            cfg.cookies.main_cookies = vec![CookieAccount {
                name: "main1".into(),
                cookie: "UID=123456_A1_abc; CID=cid1; SEID=seid1".into(),
                enabled: true,
                ..Default::default()
            }];
            cfg.notification.barks = vec![BarkNotificationConfig {
                name: "my-bark".into(),
                url: "https://api.day.app/my-bark-key".into(),
                enabled: true,
                ..Default::default()
            }];
            state.persist_config(None, cfg.clone()).unwrap();
            state
                .after_config_saved(&HexgateConfig::default(), &cfg)
                .await;
        }
        assert!(state.services.segments.emby_config().is_some());

        // 1. GET /api/config preserves 115 cookie & Bark URL, masks high-security secrets
        let (st, headers, bytes) =
            send_req(&app, "GET", "/api/config", Some(&tok), &[], None).await;
        assert_eq!(st, StatusCode::OK);
        let rev = headers
            .get(CONFIG_REVISION_HEADER)
            .unwrap()
            .to_str()
            .unwrap()
            .to_owned();
        let mut got: Value = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(
            got["data"]["cookies"]["main_cookies"][0]["cookie"],
            "UID=123456_A1_abc; CID=cid1; SEID=seid1"
        );
        assert_eq!(
            got["data"]["notification"]["barks"][0]["url"],
            "https://api.day.app/my-bark-key"
        );
        assert_eq!(
            got["data"]["system"]["payment_secret"],
            MASKED_SECRET_SENTINEL
        );
        assert_eq!(got["data"]["emby"]["api_key"], MASKED_SECRET_SENTINEL);

        // 2. PUT /api/config: keep payment_secret masked, explicitly clear emby.api_key & emby.url
        got["data"]["emby"]["api_key"] = json!("");
        got["data"]["emby"]["url"] = json!("");
        got["data"]["system"]["host"] = json!("http://192.168.1.99:2083");

        let (st, _, _) = send_req(
            &app,
            "PUT",
            "/api/config",
            Some(&tok),
            &[(CONFIG_REVISION_HEADER, &rev)],
            Some(json!({ "data": got["data"] })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);

        let saved = state.config_snapshot();
        assert_eq!(saved.system.payment_secret, "pay-real-secret");
        assert_eq!(saved.emby.api_key, "");
        assert_eq!(saved.emby.url, "");
        assert_eq!(saved.system.host, "http://192.168.1.99:2083");
        // Verified `after_config_saved` cleared MediaSegments Emby config when URL became blank
        assert!(state.services.segments.emby_config().is_none());
    }

    #[tokio::test]
    async fn shortcut_token_uses_config_only_and_revoke_blocks_old_and_legacy_tokens() {
        let (_dir, state, app, tok) = setup_app().await;

        // Seed legacy user_preferences row that used to bypass revocation
        state
            .store
            .put_user_preference(
                "system",
                "shortcut_token",
                &json!({ "token": "legacy-pref-token" }).to_string(),
            )
            .await
            .unwrap();

        // Legacy user_preferences token MUST NOT work when config.yaml has no shortcut_token
        let (st, _, _) = send_req(
            &app,
            "GET",
            "/api/shortcut/search?q=dune",
            None,
            &[("x-shortcut-token", "legacy-pref-token")],
            None,
        )
        .await;
        assert_eq!(st, StatusCode::UNAUTHORIZED);

        // Rotate token -> saved strictly to config.yaml AND clears legacy pref row
        let (st, _, bytes) = send_req(
            &app,
            "POST",
            "/api/shortcut/token/rotate",
            Some(&tok),
            &[],
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let rot: Value = serde_json::from_slice(&bytes).unwrap();
        let issued = rot["token"].as_str().unwrap().to_owned();
        assert!(!issued.is_empty());
        assert_eq!(state.config_snapshot().system.shortcut_token, issued);
        assert!(state
            .store
            .get_user_preference("system", "shortcut_token")
            .await
            .unwrap()
            .is_none());

        // Valid token works
        let (st, _, _) = send_req(
            &app,
            "GET",
            "/api/shortcut/search?q=dune",
            None,
            &[("x-shortcut-token", &issued)],
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);

        // Re-seed legacy row to verify revoke clears BOTH config.yaml AND user_preferences
        state
            .store
            .put_user_preference(
                "system",
                "shortcut_token",
                &json!({ "token": issued }).to_string(),
            )
            .await
            .unwrap();

        // Revoke token
        let (st, _, bytes) = send_req(
            &app,
            "DELETE",
            "/api/shortcut/token",
            Some(&tok),
            &[],
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let rev_json: Value = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(rev_json["revoked"], true);
        assert!(state.config_snapshot().system.shortcut_token.is_empty());
        assert!(state
            .store
            .get_user_preference("system", "shortcut_token")
            .await
            .unwrap()
            .is_none());

        // Verify disk config.yaml also cleared shortcut_token
        let on_disk = HexgateConfig::load_or_default(&state.config_path).unwrap();
        assert!(on_disk.system.shortcut_token.is_empty());

        // Old token is immediately rejected (401); unconfigured without token returns 503
        let (st, _, _) = send_req(
            &app,
            "GET",
            "/api/shortcut/search?q=dune",
            None,
            &[("x-shortcut-token", &issued)],
            None,
        )
        .await;
        assert_eq!(st, StatusCode::UNAUTHORIZED);

        let (st, _, _) =
            send_req(&app, "GET", "/api/shortcut/search?q=dune", None, &[], None).await;
        assert_eq!(st, StatusCode::SERVICE_UNAVAILABLE);
    }

    #[tokio::test]
    async fn user_preferences_isolates_system_scopes_and_sensitive_keys() {
        let (_dir, state, app, tok) = setup_app().await;

        state
            .store
            .put_user_preference("system", "shortcut_token", r#"{"token":"secret"}"#)
            .await
            .unwrap();
        state
            .store
            .put_user_preference("pt_extension", "token", r#"{"token":"pt-secret"}"#)
            .await
            .unwrap();
        state
            .store
            .put_user_preference("__scheduler_meta__", "job1", r#"{"ok":true}"#)
            .await
            .unwrap();
        state
            .store
            .put_user_preference("admin", "shortcut_token", r#""leaked""#)
            .await
            .unwrap();
        state
            .store
            .put_user_preference("admin", "ui_density", r#""compact""#)
            .await
            .unwrap();

        // Reserved scopes return 403 across list / get / put / delete
        for scope in ["system", "__scheduler_meta__", "pt_extension", "pt_manual_login"] {
            let (st, _, _) = send_req(
                &app,
                "GET",
                &format!("/api/user/preferences?scope={scope}"),
                Some(&tok),
                &[],
                None,
            )
            .await;
            assert_eq!(st, StatusCode::FORBIDDEN, "scope={scope} list must 403");

            let (st, _, _) = send_req(
                &app,
                "GET",
                &format!("/api/user/preferences/token?scope={scope}"),
                Some(&tok),
                &[],
                None,
            )
            .await;
            assert_eq!(st, StatusCode::FORBIDDEN, "scope={scope} get must 403");

            let (st, _, _) = send_req(
                &app,
                "PUT",
                &format!("/api/user/preferences/token?scope={scope}"),
                Some(&tok),
                &[],
                Some(json!({ "value": "pwned" })),
            )
            .await;
            assert_eq!(st, StatusCode::FORBIDDEN, "scope={scope} put must 403");

            let (st, _, _) = send_req(
                &app,
                "DELETE",
                &format!("/api/user/preferences/token?scope={scope}"),
                Some(&tok),
                &[],
                None,
            )
            .await;
            assert_eq!(st, StatusCode::FORBIDDEN, "scope={scope} delete must 403");
        }

        // Sensitive keys return 403 even on caller's own scope
        for key in [
            "shortcut_token",
            "__scheduler_meta__",
            "__internal_flag",
            "jwt_secret",
            "payment_secret",
            "cookie_sync_token",
        ] {
            let (st, _, _) = send_req(
                &app,
                "GET",
                &format!("/api/user/preferences/{key}"),
                Some(&tok),
                &[],
                None,
            )
            .await;
            assert_eq!(st, StatusCode::FORBIDDEN, "key={key} get must 403");

            let (st, _, _) = send_req(
                &app,
                "PUT",
                &format!("/api/user/preferences/{key}"),
                Some(&tok),
                &[],
                Some(json!({ "value": "x" })),
            )
            .await;
            assert_eq!(st, StatusCode::FORBIDDEN, "key={key} put must 403");
        }

        // Bulk write with forbidden key fails atomically without partial writes
        let (st, _, _) = send_req(
            &app,
            "PUT",
            "/api/user/preferences",
            Some(&tok),
            &[],
            Some(json!({ "data": { "safe_key": "ok", "jwt_secret": "bad" } })),
        )
        .await;
        assert_eq!(st, StatusCode::FORBIDDEN);
        assert!(state
            .store
            .get_user_preference("admin", "safe_key")
            .await
            .unwrap()
            .is_none());

        // List filters out sensitive keys and returns normal preferences
        let (st, _, bytes) =
            send_req(&app, "GET", "/api/user/preferences", Some(&tok), &[], None).await;
        assert_eq!(st, StatusCode::OK);
        let listed: Value = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(listed["data"]["ui_density"], "compact");
        assert!(listed["data"].get("shortcut_token").is_none());
    }

    #[tokio::test]
    async fn notification_test_honors_content_image_body_alias_and_returns_message() {
        let received = Arc::new(Mutex::new(Vec::<Value>::new()));
        let rec_clone = received.clone();
        let mock_bark = Router::new().route(
            "/push",
            post(move |Json(payload): Json<Value>| {
                let rec = rec_clone.clone();
                async move {
                    rec.lock().unwrap().push(payload);
                    StatusCode::OK
                }
            }),
        );
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(listener, mock_bark).await;
        });

        let (_dir, state, app, tok) = setup_app().await;
        {
            let mut cfg = state.config_snapshot();
            cfg.notification.enabled = true;
            cfg.notification.barks = vec![BarkNotificationConfig {
                name: "bark-main".into(),
                url: format!("http://{addr}/push"),
                enabled: true,
                ..Default::default()
            }];
            state.persist_config(None, cfg).unwrap();
        }

        // Frontend contract: title + content + image -> returns clear `message`
        let (st, _, bytes) = send_req(
            &app,
            "POST",
            "/api/notification/test",
            Some(&tok),
            &[],
            Some(json!({
                "title": "Hexgate 测试通知",
                "content": "通知通道配置成功",
                "image": "https://img.example/poster.jpg"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let resp: Value = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(resp["sent"], true);
        assert_eq!(resp["delivered"], 1);
        assert_eq!(resp["message"], "测试通知已发送");

        // Legacy `body` alias also works
        let (st, _, bytes) = send_req(
            &app,
            "POST",
            "/api/notification/test",
            Some(&tok),
            &[],
            Some(json!({
                "title": "Legacy Title",
                "body": "Legacy Body"
            })),
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let resp2: Value = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(resp2["message"], "测试通知已发送");

        let payloads = received.lock().unwrap().clone();
        assert_eq!(payloads.len(), 2);
        assert_eq!(payloads[0]["title"], "Hexgate 测试通知");
        assert_eq!(payloads[0]["body"], "通知通道配置成功");
        assert_eq!(payloads[0]["image"], "https://img.example/poster.jpg");
        assert_eq!(payloads[1]["title"], "Legacy Title");
        assert_eq!(payloads[1]["body"], "Legacy Body");
    }

    #[tokio::test]
    async fn export_logs_renders_hexlog_v1_chinese_narrative() {
        let (_dir, state, app, tok) = setup_app().await;
        let ev = HexLogEvent::new("success", "organizer", "organizer.move")
            .narrative("已整理电影《沙丘》")
            .flow("/inbox/Dune.mkv", "/Movies/Dune (2021)/Dune.mkv")
            .metric("文件", "1 个")
            .group("归属", [HexLogFact::text("TMDB", "438631")]);
        state.emit_hexlog(&ev);

        let (st, headers, bytes) =
            send_req(&app, "GET", "/api/logs/export", Some(&tok), &[], None).await;
        assert_eq!(st, StatusCode::OK);
        assert!(headers
            .get(header::CONTENT_TYPE)
            .unwrap()
            .to_str()
            .unwrap()
            .contains("text/plain"));
        let text = String::from_utf8(bytes).unwrap();
        assert!(text.contains("◈ Hexgate · "));
        assert!(text.contains("整理 [SUCCESS]"));
        assert!(text.contains("已整理电影《沙丘》"));
        assert!(text.contains("  · 路径：/inbox/Dune.mkv ➔ /Movies/Dune (2021)/Dune.mkv"));
        assert!(text.contains("  · 归属：TMDB 438631"));
        assert!(text.contains("  · 指标：文件 1 个"));
    }

    #[tokio::test]
    async fn dashboard_overview_uses_live_monitor_snapshots_and_scheduler_bridge() {
        struct MockSchedulerBridge;
        impl SchedulerBridge for MockSchedulerBridge {
            fn list_jobs(&self) -> Vec<Value> {
                vec![json!({
                    "id": 42,
                    "kind": "strm",
                    "name": "Live STRM Job",
                    "next_at": "2026-12-26T12:00:00Z"
                })]
            }
            fn trigger_job<'a>(
                &'a self,
                _id: &'a str,
            ) -> Pin<Box<dyn Future<Output = hexgate_core::Result<Value>> + Send + 'a>> {
                Box::pin(async { Ok(json!({ "ok": true })) })
            }
        }

        let (_dir, state, app, tok) = setup_app().await;
        state.set_scheduler_bridge(Arc::new(MockSchedulerBridge));
        state
            .services
            .monitor
            .record_playback(
                ActivePlaybackSession {
                    session_id: "sess-live-1".into(),
                    user_id: "u-1".into(),
                    user_name: "Neo".into(),
                    item_id: "item-99".into(),
                    item_name: "The Matrix".into(),
                    client_ip: "203.0.113.10".into(),
                    network: "203.0.113.10".into(),
                    location: "上海 · 电信".into(),
                    driver: "115-main".into(),
                    device_name: "Apple TV".into(),
                    client_name: "Infuse".into(),
                    progress: 42.5,
                    position_ticks: 10_000_000,
                    runtime_ticks: 23_529_411,
                    started_at: "2026-12-26T06:00:00Z".into(),
                    ..Default::default()
                },
                5,
            )
            .await
            .unwrap();

        let (st, _, bytes) = send_req(
            &app,
            "GET",
            "/api/dashboard/overview?scope=panels",
            Some(&tok),
            &[],
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK);
        let overview: Value = serde_json::from_slice(&bytes).unwrap();
        let sess = &overview["emby_monitor"]["sessions"][0];
        assert_eq!(sess["session_id"], "sess-live-1");
        assert_eq!(sess["location"], "上海 · 电信");
        assert_eq!(sess["driver"], "115-main");
        assert_eq!(sess["progress_percent"], 42.5);
        assert_eq!(sess["position_ticks"], 10_000_000);
        assert_eq!(sess["runtime_ticks"], 23_529_411);

        assert_eq!(overview["scheduled_tasks"][0]["id"], 42);
        assert_eq!(overview["scheduled_tasks"][0]["name"], "Live STRM Job");
    }
}
