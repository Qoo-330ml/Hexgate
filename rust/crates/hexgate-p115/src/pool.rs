use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use async_trait::async_trait;
use dashmap::mapref::entry::Entry;
use dashmap::DashMap;
use hexgate_core::budget::AccountBudgetRegistry;
use hexgate_core::vfs::{DownloadInfo, StorageDriver, StreamRequest, StreamResolution, VfsFile};
use hexgate_core::{HexError, Result};
use parking_lot::RwLock;
use serde::{Deserialize, Serialize};
use tokio::sync::broadcast;
use url::Url;

use crate::coplay::{CoPlayFileOperator, CoPlayManager, DEFAULT_COPLAY_COPY_DIR};
use crate::driver::Driver115;
use crate::instant_transfer::{
    cut_pickcode_ref, sha1_range_from_download_url, GuestAccountSpec, GuestRoutingTable,
    InstantTransferAdapter, InstantTransferManager, InstantTransferOptions, RapidTransferOutcome,
    DEFAULT_INSTANT_TARGET_DIR, PICKCODE_REF_PREFIX,
};

const MAX_CACHE_ENTRIES: usize = 4096;
const MIN_CACHE_TTL: Duration = Duration::from_secs(10);
const MAX_CACHE_TTL: Duration = Duration::from_secs(24 * 3600);
const PLAYBACK_LEASE_TTL: Duration = Duration::from_secs(8);

