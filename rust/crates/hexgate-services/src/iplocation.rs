//! IP geolocation lookup with in-memory `DashMap` + SQLite `ip_location_cache`.

use std::net::IpAddr;
use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::{Duration as ChronoDuration, Utc};
use dashmap::DashMap;
use hexgate_core::Result;
use hexgate_db::{parse_compat_timestamp, Store};
use serde::{Deserialize, Serialize};

const MAX_MEM_CACHE_ENTRIES: usize = 4096;
const MEM_CACHE_TTL: Duration = Duration::from_secs(6 * 3600);

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct IpLocation {
    pub ip: String,
    pub country: String,
    pub region: String,
    pub city: String,
    pub isp: String,
    pub label: String,
}

#[derive(Clone)]
struct CachedIpLocation {
    loc: IpLocation,
    expires_at: Instant,
}

#[derive(Clone)]
pub struct IpLocationService {
    store: Store,
    cache: Arc<DashMap<String, CachedIpLocation>>,
    http: reqwest::Client,
}

impl IpLocationService {
    pub fn new(store: Store) -> Self {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(5))
            .build()
            .unwrap_or_default();
        Self {
            store,
            cache: Arc::new(DashMap::new()),
            http,
        }
    }

    fn insert_mem_cache(&self, ip: String, loc: IpLocation) {
        let now = Instant::now();
        if self.cache.len() >= MAX_MEM_CACHE_ENTRIES {
            self.cache.retain(|_, v| v.expires_at > now);
            if self.cache.len() >= MAX_MEM_CACHE_ENTRIES {
                let to_drop: Vec<String> = self
                    .cache
                    .iter()
                    .take(MAX_MEM_CACHE_ENTRIES / 4)
                    .map(|e| e.key().clone())
                    .collect();
                for k in to_drop {
                    self.cache.remove(&k);
                }
            }
        }
        self.cache.insert(
            ip,
            CachedIpLocation {
                loc,
                expires_at: now + MEM_CACHE_TTL,
            },
        );
    }

    pub async fn lookup(&self, raw_ip: &str) -> Result<IpLocation> {
        let ip = raw_ip.trim();
        let now_instant = Instant::now();
        if let Some(hit) = self.cache.get(ip)
            && hit.expires_at > now_instant
        {
            return Ok(hit.loc.clone());
        }

        if is_private_or_loopback(ip) {
            let loc = IpLocation {
                ip: ip.to_owned(),
                country: "LAN".into(),
                region: "Local".into(),
                city: "Local".into(),
                isp: "Private".into(),
                label: "内网/本地".into(),
            };
            self.insert_mem_cache(ip.to_owned(), loc.clone());
            return Ok(loc);
        }

        // Check SQLite cache using real schema columns (`location`, `district`, `street`, `isp`, `formatted`, `expires_at`).
        let now_utc = Utc::now();
        if let Ok(Some((location, district, isp, formatted, expires_at))) =
            sqlx::query_as::<_, (String, String, String, String, String)>(
                "SELECT location, district, isp, formatted, expires_at FROM ip_location_cache WHERE ip = ?",
            )
            .bind(ip)
            .fetch_optional(self.store.pool())
            .await
            && parse_compat_timestamp(&expires_at).is_some_and(|exp| exp > now_utc)
        {
            let parts: Vec<&str> = location.split(" · ").collect();
            let country = parts.first().copied().unwrap_or("").to_owned();
            let region = parts.get(1).copied().unwrap_or("").to_owned();
            let city = if !district.is_empty() {
                district
            } else {
                parts.get(2).copied().unwrap_or("").to_owned()
            };
            let label = if !formatted.trim().is_empty() {
                formatted
            } else {
                format_location_label(&country, &region, &city, &isp)
            };
            let loc = IpLocation {
                ip: ip.to_owned(),
                country,
                region,
                city,
                isp,
                label,
            };
            self.insert_mem_cache(ip.to_owned(), loc.clone());
            return Ok(loc);
        }

        // Fallback external lookup; NEVER cache lookup failures in SQLite or memory.
        match self.fetch_remote(ip).await {
            Ok(loc) => {
                let now_iso = now_utc.to_rfc3339();
                let exp_iso = (now_utc + ChronoDuration::days(7)).to_rfc3339();
                let location = [loc.country.as_str(), loc.region.as_str(), loc.city.as_str()]
                    .into_iter()
                    .filter(|s| !s.is_empty())
                    .collect::<Vec<_>>()
                    .join(" · ");
                let _ = sqlx::query(
                    r#"INSERT INTO ip_location_cache
                       (ip, provider, location, district, street, isp, formatted, expires_at, created_at, updated_at)
                       VALUES (?, 'ip-api', ?, ?, '', ?, ?, ?, ?, ?)
                       ON CONFLICT(ip) DO UPDATE SET
                         provider = excluded.provider,
                         location = excluded.location,
                         district = excluded.district,
                         isp = excluded.isp,
                         formatted = excluded.formatted,
                         expires_at = excluded.expires_at,
                         updated_at = excluded.updated_at"#,
                )
                .bind(ip)
                .bind(&location)
                .bind(&loc.city)
                .bind(&loc.isp)
                .bind(&loc.label)
                .bind(&exp_iso)
                .bind(&now_iso)
                .bind(&now_iso)
                .execute(self.store.pool())
                .await;
                self.insert_mem_cache(ip.to_owned(), loc.clone());
                Ok(loc)
            }
            Err(_) => Ok(IpLocation {
                ip: ip.to_owned(),
                country: String::new(),
                region: String::new(),
                city: String::new(),
                isp: String::new(),
                label: ip.to_owned(),
            }),
        }
    }

    async fn fetch_remote(&self, ip: &str) -> Result<IpLocation> {
        let url = format!("http://ip-api.com/json/{ip}?lang=zh-CN");
        let resp: serde_json::Value = self
            .http
            .get(&url)
            .send()
            .await
            .map_err(|e| hexgate_core::HexError::Network(e.to_string()))?
            .json()
            .await
            .map_err(|e| hexgate_core::HexError::Parse(e.to_string()))?;
        if resp.get("status").and_then(|v| v.as_str()) != Some("success") {
            return Err(hexgate_core::HexError::Upstream {
                code: 0,
                message: resp
                    .get("message")
                    .and_then(|v| v.as_str())
                    .unwrap_or("ip-api lookup failed")
                    .to_owned(),
            });
        }
        let country = resp.get("country").and_then(|v| v.as_str()).unwrap_or("").to_owned();
        let region = resp.get("regionName").and_then(|v| v.as_str()).unwrap_or("").to_owned();
        let city = resp.get("city").and_then(|v| v.as_str()).unwrap_or("").to_owned();
        let isp = resp.get("isp").and_then(|v| v.as_str()).unwrap_or("").to_owned();
        let label = format_location_label(&country, &region, &city, &isp);
        Ok(IpLocation {
            ip: ip.to_owned(),
            country,
            region,
            city,
            isp,
            label,
        })
    }
}

pub fn is_private_or_loopback(ip: &str) -> bool {
    let Ok(addr) = ip.parse::<IpAddr>() else {
        return ip.eq_ignore_ascii_case("localhost") || ip.is_empty();
    };
    match addr {
        IpAddr::V4(v4) => {
            v4.is_loopback() || v4.is_private() || v4.is_link_local() || v4.is_unspecified()
        }
        IpAddr::V6(v6) => v6.is_loopback() || v6.is_unspecified(),
    }
}

fn format_location_label(country: &str, region: &str, city: &str, isp: &str) -> String {
    let parts: Vec<&str> = [country, region, city, isp]
        .into_iter()
        .filter(|s| !s.is_empty())
        .collect();
    if parts.is_empty() {
        "未知".into()
    } else {
        parts.join(" · ")
    }
}
