//! Plugin catalog, dynamic form options, instance CRUD, live connectivity testing,
//! universal auth/OAuth/QR flows (115 Cookie QR, Open115 PKCE QR, Guangya Device Code,
//! Cloud189 PC QR, Alipan OAuth QR), instance actions (including all 11 Dian115 actions),
//! diagnostics, and static-embedded packages & UI-bridge compatibility endpoints.

use std::collections::BTreeMap;
use std::sync::LazyLock;
use std::time::{Duration, Instant};

use axum::extract::{Path, Query, State};
use axum::http::header::{
    CACHE_CONTROL, CONTENT_SECURITY_POLICY, CONTENT_TYPE, PRAGMA, REFERRER_POLICY,
    X_CONTENT_TYPE_OPTIONS,
};
use axum::http::{HeaderValue, StatusCode};
use axum::response::{Html, IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::config::PluginInstanceConfig;
use hexgate_core::StorageDriver;
use hexgate_drivers::guangyapan::{DEFAULT_GUANGYA_ACCOUNT_BASE, GUANGYA_CLIENT_ID};
use hexgate_drivers::pan123::DEFAULT_PAN123_API;
use hexgate_drivers::{
    ALIPAN_AUTH_FLOW_ID, ALIPAN_AUTH_FLOW_KIND, AlipanConfig, AlipanDriver, AlipanQrPoll,
    AlipanQrSession, CLOUD189_AUTH_FLOW_ID, CLOUD189_AUTH_FLOW_KIND, Cloud189Config,
    Cloud189Driver, Cloud189QrPoll, Cloud189QrSession, GUANGYA_AUTH_FLOW_ID,
    GUANGYA_AUTH_FLOW_KIND, GuangyaConfig, GuangyaDeviceAuthPoll, GuangyaDeviceCode, GuangyaDriver,
    LocalFsDriver, OpenListConfig, OpenListDriver, Pan123Config, Pan123Driver, WebDavConfig,
    WebDavDriver,
};
use hexgate_p115::open_api::{DEFAULT_OPEN_CLIENT_ID, OPEN_PASSPORT_BASE};
use hexgate_p115::{OpenDeviceCodeSession, Pan115Client};
use hexgate_sources::downloaders::DownloaderClient;
use hexgate_sources::ptcatalog;
use hexgate_sources::{
    AnimeRssConfig, AnimeRssSource, AnimeSite, Dian115Config, Dian115Source, PanSouConfig,
    PanSouSource, PtSource, PtSourceConfig, QBittorrentClient, ResourceSource, TgChannelConfig,
    TgChannelSource, TransmissionClient,
};
use rand::rngs::OsRng;
use rand::RngCore;
use serde::Deserialize;
use serde_json::{json, Value};
use sha2::{Digest as _, Sha256};
use uuid::Uuid;

use crate::auth::AdminAuth;
use crate::routes::{api_err, api_ok};
use crate::state::{AppState, PluginOAuthPendingState};

const PLUGIN_OAUTH_STATE_TTL: Duration = Duration::from_secs(10 * 60);
const PLUGIN_UI_TICKET_TTL: Duration = Duration::from_secs(60);
const MAX_ACTIVE_UI_TICKETS: usize = 512;
const PLUGIN_SANDBOX_CSP: &str = "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; font-src 'self' data:; connect-src 'none'; frame-ancestors 'self'; form-action 'none'; base-uri 'none'";

// =============================================================================
// In-Memory Auth / OAuth / UI-Ticket Registries
// =============================================================================

#[derive(Clone)]
struct GuangyaAuthEntry {
    cfg: GuangyaConfig,
    code: GuangyaDeviceCode,
}

#[derive(Clone)]
struct Cloud189AuthEntry {
    cfg: Cloud189Config,
    session: Cloud189QrSession,
}

#[derive(Clone)]
struct AlipanAuthEntry {
    cfg: AlipanConfig,
    session: AlipanQrSession,
}

#[derive(Clone)]
struct Open115AuthEntry {
    client_id: String,
    session: OpenDeviceCodeSession,
}

#[derive(Clone)]
struct OAuthStartMeta {
    client_id: String,
    client_secret: String,
    token_url: String,
    base_url: String,
    created_at: Instant,
}

#[derive(Clone)]
struct PluginUiTicketEntry {
    plugin_id: String,
    created_at: Instant,
    expires_at: Instant,
}

static GUANGYA_AUTH_SESSIONS: LazyLock<DashMap<String, GuangyaAuthEntry>> =
    LazyLock::new(DashMap::new);
static CLOUD189_AUTH_SESSIONS: LazyLock<DashMap<String, Cloud189AuthEntry>> =
    LazyLock::new(DashMap::new);
static ALIPAN_AUTH_SESSIONS: LazyLock<DashMap<String, AlipanAuthEntry>> =
    LazyLock::new(DashMap::new);
static OPEN115_AUTH_SESSIONS: LazyLock<DashMap<String, Open115AuthEntry>> =
    LazyLock::new(DashMap::new);
static OAUTH_CALLBACK_RESULTS: LazyLock<DashMap<String, Value>> = LazyLock::new(DashMap::new);
static OAUTH_START_META: LazyLock<DashMap<String, OAuthStartMeta>> = LazyLock::new(DashMap::new);
static PLUGIN_UI_TICKETS: LazyLock<DashMap<String, PluginUiTicketEntry>> =
    LazyLock::new(DashMap::new);

pub fn routes() -> Router<AppState> {
    Router::new()
        // Catalog & listing
        .route("/api/plugins", get(list_plugins))
        .route("/api/plugins/catalog", get(get_plugin_catalog))
        // Dynamic form options
        .route(
            "/api/plugins/form-options",
            get(get_form_options).post(post_form_options),
        )
        .route(
            "/api/plugins/{id}/form-options",
            get(get_plugin_form_options).post(post_plugin_form_options),
        )
        // Ephemeral connectivity tests
        .route("/api/plugins/instances/test", post(test_plugin_instance_generic))
        .route("/api/plugins/{id}/instances/test", post(test_plugin_instance_typed))
        // Instance CRUD & secrets
        .route("/api/plugins/{id}/instances", post(create_plugin_instance))
        .route(
            "/api/plugins/{id}/instances/{instance_id}",
            put(update_plugin_instance).delete(delete_plugin_instance),
        )
        .route("/api/plugins/{id}/secrets/{key}", get(get_plugin_secret_status))
        // Universal auth flows (plugin-scoped + generic)
        .route("/api/plugins/auth/{flow}/start", post(auth_flow_start_generic))
        .route("/api/plugins/auth/{flow}/status", get(auth_flow_status_generic))
        .route("/api/plugins/{id}/auth/{flow}/start", post(auth_flow_start_typed))
        .route("/api/plugins/{id}/auth/{flow}/status", get(auth_flow_status_typed))
        // OAuth2 PKCE start & redirect callback token exchange
        .route("/api/plugins/oauth/start", post(oauth_start_generic))
        .route("/api/plugins/{id}/oauth/start", post(oauth_start_typed))
        .route("/api/plugins/oauth/callback", get(oauth_callback_generic))
        .route("/api/plugins/{id}/oauth/callback", get(oauth_callback_typed))
        .route(
            "/api/plugins/{id}/oauth/callback/{session_id}",
            get(oauth_callback_with_session),
        )
        // Plugin & instance action dispatch (115 coplay_*/QR, Dian115, PT, TG FTS5, cloud drivers)
        .route("/api/plugins/{id}/actions/{action}", post(plugin_action_typed))
        .route(
            "/api/plugins/instances/{instance_id}/actions/{action}",
            post(instance_action_generic),
        )
        .route(
            "/api/plugins/{id}/instances/{instance_id}/actions/{action}",
            post(instance_action_typed),
        )
        // Diagnostics
        .route(
            "/api/plugins/instances/{instance_id}/diagnose",
            post(diagnose_instance_generic),
        )
        .route(
            "/api/plugins/{id}/instances/{instance_id}/diagnose",
            post(diagnose_instance_typed),
        )
        // Static-embedded packages & Sandbox UI assets / bridge endpoints
        .route("/api/plugins/packages", get(list_plugin_packages))
        .route("/api/plugins/packages/inspect-url", post(inspect_package_url))
        .route(
            "/api/plugins/packages/install/upload",
            post(install_package_unsupported),
        )
        .route(
            "/api/plugins/packages/install/url",
            post(install_package_unsupported),
        )
        .route(
            "/api/plugins/packages/{id}/check-update",
            post(check_package_update),
        )
        .route(
            "/api/plugins/packages/{id}/upgrade",
            post(upgrade_package_embedded),
        )
        .route("/api/plugins/packages/{id}", delete(delete_package_unsupported))
        .route(
            "/api/plugins/ui-bridge",
            get(get_ui_bridge).post(get_ui_bridge),
        )
        .route("/api/plugins/{id}/ui-ticket", post(issue_ui_ticket))
        .route("/api/plugins/{id}/ui-assets", get(serve_ui_asset_root))
        .route("/api/plugins/{id}/ui-assets/{*filepath}", get(serve_ui_asset))
        .route(
            "/third-party-tools/plugin/{id}",
            get(serve_third_party_plugin_asset_root),
        )
        .route(
            "/third-party-tools/plugin/{id}/{*filepath}",
            get(serve_third_party_plugin_asset),
        )
        .route(
            "/api/plugins/{id}/instances/{instance_id}/ui-config",
            get(get_instance_ui_config).patch(patch_instance_ui_config),
        )
}

// =============================================================================
// Plugin Normalization & Built-in Manifest Catalog
// =============================================================================

fn normalize_plugin_type(raw: &str) -> String {
    match raw.trim().to_ascii_lowercase().as_str() {
        "guangya" | "guangyapan" => "guangyapan".into(),
        "aliyun" | "alipan" => "alipan".into(),
        "pan123" | "123pan" => "123pan".into(),
        "189" | "cloud189" => "cloud189".into(),
        "alist" | "openlist" => "openlist".into(),
        "localfs" | "local" => "local".into(),
        "nullbr" | "dian115" => "dian115".into(),
        "telegram" | "tg" => "tg".into(),
        "rss" | "mikan" | "nyaa" | "dmhy" | "anime" => "anime".into(),
        "torznab" | "pt" => "pt".into(),
        "qb" | "qbittorrent" => "qbittorrent".into(),
        "tr" | "transmission" => "transmission".into(),
        other => other.to_owned(),
    }
}

fn infer_plugin_category(plugin_type: &str) -> &'static str {
    match normalize_plugin_type(plugin_type).as_str() {
        "115" | "webdav" | "alipan" | "123pan" | "cloud189" | "openlist" | "guangyapan"
        | "local" => "storage",
        "pansou" | "dian115" | "tg" | "anime" | "pt" => "source",
        "qbittorrent" | "transmission" => "downloader",
        _ => "other",
    }
}

fn wrap_plugin_descriptor(mut manifest: Value, aliases: &[&str]) -> Value {
    let id = manifest
        .get("id")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_owned();
    let display_name = manifest
        .get("display_name")
        .and_then(Value::as_str)
        .unwrap_or(&id)
        .to_owned();
    let category = manifest
        .get("category")
        .and_then(Value::as_str)
        .unwrap_or("storage")
        .to_owned();
    let version = manifest
        .get("version")
        .and_then(Value::as_str)
        .unwrap_or(env!("CARGO_PKG_VERSION"))
        .to_owned();
    let description = manifest
        .get("description")
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_owned();

    // Ensure both `settings_schema` and `config_schema` are populated on every manifest so
    // both sectioned `PluginSchemaForm` and legacy flat `config_schema` consumers work 1:1.
    if manifest.get("settings_schema").is_none() {
        let fields = manifest
            .pointer("/config_schema/fields")
            .cloned()
            .unwrap_or_else(|| json!([]));
        if let Some(obj) = manifest.as_object_mut() {
            obj.insert(
                "settings_schema".into(),
                json!({
                    "version": 1,
                    "sections": [
                        {
                            "id": "general",
                            "title": "基础配置",
                            "fields": fields,
                        }
                    ]
                }),
            );
        }
    } else if manifest.get("config_schema").is_none() {
        let mut flat = Vec::new();
        if let Some(sections) = manifest
            .pointer("/settings_schema/sections")
            .and_then(Value::as_array)
        {
            for sec in sections {
                if let Some(fields) = sec.get("fields").and_then(Value::as_array) {
                    flat.extend(fields.iter().cloned());
                }
            }
        }
        if let Some(obj) = manifest.as_object_mut() {
            obj.insert("config_schema".into(), json!({ "fields": flat }));
        }
    }

    if let Some(obj) = manifest.as_object_mut() {
        obj.entry("name").or_insert_with(|| json!(display_name));
        obj.entry("kind").or_insert_with(|| json!(category));
        obj.entry("api_version").or_insert_with(|| json!("vfs.v1"));
        obj.entry("auth_flows").or_insert_with(|| json!([]));
        obj.entry("actions").or_insert_with(|| json!([]));
    }

    let settings_schema = manifest
        .get("settings_schema")
        .cloned()
        .unwrap_or_else(|| json!({ "version": 1, "sections": [] }));
    let capabilities = manifest
        .get("capabilities")
        .cloned()
        .unwrap_or_else(|| json!([]));
    let auth_flows = manifest
        .get("auth_flows")
        .cloned()
        .unwrap_or_else(|| json!([]));
    let actions = manifest.get("actions").cloned().unwrap_or_else(|| json!([]));
    let flat_fields = manifest
        .pointer("/config_schema/fields")
        .cloned()
        .unwrap_or_else(|| json!([]));

    json!({
        "id": id,
        "aliases": aliases,
        "name": display_name,
        "display_name": display_name,
        "category": category,
        "kind": category,
        "version": version,
        "description": description,
        "running": true,
        "ready": true,
        "status": "ready",
        "builtin": true,
        "embedded": true,
        "source": "builtin",
        "removable": false,
        "has_builtin_fallback": false,
        "binary_path": "embedded-static",
        "capabilities": capabilities,
        "settings_schema": settings_schema,
        "fields": flat_fields,
        "auth_flows": auth_flows,
        "actions": actions,
        "manifest": manifest,
    })
}

