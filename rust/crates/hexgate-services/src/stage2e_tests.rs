//! Comprehensive Stage 2E regression test suite covering:
//! - P0-01: Local-only Emby user deletion (NEVER calls remote Emby DELETE) + group Policy sync
//! - P0-07: HexPool `ChallengeResponse` without `pick_code`, 256 KiB Range cap, strict callback_secret HMAC, 0.2 QPS fast-fail, Gateway HTTP client & WebSocket reverse tunnel loopback roundtrip
//! - P0-11: Idempotent playback session polling (no duplicate INSERT), IPv6 `/64` network grouping, whitelist, concurrent_stream, client_control, 4-step verified stop, Emby shadow sync, `IpLocationService` iphiofd MD5 + ip138 HTML fallback
//! - P0-12: AES-256-GCM provisioning, XorPay mock client + `alipays://`, strict money validation, late-payment CAS (`expired`/`closed` -> `paid` + grant), Emby `plan_new` + Policy rollback, `refund_order_full` partial/full + clawback, `PaymentReconciler` pre-close query + stock drift repair + 17-col UTF-8 BOM formula-safe CSV, `economy_settings_v2`, non-destructive shop seed, PBKDF2 `/my` fallback login, `GraceWorker` day-25 warn / day-30 disable / temp perk auto-revert, `unban_buffer_days` self-unban, 5%-fee user red packet
//! - P0-09: `inject_emby_media_segments` (Ticks = ms * 10_000, NEVER `-1`), `inject_emby_chapters`, persistent tiered circuit breaker, `MediaSegmentBackfillWorker` multi-source complement & `missing` cache
//! - P0-17: `LocalFileManager` symlink escape prevention + `bridge_copy` progress/cancel + cross-driver search, `cookiesync` expired filtering + 28-site catalog + `inst.token`/`user_agent`, `notification` ServerChan³ `ft07.com` + mandatory redaction + Bark POST JSON + Webhook template + WeChat Work cached token / textcard / XML AES decrypt + `ArrivalCoalescer` + persistent throttle.

use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use async_trait::async_trait;
use base64::Engine as _;
use chrono::{Duration as ChronoDuration, Utc};
use futures_util::{SinkExt, StreamExt};
use hexgate_core::budget::AccountBudgetRegistry;
use hexgate_core::config::{
    BarkNotificationConfig, ClientControlConfig, ClientControlRule, ConcurrentStreamControlConfig,
    EmbyConfig, EmbyMonitorConfig, GoNotificationConfig, HexPoolConfig, IpLocationConfig,
    LocalRootConfig, MediaSegmentsConfig, PaymentConfig, PaymentXorPayConfig,
    ServerChanNotificationConfig, WeChatWorkAppNotificationConfig, WebhookNotificationConfig,
};
use hexgate_core::{
    BehaviorEvent, DownloadInfo, Result, SpaceInfo, StorageDriver, UploadOutcome, VfsFile, VfsKind,
};
use hexgate_db::{Database, HexPoolPublishedFileRow, MediaSegmentRow};
use hexgate_drivers::DriverRegistry;
use hexgate_p115::Pool115;
use serde_json::{json, Value};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;
use tokio::sync::watch;
use tokio_tungstenite::tungstenite::Message as WsFrame;

use crate::cookiesync::{
    builtin_pt_site_catalog, sync_cookies_to_pt_instances, CookieCloudItem, CookieCloudPayload,
};
use crate::economy::{
    CreateUserRedPacketRequest, EconomyService, EconomySettings, GraceWorker,
    BAN_REASON_EXPIRED_GRACE, ITEM_TYPE_GROUP_TRIAL, ITEM_TYPE_IP_BOOST_TEMP, REDEEM_STATUS_ACTIVE,
    REDEEM_STATUS_REVERTED,
};
use crate::embymonitor::{ActivePlaybackSession, EmbyMonitorService};
use crate::filemanager::{
    FileManagerService, LocalFileManager, TransferCancelToken, TransferEndpoint, TransferProgress,
};
use crate::hexpool::{
    compute_webhook_signature, validate_sha1, validate_sign_check, verify_webhook_signature_at,
    ApplyNodeRequest, BrowseQuery, ChallengeRequest, ChallengeResponse, HexPoolGatewayClient,
    HexPoolService, HexPoolTunnelClient, ResourceMetadata, WsMessage, ERR_CODE_INVALID_RANGE,
    ERR_CODE_NOT_SHARED, WS_TYPE_CHALLENGE_REQ, WS_TYPE_CHALLENGE_RESP, WS_TYPE_PING, WS_TYPE_PONG,
};
use crate::iplocation::IpLocationService;
use crate::mediasegments::{
    inject_emby_chapters, inject_emby_items_list_chapters, MediaSegmentBackfillWorker,
    MediaSegmentsService, ResolvedSegment, SegmentItemMeta, CIRCUIT_CATEGORY_AUTH,
    CIRCUIT_CATEGORY_RATE_LIMIT, SOURCE_INTRODB, SOURCE_TODB, STATUS_MISSING,
    SYNTHETIC_CREDITS_DURATION_MS, TICKS_PER_MILLISECOND,
};
use crate::notification::{
    build_coalesced_arrival_messages, decrypt_wechat_work_callback, encrypt_wechat_work_callback,
    extract_wechat_work_xml_encrypt, is_notification_event_enabled, serverchan3_endpoint,
    ArrivalCoalescer, ArrivalItem, NotificationChannel, NotificationMessage, NotificationService,
    RichNotificationMessage,
};
use crate::payment::{
    alipay_deeplink, csv_safe_cell, decrypt_provisioning_payload, derive_provisioning_key,
    encrypt_provisioning_payload, sign_epay_params, sign_xorpay_callback, CreateOrderFullRequest,
    CreateOrderRequest, CreatePayRequest, PaymentProductRow, PaymentReconciler, PaymentService,
    ProvisioningPayload, RefundOrderRequest, XorPayClient,
};

// =============================================================================
// Lightweight Loopback HTTP Mock Helper (Zero External Network Calls)
// =============================================================================

#[derive(Debug, Clone)]
struct RecordedRequest {
    method: String,
    path: String,
    headers: HashMap<String, String>,
    body: String,
}

type MockHandler =
    Arc<dyn Fn(&RecordedRequest) -> (u16, String, Vec<(String, String)>) + Send + Sync>;

async fn spawn_http_mock(handler: MockHandler) -> (String, Arc<Mutex<Vec<RecordedRequest>>>) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let recorded = Arc::new(Mutex::new(Vec::<RecordedRequest>::new()));
    let rec_clone = recorded.clone();

    tokio::spawn(async move {
        while let Ok((mut socket, _)) = listener.accept().await {
            let handler = handler.clone();
            let rec = rec_clone.clone();
            tokio::spawn(async move {
                let mut raw = Vec::new();
                let mut buf = [0u8; 4096];
                let mut header_end = None;
                let mut content_len = 0usize;

                loop {
                    let Ok(n) = socket.read(&mut buf).await else {
                        return;
                    };
                    if n == 0 {
                        break;
                    }
                    raw.extend_from_slice(&buf[..n]);
                    if header_end.is_none()
                        && let Some(pos) = raw.windows(4).position(|w| w == b"\r\n\r\n")
                    {
                        header_end = Some(pos + 4);
                        let head = String::from_utf8_lossy(&raw[..pos]);
                        for line in head.lines().skip(1) {
                            if let Some((k, v)) = line.split_once(':')
                                && k.trim().eq_ignore_ascii_case("content-length")
                            {
                                content_len = v.trim().parse().unwrap_or(0);
                            }
                        }
                    }
                    if let Some(end) = header_end
                        && raw.len() >= end + content_len
                    {
                        break;
                    }
                }

                let Some(end) = header_end else { return };
                let head = String::from_utf8_lossy(&raw[..end - 4]);
                let mut lines = head.lines();
                let first = lines.next().unwrap_or("");
                let mut parts = first.split_whitespace();
                let method = parts.next().unwrap_or("GET").to_owned();
                let path = parts.next().unwrap_or("/").to_owned();
                let mut headers = HashMap::new();
                for line in lines {
                    if let Some((k, v)) = line.split_once(':') {
                        headers.insert(k.trim().to_ascii_lowercase(), v.trim().to_owned());
                    }
                }
                let body = String::from_utf8_lossy(&raw[end..raw.len().min(end + content_len)])
                    .into_owned();
                let req = RecordedRequest {
                    method,
                    path,
                    headers,
                    body,
                };
                rec.lock().unwrap().push(req.clone());

                let (status, resp_body, extra_headers) = handler(&req);
                let reason = match status {
                    200 => "OK",
                    204 => "No Content",
                    401 => "Unauthorized",
                    404 => "Not Found",
                    429 => "Too Many Requests",
                    500 => "Internal Server Error",
                    _ => "OK",
                };
                let mut hdr = format!(
                    "HTTP/1.1 {status} {reason}\r\nContent-Length: {}\r\nConnection: close\r\n",
                    resp_body.len()
                );
                let mut has_ct = false;
                for (k, v) in extra_headers {
                    if k.eq_ignore_ascii_case("content-type") {
                        has_ct = true;
                    }
                    hdr.push_str(&format!("{k}: {v}\r\n"));
                }
                if !has_ct {
                    hdr.push_str("Content-Type: application/json\r\n");
                }
                hdr.push_str("\r\n");
                let _ = socket.write_all(hdr.as_bytes()).await;
                let _ = socket.write_all(resp_body.as_bytes()).await;
            });
        }
    });

    (format!("http://{addr}"), recorded)
}

fn external_temp_dir() -> tempfile::TempDir {
    let base = PathBuf::from("/Volumes/Toshiba/mywork/Hexgate/rust/.tmp");
    std::fs::create_dir_all(&base).unwrap();
    tempfile::tempdir_in(base).unwrap()
}

// =============================================================================
// 1. P0-01 Local-Only User Deletion & P0-11 Monitor / IPv6 / 4-Step Stop / Shadow / IPLoc
// =============================================================================

