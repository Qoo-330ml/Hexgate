use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use async_trait::async_trait;
use dashmap::mapref::entry::Entry;
use dashmap::DashMap;
use hexgate_core::budget::{AccountBudgetRegistry, RequestPriority, SharedPacerRegistry};
use hexgate_core::normalize_cloud_path;
use hexgate_core::vfs::{DownloadInfo, StreamRequest, StreamResolution, VfsFile};
use hexgate_core::{HexError, Result, StorageDriver};
use parking_lot::RwLock;
use serde::{Deserialize, Serialize};
use sha2::{Digest as _, Sha256};
use tokio::sync::broadcast;
use url::Url;

use crate::coplay::{CoPlayManager, DEFAULT_COPLAY_COPY_DIR};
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
const RUNTIME_DISABLE_TTL: Duration = Duration::from_secs(15 * 60);
const SINGLEFLIGHT_TIMEOUT: Duration = Duration::from_secs(60);
const PATH_FAILURE_CACHE_TTL: Duration = Duration::from_secs(30);
const MAX_PATH_FAILURE_ENTRIES: usize = 4096;

#[derive(Clone)]
struct InflightErr {
    message: String,
    failover_eligible: bool,
    not_found: bool,
}

type InflightSender = broadcast::Sender<std::result::Result<StreamResolution, InflightErr>>;
type InflightMap = Arc<DashMap<String, (u64, InflightSender)>>;
type PathInflightSender = broadcast::Sender<std::result::Result<VfsFile, InflightErr>>;
type PathInflightMap = Arc<DashMap<String, (u64, PathInflightSender)>>;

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
    cookie_fingerprint: String,
    driver: Arc<Driver115>,
    last_playback_at: RwLock<Option<Instant>>,
    runtime_disabled_until: RwLock<Option<Instant>>,
}

impl PoolEntry {
    fn is_runtime_disabled(&self, now: Instant) -> bool {
        self.runtime_disabled_until
            .read()
            .is_some_and(|until| now < until)
    }

    fn mark_runtime_disabled(&self, duration: Duration) {
        *self.runtime_disabled_until.write() = Some(Instant::now() + duration);
    }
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
    path_failure_cache: Arc<DashMap<String, Instant>>,
    inflight: InflightMap,
    path_inflight: PathInflightMap,
    inflight_gen: Arc<AtomicU64>,
    coplay: CoPlayManager,
    coplay_enabled: Arc<AtomicBool>,
    transfer_mode: Arc<RwLock<String>>,
    instant_transfer: InstantTransferManager,
    budgets: AccountBudgetRegistry,
    pacers: SharedPacerRegistry,
    range_http: reqwest::Client,
}

impl Pool115 {
    pub fn new(budgets: AccountBudgetRegistry) -> Self {
        let range_http = reqwest::Client::builder()
            .timeout(Duration::from_secs(30))
            .connect_timeout(Duration::from_secs(10))
            .pool_max_idle_per_host(8)
            .build()
            .unwrap_or_default();
        Self {
            entries: Arc::new(RwLock::new(Vec::new())),
            rr_cursor: Arc::new(AtomicUsize::new(0)),
            sticky_ttl: Arc::new(RwLock::new(Duration::from_secs(14400))),
            default_cache_ttl: Arc::new(RwLock::new(Duration::from_secs(1800))),
            sticky_map: Arc::new(DashMap::new()),
            url_cache: Arc::new(DashMap::new()),
            path_failure_cache: Arc::new(DashMap::new()),
            inflight: Arc::new(DashMap::new()),
            path_inflight: Arc::new(DashMap::new()),
            inflight_gen: Arc::new(AtomicU64::new(1)),
            coplay: CoPlayManager::default(),
            coplay_enabled: Arc::new(AtomicBool::new(false)),
            transfer_mode: Arc::new(RwLock::new("off".to_owned())),
            instant_transfer: InstantTransferManager::default(),
            budgets,
            pacers: SharedPacerRegistry::new(),
            range_http,
        }
    }