fn builtin_plugin_catalog() -> Vec<Value> {
    let ver = env!("CARGO_PKG_VERSION");
    vec![
        // ---- Storage Drivers (115 + 6 Cloud Drivers + Local) ----
        wrap_plugin_descriptor(
            json!({
                "id": "115",
                "category": "storage",
                "display_name": "115 网盘",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "115 网盘 Cookie / 开放平台双通道驱动（302 直链、秒传、转存、离线下载）",
                "capabilities": [
                    "vfs_read", "vfs_write", "tree_export", "search", "upload_stream",
                    "space_info", "stream_resolve", "rapid_upload", "share_transfer",
                    "offline_download", "playback_lease", "pickcode_lookup"
                ],
                "default_policy": { "api_qps": 1, "download_qps": 1, "max_concurrent": 3 },
                "auth_flows": [
                    { "id": "cookie_qrcode", "title": "115 App 扫码登录", "kind": "qrcode" },
                    { "id": "open_qrcode", "title": "115 开放平台扫码登录", "kind": "qrcode" },
                    { "id": "open_oauth", "title": "115 开放平台 OAuth 授权", "kind": "oauth" }
                ],
                "actions": [
                    { "id": "signin", "title": "每日签到", "description": "执行当前 115 Cookie 账号每日签到" },
                    { "id": "account_info", "title": "查询账号信息", "description": "查询 115 账号 VIP 到期与容量信息" },
                    {
                        "id": "share_list",
                        "title": "115 分享目录列表",
                        "description": "递归读取 115 分享链接中的文件清单供精准选集转存",
                        "input_schema": {
                            "fields": [
                                { "key": "link", "label": "分享链接", "type": "text", "required": true, "placeholder": "https://115.com/s/xxxx?password=yyyy" }
                            ]
                        }
                    },
                    {
                        "id": "share_transfer",
                        "title": "115 分享链接转存",
                        "description": "解析 115 分享链接并转存至指定网盘目录",
                        "input_schema": {
                            "fields": [
                                { "key": "link", "label": "分享链接", "type": "text", "required": true, "placeholder": "https://115.com/s/xxxx?password=yyyy" },
                                { "key": "save_path", "label": "保存路径", "type": "text", "required": true, "placeholder": "/待整理" }
                            ]
                        }
                    },
                    {
                        "id": "offline_add",
                        "title": "添加离线下载",
                        "description": "向当前 115 账号提交磁力或 HTTP 离线任务",
                        "input_schema": {
                            "fields": [
                                { "key": "urls", "label": "下载链接", "type": "text", "required": true, "placeholder": "支持换行分隔多个链接" },
                                { "key": "dir_id", "label": "目标目录 ID", "type": "text", "default": "0" }
                            ]
                        }
                    },
                    { "id": "cookie_qrcode_result", "title": "获取 115 扫码结果", "description": "换取 115 App 扫码登录 Cookie 凭证" },
                    { "id": "coplay_status", "title": "同播复制状态", "description": "查看 115 同播复制活跃会话、待清理副本与目录缓存统计" },
                    { "id": "coplay_cleanup", "title": "清理过期同播副本", "description": "立即扫描并删除已过期的 115 同播复制临时副本" },
                    { "id": "coplay_reset", "title": "重置同播复制缓存", "description": "清空 115 同播复制会话与目录缓存状态" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "auth_mode", "label": "认证方式", "type": "select", "default": "cookie", "options": ["cookie", "open115"] },
                        { "key": "role", "label": "账号角色", "type": "select", "default": "main", "options": ["main", "guest", "personal"] },
                        { "key": "token", "label": "115 Cookie", "type": "password", "secret": true, "placeholder": "UID=...; CID=...; SEID=...; KID=..." },
                        { "key": "refresh_token", "label": "开放平台 Refresh Token（open115 模式）", "type": "password", "secret": true },
                        { "key": "root_path", "label": "根目录", "type": "text", "default": "/" },
                        { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "redirect", "options": ["auto", "redirect", "proxy"] }
                    ]
                }
            }),
            &["p115"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "webdav",
                "category": "storage",
                "display_name": "WebDAV",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "标准 WebDAV 存储驱动（Basic/Digest/Bearer，支持流式代理与 302）",
                "capabilities": ["vfs_read", "vfs_write", "tree_export", "upload_stream", "stream_resolve"],
                "default_policy": { "api_qps": 0, "download_qps": 0, "max_concurrent": 0 },
                "auth_flows": [],
                "actions": [
                    { "id": "space_info", "title": "查询容量信息", "description": "查询 WebDAV 存储空间信息" },
                    { "id": "list_root", "title": "列出根目录", "description": "读取 WebDAV 根目录条目" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "base_url", "label": "服务地址 Base URL", "type": "url", "required": true, "placeholder": "https://example.com/dav" },
                        { "key": "root_path", "label": "远程根路径 Root Path", "type": "text", "default": "/", "placeholder": "/" },
                        { "key": "username", "label": "用户名", "type": "text", "placeholder": "username" },
                        { "key": "password", "label": "密码", "type": "password", "secret": true, "placeholder": "••••••••" },
                        { "key": "token", "label": "Bearer Token（可选）", "type": "password", "secret": true, "placeholder": "可选静态令牌", "help": "填写后优先使用 Bearer 鉴权" },
                        { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "auto", "options": ["auto", "redirect", "proxy"] },
                        { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
                    ]
                }
            }),
            &[],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "openlist",
                "category": "storage",
                "display_name": "OpenList / AList",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "OpenList / AList v3 存储驱动（JWT 鉴权、302 直链重定向、文件管理）",
                "capabilities": ["vfs_read", "vfs_write", "tree_export", "search", "upload_stream", "stream_resolve"],
                "default_policy": { "api_qps": 0, "download_qps": 0, "max_concurrent": 0 },
                "auth_flows": [],
                "actions": [
                    { "id": "space_info", "title": "查询容量信息", "description": "查询 OpenList 存储空间信息" },
                    { "id": "list_root", "title": "列出根目录", "description": "读取 OpenList 根目录条目" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "base_url", "label": "服务地址 Base URL", "type": "url", "required": true, "placeholder": "http://127.0.0.1:5244" },
                        { "key": "root_path", "label": "远程根路径 Root Path", "type": "text", "default": "/", "placeholder": "/" },
                        { "key": "token", "label": "API Token（优先于账密）", "type": "password", "secret": true, "placeholder": "可选静态令牌", "help": "推荐优先使用长期 Token；未填时使用用户名密码登录" },
                        { "key": "username", "label": "用户名（若用 Token 可留空）", "type": "text", "placeholder": "username" },
                        { "key": "password", "label": "密码", "type": "password", "secret": true, "placeholder": "••••••••" },
                        { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "auto", "options": ["auto", "redirect", "proxy"] },
                        { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
                    ]
                }
            }),
            &["alist"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "alipan",
                "category": "storage",
                "display_name": "阿里云盘 (OpenAPI)",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "阿里云盘官方 OpenAPI 驱动（资源库/备份盘、自建 OAuth 扫码、秒传与 302 直链）",
                "capabilities": ["vfs_read", "vfs_write", "tree_export", "search", "upload_stream", "space_info", "stream_resolve"],
                "default_policy": { "api_qps": 3, "download_qps": 1, "max_concurrent": 3 },
                "auth_flows": [
                    {
                        "id": ALIPAN_AUTH_FLOW_ID,
                        "title": "阿里云盘 App 扫码授权（自有应用）",
                        "kind": ALIPAN_AUTH_FLOW_KIND,
                        "param_fields": ["client_id", "client_secret", "base_url"]
                    }
                ],
                "actions": [
                    { "id": "account_info", "title": "查询账号与空间信息", "description": "获取阿里云盘用户 ID、当前 Drive ID 与总/已用空间" }
                ],
                "settings_schema": {
                    "version": 1,
                    "sections": [
                        {
                            "id": "auth",
                            "title": "OpenAPI 鉴权",
                            "description": "兼容 OpenList aliyundrive_open 刷新方式：填写自有 ClientID/Secret 后可点击上方按钮直接扫码拿 Token；也可启用在线刷新 API 或直接粘贴 Refresh Token。",
                            "fields": [
                                { "key": "refresh_token", "label": "Refresh Token", "type": "password", "secret": true, "placeholder": "阿里云盘 OpenAPI refresh_token（扫码可自动回填）" },
                                { "key": "use_online_api", "label": "使用在线刷新 API", "type": "boolean", "default": true, "help": "未填写自有 ClientID/Secret 时通过在线 API 刷新令牌；使用自有应用扫码后会自动关闭此项" },
                                { "key": "api_url_address", "label": "在线刷新 API 地址", "type": "url", "default": "https://api.oplist.org/alicloud/renewapi", "placeholder": "https://api.oplist.org/alicloud/renewapi" },
                                { "key": "alipan_type", "label": "在线刷新凭证类型", "type": "select", "default": "default", "options": ["default", "alipanTV"] },
                                { "key": "client_id", "label": "自有 Client ID（可选）", "type": "text", "placeholder": "自有应用扫码或本地刷新时必填" },
                                { "key": "client_secret", "label": "自有 Client Secret（可选）", "type": "password", "secret": true, "placeholder": "自有应用扫码或本地刷新时必填" },
                                { "key": "token", "label": "静态 Access Token（可选）", "type": "password", "secret": true, "placeholder": "仅当手动维护短期令牌时填写" },
                                { "key": "base_url", "label": "自定义 OpenAPI 域名（可选）", "type": "url", "placeholder": "https://openapi.alipan.com" }
                            ]
                        },
                        {
                            "id": "storage",
                            "title": "网盘空间与播放",
                            "fields": [
                                { "key": "drive_type", "label": "空间类型", "type": "select", "default": "resource", "options": ["resource", "backup", "default"], "help": "resource=资源库，backup=备份盘" },
                                { "key": "root_path", "label": "远程根路径", "type": "text", "default": "/", "placeholder": "/" },
                                { "key": "root_folder_id", "label": "根目录 ID（可选，默认 root）", "type": "text", "placeholder": "root" },
                                { "key": "remove_way", "label": "删除方式", "type": "select", "default": "trash", "options": ["trash", "delete"] },
                                { "key": "rapid_upload", "label": "启用秒传检测", "type": "boolean", "default": true },
                                { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "redirect", "options": ["auto", "redirect", "proxy"] },
                                { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
                            ]
                        }
                    ]
                }
            }),
            &["aliyun"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "123pan",
                "category": "storage",
                "display_name": "123云盘 (OpenAPI)",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "123 云盘官方 OpenAPI 驱动（Client Credentials、直链/302 播放、离线下载）",
                "capabilities": ["vfs_read", "vfs_write", "tree_export", "search", "upload_stream", "space_info", "stream_resolve", "offline_download"],
                "default_policy": { "api_qps": 8, "download_qps": 4, "max_concurrent": 4 },
                "auth_flows": [],
                "actions": [
                    { "id": "account_info", "title": "查询账号与空间信息", "description": "获取 123云盘 UID、昵称、会员状态、空间用量及剩余直链流量" },
                    {
                        "id": "offline_download",
                        "title": "提交离线下载任务",
                        "description": "通过 123 OpenAPI 提交 HTTP/HTTPS 离线下载任务",
                        "input_schema": {
                            "fields": [
                                { "key": "url", "label": "下载链接", "type": "url", "required": true, "placeholder": "https://example.com/video.mkv" },
                                { "key": "dir_id", "label": "目标目录 ID（可选）", "type": "text", "placeholder": "留空保存到默认离线目录" },
                                { "key": "file_name", "label": "自定义文件名（可选）", "type": "text", "placeholder": "留空自动识别" }
                            ]
                        }
                    },
                    {
                        "id": "offline_status",
                        "title": "查询离线任务进度",
                        "description": "根据离线下载返回的 TaskID 查询当前下载进度与状态",
                        "input_schema": {
                            "fields": [
                                { "key": "task_id", "label": "离线任务 ID", "type": "text", "required": true, "placeholder": "输入提交离线任务时返回的 task_id" }
                            ]
                        }
                    }
                ],
                "settings_schema": {
                    "version": 1,
                    "sections": [
                        {
                            "id": "auth",
                            "title": "开放平台鉴权",
                            "description": "在 123云盘开放平台 (123pan.com/developer) 获取 ClientID 与 ClientSecret，或直接填入 Access Token。",
                            "fields": [
                                { "key": "client_id", "label": "Client ID", "type": "text", "placeholder": "开放平台应用 ClientID" },
                                { "key": "client_secret", "label": "Client Secret", "type": "password", "secret": true, "placeholder": "开放平台应用 ClientSecret" },
                                { "key": "token", "label": "Access Token（可选，优先于 ClientID）", "type": "password", "secret": true, "placeholder": "已有静态 Access Token 时可直填" },
                                { "key": "base_url", "label": "自定义 API 地址（可选）", "type": "url", "placeholder": "https://open-api.123pan.com", "help": "留空使用官方开放平台地址" }
                            ]
                        },
                        {
                            "id": "storage",
                            "title": "目录与播放",
                            "fields": [
                                { "key": "root_path", "label": "远程根路径", "type": "text", "default": "/", "placeholder": "/" },
                                { "key": "root_folder_id", "label": "根目录 ID（可选，优先于根路径）", "type": "text", "placeholder": "0" },
                                { "key": "use_direct_link", "label": "优先使用直链空间接口", "type": "boolean", "default": false },
                                { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "redirect", "options": ["auto", "redirect", "proxy"] },
                                { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
                            ]
                        }
                    ]
                }
            }),
            &["pan123"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "cloud189",
                "category": "storage",
                "display_name": "天翼云盘 (PC协议)",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "天翼云盘 PC 扫码驱动（个人盘 / 家庭云、HMAC 签名直链与文件管理）",
                "capabilities": ["vfs_read", "vfs_write", "tree_export", "search", "upload_stream", "space_info", "stream_resolve"],
                "default_policy": { "api_qps": 5, "download_qps": 3, "max_concurrent": 4 },
                "auth_flows": [
                    {
                        "id": CLOUD189_AUTH_FLOW_ID,
                        "title": "天翼云盘 App 扫码登录",
                        "kind": CLOUD189_AUTH_FLOW_KIND
                    }
                ],
                "actions": [
                    { "id": "account_info", "title": "查询账号与容量信息", "description": "获取天翼云盘登录账号、个人云/家庭云容量及家庭云列表" }
                ],
                "settings_schema": {
                    "version": 1,
                    "sections": [
                        {
                            "id": "auth",
                            "title": "账号授权",
                            "description": "推荐点击「天翼云盘 App 扫码登录」自动回填 Access Token 与 Refresh Token，避免密码登录触发短信或图形验证码风控。",
                            "fields": [
                                { "key": "refresh_token", "label": "Refresh Token（推荐，用于自动续期）", "type": "password", "secret": true, "placeholder": "扫码登录自动回填" },
                                { "key": "access_token", "label": "Access Token（可选）", "type": "password", "secret": true, "placeholder": "扫码登录自动回填" }
                            ]
                        },
                        {
                            "id": "storage",
                            "title": "个人云 / 家庭云与播放",
                            "fields": [
                                { "key": "drive_type", "label": "云盘空间", "type": "select", "default": "personal", "options": ["personal", "family"], "help": "personal=个人云，family=家庭云" },
                                { "key": "family_id", "label": "家庭云 ID（仅家庭云，留空自动探测）", "type": "text", "placeholder": "留空自动获取第一个家庭云" },
                                { "key": "root_path", "label": "远程根路径", "type": "text", "default": "/", "placeholder": "/" },
                                { "key": "root_folder_id", "label": "根目录 ID（可选）", "type": "text", "placeholder": "个人云默认 -11，家庭云默认为空" },
                                { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "redirect", "options": ["auto", "redirect", "proxy"] },
                                { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
                            ]
                        }
                    ]
                }
            }),
            &["189"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "guangyapan",
                "category": "storage",
                "display_name": "光鸭云盘 (迅雷)",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "光鸭云盘（GuangyaPan）OAuth 设备码驱动（302 直链、秒传、云端收藏离线任务）",
                "capabilities": ["vfs_read", "vfs_write", "tree_export", "search", "upload_stream", "space_info", "stream_resolve", "offline_download"],
                "default_policy": { "api_qps": 4, "download_qps": 3, "max_concurrent": 4 },
                "auth_flows": [
                    {
                        "id": GUANGYA_AUTH_FLOW_ID,
                        "title": "光鸭云盘扫码授权",
                        "kind": GUANGYA_AUTH_FLOW_KIND,
                        "param_fields": ["device_id"]
                    }
                ],
                "actions": [
                    { "id": "account_info", "title": "查询账号与空间资产", "description": "获取光鸭云盘用户信息、VIP 状态、总/已用空间及剩余直链流量" },
                    {
                        "id": "offline_download",
                        "title": "提交云添加离线任务",
                        "description": "支持磁力链接 (magnet)、ed2k、迅雷链与 HTTP/HTTPS 链接云添加",
                        "input_schema": {
                            "fields": [
                                { "key": "url", "label": "资源链接", "type": "text", "required": true, "placeholder": "magnet:?xt=urn:btih:..." },
                                { "key": "parent_id", "label": "目标目录 ID（可选）", "type": "text", "placeholder": "留空保存到当前根目录" },
                                { "key": "new_name", "label": "自定义名称（可选）", "type": "text", "placeholder": "留空使用默认名称" }
                            ]
                        }
                    },
                    {
                        "id": "offline_tasks",
                        "title": "查询离线任务列表",
                        "description": "查看最近的光鸭云添加离线任务状态，或按指定 TaskID 筛选",
                        "input_schema": {
                            "fields": [
                                { "key": "task_id", "label": "指定任务 ID（可选）", "type": "text", "placeholder": "留空列出最近的离线任务" },
                                { "key": "limit", "label": "返回条数", "type": "number", "default": 20, "placeholder": "20" }
                            ]
                        }
                    }
                ],
                "settings_schema": {
                    "version": 1,
                    "sections": [
                        {
                            "id": "auth",
                            "title": "账号凭证",
                            "description": "推荐点击「光鸭云盘扫码授权」自动获取并回填凭证；也可手动填写 Access Token / Refresh Token。",
                            "fields": [
                                { "key": "refresh_token", "label": "Refresh Token（推荐，用于自动续期）", "type": "password", "secret": true, "placeholder": "扫码授权自动回填" },
                                { "key": "access_token", "label": "Access Token（可选）", "type": "password", "secret": true, "placeholder": "已有短期令牌时可填写" },
                                { "key": "device_id", "label": "Device ID（可选）", "type": "text", "placeholder": "留空自动生成 32 位十六进制设备标识" }
                            ]
                        },
                        {
                            "id": "storage",
                            "title": "目录与播放",
                            "fields": [
                                { "key": "root_path", "label": "远程根路径", "type": "text", "default": "/", "placeholder": "/" },
                                { "key": "root_folder_id", "label": "根目录 ID（可选，优先于根路径）", "type": "text", "placeholder": "留空为云盘根目录" },
                                { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "redirect", "options": ["auto", "redirect", "proxy"] },
                                { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
                            ]
                        }
                    ]
                }
            }),
            &["guangya"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "local",
                "category": "storage",
                "display_name": "本地文件系统",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "挂载本机或外接硬盘目录作为存储源",
                "capabilities": ["vfs_read", "vfs_write", "stream_resolve"],
                "auth_flows": [],
                "actions": [
                    { "id": "space_info", "title": "查询磁盘空间", "description": "查询本地挂载目录磁盘空间" },
                    { "id": "list_root", "title": "列出根目录", "description": "读取本地目录内容" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "base_url", "label": "本地目录路径", "type": "text", "required": true }
                    ]
                }
            }),
            &["localfs"],
        ),
        // ---- Resource Sources (5 Built-in Sources) ----
        wrap_plugin_descriptor(
            json!({
                "id": "pansou",
                "category": "source",
                "display_name": "PanSou 多网盘聚合源",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "PanSou 聚合网盘搜索源（支持 115 / 夸克 / 阿里 / 天翼等云盘筛选与被动 Feed）",
                "capabilities": ["source_search", "source_feed", "source_diagnose", "source_cloud_share"],
                "default_policy": { "api_qps": 1, "min_interval_sec": 1.5, "jitter_ratio": 0.2, "max_concurrent": 2 },
                "auth_flows": [],
                "actions": [
                    { "id": "diagnose", "title": "连通性诊断", "description": "检测 PanSou 服务健康状态与搜索返回样本" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "base_url", "label": "PanSou 服务地址", "type": "url", "required": true, "placeholder": "http://127.0.0.1:8888" },
                        { "key": "token", "label": "API Token（可选）", "type": "password", "secret": true, "placeholder": "Bearer Token 或 X-API-Key" },
                        { "key": "cloud_types", "label": "网盘类型过滤（可选）", "type": "text", "placeholder": "115,quark,123,aliyun,baidu,magnet" },
                        { "key": "feed_keywords", "label": "被动 Feed 关键词（可选）", "type": "text", "placeholder": "4K,HDR,杜比视界" },
                        { "key": "proxy_url", "label": "独立代理地址（可选，留空跟随系统代理）", "type": "text" },
                        { "key": "timeout_sec", "label": "请求超时（秒）", "type": "number", "default": 20 }
                    ]
                }
            }),
            &[],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "dian115",
                "category": "source",
                "display_name": "颠影（MADREEL）115 影视库",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "点115 / MADREEL 协议源（多账号池、Turnstile、积分预算护栏、大包/公开合集与 11 项标准动作）",
                "capabilities": ["source_search", "source_payload", "source_diagnose", "source_cloud_share", "source_tmdb_indexed"],
                "default_policy": { "api_qps": 0.8, "min_interval_sec": 1.0, "jitter_ratio": 0.2, "max_concurrent": 2 },
                "scheduled_actions": [
                    {
                        "id": "auto_signin",
                        "action_id": "checkin",
                        "title": "自动签到",
                        "default_cron": "0 5 8 * * *",
                        "enable_extra_key": "auto_signin",
                        "mode_extra_key": "signin_mode",
                        "catchup_after_hour": 8
                    }
                ],
                "ui_entry": {
                    "enabled": true,
                    "title": "颠影资源与权益",
                    "description": "多账号积分/解锁额度看板、大包专区搜索与解锁投递、公开片单浏览与一键订阅",
                    "entry_path": "index.html",
                    "width": "1060px",
                    "height": 720,
                    "permissions": ["action", "dispatch_source", "read_subscriptions", "read_search_meta", "create_subscription"]
                },
                "auth_flows": [],
                "actions": [
                    { "id": "checkin", "title": "立即签到", "description": "调用颠影每日签到接口获取积分" },
                    { "id": "daily_signin", "title": "每日签到（兼容别名）", "description": "执行颠影每日签到获取积分" },
                    { "id": "account_info", "title": "查询账号与积分", "description": "查询所有颠影账号积分、每日解锁额度、VIP 状态与本地解锁缓存统计" },
                    { "id": "account_status", "title": "查询账号状态（兼容别名）", "description": "查询所有颠影账号积分、解锁额度与健康状态" },
                    { "id": "entitlements", "title": "刷新每日解锁额度", "description": "同步所有颠影账号的今日普通解锁与大包解锁剩余额度" },
                    { "id": "list_big_packages", "title": "浏览大包专区", "description": "检索与筛选颠影大包专区资源" },
                    { "id": "big_package_detail", "title": "查看大包详情", "description": "获取指定大包资源的详情与可解锁分享版本" },
                    { "id": "list_collections", "title": "浏览公开片单", "description": "检索与筛选颠影公开片单" },
                    { "id": "collection_detail", "title": "查看片单详情", "description": "获取片单元数据、条目列表与去重后的可订阅 TMDB 影视清单" },
                    { "id": "unlock_share", "title": "手动解锁单个分享", "description": "使用多账号负载均衡手动解锁指定 share_id" },
                    { "id": "unlock_resource", "title": "手动解锁资源（兼容别名）", "description": "使用多账号负载均衡手动解锁指定 share_id / resource_id" },
                    { "id": "relogin", "title": "刷新账号登录态", "description": "使用已保存的邮箱与密码重新登录颠影并刷新 portal_token" },
                    { "id": "test_turnstile", "title": "测试 Turnstile 求解", "description": "按当前站点策略调用 Turnstile 求解服务生成一次登录 token" },
                    { "id": "clear_unlock_cache", "title": "清理本地解锁缓存", "description": "清空本地已解锁链接缓存" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "base_url", "label": "站点地址", "type": "url", "default": "https://m.dian115.com" },
                        { "key": "username", "label": "登录邮箱", "type": "text" },
                        { "key": "password", "label": "登录密码", "type": "password", "secret": true },
                        { "key": "token", "label": "portal_token Cookie（可选，Turnstile 兜底）", "type": "password", "secret": true, "advanced": true },
                        { "key": "accounts", "label": "多账号列表（每行一个，解锁自动负载均衡）", "type": "textarea", "secret": true },
                        { "key": "turnstile_solver_url", "label": "Turnstile 求解服务地址（可选）", "type": "url", "advanced": true },
                        { "key": "turnstile_solver_key", "label": "Turnstile 求解服务 Key（可选）", "type": "password", "secret": true, "advanced": true },
                        { "key": "auto_unlock_paid", "label": "订阅自动消耗积分解锁", "type": "boolean", "default": false },
                        { "key": "daily_point_budget", "label": "每日自动解锁积分预算", "type": "number", "default": 30 },
                        { "key": "auto_signin", "label": "每日自动签到", "type": "boolean", "default": false },
                        { "key": "signin_mode", "label": "签到模式", "type": "select", "default": "normal", "options": ["normal", "lucky"] }
                    ]
                }
            }),
            &["nullbr"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "tg",
                "category": "source",
                "display_name": "Telegram 频道网盘源（公开 + 登录态 + 实时/历史索引）",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "Telegram 公开频道网页抓取与全文检索（内置资源频道预设与历史增量索引）",
                "capabilities": ["source_search", "source_feed", "source_diagnose", "source_cloud_share"],
                "default_policy": { "api_qps": 0.5, "min_interval_sec": 2.0, "jitter_ratio": 0.25, "max_concurrent": 2 },
                "auth_flows": [
                    { "id": "qr_login", "title": "Telegram 扫码登录（私密/需登录频道）", "kind": "qrcode" }
                ],
                "actions": [
                    { "id": "sync_latest", "title": "增量同步最新消息", "description": "立即抓取各频道最新消息并写入本地 FTS5 历史索引库" },
                    { "id": "search_history", "title": "检索本地历史索引", "description": "在本地 FTS5 历史索引库中按关键词/TMDB/IMDb/豆瓣快速检索" },
                    { "id": "history_status", "title": "查看历史索引状态", "description": "查看本地 SQLite FTS5 历史索引库条目统计与回溯进度" },
                    { "id": "index_stats", "title": "查看索引统计（兼容别名）", "description": "查看本地 FTS5 历史索引条目与频道统计" },
                    { "id": "rebuild_fts", "title": "重建 FTS5 全文索引", "description": "重建本地 Telegram 历史消息 SQLite FTS5 全文索引" },
                    { "id": "clear_history", "title": "清空本地历史索引", "description": "清空本地历史索引记录与回溯游标" },
                    { "id": "list_channels", "title": "读取已配置频道", "description": "列出当前实例已配置的 Telegram 资源频道" },
                    { "id": "status", "title": "查看通道状态", "description": "查看 Telegram 频道索引与实时监听状态" },
                    { "id": "realtime_status", "title": "查看实时监听状态", "description": "查看已登录 MTProto 秒级实时监听状态" },
                    { "id": "start_backfill", "title": "回溯历史消息建库", "description": "限速翻页抓取所配频道的历史消息写入本地索引库" },
                    { "id": "stop_backfill", "title": "停止历史回溯", "description": "取消正在运行中的频道历史回溯任务" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "channels", "label": "频道列表（支持公开与私密频道）", "type": "textarea", "required": true },
                        { "key": "fetch_mode", "label": "抓取模式", "type": "select", "default": "auto", "options": ["auto", "web", "mtproto"] },
                        { "key": "cloud_types", "label": "仅保留网盘类型（可选）", "type": "text" },
                        { "key": "search_pages", "label": "在线搜索翻页深度", "type": "number", "default": 2 },
                        { "key": "token", "label": "Telegram 登录会话（Session，可选）", "type": "password", "secret": true },
                        { "key": "proxy_url", "label": "独立代理地址（可选，留空跟随系统代理）", "type": "text" }
                    ]
                }
            }),
            &["telegram"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "anime",
                "category": "source",
                "display_name": "动漫 / 公开 BT 源",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "蜜柑计划 / Nyaa / 动漫花园番剧 RSS 订阅与磁力检索",
                "capabilities": ["source_search", "source_feed", "source_payload", "source_diagnose", "source_torrent"],
                "default_policy": { "api_qps": 1.0, "min_interval_sec": 1.5, "jitter_ratio": 0.2, "max_concurrent": 2 },
                "auth_flows": [],
                "actions": [
                    { "id": "diagnose", "title": "连通性诊断", "description": "检测站点 RSS 与搜索可用性" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "site", "label": "站点预设", "type": "select", "required": true, "default": "mikan", "options": ["mikan", "nyaa", "dmhy"] },
                        { "key": "base_url", "label": "站点地址 / 镜像域名（可选）", "type": "url" },
                        { "key": "custom_rss_url", "label": "自定义 RSS 订阅链接（可选）", "type": "url" },
                        { "key": "subgroups", "label": "字幕组 / 发布组白名单（可选）", "type": "text" },
                        { "key": "exclude_keywords", "label": "排除关键词（可选）", "type": "text" },
                        { "key": "nyaa_category", "label": "Nyaa 分类代码（仅 Nyaa 生效）", "type": "text", "default": "1_0" },
                        { "key": "nyaa_filter", "label": "Nyaa 过滤模式（仅 Nyaa 生效）", "type": "select", "default": "0", "options": ["0", "1", "2"] },
                        { "key": "proxy_url", "label": "独立代理地址（可选，留空跟随系统代理）", "type": "text" }
                    ]
                }
            }),
            &["rss", "mikan", "nyaa", "dmhy"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "pt",
                "category": "source",
                "display_name": "声明式 PT 站点引擎",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "内置 28 个中文 PT 站点 + NexusPHP / M-Team API / Torznab / 自定义适配包",
                "capabilities": ["source_search", "source_feed", "source_detail", "source_payload", "source_diagnose", "source_torrent"],
                "default_policy": { "api_qps": 0.33, "min_interval_sec": 3.0, "jitter_ratio": 0.25, "max_concurrent": 1 },
                "auth_flows": [],
                "actions": [
                    { "id": "list_site_catalog", "title": "列出内置与自定义 PT 站点目录", "description": "返回内置站点预设与自定义适配包合并后的站点清单" },
                    { "id": "discover_rss", "title": "自动提取 Passkey 并生成 RSS 链接", "description": "使用当前站点 Cookie 从 usercp.php 自动提取 passkey 并生成标准 torrentrss.php 链接" },
                    { "id": "discover_passkey", "title": "提取 Passkey（兼容别名）", "description": "discover_rss 的兼容别名，提取 Passkey 与自动 RSS 链接" },
                    { "id": "keepalive", "title": "执行网页保活与登录态检测", "description": "Cookie 型站点低频访问首页刷新活跃时间并检测 Cookie 是否失效" },
                    { "id": "checkin", "title": "执行标准 NexusPHP 站点签到", "description": "仅对声明支持无验证码签到的站点执行每日 attendance 签到" },
                    { "id": "fetch_rss", "title": "抓取并解析站点 RSS", "description": "按配置或指定 RSS 链接实时解析最新种子" },
                    { "id": "diagnose", "title": "连通性诊断", "description": "检测 PT 站点登录态、搜索与 RSS 可用性" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "site_id", "label": "站点标识（如 hdsky / mteam）", "type": "text", "required": true, "placeholder": "hdsky" },
                        { "key": "driver", "label": "站点驱动类型", "type": "select", "default": "nexusphp", "options": ["nexusphp", "mteam_api", "custom_script"] },
                        { "key": "base_url", "label": "站点 Web 地址（内置站可留空）", "type": "url" },
                        { "key": "api_url", "label": "API 基地址（API 站必填）", "type": "url" },
                        { "key": "token", "label": "Cookie / API Key", "type": "password", "secret": true },
                        { "key": "passkey", "label": "下载 / RSS Passkey（可选）", "type": "password", "secret": true },
                        { "key": "rss_url", "label": "自定义 RSS 订阅链接（可选）", "type": "url" },
                        { "key": "feed_mode", "label": "被动巡检（Feed）模式", "type": "select", "default": "auto", "options": ["auto", "rss_only", "web_only"] },
                        { "key": "auto_confirm_announcement", "label": "自动确认站点强制公告", "type": "boolean", "default": true },
                        { "key": "keepalive_enabled", "label": "开启低频网页保活", "type": "boolean", "default": true },
                        { "key": "auto_checkin", "label": "开启每日自动签到（仅标准 NexusPHP）", "type": "boolean", "default": false },
                        { "key": "user_agent", "label": "User-Agent", "type": "text" },
                        { "key": "site_config_yaml", "label": "自定义站点 YAML 覆盖（可选）", "type": "textarea" }
                    ]
                }
            }),
            &["torznab"],
        ),
        // ---- Downloaders (2 Built-in Downloaders) ----
        wrap_plugin_descriptor(
            json!({
                "id": "qbittorrent",
                "category": "downloader",
                "display_name": "qBittorrent 下载器",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "qBittorrent WebUI v2 全功能客户端（限速、种子上传、三层路径探测、Tracker 与队列管理）",
                "capabilities": ["download_submit", "download_query", "download_delete", "download_file_select", "download_move", "download_limits"],
                "default_policy": { "api_qps": 5.0, "max_concurrent": 4 },
                "auth_flows": [],
                "actions": [
                    { "id": "status", "title": "查询下载器状态", "description": "获取 qBittorrent 版本与可用磁盘空间" },
                    { "id": "get_limits", "title": "查询限速配置", "description": "获取当前全局上传/下载限速" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "base_url", "label": "WebUI 地址", "type": "url", "required": true, "placeholder": "http://127.0.0.1:8080" },
                        { "key": "username", "label": "用户名", "type": "text", "placeholder": "admin" },
                        { "key": "password", "label": "密码", "type": "password", "secret": true },
                        { "key": "default_save_path", "label": "默认下载目录（qB 视角）", "type": "text", "placeholder": "/downloads/hexgate" },
                        { "key": "local_save_path", "label": "本机对应路径（同路径留空）", "type": "text" },
                        { "key": "default_category", "label": "默认分类", "type": "text", "default": "hexgate" },
                        { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
                    ]
                }
            }),
            &["qb"],
        ),
        wrap_plugin_descriptor(
            json!({
                "id": "transmission",
                "category": "downloader",
                "display_name": "Transmission 下载器",
                "version": ver,
                "api_version": "vfs.v1",
                "description": "Transmission JSON-RPC 客户端（全任务控制、限速、种子上传与路径自动探测）",
                "capabilities": ["download_submit", "download_query", "download_delete", "download_file_select", "download_move", "download_limits"],
                "default_policy": { "api_qps": 5.0, "max_concurrent": 4 },
                "auth_flows": [],
                "actions": [
                    { "id": "status", "title": "查询下载器状态", "description": "获取 Transmission 版本与可用磁盘空间" },
                    { "id": "get_limits", "title": "查询限速配置", "description": "获取当前全局上传/下载限速" }
                ],
                "config_schema": {
                    "fields": [
                        { "key": "base_url", "label": "RPC 地址", "type": "url", "required": true, "placeholder": "http://127.0.0.1:9091/transmission/rpc" },
                        { "key": "username", "label": "用户名", "type": "text", "placeholder": "transmission" },
                        { "key": "password", "label": "密码", "type": "password", "secret": true },
                        { "key": "default_save_path", "label": "默认下载目录（TR 视角）", "type": "text", "placeholder": "/downloads/hexgate" },
                        { "key": "local_save_path", "label": "本机对应路径（同路径留空）", "type": "text" },
                        { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
                    ]
                }
            }),
            &["tr"],
        ),
    ]
}

fn find_builtin_manifest(plugin_id: &str) -> Option<Value> {
    let norm = normalize_plugin_type(plugin_id);
    builtin_plugin_catalog()
        .into_iter()
        .find(|d| d.get("id").and_then(Value::as_str) == Some(norm.as_str()))
        .and_then(|d| d.get("manifest").cloned())
}

// =============================================================================
// Catalog & Instance CRUD
// =============================================================================

#[derive(Deserialize, Default)]
struct ListPluginsQuery {
    #[serde(default)]
    category: String,
}

async fn list_plugins(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<ListPluginsQuery>,
) -> Json<Value> {
    let filter_cat = q.category.trim().to_ascii_lowercase();
    let use_filter = !filter_cat.is_empty() && filter_cat != "all";

    let masked = state.config.read().masked_for_api();
    let source_order: Vec<String> = masked
        .subscription
        .source_order
        .iter()
        .map(|s| s.trim().to_owned())
        .filter(|s| !s.is_empty())
        .collect();
    let catalog: Vec<Value> = builtin_plugin_catalog()
        .into_iter()
        .filter(|p| {
            !use_filter
                || p.get("category")
                    .and_then(Value::as_str)
                    .is_some_and(|c| c == filter_cat)
        })
        .collect();
    let mut instances: Vec<PluginInstanceConfig> = masked
        .plugins
        .instances
        .into_iter()
        .filter(|inst| {
            if !use_filter {
                return true;
            }
            let cat = if inst.category.trim().is_empty() {
                infer_plugin_category(&inst.plugin_type)
            } else {
                inst.category.trim()
            };
            cat.eq_ignore_ascii_case(&filter_cat)
        })
        .collect();

    if filter_cat == "source" && !source_order.is_empty() {
        let rank_of = |id: &str| {
            source_order
                .iter()
                .position(|s| s.eq_ignore_ascii_case(id))
                .unwrap_or(usize::MAX)
        };
        instances.sort_by_key(|inst| rank_of(&inst.id));
    }

    Json(json!({
        "plugins": catalog,
        "catalog": catalog,
        "instances": instances,
        "source_order": source_order,
        "registered_drivers": state.drivers.list(),
        "registered_sources": state.sources.iter().map(|e| e.key().clone()).collect::<Vec<_>>(),
        "registered_downloaders": state.downloaders.iter().map(|e| e.key().clone()).collect::<Vec<_>>(),
        "data": {
            "plugins": catalog,
            "instances": instances,
            "source_order": source_order,
        }
    }))
}

async fn get_plugin_catalog(
    _auth: AdminAuth,
    Query(q): Query<ListPluginsQuery>,
) -> Response {
    let filter_cat = q.category.trim().to_ascii_lowercase();
    let use_filter = !filter_cat.is_empty() && filter_cat != "all";
    let catalog: Vec<Value> = builtin_plugin_catalog()
        .into_iter()
        .filter(|p| {
            !use_filter
                || p.get("category")
                    .and_then(Value::as_str)
                    .is_some_and(|c| c == filter_cat)
        })
        .collect();
    let total = catalog.len();
    api_ok(json!({
        "catalog": catalog,
        "plugins": catalog,
        "total": total,
        "data": catalog,
    }))
}