type InflightSender = broadcast::Sender<std::result::Result<StreamResolution, String>>;
type InflightMap = Arc<DashMap<String, (u64, InflightSender)>>;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PoolEntryConfig {
    pub name: String,
    pub cookie: String,
    pub enabled: bool,
    pub is_guest: bool,
    pub daily_budget: u64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PoolConfig {
    pub cache_ttl_secs: u64,
    pub sticky_ttl_secs: u64,
    pub api_qps: f64,
    pub download_qps: f64,
    pub proxy: Option<String>,
    #[serde(default)]
    pub coplay_copy_enabled: bool,
    #[serde(default = "default_coplay_dir")]
    pub coplay_copy_dir: String,
    #[serde(default = "default_sticky_ttl")]
    pub coplay_session_ttl_secs: u64,
    #[serde(default)]
    pub transfer_mode: String,
    #[serde(default = "default_instant_dir")]
    pub instant_transfer_dir: String,
    pub entries: Vec<PoolEntryConfig>,
}

fn default_coplay_dir() -> String {
    DEFAULT_COPLAY_COPY_DIR.to_owned()
}
fn default_instant_dir() -> String {
    DEFAULT_INSTANT_TARGET_DIR.to_owned()
}
fn default_sticky_ttl() -> u64 {
    14400
}

impl Default for PoolConfig {
    fn default() -> Self {
        Self {
            cache_ttl_secs: 1800,
            sticky_ttl_secs: 14400,
            api_qps: 0.8,
            download_qps: 1.0,
            proxy: None,
            coplay_copy_enabled: false,
            coplay_copy_dir: default_coplay_dir(),
            coplay_session_ttl_secs: 14400,
            transfer_mode: "off".to_owned(),
            instant_transfer_dir: default_instant_dir(),
            entries: Vec::new(),
        }
    }
}

struct PoolEntry {
    name: String,
    is_guest: bool,
    driver: Arc<Driver115>,
    last_playback_at: RwLock<Option<Instant>>,
}

#[derive(Clone)]
struct CachedDownload {
    resolution: StreamResolution,
    expires_at: Instant,
}

#[derive(Clone)]
struct StickyBinding {
    entry_idx: usize,
    expires_at: Instant,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PoolCacheStats {
    pub cached_urls: usize,
    pub sticky_ips: usize,
    pub active_accounts: usize,
}

/// High-performance multi-account 115 302 stream pool:
/// - Lock-free `DashMap` UA-bound direct URL cache with URL `t=` expiry safety margin
/// - IP-sticky account routing with active playback lease collision avoidance
/// - Singleflight deduplication so concurrent Range bursts trigger at most 1 upstream 115 call
#[derive(Clone)]
pub struct Pool115 {
    entries: Arc<RwLock<Vec<Arc<PoolEntry>>>>,
    rr_cursor: Arc<AtomicUsize>,
    sticky_ttl: Arc<RwLock<Duration>>,
    default_cache_ttl: Arc<RwLock<Duration>>,
    sticky_map: Arc<DashMap<String, StickyBinding>>,
    url_cache: Arc<DashMap<String, CachedDownload>>,
    inflight: InflightMap,
    inflight_gen: Arc<AtomicU64>,
    coplay: CoPlayManager,
    coplay_enabled: Arc<AtomicBool>,
    transfer_mode: Arc<RwLock<String>>,
    instant_transfer: InstantTransferManager,
    budgets: AccountBudgetRegistry,
}

impl Pool115 {
    pub fn new(budgets: AccountBudgetRegistry) -> Self {
        Self {
            entries: Arc::new(RwLock::new(Vec::new())),
            rr_cursor: Arc::new(AtomicUsize::new(0)),
            sticky_ttl: Arc::new(RwLock::new(Duration::from_secs(14400))),
            default_cache_ttl: Arc::new(RwLock::new(Duration::from_secs(1800))),
            sticky_map: Arc::new(DashMap::new()),
            url_cache: Arc::new(DashMap::new()),
            inflight: Arc::new(DashMap::new()),
            inflight_gen: Arc::new(AtomicU64::new(1)),
            coplay: CoPlayManager::default(),
            coplay_enabled: Arc::new(AtomicBool::new(false)),
            transfer_mode: Arc::new(RwLock::new("off".to_owned())),
            instant_transfer: InstantTransferManager::default(),
            budgets,
        }
    }

    pub fn coplay(&self) -> &CoPlayManager {
        &self.coplay
    }

    pub fn instant_transfer(&self) -> &InstantTransferManager {
        &self.instant_transfer
    }

    /// Hot-reload pool entries from config; clears stale sticky/URL caches automatically.
    pub fn sync_config(&self, cfg: &PoolConfig) -> Result<usize> {
        let mut next = Vec::new();
        for item in &cfg.entries {
            if !item.enabled || item.cookie.trim().is_empty() {
                continue;
            }
            let driver = Driver115::new(
                item.name.clone(),
                &item.cookie,
                cfg.proxy.as_deref(),
                self.budgets.clone(),
                cfg.api_qps,
                cfg.download_qps,
                item.daily_budget,
            )?;
            next.push(Arc::new(PoolEntry {
                name: item.name.clone(),
                is_guest: item.is_guest,
                driver: Arc::new(driver),
                last_playback_at: RwLock::new(None),
            }));
        }
        let count = next.len();
        let public_guests: Vec<GuestAccountSpec> = next
            .iter()
            .filter(|e| e.is_guest)
            .map(|e| GuestAccountSpec {
                name: e.name.clone(),
                account_key: e.name.clone(),
                vip_expire_at: None,
                enabled: true,
            })
            .collect();
        self.instant_transfer.update_routing(GuestRoutingTable {
            public_guests,
            ..Default::default()
        });
        self.instant_transfer
            .set_target_dir(cfg.instant_transfer_dir.clone());
        self.coplay.configure(
            cfg.coplay_copy_dir.clone(),
            Duration::from_secs(cfg.coplay_session_ttl_secs.max(60)),
        );
        self.coplay_enabled
            .store(cfg.coplay_copy_enabled, Ordering::Relaxed);
        *self.transfer_mode.write() = cfg.transfer_mode.trim().to_ascii_lowercase();
        *self.entries.write() = next;
        *self.sticky_ttl.write() = Duration::from_secs(cfg.sticky_ttl_secs.max(60));
        *self.default_cache_ttl.write() = Duration::from_secs(cfg.cache_ttl_secs.max(30));
        self.invalidate_all();
        Ok(count)
    }

    pub fn is_coplay_enabled(&self) -> bool {
        self.coplay_enabled.load(Ordering::Relaxed)
    }

    pub fn transfer_mode(&self) -> String {
        self.transfer_mode.read().clone()
    }

    pub fn primary_driver(&self) -> Option<Arc<Driver115>> {
        let entries = self.entries.read();
        entries
            .iter()
            .find(|e| !e.is_guest)
            .or_else(|| entries.first())
            .map(|e| e.driver.clone())
    }

    pub fn driver_by_name(&self, name: &str) -> Option<Arc<Driver115>> {
        let entries = self.entries.read();
        if name.trim().is_empty() {
            return entries.first().map(|e| e.driver.clone());
        }
        entries
            .iter()
            .find(|e| e.name.eq_ignore_ascii_case(name.trim()))
            .map(|e| e.driver.clone())
    }

    pub fn invalidate_all(&self) {
        self.url_cache.clear();
        self.sticky_map.clear();
        self.coplay.clear_caches();
        self.instant_transfer.invalidate_cache();
    }

    pub fn stats(&self) -> PoolCacheStats {
        PoolCacheStats {
            cached_urls: self.url_cache.len(),
            sticky_ips: self.sticky_map.len(),
            active_accounts: self.entries.read().len(),
        }
    }

    fn pick_entry(&self, client_ip: &str) -> Option<Arc<PoolEntry>> {
        let all_entries = self.entries.read();
        if all_entries.is_empty() {
            return None;
        }
        // Prefer main accounts (!is_guest) for direct playback; fall back to all entries if only guests exist.
        let main_entries: Vec<Arc<PoolEntry>> = all_entries
            .iter()
            .filter(|e| !e.is_guest)
            .cloned()
            .collect();
        let entries: Vec<Arc<PoolEntry>> = if main_entries.is_empty() {
            all_entries.clone()
        } else {
            main_entries
        };
        drop(all_entries);

        if entries.len() == 1 {
            return Some(entries[0].clone());
        }

        let now = Instant::now();
        let sticky_ttl = *self.sticky_ttl.read();

        if !client_ip.is_empty()
            && let Some(binding) = self.sticky_map.get(client_ip)
            && now < binding.expires_at
            && binding.entry_idx < entries.len()
        {
            let candidate = &entries[binding.entry_idx];
            if !is_actively_playing(candidate, now) {
                return Some(candidate.clone());
            }
            // If sticky account is actively playing another stream, pick an idle one.
            if let Some(idle) = entries.iter().find(|e| !is_actively_playing(e, now)) {
                return Some(idle.clone());
            }
            return Some(candidate.clone());
        }

        let idx = self.rr_cursor.fetch_add(1, Ordering::Relaxed) % entries.len();
        if !client_ip.is_empty() {
            self.sticky_map.insert(
                client_ip.to_owned(),
                StickyBinding {
                    entry_idx: idx,
                    expires_at: now + sticky_ttl,
                },
            );
        }
        Some(entries[idx].clone())
    }

    /// Resolve a 115 PickCode to a UA-bound 302 direct CDN URL with:
    /// - Cross-account InstantTransfer (`transfer_mode == "on"`) with V2 guest routing & fallback
    /// - CoPlay concurrent-IP slot cloning (`coplay_copy_enabled`)
    /// - Lock-free UA-bound URL caching + atomic singleflight coalescing
    pub async fn resolve_stream(&self, req: &StreamRequest) -> Result<StreamResolution> {
        let pick_code = req
            .pick_code
            .as_deref()
            .filter(|s| !s.trim().is_empty())
            .ok_or_else(|| {
                HexError::InvalidInput(format!(
                    "pick_code is required to resolve 115 stream for path {}",
                    req.path
                ))
            })?;

        let entry = self
            .pick_entry(&req.client_ip)
            .ok_or_else(|| HexError::NotFound("no enabled 115 accounts in pool".into()))?;
        let norm_ua = normalize_ua(&req.user_agent);

        // 1. Cross-account Instant Transfer (guest pool offloading) when enabled and guests are playable.
        let mode = self.transfer_mode.read().clone();
        if mode == "on" && !self.instant_transfer.is_direct_main_user(&req.client_ip) {
            let candidates = self.instant_transfer.resolve_candidate_guests(&req.client_ip);
            if !candidates.is_empty() {
                let adapter = PoolTransferAdapter { pool: self };
                let source_ref = format!("{PICKCODE_REF_PREFIX}{pick_code}");
                if let Ok(tr) = self
                    .instant_transfer
                    .resolve_redirect(
                        &adapter,
                        &entry.name,
                        &candidates,
                        &source_ref,
                        "",
                        &norm_ua,
                        req.force_refresh,
                    )
                    .await
                {
                    self.instant_transfer.mark_account_playing(&tr.account_name);
                    return Ok(StreamResolution {
                        url: tr.target_url,
                        file_name: tr.file_name,
                        pick_code: tr.pick_code,
                        account_name: tr.account_name,
                        driver_type: "115".to_owned(),
                        cache_hit: tr.cache_hit,
                        trace: tr.trace,
                        headers: tr.headers,
                    });
                }
            }
        }

        // 2. CoPlay concurrent-IP slot cloning when enabled and client_ip is present.
        //    Check existing url_cache / coplay session FIRST to avoid hitting upstream /category/get
        //    on every Range burst! Also fall back to `pickcode:<pc>` key so `/d/pickcode/*` works.
        let mut effective_pick_code = pick_code.to_owned();
        let mut coplay_trace: Option<String> = None;
        let coplay_enabled = self.coplay_enabled.load(Ordering::Relaxed) && !req.client_ip.is_empty();
        if coplay_enabled {
            let coplay_key = if !req.path.trim().is_empty() {
                req.path.clone()
            } else {
                format!("pickcode:{pick_code}")
            };
            // Fast path: reuse existing ready CoPlay session directly without hitting /category/get,
            // or reuse base cached URL when no CoPlay session exists for this key yet.
            let base_cache_key = format!("{}|{}|{}", entry.name, pick_code, norm_ua);
            if let Some(existing) = self
                .coplay
                .lookup_ready_session(&entry.name, &coplay_key, &req.client_ip)
            {
                if !existing.pick_code.is_empty() {
                    effective_pick_code = existing.pick_code;
                    if existing.slot > 0 {
                        coplay_trace = Some(format!("pool:{}:coplay-slot{}", entry.name, existing.slot));
                    }
                }
            } else {
                let can_fast_hit = !req.force_refresh
                    && self.coplay.active_sessions(&coplay_key) == 0
                    && self
                        .url_cache
                        .get(&base_cache_key)
                        .is_some_and(|c| Instant::now() < c.expires_at);
                if !can_fast_hit
                    && let Ok(source_file) = entry.driver.get_file_info_by_pick_code(pick_code).await
                    && !source_file.id.is_empty()
                    && let Ok(session) = self
                        .coplay
                        .assign_session(entry.driver.as_ref(), &coplay_key, &req.client_ip, &source_file)
                        .await
                    && !session.pick_code.is_empty()
                {
                    effective_pick_code = session.pick_code;
                    if session.slot > 0 {
                        coplay_trace = Some(format!("pool:{}:coplay-slot{}", entry.name, session.slot));
                    }
                }
            }
        }

        let cache_key = format!("{}|{}|{}", entry.name, effective_pick_code, norm_ua);

        if !req.force_refresh
            && let Some(cached) = self.url_cache.get(&cache_key)
            && Instant::now() < cached.expires_at
        {
            let mut res = cached.resolution.clone();
            res.cache_hit = true;
            *entry.last_playback_at.write() = Some(Instant::now());
            return Ok(res);
        }

        // Atomic singleflight coalescing via DashMap::entry + generation ID (eliminates get/insert & leader-drop races).
        let (leader_tx, gen_id) = loop {
            match self.inflight.entry(cache_key.clone()) {
                Entry::Occupied(occ) => {
                    let mut rx = occ.get().1.subscribe();
                    drop(occ);
                    match rx.recv().await {
                        Ok(result) => return result.map_err(HexError::Other),
                        Err(broadcast::error::RecvError::Closed)
                        | Err(broadcast::error::RecvError::Lagged(_)) => {
                            // Leader dropped unexpectedly; atomically compete for next leadership.
                            continue;
                        }
                    }
                }
                Entry::Vacant(vac) => {
                    let (tx, _) = broadcast::channel(16);
                    let gen_id = self.inflight_gen.fetch_add(1, Ordering::Relaxed);
                    vac.insert((gen_id, tx.clone()));
                    break (tx, gen_id);
                }
            }
        };

        let _guard = InflightGuard {
            map: self.inflight.clone(),
            key: cache_key.clone(),
            gen_id,
        };

        let resolve_result = entry
            .driver
            .resolve_download(&effective_pick_code, &norm_ua)
            .await;

        match resolve_result {
            Ok(info) => {
                let ttl = compute_safe_cache_ttl(&info.url, *self.default_cache_ttl.read());
                let resolution = StreamResolution {
                    url: info.url,
                    file_name: info.file_name,
                    pick_code: effective_pick_code,
                    account_name: entry.name.clone(),
                    driver_type: "115".to_owned(),
                    cache_hit: false,
                    trace: coplay_trace.unwrap_or_else(|| format!("pool:{}", entry.name)),
                    headers: info.headers,
                };
                if self.url_cache.len() >= MAX_CACHE_ENTRIES {
                    evict_expired(&self.url_cache);
                }
                self.url_cache.insert(
                    cache_key,
                    CachedDownload {
                        resolution: resolution.clone(),
                        expires_at: Instant::now() + ttl,
                    },
                );
                *entry.last_playback_at.write() = Some(Instant::now());
                let _ = leader_tx.send(Ok(resolution.clone()));
                Ok(resolution)
            }
            Err(err) => {
                let _ = leader_tx.send(Err(err.to_string()));
                Err(err)
            }
        }
    }
}

struct InflightGuard {
    map: InflightMap,
    key: String,
    gen_id: u64,
}

impl Drop for InflightGuard {
    fn drop(&mut self) {
        self.map.remove_if(&self.key, |_, (g, _)| *g == self.gen_id);
    }
}

struct PoolTransferAdapter<'a> {
    pool: &'a Pool115,
}

#[async_trait]
impl InstantTransferAdapter for PoolTransferAdapter<'_> {
    async fn get_file_info(&self, account_name: &str, path_or_pickcode: &str) -> Result<VfsFile> {
        let driver = self
            .pool
            .driver_by_name(account_name)
            .ok_or_else(|| HexError::NotFound(format!("115 account not found: {account_name}")))?;
        if let Some(pc) = cut_pickcode_ref(path_or_pickcode) {
            return driver.get_file_info_by_pick_code(pc).await;
        }
        driver.get_file_by_path(path_or_pickcode).await
    }

    async fn ensure_dir(&self, account_name: &str, dir_path: &str) -> Result<VfsFile> {
        let driver = self
            .pool
            .driver_by_name(account_name)
            .ok_or_else(|| HexError::NotFound(format!("115 account not found: {account_name}")))?;
        let id = driver.ensure_dir_path(dir_path).await?;
        Ok(VfsFile {
            id,
            name: dir_path
                .rsplit('/')
                .next()
                .unwrap_or(dir_path)
                .to_owned(),
            path: dir_path.to_owned(),
            is_dir: true,
            ..Default::default()
        })
    }

    async fn rapid_upload(&self, opts: &InstantTransferOptions) -> Result<RapidTransferOutcome> {
        let driver = self
            .pool
            .driver_by_name(&opts.target_account)
            .ok_or_else(|| {
                HexError::NotFound(format!("115 guest account not found: {}", opts.target_account))
            })?;
        let dir_id = if !opts.target_dir_id.is_empty() {
            opts.target_dir_id.clone()
        } else {
            driver.ensure_dir_path(&opts.target_dir).await?
        };
        let init = driver
            .rapid_upload_single(
                opts.size.max(0) as u64,
                &opts.filename,
                &dir_id,
                &opts.sha1,
                &opts.range_sign_key,
                &opts.range_sign_val,
            )
            .await?;
        if init.status == 7 {
            return Ok(RapidTransferOutcome::RangeRequired {
                sign_key: init.sign_key,
                sign_check: init.sign_check,
            });
        }
        if init.status == 2 && !init.pick_code.is_empty() {
            return Ok(RapidTransferOutcome::Created(VfsFile {
                name: opts.filename.clone(),
                size: opts.size,
                sha1: opts.sha1.clone(),
                pick_code: init.pick_code,
                ..Default::default()
            }));
        }
        Err(HexError::Upstream {
            code: init.status as i64,
            message: format!("115 rapid upload did not instant-match (status={})", init.status),
        })
    }

    async fn source_range_sha1(
        &self,
        source_account: &str,
        _source_path: &str,
        source_pick_code: &str,
        range_spec: &str,
    ) -> Result<String> {
        let driver = self
            .pool
            .driver_by_name(source_account)
            .ok_or_else(|| HexError::NotFound(format!("115 source account not found: {source_account}")))?;
        let info = driver
            .resolve_download(source_pick_code, crate::sdk::UA_115_DISK)
            .await?;
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(30))
            .build()
            .unwrap_or_default();
        sha1_range_from_download_url(&http, &info.url, &info.headers, range_spec).await
    }

    async fn get_download_info(
        &self,
        account_name: &str,
        path_or_pickcode: &str,
        user_agent: &str,
    ) -> Result<DownloadInfo> {
        let driver = self
            .pool
            .driver_by_name(account_name)
            .ok_or_else(|| HexError::NotFound(format!("115 account not found: {account_name}")))?;
        let pc = cut_pickcode_ref(path_or_pickcode).unwrap_or(path_or_pickcode);
        driver.resolve_download(pc, user_agent).await
    }
}

