use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use dashmap::DashMap;
use hexgate_core::budget::AccountBudgetRegistry;
use hexgate_core::vfs::{StorageDriver, StreamRequest, StreamResolution};
use hexgate_core::{HexError, Result};
use parking_lot::RwLock;
use serde::{Deserialize, Serialize};
use tokio::sync::broadcast;
use url::Url;

use crate::coplay::CoPlayManager;
use crate::driver::Driver115;
use crate::instant_transfer::{GuestAccountSpec, GuestRoutingTable, InstantTransferManager};

const MAX_CACHE_ENTRIES: usize = 4096;
const MIN_CACHE_TTL: Duration = Duration::from_secs(10);
const MAX_CACHE_TTL: Duration = Duration::from_secs(24 * 3600);
const PLAYBACK_LEASE_TTL: Duration = Duration::from_secs(8);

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
    pub entries: Vec<PoolEntryConfig>,
}

impl Default for PoolConfig {
    fn default() -> Self {
        Self {
            cache_ttl_secs: 1800,
            sticky_ttl_secs: 14400,
            api_qps: 0.8,
            download_qps: 1.0,
            proxy: None,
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
    inflight: Arc<DashMap<String, broadcast::Sender<std::result::Result<StreamResolution, String>>>>,
    coplay: CoPlayManager,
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
            coplay: CoPlayManager::default(),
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
        *self.entries.write() = next;
        *self.sticky_ttl.write() = Duration::from_secs(cfg.sticky_ttl_secs.max(60));
        *self.default_cache_ttl.write() = Duration::from_secs(cfg.cache_ttl_secs.max(30));
        self.invalidate_all();
        Ok(count)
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
        let entries = self.entries.read();
        if entries.is_empty() {
            return None;
        }
        if entries.len() == 1 {
            return Some(entries[0].clone());
        }

        let now = Instant::now();
        let sticky_ttl = *self.sticky_ttl.read();

        if !client_ip.is_empty() {
            if let Some(binding) = self.sticky_map.get(client_ip) {
                if now < binding.expires_at && binding.entry_idx < entries.len() {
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
            }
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

    /// Resolve a 115 PickCode to a UA-bound 302 direct CDN URL with caching & singleflight coalescing.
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
        let cache_key = format!("{}|{}|{}", entry.name, pick_code, norm_ua);

        if !req.force_refresh {
            if let Some(cached) = self.url_cache.get(&cache_key) {
                if Instant::now() < cached.expires_at {
                    let mut res = cached.resolution.clone();
                    res.cache_hit = true;
                    *entry.last_playback_at.write() = Some(Instant::now());
                    return Ok(res);
                }
            }
        }

        // Singleflight: if an identical resolution is already in flight, await its result.
        if let Some(existing_tx) = self.inflight.get(&cache_key) {
            let mut rx = existing_tx.value().subscribe();
            drop(existing_tx);
            if let Ok(result) = rx.recv().await {
                return result.map_err(HexError::Other);
            }
        }

        let (tx, _) = broadcast::channel(16);
        self.inflight.insert(cache_key.clone(), tx.clone());

        let resolve_result = entry.driver.resolve_download(pick_code, &norm_ua).await;
        self.inflight.remove(&cache_key);

        match resolve_result {
            Ok(info) => {
                let ttl = compute_safe_cache_ttl(&info.url, *self.default_cache_ttl.read());
                let resolution = StreamResolution {
                    url: info.url,
                    file_name: info.file_name,
                    pick_code: pick_code.to_owned(),
                    account_name: entry.name.clone(),
                    driver_type: "115".to_owned(),
                    cache_hit: false,
                    trace: format!("pool:{}", entry.name),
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
                let _ = tx.send(Ok(resolution.clone()));
                Ok(resolution)
            }
            Err(err) => {
                let _ = tx.send(Err(err.to_string()));
                Err(err)
            }
        }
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
    if let Some(t_str) = pairs.get("t") {
        if let Ok(exp_ts) = t_str.parse::<i64>() {
            let now = chrono::Utc::now().timestamp();
            let remaining = exp_ts.saturating_sub(now);
            if remaining > 60 {
                let margin = (remaining / 5).clamp(30, 3600);
                let safe = (remaining - margin).max(10) as u64;
                return Duration::from_secs(safe).clamp(MIN_CACHE_TTL, MAX_CACHE_TTL);
            }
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
}