async fn create_plugin_instance(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plugin_id): Path<String>,
    Json(mut inst): Json<PluginInstanceConfig>,
) -> Response {
    if inst.plugin_type.trim().is_empty() {
        inst.plugin_type = normalize_plugin_type(&plugin_id);
    } else {
        inst.plugin_type = normalize_plugin_type(&inst.plugin_type);
    }
    if inst.plugin_type.trim().is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "plugin type is required");
    }
    if inst.id.trim().is_empty() {
        inst.id = format!(
            "{}_{}",
            inst.plugin_type.trim().to_ascii_lowercase(),
            &Uuid::now_v7().simple().to_string()[..8]
        );
    }
    if inst.name.trim().is_empty() {
        inst.name = inst.id.clone();
    }
    if inst.category.trim().is_empty() {
        inst.category = infer_plugin_category(&inst.plugin_type).to_owned();
    }

    let old_cfg = state.config.read().clone();
    let mut next = old_cfg.clone();
    if next.plugins.instances.iter().any(|i| i.id == inst.id) {
        return api_err(
            StatusCode::CONFLICT,
            format!("plugin instance already exists: {}", inst.id),
        );
    }
    let created_id = inst.id.clone();
    next.plugins.instances.push(inst);
    let masked_inst = next
        .masked_for_api()
        .plugins
        .instances
        .into_iter()
        .find(|i| i.id == created_id);
    match state.persist_config(None, next.clone()) {
        Ok(rev) => {
            state.after_config_saved(&old_cfg, &next).await;
            api_ok(json!({
                "saved": true,
                "revision": rev,
                "id": created_id,
                "instance": masked_inst,
                "data": masked_inst,
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn update_plugin_instance(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, instance_id)): Path<(String, String)>,
    Json(mut inst): Json<PluginInstanceConfig>,
) -> Response {
    let existing = state.config.read().clone();
    let mut next = existing.clone();
    let Some(slot) = next
        .plugins
        .instances
        .iter_mut()
        .find(|i| i.id == instance_id)
    else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("plugin instance not found: {instance_id}"),
        );
    };

    inst.id = instance_id.clone();
    if inst.plugin_type.trim().is_empty() {
        inst.plugin_type = if slot.plugin_type.is_empty() {
            normalize_plugin_type(&plugin_id)
        } else {
            slot.plugin_type.clone()
        };
    } else {
        inst.plugin_type = normalize_plugin_type(&inst.plugin_type);
    }
    if inst.name.trim().is_empty() {
        inst.name = slot.name.clone();
    }
    if inst.category.trim().is_empty() {
        inst.category = infer_plugin_category(&inst.plugin_type).to_owned();
    }
    if inst.password.trim() == "••••••••" {
        inst.password = "********".into();
    }
    if inst.token.trim() == "••••••••" {
        inst.token = "********".into();
    }
    for v in inst.extra.values_mut() {
        if v.as_str().is_some_and(|s| s.trim() == "••••••••") {
            *v = serde_yaml_ng::Value::String("********".into());
        }
    }
    *slot = inst;
    // Preserve masked passwords/tokens/extra secrets from existing config
    next.merge_secrets_from(&existing);

    let masked_inst = next
        .masked_for_api()
        .plugins
        .instances
        .into_iter()
        .find(|i| i.id == instance_id);
    match state.persist_config(None, next.clone()) {
        Ok(rev) => {
            state.after_config_saved(&existing, &next).await;
            api_ok(json!({
                "updated": true,
                "revision": rev,
                "id": instance_id,
                "instance": masked_inst,
                "data": masked_inst,
            }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_plugin_instance(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((_plugin_id, instance_id)): Path<(String, String)>,
) -> Response {
    let old_cfg = state.config.read().clone();
    let mut next = old_cfg.clone();
    let before = next.plugins.instances.len();
    next.plugins.instances.retain(|i| i.id != instance_id);
    if next.plugins.instances.len() == before {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("plugin instance not found: {instance_id}"),
        );
    }
    match state.persist_config(None, next.clone()) {
        Ok(rev) => {
            state.after_config_saved(&old_cfg, &next).await;
            api_ok(json!({ "deleted": 1, "id": instance_id, "revision": rev }))
        }
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[derive(Deserialize, Default)]
struct PluginSecretQuery {
    #[serde(default)]
    instance_id: String,
}

fn is_known_plugin_secret_key(key: &str, plugin_id: &str) -> bool {
    let clean = key
        .trim()
        .strip_prefix("extra.")
        .unwrap_or(key.trim())
        .to_ascii_lowercase();
    if clean.is_empty() {
        return false;
    }
    if matches!(
        clean.as_str(),
        "password"
            | "token"
            | "passkey"
            | "api_key"
            | "apikey"
            | "api_hash"
            | "secret"
            | "client_secret"
            | "cookie"
            | "access_token"
            | "refresh_token"
            | "turnstile_solver_key"
            | "accounts"
            | "accounts_text"
    ) {
        return true;
    }
    if let Some(manifest) = find_builtin_manifest(plugin_id)
        && let Some(fields) = manifest
            .pointer("/config_schema/fields")
            .and_then(Value::as_array)
    {
        for f in fields {
            let fkey = f
                .get("key")
                .and_then(Value::as_str)
                .unwrap_or("")
                .trim()
                .to_ascii_lowercase();
            let is_sec = f.get("secret").and_then(Value::as_bool).unwrap_or(false)
                || f.get("type").and_then(Value::as_str) == Some("password");
            if is_sec && fkey == clean {
                return true;
            }
        }
    }
    false
}

fn yaml_scalar_to_string(v: &serde_yaml_ng::Value) -> String {
    if let Some(s) = v.as_str() {
        s.to_owned()
    } else if let Some(n) = v.as_i64() {
        n.to_string()
    } else if let Some(u) = v.as_u64() {
        u.to_string()
    } else if let Some(f) = v.as_f64() {
        f.to_string()
    } else if let Some(b) = v.as_bool() {
        b.to_string()
    } else {
        String::new()
    }
}

fn read_plugin_instance_secret_value(inst: &PluginInstanceConfig, raw_key: &str) -> String {
    let clean = raw_key
        .trim()
        .strip_prefix("extra.")
        .unwrap_or(raw_key.trim());
    match clean.to_ascii_lowercase().as_str() {
        "password" => inst.password.clone(),
        "token" => inst.token.clone(),
        "access_token" => inst
            .extra
            .get("access_token")
            .or_else(|| inst.extra.get(clean))
            .map(yaml_scalar_to_string)
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| inst.token.clone()),
        _ => inst
            .extra
            .get(clean)
            .or_else(|| {
                inst.extra
                    .iter()
                    .find(|(k, _)| k.eq_ignore_ascii_case(clean))
                    .map(|(_, v)| v)
            })
            .map(yaml_scalar_to_string)
            .unwrap_or_default(),
    }
}

/// Admin-only explicit secret reveal (`GET /api/plugins/{id}/secrets/{key}`):
/// returns the actual stored plaintext secret value (NEVER `"********"`).
async fn get_plugin_secret_status(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, key)): Path<(String, String)>,
    Query(q): Query<PluginSecretQuery>,
) -> Response {
    let norm = normalize_plugin_type(&plugin_id);
    let clean_key = key.trim();
    if norm.is_empty() || clean_key.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "插件 ID 和字段键名不能为空");
    }
    if !is_known_plugin_secret_key(clean_key, &norm) {
        return api_err(
            StatusCode::FORBIDDEN,
            format!("字段 \"{clean_key}\" 非声明的敏感密钥字段，拒绝读取"),
        );
    }

    let cfg = state.config.read();
    let iid = q.instance_id.trim();
    let matched_inst: Option<&PluginInstanceConfig> = if !iid.is_empty() {
        cfg.plugins
            .instances
            .iter()
            .find(|i| {
                (normalize_plugin_type(&i.plugin_type) == norm || i.id == iid)
                    && (i.id.eq_ignore_ascii_case(iid) || i.name.eq_ignore_ascii_case(iid))
            })
    } else {
        let mut by_type: Vec<&PluginInstanceConfig> = cfg
            .plugins
            .instances
            .iter()
            .filter(|i| normalize_plugin_type(&i.plugin_type) == norm || i.id == plugin_id)
            .collect();
        if by_type.len() == 1 {
            by_type.pop()
        } else {
            by_type
                .into_iter()
                .find(|i| i.id.eq_ignore_ascii_case(&plugin_id))
        }
    };

    let Some(inst) = matched_inst else {
        return api_err(
            StatusCode::NOT_FOUND,
            if iid.is_empty() {
                format!("未找到插件 {norm} 对应的唯一实例，请指定 instance_id")
            } else {
                format!("未找到插件实例: {iid}")
            },
        );
    };

    let value = read_plugin_instance_secret_value(inst, clean_key);
    let has_value = !value.is_empty();
    let mut resp = api_ok(json!({
        "plugin_id": norm,
        "instance_id": inst.id,
        "key": clean_key,
        "has_value": has_value,
        "configured": has_value,
        "value": value,
    }));
    let headers = resp.headers_mut();
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store, private"));
    headers.insert(PRAGMA, HeaderValue::from_static("no-cache"));
    headers.insert(X_CONTENT_TYPE_OPTIONS, HeaderValue::from_static("nosniff"));
    resp
}

// =============================================================================
// Dynamic Form Options
// =============================================================================

#[derive(Deserialize, Default)]
struct FormOptionsQuery {
    #[serde(default)]
    field: String,
    #[serde(default)]
    plugin_id: String,
}

async fn get_form_options(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<FormOptionsQuery>,
) -> Response {
    build_form_options_response(&state, &q.plugin_id, &q.field).await
}

async fn post_form_options(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or(Value::Null);
    let plugin_id = raw
        .get("plugin_id")
        .or_else(|| raw.get("plugin"))
        .and_then(Value::as_str)
        .unwrap_or("");
    let field = raw
        .get("field")
        .or_else(|| raw.get("source"))
        .and_then(Value::as_str)
        .unwrap_or("");
    build_form_options_response(&state, plugin_id, field).await
}

async fn get_plugin_form_options(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plugin_id): Path<String>,
    Query(q): Query<FormOptionsQuery>,
) -> Response {
    build_form_options_response(&state, &plugin_id, &q.field).await
}

async fn post_plugin_form_options(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plugin_id): Path<String>,
    body: Option<Json<Value>>,
) -> Response {
    let field = body
        .as_ref()
        .and_then(|b| {
            b.0.get("field")
                .or_else(|| b.0.get("source"))
                .and_then(Value::as_str)
        })
        .unwrap_or("");
    build_form_options_response(&state, &plugin_id, field).await
}

async fn build_form_options_response(state: &AppState, plugin_id: &str, field: &str) -> Response {
    let cfg = state.config.read().clone();

    let mut storages: Vec<Value> = state
        .drivers
        .list()
        .into_iter()
        .map(|d| json!({ "value": d.name, "label": d.name }))
        .collect();
    for inst in cfg
        .plugins
        .instances
        .iter()
        .filter(|i| infer_plugin_category(&i.plugin_type) == "storage")
    {
        if !storages
            .iter()
            .any(|v| v.get("value").and_then(Value::as_str) == Some(inst.id.as_str()))
        {
            storages.push(json!({
                "value": inst.id,
                "label": format!("{} ({})", inst.name, inst.plugin_type),
                "plugin_type": inst.plugin_type,
                "enabled": inst.enabled,
            }));
        }
    }

    let downloaders: Vec<Value> = cfg
        .plugins
        .instances
        .iter()
        .filter(|i| infer_plugin_category(&i.plugin_type) == "downloader")
        .map(|i| {
            json!({
                "value": i.id,
                "label": format!("{} ({})", i.name, i.plugin_type),
                "plugin_type": i.plugin_type,
                "enabled": i.enabled,
            })
        })
        .collect();

    let sources: Vec<Value> = cfg
        .plugins
        .instances
        .iter()
        .filter(|i| infer_plugin_category(&i.plugin_type) == "source")
        .map(|i| {
            json!({
                "value": i.id,
                "label": format!("{} ({})", i.name, i.plugin_type),
                "plugin_type": i.plugin_type,
                "enabled": i.enabled,
            })
        })
        .collect();

    let pt_sites: Vec<Value> = ptcatalog::builtin_presets()
        .into_iter()
        .map(|p| {
            json!({
                "value": p.id,
                "label": p.name,
                "driver": p.driver,
                "auth_type": p.auth_type,
                "base_url": p.base_url,
            })
        })
        .collect();

    let mut p115_accounts: Vec<Value> = Vec::new();
    for (idx, c) in cfg.cookies.main_cookies.iter().enumerate() {
        let name = if c.name.trim().is_empty() {
            format!("main-{}", idx + 1)
        } else {
            c.name.clone()
        };
        p115_accounts.push(json!({
            "value": name,
            "label": name,
            "tier": "main",
            "enabled": c.enabled,
        }));
    }
    for (idx, c) in cfg.cookies.guest_cookies.iter().enumerate() {
        let name = if c.name.trim().is_empty() {
            format!("guest-{}", idx + 1)
        } else {
            c.name.clone()
        };
        p115_accounts.push(json!({
            "value": name,
            "label": name,
            "tier": "guest",
            "enabled": c.enabled,
        }));
    }

    let custom_pt_adapters: Vec<Value> = state
        .store
        .list_custom_pt_adapters()
        .await
        .unwrap_or_default()
        .into_iter()
        .map(|a| {
            json!({
                "value": a.id,
                "label": a.name,
                "enabled": a.enabled,
            })
        })
        .collect();

    let all_map = json!({
        "storages": storages,
        "drivers": storages,
        "downloaders": downloaders,
        "sources": sources,
        "pt_sites": pt_sites,
        "custom_pt_adapters": custom_pt_adapters,
        "p115_accounts": p115_accounts,
        "stream_modes": [
            { "value": "auto", "label": "自动 (Auto)" },
            { "value": "redirect", "label": "302 直链重定向 (Redirect)" },
            { "value": "proxy", "label": "流式代理 (Proxy)" }
        ],
        "cloud189_drive_types": [
            { "value": "personal", "label": "个人云" },
            { "value": "family", "label": "家庭云" }
        ],
        "alipan_drive_types": [
            { "value": "resource", "label": "资源库" },
            { "value": "backup", "label": "备份盘" }
        ],
        "anime_sites": [
            { "value": "mikan", "label": "蜜柑计划 (Mikan)" },
            { "value": "nyaa", "label": "Nyaa" },
            { "value": "dmhy", "label": "动漫花园 (DMHY)" }
        ],
        "dian115_signin_modes": [
            { "value": "auto", "label": "自动签到" },
            { "value": "normal", "label": "普通签到" },
            { "value": "lucky", "label": "幸运抽奖签到" }
        ]
    });

    let selected_options = if !field.trim().is_empty() {
        all_map
            .get(field.trim())
            .cloned()
            .unwrap_or_else(|| json!([]))
    } else if normalize_plugin_type(plugin_id) == "pt" {
        json!(pt_sites)
    } else {
        all_map.clone()
    };

    api_ok(json!({
        "options": selected_options,
        "data": all_map,
    }))
}

// =============================================================================
// Ephemeral Plugin Builders (for Live Test, Actions & Diagnose)
// =============================================================================

fn extra_str(inst: &PluginInstanceConfig, key: &str) -> String {
    inst.extra
        .get(key)
        .and_then(|v| {
            v.as_str()
                .map(str::to_owned)
                .or_else(|| v.as_i64().map(|n| n.to_string()))
        })
        .unwrap_or_default()
        .trim()
        .to_owned()
}

fn extra_bool(inst: &PluginInstanceConfig, key: &str, default: bool) -> bool {
    inst.extra
        .get(key)
        .and_then(|v| {
            v.as_bool().or_else(|| {
                v.as_str().map(|s| {
                    matches!(s.trim().to_ascii_lowercase().as_str(), "true" | "1" | "yes")
                })
            })
        })
        .unwrap_or(default)
}

fn extra_u64(inst: &PluginInstanceConfig, key: &str, default: u64) -> u64 {
    inst.extra
        .get(key)
        .and_then(|v| {
            v.as_u64()
                .or_else(|| v.as_i64().and_then(|n| u64::try_from(n).ok()))
                .or_else(|| v.as_str().and_then(|s| s.trim().parse().ok()))
        })
        .unwrap_or(default)
}

#[allow(dead_code)]
fn extra_i32(inst: &PluginInstanceConfig, key: &str, default: i32) -> i32 {
    inst.extra
        .get(key)
        .and_then(|v| {
            v.as_i64()
                .and_then(|n| i32::try_from(n).ok())
                .or_else(|| v.as_str().and_then(|s| s.trim().parse().ok()))
        })
        .unwrap_or(default)
}

fn extra_vec_str(inst: &PluginInstanceConfig, key: &str) -> Vec<String> {
    match inst.extra.get(key) {
        Some(v) if v.is_sequence() => v
            .as_sequence()
            .map(|seq| {
                seq.iter()
                    .filter_map(|item| item.as_str().map(|s| s.trim().to_owned()))
                    .filter(|s| !s.is_empty())
                    .collect()
            })
            .unwrap_or_default(),
        Some(v) => v
            .as_str()
            .unwrap_or("")
            .split([',', '\n', '\r'])
            .map(|s| s.trim().to_owned())
            .filter(|s| !s.is_empty())
            .collect(),
        None => Vec::new(),
    }
}

fn effective_proxy(state: &AppState, inst: &PluginInstanceConfig) -> String {
    let p = extra_str(inst, "proxy_url");
    if !p.is_empty() {
        return p;
    }
    let p2 = extra_str(inst, "proxy");
    if !p2.is_empty() {
        return p2;
    }
    state.config.read().system.proxy.clone()
}

fn build_alipan_cfg(state: &AppState, inst: &PluginInstanceConfig) -> AlipanConfig {
    let state_dir = state.data_dir().join("plugins").join("state");
    AlipanConfig::from_plugin_instance(inst, Some(state_dir))
}

fn build_pan123_cfg(state: &AppState, inst: &PluginInstanceConfig) -> Pan123Config {
    let state_dir = state.data_dir().join("plugins").join("state");
    Pan123Config::from_plugin_instance(inst, Some(state_dir))
}

fn build_cloud189_cfg(state: &AppState, inst: &PluginInstanceConfig) -> Cloud189Config {
    let state_dir = state.data_dir().join("plugins").join("state");
    Cloud189Config::from_plugin_instance(inst, Some(state_dir))
}

fn build_guangya_cfg(state: &AppState, inst: &PluginInstanceConfig) -> GuangyaConfig {
    let state_dir = state.data_dir().join("plugins").join("state");
    GuangyaConfig::from_plugin_instance(inst, Some(state_dir))
}

fn build_dian115_source(
    state: &AppState,
    inst: &PluginInstanceConfig,
) -> hexgate_core::Result<Dian115Source> {
    let state_dir = state.data_dir().join("plugins").join("state");
    let sys_proxy = state.config.read().system.proxy.clone();
    let proxy_opt = (!sys_proxy.trim().is_empty()).then_some(sys_proxy.as_str());
    Dian115Source::from_plugin_instance(inst, proxy_opt, Some(state_dir))
}

fn build_tg_source(
    state: &AppState,
    inst: &PluginInstanceConfig,
) -> hexgate_core::Result<TgChannelSource> {
    let cfg = TgChannelConfig {
        id: if inst.id.trim().is_empty() {
            "tg".into()
        } else {
            inst.id.clone()
        },
        channels: extra_vec_str(inst, "channels"),
        channel_preset: extra_str(inst, "channel_preset"),
        base_url: inst.base_url.clone(),
        cloud_types: extra_vec_str(inst, "cloud_types"),
        search_pages: extra_u64(inst, "search_pages", 2) as usize,
        concurrency: extra_u64(inst, "concurrency", 4) as usize,
        proxy_url: effective_proxy(state, inst),
        insecure_tls: inst.insecure_tls,
        timeout_sec: extra_u64(inst, "timeout_sec", 20),
        state_dir: Some(state.data_dir().join("plugins").join("state")),
    };
    let mut src = TgChannelSource::from_config(cfg)?;
    if let Some(ref hist) = state.tg_history {
        src = src.with_history(hist.clone());
    }
    Ok(src)
}

#[allow(dead_code)]
fn build_dian115_cfg(state: &AppState, inst: &PluginInstanceConfig) -> Dian115Config {
    let state_dir = state.data_dir().join("plugins").join("state");
    let sys_proxy = state.config.read().system.proxy.clone();
    let proxy_opt = (!sys_proxy.trim().is_empty()).then_some(sys_proxy.as_str());
    Dian115Config::from_plugin_instance(inst, proxy_opt, Some(state_dir)).unwrap_or_default()
}

fn build_pt_cfg(state: &AppState, inst: &PluginInstanceConfig) -> PtSourceConfig {
    let state_dir = state.data_dir().join("plugins").join("state");
    let token = if !inst.token.trim().is_empty() {
        inst.token.clone()
    } else {
        let c = extra_str(inst, "cookie");
        if !c.is_empty() { c } else { extra_str(inst, "api_key") }
    };
    let raw_kind = inst.plugin_type.trim().to_ascii_lowercase();
    PtSourceConfig {
        id: if inst.id.is_empty() { "pt".into() } else { inst.id.clone() },
        site_id: {
            let s = extra_str(inst, "site_id");
            if !s.is_empty() { s } else { inst.id.clone() }
        },
        driver: {
            let d = extra_str(inst, "driver");
            if !d.is_empty() {
                d
            } else if raw_kind == "torznab" {
                "torznab".into()
            } else {
                String::new()
            }
        },
        base_url: inst.base_url.clone(),
        api_url: extra_str(inst, "api_url"),
        token,
        passkey: extra_str(inst, "passkey"),
        rss_url: extra_str(inst, "rss_url"),
        feed_mode: extra_str(inst, "feed_mode"),
        auto_confirm_announcement: extra_bool(inst, "auto_confirm_announcement", true),
        user_agent: extra_str(inst, "user_agent"),
        proxy_url: effective_proxy(state, inst),
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state_dir),
        site_config_yaml: extra_str(inst, "site_config_yaml"),
    }
}

fn is_secret_mask_sentinel(s: &str) -> bool {
    let trimmed = s.trim();
    trimmed == "********" || trimmed == "••••••••"
}

/// Merge masked secrets (`"********"` / `"••••••••"`) from an existing saved instance so testing a
/// saved instance from the frontend form works seamlessly.
fn hydrate_masked_instance(state: &AppState, mut inst: PluginInstanceConfig) -> PluginInstanceConfig {
    if inst.id.trim().is_empty() {
        return inst;
    }
    let existing = state
        .config
        .read()
        .plugins
        .instances
        .iter()
        .find(|i| i.id == inst.id)
        .cloned();
    if let Some(old) = existing {
        if is_secret_mask_sentinel(&inst.password) {
            inst.password = old.password;
        }
        if is_secret_mask_sentinel(&inst.token) {
            inst.token = old.token;
        }
        for (k, v) in &mut inst.extra {
            if v.as_str().is_some_and(is_secret_mask_sentinel)
                && let Some(old_v) = old.extra.get(k)
            {
                *v = old_v.clone();
            }
        }
    }
    inst
}

// =============================================================================
// Live Connectivity Testing (`POST /api/plugins/instances/test`)
// =============================================================================

async fn test_plugin_instance_generic(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Json(raw): Json<Value>,
) -> Response {
    let plugin_hint = raw
        .get("plugin_type")
        .or_else(|| raw.get("plugin_id"))
        .or_else(|| raw.get("type"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_owned();
    let payload = raw.get("instance").cloned().unwrap_or(raw);
    let inst: PluginInstanceConfig = match serde_json::from_value(payload) {
        Ok(i) => i,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid instance payload: {e}")),
    };
    run_instance_connectivity_test(state, &plugin_hint, inst).await
}

async fn test_plugin_instance_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plugin_id): Path<String>,
    Json(raw): Json<Value>,
) -> Response {
    let payload = raw.get("instance").cloned().unwrap_or(raw);
    let inst: PluginInstanceConfig = match serde_json::from_value(payload) {
        Ok(i) => i,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, format!("invalid instance payload: {e}")),
    };
    run_instance_connectivity_test(state, &plugin_id, inst).await
}