#[tokio::test]
async fn p0_01_delete_user_local_never_calls_remote_emby_delete_and_group_syncs_policy() {
    let (emby_url, calls) = spawn_http_mock(Arc::new(|req| {
        if req.method == "POST" && req.path.contains("/Policy") {
            return (204, String::new(), vec![]);
        }
        (200, "{}".into(), vec![])
    }))
    .await;

    let db = Database::open_in_memory().await.unwrap();
    let store = db.store();
    let eco = EconomyService::new(store.clone());
    eco.ensure_user_account("u-del-1", "alice").await.unwrap();
    eco.ensure_user_account("u-keep-2", "bob").await.unwrap();
    eco.daily_checkin("u-del-1").await.unwrap();

    let emby_cfg = EmbyConfig {
        url: emby_url,
        api_key: "test-key".into(),
        ..Default::default()
    };
    let monitor = EmbyMonitorService::new(store.clone())
        .with_emby_config(emby_cfg)
        .with_stop_verify_delay(Duration::from_millis(10));

    let grp = monitor.create_group("VIP").await.unwrap();
    monitor.add_group_member(&grp.id, "u-del-1").await.unwrap();
    monitor.add_group_member(&grp.id, "u-keep-2").await.unwrap();

    // Seed ban state too
    sqlx::query(
        "INSERT INTO emby_user_ban_states (emby_user_id, emby_user_name, reason, active, message, created_at, updated_at) VALUES ('u-del-1', 'alice', 'manual', 1, '', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')",
    )
    .execute(store.pool())
    .await
    .unwrap();

    // P0-01: Local delete MUST clean all local tables and make ZERO remote Emby calls!
    let deleted = monitor.delete_user_local("u-del-1").await.unwrap();
    assert_eq!(deleted, 1);
    assert!(monitor.get_user_by_id("u-del-1").await.unwrap().is_none());
    let (ban_cnt,): (i64,) =
        sqlx::query_as("SELECT COUNT(*) FROM emby_user_ban_states WHERE emby_user_id = 'u-del-1'")
            .fetch_one(store.pool())
            .await
            .unwrap();
    let (chk_cnt,): (i64,) =
        sqlx::query_as("SELECT COUNT(*) FROM checkin_records WHERE emby_user_id = 'u-del-1'")
            .fetch_one(store.pool())
            .await
            .unwrap();
    let (mem_cnt,): (i64,) =
        sqlx::query_as("SELECT COUNT(*) FROM emby_user_group_members WHERE user_id = 'u-del-1'")
            .fetch_one(store.pool())
            .await
            .unwrap();
    assert_eq!((ban_cnt, chk_cnt, mem_cnt), (0, 0, 0));
    assert!(
        calls.lock().unwrap().is_empty(),
        "P0-01 VIOLATION: delete_user_local must NEVER call remote Emby API"
    );

    // Group disable MUST synchronously call Emby POST /Users/{id}/Policy for remaining member
    monitor.set_group_disabled(&grp.id, true).await.unwrap();
    let recorded = calls.lock().unwrap().clone();
    assert!(recorded
        .iter()
        .any(|r| r.method == "POST" && r.path.contains("/Users/u-keep-2/Policy") && r.body.contains("\"IsDisabled\":true")));
    assert!(
        !recorded.iter().any(|r| r.method == "DELETE"),
        "set_group_disabled must never call DELETE"
    );
}

#[tokio::test]
async fn p0_11_idempotent_polling_ipv6_64_risk_policies_4step_stop_and_shadow_sync() {
    let active_in_emby = Arc::new(AtomicUsize::new(1));
    let stop_count = Arc::new(AtomicUsize::new(0));
    let active_flag = active_in_emby.clone();
    let stop_counter = stop_count.clone();

    let (emby_url, calls) = spawn_http_mock(Arc::new(move |req| {
        if req.method == "POST" && req.path.contains("/Playing/Stop") {
            stop_counter.fetch_add(1, Ordering::SeqCst);
            return (204, String::new(), vec![]);
        }
        if req.method == "POST" && req.path.contains("/Command/Stop") {
            stop_counter.fetch_add(1, Ordering::SeqCst);
            // Session stops after step 2!
            active_flag.store(0, Ordering::SeqCst);
            return (204, String::new(), vec![]);
        }
        if req.method == "GET" && req.path.contains("/Sessions") {
            if active_flag.load(Ordering::SeqCst) > 0 {
                return (
                    200,
                    json!([{
                        "Id": "sess-kick",
                        "UserId": "u-risk",
                        "UserName": "risky",
                        "NowPlayingItem": { "Id": "item-1", "Name": "Dune" }
                    }])
                    .to_string(),
                    vec![],
                );
            }
            return (200, "[]".into(), vec![]);
        }
        if req.method == "GET" && req.path.contains("IncludeItemTypes=Series") {
            return (
                200,
                json!({
                    "Items": [{
                        "Id": "ser-100",
                        "Name": "Severance",
                        "ProviderIds": { "Tmdb": "95396" }
                    }],
                    "TotalRecordCount": 1
                })
                .to_string(),
                vec![],
            );
        }
        if req.method == "GET" && req.path.contains("IncludeItemTypes=Episode") {
            return (
                200,
                json!({
                    "Items": [{
                        "Id": "ep-1-2",
                        "Name": "Double Premiere",
                        "SeriesId": "ser-100",
                        "SeriesName": "Severance",
                        "ParentIndexNumber": 1,
                        "IndexNumber": 1,
                        "IndexNumberEnd": 2,
                        "Path": "/media/Severance/S01E01-E02.strm",
                        "DateLastSaved": "2026-12-25T00:00:00Z"
                    }],
                    "TotalRecordCount": 1
                })
                .to_string(),
                vec![],
            );
        }
        (200, "{}".into(), vec![])
    }))
    .await;

    let db = Database::open_in_memory().await.unwrap();
    let store = db.store();
    let monitor = EmbyMonitorService::new(store.clone())
        .with_emby_config(EmbyConfig {
            url: emby_url,
            api_key: "key".into(),
            ..Default::default()
        })
        .with_stop_verify_delay(Duration::from_millis(10));

    // 1. Repeated polling of same (session_id, item_id) must produce ONLY 1 row (P0-11)
    for _ in 0..4 {
        monitor
            .record_playback(
                ActivePlaybackSession {
                    session_id: "sess-1".into(),
                    user_id: "u1".into(),
                    user_name: "alice".into(),
                    item_id: "item-1".into(),
                    item_name: "Dune".into(),
                    client_ip: "240e:3b4:1234:5678::1111".into(),
                    device_name: "Apple TV".into(),
                    client_name: "Infuse".into(),
                    started_at: String::new(),
                    last_seen_at: String::new(),
                    last_seen_instant: None,
                },
                1,
            )
            .await
            .unwrap();
    }
    let rows = monitor.list_playback_sessions(20).await.unwrap();
    assert_eq!(rows.len(), 1, "repeated polls must NOT duplicate INSERT rows");
    assert!(rows[0].ended_at.is_none());

    // 2. Second IPv6 in the SAME `/64` prefix counts as 1 network -> NO alert with threshold=1
    let same_prefix = monitor
        .record_playback(
            ActivePlaybackSession {
                session_id: "sess-2".into(),
                user_id: "u1".into(),
                user_name: "alice".into(),
                item_id: "item-2".into(),
                item_name: "Dune 2".into(),
                client_ip: "240e:3b4:1234:5678::9999".into(),
                device_name: "iPad".into(),
                client_name: "Infuse".into(),
                started_at: String::new(),
                last_seen_at: String::new(),
                last_seen_instant: None,
            },
            1,
        )
        .await
        .unwrap();
    assert!(same_prefix.is_none(), "same IPv6 /64 prefix must coalesce into 1 network");

    // 3. Different IPv6 `/64` prefix triggers multi-IP alert
    let diff_prefix = monitor
        .record_playback(
            ActivePlaybackSession {
                session_id: "sess-3".into(),
                user_id: "u1".into(),
                user_name: "alice".into(),
                item_id: "item-3".into(),
                item_name: "Arrival".into(),
                client_ip: "240e:3b4:1234:9999::1".into(),
                device_name: "Phone".into(),
                client_name: "VidHub".into(),
                started_at: String::new(),
                last_seen_at: String::new(),
                last_seen_instant: None,
            },
            1,
        )
        .await
        .unwrap();
    assert!(diff_prefix.is_some());
    assert_eq!(diff_prefix.unwrap().distinct_ips, 2);

    // 4. Stop session backfills `ended_at`
    assert!(monitor.stop_session_and_persist("sess-1").await.unwrap());
    let after_stop = monitor.list_playback_sessions(20).await.unwrap();
    let s1 = after_stop.iter().find(|r| r.session_id == "sess-1").unwrap();
    assert!(s1.ended_at.is_some());

    // 5. Whitelist, concurrent_stream & client_control policies
    let mut mcfg = EmbyMonitorConfig {
        enabled: true,
        whitelist: vec!["vip_user".into()],
        concurrent_stream: ConcurrentStreamControlConfig {
            enabled: true,
            max_streams: 1,
            risk_action: "audit".into(),
            cooldown_seconds: 60,
            ..Default::default()
        },
        client_control: ClientControlConfig {
            enabled: true,
            risk_action: "audit".into(),
            cooldown_seconds: 60,
            rules: vec![ClientControlRule {
                name: "block_kodi".into(),
                enabled: true,
                match_patterns: vec!["kodi".into()],
                ..Default::default()
            }],
            ..Default::default()
        },
        ..Default::default()
    };
    monitor.update_monitor_config(mcfg.clone());
    // Whitelisted user triggers NO client_control alert even with Kodi
    let wl = monitor
        .record_playback(
            ActivePlaybackSession {
                session_id: "sess-wl".into(),
                user_id: "u-vip".into(),
                user_name: "VIP_USER".into(),
                item_id: "m1".into(),
                item_name: "Film".into(),
                client_ip: "1.1.1.1".into(),
                device_name: "TV".into(),
                client_name: "Kodi".into(),
                started_at: String::new(),
                last_seen_at: String::new(),
                last_seen_instant: None,
            },
            1,
        )
        .await
        .unwrap();
    assert!(wl.is_none());

    // Non-whitelisted user with Kodi triggers client_control
    let cc = monitor
        .record_playback(
            ActivePlaybackSession {
                session_id: "sess-kodi".into(),
                user_id: "u-norm".into(),
                user_name: "normal".into(),
                item_id: "m1".into(),
                item_name: "Film".into(),
                client_ip: "3.3.3.3".into(),
                device_name: "Box".into(),
                client_name: "Kodi 21".into(),
                started_at: String::new(),
                last_seen_at: String::new(),
                last_seen_instant: None,
            },
            3,
        )
        .await
        .unwrap()
        .unwrap();
    assert_eq!(cc.risk_type, "client_control");

    // Disable client_control and verify concurrent_stream fires on 2nd stream from same IP
    mcfg.client_control.enabled = false;
    monitor.update_monitor_config(mcfg);
    let cs = monitor
        .record_playback(
            ActivePlaybackSession {
                session_id: "sess-norm-2".into(),
                user_id: "u-norm".into(),
                user_name: "normal".into(),
                item_id: "m2".into(),
                item_name: "Film 2".into(),
                client_ip: "3.3.3.3".into(),
                device_name: "iPad".into(),
                client_name: "Infuse".into(),
                started_at: String::new(),
                last_seen_at: String::new(),
                last_seen_instant: None,
            },
            3,
        )
        .await
        .unwrap()
        .unwrap();
    assert_eq!(cs.risk_type, "concurrent_stream");

    // 6. 4-step verified stop_session_verified stops on step 2 (Command/Stop)
    let stop_res = monitor.stop_session_verified("sess-kick").await.unwrap();
    assert!(stop_res.verified);
    assert!(stop_res.session_stopped);
    assert_eq!(stop_res.attempts.len(), 2);
    assert_eq!(stop_count.load(Ordering::SeqCst), 2);

    // 7. Emby shadow episodes sync expands multi-episode E01-E02 and updates sync state
    let shadow = monitor.sync_emby_shadow_episodes(true).await.unwrap();
    assert_eq!(shadow.series_count, 1);
    assert_eq!(shadow.episodes_upserted, 2);
    assert!(store.has_emby_shadow_episode(95396, 1, 1).await.unwrap());
    assert!(store.has_emby_shadow_episode(95396, 1, 2).await.unwrap());
    assert!(store
        .get_emby_shadow_sync_state("emby_shadow_episodes")
        .await
        .unwrap()
        .is_some());
    assert!(!calls.lock().unwrap().is_empty());
}