fn is_actively_playing(entry: &PoolEntry, now: Instant) -> bool {
    entry
        .last_playback_at
        .read()
        .is_some_and(|t| now.saturating_duration_since(t) < PLAYBACK_LEASE_TTL)
}

fn normalize_ua(ua: &str) -> String {
    let trimmed = ua.trim();
    if trimmed.is_empty() {
        "Mozilla/5.0".to_owned()
    } else {
        trimmed.to_owned()
    }
}

/// Parse 115 CDN URL `?t=<unix_expiry>` and subtract a 20% safety margin (clamped to [10s, 24h]).
pub fn compute_safe_cache_ttl(raw_url: &str, default_ttl: Duration) -> Duration {
    let Ok(parsed) = Url::parse(raw_url) else {
        return default_ttl.clamp(MIN_CACHE_TTL, MAX_CACHE_TTL);
    };
    let pairs: HashMap<_, _> = parsed.query_pairs().collect();
    if let Some(t_str) = pairs.get("t")
        && let Ok(exp_ts) = t_str.parse::<i64>() {
            let now = chrono::Utc::now().timestamp();
            let remaining = exp_ts.saturating_sub(now);
            if remaining > 60 {
                let margin = (remaining / 5).clamp(30, 3600);
                let safe = (remaining - margin).max(10) as u64;
                return Duration::from_secs(safe).clamp(MIN_CACHE_TTL, MAX_CACHE_TTL);
            }
        }
    default_ttl.clamp(MIN_CACHE_TTL, MAX_CACHE_TTL)
}