async fn run_instance_connectivity_test(
    state: AppState,
    plugin_hint: &str,
    raw_inst: PluginInstanceConfig,
) -> Response {
    let mut inst = hydrate_masked_instance(&state, raw_inst);
    if inst.plugin_type.trim().is_empty() {
        inst.plugin_type = plugin_hint.trim().to_owned();
    }
    let kind = normalize_plugin_type(&inst.plugin_type);
    if kind.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "plugin_type is required");
    }

    let started = Instant::now();
    // Tuple: (human message, details json, root_entries count)
    let result: Result<(String, Value, usize), String> = match kind.as_str() {
        "115" => {
            if !inst.token.trim().is_empty() {
                let proxy = effective_proxy(&state, &inst);
                match Pan115Client::from_cookie(
                    inst.token.trim(),
                    (!proxy.trim().is_empty()).then_some(proxy.as_str()),
                ) {
                    Ok(client) => match client.get_user().await {
                        Ok(u) => match client.list_page("0", 0, 100, true, None).await {
                            Ok((entries, total)) => Ok((
                                format!("115 Cookie 验证成功: {}（根目录 {} 项）", u.user_name, total),
                                json!({ "user": u, "root_entries": entries.len(), "total": total }),
                                entries.len(),
                            )),
                            Err(e) => Err(e.to_string()),
                        },
                        Err(e) => Err(e.to_string()),
                    },
                    Err(e) => Err(e.to_string()),
                }
            } else if let Some(drv) = state.pool115.primary_driver() {
                drv.list_dir("0")
                    .await
                    .map(|list| {
                        let count = list.len();
                        (
                            format!("115 驱动连通正常（根目录 {count} 项）"),
                            json!({ "count": count, "root_entries": count }),
                            count,
                        )
                    })
                    .map_err(|e| e.to_string())
            } else {
                Err("未配置 115 Cookie".into())
            }
        }
        "webdav" => {
            if inst.base_url.trim().is_empty() {
                Err("base_url is required".into())
            } else {
                let drv = WebDavDriver::new_with_config(WebDavConfig::from_plugin_instance(&inst));
                drv.list_dir("/")
                    .await
                    .map(|entries| {
                        let count = entries.len();
                        (
                            format!("WebDAV 连通成功（根目录 {count} 项）"),
                            json!({ "count": count, "root_entries": count }),
                            count,
                        )
                    })
                    .map_err(|e| e.to_string())
            }
        }
        "openlist" => {
            if inst.base_url.trim().is_empty() {
                Err("base_url is required".into())
            } else {
                let drv =
                    OpenListDriver::new_with_config(OpenListConfig::from_plugin_instance(&inst));
                drv.list_dir("/")
                    .await
                    .map(|entries| {
                        let count = entries.len();
                        (
                            format!("OpenList 连通成功（根目录 {count} 项）"),
                            json!({ "count": count, "root_entries": count }),
                            count,
                        )
                    })
                    .map_err(|e| e.to_string())
            }
        }
        "alipan" => {
            let drv = AlipanDriver::new_with_config(build_alipan_cfg(&state, &inst));
            match drv.list_dir("/").await {
                Ok(entries) => {
                    let count = entries.len();
                    let info = drv.account_info().await.ok();
                    let label = info
                        .as_ref()
                        .map(|i| i.nick_name.as_str())
                        .filter(|s| !s.trim().is_empty())
                        .unwrap_or("已认证");
                    Ok((
                        format!("阿里云盘连通成功: {label}（根目录 {count} 项）"),
                        json!({ "account": info, "root_entries": count }),
                        count,
                    ))
                }
                Err(e) => Err(e.to_string()),
            }
        }
        "123pan" => {
            let drv = Pan123Driver::new_with_config(build_pan123_cfg(&state, &inst));
            match drv.list_dir("/").await {
                Ok(entries) => {
                    let count = entries.len();
                    let info = drv.account_info().await.ok();
                    let label = info
                        .as_ref()
                        .map(|i| i.nickname.as_str())
                        .filter(|s| !s.trim().is_empty())
                        .unwrap_or("已认证");
                    Ok((
                        format!("123云盘连通成功: {label}（根目录 {count} 项）"),
                        json!({ "account": info, "root_entries": count }),
                        count,
                    ))
                }
                Err(e) => Err(e.to_string()),
            }
        }
        "cloud189" => {
            let drv = Cloud189Driver::new_with_config(build_cloud189_cfg(&state, &inst));
            match drv.list_dir("/").await {
                Ok(entries) => {
                    let count = entries.len();
                    let info = drv.account_info().await.ok();
                    let label = info
                        .as_ref()
                        .map(|i| i.login_name.as_str())
                        .filter(|s| !s.trim().is_empty())
                        .unwrap_or("已认证");
                    Ok((
                        format!("天翼云盘连通成功: {label}（根目录 {count} 项）"),
                        json!({ "account": info, "root_entries": count }),
                        count,
                    ))
                }
                Err(e) => Err(e.to_string()),
            }
        }
        "guangyapan" => {
            let drv = GuangyaDriver::new_with_config(build_guangya_cfg(&state, &inst));
            match drv.list_dir("/").await {
                Ok(entries) => {
                    let count = entries.len();
                    let info = drv.account_info().await.ok();
                    let label = info
                        .as_ref()
                        .map(|i| i.name.as_str())
                        .filter(|s| !s.trim().is_empty())
                        .unwrap_or("已认证");
                    Ok((
                        format!("光鸭云盘连通成功: {label}（根目录 {count} 项）"),
                        json!({ "account": info, "root_entries": count }),
                        count,
                    ))
                }
                Err(e) => Err(e.to_string()),
            }
        }
        "local" => {
            let root = if !inst.base_url.trim().is_empty() {
                inst.base_url.trim().to_owned()
            } else {
                extra_str(&inst, "root_dir")
            };
            if root.is_empty() {
                Err("local root directory is required".into())
            } else {
                let drv = LocalFsDriver::new("test-local", root);
                drv.list_dir("/")
                    .await
                    .map(|entries| {
                        let count = entries.len();
                        (
                            format!("本地目录可读（{count} 项）"),
                            json!({ "count": count, "root_entries": count }),
                            count,
                        )
                    })
                    .map_err(|e| e.to_string())
            }
        }
        "pansou" => {
            let cfg = PanSouConfig {
                id: "test-pansou".into(),
                base_url: inst.base_url.clone(),
                token: inst.token.clone(),
                cloud_types: extra_vec_str(&inst, "cloud_types"),
                feed_keywords: extra_vec_str(&inst, "feed_keywords"),
                proxy_url: effective_proxy(&state, &inst),
                insecure_tls: inst.insecure_tls,
                timeout_sec: extra_u64(&inst, "timeout_sec", 20),
            };
            match PanSouSource::from_config(cfg) {
                Ok(src) => src
                    .diagnose()
                    .await
                    .and_then(|d| {
                        if d.ok {
                            Ok((d.message.clone(), json!(d), d.sample_count))
                        } else {
                            Err(hexgate_core::HexError::upstream(d.message))
                        }
                    })
                    .map_err(|e| e.to_string()),
                Err(e) => Err(e.to_string()),
            }
        }
        "dian115" => match build_dian115_source(&state, &inst) {
            Ok(src) => src
                .diagnose()
                .await
                .and_then(|d| {
                    if d.ok {
                        Ok((d.message.clone(), json!(d), d.sample_count))
                    } else {
                        Err(hexgate_core::HexError::upstream(d.message))
                    }
                })
                .map_err(|e| e.to_string()),
            Err(e) => Err(e.to_string()),
        },
        "tg" => match build_tg_source(&state, &inst) {
            Ok(src) => src
                .diagnose()
                .await
                .and_then(|d| {
                    if d.ok {
                        Ok((d.message.clone(), json!(d), d.sample_count))
                    } else {
                        Err(hexgate_core::HexError::upstream(d.message))
                    }
                })
                .map_err(|e| e.to_string()),
            Err(e) => Err(e.to_string()),
        },
        "anime" => {
            let site_hint = {
                let s = extra_str(&inst, "site");
                if !s.is_empty() { s } else { "mikan".into() }
            };
            let cfg = AnimeRssConfig {
                id: "test-anime".into(),
                site: AnimeSite::parse_str(&site_hint),
                base_url: inst.base_url.clone(),
                custom_rss_url: extra_str(&inst, "custom_rss_url"),
                subgroups: extra_vec_str(&inst, "subgroups"),
                exclude_keywords: extra_vec_str(&inst, "exclude_keywords"),
                nyaa_category: extra_str(&inst, "nyaa_category"),
                nyaa_filter: extra_str(&inst, "nyaa_filter"),
                proxy_url: effective_proxy(&state, &inst),
                insecure_tls: inst.insecure_tls,
                timeout_sec: extra_u64(&inst, "timeout_sec", 20),
            };
            match AnimeRssSource::from_config(cfg) {
                Ok(src) => src
                    .diagnose()
                    .await
                    .and_then(|d| {
                        if d.ok {
                            Ok((d.message.clone(), json!(d), d.sample_count))
                        } else {
                            Err(hexgate_core::HexError::upstream(d.message))
                        }
                    })
                    .map_err(|e| e.to_string()),
                Err(e) => Err(e.to_string()),
            }
        }
        "pt" => match PtSource::from_config(build_pt_cfg(&state, &inst)) {
            Ok(src) => src
                .diagnose()
                .await
                .and_then(|d| {
                    if d.ok {
                        Ok((d.message.clone(), json!(d), d.sample_count))
                    } else {
                        Err(hexgate_core::HexError::upstream(d.message))
                    }
                })
                .map_err(|e| e.to_string()),
            Err(e) => Err(e.to_string()),
        },
        "qbittorrent" => {
            if inst.base_url.trim().is_empty() {
                Err("base_url is required".into())
            } else {
                let dl = QBittorrentClient::new(
                    "test-qb",
                    &inst.base_url,
                    &inst.username,
                    &inst.password,
                )
                .with_defaults(
                    extra_str(&inst, "default_save_path"),
                    extra_str(&inst, "default_category"),
                    inst.insecure_tls,
                );
                dl.get_version_and_free_space()
                    .await
                    .and_then(|st| {
                        if st.ok {
                            Ok((format!("qBittorrent {} 连通成功", st.version), json!(st), 0))
                        } else {
                            Err(hexgate_core::HexError::upstream(st.message))
                        }
                    })
                    .map_err(|e| e.to_string())
            }
        }
        "transmission" => {
            if inst.base_url.trim().is_empty() {
                Err("base_url is required".into())
            } else {
                let dl = TransmissionClient::new(
                    "test-tr",
                    &inst.base_url,
                    &inst.username,
                    &inst.password,
                )
                .with_defaults(extra_str(&inst, "default_save_path"), inst.insecure_tls);
                dl.get_version_and_free_space()
                    .await
                    .and_then(|st| {
                        if st.ok {
                            Ok((format!("Transmission {} 连通成功", st.version), json!(st), 0))
                        } else {
                            Err(hexgate_core::HexError::upstream(st.message))
                        }
                    })
                    .map_err(|e| e.to_string())
            }
        }
        other => Err(format!("unsupported plugin type for test: {other}")),
    };

    let latency_ms = started.elapsed().as_millis() as i64;
    let manifest = find_builtin_manifest(&kind);
    match result {
        Ok((message, details, root_entries)) => api_ok(json!({
            "ok": true,
            "name": inst.name,
            "type": kind,
            "plugin_type": kind,
            "root_entries": root_entries,
            "latency_ms": latency_ms,
            "message": message,
            "details": details,
            "manifest": manifest,
            "data": {
                "ok": true,
                "root_entries": root_entries,
                "latency_ms": latency_ms,
                "message": message,
                "details": details,
            }
        })),
        Err(err) => (
            StatusCode::BAD_GATEWAY,
            Json(json!({
                "ok": false,
                "name": inst.name,
                "type": kind,
                "plugin_type": kind,
                "latency_ms": latency_ms,
                "error": format!("连接失败: {err}"),
                "message": err,
            })),
        )
            .into_response(),
    }
}

// =============================================================================
// Universal Auth / QR / Device Code / OAuth Flows
// =============================================================================

#[derive(Deserialize, Default)]
struct AuthStatusQuery {
    #[serde(default, alias = "uid")]
    session_id: String,
    #[serde(default)]
    plugin_id: String,
}

fn infer_plugin_from_flow(plugin_hint: &str, flow: &str) -> String {
    let norm = normalize_plugin_type(plugin_hint);
    if !norm.is_empty() {
        return norm;
    }
    let f = flow.trim().to_ascii_lowercase();
    if f.contains("guangya")
        || f.contains("device_oauth")
        || f.contains("device_code")
        || f.contains("device_auth")
    {
        "guangyapan".into()
    } else if f.contains("189") || f.contains("cloud189") || f.contains("pc_qr") {
        "cloud189".into()
    } else if f.contains("ali") {
        "alipan".into()
    } else if f.contains("115") || f.contains("cookie_qr") || f.contains("open_qr") {
        "115".into()
    } else {
        f
    }
}

async fn auth_flow_start_generic(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(flow): Path<String>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
    let hint = raw
        .get("plugin_id")
        .or_else(|| raw.get("plugin_type"))
        .and_then(Value::as_str)
        .unwrap_or("");
    let plugin = infer_plugin_from_flow(hint, &flow);
    start_auth_flow_impl(state, plugin, flow, raw).await
}

async fn auth_flow_start_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, flow)): Path<(String, String)>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
    let plugin = infer_plugin_from_flow(&plugin_id, &flow);
    start_auth_flow_impl(state, plugin, flow, raw).await
}