#[tokio::test]
async fn iplocation_iphiofd_md5_and_ip138_fallback_with_sqlite_cache() {
    let fail_hiofd = Arc::new(AtomicUsize::new(0));
    let fail_flag = fail_hiofd.clone();
    let (mock_url, calls) = spawn_http_mock(Arc::new(move |req| {
        if req.path.starts_with("/hiofd") {
            if fail_flag.load(Ordering::SeqCst) > 0 {
                return (500, "{}".into(), vec![]);
            }
            let body: Value = serde_json::from_str(&req.body).unwrap();
            let ip = body["body"]["input"]["ip"].as_str().unwrap().to_owned();
            // Verify MD5 security signature fields exist and have exact Go lengths
            assert_eq!(body["k"].as_str().unwrap().len(), 32);
            assert_eq!(body["r"].as_str().unwrap().len(), 32);
            assert_eq!(body["x"].as_str().unwrap().len(), 40);
            return (
                200,
                json!({
                    "resultCode": 0,
                    "ip": ip,
                    "country": "中国",
                    "province": "广东省",
                    "city": "深圳市",
                    "district": "南山区",
                    "isp": "电信"
                })
                .to_string(),
                vec![],
            );
        }
        if req.path.starts_with("/ip138/") {
            let html = r#"<table><tr><td>归属地</td><td>中国 上海 会员查看区县</td></tr><tr><td>运营商</td><td>联通 Ping</td></tr></table>"#;
            return (200, html.into(), vec![("Content-Type".into(), "text/html".into())]);
        }
        (404, String::new(), vec![])
    }))
    .await;

    let db = Database::open_in_memory().await.unwrap();
    let svc = IpLocationService::new_with_config(
        db.store(),
        IpLocationConfig {
            use_geocache: true,
            iphiofd_url: format!("{mock_url}/hiofd"),
            ..Default::default()
        },
    )
    .with_custom_endpoints(None, Some(format!("{mock_url}/ip138/{{ip}}.htm")));

    // 1. Primary iphiofd lookup -> cached in SQLite
    let info1 = svc.lookup_info("8.8.8.8").await.unwrap();
    assert_eq!(info1.provider, "hiofd");
    assert!(info1.formatted.contains("深圳市"));
    assert!(info1.formatted.contains("南山区"));

    // Second lookup hits cache (no extra HTTP call)
    let calls_before = calls.lock().unwrap().len();
    let _ = svc.lookup("8.8.8.8").await.unwrap();
    assert_eq!(calls.lock().unwrap().len(), calls_before);

    // 2. When iphiofd fails, falls back to ip138 HTML table parser
    fail_hiofd.store(1, Ordering::SeqCst);
    let info2 = svc.lookup_info("1.1.1.1").await.unwrap();
    assert_eq!(info2.provider, "ip138");
    assert_eq!(info2.formatted, "中国上海 | 联通");
}

// =============================================================================
// 2. P0-12 Payment Closure, XorPay, Late-Payment CAS, Provisioning Rollback,
//    Refund, Reconciler, CSV Guard, Economy, PBKDF2 Portal & GraceWorker
// =============================================================================

