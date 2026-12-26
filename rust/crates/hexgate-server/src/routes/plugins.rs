//! Plugin catalog, dynamic form options, instance CRUD, live connectivity testing,
//! universal auth/OAuth/QR flows (115 Cookie QR, Open115 PKCE QR, Guangya Device Code,
//! Cloud189 PC QR, Alipan OAuth QR), instance actions (including all 11 Dian115 actions),
//! diagnostics, and static-embedded packages & UI-bridge compatibility endpoints.

use std::collections::BTreeMap;
use std::sync::LazyLock;
use std::time::Instant;

use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::{Html, IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::config::PluginInstanceConfig;
use hexgate_core::StorageDriver;
use hexgate_drivers::cloud189::DEFAULT_CLOUD189_AUTH_URL;
use hexgate_drivers::{
    AlipanConfig, AlipanDriver, AlipanQrPoll, AlipanQrSession, Cloud189Config, Cloud189DriveType,
    Cloud189Driver, Cloud189QrPoll, Cloud189QrSession, GuangyaConfig, GuangyaDeviceAuthPoll,
    GuangyaDeviceCode, GuangyaDriver, LocalFsDriver, OpenListConfig, OpenListDriver, Pan123Config,
    Pan123Driver, WebDavConfig, WebDavDriver,
};
use hexgate_p115::{OpenDeviceCodeSession, Pan115Client};
use hexgate_sources::downloaders::DownloaderClient;
use hexgate_sources::ptcatalog;
use hexgate_sources::{
    AnimeRssConfig, AnimeRssSource, AnimeSite, Dian115Config, Dian115Source, PanSouConfig,
    PanSouSource, PtSource, PtSourceConfig, QBittorrentClient, ResourceSource, TgChannelConfig,
    TgChannelSource, TransmissionClient,
};
use serde::Deserialize;
use serde_json::{json, Value};
use uuid::Uuid;

use crate::auth::AdminAuth;
use crate::routes::{api_err, api_ok};
use crate::state::AppState;

// =============================================================================
// In-Memory Auth / OAuth Session Registries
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

static GUANGYA_AUTH_SESSIONS: LazyLock<DashMap<String, GuangyaAuthEntry>> =
    LazyLock::new(DashMap::new);
static CLOUD189_AUTH_SESSIONS: LazyLock<DashMap<String, Cloud189AuthEntry>> =
    LazyLock::new(DashMap::new);
static ALIPAN_AUTH_SESSIONS: LazyLock<DashMap<String, AlipanAuthEntry>> =
    LazyLock::new(DashMap::new);
static OPEN115_AUTH_SESSIONS: LazyLock<DashMap<String, Open115AuthEntry>> =
    LazyLock::new(DashMap::new);
static OAUTH_CALLBACK_RESULTS: LazyLock<DashMap<String, Value>> = LazyLock::new(DashMap::new);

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
        // OAuth redirect callback pages
        .route("/api/plugins/oauth/callback", get(oauth_callback_generic))
        .route("/api/plugins/{id}/oauth/callback", get(oauth_callback_typed))
        .route(
            "/api/plugins/{id}/oauth/callback/{session_id}",
            get(oauth_callback_with_session),
        )
        // Plugin & instance action dispatch (incl. 115 cookie_qrcode_result & all 11 Dian115 actions)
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
        // Static-embedded packages & UI-bridge compat endpoints (zero 404s)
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
        .route("/api/plugins/{id}/ui-assets/{*filepath}", get(serve_ui_asset_compat))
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

fn builtin_plugin_catalog() -> Vec<Value> {
    let ver = env!("CARGO_PKG_VERSION");
    vec![
        // ---- Storage Drivers (115 + 6 Cloud Drivers + Local) ----
        json!({
            "id": "115",
            "aliases": ["p115"],
            "name": "115 网盘",
            "category": "storage",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "115 网盘 Cookie / 开放平台双通道驱动（302 直链、秒传、转存、离线下载）",
            "capabilities": ["list", "resolve_download", "rapid_upload", "share_transfer", "offline", "strm"],
            "auth_flows": [
                { "id": "cookie_qrcode", "label": "115 App 扫码获取 Cookie", "kind": "qrcode" },
                { "id": "open_qrcode", "label": "115 开放平台 PKCE 扫码授权", "kind": "qrcode" }
            ],
            "actions": ["cookie_qrcode_result"],
            "fields": [
                { "key": "token", "label": "Cookie", "type": "password", "secret": true },
                { "key": "root_path", "label": "根目录", "type": "text", "default": "/" },
                { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "redirect", "options": ["auto", "redirect", "proxy"] }
            ]
        }),
        json!({
            "id": "webdav",
            "aliases": [],
            "name": "WebDAV",
            "category": "storage",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "标准 WebDAV 存储驱动（Basic/Digest/Bearer，支持流式代理与 302）",
            "capabilities": ["list", "resolve_download", "upload", "mkdir", "delete", "rename", "strm"],
            "auth_flows": [],
            "actions": ["space_info", "list_root"],
            "fields": [
                { "key": "base_url", "label": "WebDAV 地址", "type": "url", "required": true },
                { "key": "username", "label": "用户名", "type": "text" },
                { "key": "password", "label": "密码", "type": "password", "secret": true },
                { "key": "token", "label": "Bearer Token", "type": "password", "secret": true },
                { "key": "root_path", "label": "根路径", "type": "text", "default": "/" },
                { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "proxy", "options": ["auto", "redirect", "proxy"] },
                { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
            ]
        }),
        json!({
            "id": "openlist",
            "aliases": ["alist"],
            "name": "OpenList / AList",
            "category": "storage",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "OpenList / AList v3 存储驱动（JWT 鉴权、302 直链重定向、文件管理）",
            "capabilities": ["list", "resolve_download", "upload", "mkdir", "delete", "rename", "strm"],
            "auth_flows": [],
            "actions": ["space_info", "list_root"],
            "fields": [
                { "key": "base_url", "label": "OpenList 地址", "type": "url", "required": true },
                { "key": "username", "label": "用户名", "type": "text" },
                { "key": "password", "label": "密码", "type": "password", "secret": true },
                { "key": "token", "label": "永久 Token", "type": "password", "secret": true },
                { "key": "root_path", "label": "根路径", "type": "text", "default": "/" },
                { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "redirect", "options": ["auto", "redirect", "proxy"] }
            ]
        }),
        json!({
            "id": "alipan",
            "aliases": ["aliyun"],
            "name": "阿里云盘 OpenAPI",
            "category": "storage",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "阿里云盘官方 OpenAPI 驱动（资源库/备份盘、自建 OAuth 扫码、秒传与 302 直链）",
            "capabilities": ["list", "resolve_download", "upload", "rapid_upload", "mkdir", "delete", "rename", "strm"],
            "auth_flows": [
                { "id": "qrcode", "label": "阿里云盘 OAuth 扫码授权", "kind": "qrcode" }
            ],
            "actions": ["account_info", "space_info"],
            "fields": [
                { "key": "token", "label": "Access Token", "type": "password", "secret": true },
                { "key": "extra.refresh_token", "label": "Refresh Token", "type": "password", "secret": true },
                { "key": "extra.drive_type", "label": "网盘类型", "type": "select", "default": "resource", "options": ["resource", "backup"] },
                { "key": "extra.client_id", "label": "自建 Client ID", "type": "text" },
                { "key": "extra.client_secret", "label": "自建 Client Secret", "type": "password", "secret": true },
                { "key": "extra.use_online_api", "label": "使用在线刷新接口", "type": "boolean", "default": true },
                { "key": "extra.remove_way", "label": "删除方式", "type": "select", "default": "trash", "options": ["trash", "delete"] },
                { "key": "root_path", "label": "根目录", "type": "text", "default": "/" }
            ]
        }),
        json!({
            "id": "123pan",
            "aliases": ["pan123"],
            "name": "123 云盘 OpenAPI",
            "category": "storage",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "123 云盘官方 OpenAPI 驱动（Client Credentials、直链/302 播放、离线下载）",
            "capabilities": ["list", "resolve_download", "upload", "mkdir", "delete", "rename", "offline", "strm"],
            "auth_flows": [],
            "actions": ["account_info", "space_info"],
            "fields": [
                { "key": "extra.client_id", "label": "Client ID", "type": "text", "required": true },
                { "key": "extra.client_secret", "label": "Client Secret", "type": "password", "secret": true, "required": true },
                { "key": "token", "label": "Access Token（自动缓存）", "type": "password", "secret": true },
                { "key": "extra.use_direct_link", "label": "启用直链域名", "type": "boolean", "default": false },
                { "key": "root_path", "label": "根目录", "type": "text", "default": "/" }
            ]
        }),
        json!({
            "id": "cloud189",
            "aliases": ["189"],
            "name": "天翼云盘",
            "category": "storage",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "天翼云盘 PC 扫码驱动（个人盘 / 家庭云、HMAC 签名直链与文件管理）",
            "capabilities": ["list", "resolve_download", "upload", "mkdir", "delete", "rename", "strm"],
            "auth_flows": [
                { "id": "qrcode", "label": "天翼云盘 PC 端扫码登录", "kind": "qrcode" }
            ],
            "actions": ["account_info", "space_info"],
            "fields": [
                { "key": "token", "label": "Access Token / Cookie", "type": "password", "secret": true },
                { "key": "extra.refresh_token", "label": "Refresh Token", "type": "password", "secret": true },
                { "key": "extra.drive_type", "label": "云盘空间", "type": "select", "default": "personal", "options": ["personal", "family"] },
                { "key": "extra.family_id", "label": "家庭云 ID", "type": "text" },
                { "key": "root_path", "label": "根目录", "type": "text", "default": "/" }
            ]
        }),
        json!({
            "id": "guangyapan",
            "aliases": ["guangya"],
            "name": "光鸭云盘",
            "category": "storage",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "光鸭云盘（GuangyaPan）OAuth 设备码驱动（302 直链、秒传、云端收藏离线任务）",
            "capabilities": ["list", "resolve_download", "upload", "rapid_upload", "mkdir", "delete", "rename", "offline", "strm"],
            "auth_flows": [
                { "id": "device_code", "label": "光鸭云盘设备码扫码授权", "kind": "device_code" }
            ],
            "actions": ["account_info", "space_info", "list_offline_tasks"],
            "fields": [
                { "key": "token", "label": "Access Token", "type": "password", "secret": true },
                { "key": "extra.refresh_token", "label": "Refresh Token", "type": "password", "secret": true },
                { "key": "extra.device_id", "label": "Device ID", "type": "text" },
                { "key": "root_path", "label": "根目录", "type": "text", "default": "/" },
                { "key": "stream_mode", "label": "播放模式", "type": "select", "default": "redirect", "options": ["auto", "redirect", "proxy"] }
            ]
        }),
        json!({
            "id": "local",
            "aliases": ["localfs"],
            "name": "本地文件系统",
            "category": "storage",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "挂载本机或外接硬盘目录作为存储源",
            "capabilities": ["list", "resolve_download", "upload", "mkdir", "delete", "rename"],
            "auth_flows": [],
            "actions": ["space_info", "list_root"],
            "fields": [
                { "key": "base_url", "label": "本地目录路径", "type": "text", "required": true }
            ]
        }),
        // ---- Resource Sources (5 Built-in Sources) ----
        json!({
            "id": "pansou",
            "aliases": [],
            "name": "PanSou 网盘聚合搜索",
            "category": "source",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "PanSou 聚合网盘搜索源（支持 115 / 夸克 / 阿里 / 天翼等云盘筛选与被动 Feed）",
            "capabilities": ["search", "feed", "diagnose"],
            "auth_flows": [],
            "actions": ["diagnose"],
            "fields": [
                { "key": "base_url", "label": "PanSou 服务地址", "type": "url", "required": true },
                { "key": "token", "label": "API Token", "type": "password", "secret": true },
                { "key": "extra.cloud_types", "label": "网盘类型过滤", "type": "tags", "default": ["115"] },
                { "key": "extra.feed_keywords", "label": "轮询关键词", "type": "tags" }
            ]
        }),
        json!({
            "id": "dian115",
            "aliases": ["nullbr"],
            "name": "点115 / MADREEL",
            "category": "source",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "点115 / MADREEL 协议源（多账号池、Turnstile、积分预算护栏、大包/公开合集与 11 项标准动作）",
            "capabilities": ["search", "feed", "diagnose", "actions"],
            "auth_flows": [],
            "actions": [
                "checkin", "account_info", "entitlements",
                "list_big_packages", "big_package_detail",
                "list_collections", "collection_detail",
                "unlock_share", "relogin", "test_turnstile", "clear_unlock_cache"
            ],
            "fields": [
                { "key": "base_url", "label": "站点地址", "type": "url", "default": "https://m.dian115.com" },
                { "key": "username", "label": "账号邮箱", "type": "text" },
                { "key": "password", "label": "账号密码", "type": "password", "secret": true },
                { "key": "token", "label": "Portal Token / API Key", "type": "password", "secret": true },
                { "key": "extra.accounts_text", "label": "多账号池（每行 email:password）", "type": "textarea", "secret": true },
                { "key": "extra.auto_unlock_paid", "label": "允许自动积分解锁", "type": "boolean", "default": false },
                { "key": "extra.daily_point_budget", "label": "每日积分上限", "type": "number", "default": 30 },
                { "key": "extra.signin_mode", "label": "签到模式", "type": "select", "default": "auto", "options": ["auto", "normal", "lucky"] }
            ]
        }),
        json!({
            "id": "tg",
            "aliases": ["telegram"],
            "name": "Telegram 公开频道",
            "category": "source",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "Telegram 公开频道网页抓取与全文检索（内置资源频道预设与历史增量索引）",
            "capabilities": ["search", "feed", "diagnose"],
            "auth_flows": [],
            "actions": ["diagnose"],
            "fields": [
                { "key": "extra.channels", "label": "频道用户名列表", "type": "tags" },
                { "key": "extra.channel_preset", "label": "内置预设", "type": "text" },
                { "key": "extra.cloud_types", "label": "目标网盘类型", "type": "tags" },
                { "key": "extra.search_pages", "label": "搜索页数", "type": "number", "default": 2 }
            ]
        }),
        json!({
            "id": "anime",
            "aliases": ["rss", "mikan", "nyaa", "dmhy"],
            "name": "番剧 RSS（Mikan / Nyaa / DMHY）",
            "category": "source",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "蜜柑计划 / Nyaa / 动漫花园番剧 RSS 订阅与磁力检索",
            "capabilities": ["search", "feed", "diagnose"],
            "auth_flows": [],
            "actions": ["diagnose"],
            "fields": [
                { "key": "extra.site", "label": "站点类型", "type": "select", "default": "mikan", "options": ["mikan", "nyaa", "dmhy"] },
                { "key": "base_url", "label": "镜像地址", "type": "url" },
                { "key": "extra.custom_rss_url", "label": "自定义 RSS 地址", "type": "url" },
                { "key": "extra.subgroups", "label": "优先字幕组", "type": "tags" },
                { "key": "extra.exclude_keywords", "label": "排除关键词", "type": "tags" }
            ]
        }),
        json!({
            "id": "pt",
            "aliases": ["torznab"],
            "name": "PT / Torznab 索引器",
            "category": "source",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "内置 28 个中文 PT 站点 + NexusPHP / M-Team API / Torznab / 自定义适配包",
            "capabilities": ["search", "feed", "diagnose", "keepalive", "checkin"],
            "auth_flows": [],
            "actions": ["keepalive", "checkin", "discover_passkey", "diagnose"],
            "fields": [
                { "key": "extra.site_id", "label": "内置站点预设", "type": "select", "options_source": "pt_sites" },
                { "key": "base_url", "label": "站点地址", "type": "url" },
                { "key": "token", "label": "Cookie / API Key", "type": "password", "secret": true },
                { "key": "extra.passkey", "label": "Passkey", "type": "password", "secret": true },
                { "key": "extra.rss_url", "label": "RSS 订阅地址", "type": "url" },
                { "key": "extra.user_agent", "label": "自定义 User-Agent", "type": "text" }
            ]
        }),
        // ---- Downloaders (2 Built-in Downloaders) ----
        json!({
            "id": "qbittorrent",
            "aliases": ["qb"],
            "name": "qBittorrent",
            "category": "downloader",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "qBittorrent WebUI v2 全功能客户端（限速、种子上传、三层路径探测、Tracker 与队列管理）",
            "capabilities": ["tasks", "limits", "add_torrent", "detect_path", "free_space", "trackers"],
            "auth_flows": [],
            "actions": ["status", "free_space", "get_limits"],
            "fields": [
                { "key": "base_url", "label": "WebUI 地址", "type": "url", "required": true },
                { "key": "username", "label": "用户名", "type": "text" },
                { "key": "password", "label": "密码", "type": "password", "secret": true },
                { "key": "extra.default_save_path", "label": "默认下载目录", "type": "text" },
                { "key": "extra.default_category", "label": "默认分类", "type": "text" },
                { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
            ]
        }),
        json!({
            "id": "transmission",
            "aliases": ["tr"],
            "name": "Transmission",
            "category": "downloader",
            "version": ver,
            "builtin": true,
            "embedded": true,
            "description": "Transmission JSON-RPC 客户端（全任务控制、限速、种子上传与路径自动探测）",
            "capabilities": ["tasks", "limits", "add_torrent", "detect_path", "free_space", "trackers"],
            "auth_flows": [],
            "actions": ["status", "free_space", "get_limits"],
            "fields": [
                { "key": "base_url", "label": "RPC 地址", "type": "url", "required": true },
                { "key": "username", "label": "用户名", "type": "text" },
                { "key": "password", "label": "密码", "type": "password", "secret": true },
                { "key": "extra.default_save_path", "label": "默认下载目录", "type": "text" },
                { "key": "insecure_tls", "label": "跳过 TLS 证书校验", "type": "boolean", "default": false }
            ]
        }),
    ]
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
    let catalog: Vec<Value> = builtin_plugin_catalog()
        .into_iter()
        .filter(|p| {
            !use_filter
                || p.get("category")
                    .and_then(Value::as_str)
                    .is_some_and(|c| c == filter_cat)
        })
        .collect();
    let instances: Vec<PluginInstanceConfig> = masked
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

    Json(json!({
        "plugins": catalog,
        "catalog": catalog,
        "instances": instances,
        "registered_drivers": state.drivers.list(),
        "registered_sources": state.sources.iter().map(|e| e.key().clone()).collect::<Vec<_>>(),
        "registered_downloaders": state.downloaders.iter().map(|e| e.key().clone()).collect::<Vec<_>>(),
        "data": {
            "plugins": catalog,
            "instances": instances,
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

    let mut next = state.config.read().clone();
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
    match state.persist_config(None, next) {
        Ok(rev) => api_ok(json!({
            "saved": true,
            "revision": rev,
            "id": created_id,
            "instance": masked_inst,
            "data": masked_inst,
        })),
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
    *slot = inst;
    // Preserve masked passwords/tokens/extra secrets from existing config
    next.merge_secrets_from(&existing);

    let masked_inst = next
        .masked_for_api()
        .plugins
        .instances
        .into_iter()
        .find(|i| i.id == instance_id);
    match state.persist_config(None, next) {
        Ok(rev) => api_ok(json!({
            "updated": true,
            "revision": rev,
            "id": instance_id,
            "instance": masked_inst,
            "data": masked_inst,
        })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn delete_plugin_instance(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((_plugin_id, instance_id)): Path<(String, String)>,
) -> Response {
    let mut next = state.config.read().clone();
    let before = next.plugins.instances.len();
    next.plugins.instances.retain(|i| i.id != instance_id);
    if next.plugins.instances.len() == before {
        return api_err(
            StatusCode::NOT_FOUND,
            format!("plugin instance not found: {instance_id}"),
        );
    }
    match state.persist_config(None, next) {
        Ok(rev) => api_ok(json!({ "deleted": 1, "id": instance_id, "revision": rev })),
        Err(e) => api_err(StatusCode::INTERNAL_SERVER_ERROR, e.to_string()),
    }
}

async fn get_plugin_secret_status(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, key)): Path<(String, String)>,
) -> Response {
    let norm = normalize_plugin_type(&plugin_id);
    let cfg = state.config.read();
    let configured = cfg.plugins.instances.iter().any(|i| {
        (normalize_plugin_type(&i.plugin_type) == norm || i.id == plugin_id)
            && match key.as_str() {
                "token" => !i.token.trim().is_empty(),
                "password" => !i.password.trim().is_empty(),
                other => i
                    .extra
                    .get(other)
                    .and_then(|v| v.as_str())
                    .is_some_and(|s| !s.trim().is_empty()),
            }
    });
    api_ok(json!({
        "plugin_id": norm,
        "key": key,
        "configured": configured,
        "masked": if configured { "********" } else { "" },
    }))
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

fn effective_root_path(inst: &PluginInstanceConfig) -> String {
    if !inst.root_path.trim().is_empty() {
        inst.root_path.trim().to_owned()
    } else {
        let e = extra_str(inst, "root_path");
        if e.is_empty() { "/".into() } else { e }
    }
}

fn build_alipan_cfg(state: &AppState, inst: &PluginInstanceConfig) -> AlipanConfig {
    let state_dir = state.data_dir().join("plugins").join("state");
    let mut cfg = AlipanConfig {
        id: inst.id.clone(),
        name: inst.name.clone(),
        drive_id: extra_str(inst, "drive_id"),
        drive_type: {
            let dt = extra_str(inst, "drive_type");
            if dt.is_empty() { "resource".into() } else { dt }
        },
        root_path: effective_root_path(inst),
        root_folder_id: extra_str(inst, "root_folder_id"),
        access_token: inst.token.clone(),
        refresh_token: extra_str(inst, "refresh_token"),
        use_online_api: extra_bool(inst, "use_online_api", true),
        alipan_type: {
            let at = extra_str(inst, "alipan_type");
            if at.is_empty() { "default".into() } else { at }
        },
        client_id: extra_str(inst, "client_id"),
        client_secret: extra_str(inst, "client_secret"),
        remove_way: {
            let rw = extra_str(inst, "remove_way");
            if rw.is_empty() { "trash".into() } else { rw }
        },
        rapid_upload: extra_bool(inst, "rapid_upload", true),
        stream_mode: inst.stream_mode.clone(),
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state_dir),
        legacy_oauth_token_url: extra_str(inst, "oauth_token_url"),
        ..Default::default()
    };
    if !inst.base_url.trim().is_empty() {
        cfg.base_url = inst.base_url.clone();
    }
    let api_addr = extra_str(inst, "api_url_address");
    if !api_addr.is_empty() {
        cfg.api_url_address = api_addr;
    }
    cfg
}

fn build_pan123_cfg(state: &AppState, inst: &PluginInstanceConfig) -> Pan123Config {
    let state_dir = state.data_dir().join("plugins").join("state");
    let mut cfg = Pan123Config {
        id: inst.id.clone(),
        name: inst.name.clone(),
        client_id: extra_str(inst, "client_id"),
        client_secret: extra_str(inst, "client_secret"),
        access_token: inst.token.clone(),
        root_path: effective_root_path(inst),
        root_folder_id: extra_str(inst, "root_folder_id"),
        use_direct_link: extra_bool(inst, "use_direct_link", false),
        stream_mode: inst.stream_mode.clone(),
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state_dir),
        ..Default::default()
    };
    if !inst.base_url.trim().is_empty() {
        cfg.base_url = inst.base_url.clone();
    }
    cfg
}

fn build_cloud189_cfg(state: &AppState, inst: &PluginInstanceConfig) -> Cloud189Config {
    let state_dir = state.data_dir().join("plugins").join("state");
    let raw_token = inst.token.trim().to_owned();
    let cookie_extra = extra_str(inst, "cookie");
    let looks_like_cookie =
        (raw_token.contains('=') && raw_token.contains(';')) || raw_token.contains("COOKIE_LOGIN_USER=");
    let (access_token, legacy_cookie) = if looks_like_cookie {
        (String::new(), raw_token)
    } else {
        (raw_token, cookie_extra)
    };
    let mut cfg = Cloud189Config {
        id: inst.id.clone(),
        name: inst.name.clone(),
        access_token,
        refresh_token: extra_str(inst, "refresh_token"),
        legacy_cookie,
        drive_type: Cloud189DriveType::parse(&extra_str(inst, "drive_type")),
        family_id: extra_str(inst, "family_id"),
        root_path: effective_root_path(inst),
        root_folder_id: extra_str(inst, "root_folder_id"),
        stream_mode: inst.stream_mode.clone(),
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state_dir),
        ..Default::default()
    };
    if !inst.base_url.trim().is_empty() {
        cfg.web_url = inst.base_url.clone();
    }
    cfg
}

fn build_guangya_cfg(state: &AppState, inst: &PluginInstanceConfig) -> GuangyaConfig {
    let state_dir = state.data_dir().join("plugins").join("state");
    let mut cfg = GuangyaConfig {
        id: inst.id.clone(),
        name: inst.name.clone(),
        access_token: inst.token.clone(),
        refresh_token: extra_str(inst, "refresh_token"),
        device_id: extra_str(inst, "device_id"),
        root_path: effective_root_path(inst),
        root_folder_id: extra_str(inst, "root_folder_id"),
        stream_mode: inst.stream_mode.clone(),
        insecure_tls: inst.insecure_tls,
        state_dir: Some(state_dir),
        ..Default::default()
    };
    if !inst.base_url.trim().is_empty() {
        cfg.api_base = inst.base_url.clone();
    }
    let acct = extra_str(inst, "account_base");
    if !acct.is_empty() {
        cfg.account_base = acct;
    }
    cfg
}

fn build_dian115_cfg(state: &AppState, inst: &PluginInstanceConfig) -> Dian115Config {
    let state_dir = state.data_dir().join("plugins").join("state");
    let token = if !inst.token.trim().is_empty() {
        inst.token.clone()
    } else {
        extra_str(inst, "api_key")
    };
    let mut cfg = Dian115Config {
        id: if inst.id.is_empty() { "dian115".into() } else { inst.id.clone() },
        email: if !inst.username.trim().is_empty() {
            inst.username.clone()
        } else {
            extra_str(inst, "email")
        },
        password: if !inst.password.trim().is_empty() {
            inst.password.clone()
        } else {
            extra_str(inst, "password")
        },
        token,
        accounts_text: extra_str(inst, "accounts_text"),
        turnstile_solver_url: extra_str(inst, "turnstile_solver_url"),
        turnstile_solver_key: extra_str(inst, "turnstile_solver_key"),
        turnstile_timeout_sec: extra_u64(inst, "turnstile_timeout_sec", 45),
        proxy_url: effective_proxy(state, inst),
        insecure_tls: inst.insecure_tls,
        auto_unlock_paid: extra_bool(inst, "auto_unlock_paid", false),
        max_unlock_cost_per_item: extra_i32(inst, "max_unlock_cost_per_item", 10),
        daily_point_budget: extra_i32(inst, "daily_point_budget", 30),
        min_points_reserve: extra_i32(inst, "min_points_reserve", 10),
        daily_unlock_reserve: extra_i32(inst, "daily_unlock_reserve", 0),
        include_offline: extra_bool(inst, "include_offline", true),
        signin_mode: {
            let m = extra_str(inst, "signin_mode");
            if m.is_empty() { "auto".into() } else { m }
        },
        max_unlocks_per_min: extra_u64(inst, "max_unlocks_per_min", 6) as usize,
        state_dir: Some(state_dir),
        ..Default::default()
    };
    if !inst.base_url.trim().is_empty() {
        cfg.base_url = inst.base_url.clone();
    }
    cfg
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

/// Merge masked secrets (`"********"`) from an existing saved instance so testing a saved
/// instance from the frontend form works seamlessly.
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
        if inst.password == "********" {
            inst.password = old.password;
        }
        if inst.token == "********" {
            inst.token = old.token;
        }
        for (k, v) in &mut inst.extra {
            if v.as_str() == Some("********")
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
    let result: Result<(String, Value), String> = match kind.as_str() {
        "115" => {
            if !inst.token.trim().is_empty() {
                let proxy = effective_proxy(&state, &inst);
                match Pan115Client::from_cookie(
                    inst.token.trim(),
                    (!proxy.trim().is_empty()).then_some(proxy.as_str()),
                ) {
                    Ok(client) => client
                        .get_user()
                        .await
                        .map(|u| (format!("115 Cookie 验证成功: {}", u.user_name), json!(u)))
                        .map_err(|e| e.to_string()),
                    Err(e) => Err(e.to_string()),
                }
            } else if let Some(drv) = state.pool115.primary_driver() {
                drv.list_dir("0")
                    .await
                    .map(|list| (format!("115 驱动连通正常（根目录 {} 项）", list.len()), json!({ "count": list.len() })))
                    .map_err(|e| e.to_string())
            } else {
                Err("未配置 115 Cookie".into())
            }
        }
        "webdav" => {
            if inst.base_url.trim().is_empty() {
                Err("base_url is required".into())
            } else {
                let drv = WebDavDriver::new_with_config(WebDavConfig {
                    name: inst.name.clone(),
                    base_url: inst.base_url.clone(),
                    root_path: effective_root_path(&inst),
                    username: inst.username.clone(),
                    password: inst.password.clone(),
                    token: inst.token.clone(),
                    stream_mode: inst.stream_mode.clone(),
                    insecure_tls: inst.insecure_tls,
                });
                drv.list_dir("/")
                    .await
                    .map(|entries| (format!("WebDAV 连通成功（根目录 {} 项）", entries.len()), json!({ "count": entries.len() })))
                    .map_err(|e| e.to_string())
            }
        }
        "openlist" => {
            if inst.base_url.trim().is_empty() {
                Err("base_url is required".into())
            } else {
                let drv = OpenListDriver::new_with_config(OpenListConfig {
                    name: inst.name.clone(),
                    base_url: inst.base_url.clone(),
                    root_path: effective_root_path(&inst),
                    username: inst.username.clone(),
                    password: inst.password.clone(),
                    token: inst.token.clone(),
                    stream_mode: inst.stream_mode.clone(),
                    insecure_tls: inst.insecure_tls,
                });
                drv.list_dir("/")
                    .await
                    .map(|entries| (format!("OpenList 连通成功（根目录 {} 项）", entries.len()), json!({ "count": entries.len() })))
                    .map_err(|e| e.to_string())
            }
        }
        "alipan" => {
            let drv = AlipanDriver::new_with_config(build_alipan_cfg(&state, &inst));
            drv.account_info()
                .await
                .map(|info| (format!("阿里云盘连通成功: {}", info.nick_name), json!(info)))
                .map_err(|e| e.to_string())
        }
        "123pan" => {
            let drv = Pan123Driver::new_with_config(build_pan123_cfg(&state, &inst));
            drv.account_info()
                .await
                .map(|info| (format!("123云盘连通成功: {}", info.nickname), json!(info)))
                .map_err(|e| e.to_string())
        }
        "cloud189" => {
            let drv = Cloud189Driver::new_with_config(build_cloud189_cfg(&state, &inst));
            drv.account_info()
                .await
                .map(|info| (format!("天翼云盘连通成功: {}", info.login_name), json!(info)))
                .map_err(|e| e.to_string())
        }
        "guangyapan" => {
            let drv = GuangyaDriver::new_with_config(build_guangya_cfg(&state, &inst));
            drv.account_info()
                .await
                .map(|info| (format!("光鸭云盘连通成功: {}", info.name), json!(info)))
                .map_err(|e| e.to_string())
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
                    .map(|entries| (format!("本地目录可读（{} 项）", entries.len()), json!({ "count": entries.len() })))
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
                            Ok((d.message.clone(), json!(d)))
                        } else {
                            Err(hexgate_core::HexError::upstream(d.message))
                        }
                    })
                    .map_err(|e| e.to_string()),
                Err(e) => Err(e.to_string()),
            }
        }
        "dian115" => match Dian115Source::from_config(build_dian115_cfg(&state, &inst)) {
            Ok(src) => src
                .diagnose()
                .await
                .and_then(|d| {
                    if d.ok {
                        Ok((d.message.clone(), json!(d)))
                    } else {
                        Err(hexgate_core::HexError::upstream(d.message))
                    }
                })
                .map_err(|e| e.to_string()),
            Err(e) => Err(e.to_string()),
        },
        "tg" => {
            let cfg = TgChannelConfig {
                id: "test-tg".into(),
                channels: extra_vec_str(&inst, "channels"),
                channel_preset: extra_str(&inst, "channel_preset"),
                base_url: inst.base_url.clone(),
                cloud_types: extra_vec_str(&inst, "cloud_types"),
                search_pages: extra_u64(&inst, "search_pages", 1) as usize,
                concurrency: extra_u64(&inst, "concurrency", 2) as usize,
                proxy_url: effective_proxy(&state, &inst),
                insecure_tls: inst.insecure_tls,
                timeout_sec: extra_u64(&inst, "timeout_sec", 20),
                state_dir: Some(state.data_dir().join("plugins").join("state")),
            };
            match TgChannelSource::from_config(cfg) {
                Ok(src) => src
                    .diagnose()
                    .await
                    .and_then(|d| {
                        if d.ok {
                            Ok((d.message.clone(), json!(d)))
                        } else {
                            Err(hexgate_core::HexError::upstream(d.message))
                        }
                    })
                    .map_err(|e| e.to_string()),
                Err(e) => Err(e.to_string()),
            }
        }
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
                            Ok((d.message.clone(), json!(d)))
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
                        Ok((d.message.clone(), json!(d)))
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
                    .map(|st| (format!("qBittorrent {} 连通成功", st.version), json!(st)))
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
                    .map(|st| (format!("Transmission {} 连通成功", st.version), json!(st)))
                    .map_err(|e| e.to_string())
            }
        }
        other => Err(format!("unsupported plugin type for test: {other}")),
    };

    let latency_ms = started.elapsed().as_millis() as i64;
    match result {
        Ok((message, details)) => api_ok(json!({
            "ok": true,
            "plugin_type": kind,
            "latency_ms": latency_ms,
            "message": message,
            "details": details,
            "data": {
                "ok": true,
                "latency_ms": latency_ms,
                "message": message,
                "details": details,
            }
        })),
        Err(err) => api_ok(json!({
            "ok": false,
            "plugin_type": kind,
            "latency_ms": latency_ms,
            "message": err,
            "error": err,
            "data": {
                "ok": false,
                "latency_ms": latency_ms,
                "message": err,
            }
        })),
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
    if f.contains("guangya") || f.contains("device_code") || f.contains("device_auth") {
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
            let mut cfg = GuangyaConfig {
                state_dir: Some(state.data_dir().join("plugins").join("state")),
                ..Default::default()
            };
            if let Some(u) = params.get("api_base").or_else(|| params.get("base_url")).and_then(Value::as_str)
                && !u.trim().is_empty()
            {
                cfg.api_base = u.trim().to_owned();
            }
            if let Some(a) = params.get("account_base").and_then(Value::as_str)
                && !a.trim().is_empty()
            {
                cfg.account_base = a.trim().to_owned();
            }
            if let Some(d) = params.get("device_id").and_then(Value::as_str)
                && !d.trim().is_empty()
            {
                cfg.device_id = d.trim().to_owned();
            }
            let scope = params
                .get("scope")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|s| !s.is_empty());
            let drv = GuangyaDriver::new_with_config(cfg.clone());
            match drv.start_device_auth(scope).await {
                Ok(code) => {
                    let sid = format!("gy_{}", Uuid::now_v7().simple());
                    let qr_url = if !code.verification_uri_complete.is_empty() {
                        code.verification_uri_complete.clone()
                    } else {
                        code.verification_url.clone()
                    };
                    let resp_data = json!({
                        "session_id": sid,
                        "device_code": code.device_code,
                        "user_code": code.user_code,
                        "verification_url": code.verification_url,
                        "verification_uri_complete": code.verification_uri_complete,
                        "qrcode_url": qr_url,
                        "expires_in": code.expires_in,
                        "interval": code.interval,
                        "device_id": code.device_id,
                    });
                    GUANGYA_AUTH_SESSIONS.insert(sid.clone(), GuangyaAuthEntry { cfg, code });
                    api_ok(json!({
                        "session_id": sid,
                        "qrcode_url": qr_url,
                        "result": resp_data,
                        "data": resp_data,
                    }))
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "cloud189" => {
            let cfg = Cloud189Config {
                state_dir: Some(state.data_dir().join("plugins").join("state")),
                ..Default::default()
            };
            let drv = Cloud189Driver::new_with_config(cfg.clone());
            match drv.start_qr_login().await {
                Ok(session) => {
                    let sid = format!("c189_{}", Uuid::now_v7().simple());
                    let qr_image_url = format!(
                        "{}/api/logbox/oauth2/image.do?uuid={}&REQID={}",
                        DEFAULT_CLOUD189_AUTH_URL,
                        urlencoding::encode(&session.uuid),
                        urlencoding::encode(&session.req_id),
                    );
                    let resp_data = json!({
                        "session_id": sid,
                        "uuid": session.uuid,
                        "encry_uuid": session.encry_uuid,
                        "qrcode_url": qr_image_url,
                        "qr_image_url": qr_image_url,
                        "expires_at": session.expires_at.to_rfc3339(),
                    });
                    CLOUD189_AUTH_SESSIONS.insert(sid.clone(), Cloud189AuthEntry { cfg, session });
                    api_ok(json!({
                        "session_id": sid,
                        "qrcode_url": qr_image_url,
                        "result": resp_data,
                        "data": resp_data,
                    }))
                }
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "alipan" => {
            let mut cfg = AlipanConfig {
                state_dir: Some(state.data_dir().join("plugins").join("state")),
                ..Default::default()
            };
            if let Some(cid) = params.get("client_id").and_then(Value::as_str)
                && !cid.trim().is_empty()
            {
                cfg.client_id = cid.trim().to_owned();
            }
            if let Some(sec) = params.get("client_secret").and_then(Value::as_str)
                && !sec.trim().is_empty()
            {
                cfg.client_secret = sec.trim().to_owned();
            }
            if let Some(u) = params.get("base_url").and_then(Value::as_str)
                && !u.trim().is_empty()
            {
                cfg.base_url = u.trim().to_owned();
            }
            let drv = AlipanDriver::new_with_config(cfg.clone());
            match drv.start_qr_login().await {
                Ok(session) => {
                    let sid = format!("ali_{}", Uuid::now_v7().simple());
                    let qr_url = session.qr_code_url.clone();
                    let resp_data = json!({
                        "session_id": sid,
                        "sid": session.sid,
                        "qrcode_url": qr_url,
                        "expires_at": session.expires_at.to_rfc3339(),
                    });
                    ALIPAN_AUTH_SESSIONS.insert(sid.clone(), AlipanAuthEntry { cfg, session });
                    api_ok(json!({
                        "session_id": sid,
                        "qrcode_url": qr_url,
                        "result": resp_data,
                        "data": resp_data,
                    }))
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
                Ok(GuangyaDeviceAuthPoll::Pending { message }) => api_ok(json!({
                    "session_id": sid,
                    "status": "pending",
                    "message": message,
                })),
                Ok(GuangyaDeviceAuthPoll::Expired { message }) => {
                    GUANGYA_AUTH_SESSIONS.remove(sid);
                    api_ok(json!({
                        "session_id": sid,
                        "status": "expired",
                        "message": message,
                    }))
                }
                Ok(GuangyaDeviceAuthPoll::Completed {
                    tokens,
                    account_name,
                }) => {
                    GUANGYA_AUTH_SESSIONS.remove(sid);
                    let res = json!({
                        "access_token": tokens.access_token,
                        "refresh_token": tokens.refresh_token,
                        "device_id": tokens.device_id,
                        "account_name": account_name,
                    });
                    api_ok(json!({
                        "session_id": sid,
                        "status": "completed",
                        "result": res,
                        "data": res,
                    }))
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
                Ok(Cloud189QrPoll::Pending { message }) => api_ok(json!({
                    "session_id": sid,
                    "status": "pending",
                    "message": message,
                })),
                Ok(Cloud189QrPoll::Scanned { message }) => api_ok(json!({
                    "session_id": sid,
                    "status": "scanned",
                    "message": message,
                })),
                Ok(Cloud189QrPoll::Expired { message }) => {
                    CLOUD189_AUTH_SESSIONS.remove(sid);
                    api_ok(json!({
                        "session_id": sid,
                        "status": "expired",
                        "message": message,
                    }))
                }
                Ok(Cloud189QrPoll::Failed {
                    status_code,
                    message,
                }) => {
                    CLOUD189_AUTH_SESSIONS.remove(sid);
                    api_ok(json!({
                        "session_id": sid,
                        "status": "failed",
                        "status_code": status_code,
                        "message": message,
                    }))
                }
                Ok(Cloud189QrPoll::Completed {
                    access_token,
                    refresh_token,
                    account_name,
                }) => {
                    CLOUD189_AUTH_SESSIONS.remove(sid);
                    let res = json!({
                        "access_token": access_token,
                        "refresh_token": refresh_token,
                        "account_name": account_name,
                    });
                    api_ok(json!({
                        "session_id": sid,
                        "status": "completed",
                        "result": res,
                        "data": res,
                    }))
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
                Ok(AlipanQrPoll::Pending { message }) => api_ok(json!({
                    "session_id": sid,
                    "status": "pending",
                    "message": message,
                })),
                Ok(AlipanQrPoll::Scanned { message }) => api_ok(json!({
                    "session_id": sid,
                    "status": "scanned",
                    "message": message,
                })),
                Ok(AlipanQrPoll::Expired { message }) => {
                    ALIPAN_AUTH_SESSIONS.remove(sid);
                    api_ok(json!({
                        "session_id": sid,
                        "status": "expired",
                        "message": message,
                    }))
                }
                Ok(AlipanQrPoll::Failed { message }) => {
                    ALIPAN_AUTH_SESSIONS.remove(sid);
                    api_ok(json!({
                        "session_id": sid,
                        "status": "failed",
                        "message": message,
                    }))
                }
                Ok(AlipanQrPoll::Completed {
                    access_token,
                    refresh_token,
                    account_name,
                }) => {
                    ALIPAN_AUTH_SESSIONS.remove(sid);
                    let res = json!({
                        "access_token": access_token,
                        "refresh_token": refresh_token,
                        "account_name": account_name,
                    });
                    api_ok(json!({
                        "session_id": sid,
                        "status": "completed",
                        "result": res,
                        "data": res,
                    }))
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

async fn oauth_callback_generic(Query(q): Query<OAuthCallbackQuery>) -> Response {
    render_oauth_callback("oauth", None, q)
}

async fn oauth_callback_typed(
    Path(plugin_id): Path<String>,
    Query(q): Query<OAuthCallbackQuery>,
) -> Response {
    render_oauth_callback(&normalize_plugin_type(&plugin_id), None, q)
}

async fn oauth_callback_with_session(
    Path((plugin_id, session_id)): Path<(String, String)>,
    Query(q): Query<OAuthCallbackQuery>,
) -> Response {
    render_oauth_callback(&normalize_plugin_type(&plugin_id), Some(session_id), q)
}

fn render_oauth_callback(
    plugin: &str,
    session_id: Option<String>,
    q: OAuthCallbackQuery,
) -> Response {
    let key = session_id
        .as_deref()
        .filter(|s| !s.trim().is_empty())
        .or_else(|| (!q.state.trim().is_empty()).then_some(q.state.trim()))
        .unwrap_or(plugin)
        .to_owned();
    let ok = q.error.trim().is_empty() && !q.code.trim().is_empty();
    let payload = json!({
        "ok": ok,
        "plugin": plugin,
        "session_id": key,
        "code": q.code,
        "state": q.state,
        "error": q.error,
        "error_description": q.error_description,
        "received_at": Utc::now().to_rfc3339(),
    });
    OAUTH_CALLBACK_RESULTS.insert(key, payload.clone());

    let title = if ok { "授权成功" } else { "授权未完成" };
    let msg = if ok {
        "已完成 OAuth 授权回传，请返回 Hexgate 页面继续操作（本窗口可安全关闭）。"
    } else {
        "未获取到授权码或用户取消了授权，请返回 Hexgate 页面重试。"
    };
    let json_payload = serde_json::to_string(&payload)
        .unwrap_or_else(|_| "{}".into())
        .replace('<', "\\u003c");
    let html = format!(
        r#"<!doctype html>
<html lang="zh-CN">
<head><meta charset="utf-8"><title>Hexgate OAuth - {title}</title>
<style>body{{font-family:system-ui,sans-serif;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;background:#0f172a;color:#f8fafc}}.card{{max-width:460px;padding:28px 32px;border-radius:16px;background:#1e293b;box-shadow:0 20px 50px rgba(0,0,0,.35);text-align:center}}h1{{margin:0 0 12px;font-size:20px}}p{{margin:0;color:#cbd5e1;line-height:1.6}}</style>
</head>
<body><div class="card"><h1>{title}</h1><p>{msg}</p></div>
<script>
try {{
  if (window.opener) {{
    window.opener.postMessage({{ type: "hexgate:oauth_callback", payload: {json_payload} }}, "*");
  }}
}} catch (_) {{}}
</script>
</body></html>"#
    );
    Html(html).into_response()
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

async fn plugin_action_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((plugin_id, action)): Path<(String, String)>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
    let norm = normalize_plugin_type(&plugin_id);
    if norm == "115" && action.eq_ignore_ascii_case("cookie_qrcode_result") {
        return handle_p115_qrcode_result(&state, raw).await;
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
    let params = raw.get("params").cloned().unwrap_or(raw);
    dispatch_instance_action(state, inst, action, params).await
}

async fn instance_action_generic(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((instance_id, action)): Path<(String, String)>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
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
    let params = raw.get("params").cloned().unwrap_or(raw);
    dispatch_instance_action(state, inst, action, params).await
}

async fn instance_action_typed(
    _auth: AdminAuth,
    State(state): State<AppState>,
    Path((_plugin_id, instance_id, action)): Path<(String, String, String)>,
    body: Option<Json<Value>>,
) -> Response {
    let raw = body.map(|b| b.0).unwrap_or_else(|| json!({}));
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
    let params = raw.get("params").cloned().unwrap_or(raw);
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
        // All 11 Dian115 actions delegated natively to `Dian115Source::execute_action`
        "dian115" => {
            let src = match Dian115Source::from_config(build_dian115_cfg(&state, &inst)) {
                Ok(s) => s,
                Err(e) => return api_err(StatusCode::BAD_REQUEST, e.to_string()),
            };
            match src.execute_action(&action, &params).await {
                Ok(res) => api_ok(json!({
                    "ok": res.ok,
                    "message": res.message,
                    "data": res.data,
                })),
                Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
            }
        }
        "pt" => {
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
                "discover_passkey" => {
                    let pk = src.discover_passkey(true).await;
                    api_ok(json!({
                        "ok": pk.is_some(),
                        "data": { "found": pk.is_some(), "passkey_length": pk.as_ref().map(String::len).unwrap_or(0) }
                    }))
                }
                "diagnose" => match src.diagnose().await {
                    Ok(d) => api_ok(json!({ "ok": d.ok, "message": d.message, "data": d })),
                    Err(e) => api_err(StatusCode::BAD_GATEWAY, e.to_string()),
                },
                other => api_err(
                    StatusCode::BAD_REQUEST,
                    format!("unsupported PT action: {other}"),
                ),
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
                "list_offline_tasks" => {
                    let limit = params
                        .get("limit")
                        .or_else(|| params.get("page_size"))
                        .and_then(Value::as_u64)
                        .unwrap_or(50) as usize;
                    match drv.list_offline_tasks(None, limit).await {
                        Ok((total, tasks)) => api_ok(json!({
                            "ok": true,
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

async fn list_plugin_packages(_auth: AdminAuth) -> Response {
    let ver = env!("CARGO_PKG_VERSION");
    let packages: Vec<Value> = builtin_plugin_catalog()
        .into_iter()
        .map(|p| {
            json!({
                "id": p.get("id").cloned().unwrap_or_default(),
                "name": p.get("name").cloned().unwrap_or_default(),
                "category": p.get("category").cloned().unwrap_or_default(),
                "version": ver,
                "installed": true,
                "builtin": true,
                "mode": "embedded_static",
                "status": "active",
            })
        })
        .collect();
    api_ok(json!({
        "mode": "embedded_static",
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
        "mode": "embedded_static",
        "url": url,
        "compatible": false,
        "message": "hexgate-rs 采用单二进制静态内嵌插件模式，已内置全部 6 大云盘、5 大资源源与 2 大下载器，无需安装外部二进制插件包。",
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
        "mode": "embedded_static",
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
        "mode": "embedded_static",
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
        "mode": "embedded_static",
        "supported": true,
        "embedded_plugins": ids,
        "version": env!("CARGO_PKG_VERSION"),
    });
    api_ok(json!({ "data": payload, "mode": "embedded_static", "supported": true }))
}

async fn issue_ui_ticket(_auth: AdminAuth, Path(id): Path<String>) -> Response {
    let ticket = format!("hxui_{}", Uuid::now_v7().simple());
    api_ok(json!({
        "plugin_id": normalize_plugin_type(&id),
        "ticket": ticket,
        "expires_in": 300,
        "mode": "embedded_static",
    }))
}

async fn serve_ui_asset_compat(
    Path((id, filepath)): Path<(String, String)>,
) -> Response {
    api_err(
        StatusCode::NOT_FOUND,
        format!(
            "embedded plugin {id} uses built-in frontend UI; external asset {filepath} is not hosted"
        ),
    )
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