async fn start_auth_flow_impl(
    state: AppState,
    plugin: String,
    flow: String,
    params: Value,
) -> Response {
    let flow_low = flow.trim().to_ascii_lowercase();

    // Browser OAuth2 PKCE redirect flows (115 `open_oauth`, alipan/123pan/guangyapan `oauth`, etc.)
    if flow_low == "oauth"
        || flow_low == "open_oauth"
        || (flow_low.ends_with("_oauth")
            && !(plugin == "guangyapan" && flow_low == GUANGYA_AUTH_FLOW_ID))
    {
        return start_plugin_oauth_impl(state, plugin, params).await;
    }

    match plugin.as_str() {
        "115" => {
            if flow_low.contains("open") || flow_low.contains("pkce") {
                let client_id = params
                    .get("client_id")
                    .and_then(Value::as_str)
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .map(str::to_owned)
                    .unwrap_or_else(|| state.config.read().open_platform.client_id.trim().to_owned());
                if client_id.is_empty() {
                    return api_err(
                        StatusCode::BAD_REQUEST,
                        "open_platform.client_id is required for Open115 PKCE QR login",
                    );
                }
                let client = state.open_anon_client().with_client_id(&client_id);
                match client.auth_device_code().await {
                    Ok(session) => {
                        let sid = session.uid.clone();
                        let qr = session.qrcode.clone();
                        let res_val = json!({
                            "uid": session.uid,
                            "time": session.time,
                            "sign": session.sign,
                            "qrcode": session.qrcode,
                        });
                        OPEN115_AUTH_SESSIONS.insert(
                            sid.clone(),
                            Open115AuthEntry {
                                client_id,
                                session,
                            },
                        );
                        api_ok(json!({
                            "session_id": sid,
                            "qrcode_url": qr,
                            "result": res_val,
                            "data": { "session_id": sid, "qrcode_url": qr, "result": res_val },
                        }))
                    }
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                }
            } else {
                // Default 115 Cookie QR login (preserves QRCodeModal.tsx wire format)
                let client = match state.shared_qr_pan_client() {
                    Ok(c) => c,
                    Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
                };
                match client.qrcode_start().await {
                    Ok(session) => {
                        let sid = session.uid.clone();
                        let qrcode_url = session.qrcode.clone();
                        let result_val = json!({
                            "uid": session.uid,
                            "time": session.time,
                            "sign": session.sign,
                            "qrcode": session.qrcode,
                        });
                        state.qr_sessions.insert(sid.clone(), session);
                        api_ok(json!({
                            "session_id": sid,
                            "qrcode_url": qrcode_url,
                            "result": result_val,
                        }))
                    }
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                }
            }
        }
        "guangyapan" => {
            if !flow_low.is_empty()
                && flow_low != GUANGYA_AUTH_FLOW_ID
                && flow_low != "device_code"
                && flow_low != GUANGYA_AUTH_FLOW_KIND
            {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported guangyapan auth flow: {flow}"),
                );
            }
            let state_dir = state.data_dir().join("plugins").join("state");
            let cfg = GuangyaConfig::from_auth_start_params(&params, Some(state_dir));
            let unwrapped = params.get("params").unwrap_or(&params);
            let scope = unwrapped
                .get("scope")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty());
            let drv = GuangyaDriver::new_with_config(cfg.clone());
            match drv.start_device_auth(scope).await {
                Ok(code) => {
                    let sid = format!("gy_{}", Uuid::now_v7().simple());
                    let payload = code.to_auth_start_json(&sid);
                    GUANGYA_AUTH_SESSIONS.insert(sid, GuangyaAuthEntry { cfg, code });
                    api_ok(payload)
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "cloud189" => {
            if !flow_low.is_empty()
                && flow_low != CLOUD189_AUTH_FLOW_ID
                && flow_low != "pc_qr"
            {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported cloud189 auth flow: {flow}"),
                );
            }
            let state_dir = state.data_dir().join("plugins").join("state");
            let cfg = Cloud189Config::from_auth_start_params(&params, Some(state_dir));
            let drv = Cloud189Driver::new_with_config(cfg.clone());
            match drv.start_qr_login().await {
                Ok(session) => {
                    let sid = format!("c189_{}", Uuid::now_v7().simple());
                    let payload = session.to_auth_start_json(&sid);
                    CLOUD189_AUTH_SESSIONS.insert(sid, Cloud189AuthEntry { cfg, session });
                    api_ok(payload)
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "alipan" => {
            if !flow_low.is_empty() && flow_low != ALIPAN_AUTH_FLOW_ID {
                return api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported alipan auth flow: {flow}"),
                );
            }
            let state_dir = state.data_dir().join("plugins").join("state");
            let cfg = AlipanConfig::from_auth_start_params(&params, Some(state_dir));
            let drv = AlipanDriver::new_with_config(cfg.clone());
            match drv.start_qr_login().await {
                Ok(session) => {
                    let sid = format!("ali_{}", Uuid::now_v7().simple());
                    let payload = session.to_auth_start_json(&sid);
                    ALIPAN_AUTH_SESSIONS.insert(sid, AlipanAuthEntry { cfg, session });
                    api_ok(payload)
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        other => api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported auth flow: plugin={other} flow={flow}"),
        ),
    }
}

async fn auth_flow_status_generic(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(flow): Path<String>,
    Query(q): Query<AuthStatusQuery>,
) -> Response {
    let plugin = infer_plugin_from_flow(&q.plugin_id, &flow);
    poll_auth_flow_impl(state, plugin, flow, q.session_id).await
}

async fn auth_flow_status_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, flow)): Path<(String, String)>,
    Query(q): Query<AuthStatusQuery>,
) -> Response {
    let plugin = infer_plugin_from_flow(&plugin_id, &flow);
    poll_auth_flow_impl(state, plugin, flow, q.session_id).await
}

async fn poll_auth_flow_impl(
    state: AppState,
    plugin: String,
    flow: String,
    session_id: String,
) -> Response {
    let sid = session_id.trim();
    if sid.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "session_id is required");
    }
    let flow_low = flow.trim().to_ascii_lowercase();

    // Check if an OAuth browser redirect callback completed for this session_id
    if let Some(cb) = OAUTH_CALLBACK_RESULTS.get(sid).map(|e| e.value().clone()) {
        return api_ok(json!({
            "session_id": sid,
            "status": "completed",
            "callback": cb,
            "data": cb,
        }));
    }

    match plugin.as_str() {
        "115" => {
            if flow_low.contains("open") || flow_low.contains("pkce") {
                let Some(entry) = OPEN115_AUTH_SESSIONS.get(sid).map(|e| e.value().clone()) else {
                    return api_err(StatusCode::NOT_FOUND, "open115 qr session not found or expired");
                };
                let client = state.open_anon_client().with_client_id(&entry.client_id);
                let st_val = match client
                    .qrcode_status(&entry.session.uid, entry.session.time, &entry.session.sign)
                    .await
                {
                    Ok(v) => v,
                    Err(e) => return api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                };
                let raw_status = st_val
                    .pointer("/data/status")
                    .or_else(|| st_val.get("status"))
                    .and_then(Value::as_i64)
                    .unwrap_or(0);
                if raw_status == 2 {
                    match client
                        .device_code_to_token(&entry.session.uid, &entry.session.code_verifier)
                        .await
                    {
                        Ok(bundle) => {
                            OPEN115_AUTH_SESSIONS.remove(sid);
                            api_ok(json!({
                                "session_id": sid,
                                "status": "completed",
                                "raw_status": 2,
                                "result": {
                                    "access_token": bundle.access_token,
                                    "refresh_token": bundle.refresh_token,
                                    "expires_in": bundle.expires_in,
                                },
                                "data": {
                                    "access_token": bundle.access_token,
                                    "refresh_token": bundle.refresh_token,
                                    "expires_in": bundle.expires_in,
                                }
                            }))
                        }
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    }
                } else {
                    let status_str = match raw_status {
                        0 => "pending",
                        1 => "scanned",
                        -1 => "expired",
                        -2 => "canceled",
                        _ => "pending",
                    };
                    if raw_status < 0 {
                        OPEN115_AUTH_SESSIONS.remove(sid);
                    }
                    api_ok(json!({
                        "session_id": sid,
                        "status": status_str,
                        "raw_status": raw_status,
                    }))
                }
            } else {
                // 115 Cookie QR status (exact QRCodeModal.tsx wire compat)
                let Some(session) = state.qr_sessions.get(sid).map(|e| e.value().clone()) else {
                    return api_err(StatusCode::NOT_FOUND, "qr session not found or expired");
                };
                let client = match state.shared_qr_pan_client() {
                    Ok(c) => c,
                    Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
                };
                match client.qrcode_status(&session).await {
                    Ok(st) => {
                        let status_str = match st.status {
                            0 => "pending",
                            1 => "scanned",
                            2 => "completed",
                            -1 => "expired",
                            -2 => "canceled",
                            _ => "unknown",
                        };
                        if st.is_expired() || st.is_canceled() {
                            state.qr_sessions.remove(sid);
                        }
                        api_ok(json!({
                            "session_id": sid,
                            "status": status_str,
                            "raw_status": st.status,
                            "msg": st.msg,
                        }))
                    }
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                }
            }
        }
        "guangyapan" => {
            let Some(entry) = GUANGYA_AUTH_SESSIONS.get(sid).map(|e| e.value().clone()) else {
                return api_err(StatusCode::NOT_FOUND, "guangyapan auth session not found or expired");
            };
            let drv = GuangyaDriver::new_with_config(entry.cfg);
            match drv.poll_device_auth(&entry.code.device_code).await {
                Ok(poll) => {
                    if matches!(
                        poll,
                        GuangyaDeviceAuthPoll::Expired { .. }
                            | GuangyaDeviceAuthPoll::Completed { .. }
                    ) {
                        GUANGYA_AUTH_SESSIONS.remove(sid);
                    }
                    api_ok(poll.to_auth_status_json(sid))
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "cloud189" => {
            let Some(entry) = CLOUD189_AUTH_SESSIONS.get(sid).map(|e| e.value().clone()) else {
                return api_err(StatusCode::NOT_FOUND, "cloud189 qr session not found or expired");
            };
            let drv = Cloud189Driver::new_with_config(entry.cfg);
            match drv.poll_qr_login(&entry.session).await {
                Ok(poll) => {
                    if matches!(
                        poll,
                        Cloud189QrPoll::Expired { .. }
                            | Cloud189QrPoll::Failed { .. }
                            | Cloud189QrPoll::Completed { .. }
                    ) {
                        CLOUD189_AUTH_SESSIONS.remove(sid);
                    }
                    api_ok(poll.to_auth_status_json(sid))
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "alipan" => {
            let Some(entry) = ALIPAN_AUTH_SESSIONS.get(sid).map(|e| e.value().clone()) else {
                return api_err(StatusCode::NOT_FOUND, "alipan qr session not found or expired");
            };
            let drv = AlipanDriver::new_with_config(entry.cfg);
            match drv.poll_qr_login(&entry.session).await {
                Ok(poll) => {
                    if matches!(
                        poll,
                        AlipanQrPoll::Expired { .. }
                            | AlipanQrPoll::Failed { .. }
                            | AlipanQrPoll::Completed { .. }
                    ) {
                        ALIPAN_AUTH_SESSIONS.remove(sid);
                    }
                    api_ok(poll.to_auth_status_json(sid))
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        other => api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported auth status flow: plugin={other} flow={flow}"),
        ),
    }
}

#[derive(Deserialize, Default)]
struct OAuthCallbackQuery {
    #[serde(default)]
    code: String,
    #[serde(default)]
    state: String,
    #[serde(default)]
    error: String,
    #[serde(default)]
    error_description: String,
}

fn base64url_no_pad(input: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
    let mut out = String::with_capacity((input.len() * 4).div_ceil(3));
    for chunk in input.chunks(3) {
        let b0 = chunk[0];
        let b1 = chunk.get(1).copied().unwrap_or(0);
        let b2 = chunk.get(2).copied().unwrap_or(0);
        let triple = ((b0 as u32) << 16) | ((b1 as u32) << 8) | (b2 as u32);
        out.push(TABLE[((triple >> 18) & 0x3f) as usize] as char);
        out.push(TABLE[((triple >> 12) & 0x3f) as usize] as char);
        if chunk.len() > 1 {
            out.push(TABLE[((triple >> 6) & 0x3f) as usize] as char);
        }
        if chunk.len() > 2 {
            out.push(TABLE[(triple & 0x3f) as usize] as char);
        }
    }
    out
}

fn generate_oauth_state_token() -> String {
    let mut bytes = [0u8; 32];
    OsRng.fill_bytes(&mut bytes);
    hex::encode(bytes)
}

fn generate_pkce_code_verifier() -> String {
    let mut bytes = [0u8; 48];
    OsRng.fill_bytes(&mut bytes);
    base64url_no_pad(&bytes)
}

fn derive_pkce_s256_challenge(verifier: &str) -> String {
    let digest = Sha256::digest(verifier.as_bytes());
    base64url_no_pad(&digest)
}

fn prune_expired_oauth_states(state: &AppState) {
    state
        .plugin_oauth_states
        .retain(|_, v| v.created_at.elapsed() <= PLUGIN_OAUTH_STATE_TTL);
    OAUTH_START_META.retain(|_, v| v.created_at.elapsed() <= PLUGIN_OAUTH_STATE_TTL);
}

fn json_nested_str(raw: &Value, key: &str) -> String {
    let unwrapped = raw.get("params").unwrap_or(raw);
    unwrapped
        .get(key)
        .or_else(|| raw.get(key))
        .and_then(|v| {
            v.as_str()
                .map(str::to_owned)
                .or_else(|| v.as_i64().map(|n| n.to_string()))
        })
        .unwrap_or_default()
        .trim()
        .to_owned()
}

fn first_non_empty(candidates: &[&str]) -> String {
    for c in candidates {
        let trimmed = c.trim();
        if !trimmed.is_empty() {
            return trimmed.to_owned();
        }
    }
    String::new()
}

fn find_plugin_instance_for_oauth(
    cfg: &hexgate_core::HexgateConfig,
    plugin_id: &str,
    instance_id: &str,
) -> Option<PluginInstanceConfig> {
    let iid = instance_id.trim();
    if !iid.is_empty() {
        return cfg
            .plugins
            .instances
            .iter()
            .find(|i| {
                i.id.eq_ignore_ascii_case(iid)
                    || (normalize_plugin_type(&i.plugin_type) == plugin_id
                        && i.name.eq_ignore_ascii_case(iid))
            })
            .cloned();
    }
    let mut matched: Vec<&PluginInstanceConfig> = cfg
        .plugins
        .instances
        .iter()
        .filter(|i| normalize_plugin_type(&i.plugin_type) == plugin_id)
        .collect();
    if matched.len() == 1 {
        return matched.pop().cloned();
    }
    None
}

fn default_oauth_redirect_uri(cfg: &hexgate_core::HexgateConfig, plugin_id: &str) -> String {
    let host = cfg.system.host.trim().trim_end_matches('/');
    if !host.is_empty() && (host.starts_with("http://") || host.starts_with("https://")) {
        format!("{host}/api/plugins/{plugin_id}/oauth/callback")
    } else {
        format!("http://127.0.0.1:2084/api/plugins/{plugin_id}/oauth/callback")
    }
}

#[allow(clippy::too_many_arguments)]
fn build_provider_authorize_url(
    plugin_id: &str,
    base_url_override: &str,
    authorize_url_override: &str,
    client_id: &str,
    redirect_uri: &str,
    oauth_state: &str,
    code_challenge: &str,
    scope: &str,
) -> Result<String, String> {
    let enc_cid = urlencoding::encode(client_id);
    let enc_redir = urlencoding::encode(redirect_uri);
    let enc_state = urlencoding::encode(oauth_state);
    let enc_chal = urlencoding::encode(code_challenge);
    let base_trim = base_url_override.trim().trim_end_matches('/');

    if !authorize_url_override.trim().is_empty() {
        let base = authorize_url_override.trim();
        let sep = if base.contains('?') { '&' } else { '?' };
        let mut url = format!(
            "{base}{sep}client_id={enc_cid}&redirect_uri={enc_redir}&response_type=code&state={enc_state}&code_challenge={enc_chal}&code_challenge_method=S256"
        );
        if !scope.trim().is_empty() {
            url.push_str(&format!("&scope={}", urlencoding::encode(scope.trim())));
        }
        return Ok(url);
    }

    match plugin_id {
        "alipan" => {
            let base = if base_trim.is_empty() {
                "https://openapi.alipan.com"
            } else {
                base_trim
            };
            let eff_scope = if scope.trim().is_empty() {
                "user:base,file:all:read,file:all:write"
            } else {
                scope.trim()
            };
            Ok(format!(
                "{base}/oauth/authorize?client_id={enc_cid}&redirect_uri={enc_redir}&scope={}&response_type=code&state={enc_state}&code_challenge={enc_chal}&code_challenge_method=S256",
                urlencoding::encode(eff_scope)
            ))
        }
        "123pan" => {
            let base = if base_trim.is_empty() {
                DEFAULT_PAN123_API
            } else {
                base_trim
            };
            Ok(format!(
                "{base}/oauth/authorize?client_id={enc_cid}&redirect_uri={enc_redir}&response_type=code&state={enc_state}&code_challenge={enc_chal}&code_challenge_method=S256"
            ))
        }
        "115" => {
            let base = if base_trim.is_empty() {
                OPEN_PASSPORT_BASE
            } else {
                base_trim
            };
            Ok(format!(
                "{base}/open/authorize?client_id={enc_cid}&redirect_uri={enc_redir}&response_type=code&state={enc_state}&code_challenge={enc_chal}&code_challenge_method=S256"
            ))
        }
        "guangyapan" => {
            let base = if base_trim.is_empty() {
                DEFAULT_GUANGYA_ACCOUNT_BASE
            } else {
                base_trim
            };
            let eff_cid = if client_id.trim().is_empty() {
                GUANGYA_CLIENT_ID
            } else {
                client_id.trim()
            };
            Ok(format!(
                "{base}/oauth/authorize?client_id={}&redirect_uri={enc_redir}&response_type=code&state={enc_state}&code_challenge={enc_chal}&code_challenge_method=S256",
                urlencoding::encode(eff_cid)
            ))
        }
        "cloud189" => {
            let base = if base_trim.is_empty() {
                "https://open.e.189.cn"
            } else {
                base_trim
            };
            Ok(format!(
                "{base}/api/logbox/oauth2/authorize?client_id={enc_cid}&redirect_uri={enc_redir}&response_type=code&state={enc_state}&code_challenge={enc_chal}&code_challenge_method=S256"
            ))
        }
        other => Err(format!("plugin {other} does not support OAuth2 authorization")),
    }
}

fn default_provider_token_url(plugin_id: &str, base_url_override: &str) -> Result<String, String> {
    let base_trim = base_url_override.trim().trim_end_matches('/');
    match plugin_id {
        "alipan" => {
            let base = if base_trim.is_empty() {
                "https://openapi.alipan.com"
            } else {
                base_trim
            };
            Ok(format!("{base}/oauth/access_token"))
        }
        "123pan" => {
            let base = if base_trim.is_empty() {
                DEFAULT_PAN123_API
            } else {
                base_trim
            };
            Ok(format!("{base}/oauth/token"))
        }
        "115" => {
            let base = if base_trim.is_empty() {
                OPEN_PASSPORT_BASE
            } else {
                base_trim
            };
            Ok(format!("{base}/open/authCodeToToken"))
        }
        "guangyapan" => {
            let base = if base_trim.is_empty() {
                DEFAULT_GUANGYA_ACCOUNT_BASE
            } else {
                base_trim
            };
            Ok(format!("{base}/oauth/token"))
        }
        "cloud189" => {
            let base = if base_trim.is_empty() {
                "https://open.e.189.cn"
            } else {
                base_trim
            };
            Ok(format!("{base}/api/oauth2/accessToken.do"))
        }
        other => Err(format!("no OAuth2 token endpoint defined for plugin {other}")),
    }
}

async fn oauth_start_generic(
    _auth: AdminAuth,
    State(state): State<AppState>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
    let plugin_hint = first_non_empty(&[
        &json_nested_str(&raw, "plugin_id"),
        &json_nested_str(&raw, "plugin_type"),
        &json_nested_str(&raw, "plugin"),
    ]);
    let plugin_id = normalize_plugin_type(&plugin_hint);
    if plugin_id.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "plugin_id is required for OAuth start");
    }
    start_plugin_oauth_impl(state, plugin_id, raw).await
}

async fn oauth_start_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(plugin_id): Path<String>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
    let norm = normalize_plugin_type(&plugin_id);
    if norm.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "plugin_id is required");
    }
    start_plugin_oauth_impl(state, norm, raw).await
}

async fn start_plugin_oauth_impl(state: AppState, plugin_id: String, raw: Value) -> Response {
    prune_expired_oauth_states(&state);

    let cfg = state.config.read().clone();
    let req_instance_id = json_nested_str(&raw, "instance_id");
    let matched_inst = find_plugin_instance_for_oauth(&cfg, &plugin_id, &req_instance_id);
    let effective_instance_id = first_non_empty(&[
        &req_instance_id,
        matched_inst.as_ref().map(|i| i.id.as_str()).unwrap_or(""),
    ]);

    let inst_client_id = matched_inst
        .as_ref()
        .map(|i| extra_str(i, "client_id"))
        .unwrap_or_default();
    let inst_client_secret = matched_inst
        .as_ref()
        .map(|i| extra_str(i, "client_secret"))
        .unwrap_or_default();
    let inst_base_url = matched_inst
        .as_ref()
        .map(|i| i.base_url.clone())
        .unwrap_or_default();
    let inst_token_url = matched_inst
        .as_ref()
        .map(|i| {
            let t = extra_str(i, "oauth_token_url");
            if !t.is_empty() {
                t
            } else {
                extra_str(i, "token_url")
            }
        })
        .unwrap_or_default();
    let inst_auth_url = matched_inst
        .as_ref()
        .map(|i| extra_str(i, "authorize_url"))
        .unwrap_or_default();
    let inst_redirect = matched_inst
        .as_ref()
        .map(|i| extra_str(i, "redirect_uri"))
        .unwrap_or_default();

    let open_cid = if plugin_id == "115" {
        if !cfg.open_platform.client_id.trim().is_empty() {
            cfg.open_platform.client_id.trim().to_owned()
        } else {
            DEFAULT_OPEN_CLIENT_ID.to_owned()
        }
    } else if plugin_id == "guangyapan" {
        GUANGYA_CLIENT_ID.to_owned()
    } else {
        String::new()
    };
    let open_secret = if plugin_id == "115" {
        cfg.open_platform.client_secret.trim().to_owned()
    } else {
        String::new()
    };

    let client_id = first_non_empty(&[
        &json_nested_str(&raw, "client_id"),
        &inst_client_id,
        &open_cid,
    ]);
    let client_secret = first_non_empty(&[
        &json_nested_str(&raw, "client_secret"),
        &inst_client_secret,
        &open_secret,
    ]);
    let base_url = first_non_empty(&[&json_nested_str(&raw, "base_url"), &inst_base_url]);
    let token_url = first_non_empty(&[
        &json_nested_str(&raw, "token_url"),
        &json_nested_str(&raw, "oauth_token_url"),
        &inst_token_url,
    ]);
    let authorize_url_override =
        first_non_empty(&[&json_nested_str(&raw, "authorize_url"), &inst_auth_url]);
    let scope = json_nested_str(&raw, "scope");
    let redirect_uri = {
        let r = first_non_empty(&[&json_nested_str(&raw, "redirect_uri"), &inst_redirect]);
        if r.is_empty() {
            default_oauth_redirect_uri(&cfg, &plugin_id)
        } else {
            r
        }
    };

    if client_id.is_empty() && authorize_url_override.is_empty() {
        return api_err(
            StatusCode::BAD_REQUEST,
            format!("client_id is required to start OAuth flow for plugin {plugin_id}"),
        );
    }

    let oauth_state = generate_oauth_state_token();
    let code_verifier = generate_pkce_code_verifier();
    let code_challenge = derive_pkce_s256_challenge(&code_verifier);

    let authorize_url = match build_provider_authorize_url(
        &plugin_id,
        &base_url,
        &authorize_url_override,
        &client_id,
        &redirect_uri,
        &oauth_state,
        &code_challenge,
        &scope,
    ) {
        Ok(u) => u,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e),
    };

    let now = Instant::now();
    state.plugin_oauth_states.insert(
        oauth_state.clone(),
        PluginOAuthPendingState {
            plugin_id: plugin_id.clone(),
            instance_id: effective_instance_id.clone(),
            redirect_uri: redirect_uri.clone(),
            code_verifier,
            created_at: now,
        },
    );
    OAUTH_START_META.insert(
        oauth_state.clone(),
        OAuthStartMeta {
            client_id,
            client_secret,
            token_url,
            base_url,
            created_at: now,
        },
    );

    api_ok(json!({
        "ok": true,
        "plugin_id": plugin_id,
        "instance_id": effective_instance_id,
        "session_id": oauth_state,
        "state": oauth_state,
        "authorize_url": authorize_url,
        "auth_url": authorize_url,
        "redirect_uri": redirect_uri,
        "code_challenge_method": "S256",
        "expires_in": PLUGIN_OAUTH_STATE_TTL.as_secs(),
    }))
}

async fn oauth_callback_generic(
    State(state): State<AppState>,
    Query(q): Query<OAuthCallbackQuery>,
) -> Response {
    handle_oauth_callback(state, None, None, q).await
}

async fn oauth_callback_typed(
    State(state): State<AppState>,
    Path(plugin_id): Path<String>,
    Query(q): Query<OAuthCallbackQuery>,
) -> Response {
    handle_oauth_callback(state, Some(normalize_plugin_type(&plugin_id)), None, q).await
}

async fn oauth_callback_with_session(
    State(state): State<AppState>,
    Path((plugin_id, session_id)): Path<(String, String)>,
    Query(q): Query<OAuthCallbackQuery>,
) -> Response {
    handle_oauth_callback(
        state,
        Some(normalize_plugin_type(&plugin_id)),
        Some(session_id),
        q,
    )
    .await
}

struct ExchangedOAuthTokens {
    access_token: String,
    refresh_token: String,
    expires_in: i64,
    expires_at: i64,
}

async fn exchange_oauth_authorization_code(
    state: &AppState,
    pending: &PluginOAuthPendingState,
    meta: Option<&OAuthStartMeta>,
    inst: Option<&PluginInstanceConfig>,
    code: &str,
) -> Result<ExchangedOAuthTokens, String> {
    let cfg = state.config.read().clone();
    let inst_cid = inst.map(|i| extra_str(i, "client_id")).unwrap_or_default();
    let inst_secret = inst
        .map(|i| extra_str(i, "client_secret"))
        .unwrap_or_default();
    let inst_base = inst.map(|i| i.base_url.clone()).unwrap_or_default();
    let inst_token_url = inst
        .map(|i| {
            let t = extra_str(i, "oauth_token_url");
            if !t.is_empty() {
                t
            } else {
                extra_str(i, "token_url")
            }
        })
        .unwrap_or_default();

    let open_cid = if pending.plugin_id == "115" {
        if !cfg.open_platform.client_id.trim().is_empty() {
            cfg.open_platform.client_id.trim().to_owned()
        } else {
            DEFAULT_OPEN_CLIENT_ID.to_owned()
        }
    } else if pending.plugin_id == "guangyapan" {
        GUANGYA_CLIENT_ID.to_owned()
    } else {
        String::new()
    };
    let open_secret = if pending.plugin_id == "115" {
        cfg.open_platform.client_secret.trim().to_owned()
    } else {
        String::new()
    };

    let client_id = first_non_empty(&[
        meta.map(|m| m.client_id.as_str()).unwrap_or(""),
        &inst_cid,
        &open_cid,
    ]);
    let client_secret = first_non_empty(&[
        meta.map(|m| m.client_secret.as_str()).unwrap_or(""),
        &inst_secret,
        &open_secret,
    ]);
    let base_url = first_non_empty(&[
        meta.map(|m| m.base_url.as_str()).unwrap_or(""),
        &inst_base,
    ]);
    let token_url = {
        let explicit = first_non_empty(&[
            meta.map(|m| m.token_url.as_str()).unwrap_or(""),
            &inst_token_url,
        ]);
        if !explicit.is_empty() {
            explicit
        } else {
            default_provider_token_url(&pending.plugin_id, &base_url)?
        }
    };

    let use_json_body = matches!(pending.plugin_id.as_str(), "alipan" | "guangyapan");
    let req_builder = state.proxy_http.post(&token_url);
    let resp = if use_json_body {
        let mut payload = json!({
            "grant_type": "authorization_code",
            "code": code,
            "redirect_uri": pending.redirect_uri,
            "code_verifier": pending.code_verifier,
        });
        if let Some(obj) = payload.as_object_mut() {
            if !client_id.is_empty() {
                obj.insert("client_id".into(), json!(client_id));
            }
            if !client_secret.is_empty() {
                obj.insert("client_secret".into(), json!(client_secret));
            }
        }
        req_builder
            .json(&payload)
            .send()
            .await
            .map_err(|e| format!("请求 OAuth 令牌接口失败: {e}"))?
    } else {
        let mut form: Vec<(&str, &str)> = vec![
            ("grant_type", "authorization_code"),
            ("code", code),
            ("redirect_uri", pending.redirect_uri.as_str()),
            ("code_verifier", pending.code_verifier.as_str()),
        ];
        if !client_id.is_empty() {
            form.push(("client_id", client_id.as_str()));
        }
        if !client_secret.is_empty() {
            form.push(("client_secret", client_secret.as_str()));
        }
        req_builder
            .form(&form)
            .send()
            .await
            .map_err(|e| format!("请求 OAuth 令牌接口失败: {e}"))?
    };

    let status = resp.status();
    let raw_bytes = resp
        .bytes()
        .await
        .map_err(|e| format!("读取 OAuth 令牌响应失败: {e}"))?;
    let parsed: Value = serde_json::from_slice(&raw_bytes)
        .map_err(|e| format!("解析 OAuth 令牌 JSON 失败 (HTTP {}): {e}", status.as_u16()))?;

    if !status.is_success() {
        let err_msg = parsed
            .get("error_description")
            .or_else(|| parsed.get("message"))
            .or_else(|| parsed.get("error"))
            .and_then(Value::as_str)
            .unwrap_or("upstream OAuth token endpoint returned error");
        return Err(format!("OAuth 换取令牌失败 (HTTP {}): {err_msg}", status.as_u16()));
    }

    let data = parsed
        .get("data")
        .filter(|d| d.is_object())
        .unwrap_or(&parsed);
    let access_token = data
        .get("access_token")
        .or_else(|| data.get("accessToken"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_owned();
    let refresh_token = data
        .get("refresh_token")
        .or_else(|| data.get("refreshToken"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim()
        .to_owned();
    if access_token.is_empty() {
        let err_msg = parsed
            .get("error_description")
            .or_else(|| parsed.get("message"))
            .or_else(|| parsed.get("error"))
            .and_then(Value::as_str)
            .unwrap_or("令牌接口未返回 access_token");
        return Err(format!("OAuth 换取令牌失败: {err_msg}"));
    }

    let expires_in = data
        .get("expires_in")
        .or_else(|| data.get("expiresIn"))
        .and_then(|v| v.as_i64().or_else(|| v.as_str()?.trim().parse().ok()))
        .unwrap_or(0);
    let now_ts = Utc::now().timestamp();
    let expires_at = data
        .get("expires_at")
        .or_else(|| data.get("expiresAt"))
        .and_then(|v| {
            v.as_i64()
                .or_else(|| v.as_str()?.trim().parse().ok())
                .or_else(|| {
                    chrono::DateTime::parse_from_rfc3339(v.as_str()?.trim())
                        .ok()
                        .map(|dt| dt.timestamp())
                })
        })
        .unwrap_or_else(|| if expires_in > 0 { now_ts + expires_in } else { 0 });

    Ok(ExchangedOAuthTokens {
        access_token,
        refresh_token,
        expires_in,
        expires_at,
    })
}

fn persist_oauth_tokens_to_config(
    state: &AppState,
    pending: &PluginOAuthPendingState,
    tokens: &ExchangedOAuthTokens,
) -> Result<bool, String> {
    let old_cfg = state.config.read().clone();
    let mut next = old_cfg.clone();
    let mut saved = false;

    let target_idx = if !pending.instance_id.trim().is_empty() {
        next.plugins.instances.iter().position(|i| {
            i.id.eq_ignore_ascii_case(pending.instance_id.trim())
                || (normalize_plugin_type(&i.plugin_type) == pending.plugin_id
                    && i.name.eq_ignore_ascii_case(pending.instance_id.trim()))
        })
    } else {
        let matches: Vec<usize> = next
            .plugins
            .instances
            .iter()
            .enumerate()
            .filter(|(_, i)| normalize_plugin_type(&i.plugin_type) == pending.plugin_id)
            .map(|(idx, _)| idx)
            .collect();
        if matches.len() == 1 {
            Some(matches[0])
        } else {
            None
        }
    };

    if let Some(idx) = target_idx {
        let slot = &mut next.plugins.instances[idx];
        slot.token = tokens.access_token.clone();
        slot.extra.insert(
            "access_token".into(),
            serde_yaml_ng::Value::String(tokens.access_token.clone()),
        );
        if !tokens.refresh_token.is_empty() {
            slot.extra.insert(
                "refresh_token".into(),
                serde_yaml_ng::Value::String(tokens.refresh_token.clone()),
            );
        }
        if tokens.expires_at > 0 {
            slot.extra.insert(
                "expires_at".into(),
                serde_yaml_ng::Value::Number(serde_yaml_ng::Number::from(tokens.expires_at)),
            );
        }
        if tokens.expires_in > 0 {
            slot.extra.insert(
                "expires_in".into(),
                serde_yaml_ng::Value::Number(serde_yaml_ng::Number::from(tokens.expires_in)),
            );
        }
        if pending.plugin_id == "alipan" {
            slot.extra
                .insert("use_online_api".into(), serde_yaml_ng::Value::Bool(false));
        }
        saved = true;
    } else if pending.plugin_id == "115" {
        let target_name = pending.instance_id.trim();
        let now_ts = Utc::now().timestamp();
        let existing_acc = if !target_name.is_empty() {
            next.open_platform
                .accounts
                .iter_mut()
                .find(|a| a.name.eq_ignore_ascii_case(target_name))
        } else {
            next.open_platform.accounts.first_mut()
        };
        if let Some(acc) = existing_acc {
            acc.access_token = tokens.access_token.clone();
            if !tokens.refresh_token.is_empty() {
                acc.refresh_token = tokens.refresh_token.clone();
            }
            if tokens.expires_in > 0 {
                acc.expires_in = tokens.expires_in;
            }
            acc.token_obtained_at = now_ts;
        } else {
            next.open_platform
                .accounts
                .push(hexgate_core::config::OpenPlatformAccount {
                    name: if target_name.is_empty() {
                        "open115-oauth".into()
                    } else {
                        target_name.to_owned()
                    },
                    enabled: true,
                    role: "main".into(),
                    refresh_token: tokens.refresh_token.clone(),
                    access_token: tokens.access_token.clone(),
                    expires_in: tokens.expires_in,
                    token_obtained_at: now_ts,
                    ..Default::default()
                });
        }
        saved = true;
    }

    if !saved {
        return Ok(false);
    }

    state
        .persist_config(None, next)
        .map_err(|e| format!("保存 OAuth 凭证到 config.yaml 失败: {e}"))?;
    let _ = state.sync_runtime_from_config();
    Ok(true)
}

async fn handle_oauth_callback(
    state: AppState,
    plugin_hint: Option<String>,
    session_id: Option<String>,
    q: OAuthCallbackQuery,
) -> Response {
    prune_expired_oauth_states(&state);

    let oauth_state = first_non_empty(&[
        q.state.trim(),
        session_id.as_deref().unwrap_or("").trim(),
    ]);
    if oauth_state.is_empty() {
        return render_plugin_oauth_result_page(
            StatusCode::BAD_REQUEST,
            false,
            "授权参数不完整",
            "缺少 OAuth state 防伪参数，请返回 Hexgate 重新发起授权。",
            false,
            json!({ "ok": false, "error": "missing_state" }),
        );
    }

    let Some((_, pending)) = state.plugin_oauth_states.remove(&oauth_state) else {
        OAUTH_START_META.remove(&oauth_state);
        return render_plugin_oauth_result_page(
            StatusCode::BAD_REQUEST,
            false,
            "OAuth 状态校验失败",
            "OAuth state 无效、已使用或已过期（CSRF 防护），请返回 Hexgate 重新发起授权。",
            false,
            json!({ "ok": false, "error": "invalid_or_expired_state", "state": oauth_state }),
        );
    };
    let meta = OAUTH_START_META.remove(&oauth_state).map(|(_, v)| v);

    if pending.created_at.elapsed() > PLUGIN_OAUTH_STATE_TTL {
        return render_plugin_oauth_result_page(
            StatusCode::BAD_REQUEST,
            false,
            "授权会话已过期",
            "OAuth 授权会话已超过 10 分钟有效期，请返回 Hexgate 重新发起授权。",
            false,
            json!({ "ok": false, "error": "state_expired", "plugin_id": pending.plugin_id }),
        );
    }

    if let Some(ref hint) = plugin_hint
        && !hint.is_empty()
        && hint != "oauth"
        && hint != &pending.plugin_id
    {
        return render_plugin_oauth_result_page(
            StatusCode::BAD_REQUEST,
            false,
            "插件标识不匹配",
            "OAuth state 归属插件与回调路径不匹配，已拒绝本次请求。",
            false,
            json!({ "ok": false, "error": "plugin_mismatch", "plugin_id": pending.plugin_id }),
        );
    }

    let display_name = find_builtin_manifest(&pending.plugin_id)
        .and_then(|m| {
            m.get("display_name")
                .and_then(Value::as_str)
                .map(str::to_owned)
        })
        .unwrap_or_else(|| pending.plugin_id.clone());

    if !q.error.trim().is_empty() {
        let detail = first_non_empty(&[q.error_description.trim(), q.error.trim()]);
        let payload = json!({
            "ok": false,
            "plugin_id": pending.plugin_id,
            "instance_id": pending.instance_id,
            "error": q.error,
            "error_description": q.error_description,
        });
        OAUTH_CALLBACK_RESULTS.insert(oauth_state, payload.clone());
        return render_plugin_oauth_result_page(
            StatusCode::BAD_REQUEST,
            false,
            &format!("{display_name} 授权未完成"),
            &detail,
            false,
            payload,
        );
    }

    let code = q.code.trim();
    if code.is_empty() {
        return render_plugin_oauth_result_page(
            StatusCode::BAD_REQUEST,
            false,
            &format!("{display_name} 授权参数不完整"),
            "回调缺少 authorization code，请返回 Hexgate 重新点击授权。",
            false,
            json!({ "ok": false, "plugin_id": pending.plugin_id, "error": "missing_code" }),
        );
    }

    let matched_inst = {
        let cfg = state.config.read();
        find_plugin_instance_for_oauth(&cfg, &pending.plugin_id, &pending.instance_id)
    };

    let tokens = match exchange_oauth_authorization_code(
        &state,
        &pending,
        meta.as_ref(),
        matched_inst.as_ref(),
        code,
    )
    .await
    {
        Ok(t) => t,
        Err(err) => {
            let payload = json!({
                "ok": false,
                "plugin_id": pending.plugin_id,
                "instance_id": pending.instance_id,
                "error": err,
            });
            OAUTH_CALLBACK_RESULTS.insert(oauth_state, payload.clone());
            return render_plugin_oauth_result_page(
                StatusCode::BAD_GATEWAY,
                false,
                &format!("{display_name} 授权失败"),
                &err,
                false,
                payload,
            );
        }
    };

    let auto_saved = match persist_oauth_tokens_to_config(&state, &pending, &tokens) {
        Ok(saved) => saved,
        Err(err) => {
            return render_plugin_oauth_result_page(
                StatusCode::INTERNAL_SERVER_ERROR,
                false,
                &format!("{display_name} 凭证保存失败"),
                &err,
                false,
                json!({ "ok": false, "plugin_id": pending.plugin_id, "error": err }),
            );
        }
    };

    let payload = json!({
        "ok": true,
        "plugin_id": pending.plugin_id,
        "instance_id": pending.instance_id,
        "auto_saved": auto_saved,
        "expires_at": tokens.expires_at,
        "received_at": Utc::now().to_rfc3339(),
    });
    OAUTH_CALLBACK_RESULTS.insert(oauth_state, payload.clone());

    let detail = if auto_saved {
        format!("{display_name} OAuth 授权已完成并自动写入配置。")
    } else {
        format!("{display_name} OAuth 授权已完成。")
    };
    render_plugin_oauth_result_page(
        StatusCode::OK,
        true,
        &format!("{display_name} 账号授权成功"),
        &detail,
        auto_saved,
        payload,
    )
}

fn escape_html(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for ch in raw.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#39;"),
            _ => out.push(ch),
        }
    }
    out
}

fn render_plugin_oauth_result_page(
    status: StatusCode,
    ok: bool,
    title: &str,
    detail: &str,
    auto_saved: bool,
    post_payload: Value,
) -> Response {
    let (icon, accent, accent_bg, hint) = if ok {
        (
            "✓",
            "#10b981",
            "rgba(16, 185, 129, 0.12)",
            if auto_saved {
                "授权信息已自动回传并保存到当前实例，可以关闭此页面返回 Hexgate。"
            } else {
                "授权信息已自动回传给 Hexgate，请切回原页面点击「保存实例」生效。"
            },
        )
    } else {
        (
            "✕",
            "#ef4444",
            "rgba(239, 68, 68, 0.12)",
            "请返回 Hexgate 页面重试授权。",
        )
    };
    let json_payload = serde_json::to_string(&post_payload)
        .unwrap_or_else(|_| "{}".into())
        .replace('<', "\\u003c");
    let auto_close = if ok {
        "setTimeout(function(){try{if(window.opener){window.close();}}catch(e){}},1200);"
    } else {
        ""
    };

    let page = format!(
        r#"<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>{esc_title} - Hexgate</title>
<style>
  :root {{ color-scheme: light dark; }}
  * {{ box-sizing: border-box; }}
  body {{
    margin: 0;
    min-height: 100dvh;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 20px;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    background: #f8fafc;
    color: #0f172a;
  }}
  @media (prefers-color-scheme: dark) {{
    body {{ background: #0b1120; color: #f8fafc; }}
    .card {{ background: #111827 !important; border-color: rgba(148,163,184,0.2) !important; }}
    .muted {{ color: #94a3b8 !important; }}
    .btn-secondary {{ background: rgba(148,163,184,0.14) !important; color: #e2e8f0 !important; }}
  }}
  .card {{
    width: 100%;
    max-width: 420px;
    border-radius: 20px;
    border: 1px solid rgba(15,23,42,0.08);
    background: #ffffff;
    padding: 28px 24px;
    text-align: center;
    box-shadow: 0 18px 40px rgba(15,23,42,0.08);
  }}
  .icon {{
    width: 56px;
    height: 56px;
    margin: 0 auto 16px;
    border-radius: 999px;
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 28px;
    font-weight: 700;
    color: {accent};
    background: {accent_bg};
  }}
  h1 {{ margin: 0 0 8px; font-size: 19px; font-weight: 650; }}
  p {{ margin: 0; font-size: 14px; line-height: 1.6; word-break: break-word; }}
  .muted {{ margin-top: 10px; font-size: 13px; color: #64748b; }}
  .actions {{ margin-top: 22px; display: flex; gap: 10px; justify-content: center; flex-wrap: wrap; }}
  .btn {{
    display: inline-flex;
    align-items: center;
    justify-content: center;
    height: 40px;
    padding: 0 18px;
    border-radius: 12px;
    font-size: 14px;
    font-weight: 550;
    border: none;
    text-decoration: none;
    cursor: pointer;
  }}
  .btn-primary {{ background: #2563eb; color: #ffffff; }}
  .btn-secondary {{ background: #f1f5f9; color: #0f172a; }}
</style>
</head>
<body>
  <main class="card">
    <div class="icon">{icon}</div>
    <h1>{esc_title}</h1>
    <p>{esc_detail}</p>
    <p class="muted">{esc_hint}</p>
    <div class="actions">
      <button type="button" class="btn btn-primary" onclick="window.close()">关闭此页</button>
      <a class="btn btn-secondary" href="/">返回 Hexgate</a>
    </div>
  </main>
  <script>
  try {{
    if (window.opener) {{
      window.opener.postMessage({{ type: "hexgate:oauth_callback", payload: {json_payload} }}, "*");
    }}
  }} catch (_) {{}}
  {auto_close}
  </script>
</body>
</html>"#,
        esc_title = escape_html(title),
        esc_detail = escape_html(detail),
        esc_hint = escape_html(hint),
    );

    let mut resp = (status, Html(page)).into_response();
    resp.headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    resp
}

// =============================================================================
// Plugin & Instance Action Dispatch (incl. 115 QR Result & All 11 Dian115 Actions)
// =============================================================================

#[derive(Deserialize, Default)]
struct QrResultParams {
    #[serde(default = "default_qr_app")]
    app: String,
    #[serde(default, alias = "session_id")]
    uid: String,
}
fn default_qr_app() -> String {
    "web".into()
}

#[derive(Deserialize, Default)]
struct QrResultReq {
    #[serde(default)]
    params: Option<QrResultParams>,
    #[serde(default)]
    app: String,
    #[serde(default, alias = "session_id")]
    uid: String,
}

async fn handle_p115_qrcode_result(state: &AppState, raw: Value) -> Response {
    let req: QrResultReq = serde_json::from_value(raw).unwrap_or_default();
    let (uid, app) = if let Some(p) = req.params {
        (p.uid, p.app)
    } else {
        (
            req.uid,
            if req.app.trim().is_empty() {
                default_qr_app()
            } else {
                req.app
            },
        )
    };
    let sid = uid.trim();
    let Some(session) = state.qr_sessions.get(sid).map(|e| e.value().clone()) else {
        return api_err(StatusCode::NOT_FOUND, "qr session not found or expired");
    };
    let client = match state.shared_qr_pan_client() {
        Ok(c) => c,
        Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
    };
    match client.qrcode_login_with_app(&session, app.trim()).await {
        Ok(cred) => {
            state.qr_sessions.remove(sid);
            let cookie_string = cred.to_cookie_header();
            api_ok(json!({
                "data": {
                    "cookie": cred,
                    "cookie_string": cookie_string,
                }
            }))
        }
        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
    }
}

async fn dispatch_p115_action(
    state: &AppState,
    account_hint: Option<&str>,
    action: &str,
    params: &Value,
) -> Response {
    let act = action.trim().to_ascii_lowercase();
    match act.as_str() {
        "cookie_qrcode_result" => handle_p115_qrcode_result(state, params.clone()).await,
        "coplay_status" => {
            let stats = state.pool115.coplay().stats();
            let enabled = state.pool115.is_coplay_enabled();
            let copy_dir = state.pool115.coplay_copy_dir();
            let path_query = params
                .get("path")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty());
            let mut data = json!({
                "enabled": enabled,
                "copy_dir": copy_dir,
                "active_sessions": stats.active_sessions,
                "scheduled_cleanups": stats.scheduled_cleanups,
                "cached_dirs": stats.cached_dirs,
            });
            if let Some(p) = path_query
                && let Some(obj) = data.as_object_mut()
            {
                obj.insert("path".into(), json!(p));
                obj.insert(
                    "path_active_sessions".into(),
                    json!(state.pool115.coplay().active_sessions(p)),
                );
            }
            api_ok(json!({
                "ok": true,
                "message": format!(
                    "115 同播复制{}（活跃会话 {}，待清理副本 {}，缓存目录 {}）",
                    if enabled { "已启用" } else { "未启用" },
                    stats.active_sessions,
                    stats.scheduled_cleanups,
                    stats.cached_dirs
                ),
                "data": data,
            }))
        }
        "coplay_cleanup" => {
            let cleaned = state.pool115.clean_expired_coplay_copies().await;
            let stats = state.pool115.coplay().stats();
            api_ok(json!({
                "ok": true,
                "message": format!("已清理 {cleaned} 个过期 115 同播复制副本"),
                "data": {
                    "cleaned": cleaned,
                    "active_sessions": stats.active_sessions,
                    "scheduled_cleanups": stats.scheduled_cleanups,
                    "cached_dirs": stats.cached_dirs,
                },
            }))
        }
        "coplay_reset" | "coplay_clear" => {
            if let Some(clone_path) = params
                .get("clone_path")
                .or_else(|| params.get("path"))
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                state.pool115.coplay().remove_sessions_for_copy(clone_path);
            } else {
                state.pool115.coplay().clear_caches();
            }
            let stats = state.pool115.coplay().stats();
            api_ok(json!({
                "ok": true,
                "message": "已重置 115 同播复制缓存与会话",
                "data": {
                    "reset": true,
                    "active_sessions": stats.active_sessions,
                    "scheduled_cleanups": stats.scheduled_cleanups,
                    "cached_dirs": stats.cached_dirs,
                },
            }))
        }
        "signin" | "checkin" => {
            let drv = account_hint
                .and_then(|name| state.pool115.driver_by_name(name))
                .or_else(|| state.pool115.primary_driver());
            let Some(drv) = drv else {
                return api_err(StatusCode::NOT_FOUND, "未找到可用的 115 Cookie 账号");
            };
            match drv.points_sign_in().await {
                Ok(val) => api_ok(json!({
                    "ok": true,
                    "message": "115 签到请求已执行",
                    "data": val,
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "account_info" => {
            let drv = account_hint
                .and_then(|name| state.pool115.driver_by_name(name))
                .or_else(|| state.pool115.primary_driver());
            let Some(drv) = drv else {
                return api_err(StatusCode::NOT_FOUND, "未找到可用的 115 Cookie 账号");
            };
            match drv.get_account_info().await {
                Ok(info) => api_ok(json!({
                    "ok": true,
                    "message": "获取 115 账号信息成功",
                    "data": info,
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "space_info" => {
            let drv = account_hint
                .and_then(|name| state.pool115.driver_by_name(name))
                .or_else(|| state.pool115.primary_driver());
            let Some(drv) = drv else {
                return api_err(StatusCode::NOT_FOUND, "未找到可用的 115 Cookie 账号");
            };
            match drv.space_info().await {
                Ok(sp) => api_ok(json!({ "ok": true, "data": sp })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "offline_add" => {
            let urls = params
                .get("urls")
                .or_else(|| params.get("url"))
                .and_then(Value::as_str)
                .unwrap_or("")
                .trim();
            if urls.is_empty() {
                return api_err(StatusCode::BAD_REQUEST, "下载链接不能为空");
            }
            let dir_id = params
                .get("dir_id")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .unwrap_or("0");
            let storage = account_hint.unwrap_or("115");
            let list: Vec<String> = urls
                .lines()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(str::to_owned)
                .collect();
            match state
                .services
                .filemanager
                .add_offline_batch(storage, &list, dir_id)
                .await
            {
                Ok(hashes) => api_ok(json!({
                    "ok": true,
                    "message": format!("已提交 {} 条 115 离线任务", hashes.len()),
                    "data": { "hashes": hashes },
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        other => api_err(
            StatusCode::BAD_REQUEST,
            format!("unsupported 115 action: {other}"),
        ),
    }
}

async fn list_pt_site_catalog_response(state: &AppState) -> Response {
    let presets: Vec<Value> = ptcatalog::builtin_presets()
        .into_iter()
        .map(|p| {
            json!({
                "id": p.id,
                "name": p.name,
                "driver": p.driver,
                "auth_type": p.auth_type,
                "base_url": p.base_url,
                "builtin": true,
            })
        })
        .collect();
    let custom: Vec<Value> = state
        .store
        .list_custom_pt_adapters()
        .await
        .unwrap_or_default()
        .into_iter()
        .map(|a| {
            json!({
                "id": a.id,
                "name": a.name,
                "enabled": a.enabled,
                "builtin": false,
            })
        })
        .collect();
    let total = presets.len() + custom.len();
    api_ok(json!({
        "ok": true,
        "message": format!("共加载 {total} 个 PT 站点适配配置"),
        "data": {
            "builtin": presets,
            "custom": custom,
            "total": total,
        }
    }))
}

async fn plugin_action_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, action)): Path<(String, String)>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
    let norm = normalize_plugin_type(&plugin_id);
    let params = raw.get("params").cloned().unwrap_or_else(|| raw.clone());

    if norm == "115" {
        if action.eq_ignore_ascii_case("cookie_qrcode_result") {
            return handle_p115_qrcode_result(&state, raw).await;
        }
        let account_hint = raw
            .get("instance_id")
            .or_else(|| params.get("account_name"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty());
        return dispatch_p115_action(&state, account_hint, &action, &params).await;
    }

    if norm == "pt" && action.eq_ignore_ascii_case("list_site_catalog") {
        return list_pt_site_catalog_response(&state).await;
    }

    // Resolve optional `instance_id` from request body or first matching instance in config
    let target_inst = raw
        .get("instance_id")
        .and_then(Value::as_str)
        .and_then(|iid| {
            state
                .config
                .read()
                .plugins
                .instances
                .iter()
                .find(|i| i.id == iid)
                .cloned()
        })
        .or_else(|| {
            state
                .config
                .read()
                .plugins
                .instances
                .iter()
                .find(|i| normalize_plugin_type(&i.plugin_type) == norm)
                .cloned()
        });

    let Some(inst) = target_inst else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("no configured instance found for plugin {norm}"),
        );
    };
    dispatch_instance_action(state, inst, action, params).await
}

async fn instance_action_generic(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((instance_id, action)): Path<(String, String)>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
    let params = raw.get("params").cloned().unwrap_or_else(|| raw.clone());
    let found_inst = state
        .config
        .read()
        .plugins
        .instances
        .iter()
        .find(|i| i.id == instance_id)
        .cloned();
    if let Some(inst) = found_inst {
        return dispatch_instance_action(state, inst, action, params).await;
    }
    if instance_id.eq_ignore_ascii_case("115")
        || instance_id.to_ascii_lowercase().starts_with("115-")
        || state.pool115.driver_by_name(&instance_id).is_some()
    {
        return dispatch_p115_action(&state, Some(&instance_id), &action, &params).await;
    }
    api_err(
        StatusCode::NOT_FOUND,
        format!("plugin instance not found: {instance_id}"),
    )
}

async fn instance_action_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, instance_id, action)): Path<(String, String, String)>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
    let params = raw.get("params").cloned().unwrap_or_else(|| raw.clone());
    let norm = normalize_plugin_type(&plugin_id);
    if norm == "115" {
        return dispatch_p115_action(&state, Some(&instance_id), &action, &params).await;
    }
    let Some(inst) = state
        .config
        .read()
        .plugins
        .instances
        .iter()
        .find(|i| i.id == instance_id)
        .cloned()
    else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("plugin instance not found: {instance_id}"),
        );
    };
    dispatch_instance_action(state, inst, action, params).await
}

async fn dispatch_instance_action(
    state: AppState,
    inst: PluginInstanceConfig,
    action: String,
    params: Value,
) -> Response {
    let kind = normalize_plugin_type(&inst.plugin_type);
    let act = action.trim().to_ascii_lowercase();

    match kind.as_str() {
        "115" => {
            let hint = if !inst.name.trim().is_empty() {
                Some(inst.name.as_str())
            } else {
                Some(inst.id.as_str())
            };
            dispatch_p115_action(&state, hint, &action, &params).await
        }
        // All 11+ Dian115 actions delegated natively to `Dian115Source::execute_action`
        // (supports both `accounts` & `accounts_text`, plus `daily_signin`/`account_status`/`unlock_resource`)
        "dian115" => {
            let src = match build_dian115_source(&state, &inst) {
                Ok(s) => s,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            let normalized_action = match act.as_str() {
                "unlock_resource" => "unlock_share",
                _ => action.as_str(),
            };
            match src.execute_action(normalized_action, &params).await {
                Ok(res) => api_ok(json!({
                    "ok": res.ok,
                    "message": res.message,
                    "data": res.data,
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        // All 7+ Go TG actions wired directly to `TgChannelSource::execute_action` backed by FTS5 `state.tg_history`
        "tg" => {
            let src = match build_tg_source(&state, &inst) {
                Ok(s) => s,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            match src.execute_action(&action, &params).await {
                Ok(res) => api_ok(json!({
                    "ok": res.ok,
                    "message": res.message,
                    "data": res.data,
                })),
                Err(hexgate_core::HexError::InvalidInput(msg)) => {
                    api_err(StatusCode::BAD_REQUEST, msg)
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "pt" => {
            if act == "list_site_catalog" {
                return list_pt_site_catalog_response(&state).await;
            }
            let src = match PtSource::from_config(build_pt_cfg(&state, &inst)) {
                Ok(s) => s,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            match act.as_str() {
                "keepalive" => {
                    let res = state.pt_keepalive.run_keepalive(&src).await;
                    api_ok(json!({ "ok": res.ok, "message": res.message, "data": res }))
                }
                "checkin" | "signin" => {
                    let res = state.pt_keepalive.run_checkin(&src).await;
                    api_ok(json!({ "ok": res.ok, "message": res.message, "data": res }))
                }
                _ => match src.execute_action(&action, &params).await {
                    Ok(mut res) => {
                        if matches!(act.as_str(), "discover_rss" | "discover_passkey") && res.ok {
                            let pk = res
                                .data
                                .get("passkey")
                                .and_then(Value::as_str)
                                .unwrap_or("")
                                .trim()
                                .to_owned();
                            let auto_rss = res
                                .data
                                .get("auto_rss_url")
                                .and_then(Value::as_str)
                                .unwrap_or("")
                                .trim()
                                .to_owned();
                            if !pk.is_empty() || !auto_rss.is_empty() {
                                let overwrite = params
                                    .get("force")
                                    .and_then(Value::as_bool)
                                    .unwrap_or(false);
                                let old_cfg = state.config.read().clone();
                                let mut next = old_cfg.clone();
                                let mut mutated = false;
                                if let Some(slot) = next
                                    .plugins
                                    .instances
                                    .iter_mut()
                                    .find(|i| i.id == inst.id)
                                {
                                    if !pk.is_empty()
                                        && (overwrite || extra_str(slot, "passkey").is_empty())
                                    {
                                        slot.extra.insert(
                                            "passkey".into(),
                                            serde_yaml_ng::Value::String(pk),
                                        );
                                        mutated = true;
                                    }
                                    if !auto_rss.is_empty() {
                                        slot.extra.insert(
                                            "auto_rss_url".into(),
                                            serde_yaml_ng::Value::String(auto_rss),
                                        );
                                        mutated = true;
                                    }
                                }
                                if mutated && state.persist_config(None, next).is_ok() {
                                    let _ = state.sync_runtime_from_config();
                                    if let Some(obj) = res.data.as_object_mut() {
                                        obj.insert("persisted".into(), json!(true));
                                    }
                                }
                            }
                        }
                        api_ok(json!({
                            "ok": res.ok,
                            "message": res.message,
                            "data": res.data,
                        }))
                    }
                    Err(hexgate_core::HexError::InvalidInput(msg)) => {
                        api_err(StatusCode::BAD_REQUEST, msg)
                    }
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
            }
        }
        "guangyapan" => {
            let drv = GuangyaDriver::new_with_config(build_guangya_cfg(&state, &inst));
            match act.as_str() {
                "account_info" => match drv.account_info().await {
                    Ok(info) => api_ok(json!({ "ok": true, "data": info })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                "space_info" => match drv.space_info().await {
                    Ok(sp) => api_ok(json!({ "ok": true, "data": sp })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                "offline_download" => {
                    let url = params
                        .get("url")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .trim()
                        .to_owned();
                    if url.is_empty() {
                        return api_err(StatusCode::BAD_REQUEST, "资源链接不能为空");
                    }
                    let parent_id = params
                        .get("parent_id")
                        .and_then(|v| {
                            v.as_str()
                                .map(str::to_owned)
                                .or_else(|| v.as_i64().map(|n| n.to_string()))
                        })
                        .unwrap_or_default();
                    let new_name = params
                        .get("new_name")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .trim()
                        .to_owned();
                    match drv.offline_download(&url, &parent_id, &new_name).await {
                        Ok(task_id) => api_ok(json!({
                            "ok": true,
                            "message": format!("光鸭离线任务已提交 (TaskID: {task_id})"),
                            "task_id": task_id,
                            "data": { "task_id": task_id },
                        })),
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    }
                }
                "offline_tasks" | "list_offline_tasks" => {
                    let limit = params
                        .get("limit")
                        .or_else(|| params.get("page_size"))
                        .and_then(|v| {
                            v.as_u64()
                                .or_else(|| v.as_str().and_then(|s| s.trim().parse().ok()))
                        })
                        .unwrap_or(20)
                        .clamp(1, 100) as usize;
                    let mut task_ids: Vec<String> = Vec::new();
                    if let Some(tid) = params
                        .get("task_id")
                        .and_then(Value::as_str)
                        .map(str::trim)
                        .filter(|s| !s.is_empty())
                    {
                        task_ids.push(tid.to_owned());
                    }
                    if let Some(arr) = params.get("task_ids").and_then(Value::as_array) {
                        for item in arr {
                            if let Some(s) = item.as_str().map(str::trim).filter(|s| !s.is_empty())
                            {
                                task_ids.push(s.to_owned());
                            }
                        }
                    }
                    let ids_opt = (!task_ids.is_empty()).then_some(task_ids.as_slice());
                    match drv.list_offline_tasks(ids_opt, limit).await {
                        Ok((total, tasks)) => api_ok(json!({
                            "ok": true,
                            "message": format!("共查询到 {} 条光鸭离线任务（总计 {} 条）", tasks.len(), total),
                            "data": { "total": total, "tasks": tasks }
                        })),
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    }
                }
                other => api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported guangyapan action: {other}"),
                ),
            }
        }
        "alipan" => {
            let drv = AlipanDriver::new_with_config(build_alipan_cfg(&state, &inst));
            match act.as_str() {
                "account_info" => match drv.account_info().await {
                    Ok(info) => api_ok(json!({ "ok": true, "data": info })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                "space_info" => match drv.space_info().await {
                    Ok(sp) => api_ok(json!({ "ok": true, "data": sp })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                other => api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported alipan action: {other}"),
                ),
            }
        }
        "123pan" => {
            let drv = Pan123Driver::new_with_config(build_pan123_cfg(&state, &inst));
            match act.as_str() {
                "account_info" => match drv.account_info().await {
                    Ok(info) => api_ok(json!({ "ok": true, "data": info })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                "space_info" => match drv.space_info().await {
                    Ok(sp) => api_ok(json!({ "ok": true, "data": sp })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                "offline_download" => {
                    let url = params
                        .get("url")
                        .and_then(Value::as_str)
                        .unwrap_or("")
                        .trim()
                        .to_owned();
                    if url.is_empty() {
                        return api_err(StatusCode::BAD_REQUEST, "下载链接不能为空");
                    }
                    let dir_id = params
                        .get("dir_id")
                        .and_then(|v| {
                            v.as_str()
                                .map(str::trim)
                                .filter(|s| !s.is_empty())
                                .map(str::to_owned)
                                .or_else(|| v.as_i64().map(|n| n.to_string()))
                        });
                    let file_name = params
                        .get("file_name")
                        .and_then(Value::as_str)
                        .map(str::trim)
                        .filter(|s| !s.is_empty())
                        .map(str::to_owned);
                    match drv
                        .offline_download(&url, dir_id.as_deref(), file_name.as_deref())
                        .await
                    {
                        Ok(task_id) => api_ok(json!({
                            "ok": true,
                            "message": format!("离线下载任务已提交 (TaskID: {task_id})"),
                            "task_id": task_id.to_string(),
                            "data": { "task_id": task_id },
                        })),
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    }
                }
                "offline_status" => {
                    let task_id = params
                        .get("task_id")
                        .and_then(|v| {
                            v.as_i64()
                                .or_else(|| v.as_str().and_then(|s| s.trim().parse::<i64>().ok()))
                        })
                        .unwrap_or(0);
                    if task_id <= 0 {
                        return api_err(StatusCode::BAD_REQUEST, "请提供有效的数字离线任务 ID");
                    }
                    match drv.offline_status(task_id).await {
                        Ok(st) => {
                            let status_label = match st.status {
                                2 => "已完成",
                                1 => "失败",
                                3 => "重试中",
                                _ => "进行中",
                            };
                            api_ok(json!({
                                "ok": true,
                                "message": format!("任务 {}：{} ({:.1}%)", st.task_id, status_label, st.process),
                                "task_id": st.task_id.to_string(),
                                "data": {
                                    "task_id": st.task_id,
                                    "status": st.status,
                                    "status_label": status_label,
                                    "progress_pct": st.process,
                                    "process": st.process,
                                },
                            }))
                        }
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    }
                }
                other => api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported 123pan action: {other}"),
                ),
            }
        }
        "cloud189" => {
            let drv = Cloud189Driver::new_with_config(build_cloud189_cfg(&state, &inst));
            match act.as_str() {
                "account_info" => match drv.account_info().await {
                    Ok(info) => api_ok(json!({ "ok": true, "data": info })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                "space_info" => match drv.space_info().await {
                    Ok(sp) => api_ok(json!({ "ok": true, "data": sp })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                other => api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported cloud189 action: {other}"),
                ),
            }
        }
        "qbittorrent" | "transmission" => {
            let Some(dl) = state.downloaders.get(&inst.id).map(|e| e.value().clone()) else {
                return api_err(
                    StatusCode::NOT_FOUND,
                    format!("downloader instance not active: {}", inst.id),
                );
            };
            match act.as_str() {
                "status" | "free_space" => match dl.get_version_and_free_space().await {
                    Ok(st) => api_ok(json!({ "ok": st.ok, "data": st })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                "get_limits" => match dl.get_limits().await {
                    Ok(lim) => api_ok(json!({ "ok": true, "data": lim })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                other => api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported downloader action: {other}"),
                ),
            }
        }
        _ => {
            if act == "diagnose" {
                return run_instance_diagnose(state, &inst.id).await;
            }
            if let Some(drv) = state.drivers.get(&inst.id) {
                return match act.as_str() {
                    "space_info" => match drv.space_info().await {
                        Ok(sp) => api_ok(json!({ "ok": true, "data": sp })),
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    },
                    "list_root" => match drv.list_dir("/").await {
                        Ok(list) => api_ok(json!({ "ok": true, "data": list })),
                        Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                    },
                    other => api_err(
                        StatusCode::BAD_REQUEST,
                        format!("unsupported action {other} for plugin {kind}"),
                    ),
                };
            }
            api_err(
                StatusCode::BAD_REQUEST,
                format!("unsupported action {act} for plugin {kind}"),
            )
        }
    }
}

// =============================================================================
// Plugin Instance Diagnostics
// =============================================================================

async fn diagnose_instance_generic(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path(instance_id): Path<String>,
) -> Response {
    run_instance_diagnose(state, &instance_id).await
}

async fn diagnose_instance_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((_plugin_id, instance_id)): Path<(String, String)>,
) -> Response {
    run_instance_diagnose(state, &instance_id).await
}

async fn run_instance_diagnose(state: AppState, instance_id: &str) -> Response {
    // 1. Live ResourceSource diagnose
    if let Some(src) = state.sources.get(instance_id).map(|e| e.value().clone()) {
        return match src.diagnose().await {
            Ok(d) => api_ok(json!({
                "ok": d.ok,
                "instance_id": instance_id,
                "kind": src.kind(),
                "latency_ms": d.latency_ms,
                "message": d.message,
                "sample_count": d.sample_count,
                "checks": d.checks,
                "data": d,
            })),
            Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
        };
    }

    // 2. Live DownloaderClient diagnose
    if let Some(dl) = state.downloaders.get(instance_id).map(|e| e.value().clone()) {
        let started = Instant::now();
        return match dl.get_version_and_free_space().await {
            Ok(st) => {
                let latency_ms = started.elapsed().as_millis() as i64;
                api_ok(json!({
                    "ok": st.ok,
                    "instance_id": instance_id,
                    "kind": dl.kind(),
                    "latency_ms": latency_ms,
                    "message": st.message,
                    "checks": [{ "name": "version_and_free_space", "ok": st.ok, "message": st.version }],
                    "data": st,
                }))
            }
            Err(e) => api_ok(json!({
                "ok": false,
                "instance_id": instance_id,
                "kind": dl.kind(),
                "latency_ms": started.elapsed().as_millis() as i64,
                "message": e.to_string(),
                "checks": [{ "name": "version_and_free_space", "ok": false, "message": e.to_string() }],
            })),
        };
    }

    // 3. Live StorageDriver diagnose
    if let Some(drv) = state.drivers.get(instance_id) {
        let started = Instant::now();
        let list_res = drv.list_dir("/").await;
        let space_res = drv.space_info().await;
        let latency_ms = started.elapsed().as_millis() as i64;
        let ok = list_res.is_ok();
        let msg = match &list_res {
            Ok(entries) => format!("存储驱动正常（根目录 {} 项）", entries.len()),
            Err(e) => e.to_string(),
        };
        return api_ok(json!({
            "ok": ok,
            "instance_id": instance_id,
            "latency_ms": latency_ms,
            "message": msg,
            "checks": [
                {
                    "name": "list_root",
                    "ok": list_res.is_ok(),
                    "message": list_res.as_ref().map(|v| format!("{} entries", v.len())).unwrap_or_else(|e| e.to_string()),
                },
                {
                    "name": "space_info",
                    "ok": space_res.is_ok(),
                    "message": space_res.as_ref().map(|s| format!("used={} / total={}", s.used_bytes, s.total_bytes)).unwrap_or_else(|e| e.to_string()),
                }
            ],
            "data": { "ok": ok, "latency_ms": latency_ms, "message": msg },
        }));
    }

    // 4. Fallback: disabled instance in config -> run ephemeral connectivity test
    let fallback_inst = state
        .config
        .read()
        .plugins
        .instances
        .iter()
        .find(|i| i.id == instance_id)
        .cloned();
    if let Some(inst) = fallback_inst {
        let hint = inst.plugin_type.clone();
        return run_instance_connectivity_test(state, &hint, inst).await;
    }

    api_err(
        StatusCode::NOT_FOUND,
        format!("plugin instance not found: {instance_id}"),
    )
}

// =============================================================================
// Static-Embedded Packages & UI-Bridge Compatibility Endpoints (Zero 404s)
// =============================================================================

async fn list_plugin_packages(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Query(q): Query<ListPluginsQuery>,
) -> Response {
    let filter_cat = q.category.trim().to_ascii_lowercase();
    let use_filter = !filter_cat.is_empty() && filter_cat != "all";
    let ver = env!("CARGO_PKG_VERSION");
    let os = std::env::consts::OS;
    let arch = std::env::consts::ARCH;
    let host = json!({
        "mode": "builtin_static",
        "kind": "builtin_static",
        "os": os,
        "arch": arch,
        "platform": format!("{os}/{arch}"),
        "install_enabled": false,
        "install_root": state.data_dir().join("plugins").to_string_lossy().into_owned(),
    });
    let packages: Vec<Value> = builtin_plugin_catalog()
        .into_iter()
        .filter(|p| {
            !use_filter
                || p.get("category")
                    .and_then(Value::as_str)
                    .is_some_and(|c| c == filter_cat)
        })
        .map(|mut p| {
            if let Some(obj) = p.as_object_mut() {
                obj.insert("host".into(), json!("builtin_static"));
                obj.insert("mode".into(), json!("builtin_static"));
                obj.insert("version".into(), json!(ver));
                obj.insert("running".into(), json!(true));
                obj.insert("ready".into(), json!(true));
                obj.insert("installed".into(), json!(true));
                obj.insert("builtin".into(), json!(true));
                obj.insert("embedded".into(), json!(true));
                obj.insert("source".into(), json!("builtin"));
                obj.insert("removable".into(), json!(false));
                obj.insert("has_builtin_fallback".into(), json!(false));
                obj.insert("can_upgrade".into(), json!(false));
                obj.insert("binary_path".into(), json!("builtin_static"));
                obj.insert("status".into(), json!("ready"));
            }
            p
        })
        .collect();
    api_ok(json!({
        "host": host,
        "mode": "builtin_static",
        "supports_external_install": false,
        "packages": packages,
        "data": packages,
    }))
}

async fn inspect_package_url(_auth: AdminAuth, body: Option<Json<Value>>) -> Response {
    let url = body
        .as_ref()
        .and_then(|b| b.0.get("url").and_then(Value::as_str))
        .unwrap_or("");
    api_ok(json!({
        "mode": "builtin_static",
        "url": url,
        "compatible": false,
        "message": "hexgate-rs 采用单二进制静态内嵌插件模式，已内置全部云盘驱动、资源源与下载器，无需安装外部二进制插件包。",
    }))
}

async fn install_package_unsupported(_auth: AdminAuth) -> Response {
    api_err(
        StatusCode::NOT_IMPLEMENTED,
        "hexgate-rs runs in static embedded plugin mode; external binary plugin installation is disabled",
    )
}

async fn check_package_update(_auth: AdminAuth, Path(id): Path<String>) -> Response {
    let ver = env!("CARGO_PKG_VERSION");
    api_ok(json!({
        "id": id,
        "mode": "builtin_static",
        "current_version": ver,
        "latest_version": ver,
        "has_update": false,
        "message": "内置插件随 hexgate-rs 主程序同步更新，当前已是最新版本。",
    }))
}

async fn upgrade_package_embedded(_auth: AdminAuth, Path(id): Path<String>) -> Response {
    let ver = env!("CARGO_PKG_VERSION");
    api_ok(json!({
        "id": id,
        "mode": "builtin_static",
        "upgraded": false,
        "version": ver,
        "message": "内置插件已静态内嵌于当前二进制版本，无需单独升级。",
    }))
}

async fn delete_package_unsupported(_auth: AdminAuth, Path(id): Path<String>) -> Response {
    api_err(
        StatusCode::BAD_REQUEST,
        format!("builtin embedded plugin package {id} cannot be uninstalled"),
    )
}

async fn get_ui_bridge(_auth: AdminAuth) -> Response {
    let ids: Vec<Value> = builtin_plugin_catalog()
        .into_iter()
        .filter_map(|p| p.get("id").cloned())
        .collect();
    let payload = json!({
        "mode": "builtin_static",
        "supported": true,
        "embedded_plugins": ids,
        "version": env!("CARGO_PKG_VERSION"),
    });
    api_ok(json!({ "data": payload, "mode": "builtin_static", "supported": true }))
}

#[derive(Deserialize, Default)]
struct IssueUiTicketReq {
    #[serde(default)]
    instance_id: String,
}

fn hash_ui_ticket(raw: &str) -> String {
    let digest = Sha256::digest(raw.trim().as_bytes());
    hex::encode(digest)
}

fn prune_expired_ui_tickets() {
    let now = Instant::now();
    PLUGIN_UI_TICKETS.retain(|_, v| v.expires_at > now);
}

async fn issue_ui_ticket(
    _auth: AdminAuth,
    Path(id): Path<String>,
    body: Option<Json<IssueUiTicketReq>>,
) -> Response {
    let plugin_id = normalize_plugin_type(&id);
    if plugin_id.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "插件 ID 不能为空");
    }
    let Some(manifest) = find_builtin_manifest(&plugin_id) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("未找到内置插件: {plugin_id}"),
        );
    };
    let req = body.map(|b| b.0).unwrap_or_default();

    prune_expired_ui_tickets();
    if PLUGIN_UI_TICKETS.len() >= MAX_ACTIVE_UI_TICKETS {
        let oldest = PLUGIN_UI_TICKETS
            .iter()
            .min_by_key(|e| e.value().created_at)
            .map(|e| e.key().clone());
        if let Some(k) = oldest {
            PLUGIN_UI_TICKETS.remove(&k);
        }
    }

    let mut raw_bytes = [0u8; 32];
    OsRng.fill_bytes(&mut raw_bytes);
    let raw_ticket = hex::encode(raw_bytes);
    let now = Instant::now();
    let expires_at_dt = Utc::now() + chrono::Duration::seconds(PLUGIN_UI_TICKET_TTL.as_secs() as i64);

    let entry_path = manifest
        .pointer("/ui_entry/entry_path")
        .and_then(Value::as_str)
        .filter(|s| !s.trim().is_empty())
        .unwrap_or("index.html")
        .to_owned();
    let ui_entry = manifest.get("ui_entry").cloned().unwrap_or_else(|| {
        let title = manifest
            .get("display_name")
            .and_then(Value::as_str)
            .unwrap_or(&plugin_id);
        json!({
            "enabled": true,
            "title": format!("{title} 控制台"),
            "entry_path": entry_path,
            "width": "960px",
            "height": 640,
            "permissions": ["action"],
        })
    });

    PLUGIN_UI_TICKETS.insert(
        hash_ui_ticket(&raw_ticket),
        PluginUiTicketEntry {
            plugin_id: plugin_id.clone(),
            created_at: now,
            expires_at: now + PLUGIN_UI_TICKET_TTL,
        },
    );

    let entry_url = format!("/api/plugins/{plugin_id}/ui-assets/{entry_path}?ticket={raw_ticket}");
    let mut resp = api_ok(json!({
        "ticket": raw_ticket,
        "plugin_id": plugin_id,
        "instance_id": req.instance_id.trim(),
        "entry_path": entry_path,
        "entry_url": entry_url,
        "ttl_seconds": PLUGIN_UI_TICKET_TTL.as_secs(),
        "expires_in": PLUGIN_UI_TICKET_TTL.as_secs(),
        "expires_at": expires_at_dt.to_rfc3339(),
        "ui_entry": ui_entry,
        "mode": "builtin_static",
    }));
    resp.headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store, private"));
    resp
}

#[derive(Deserialize, Default)]
struct UiAssetQuery {
    #[serde(default)]
    ticket: String,
}

fn sanitize_ui_asset_path(raw: &str) -> Result<String, &'static str> {
    if raw.contains('\0') || raw.contains('\\') {
        return Err("invalid asset path: forbidden control or separator character");
    }
    let raw_lower = raw.to_ascii_lowercase();
    if raw_lower.contains("%00") || raw_lower.contains("%5c") || raw_lower.contains("..") {
        return Err("invalid asset path: path traversal is forbidden");
    }
    let decoded = urlencoding::decode(raw)
        .map_err(|_| "invalid asset path: malformed percent encoding")?;
    if decoded.contains('\0') || decoded.contains('\\') || decoded.contains("..") {
        return Err("invalid asset path: path traversal is forbidden");
    }
    let trimmed = decoded.trim().trim_start_matches('/');
    if trimmed.is_empty() {
        return Ok("index.html".to_owned());
    }
    if trimmed.contains(':') {
        return Err("invalid asset path: scheme or drive prefix is forbidden");
    }
    let mut parts = Vec::new();
    for seg in trimmed.split('/') {
        if seg.is_empty() || seg == "." {
            continue;
        }
        if seg == ".." {
            return Err("invalid asset path: path traversal is forbidden");
        }
        parts.push(seg);
    }
    if parts.is_empty() {
        Ok("index.html".to_owned())
    } else {
        Ok(parts.join("/"))
    }
}

fn mime_for_ui_asset(path: &str) -> &'static str {
    let low = path.to_ascii_lowercase();
    if low.ends_with(".html") || low.ends_with(".htm") {
        "text/html; charset=utf-8"
    } else if low.ends_with(".js") || low.ends_with(".mjs") {
        "application/javascript; charset=utf-8"
    } else if low.ends_with(".css") {
        "text/css; charset=utf-8"
    } else if low.ends_with(".svg") {
        "image/svg+xml"
    } else if low.ends_with(".json") {
        "application/json; charset=utf-8"
    } else {
        "application/octet-stream"
    }
}

const SANDBOX_COMMON_CSS: &str = r###":root {
  --bg: var(--color-background, #0f172a);
  --fg: var(--color-foreground, #e2e8f0);
  --card: var(--color-card, #1e293b);
  --muted: var(--color-muted, rgba(148,163,184,0.14));
  --muted-fg: var(--color-muted-foreground, #94a3b8);
  --border: var(--color-border, rgba(148,163,184,0.24));
  --primary: var(--color-primary, #6366f1);
  --primary-fg: var(--color-primary-foreground, #ffffff);
  --success: #10b981;
  --danger: #ef4444;
}
* { box-sizing: border-box; }
html, body {
  margin: 0; padding: 0; height: 100%;
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
  background: var(--bg); color: var(--fg); font-size: 13px; line-height: 1.5;
}
body { display: flex; flex-direction: column; }
.header { padding: 14px 16px; border-bottom: 1px solid var(--border); background: var(--card); display: flex; align-items: center; justify-content: space-between; gap: 10px; }
.title { font-size: 15px; font-weight: 600; margin: 0; }
.sub { font-size: 12px; color: var(--muted-fg); margin: 2px 0 0; }
.main { flex: 1; overflow-y: auto; padding: 16px; display: flex; flex-direction: column; gap: 12px; }
.card { border: 1px solid var(--border); border-radius: 12px; background: var(--card); padding: 14px; }
.row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.btn { height: 30px; padding: 0 12px; border-radius: 8px; border: 1px solid var(--border); background: transparent; color: var(--fg); cursor: pointer; font-size: 12px; font-weight: 500; }
.btn-primary { background: var(--primary); color: var(--primary-fg); border-color: transparent; }
.btn:disabled { opacity: 0.5; cursor: not-allowed; }
.input { height: 30px; padding: 0 10px; border-radius: 8px; border: 1px solid var(--border); background: var(--bg); color: var(--fg); font-size: 12px; min-width: 180px; }
.badge { display: inline-flex; align-items: center; padding: 2px 8px; border-radius: 999px; font-size: 11px; border: 1px solid var(--border); background: var(--muted); }
.badge-ok { color: var(--success); border-color: rgba(16,185,129,0.4); }
.badge-err { color: var(--danger); border-color: rgba(239,68,68,0.4); }
pre { margin: 8px 0 0; padding: 10px; border-radius: 8px; background: var(--bg); border: 1px solid var(--border); overflow-x: auto; font-size: 11.5px; max-height: 260px; }
"###;

const SANDBOX_ICON_SVG: &str = r###"<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 48 48" fill="none"><rect width="48" height="48" rx="12" fill="#6366f1"/><path d="M16 18h16v4H16zm0 8h10v4H16z" fill="#fff"/></svg>"###;

const DIAN115_SANDBOX_HTML: &str = r###"<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8" />
<meta name="viewport" content="width=device-width, initial-scale=1.0" />
<title>颠影（MADREEL）资源与权益面板</title>
<link rel="stylesheet" href="./style.css" />
</head>
<body>
  <header class="header">
    <div>
      <h1 class="title">颠影（MADREEL）资源与权益</h1>
      <p class="sub">多账号积分签到、每日解锁额度、大包专区与公开片单助手</p>
    </div>
    <div class="row">
      <button id="btn-account" class="btn">刷新账号积分</button>
      <button id="btn-signin" class="btn btn-primary">每日签到</button>
      <button id="btn-entitlements" class="btn">同步额度</button>
    </div>
  </header>
  <main class="main">
    <section class="card">
      <div class="row">
        <input id="q-input" class="input" type="text" placeholder="搜索大包专区或公开片单关键词..." />
        <button id="btn-bigpkg" class="btn btn-primary">浏览大包专区</button>
        <button id="btn-collections" class="btn">浏览公开片单</button>
        <button id="btn-clear-cache" class="btn">清理本地解锁缓存</button>
      </div>
      <div id="status-bar" class="row" style="margin-top:10px;">
        <span class="badge">等待宿主 Bridge 初始化...</span>
      </div>
    </section>
    <section class="card">
      <div class="row" style="justify-content:space-between;">
        <strong>执行结果</strong>
        <span id="meta-label" class="sub"></span>
      </div>
      <pre id="output">点击上方按钮通过安全沙箱 Bridge 执行颠影动作。</pre>
    </section>
  </main>
  <script src="./app.js"></script>
</body>
</html>"###;

const DIAN115_SANDBOX_JS: &str = r###"(() => {
  const CHANNEL = "hexgate-plugin-bridge";
  const pending = new Map();
  let seq = 0;

  function applyTheme(theme) {
    if (!theme || typeof theme !== "object") return;
    const root = document.documentElement;
    if (theme.mode === "light") {
      root.style.setProperty("--bg", "#f8fafc");
      root.style.setProperty("--fg", "#0f172a");
      root.style.setProperty("--card", "#ffffff");
    }
  }

  function callHost(type, payload) {
    return new Promise((resolve, reject) => {
      const id = "req_" + (++seq);
      pending.set(id, { resolve, reject });
      window.parent.postMessage({ channel: CHANNEL, type, id, payload }, "*");
      setTimeout(() => {
        if (pending.has(id)) {
          pending.delete(id);
          reject(new Error("Host bridge timeout"));
        }
      }, 30000);
    });
  }

  window.addEventListener("message", (ev) => {
    const msg = ev.data;
    if (!msg || typeof msg !== "object" || msg.channel !== CHANNEL) return;
    if (msg.type === "theme") { applyTheme(msg.payload); return; }
    if (msg.type === "init") {
      applyTheme(msg.payload && msg.payload.theme);
      const bar = document.getElementById("status-bar");
      if (bar) bar.innerHTML = '<span class="badge badge-ok">沙箱 Bridge 已就绪</span>';
      return;
    }
    if (msg.type === "response" && msg.id && pending.has(msg.id)) {
      const h = pending.get(msg.id);
      pending.delete(msg.id);
      if (msg.payload && msg.payload.ok) h.resolve(msg.payload.data);
      else h.reject(new Error((msg.payload && msg.payload.error) || "请求失败"));
    }
  });

  async function runAction(action, params) {
    const out = document.getElementById("output");
    const meta = document.getElementById("meta-label");
    if (meta) meta.textContent = "执行动作: " + action;
    if (out) out.textContent = "执行中...";
    try {
      const res = await callHost("action", { action, params: params || {} });
      if (out) out.textContent = JSON.stringify(res, null, 2);
    } catch (err) {
      if (out) out.textContent = "错误: " + (err && err.message ? err.message : String(err));
    }
  }

  const qVal = () => (document.getElementById("q-input")?.value || "").trim();
  document.getElementById("btn-account")?.addEventListener("click", () => runAction("account_info"));
  document.getElementById("btn-signin")?.addEventListener("click", () => runAction("daily_signin"));
  document.getElementById("btn-entitlements")?.addEventListener("click", () => runAction("entitlements"));
  document.getElementById("btn-bigpkg")?.addEventListener("click", () => runAction("list_big_packages", { keyword: qVal() }));
  document.getElementById("btn-collections")?.addEventListener("click", () => runAction("list_collections", { keyword: qVal() }));
  document.getElementById("btn-clear-cache")?.addEventListener("click", () => runAction("clear_unlock_cache"));

  callHost("ready", {}).catch(() => {});
})();"###;

const GENERIC_SANDBOX_JS: &str = r###"(() => {
  const CHANNEL = "hexgate-plugin-bridge";
  const pending = new Map();
  let seq = 0;

  function callHost(type, payload) {
    return new Promise((resolve, reject) => {
      const id = "req_" + (++seq);
      pending.set(id, { resolve, reject });
      window.parent.postMessage({ channel: CHANNEL, type, id, payload }, "*");
      setTimeout(() => {
        if (pending.has(id)) {
          pending.delete(id);
          reject(new Error("Host bridge timeout"));
        }
      }, 30000);
    });
  }

  window.addEventListener("message", (ev) => {
    const msg = ev.data;
    if (!msg || typeof msg !== "object" || msg.channel !== CHANNEL) return;
    if (msg.type === "init") {
      const st = document.getElementById("bridge-state");
      if (st) st.textContent = "已连接 (" + ((msg.payload && msg.payload.plugin_id) || "") + ")";
      return;
    }
    if (msg.type === "response" && msg.id && pending.has(msg.id)) {
      const h = pending.get(msg.id);
      pending.delete(msg.id);
      if (msg.payload && msg.payload.ok) h.resolve(msg.payload.data);
      else h.reject(new Error((msg.payload && msg.payload.error) || "请求失败"));
    }
  });

  document.getElementById("btn-load-cfg")?.addEventListener("click", async () => {
    const out = document.getElementById("inspector-output");
    try {
      const res = await callHost("get_config", {});
      if (out) out.textContent = JSON.stringify(res, null, 2);
    } catch (err) {
      if (out) out.textContent = "错误: " + (err && err.message ? err.message : String(err));
    }
  });

  document.querySelectorAll("[data-action]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const action = btn.getAttribute("data-action");
      const out = document.getElementById("inspector-output");
      if (out) out.textContent = "执行中: " + action + "...";
      try {
        const res = await callHost("action", { action, params: {} });
        if (out) out.textContent = JSON.stringify(res, null, 2);
      } catch (err) {
        if (out) out.textContent = "错误: " + (err && err.message ? err.message : String(err));
      }
    });
  });

  callHost("ready", {}).catch(() => {});
})();"###;

fn render_generic_plugin_sandbox_html(manifest: &Value) -> String {
    let id = manifest.get("id").and_then(Value::as_str).unwrap_or("plugin");
    let display = manifest
        .get("display_name")
        .and_then(Value::as_str)
        .unwrap_or(id);
    let desc = manifest
        .get("description")
        .and_then(Value::as_str)
        .unwrap_or("");
    let version = manifest
        .get("version")
        .and_then(Value::as_str)
        .unwrap_or(env!("CARGO_PKG_VERSION"));
    let mut action_btns = String::new();
    if let Some(actions) = manifest.get("actions").and_then(Value::as_array) {
        for act in actions {
            let aid = act.get("id").and_then(Value::as_str).unwrap_or("");
            let title = act.get("title").and_then(Value::as_str).unwrap_or(aid);
            if !aid.is_empty() {
                action_btns.push_str(&format!(
                    r#"<button class="btn" data-action="{}">{}</button>"#,
                    escape_html(aid),
                    escape_html(title)
                ));
            }
        }
    }
    let manifest_pretty = escape_html(
        &serde_json::to_string_pretty(manifest).unwrap_or_else(|_| "{}".into()),
    );
    format!(
        r#"<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8" />
<meta name="viewport" content="width=device-width, initial-scale=1.0" />
<title>{esc_display} - Hexgate 内置插件控制台</title>
<link rel="stylesheet" href="./style.css" />
</head>
<body>
  <header class="header">
    <div>
      <h1 class="title">{esc_display} <span class="badge">v{esc_ver}</span></h1>
      <p class="sub">{esc_desc}</p>
    </div>
    <div class="row">
      <span id="bridge-state" class="badge badge-ok">builtin_static</span>
      <button id="btn-load-cfg" class="btn btn-primary">读取实例配置</button>
    </div>
  </header>
  <main class="main">
    <section class="card">
      <strong>可用内置动作</strong>
      <div class="row" style="margin-top:8px;">{action_btns}</div>
      <pre id="inspector-output">点击上方动作或「读取实例配置」通过安全沙箱 Bridge 检查状态。</pre>
    </section>
    <section class="card">
      <strong>插件 Manifest ({esc_id})</strong>
      <pre>{manifest_pretty}</pre>
    </section>
  </main>
  <script src="./app.js"></script>
</body>
</html>"#,
        esc_id = escape_html(id),
        esc_display = escape_html(display),
        esc_desc = escape_html(desc),
        esc_ver = escape_html(version),
    )
}

fn build_sandbox_asset_response(content_type: &'static str, body: String) -> Response {
    let mut resp = (StatusCode::OK, body).into_response();
    let headers = resp.headers_mut();
    headers.insert(CONTENT_TYPE, HeaderValue::from_static(content_type));
    headers.insert(
        CONTENT_SECURITY_POLICY,
        HeaderValue::from_static(PLUGIN_SANDBOX_CSP),
    );
    headers.insert(X_CONTENT_TYPE_OPTIONS, HeaderValue::from_static("nosniff"));
    headers.insert(REFERRER_POLICY, HeaderValue::from_static("no-referrer"));
    headers.insert(CACHE_CONTROL, HeaderValue::from_static("no-store, private"));
    headers.insert(PRAGMA, HeaderValue::from_static("no-cache"));
    resp
}

fn serve_builtin_ui_asset_inner(id: &str, raw_filepath: &str, ticket: &str) -> Response {
    let clean_path = match sanitize_ui_asset_path(raw_filepath) {
        Ok(p) => p,
        Err(msg) => return api_err(StatusCode::BAD_REQUEST, msg),
    };

    let plugin_id = normalize_plugin_type(id);
    if plugin_id.is_empty() {
        return api_err(StatusCode::BAD_REQUEST, "插件 ID 不能为空");
    }

    // If a one-time UI ticket is presented, strictly validate and atomically consume it
    // (single-use + plugin-scoped; never hold a DashMap Ref across remove()).
    let raw_ticket = ticket.trim();
    if !raw_ticket.is_empty() {
        prune_expired_ui_tickets();
        let hashed = hash_ui_ticket(raw_ticket);
        let now = Instant::now();
        let consumed = PLUGIN_UI_TICKETS
            .remove_if(&hashed, |_, entry| {
                entry.plugin_id == plugin_id && entry.expires_at > now
            })
            .is_some();
        if !consumed {
            let reason = PLUGIN_UI_TICKETS
                .get(&hashed)
                .map(|entry| (entry.plugin_id.clone(), entry.expires_at));
            return match reason {
                None => api_err(StatusCode::UNAUTHORIZED, "UI 票据无效或已使用"),
                Some((pid, _)) if pid != plugin_id => {
                    api_err(StatusCode::UNAUTHORIZED, "UI 票据与目标插件不匹配")
                }
                Some(_) => {
                    PLUGIN_UI_TICKETS.remove(&hashed);
                    api_err(StatusCode::UNAUTHORIZED, "UI 票据已过期")
                }
            };
        }
    }

    let Some(manifest) = find_builtin_manifest(&plugin_id) else {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("未找到内置插件: {plugin_id}"),
        );
    };

    let mime = mime_for_ui_asset(&clean_path);
    let body = match clean_path.as_str() {
        "index.html" => {
            if plugin_id == "dian115" {
                DIAN115_SANDBOX_HTML.to_owned()
            } else {
                render_generic_plugin_sandbox_html(&manifest)
            }
        }
        "app.js" => {
            if plugin_id == "dian115" {
                DIAN115_SANDBOX_JS.to_owned()
            } else {
                GENERIC_SANDBOX_JS.to_owned()
            }
        }
        "style.css" => SANDBOX_COMMON_CSS.to_owned(),
        "icon.svg" => SANDBOX_ICON_SVG.to_owned(),
        "manifest.json" => serde_json::to_string_pretty(&manifest).unwrap_or_else(|_| "{}".into()),
        _ => {
            return api_err(
                StatusCode::NOT_FOUND,
                format!("ui asset not found: {clean_path}"),
            );
        }
    };

    build_sandbox_asset_response(mime, body)
}

async fn serve_ui_asset_root(
    Path(id): Path<String>,
    Query(q): Query<UiAssetQuery>,
) -> Response {
    serve_builtin_ui_asset_inner(&id, "index.html", &q.ticket)
}

async fn serve_ui_asset(
    Path((id, filepath)): Path<(String, String)>,
    Query(q): Query<UiAssetQuery>,
) -> Response {
    serve_builtin_ui_asset_inner(&id, &filepath, &q.ticket)
}

async fn serve_third_party_plugin_asset_root(
    Path(id): Path<String>,
    Query(q): Query<UiAssetQuery>,
) -> Response {
    serve_builtin_ui_asset_inner(&id, "index.html", &q.ticket)
}

async fn serve_third_party_plugin_asset(
    Path((id, filepath)): Path<(String, String)>,
    Query(q): Query<UiAssetQuery>,
) -> Response {
    serve_builtin_ui_asset_inner(&id, &filepath, &q.ticket)
}

async fn get_instance_ui_config(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, instance_id)): Path<(String, String)>,
) -> Response {
    let key = format!("{}:{}", normalize_plugin_type(&plugin_id), instance_id);
    let data = state
        .store
        .get_user_preference("plugin_ui_config", &key)
        .await
        .ok()
        .flatten()
        .and_then(|r| serde_json::from_str::<Value>(&r.value_json).ok())
        .unwrap_or_else(|| json!({}));
    api_ok(json!({ "data": data, "config": data }))
}

async fn patch_instance_ui_config(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, instance_id)): Path<(String, String)>,
    Json(patch): Json<Value>,
) -> Response {
    if let Some(obj) = patch.as_object() {
        for k in obj.keys() {
            let norm = k.trim().to_ascii_lowercase();
            if matches!(
                norm.as_str(),
                "enabled" | "host_policy" | "permissions" | "category" | "type" | "id"
            ) {
                return api_err(
                    StatusCode::FORBIDDEN,
                    format!("插件 UI Bridge 禁止修改受保护字段 \"{k}\""),
                );
            }
        }
    }
    let key = format!("{}:{}", normalize_plugin_type(&plugin_id), instance_id);
    let mut current: BTreeMap<String, Value> = state
        .store
        .get_user_preference("plugin_ui_config", &key)
        .await
        .ok()
        .flatten()
        .and_then(|r| serde_json::from_str(&r.value_json).ok())
        .unwrap_or_default();
    if let Some(obj) = patch.as_object() {
        for (k, v) in obj {
            current.insert(k.clone(), v.clone());
        }
    }
    let val = serde_json::to_value(&current).unwrap_or_else(|_| json!({}));
    match state
        .store
        .put_user_preference("plugin_ui_config", &key, &val.to_string())
        .await
    {
        Ok(()) => api_ok(json!({ "saved": true, "data": val, "config": val })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::{Arc, Mutex};

    use axum::body::Body;
    use axum::http::{header, Request};
    use hexgate_db::Database;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpListener;
    use tower::ServiceExt;

    async fn test_app_and_token() -> (tempfile::TempDir, AppState, Router, String) {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::open_in_memory().await.unwrap();
        let state = AppState::initialize(dir.path().join("config.yaml"), db)
            .await
            .unwrap();
        let app = crate::routes::build_router(state.clone());
        let tok = crate::auth::issue_admin_token(&state.jwt_secret(), "admin").unwrap();
        (dir, state, app, tok)
    }

    async fn send_req(
        app: &Router,
        method: &str,
        uri: &str,
        token: Option<&str>,
        body: Option<Value>,
    ) -> (StatusCode, axum::http::HeaderMap, String) {
        let mut builder = Request::builder().method(method).uri(uri);
        if let Some(t) = token {
            builder = builder.header(header::AUTHORIZATION, format!("Bearer {t}"));
        }
        let req_body = if let Some(v) = body {
            builder = builder.header(header::CONTENT_TYPE, "application/json");
            Body::from(v.to_string())
        } else {
            Body::empty()
        };
        let resp = app
            .clone()
            .oneshot(builder.body(req_body).unwrap())
            .await
            .unwrap();
        let status = resp.status();
        let headers = resp.headers().clone();
        let bytes = axum::body::to_bytes(resp.into_body(), 2 * 1024 * 1024)
            .await
            .unwrap();
        let text = String::from_utf8_lossy(&bytes).into_owned();
        (status, headers, text)
    }

    async fn spawn_mock_http<F>(handler: F) -> (String, Arc<Mutex<Vec<(String, String, String)>>>)
    where
        F: Fn(&str, &str, &str) -> (u16, &'static str, String) + Send + Sync + 'static,
    {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let recorded = Arc::new(Mutex::new(Vec::<(String, String, String)>::new()));
        let rec_clone = recorded.clone();
        let h = Arc::new(handler);

        tokio::spawn(async move {
            while let Ok((mut socket, _)) = listener.accept().await {
                let h = h.clone();
                let rec = rec_clone.clone();
                tokio::spawn(async move {
                    let mut buf = Vec::with_capacity(4096);
                    let mut tmp = [0u8; 4096];
                    let header_end;
                    loop {
                        let n = match socket.read(&mut tmp).await {
                            Ok(0) | Err(_) => return,
                            Ok(n) => n,
                        };
                        buf.extend_from_slice(&tmp[..n]);
                        if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
                            header_end = pos + 4;
                            break;
                        }
                    }
                    let hdr = String::from_utf8_lossy(&buf[..header_end]).into_owned();
                    let mut lines = hdr.split("\r\n");
                    let first = lines.next().unwrap_or("");
                    let mut parts = first.split_whitespace();
                    let method = parts.next().unwrap_or("GET").to_owned();
                    let path = parts.next().unwrap_or("/").to_owned();
                    let mut content_len = 0usize;
                    for line in lines {
                        if let Some((k, v)) = line.split_once(':')
                            && k.trim().eq_ignore_ascii_case("content-length")
                        {
                            content_len = v.trim().parse().unwrap_or(0);
                        }
                    }
                    while buf.len() < header_end + content_len {
                        let n = match socket.read(&mut tmp).await {
                            Ok(0) | Err(_) => break,
                            Ok(n) => n,
                        };
                        buf.extend_from_slice(&tmp[..n]);
                    }
                    let body = String::from_utf8_lossy(
                        &buf[header_end..(header_end + content_len).min(buf.len())],
                    )
                    .into_owned();
                    rec.lock()
                        .unwrap()
                        .push((method.clone(), path.clone(), body.clone()));
                    let (status, ct, resp_body) = h(&method, &path, &body);
                    let reason = match status {
                        200 => "OK",
                        400 => "Bad Request",
                        404 => "Not Found",
                        _ => "Status",
                    };
                    let raw = format!(
                        "HTTP/1.1 {status} {reason}\r\nContent-Type: {ct}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                        resp_body.len()
                    );
                    let _ = socket.write_all(raw.as_bytes()).await;
                    let _ = socket.write_all(resp_body.as_bytes()).await;
                    let _ = socket.shutdown().await;
                });
            }
        });

        (format!("http://{addr}"), recorded)
    }

    #[tokio::test]
    async fn oauth_csrf_state_validation_real_token_exchange_and_config_persistence() {
        let (_dir, state, app, tok) = test_app_and_token().await;

        let (mock_base, recorded) = spawn_mock_http(|_method, path, body| {
            if path == "/oauth/access_token" {
                let parsed: Value = serde_json::from_str(body).unwrap_or(Value::Null);
                let code = parsed["code"].as_str().unwrap_or("");
                let verifier = parsed["code_verifier"].as_str().unwrap_or("");
                if code == "auth_code_xyz" && !verifier.is_empty() {
                    return (
                        200,
                        "application/json",
                        json!({
                            "access_token": "ali_access_live_999",
                            "refresh_token": "ali_refresh_live_888",
                            "expires_in": 7200
                        })
                        .to_string(),
                    );
                }
            }
            (400, "application/json", json!({"error": "invalid_grant"}).to_string())
        })
        .await;

        // Seed an Alipan plugin instance in config
        {
            let mut cfg = state.config.read().clone();
            let mut extra = BTreeMap::new();
            extra.insert("client_id".into(), serde_yaml_ng::Value::String("cid-ali".into()));
            extra.insert(
                "client_secret".into(),
                serde_yaml_ng::Value::String("sec-ali".into()),
            );
            cfg.plugins.instances.push(PluginInstanceConfig {
                id: "alipan-main".into(),
                name: "AliMain".into(),
                category: "storage".into(),
                plugin_type: "alipan".into(),
                enabled: true,
                base_url: mock_base.clone(),
                extra,
                ..Default::default()
            });
            state.persist_config(None, cfg).unwrap();
        }

        // 1. CSRF checks: missing state -> 400; unknown state -> 400
        let (st_missing, _, body_missing) = send_req(
            &app,
            "GET",
            "/api/plugins/alipan/oauth/callback?code=auth_code_xyz",
            None,
            None,
        )
        .await;
        assert_eq!(st_missing, StatusCode::BAD_REQUEST);
        assert!(body_missing.contains("state"));

        let (st_bad_state, _, _) = send_req(
            &app,
            "GET",
            "/api/plugins/alipan/oauth/callback?code=auth_code_xyz&state=forged_csrf_state",
            None,
            None,
        )
        .await;
        assert_eq!(st_bad_state, StatusCode::BAD_REQUEST);

        // 2. Start OAuth flow -> returns real authorize_url & stores PKCE pending state
        let (st_start, _, body_start) = send_req(
            &app,
            "POST",
            "/api/plugins/alipan/oauth/start",
            Some(&tok),
            Some(json!({
                "instance_id": "alipan-main",
                "redirect_uri": "http://127.0.0.1:2084/api/plugins/alipan/oauth/callback"
            })),
        )
        .await;
        assert_eq!(st_start, StatusCode::OK, "body={body_start}");
        let start_val: Value = serde_json::from_str(&body_start).unwrap();
        let oauth_state = start_val["state"].as_str().unwrap().to_owned();
        assert!(!oauth_state.is_empty());
        assert!(start_val["authorize_url"]
            .as_str()
            .unwrap()
            .contains("/oauth/authorize?"));
        assert!(state.plugin_oauth_states.contains_key(&oauth_state));

        // 3. Mismatched plugin path on callback -> rejected with 400 (state consumed safely)
        let (st_start2, _, body_start2) = send_req(
            &app,
            "POST",
            "/api/plugins/alipan/oauth/start",
            Some(&tok),
            Some(json!({ "instance_id": "alipan-main" })),
        )
        .await;
        assert_eq!(st_start2, StatusCode::OK);
        let state_for_mismatch = serde_json::from_str::<Value>(&body_start2).unwrap()["state"]
            .as_str()
            .unwrap()
            .to_owned();
        let (st_mis, _, _) = send_req(
            &app,
            "GET",
            &format!("/api/plugins/123pan/oauth/callback?code=auth_code_xyz&state={state_for_mismatch}"),
            None,
            None,
        )
        .await;
        assert_eq!(st_mis, StatusCode::BAD_REQUEST);

        // 4. Valid callback -> exchanges real code + PKCE verifier, persists tokens, renders postMessage HTML
        let (st_cb, hdr_cb, html_cb) = send_req(
            &app,
            "GET",
            &format!("/api/plugins/alipan/oauth/callback?code=auth_code_xyz&state={oauth_state}"),
            None,
            None,
        )
        .await;
        assert_eq!(st_cb, StatusCode::OK, "html={html_cb}");
        assert_eq!(hdr_cb.get(CACHE_CONTROL).unwrap(), "no-store");
        assert!(html_cb.contains("hexgate:oauth_callback"));
        assert!(html_cb.contains("window.close()"));

        // Verify mock token endpoint received PKCE code_verifier & client_secret
        {
            let reqs = recorded.lock().unwrap();
            assert_eq!(reqs.len(), 1);
            assert_eq!(reqs[0].1, "/oauth/access_token");
            let sent_json: Value = serde_json::from_str(&reqs[0].2).unwrap();
            assert_eq!(sent_json["client_id"], "cid-ali");
            assert_eq!(sent_json["client_secret"], "sec-ali");
            assert_eq!(sent_json["code"], "auth_code_xyz");
            assert!(!sent_json["code_verifier"].as_str().unwrap_or("").is_empty());
        }

        // Verify config.yaml & runtime state persisted the exchanged tokens
        let updated_cfg = state.config.read().clone();
        let inst = updated_cfg
            .plugins
            .instances
            .iter()
            .find(|i| i.id == "alipan-main")
            .unwrap();
        assert_eq!(inst.token, "ali_access_live_999");
        assert_eq!(extra_str(inst, "access_token"), "ali_access_live_999");
        assert_eq!(extra_str(inst, "refresh_token"), "ali_refresh_live_888");
        assert!(extra_u64(inst, "expires_at", 0) > 0);
        let disk_yaml = std::fs::read_to_string(&state.config_path).unwrap();
        assert!(disk_yaml.contains("ali_refresh_live_888"));

        // 5. Replaying the same state must fail with 400 (single-use CSRF token!)
        let (st_replay, _, _) = send_req(
            &app,
            "GET",
            &format!("/api/plugins/alipan/oauth/callback?code=auth_code_xyz&state={oauth_state}"),
            None,
            None,
        )
        .await;
        assert_eq!(st_replay, StatusCode::BAD_REQUEST);
    }

    #[tokio::test]
    async fn sandbox_ui_assets_serve_real_content_mimes_tickets_and_reject_traversal() {
        let (_dir, _state, app, tok) = test_app_and_token().await;

        // 1. Issue one-time UI ticket for dian115
        let (st_tk, _, body_tk) = send_req(
            &app,
            "POST",
            "/api/plugins/dian115/ui-ticket",
            Some(&tok),
            Some(json!({ "instance_id": "d115-1" })),
        )
        .await;
        assert_eq!(st_tk, StatusCode::OK, "body={body_tk}");
        let tk_val: Value = serde_json::from_str(&body_tk).unwrap();
        let ticket = tk_val["ticket"].as_str().unwrap().to_owned();
        let entry_url = tk_val["entry_url"].as_str().unwrap().to_owned();
        assert!(entry_url.starts_with("/api/plugins/dian115/ui-assets/index.html?ticket="));

        // 2. First load with ticket succeeds with HTML MIME & sandbox CSP headers
        let (st_html, hdr_html, html_body) = send_req(&app, "GET", &entry_url, None, None).await;
        assert_eq!(st_html, StatusCode::OK);
        assert!(hdr_html
            .get(CONTENT_TYPE)
            .unwrap()
            .to_str()
            .unwrap()
            .starts_with("text/html"));
        assert!(hdr_html
            .get(CONTENT_SECURITY_POLICY)
            .unwrap()
            .to_str()
            .unwrap()
            .contains("connect-src 'none'"));
        assert_eq!(hdr_html.get(X_CONTENT_TYPE_OPTIONS).unwrap(), "nosniff");
        assert!(html_body.contains("颠影"));

        // Reusing the same single-use ticket MUST be rejected with 401
        let (st_reuse, _, _) = send_req(&app, "GET", &entry_url, None, None).await;
        assert_eq!(st_reuse, StatusCode::UNAUTHORIZED);

        // 3. Static JS, CSS, SVG and /third-party-tools/plugin/* route return 200 with exact MIME types
        let (st_js, hdr_js, js_body) = send_req(
            &app,
            "GET",
            "/api/plugins/dian115/ui-assets/app.js",
            None,
            None,
        )
        .await;
        assert_eq!(st_js, StatusCode::OK);
        assert!(hdr_js
            .get(CONTENT_TYPE)
            .unwrap()
            .to_str()
            .unwrap()
            .starts_with("application/javascript"));
        assert!(js_body.contains("hexgate-plugin-bridge"));

        let (st_css, hdr_css, _) = send_req(
            &app,
            "GET",
            "/api/plugins/dian115/ui-assets/style.css",
            None,
            None,
        )
        .await;
        assert_eq!(st_css, StatusCode::OK);
        assert!(hdr_css
            .get(CONTENT_TYPE)
            .unwrap()
            .to_str()
            .unwrap()
            .starts_with("text/css"));

        let (st_svg, hdr_svg, _) = send_req(
            &app,
            "GET",
            "/third-party-tools/plugin/115/icon.svg",
            None,
            None,
        )
        .await;
        assert_eq!(st_svg, StatusCode::OK);
        assert_eq!(hdr_svg.get(CONTENT_TYPE).unwrap(), "image/svg+xml");

        let (st_gen, _, gen_html) = send_req(
            &app,
            "GET",
            "/third-party-tools/plugin/alipan/index.html",
            None,
            None,
        )
        .await;
        assert_eq!(st_gen, StatusCode::OK);
        assert!(gen_html.contains("阿里云盘"));

        // 4. Path traversal attempts MUST be rejected with 400 Bad Request
        for bad_uri in [
            "/api/plugins/dian115/ui-assets/..%2F..%2Fetc%2Fpasswd",
            "/api/plugins/dian115/ui-assets/sub/../../secret.txt",
            "/third-party-tools/plugin/dian115/%2e%2e/config.yaml",
            "/api/plugins/dian115/ui-assets/index.html%00.png",
        ] {
            let (st_bad, _, _) = send_req(&app, "GET", bad_uri, None, None).await;
            assert!(
                st_bad == StatusCode::BAD_REQUEST || st_bad == StatusCode::FORBIDDEN,
                "expected 400/403 for traversal URI {bad_uri}, got {st_bad}"
            );
        }
        let _ = ticket;
    }

    #[tokio::test]
    async fn packages_readiness_and_action_parity_for_tg_pt_115_and_dian115() {
        let (_dir, state, app, tok) = test_app_and_token().await;

        // 1. Plugin packages readiness: all built-in plugins ready & running with builtin_static host
        let (st_pkg, _, body_pkg) = send_req(&app, "GET", "/api/plugins/packages", Some(&tok), None).await;
        assert_eq!(st_pkg, StatusCode::OK);
        let pkg_json: Value = serde_json::from_str(&body_pkg).unwrap();
        assert_eq!(pkg_json["host"]["mode"], "builtin_static");
        let pkgs = pkg_json["packages"].as_array().unwrap();
        assert!(pkgs.len() >= 14, "expected >= 14 builtin packages, got {}", pkgs.len());
        for p in pkgs {
            assert_eq!(p["host"], "builtin_static");
            assert_eq!(p["running"], true);
            assert_eq!(p["ready"], true);
            assert_eq!(p["installed"], true);
            assert!(!p["version"].as_str().unwrap_or("").is_empty());
            assert!(!p["category"].as_str().unwrap_or("").is_empty());
            assert!(p["manifest"].is_object());
        }

        // 2. 115 coplay_* actions wired to state.pool115
        let (st_cp, _, body_cp) = send_req(
            &app,
            "POST",
            "/api/plugins/115/actions/coplay_status",
            Some(&tok),
            Some(json!({})),
        )
        .await;
        assert_eq!(st_cp, StatusCode::OK, "body={body_cp}");
        let cp_val: Value = serde_json::from_str(&body_cp).unwrap();
        assert_eq!(cp_val["ok"], true);
        assert!(cp_val["data"]["active_sessions"].is_u64());

        let (st_cl, _, body_cl) = send_req(
            &app,
            "POST",
            "/api/plugins/115/actions/coplay_cleanup",
            Some(&tok),
            Some(json!({})),
        )
        .await;
        assert_eq!(st_cl, StatusCode::OK, "body={body_cl}");
        assert_eq!(serde_json::from_str::<Value>(&body_cl).unwrap()["ok"], true);

        let (st_rs, _, body_rs) = send_req(
            &app,
            "POST",
            "/api/plugins/115/actions/coplay_reset",
            Some(&tok),
            Some(json!({})),
        )
        .await;
        assert_eq!(st_rs, StatusCode::OK, "body={body_rs}");
        assert_eq!(
            serde_json::from_str::<Value>(&body_rs).unwrap()["data"]["reset"],
            true
        );

        // 3. TG all 7+ FTS5 actions wired to TgChannelSource::execute_action + mounted state.tg_history
        let (tg_mock, _) = spawn_mock_http(|_m, path, _b| {
            if path.contains("demochan") {
                let html = r#"<html><body>
                <div class="tgme_widget_message_wrap">
                  <div class="tgme_widget_message" data-post="demochan/101">
                    <div class="tgme_widget_message_text">片名：流浪地球 4K HDR<br/>https://115cdn.com/s/sw99999?password=abcd</div>
                    <time datetime="2026-12-20T08:00:00+00:00"></time>
                  </div>
                </div>
                </body></html>"#;
                (200, "text/html; charset=utf-8", html.to_owned())
            } else {
                (404, "text/plain", "not found".into())
            }
        })
        .await;

        // 4. PT discover_rss + discover_passkey alias wired to PtSource::execute_action
        let (pt_mock, _) = spawn_mock_http(|_m, path, _b| {
            if path.contains("usercp.php") {
                let html = r#"<html><body>Passkey: 0123456789abcdef0123456789abcdef</body></html>"#;
                (200, "text/html; charset=utf-8", html.to_owned())
            } else {
                (200, "text/html; charset=utf-8", "<html>ok</html>".into())
            }
        })
        .await;

        // Seed TG, PT, and Dian115 instances
        {
            let mut cfg = state.config.read().clone();
            let mut tg_extra = BTreeMap::new();
            tg_extra.insert(
                "channels".into(),
                serde_yaml_ng::Value::String("demochan".into()),
            );
            cfg.plugins.instances.push(PluginInstanceConfig {
                id: "tg-main".into(),
                name: "TGMain".into(),
                category: "source".into(),
                plugin_type: "tg".into(),
                enabled: true,
                base_url: tg_mock.clone(),
                extra: tg_extra,
                ..Default::default()
            });

            let mut pt_extra = BTreeMap::new();
            pt_extra.insert(
                "site_id".into(),
                serde_yaml_ng::Value::String("hdsky".into()),
            );
            pt_extra.insert(
                "driver".into(),
                serde_yaml_ng::Value::String("nexusphp".into()),
            );
            cfg.plugins.instances.push(PluginInstanceConfig {
                id: "pt-main".into(),
                name: "PTMain".into(),
                category: "source".into(),
                plugin_type: "pt".into(),
                enabled: true,
                base_url: pt_mock.clone(),
                token: "c_secure_uid=123; c_secure_pass=abc".into(),
                extra: pt_extra,
                ..Default::default()
            });

            let mut d115_extra = BTreeMap::new();
            d115_extra.insert(
                "accounts".into(),
                serde_yaml_ng::Value::String("u1@example.com|pass1|portal_token=tok1\nu2@example.com|pass2|portal_token=tok2".into()),
            );
            cfg.plugins.instances.push(PluginInstanceConfig {
                id: "dian115-main".into(),
                name: "Dian115".into(),
                category: "source".into(),
                plugin_type: "dian115".into(),
                enabled: true,
                extra: d115_extra,
                ..Default::default()
            });

            state.persist_config(None, cfg).unwrap();
        }

        // Verify Dian115 multi-account parsing from canonical `accounts` field & manifest schema/actions
        let d115_manifest = find_builtin_manifest("dian115").unwrap();
        let d115_fields = d115_manifest["config_schema"]["fields"].as_array().unwrap();
        assert!(d115_fields.iter().any(|f| f["key"] == "accounts"));
        let d115_actions = d115_manifest["actions"].as_array().unwrap();
        for expected_act in ["daily_signin", "account_status", "unlock_resource"] {
            assert!(
                d115_actions.iter().any(|a| a["id"] == expected_act),
                "dian115 manifest missing action {expected_act}"
            );
        }
        let d115_inst = state
            .config
            .read()
            .plugins
            .instances
            .iter()
            .find(|i| i.id == "dian115-main")
            .unwrap()
            .clone();
        let d115_src = build_dian115_source(&state, &d115_inst).unwrap();
        assert_eq!(d115_src.account_count(), 2);

        // Exercise all 7+ TG actions end-to-end against mounted FTS5 state.tg_history!
        let (st_sync, _, body_sync) = send_req(
            &app,
            "POST",
            "/api/plugins/tg/instances/tg-main/actions/sync_latest",
            Some(&tok),
            Some(json!({ "max_pages": 1 })),
        )
        .await;
        assert_eq!(st_sync, StatusCode::OK, "sync_latest body={body_sync}");

        let (st_sh, _, body_sh) = send_req(
            &app,
            "POST",
            "/api/plugins/tg/instances/tg-main/actions/search_history",
            Some(&tok),
            Some(json!({ "query": "流浪地球" })),
        )
        .await;
        assert_eq!(st_sh, StatusCode::OK, "search_history body={body_sh}");
        let sh_val: Value = serde_json::from_str(&body_sh).unwrap();
        assert!(sh_val["data"]["count"].as_u64().unwrap_or(0) >= 1);

        for act in [
            "history_status",
            "index_stats",
            "rebuild_fts",
            "list_channels",
            "status",
            "realtime_status",
            "stop_backfill",
            "clear_history",
        ] {
            let (st_a, _, body_a) = send_req(
                &app,
                "POST",
                &format!("/api/plugins/tg/instances/tg-main/actions/{act}"),
                Some(&tok),
                Some(json!({})),
            )
            .await;
            assert_eq!(st_a, StatusCode::OK, "TG action {act} failed: {body_a}");
            assert_eq!(
                serde_json::from_str::<Value>(&body_a).unwrap()["ok"],
                true,
                "TG action {act} not ok: {body_a}"
            );
        }

        // Exercise PT discover_rss + discover_passkey alias + list_site_catalog
        let (st_cat, _, body_cat) = send_req(
            &app,
            "POST",
            "/api/plugins/pt/actions/list_site_catalog",
            Some(&tok),
            Some(json!({})),
        )
        .await;
        assert_eq!(st_cat, StatusCode::OK, "body={body_cat}");
        assert!(
            serde_json::from_str::<Value>(&body_cat).unwrap()["data"]["total"]
                .as_u64()
                .unwrap_or(0)
                >= 20
        );

        let (st_rss, _, body_rss) = send_req(
            &app,
            "POST",
            "/api/plugins/pt/instances/pt-main/actions/discover_rss",
            Some(&tok),
            Some(json!({ "force": true })),
        )
        .await;
        assert_eq!(st_rss, StatusCode::OK, "discover_rss body={body_rss}");
        let rss_val: Value = serde_json::from_str(&body_rss).unwrap();
        assert_eq!(rss_val["ok"], true);
        assert_eq!(rss_val["data"]["passkey"], "0123456789abcdef0123456789abcdef");
        assert!(rss_val["data"]["effective_rss_url"]
            .as_str()
            .unwrap()
            .contains("0123456789abcdef0123456789abcdef"));

        let (st_pk, _, body_pk) = send_req(
            &app,
            "POST",
            "/api/plugins/pt/instances/pt-main/actions/discover_passkey",
            Some(&tok),
            Some(json!({ "force": true })),
        )
        .await;
        assert_eq!(st_pk, StatusCode::OK, "discover_passkey body={body_pk}");
        assert_eq!(
            serde_json::from_str::<Value>(&body_pk).unwrap()["data"]["found"],
            true
        );
    }
}