#[tokio::test]
async fn p0_12_payment_full_lifecycle_late_cas_provisioning_rollback_refund_and_reconciler() {
    let fail_policy = Arc::new(AtomicUsize::new(0));
    let fail_policy_clone = fail_policy.clone();
    let remote_query_status = Arc::new(Mutex::new("payed".to_owned()));
    let remote_status_clone = remote_query_status.clone();

    let (mock_url, calls) = spawn_http_mock(Arc::new(move |req| {
        // XorPay endpoints
        if req.path.contains("/api/pay/") {
            return (
                200,
                json!({
                    "status": "ok",
                    "aoid": "aoid_9001",
                    "expires_in": 900,
                    "info": { "qr": "https://qr.alipay.com/bax12345" }
                })
                .to_string(),
                vec![],
            );
        }
        if req.path.contains("/api/query2/") || req.path.contains("/api/query/") {
            let st = remote_status_clone.lock().unwrap().clone();
            return (
                200,
                json!({ "status": st, "aoid": "aoid_9001" }).to_string(),
                vec![],
            );
        }
        if req.path.contains("/api/refund/") {
            return (200, json!({ "status": "ok", "info": "refunded" }).to_string(), vec![]);
        }
        // Emby endpoints
        if req.method == "POST" && req.path.contains("/Users/New") {
            return (
                200,
                json!({ "Id": "emby_new_42", "Name": "newbuyer" }).to_string(),
                vec![],
            );
        }
        if req.method == "POST" && req.path.ends_with("/Password") {
            return (204, String::new(), vec![]);
        }
        if req.method == "POST" && req.path.ends_with("/Policy") {
            if fail_policy_clone.load(Ordering::SeqCst) > 0 {
                return (500, r#"{"error":"policy boom"}"#.into(), vec![]);
            }
            return (204, String::new(), vec![]);
        }
        if req.method == "DELETE" && req.path.contains("/Users/") {
            return (204, String::new(), vec![]);
        }
        (200, "{}".into(), vec![])
    }))
    .await;

    // 1. AES-256-GCM provisioning roundtrip + wrong key rejection
    let k1 = derive_provisioning_key(b"master-secret-key-1").unwrap();
    let k2 = derive_provisioning_key(b"master-secret-key-2").unwrap();
    let payload = ProvisioningPayload {
        username: "newbuyer".into(),
        password: "S3cure!Password".into(),
        email: "buyer@example.com".into(),
    };
    let enc = encrypt_provisioning_payload(&k1, &payload).unwrap();
    let dec = decrypt_provisioning_payload(&k1, &enc).unwrap();
    assert_eq!(dec.username, "newbuyer");
    assert_eq!(dec.password, "S3cure!Password");
    assert!(decrypt_provisioning_payload(&k2, &enc).is_err());

    // 2. XorPayClient live mock create/query/refund + alipays:// deeplink
    let xcfg = PaymentXorPayConfig {
        aid: "aid123".into(),
        app_secret: "sec456".into(),
        pay_type: "alipay".into(),
        api_base: mock_url.clone(),
        notify_base_url: "https://shop.example.com".into(),
        ..Default::default()
    };
    let xclient = XorPayClient::new(xcfg.clone());
    let created = xclient
        .create_order(&CreatePayRequest {
            order_id: "ORD1".into(),
            name: "月卡".into(),
            amount_cents: 1500,
            pay_type: "alipay".into(),
            notify_url: "https://shop.example.com/api/payment/notify/xorpay".into(),
            order_uid: "u-1".into(),
            more: String::new(),
            expire_seconds: 900,
        })
        .await
        .unwrap();
    assert_eq!(created.provider_order_id, "aoid_9001");
    assert!(created.pay_url.starts_with("alipays://"));
    assert!(alipay_deeplink("https://qr.alipay.com/abc").starts_with("alipays://"));
    assert_eq!(xclient.query_order("aoid_9001").await.unwrap().status, "paid");
    assert!(xclient.refund("aoid_9001", 1500).await.unwrap().success);

    // 3. PaymentService full integration with EconomyService + EmbyConfig + PaymentConfig
    let db = Database::open_in_memory().await.unwrap();
    let store = db.store();
    let eco = EconomyService::new(store.clone());
    eco.save_economy_settings(&EconomySettings::default())
        .await
        .unwrap();
    eco.ensure_user_account("u-inviter", "inviter").await.unwrap();
    eco.ensure_user_account("u-renew", "renewer").await.unwrap();

    let pcfg = PaymentConfig {
        enabled: true,
        provider: "xorpay".into(),
        xorpay: xcfg.clone(),
        refund_enabled: true,
        ..Default::default()
    };
    let emby_cfg = EmbyConfig {
        url: mock_url.clone(),
        api_key: "emby-key".into(),
        ..Default::default()
    };
    let pay = PaymentService::with_config(
        store.clone(),
        pcfg,
        Some(emby_cfg),
        "https://shop.example.com",
        b"master-secret-key-1",
    )
    .unwrap();

    pay.save_product(&PaymentProductRow {
        id: "prod_new".into(),
        name: "新号月卡".into(),
        description: String::new(),
        product_type: "plan_new".into(),
        price_cents: 2000,
        currency: "CNY".into(),
        duration_days: 30,
        group_id: String::new(),
        library_scope: "all".into(),
        badge: String::new(),
        features_json: "[]".into(),
        enabled: true,
        sort_order: 1,
        stock: 10,
        reserved: 0,
        sold: 0,
        per_user_limit: 0,
    })
    .await
    .unwrap();

    // 4. Create `plan_new` order -> encrypts provisioning payload -> strict notify rejects missing/wrong money
    let out_new = pay
        .create_order_full(&CreateOrderFullRequest {
            product_id: "prod_new".into(),
            emby_user_id: String::new(),
            emby_user_name: "newbuyer".into(),
            password: "S3cure!Password".into(),
            email: "buyer@example.com".into(),
            client_ip: "203.0.113.10".into(),
            points_used: 0,
            provider: "xorpay".into(),
            pay_type: "alipay".into(),
            call_gateway: true,
        })
        .await
        .unwrap();
    let new_order_id = out_new.summary.order_id.clone();
    let stored_enc: (String,) =
        sqlx::query_as("SELECT provisioning_payload_enc FROM payment_orders WHERE order_id = ?")
            .bind(&new_order_id)
            .fetch_one(store.pool())
            .await
            .unwrap();
    assert!(!stored_enc.0.is_empty());
    assert!(out_new.alipay_deeplink.starts_with("alipays://"));

    // Missing `money` in EPay notify MUST be rejected
    let mut bad_epay = BTreeMap::new();
    bad_epay.insert("out_trade_no".into(), new_order_id.clone());
    bad_epay.insert("trade_no".into(), "EP1".into());
    bad_epay.insert("trade_status".into(), "TRADE_SUCCESS".into());
    let ep_sig = sign_epay_params(&bad_epay, "epsec");
    bad_epay.insert("sign".into(), ep_sig);
    assert!(pay.handle_epay_notify(&bad_epay, "epsec").await.is_err());

    // Wrong `pay_price` in XorPay notify MUST be rejected
    let mut bad_xor = BTreeMap::new();
    bad_xor.insert("aoid".into(), "aoid_9001".into());
    bad_xor.insert("order_id".into(), new_order_id.clone());
    bad_xor.insert("pay_price".into(), "19.99".into());
    bad_xor.insert("pay_time".into(), "2026-12-26 10:00:00".into());
    bad_xor.insert(
        "sign".into(),
        sign_xorpay_callback(
            "aoid_9001",
            &new_order_id,
            "19.99",
            "2026-12-26 10:00:00",
            "sec456",
        ),
    );
    assert!(pay.handle_xorpay_notify(&bad_xor, "sec456").await.is_err());

    // 5. Late-payment CAS: upstream reports `expire` so order closes, then a LATE valid paid callback arrives!
    *remote_query_status.lock().unwrap() = "expire".into();
    sqlx::query("UPDATE payment_orders SET expires_at = '2020-01-01T00:00:00Z' WHERE order_id = ?")
        .bind(&new_order_id)
        .execute(store.pool())
        .await
        .unwrap();
    assert_eq!(pay.expire_unpaid_orders(10).await.unwrap(), 1);
    assert_eq!(
        pay.get_order(&new_order_id).await.unwrap().unwrap().pay_status,
        "closed"
    );

    let mut good_xor = BTreeMap::new();
    good_xor.insert("aoid".into(), "aoid_9001".into());
    good_xor.insert("order_id".into(), new_order_id.clone());
    good_xor.insert("pay_price".into(), "20.00".into());
    good_xor.insert("pay_time".into(), "2026-12-26 10:01:00".into());
    good_xor.insert(
        "sign".into(),
        sign_xorpay_callback(
            "aoid_9001",
            &new_order_id,
            "20.00",
            "2026-12-26 10:01:00",
            "sec456",
        ),
    );
    let notify_res = pay.handle_xorpay_notify(&good_xor, "sec456").await.unwrap();
    assert!(notify_res.transitioned);
    assert!(notify_res.late_payment, "late payment on closed order must be flagged");
    assert!(notify_res.granted, "late paid order must auto-grant Emby account");

    // Verify Emby user provisioned, provisioning_payload_enc wiped, cashback credited, events recorded
    let final_ord = pay.get_order(&new_order_id).await.unwrap().unwrap();
    assert_eq!(final_ord.emby_user_id, "emby_new_42");
    let wiped_enc: (String,) =
        sqlx::query_as("SELECT provisioning_payload_enc FROM payment_orders WHERE order_id = ?")
            .bind(&new_order_id)
            .fetch_one(store.pool())
            .await
            .unwrap();
    assert!(wiped_enc.0.is_empty());
    let events = store.list_payment_events_by_order(&new_order_id).await.unwrap();
    assert!(events.iter().any(|e| e.event_type == "late_paid"));
    assert!(events.iter().any(|e| e.event_type == "grant_succeeded"));

    // 6. Partial then full refund via `refund_order_full` calling XorPay refund + Emby revoke + clawback
    let part_ref = pay
        .refund_order_full(&RefundOrderRequest {
            order_id: new_order_id.clone(),
            amount_cents: 500,
            reason: "partial goodwill".into(),
            operator: "admin".into(),
            call_gateway: true,
            revoke_entitlement: false,
        })
        .await
        .unwrap();
    assert_eq!(part_ref.pay_status, "partial_refunded");
    assert!(part_ref.gateway_called);
    let full_ref = pay
        .refund_order_full(&RefundOrderRequest {
            order_id: new_order_id.clone(),
            amount_cents: 1500,
            reason: "full cancel".into(),
            operator: "admin".into(),
            call_gateway: true,
            revoke_entitlement: true,
        })
        .await
        .unwrap();
    assert_eq!(full_ref.pay_status, "refunded");
    assert_eq!(
        pay.get_order(&new_order_id).await.unwrap().unwrap().pay_status,
        "refunded"
    );

    // 7. `plan_new` Policy error MUST trigger Emby DELETE rollback
    fail_policy.store(1, Ordering::SeqCst);
    let out_rb = pay
        .create_order_full(&CreateOrderFullRequest {
            product_id: "prod_new".into(),
            emby_user_id: String::new(),
            emby_user_name: "rb_buyer".into(),
            password: "S3cure!Password".into(),
            email: "rb@example.com".into(),
            client_ip: "203.0.113.11".into(),
            points_used: 0,
            provider: "xorpay".into(),
            pay_type: "alipay".into(),
            call_gateway: false,
        })
        .await
        .unwrap();
    pay.mark_order_paid_strict(
        &out_rb.summary.order_id,
        "TRD_RB",
        Some(2000),
        "notify",
        "{}",
    )
    .await
    .unwrap();
    assert!(pay.grant_order(&out_rb.summary.order_id).await.is_err());
    assert!(
        calls
            .lock()
            .unwrap()
            .iter()
            .any(|r| r.method == "DELETE" && r.path.contains("/Users/emby_new_42")),
        "half-created Emby user must be rolled back via DELETE when Policy fails"
    );
    fail_policy.store(0, Ordering::SeqCst);

    // 8. PaymentReconciler: overdue unpaid order that upstream says `payed` must NOT be falsely closed!
    *remote_query_status.lock().unwrap() = "payed".into();
    pay.seed_default_products().await.unwrap();
    let rec_ord = pay
        .create_order(&CreateOrderRequest {
            product_id: "prod_month".into(),
            emby_user_id: "u-renew".into(),
            emby_user_name: "renewer".into(),
            provider: "xorpay".into(),
            pay_type: "alipay".into(),
            ..Default::default()
        })
        .await
        .unwrap();
    sqlx::query(
        "UPDATE payment_orders SET provider_order_id = 'aoid_reconcile', expires_at = '2020-01-01T00:00:00Z' WHERE order_id = ?",
    )
    .bind(&rec_ord.order_id)
    .execute(store.pool())
    .await
    .unwrap();
    let reconciler = PaymentReconciler::new(pay.clone());
    let rec_sum = reconciler.run_once().await.unwrap();
    assert!(rec_sum.paid_recovered >= 1);
    assert_eq!(
        pay.get_order(&rec_ord.order_id).await.unwrap().unwrap().pay_status,
        "paid"
    );

    // 9. Stock drift detection & repair + 17-col UTF-8 BOM formula-safe CSV
    sqlx::query("UPDATE payment_products SET reserved = 99 WHERE id = 'prod_new'")
        .execute(store.pool())
        .await
        .unwrap();
    let drifts = pay.detect_stock_drifts().await.unwrap();
    assert!(!drifts.is_empty());
    assert!(!pay.repair_stock_reservations().await.unwrap().is_empty());

    let csv = pay.export_reconcile_csv().await.unwrap();
    assert!(csv.starts_with('\u{feff}'), "CSV must begin with UTF-8 BOM");
    let header_line = csv.trim_start_matches('\u{feff}').lines().next().unwrap();
    assert_eq!(header_line.split(',').count(), 17, "CSV must have 17 columns");
    assert_eq!(csv_safe_cell("=CMD|' /C calc'!A0"), "'=CMD|' /C calc'!A0");
    assert_eq!(csv_safe_cell("@SUM(A1:A2)"), "'@SUM(A1:A2)");
}

#[tokio::test]
async fn p0_12_economy_v2_non_destructive_seed_pbkdf2_portal_grace_worker_and_redpacket() {
    let (emby_url, calls) = spawn_http_mock(Arc::new(|req| {
        if req.method == "POST" && req.path.contains("/Policy") {
            return (204, String::new(), vec![]);
        }
        if req.path.contains("/Users/AuthenticateByName") {
            return (401, r#"{"error":"user disabled"}"#.into(), vec![]);
        }
        (200, "{}".into(), vec![])
    }))
    .await;

    let db = Database::open_in_memory().await.unwrap();
    let store = db.store();
    let eco = EconomyService::with_emby(
        store.clone(),
        EmbyConfig {
            url: emby_url,
            api_key: "key".into(),
            ..Default::default()
        },
    );

    // 1. Default economy_settings_v2 values
    let settings = eco.get_economy_settings().await.unwrap();
    assert_eq!(settings.points_per_yuan, 10);
    assert_eq!(settings.max_points_discount_pct, 25);
    assert_eq!(settings.unban_buffer_days, 3);
    eco.save_economy_settings(&settings).await.unwrap();

    // 2. Non-destructive shop seeding preserves admin price edits
    assert_eq!(eco.seed_default_shop_items().await.unwrap(), 4);
    sqlx::query("UPDATE points_shop_items SET cost_granules = 777 WHERE id = 'shop_renew_7d'")
        .execute(store.pool())
        .await
        .unwrap();
    let _ = eco.seed_default_shop_items().await.unwrap();
    let items = eco.list_shop_items(true).await.unwrap();
    let renew_item = items.iter().find(|i| i.id == "shop_renew_7d").unwrap();
    assert_eq!(renew_item.cost_granules, 777, "seed_default_shop_items must NOT overwrite admin price");

    // 3. Check-in calendar + 5% fee user red packet + case-insensitive claim
    eco.ensure_user_account("u-alice", "alice").await.unwrap();
    eco.ensure_user_account("u-bob", "bob").await.unwrap();
    let ci = eco.daily_checkin_detailed("u-alice", "alice").await.unwrap();
    assert!(!ci.already_checked_in);
    let cal = eco.get_checkin_calendar("u-alice", 7).await.unwrap();
    assert_eq!(cal.days.len(), 7);

    eco.admin_airdrop(&["u-alice".into()], 1000, "seed", "admin")
        .await
        .unwrap();
    let bal_before_rp = eco.ensure_user_account("u-alice", "alice").await.unwrap().granules;
    let (rp, bal_after_rp) = eco
        .create_user_red_packet(
            "u-alice",
            "alice",
            &CreateUserRedPacketRequest {
                code: "LowerCode99".into(),
                title: "发红包".into(),
                split_mode: "fixed".into(),
                total_granules: 100,
                max_claims: 2,
                expire_hours: 24,
                note: String::new(),
            },
        )
        .await
        .unwrap();
    // 100 + 5% fee = 105 deducted
    assert_eq!(bal_before_rp - bal_after_rp, 105);
    // Case-insensitive claim works!
    let claimed = eco
        .claim_coupon("u-bob", &rp.code.to_ascii_lowercase())
        .await
        .unwrap();
    assert_eq!(claimed.reward_granules, 50);

    // 4. Temp perks (`ip_boost_temp`, `group_trial`) write active + expires_at + revert_payload_json,
    //    and GraceWorker auto-reverts them after expiry!
    sqlx::query(
        "INSERT INTO emby_user_groups (id, name, created_at, updated_at) VALUES ('grp_trial', 'Trial', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')",
    )
    .execute(store.pool())
    .await
    .unwrap();
    eco.save_shop_item(&crate::economy::PointsShopItemRow {
        id: "shop_temp_ip".into(),
        name: "临时IP".into(),
        description: String::new(),
        item_type: ITEM_TYPE_IP_BOOST_TEMP.into(),
        cost_granules: 20,
        duration_days: 7,
        ip_delta: 2,
        group_id: String::new(),
        valid_days: 0,
        stock: -1,
        sold: 0,
        per_user_limit: 0,
        badge: String::new(),
        features_json: "[]".into(),
        enabled: true,
        sort_order: 10,
        created_at: String::new(),
        updated_at: String::new(),
    })
    .await
    .unwrap();
    eco.save_shop_item(&crate::economy::PointsShopItemRow {
        id: "shop_trial_grp".into(),
        name: "体验组".into(),
        description: String::new(),
        item_type: ITEM_TYPE_GROUP_TRIAL.into(),
        cost_granules: 20,
        duration_days: 7,
        ip_delta: 0,
        group_id: "grp_trial".into(),
        valid_days: 0,
        stock: -1,
        sold: 0,
        per_user_limit: 0,
        badge: String::new(),
        features_json: "[]".into(),
        enabled: true,
        sort_order: 11,
        created_at: String::new(),
        updated_at: String::new(),
    })
    .await
    .unwrap();

    let (ord_ip, _) = eco.redeem_shop_item_by_id("u-alice", "shop_temp_ip").await.unwrap();
    let (ord_grp, _) = eco.redeem_shop_item_by_id("u-alice", "shop_trial_grp").await.unwrap();
    assert_eq!(ord_ip.status, REDEEM_STATUS_ACTIVE);
    assert_eq!(ord_grp.status, REDEEM_STATUS_ACTIVE);
    assert_eq!(eco.ensure_user_account("u-alice", "alice").await.unwrap().ip_threshold, 2);

    // Backdate perk expiries -> run GraceWorker -> both perks auto-reverted!
    sqlx::query("UPDATE points_redeem_orders SET expires_at = '2020-01-01T00:00:00Z' WHERE id IN (?, ?)")
        .bind(&ord_ip.id)
        .bind(&ord_grp.id)
        .execute(store.pool())
        .await
        .unwrap();

    // 5. GraceWorker: expired user with 0 granules -> immediately disabled on Emby + ban state written
    eco.ensure_user_account("u-grace", "graceuser").await.unwrap();
    eco.set_portal_password("u-grace", "MyPortalPass!9").await.unwrap();
    let expired_ts = (Utc::now() - ChronoDuration::days(2)).to_rfc3339();
    sqlx::query("UPDATE emby_user_accounts SET expires_at = ?, granules = 0 WHERE emby_user_id = 'u-grace'")
        .bind(&expired_ts)
        .execute(store.pool())
        .await
        .unwrap();

    let worker = GraceWorker::new(eco.clone(), Duration::from_secs(3600));
    let summary = worker.run_now().await.unwrap();
    assert!(summary.temp_perks_reverted >= 2);
    assert!(summary.auto_banned >= 1);
    assert_eq!(eco.ensure_user_account("u-alice", "alice").await.unwrap().ip_threshold, 0);
    let (rev_st,): (String,) =
        sqlx::query_as("SELECT status FROM points_redeem_orders WHERE id = ?")
            .bind(ord_ip.id)
            .fetch_one(store.pool())
            .await
            .unwrap();
    assert_eq!(rev_st, REDEEM_STATUS_REVERTED);

    let (ban_reason,): (String,) =
        sqlx::query_as("SELECT reason FROM emby_user_ban_states WHERE emby_user_id = 'u-grace'")
            .fetch_one(store.pool())
            .await
            .unwrap();
    assert_eq!(ban_reason, BAN_REASON_EXPIRED_GRACE);
    assert!(calls
        .lock()
        .unwrap()
        .iter()
        .any(|r| r.path.contains("/Users/u-grace/Policy") && r.body.contains("\"IsDisabled\":true")));

    // 6. PBKDF2 `/my` portal fallback login succeeds even when Emby returns 401 (user disabled)!
    let auth = eco
        .authenticate_portal_user("graceuser", "MyPortalPass!9")
        .await
        .unwrap();
    assert_eq!(auth.emby_user_id, "u-grace");
    assert!(auth.via_fallback);
    assert!(eco
        .authenticate_portal_user("graceuser", "WrongPass")
        .await
        .is_err());

    // 7. Self-unban applies `unban_buffer_days` (3 days) and re-enables user on Emby
    eco.admin_airdrop(&["u-grace".into()], 500, "topup", "admin")
        .await
        .unwrap();
    let unban = eco.self_unban_detailed("u-grace", "graceuser").await.unwrap();
    assert_eq!(unban.buffer_days, 3);
    assert!(eco.ensure_user_account("u-grace", "graceuser").await.unwrap().enabled);

    let infl = eco.inflation_stats().await.unwrap();
    assert!(infl.total_supply > 0);
}

// =============================================================================
// 3. P0-09 MediaSegments Injection, Multi-Source Complement, Negative Cache & Circuit Breaker
// =============================================================================

#[tokio::test]
async fn p0_09_segments_ticks_injection_complementary_backfill_and_persistent_circuit_breaker() {
    let todb_mode = Arc::new(AtomicUsize::new(0)); // 0=ok, 1=404, 2=401, 3=429
    let mode_clone = todb_mode.clone();

    let (mock_url, calls) = spawn_http_mock(Arc::new(move |req| {
        if req.path.starts_with("/emby/Items") {
            return (
                200,
                json!({
                    "Items": [{
                        "Id": "ep-101",
                        "Type": "Episode",
                        "Name": "E01",
                        "SeriesId": "ser-1",
                        "SeriesName": "Severance",
                        "ParentIndexNumber": 1,
                        "IndexNumber": 1,
                        "ProviderIds": {
                            "Imdb": "tt11280740",
                            "Tmdb": "95396",
                            "Tvdb": "778899"
                        }
                    }]
                })
                .to_string(),
                vec![],
            );
        }
        if req.path.starts_with("/introdb/segments") {
            if mode_clone.load(Ordering::SeqCst) == 1 {
                return (404, String::new(), vec![]);
            }
            return (
                200,
                json!({ "intro": { "start_sec": 10.0, "end_sec": 95.0, "confidence": 0.96 } })
                    .to_string(),
                vec![],
            );
        }
        if req.path.starts_with("/todb/v4/media") {
            match mode_clone.load(Ordering::SeqCst) {
                0 => {
                    assert_eq!(
                        req.headers.get("authorization").map(String::as_str),
                        Some("Bearer secret-todb-key")
                    );
                    assert!(req.path.contains("tvdbId=778899"));
                    return (
                        200,
                        json!({
                            "credits": [{ "start_ms": 2400000, "end_ms": null, "confidence": 0.9 }]
                        })
                        .to_string(),
                        vec![],
                    );
                }
                1 => return (404, String::new(), vec![]),
                2 => return (401, r#"{"error":"bad key"}"#.into(), vec![]),
                _ => {
                    return (
                        429,
                        r#"{"error":"slow down"}"#.into(),
                        vec![("Retry-After".into(), "900".into())],
                    );
                }
            }
        }
        (404, String::new(), vec![])
    }))
    .await;

    let db = Database::open_in_memory().await.unwrap();
    let store = db.store();
    let seg_cfg = MediaSegmentsConfig {
        enabled: true,
        introdb_enabled: true,
        introdb_base_url: format!("{mock_url}/introdb"),
        todb_enabled: true,
        theintrodb_base_url: format!("{mock_url}/todb"),
        todb_api_key: "secret-todb-key".into(),
        merge_chapters: true,
        ..Default::default()
    };
    let svc = MediaSegmentsService::new(store.clone())
        .with_config(seg_cfg, None)
        .with_emby_config(EmbyConfig {
            url: mock_url.clone(),
            api_key: "emby-key".into(),
            ..Default::default()
        });
    let worker = MediaSegmentBackfillWorker::new(svc.clone());

    // Manual segment with end_ms = -1 MUST be rejected (never store -1)
    assert!(svc
        .save_manual_segment(&MediaSegmentRow {
            id: 0,
            item_id: "ep-bad".into(),
            segment_type: "credits".into(),
            series_id: String::new(),
            series_key: String::new(),
            series_name: String::new(),
            episode_name: String::new(),
            imdb_id: String::new(),
            tmdb_id: 0,
            season_number: 1,
            episode_number: 1,
            start_ms: 2_400_000,
            end_ms: -1,
            source: "manual".into(),
            confidence: 1.0,
            status: "ok".into(),
            anomaly_reason: String::new(),
            checked_at: String::new(),
            created_at: String::new(),
            updated_at: String::new(),
        })
        .await
        .is_err());

    // 1. Multi-source complementary backfill: IntroDB provides Intro + TODB provides open-ended Credits
    let meta = SegmentItemMeta {
        item_id: "ep-101".into(),
        item_type: "Episode".into(),
        series_id: "ser-1".into(),
        series_key: "tmdb:95396".into(),
        series_name: "Severance".into(),
        episode_name: "E01".into(),
        imdb_id: "tt11280740".into(),
        tmdb_id: 95396,
        tvdb_id: 778899,
        season_number: 1,
        episode_number: 1,
        run_time_ms: 0,
    };
    worker.enqueue(&meta, "test", 10, true).await.unwrap();
    let outcome = worker.process_one().await.unwrap().unwrap();
    assert_eq!(outcome.status, "done");
    assert_eq!(outcome.saved_segments, 2);

    // Inject Emby /MediaSegments/{id} -> converts ms * 10_000 to Ticks and merges upstream Recap
    let upstream = json!({
        "Items": [{
            "Id": "up-1",
            "ItemId": "ep-101",
            "Type": "Recap",
            "StartTicks": 0,
            "EndTicks": 80_000_000_i64
        }]
    });
    let (resp, resolved) = svc.inject_emby_media_segments(&meta, &upstream).await.unwrap();
    assert_eq!(resp.total_record_count, 3);
    assert_eq!(resolved.source_tag, "merged");
    let intro = resp.items.iter().find(|i| i.segment_type == "Intro").unwrap();
    assert_eq!(intro.start_ticks, 10_000 * TICKS_PER_MILLISECOND);
    assert_eq!(intro.end_ticks, 95_000 * TICKS_PER_MILLISECOND);
    let credits = resp.items.iter().find(|i| i.segment_type == "Outro").unwrap();
    assert_eq!(
        credits.end_ticks,
        (2_400_000 + SYNTHETIC_CREDITS_DURATION_MS) * TICKS_PER_MILLISECOND
    );

    // Inject Chapters into Emby /Items list response
    let mut items_list = json!({
        "Items": [{ "Id": "ep-101", "Chapters": [] }]
    });
    let segs_for_inject: Vec<ResolvedSegment> = resolved.segments.clone();
    assert!(inject_emby_items_list_chapters(&mut items_list, |_| {
        segs_for_inject.clone()
    }));
    let chapters = items_list["Items"][0]["Chapters"].as_array().unwrap();
    assert!(chapters.iter().any(|c| c["MarkerType"] == "IntroStart"));
    assert!(chapters.iter().any(|c| c["MarkerType"] == "CreditsStart"));
    // Also verify standalone inject_emby_chapters
    let mut single_item = json!({ "Id": "ep-101" });
    assert!(inject_emby_chapters(&mut single_item, &resolved.segments));

    // 2. Clean 404 from both sources -> writes `missing` negative cache row
    todb_mode.store(1, Ordering::SeqCst);
    let miss_meta = SegmentItemMeta {
        item_id: "ep-miss".into(),
        ..meta.clone()
    };
    let miss_res = svc.fetch_episode_segments(&miss_meta).await;
    let (saved, wrote_missing) = svc.persist_fetch_result(&miss_meta, &miss_res).await.unwrap();
    assert!(!saved && wrote_missing);
    let rows = store.get_media_segments("ep-miss").await.unwrap();
    assert_eq!(rows[0].status, STATUS_MISSING);
    let res_after = svc.resolve_for_item(&miss_meta, &[]).await.unwrap();
    assert!(!res_after.needs_backfill, "fresh missing negative cache must suppress re-enqueue");

    // 3. Persistent tiered circuit breaker: 401 -> 30m auth window; transient does NOT shorten it
    let now = Utc::now();
    let st_auth = svc
        .record_circuit_failure(SOURCE_TODB, 401, "unauthorized", None, now)
        .await
        .unwrap();
    assert_eq!(st_auth.category, CIRCUIT_CATEGORY_AUTH);
    assert!(!svc.allow_source(SOURCE_TODB, now).await);

    let st_after_transient = svc
        .record_circuit_failure(SOURCE_TODB, 500, "transient", None, now)
        .await
        .unwrap();
    assert_eq!(
        st_after_transient.open_until, st_auth.open_until,
        "concurrent transient failure must NEVER shorten an active 30m auth circuit"
    );

    let st_rl = svc
        .record_circuit_failure(
            SOURCE_INTRODB,
            429,
            "too many requests",
            Some(Duration::from_secs(900)),
            now,
        )
        .await
        .unwrap();
    assert_eq!(st_rl.category, CIRCUIT_CATEGORY_RATE_LIMIT);
    assert!(svc.status().await.unwrap().open_circuits.len() >= 2);
    svc.reset_circuit_persistent(SOURCE_TODB).await.unwrap();
    assert!(svc.allow_source(SOURCE_TODB, now).await);
    assert!(!calls.lock().unwrap().is_empty());
}

// =============================================================================
// 4. P0-07 HexPool Security, Gateway Client & Loopback WS Reverse Tunnel
// =============================================================================

#[tokio::test]
async fn p0_07_hexpool_security_gateway_client_and_ws_reverse_tunnel_roundtrip() {
    // 1. Strict wire checks
    let resp_json = serde_json::to_string(&ChallengeResponse {
        request_id: "r1".into(),
        ok: true,
        sha1: "A".repeat(40),
        sign_check: "0-1023".into(),
        sign_val: "B".repeat(40),
        holder_node_alias: "node-a".into(),
        bytes_read: 1024,
        error_code: String::new(),
        error_msg: String::new(),
    })
    .unwrap();
    assert!(!resp_json.contains("pick_code"), "P0-07: ChallengeResponse must NEVER serialize pick_code");
    assert!(validate_sign_check("0-262144", 1_000_000).is_err(), "range > 256 KiB rejected");
    assert!(validate_sign_check("0-100", 100).is_err(), "end >= file_size rejected");
    assert!(validate_sha1("ZZZZ").is_err());

    // Callback secret MUST NOT accept webhook_api_key
    let cfg = HexPoolConfig {
        callback_secret: "real-callback-secret".into(),
        ..Default::default()
    };
    let wrong_sig = compute_webhook_signature("webhook-api-key-not-allowed", 1_700_000_000, b"{}");
    assert!(verify_webhook_signature_at(&cfg, "1700000000", &wrong_sig, b"{}", 1_700_000_000).is_err());
    let right_sig = compute_webhook_signature("real-callback-secret", 1_700_000_000, b"{}");
    assert!(verify_webhook_signature_at(&cfg, "1700000000", &right_sig, b"{}", 1_700_000_000).is_ok());

    // 2. Mock Federation Gateway HTTP endpoints
    let (gw_url, gw_calls) = spawn_http_mock(Arc::new(|req| {
        if req.path.ends_with("/nodes/apply") {
            return (
                200,
                json!({ "node_id": "n-1", "status": "pending", "apply_secret": "asec" }).to_string(),
                vec![],
            );
        }
        if req.path.ends_with("/resources/batch-upsert") {
            assert!(
                !req.body.contains("pick_code"),
                "P0-07: publish_batch must NEVER transmit pick_code to federation gateway"
            );
            return (200, json!({ "upserted": 1, "skipped": 0 }).to_string(), vec![]);
        }
        if req.path.ends_with("/resources/batch-delete") {
            return (200, json!({ "deleted": 1 }).to_string(), vec![]);
        }
        if req.path.starts_with("/hexpool/v1/resources") {
            return (
                200,
                json!({
                    "items": [{ "sha1": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "file_size": 1024, "file_name": "Dune.mkv" }],
                    "total": 1,
                    "page": 1,
                    "page_size": 20
                })
                .to_string(),
                vec![],
            );
        }
        (200, "{}".into(), vec![])
    }))
    .await;

    let gw = HexPoolGatewayClient::new(&gw_url, "tok-123");
    let applied = gw
        .apply(&ApplyNodeRequest {
            node_name: "my-node".into(),
            ..Default::default()
        })
        .await
        .unwrap();
    assert_eq!(applied.node_id, "n-1");

    let row = HexPoolPublishedFileRow {
        id: 0,
        driver_name: "115".into(),
        sha1: "A".repeat(40),
        file_size: 4096,
        file_name: "Dune.mkv".into(),
        file_path: "/Movies/Dune.mkv".into(),
        pick_code: "SECRET_PICK_CODE".into(),
        media_type: "movie".into(),
        tmdb_id: 438631,
        tmdb_title: "Dune".into(),
        tmdb_year: 2021,
        season: 0,
        episode: 0,
        quality: "2160p".into(),
        source: "WEB-DL".into(),
        video_codec: "HEVC".into(),
        publish_origin: "strm".into(),
        enabled: true,
        user_disabled: false,
        updated_at: String::new(),
    };
    let up = gw.publish_batch(&[ResourceMetadata::from(&row)]).await.unwrap();
    assert_eq!(up.upserted, 1);
    let browsed = gw
        .browse_remote(&BrowseQuery {
            q: "Dune".into(),
            ..Default::default()
        })
        .await
        .unwrap();
    assert_eq!(browsed.total, 1);
    let del = gw.unpublish_batch(&["A".repeat(40)]).await.unwrap();
    assert_eq!(del.deleted, 1);
    assert_eq!(gw_calls.lock().unwrap().len(), 4);

    // 3. Real loopback WebSocket reverse tunnel test (`HexPoolTunnelClient`)
    let db = Database::open_in_memory().await.unwrap();
    let hp = HexPoolService::new(db.store(), Pool115::new(AccountBudgetRegistry::new()));
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let ws_addr = listener.local_addr().unwrap();

    let server_task = tokio::spawn(async move {
        let (stream, _) = listener.accept().await.unwrap();
        let mut ws = tokio_tungstenite::accept_async(stream).await.unwrap();

        // Send ping -> expect pong
        let ping = serde_json::to_string(&WsMessage {
            msg_type: WS_TYPE_PING.into(),
            ts: 123,
            ..Default::default()
        })
        .unwrap();
        ws.send(WsFrame::Text(ping.into())).await.unwrap();
        let pong_raw = ws.next().await.unwrap().unwrap().into_text().unwrap();
        let pong: WsMessage = serde_json::from_str(&pong_raw).unwrap();
        assert_eq!(pong.msg_type, WS_TYPE_PONG);

        // Send oversized range challenge -> expect INVALID_RANGE with NO pick_code
        let bad_req = serde_json::to_string(&WsMessage {
            msg_type: WS_TYPE_CHALLENGE_REQ.into(),
            request_id: "req-big".into(),
            sha1: "A".repeat(40),
            sign_check: "0-300000".into(),
            ..Default::default()
        })
        .unwrap();
        ws.send(WsFrame::Text(bad_req.into())).await.unwrap();
        let r1_raw = ws.next().await.unwrap().unwrap().into_text().unwrap();
        assert!(!r1_raw.contains("pick_code"));
        let r1: WsMessage = serde_json::from_str(&r1_raw).unwrap();
        assert_eq!(r1.msg_type, WS_TYPE_CHALLENGE_RESP);
        assert!(!r1.ok);
        assert_eq!(r1.error_code, ERR_CODE_INVALID_RANGE);

        // Send valid-range unshared SHA1 -> expect NOT_SHARED
        let unshared = serde_json::to_string(&WsMessage {
            msg_type: WS_TYPE_CHALLENGE_REQ.into(),
            request_id: "req-unshared".into(),
            sha1: "B".repeat(40),
            sign_check: "0-1023".into(),
            ..Default::default()
        })
        .unwrap();
        ws.send(WsFrame::Text(unshared.into())).await.unwrap();
        let r2_raw = ws.next().await.unwrap().unwrap().into_text().unwrap();
        let r2: WsMessage = serde_json::from_str(&r2_raw).unwrap();
        assert_eq!(r2.error_code, ERR_CODE_NOT_SHARED);
        let _ = ws.close(None).await;
    });

    let tunnel = HexPoolTunnelClient::new(hp, &format!("http://{ws_addr}"), "node-tok-9")
        .unwrap()
        .with_timings(
            Duration::from_secs(60),
            Duration::from_millis(20),
            Duration::from_millis(50),
        );
    let (_tx, mut rx) = watch::channel(false);
    let _ = tunnel.run_once(&mut rx).await;
    server_task.await.unwrap();

    // Direct ChallengeRequest validation check
    let db2 = Database::open_in_memory().await.unwrap();
    let hp2 = HexPoolService::new(db2.store(), Pool115::new(AccountBudgetRegistry::new()));
    let err_resp = hp2
        .handle_challenge_protocol(&ChallengeRequest {
            request_id: "req-exp".into(),
            sha1: "A".repeat(40),
            sign_check: "0-511".into(),
            deadline_unix: 1,
            ..Default::default()
        })
        .await;
    assert_eq!(err_resp.error_code, crate::hexpool::ERR_CODE_DEADLINE_EXCEEDED);
}

// =============================================================================
// 5. P0-17 FileManager (Symlink Escape, Bridge Copy, Search), CookieSync & Notification
// =============================================================================

type UploadedList = Arc<Mutex<Vec<(String, Vec<u8>)>>>;

struct MockBridgeDriver {
    download_url: String,
    uploaded: UploadedList,
}

#[async_trait]
impl StorageDriver for MockBridgeDriver {
    fn kind(&self) -> VfsKind {
        VfsKind::WebDav
    }
    fn account_name(&self) -> &str {
        "mockcloud"
    }
    async fn get_dir_by_path(&self, path: &str) -> Result<VfsFile> {
        Ok(VfsFile {
            id: path.to_owned(),
            name: path.to_owned(),
            path: path.to_owned(),
            is_dir: true,
            ..Default::default()
        })
    }
    async fn list_dir(&self, _dir_id: &str) -> Result<Vec<VfsFile>> {
        Ok(vec![VfsFile {
            id: "c1".into(),
            name: "Severance.S01E01.mkv".into(),
            path: "/Severance.S01E01.mkv".into(),
            size: 16,
            ..Default::default()
        }])
    }
    async fn list_flat_tree(&self, _d: &str, _r: &str, _t: Option<u8>) -> Result<Vec<VfsFile>> {
        Ok(vec![])
    }
    async fn resolve_download(&self, _pc: &str, _ua: &str) -> Result<DownloadInfo> {
        Ok(DownloadInfo {
            url: self.download_url.clone(),
            headers: HashMap::new(),
            file_name: "sample.bin".into(),
            file_size: 15,
            pick_code: String::new(),
        })
    }
    async fn mkdir(&self, _p: &str, _n: &str) -> Result<String> {
        Ok("/new".into())
    }
    async fn move_files(&self, _d: &str, _ids: &[String]) -> Result<()> {
        Ok(())
    }
    async fn batch_rename(&self, _r: &HashMap<String, String>) -> Result<()> {
        Ok(())
    }
    async fn delete_files(&self, _ids: &[String]) -> Result<()> {
        Ok(())
    }
    async fn upload_file(
        &self,
        local_path: &Path,
        _dir_id: &str,
        remote_name: &str,
    ) -> Result<UploadOutcome> {
        let data = std::fs::read(local_path).unwrap();
        let size = data.len() as i64;
        self.uploaded
            .lock()
            .unwrap()
            .push((remote_name.to_owned(), data));
        Ok(UploadOutcome {
            file_name: remote_name.to_owned(),
            file_size: size,
            sha1: String::new(),
            remote_dir_id: _dir_id.to_owned(),
            pick_code: Some("pc-up".into()),
            rapid: false,
        })
    }
    async fn list_changes(&self, _o: usize, _l: usize) -> Result<Vec<BehaviorEvent>> {
        Ok(vec![])
    }
    async fn space_info(&self) -> Result<SpaceInfo> {
        Ok(SpaceInfo::default())
    }
}

#[tokio::test]
async fn p0_17_filemanager_symlink_escape_guard_bridge_copy_and_cross_driver_search() {
    let tmp = external_temp_dir();
    let root_a = tmp.path().join("root_a");
    let outside = tmp.path().join("outside_secret");
    std::fs::create_dir_all(&root_a).unwrap();
    std::fs::create_dir_all(&outside).unwrap();
    std::fs::write(outside.join("secret.txt"), b"top-secret").unwrap();
    std::fs::write(root_a.join("movie_severance.mkv"), b"video-bytes").unwrap();

    // Create symlink inside root_a pointing outside root_a
    #[cfg(unix)]
    std::os::unix::fs::symlink(outside.join("secret.txt"), root_a.join("escape_link")).unwrap();

    let lfm = LocalFileManager::new(&[LocalRootConfig {
        name: "media".into(),
        path: root_a.to_string_lossy().into_owned(),
        ..Default::default()
    }])
    .unwrap();

    // Path traversal & symlink escape MUST be strictly blocked
    assert!(lfm.resolve_item_path("media", "../outside_secret/secret.txt").is_err());
    #[cfg(unix)]
    {
        assert!(lfm.resolve_item_path("media", "escape_link").is_err());
        assert!(lfm.copy("media", &["escape_link".into()], "").is_err());
    }

    // Listing skips escaped symlink and filters `?query=`
    let filtered = lfm.list("media", "", "severance").unwrap();
    assert_eq!(filtered.len(), 1);
    assert_eq!(filtered[0].name, "movie_severance.mkv");

    // Local mkdir + move + rename work safely inside root
    lfm.mkdir("media", "", "sub").unwrap();
    lfm.move_paths("media", &["movie_severance.mkv".into()], "sub")
        .unwrap();
    assert!(root_a.join("sub").join("movie_severance.mkv").exists());

    // Bridge copy: Cloud -> Local and Local -> Cloud with progress & cancellation
    let (dl_url, _) = spawn_http_mock(Arc::new(|_| {
        (
            200,
            "hello-bridge-15".into(),
            vec![("Content-Type".into(), "application/octet-stream".into())],
        )
    }))
    .await;

    let uploaded = Arc::new(Mutex::new(Vec::new()));
    let registry = DriverRegistry::new();
    registry.register(
        "cloud_a",
        Arc::new(MockBridgeDriver {
            download_url: format!("{dl_url}/sample.bin"),
            uploaded: uploaded.clone(),
        }),
    );
    let db = Database::open_in_memory().await.unwrap();
    let fm = FileManagerService::new(registry, db.store());
    fm.set_local_roots(&[LocalRootConfig {
        name: "media".into(),
        path: root_a.to_string_lossy().into_owned(),
        ..Default::default()
    }])
    .unwrap();

    let mut progress_events: Vec<TransferProgress> = Vec::new();
    let res = fm
        .bridge_copy(
            &TransferEndpoint::Cloud {
                storage: "cloud_a".into(),
                path: "/sample.bin".into(),
                pick_code: String::new(),
                file_name: "copied.bin".into(),
            },
            &TransferEndpoint::Local {
                root: "media".into(),
                path: "".into(),
            },
            Some(tmp.path()),
            None,
            Some(|p| progress_events.push(p)),
        )
        .await
        .unwrap();
    assert_eq!(res.bytes_copied, 15);
    assert!(!progress_events.is_empty());
    assert_eq!(std::fs::read(root_a.join("copied.bin")).unwrap(), b"hello-bridge-15");

    // Cancelled bridge copy aborts cleanly
    let cancel = TransferCancelToken::new();
    cancel.cancel();
    let cancelled_res = fm
        .bridge_copy::<fn(TransferProgress)>(
            &TransferEndpoint::Local {
                root: "media".into(),
                path: "copied.bin".into(),
            },
            &TransferEndpoint::Cloud {
                storage: "cloud_a".into(),
                path: "/Inbox".into(),
                pick_code: String::new(),
                file_name: "up.bin".into(),
            },
            None,
            Some(&cancel),
            None,
        )
        .await
        .unwrap();
    assert!(cancelled_res.cancelled);

    // Local -> Cloud bridge copy succeeds
    let up_res = fm
        .bridge_copy::<fn(TransferProgress)>(
            &TransferEndpoint::Local {
                root: "media".into(),
                path: "copied.bin".into(),
            },
            &TransferEndpoint::Cloud {
                storage: "cloud_a".into(),
                path: "/Inbox".into(),
                pick_code: String::new(),
                file_name: "up.bin".into(),
            },
            None,
            None,
            None,
        )
        .await
        .unwrap();
    assert_eq!(up_res.files_copied, 1);
    assert_eq!(uploaded.lock().unwrap()[0].0, "up.bin");
    assert_eq!(uploaded.lock().unwrap()[0].1, b"hello-bridge-15");

    // Cross-driver `?query=` search finds hits across cloud + local
    let hits = fm.search_all_drivers("severance", 10).await.unwrap();
    assert!(hits.iter().any(|h| h.storage == "cloud_a"));
    let local_hits = fm.search_all_drivers("copied", 10).await.unwrap();
    assert!(local_hits.iter().any(|h| h.storage == "local:media"));
}

#[tokio::test]
async fn notification_serverchan3_redaction_bark_post_webhook_tpl_wecom_coalescer_and_throttle() {
    let token_calls = Arc::new(AtomicUsize::new(0));
    let token_cnt = token_calls.clone();
    let (mock_url, calls) = spawn_http_mock(Arc::new(move |req| {
        if req.path.starts_with("/cgi-bin/gettoken") {
            token_cnt.fetch_add(1, Ordering::SeqCst);
            return (
                200,
                json!({ "errcode": 0, "errmsg": "ok", "access_token": "tok_cached_1", "expires_in": 7200 })
                    .to_string(),
                vec![],
            );
        }
        if req.path.starts_with("/cgi-bin/message/send") {
            return (200, json!({ "errcode": 0, "errmsg": "ok" }).to_string(), vec![]);
        }
        (200, json!({ "ok": true }).to_string(), vec![])
    }))
    .await;

    let db = Database::open_in_memory().await.unwrap();
    let svc = NotificationService::new()
        .with_store(db.store())
        .with_serverchan_base_override(&mock_url);

    assert_eq!(
        serverchan3_endpoint("12345", "sctp12345txyz"),
        "https://12345.push.ft07.com/send/sctp12345txyz.send"
    );

    let secret_body = "资源 https://115.com/s/sw123abc?password=9988 提取码: abcd magnet:?xt=urn:btih:0123456789abcdef";

    // 1. GoNotificationConfig dispatching Bark POST JSON + Custom Template Webhook + ServerChan³ + WeCom App
    let go_cfg = GoNotificationConfig {
        enabled: true,
        channel_type: "all".into(),
        events: vec!["media_arrived".into()],
        barks: vec![BarkNotificationConfig {
            name: "my-bark".into(),
            enabled: true,
            url: format!("{mock_url}/bark-push"),
            ..Default::default()
        }],
        webhooks: vec![WebhookNotificationConfig {
            name: "my-hook".into(),
            enabled: true,
            url: format!("{mock_url}/hook"),
            body: r#"{"event_title":"{{title}}","msg":"{{content}}","src":"{{source}}"}"#.into(),
            ..Default::default()
        }],
        serverchans: vec![ServerChanNotificationConfig {
            name: "sc3".into(),
            enabled: true,
            uid: "88888".into(),
            sendkey: "sctp88888tkey".into(),
            tags: "Hexgate".into(),
            short: "short".into(),
            ..Default::default()
        }],
        wechat_work_apps: vec![WeChatWorkAppNotificationConfig {
            name: "wecom".into(),
            enabled: true,
            corp_id: "ww_corp".into(),
            agent_id: "1000002".into(),
            secret: "corp_sec".into(),
            proxy_url: mock_url.clone(),
            admin_users: "u1, u2".into(),
            ..Default::default()
        }],
        ..Default::default()
    };

    // Unsubscribed event is filtered out by `Notification.Events`
    assert!(!is_notification_event_enabled(&go_cfg, "other_event"));
    let filtered_cnt = svc
        .send_go_config(
            &go_cfg,
            Some("other_event"),
            &RichNotificationMessage {
                title: "Ignored".into(),
                content: "Ignored".into(),
                ..Default::default()
            },
        )
        .await
        .unwrap();
    assert_eq!(filtered_cnt, 0);

    // Subscribed event sends across all 4 channels with mandatory redaction
    let sent = svc
        .send_go_config(
            &go_cfg,
            Some("media_arrived"),
            &RichNotificationMessage {
                title: "入库通知".into(),
                content: secret_body.into(),
                link: "https://emby.example.com/item/1".into(),
                ..Default::default()
            },
        )
        .await
        .unwrap();
    assert_eq!(sent, 4);

    // Send a 2nd WeCom message -> token MUST be served from cache (still 1 gettoken call!)
    svc.send_wechat_work_app_to(
        &go_cfg.wechat_work_apps[0],
        "u1",
        &RichNotificationMessage {
            title: "Second".into(),
            content: "Cached token check".into(),
            ..Default::default()
        },
    )
    .await
    .unwrap();
    assert_eq!(token_calls.load(Ordering::SeqCst), 1, "WeCom access_token must be cached");

    // Legacy `NotificationChannel::Bark` also uses POST JSON + redaction
    svc.send(
        &NotificationChannel::Bark {
            endpoint: format!("{mock_url}/legacy-bark"),
        },
        &NotificationMessage {
            title: "Legacy".into(),
            body: secret_body.into(),
            throttle_key: None,
            throttle_secs: 0,
        },
    )
    .await
    .unwrap();

    let recorded = calls.lock().unwrap().clone();
    // Verify ZERO sensitive share links/magnets/passwords leaked across ANY channel body!
    for r in &recorded {
        assert!(!r.body.contains("sw123abc"), "115 share link leaked to {}", r.path);
        assert!(!r.body.contains("0123456789abcdef"), "magnet leaked to {}", r.path);
        assert!(!r.body.contains("abcd"), "extraction code leaked to {}", r.path);
    }
    assert!(recorded
        .iter()
        .any(|r| r.method == "POST" && r.path == "/bark-push" && r.body.contains("\"group\":\"Hexgate\"")));
    assert!(recorded
        .iter()
        .any(|r| r.method == "POST" && r.path == "/legacy-bark" && r.body.contains("\"title\":\"Legacy\"")));
    assert!(recorded
        .iter()
        .any(|r| r.method == "POST" && r.path == "/hook" && r.body.contains("\"src\":\"hexgate\"")));
    assert!(recorded
        .iter()
        .any(|r| r.method == "POST" && r.path == "/88888/send/sctp88888tkey.send"));
    assert!(recorded.iter().any(|r| {
        r.method == "POST"
            && r.path.starts_with("/cgi-bin/message/send")
            && r.body.contains("\"msgtype\":\"textcard\"")
            && r.body.contains("\"touser\":\"u1|u2\"")
    }));

    // 2. WeCom XML callback signature verification + AES-256-CBC decryption
    let aes_key = base64::engine::general_purpose::STANDARD_NO_PAD.encode([0x5au8; 32]);
    let (enc, sig) = encrypt_wechat_work_callback(
        "cb_tok",
        &aes_key,
        "ww_corp",
        "1700000123",
        "n42",
        "<xml><MsgType>text</MsgType><Content>ping</Content></xml>",
    )
    .unwrap();
    let xml = format!("<xml><Encrypt><![CDATA[{enc}]]></Encrypt></xml>");
    let payload_enc = extract_wechat_work_xml_encrypt(&xml).unwrap();
    let plain = decrypt_wechat_work_callback("cb_tok", &aes_key, &sig, "1700000123", "n42", &payload_enc)
        .unwrap();
    assert_eq!(plain, "<xml><MsgType>text</MsgType><Content>ping</Content></xml>");

    // 3. ArrivalCoalescer: groups same-series episodes & degrades to batch summary over 20 titles
    let emitted = Arc::new(Mutex::new(Vec::<RichNotificationMessage>::new()));
    let em_clone = emitted.clone();
    let coalescer = ArrivalCoalescer::new(
        Duration::from_millis(50),
        Duration::from_millis(200),
        move |m| em_clone.lock().unwrap().push(m),
    );
    coalescer.add(&[
        ArrivalItem {
            key: "tmdb:95396".into(),
            title: "人生切割术".into(),
            episode: "S02E01".into(),
            ..Default::default()
        },
        ArrivalItem {
            key: "tmdb:95396".into(),
            title: "人生切割术".into(),
            episode: "S02E02".into(),
            ..Default::default()
        },
    ]);
    coalescer.flush_now();
    {
        let msgs = emitted.lock().unwrap();
        assert_eq!(msgs.len(), 1);
        assert!(msgs[0].content.contains("S02E01、S02E02"));
    }
    // > 20 distinct titles -> single summary message
    let many: Vec<ArrivalItem> = (1..=25)
        .map(|i| ArrivalItem {
            key: format!("k{i}"),
            title: format!("Movie {i}"),
            ..Default::default()
        })
        .collect();
    let summary_msgs = build_coalesced_arrival_messages(&many);
    assert_eq!(summary_msgs.len(), 1);
    assert!(summary_msgs[0].title.contains("25 部作品"));

    // 4. Persistent anomaly throttle backed by Stage 1B `Store::evaluate_log_anomaly_throttle`
    let d1 = svc
        .evaluate_anomaly_throttle("fp-115-waf", "p115", "115 WAF 405", 600)
        .await
        .unwrap();
    assert!(d1.allow);
    let d2 = svc
        .evaluate_anomaly_throttle("fp-115-waf", "p115", "115 WAF 405", 600)
        .await
        .unwrap();
    assert!(!d2.allow);
    assert_eq!(d2.suppressed_before, 1);

    // 5. CookieSync 28-site check + expired filtering
    assert_eq!(builtin_pt_site_catalog().len(), 28);
    let mut cdata = BTreeMap::new();
    cdata.insert(
        "hdhome.org".into(),
        vec![
            CookieCloudItem {
                name: "valid".into(),
                value: "1".into(),
                domain: ".hdhome.org".into(),
                expiration_date: Some(2_000_000_000.0),
                ..Default::default()
            },
            CookieCloudItem {
                name: "old".into(),
                value: "0".into(),
                domain: ".hdhome.org".into(),
                expiration_date: Some(1_000_000_000.0),
                ..Default::default()
            },
        ],
    );
    let mut insts = Vec::new();
    let sync_rep = sync_cookies_to_pt_instances(
        &mut insts,
        &CookieCloudPayload {
            cookie_data: cdata,
            ..Default::default()
        },
        true,
        Some("HexgateUA/1.0"),
        Some(1_700_000_000.0),
    );
    assert_eq!(sync_rep.created, 1);
    assert_eq!(insts[0].token, "valid=1");
}