    pub fn pacers(&self) -> &SharedPacerRegistry {
        &self.pacers
    }

    pub fn coplay(&self) -> &CoPlayManager {
        &self.coplay
    }

    pub fn instant_transfer(&self) -> &InstantTransferManager {
        &self.instant_transfer
    }

    pub async fn clean_expired_coplay_copies(&self) -> usize {
        self.coplay
            .clean_expired_copies(|name| self.driver_by_name(name))
            .await
    }

    /// Hot-reload pool entries from config with surgical cache invalidation:
    /// preserves warm CDN URLs for accounts whose cookies did not change, and only evicts
    /// removed/rotated accounts so unrelated settings saves do not trigger cache-miss storms.
    pub fn sync_config(&self, cfg: &PoolConfig) -> Result<usize> {
        let old_fingerprints: HashMap<String, (String, bool)> = self
            .entries
            .read()
            .iter()
            .map(|e| (e.name.clone(), (e.cookie_fingerprint.clone(), e.is_guest)))
            .collect();
        let old_transfer_mode = self.transfer_mode.read().clone();

        let mut next = Vec::new();
        let mut unchanged_accounts = HashSet::new();
        let mut main_accounts_changed = false;
        let mut guest_accounts_changed = false;

        for item in &cfg.entries {
            if !item.enabled || item.cookie.trim().is_empty() {
                continue;
            }
            let fp = cookie_fingerprint(&item.cookie);
            if let Some((old_fp, old_guest)) = old_fingerprints.get(&item.name)
                && *old_fp == fp
                && *old_guest == item.is_guest
            {
                unchanged_accounts.insert(item.name.clone());
            } else if item.is_guest {
                guest_accounts_changed = true;
            } else {
                main_accounts_changed = true;
            }

            let driver = Driver115::new_with_pacer_registry(
                item.name.clone(),
                &item.cookie,
                cfg.proxy.as_deref(),
                self.budgets.clone(),
                Some(&self.pacers),
                cfg.api_qps,
                cfg.download_qps,
                item.daily_budget,
            )?;
            next.push(Arc::new(PoolEntry {
                name: item.name.clone(),
                is_guest: item.is_guest,
                cookie_fingerprint: fp,
                driver: Arc::new(driver),
                last_playback_at: RwLock::new(None),
                runtime_disabled_until: RwLock::new(None),
            }));
        }

        // Check if any previously active account was removed or toggled off.
        for (old_name, (_, old_guest)) in &old_fingerprints {
            if !unchanged_accounts.contains(old_name) {
                if *old_guest {
                    guest_accounts_changed = true;
                } else {
                    main_accounts_changed = true;
                }
            }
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
        let new_transfer_mode = cfg.transfer_mode.trim().to_ascii_lowercase();
        self.coplay_enabled
            .store(cfg.coplay_copy_enabled, Ordering::Relaxed);
        *self.transfer_mode.write() = new_transfer_mode.clone();
        *self.entries.write() = next;
        *self.sticky_ttl.write() = Duration::from_secs(cfg.sticky_ttl_secs.max(60));
        *self.default_cache_ttl.write() = Duration::from_secs(cfg.cache_ttl_secs.max(30));

        // Surgical cache eviction: keep warm URLs for unchanged accounts!
        self.url_cache.retain(|k, _| {
            k.split_once('|')
                .is_some_and(|(acct, _)| unchanged_accounts.contains(acct))
        });
        if main_accounts_changed {
            self.sticky_map.clear();
            self.coplay.clear_caches();
            self.path_failure_cache.clear();
        }
        if guest_accounts_changed || main_accounts_changed || old_transfer_mode != new_transfer_mode {
            self.instant_transfer.invalidate_cache();
        }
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
        self.path_failure_cache.clear();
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

    fn ordered_main_candidates(&self, client_ip: &str) -> Vec<Arc<PoolEntry>> {
        let all_entries = self.entries.read();
        if all_entries.is_empty() {
            return Vec::new();
        }
        let main_entries: Vec<Arc<PoolEntry>> = all_entries
            .iter()
            .filter(|e| !e.is_guest)
            .cloned()
            .collect();
        let all_candidates: Vec<Arc<PoolEntry>> = if main_entries.is_empty() {
            all_entries.clone()
        } else {
            main_entries
        };
        drop(all_entries);

        let now = Instant::now();
        let healthy: Vec<Arc<PoolEntry>> = all_candidates
            .iter()
            .filter(|e| !e.is_runtime_disabled(now))
            .cloned()
            .collect();
        let pool = if healthy.is_empty() {
            all_candidates
        } else {
            healthy
        };
        if pool.len() <= 1 {
            return pool;
        }

        let sticky_ttl = *self.sticky_ttl.read();
        let mut preferred_idx = None;

        if !client_ip.is_empty()
            && let Some(binding) = self.sticky_map.get(client_ip)
            && now < binding.expires_at
            && binding.entry_idx < pool.len()
        {
            let candidate = &pool[binding.entry_idx];
            if !is_actively_playing(candidate, now) {
                preferred_idx = Some(binding.entry_idx);
            } else if let Some((idle_idx, _)) = pool
                .iter()
                .enumerate()
                .find(|(_, e)| !is_actively_playing(e, now))
            {
                preferred_idx = Some(idle_idx);
            } else {
                preferred_idx = Some(binding.entry_idx);
            }
        }

        let start = preferred_idx.unwrap_or_else(|| {
            let idx = self.rr_cursor.fetch_add(1, Ordering::Relaxed) % pool.len();
            if !client_ip.is_empty() {
                self.sticky_map.insert(
                    client_ip.to_owned(),
                    StickyBinding {
                        entry_idx: idx,
                        expires_at: now + sticky_ttl,
                    },
                );
            }
            idx
        });

        let mut ordered = Vec::with_capacity(pool.len());
        for i in 0..pool.len() {
            ordered.push(pool[(start + i) % pool.len()].clone());
        }
        ordered
    }

    fn pick_entry(&self, client_ip: &str) -> Option<Arc<PoolEntry>> {
        self.ordered_main_candidates(client_ip).into_iter().next()
    }

    /// Resolve a 115 PickCode to a UA-bound 302 direct CDN URL (Foreground priority, InstantTransfer allowed).
    pub async fn resolve_stream(&self, req: &StreamRequest) -> Result<StreamResolution> {
        self.resolve_stream_with_options(req, RequestPriority::Foreground, true)
            .await
    }

    /// Resolve a 115 PickCode with explicit priority (`Foreground` vs `Background`) and
    /// `allow_instant_transfer` toggle (e.g. HexPool sets `Background` + `false`).
    ///
    /// - Multi-main-account failover with 15-minute runtime disable on rate-limit/risk/auth errors
    /// - Detached singleflight leader with 60s timeout so client disconnects never abort waiters
    ///   or trigger duplicate upstream 115 requests
    pub async fn resolve_stream_with_options(
        &self,
        req: &StreamRequest,
        priority: RequestPriority,
        allow_instant_transfer: bool,
    ) -> Result<StreamResolution> {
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

        let candidates = self.ordered_main_candidates(&req.client_ip);
        if candidates.is_empty() {
            return Err(HexError::NotFound("no enabled 115 accounts in pool".into()));
        }
        let norm_ua = normalize_ua(&req.user_agent);

        // 1. Cross-account Instant Transfer (guest pool offloading) when enabled and permitted.
        let mode = self.transfer_mode.read().clone();
        if allow_instant_transfer
            && mode == "on"
            && !self.instant_transfer.is_direct_main_user(&req.client_ip)
        {
            let guest_candidates = self.instant_transfer.resolve_candidate_guests(&req.client_ip);
            if !guest_candidates.is_empty() {
                let adapter = PoolTransferAdapter { pool: self };
                let source_ref = format!("{PICKCODE_REF_PREFIX}{pick_code}");
                if let Ok(tr) = self
                    .instant_transfer
                    .resolve_redirect(
                        &adapter,
                        &candidates[0].name,
                        &guest_candidates,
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

        let has_failover_peers = candidates.len() > 1;
        let mut last_err: Option<HexError> = None;

        for (idx, entry) in candidates.iter().enumerate() {
            // 2. CoPlay concurrent-IP slot cloning (only for foreground playback with client_ip).
            let mut effective_pick_code = pick_code.to_owned();
            let mut coplay_trace: Option<String> = None;
            let coplay_enabled = priority == RequestPriority::Foreground
                && self.coplay_enabled.load(Ordering::Relaxed)
                && !req.client_ip.is_empty();
            if coplay_enabled {
                let coplay_key = if !req.path.trim().is_empty() {
                    req.path.clone()
                } else {
                    format!("pickcode:{pick_code}")
                };
                let base_cache_key = format!("{}|{}|{}", entry.name, pick_code, norm_ua);
                if let Some(existing) = self
                    .coplay
                    .lookup_ready_session(&entry.name, &coplay_key, &req.client_ip)
                {
                    if !existing.pick_code.is_empty() {
                        effective_pick_code = existing.pick_code;
                        if existing.slot > 0 {
                            coplay_trace = Some(format!(
                                "pool:{}:coplay-slot{}",
                                entry.name, existing.slot
                            ));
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
                        && let Ok(source_file) = entry
                            .driver
                            .get_file_info_by_pick_code_with_priority(pick_code, priority)
                            .await
                        && !source_file.id.is_empty()
                        && let Ok(session) = self
                            .coplay
                            .assign_session(
                                entry.driver.as_ref(),
                                &coplay_key,
                                &req.client_ip,
                                &source_file,
                            )
                            .await
                        && !session.pick_code.is_empty()
                    {
                        effective_pick_code = session.pick_code;
                        if session.slot > 0 {
                            coplay_trace = Some(format!(
                                "pool:{}:coplay-slot{}",
                                entry.name, session.slot
                            ));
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

            // Atomic detached singleflight: spawn leader on Tokio runtime so client disconnect
            // never cancels the upstream fetch or causes duplicate 115 requests from waiters.
            let mut rx = match self.inflight.entry(cache_key.clone()) {
                Entry::Occupied(occ) => {
                    let rx = occ.get().1.subscribe();
                    drop(occ);
                    rx
                }
                Entry::Vacant(vac) => {
                        let (tx, rx) = broadcast::channel(32);
                        let gen_id = self.inflight_gen.fetch_add(1, Ordering::Relaxed);
                        let _ = vac.insert((gen_id, tx.clone()));

                        let inflight_map = self.inflight.clone();
                        let url_cache = self.url_cache.clone();
                        let default_cache_ttl = *self.default_cache_ttl.read();
                        let entry_clone = entry.clone();
                        let cache_key_clone = cache_key.clone();
                        let eff_pc = effective_pick_code.clone();
                        let ua_clone = norm_ua.clone();
                        let trace_clone = coplay_trace.clone();

                        tokio::spawn(async move {
                            let _guard = InflightGuard {
                                map: inflight_map,
                                key: cache_key_clone.clone(),
                                gen_id,
                            };
                            let outcome = tokio::time::timeout(
                                SINGLEFLIGHT_TIMEOUT,
                                entry_clone.driver.resolve_download_with_priority(
                                    &eff_pc,
                                    &ua_clone,
                                    priority,
                                ),
                            )
                            .await;
                            match outcome {
                                Ok(Ok(info)) => {
                                    let ttl = compute_safe_cache_ttl(&info.url, default_cache_ttl);
                                    let resolution = StreamResolution {
                                        url: info.url,
                                        file_name: info.file_name,
                                        pick_code: eff_pc,
                                        account_name: entry_clone.name.clone(),
                                        driver_type: "115".to_owned(),
                                        cache_hit: false,
                                        trace: trace_clone
                                            .unwrap_or_else(|| format!("pool:{}", entry_clone.name)),
                                        headers: info.headers,
                                    };
                                    evict_url_cache_if_full(&url_cache);
                                    url_cache.insert(
                                        cache_key_clone,
                                        CachedDownload {
                                            resolution: resolution.clone(),
                                            expires_at: Instant::now() + ttl,
                                        },
                                    );
                                    *entry_clone.last_playback_at.write() = Some(Instant::now());
                                    let _ = tx.send(Ok(resolution));
                                }
                                Ok(Err(err)) => {
                                    let failover_eligible =
                                        err.is_rate_limited_or_risk() || err.is_auth();
                                    let not_found = matches!(err, HexError::NotFound(_));
                                    let _ = tx.send(Err(InflightErr {
                                        message: err.to_string(),
                                        failover_eligible,
                                        not_found,
                                    }));
                                }
                                Err(_) => {
                                    let _ = tx.send(Err(InflightErr {
                                        message: "115 singleflight resolve timed out".into(),
                                        failover_eligible: false,
                                        not_found: false,
                                    }));
                                }
                            }
                        });
                    rx
                }
            };

            match rx.recv().await {
                Ok(Ok(res)) => return Ok(res),
                Ok(Err(inflight_err)) => {
                    if inflight_err.failover_eligible && has_failover_peers {
                        entry.mark_runtime_disabled(RUNTIME_DISABLE_TTL);
                        tracing::warn!(
                            account = %entry.name,
                            error = %inflight_err.message,
                            "115 main account hit rate-limit/risk/auth; temporarily disabling 15m and failing over"
                        );
                        if idx + 1 < candidates.len() {
                            last_err = Some(HexError::Other(inflight_err.message));
                            continue;
                        }
                    }
                    let err = if inflight_err.not_found {
                        HexError::NotFound(inflight_err.message)
                    } else {
                        HexError::Other(inflight_err.message)
                    };
                    return Err(err);
                }
                Err(_) => {
                    last_err = Some(HexError::Other("115 singleflight leader channel closed".into()));
                }
            }
        }

        Err(last_err.unwrap_or_else(|| HexError::NotFound("no 115 account succeeded".into())))
    }

    /// Path-based 115 stream resolution when `path_pickcode` SQLite cache missed:
    /// - 30s negative cache (`path_failure_cache`) prevents 404 storms from hammering 115
    /// - Detached singleflight coalesces concurrent cold lookups for the same cloud path
    /// - Uses `Driver115::get_file_by_path_with_priority(..., Foreground)` (`search` first)
    /// - Returns `(StreamResolution, Some(VfsFile))` so caller can backfill SQLite `path_pickcode`
    pub async fn resolve_path_stream(
        &self,
        req: &StreamRequest,
    ) -> Result<(StreamResolution, Option<VfsFile>)> {
        let norm_path = normalize_cloud_path(&req.path);
        if norm_path == "/" || norm_path.is_empty() {
            return Err(HexError::InvalidInput("empty 115 path".into()));
        }

        let entry = self
            .pick_entry(&req.client_ip)
            .ok_or_else(|| HexError::NotFound("no enabled 115 accounts in pool".into()))?;
        let lookup_key = format!("{}|{}", entry.name, norm_path);

        let now = Instant::now();
        if !req.force_refresh
            && let Some(neg) = self.path_failure_cache.get(&lookup_key)
        {
            if now < *neg.value() {
                return Err(HexError::NotFound(format!(
                    "115 path not found (cached): {norm_path}"
                )));
            }
            drop(neg);
            self.path_failure_cache.remove(&lookup_key);
        }

        let mut rx = match self.path_inflight.entry(lookup_key.clone()) {
            Entry::Occupied(occ) => {
                let rx = occ.get().1.subscribe();
                drop(occ);
                rx
            }
            Entry::Vacant(vac) => {
                    let (tx, rx) = broadcast::channel(32);
                    let gen_id = self.inflight_gen.fetch_add(1, Ordering::Relaxed);
                    let _ = vac.insert((gen_id, tx.clone()));

                    let inflight_map = self.path_inflight.clone();
                    let neg_cache = self.path_failure_cache.clone();
                    let entry_clone = entry.clone();
                    let lookup_key_clone = lookup_key.clone();
                    let path_clone = norm_path.clone();

                    tokio::spawn(async move {
                        let _guard = PathInflightGuard {
                            map: inflight_map,
                            key: lookup_key_clone.clone(),
                            gen_id,
                        };
                        let outcome = tokio::time::timeout(
                            SINGLEFLIGHT_TIMEOUT,
                            entry_clone
                                .driver
                                .get_file_by_path_with_priority(&path_clone, RequestPriority::Foreground),
                        )
                        .await;
                        match outcome {
                            Ok(Ok(file)) => {
                                neg_cache.remove(&lookup_key_clone);
                                let _ = tx.send(Ok(file));
                            }
                            Ok(Err(err)) => {
                                let not_found = matches!(err, HexError::NotFound(_));
                                if not_found {
                                    let now = Instant::now();
                                    if neg_cache.len() >= MAX_PATH_FAILURE_ENTRIES {
                                        neg_cache.retain(|_, exp| now < *exp);
                                    }
                                    neg_cache.insert(
                                        lookup_key_clone,
                                        now + PATH_FAILURE_CACHE_TTL,
                                    );
                                }
                                let _ = tx.send(Err(InflightErr {
                                    message: err.to_string(),
                                    failover_eligible: err.is_rate_limited_or_risk() || err.is_auth(),
                                    not_found,
                                }));
                            }
                            Err(_) => {
                                let _ = tx.send(Err(InflightErr {
                                    message: "115 path lookup timed out".into(),
                                    failover_eligible: false,
                                    not_found: false,
                                }));
                            }
                        }
                    });
                rx
            }
        };

        let file = match rx.recv().await {
            Ok(Ok(f)) => f,
            Ok(Err(e)) => {
                if e.not_found {
                    return Err(HexError::NotFound(e.message));
                }
                return Err(HexError::Other(e.message));
            }
            Err(_) => return Err(HexError::Other("115 path lookup channel closed".into())),
        };

        if file.pick_code.trim().is_empty() {
            return Err(HexError::NotFound(format!(
                "115 file has empty pick_code: {norm_path}"
            )));
        }
        let stream_req = StreamRequest {
            path: norm_path,
            pick_code: Some(file.pick_code.clone()),
            user_agent: req.user_agent.clone(),
            client_ip: req.client_ip.clone(),
            force_refresh: req.force_refresh,
        };
        let res = self.resolve_stream(&stream_req).await?;
        Ok((res, Some(file)))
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

struct PathInflightGuard {
    map: PathInflightMap,
    key: String,
    gen_id: u64,
}

impl Drop for PathInflightGuard {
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
            return driver
                .get_file_info_by_pick_code_with_priority(pc, RequestPriority::Foreground)
                .await;
        }
        driver
            .get_file_by_path_with_priority(path_or_pickcode, RequestPriority::Foreground)
            .await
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
            .rapid_upload_single_with_priority(
                opts.size.max(0) as u64,
                &opts.filename,
                &dir_id,
                &opts.sha1,
                &opts.range_sign_key,
                &opts.range_sign_val,
                RequestPriority::Foreground,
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
        let dl_cache_key = format!("{source_account}|{source_pick_code}");
        let info = if let Some(cached) = self
            .pool
            .instant_transfer
            .get_cached_source_download(&dl_cache_key)
        {
            cached
        } else {
            let fresh = driver
                .resolve_download_with_priority(
                    source_pick_code,
                    crate::sdk::UA_115_DISK,
                    RequestPriority::Foreground,
                )
                .await?;
            let ttl = compute_safe_cache_ttl(&fresh.url, Duration::from_secs(300));
            self.pool
                .instant_transfer
                .put_cached_source_download(dl_cache_key, fresh.clone(), ttl);
            fresh
        };
        sha1_range_from_download_url(&self.pool.range_http, &info.url, &info.headers, range_spec)
            .await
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
        driver
            .resolve_download_with_priority(pc, user_agent, RequestPriority::Foreground)
            .await
    }
}

fn cookie_fingerprint(cookie: &str) -> String {
    hex::encode(Sha256::digest(cookie.trim().as_bytes()))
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

fn evict_url_cache_if_full(cache: &DashMap<String, CachedDownload>) {
    if cache.len() < MAX_CACHE_ENTRIES {
        return;
    }
    let now = Instant::now();
    cache.retain(|_, v| now < v.expires_at);
    if cache.len() >= MAX_CACHE_ENTRIES {
        let mut entries: Vec<(String, Instant)> = cache
            .iter()
            .map(|e| (e.key().clone(), e.value().expires_at))
            .collect();
        entries.sort_by_key(|(_, exp)| *exp);
        let evict_count = (MAX_CACHE_ENTRIES / 4).max(1);
        for (k, _) in entries.into_iter().take(evict_count) {
            cache.remove(&k);
        }
    }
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

    #[test]
    fn sync_config_surgically_preserves_unchanged_account_url_cache() {
        let pool = Pool115::new(AccountBudgetRegistry::new());
        let cfg1 = PoolConfig {
            entries: vec![
                PoolEntryConfig {
                    name: "main-a".into(),
                    cookie: "UID=1001_A1_1; CID=c1; SEID=s1".into(),
                    enabled: true,
                    is_guest: false,
                    daily_budget: 1000,
                },
                PoolEntryConfig {
                    name: "main-b".into(),
                    cookie: "UID=1002_A1_1; CID=c2; SEID=s2".into(),
                    enabled: true,
                    is_guest: false,
                    daily_budget: 1000,
                },
            ],
            ..Default::default()
        };
        pool.sync_config(&cfg1).unwrap();
        let make_cached = |acct: &str| CachedDownload {
            resolution: StreamResolution {
                url: format!("https://cdn.115.com/{acct}.mkv"),
                file_name: "a.mkv".into(),
                pick_code: "pc1".into(),
                account_name: acct.into(),
                driver_type: "115".into(),
                cache_hit: false,
                trace: acct.into(),
                headers: HashMap::new(),
            },
            expires_at: Instant::now() + Duration::from_secs(600),
        };
        pool.url_cache
            .insert("main-a|pc1|Mozilla/5.0".into(), make_cached("main-a"));
        pool.url_cache
            .insert("main-b|pc1|Mozilla/5.0".into(), make_cached("main-b"));

        // Rotate only main-b's cookie: main-a's warm URL must remain cached!
        let mut cfg2 = cfg1.clone();
        cfg2.entries[1].cookie = "UID=1002_A1_1; CID=c2_new; SEID=s2_new".into();
        pool.sync_config(&cfg2).unwrap();

        assert!(pool.url_cache.contains_key("main-a|pc1|Mozilla/5.0"));
        assert!(!pool.url_cache.contains_key("main-b|pc1|Mozilla/5.0"));
    }

    #[test]
    fn url_cache_eviction_caps_unexpired_entries() {
        let cache = DashMap::new();
        let now = Instant::now();
        for i in 0..MAX_CACHE_ENTRIES {
            cache.insert(
                format!("k{i}"),
                CachedDownload {
                    resolution: StreamResolution {
                        url: "https://cdn.115.com/v.mkv".into(),
                        file_name: "v.mkv".into(),
                        pick_code: "pc".into(),
                        account_name: "a".into(),
                        driver_type: "115".into(),
                        cache_hit: false,
                        trace: "a".into(),
                        headers: HashMap::new(),
                    },
                    expires_at: now + Duration::from_secs(60 + i as u64),
                },
            );
        }
        evict_url_cache_if_full(&cache);
        assert!(cache.len() <= MAX_CACHE_ENTRIES - MAX_CACHE_ENTRIES / 4);
        // Earliest-expiring entry (k0) was evicted while latest (k4095) remains
        assert!(!cache.contains_key("k0"));
        assert!(cache.contains_key(&format!("k{}", MAX_CACHE_ENTRIES - 1)));
    }
}