fn evict_expired(cache: &DashMap<String, CachedDownload>) {
    let now = Instant::now();
    cache.retain(|_, v| now < v.expires_at);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn computes_safe_ttl_from_cdn_t_param() {
        let future = chrono::Utc::now().timestamp() + 7200;
        let url = format!("https://cdn.115.com/video.mkv?t={future}&u=1");
        let ttl = compute_safe_cache_ttl(&url, Duration::from_secs(1800));
        // 7200 - 1440 = 5760s
        assert!(ttl.as_secs() > 5000 && ttl.as_secs() <= 5800);
    }

    #[test]
    fn sync_config_configures_coplay_transfer_and_prefers_main_entries() {
        let pool = Pool115::new(AccountBudgetRegistry::new());
        let cfg = PoolConfig {
            coplay_copy_enabled: true,
            coplay_copy_dir: "自定义同播目录".into(),
            coplay_session_ttl_secs: 7200,
            transfer_mode: "on".into(),
            instant_transfer_dir: "自定义秒传目录".into(),
            entries: vec![
                PoolEntryConfig {
                    name: "guest-1".into(),
                    cookie: "UID=2001_A1_1; CID=cid2; SEID=seid2".into(),
                    enabled: true,
                    is_guest: true,
                    daily_budget: 500,
                },
                PoolEntryConfig {
                    name: "main-1".into(),
                    cookie: "UID=1001_A1_1; CID=cid1; SEID=seid1".into(),
                    enabled: true,
                    is_guest: false,
                    daily_budget: 1000,
                },
            ],
            ..Default::default()
        };

        let count = pool.sync_config(&cfg).unwrap();
        assert_eq!(count, 2);
        assert!(pool.is_coplay_enabled());
        assert_eq!(pool.transfer_mode(), "on");
        assert_eq!(pool.instant_transfer().stats().public_guests, 1);

        let picked = pool.pick_entry("10.0.0.5").unwrap();
        assert_eq!(picked.name, "main-1");
        assert!(!picked.is_guest);
    }

    #[test]
    fn inflight_guard_removes_key_on_drop_only_for_matching_gen() {
        let map = Arc::new(DashMap::new());
        let (tx1, _) = broadcast::channel(4);
        map.insert("k1".to_owned(), (1u64, tx1));
        {
            let _guard = InflightGuard {
                map: map.clone(),
                key: "k1".to_owned(),
                gen_id: 1,
            };
            assert!(map.contains_key("k1"));
        }
        assert!(!map.contains_key("k1"));

        // If a newer leader replaced gen 1 with gen 2, dropping old guard 1 must NOT remove gen 2
        let (tx2, _) = broadcast::channel(4);
        map.insert("k2".to_owned(), (2u64, tx2));
        {
            let _stale_guard = InflightGuard {
                map: map.clone(),
                key: "k2".to_owned(),
                gen_id: 1,
            };
        }
        assert!(map.contains_key("k2"));
    }
}
