//! IP geolocation lookup with in-memory `DashMap` + SQLite `ip_location_cache`.

use std::net::IpAddr;
use std::sync::Arc;
use std::time::Duration;

use chrono::Utc;
use dashmap::DashMap;
use hexgate_core::Result;
use hexgate_db::Store;
use serde::{Deserialize, Serialize};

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
pub struct IpLocationService {
    store: Store,
    cache: Arc<DashMap<String, IpLocation>>,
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

    pub async fn lookup(&self, raw_ip: &str) -> Result<IpLocation> {
        let ip = raw_ip.trim();
        if let Some(hit) = self.cache.get(ip) {
            return Ok(hit.value().clone());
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
            self.cache.insert(ip.to_owned(), loc.clone());
            return Ok(loc);
        }

        // Check SQLite cache next.
        if let Ok(Some((country, region, city, isp))) = sqlx::query_as::<_, (String, String, String, String)>(
            "SELECT country, region, city, isp FROM ip_location_cache WHERE ip = ?",
        )
        .bind(ip)
        .fetch_optional(self.store.pool())
        .await
        {
            let label = format_location_label(&country, &region, &city, &isp);
            let loc = IpLocation {
                ip: ip.to_owned(),
                country,
                region,
                city,
                isp,
                label,
            };
            self.cache.insert(ip.to_owned(), loc.clone());
            return Ok(loc);
        }

        // Fallback external lookup (best-effort; never fails caller).
        let loc = match self.fetch_remote(ip).await {
            Ok(loc) => {
                let now = Utc::now().to_rfc3339();
                let _ = sqlx::query(
                    r#"INSERT INTO ip_location_cache (ip, country, region, city, isp, updated_at)
                       VALUES (?, ?, ?, ?, ?, ?)
                       ON CONFLICT(ip) DO UPDATE SET
                         country = excluded.country,
                         region = excluded.region,
                         city = excluded.city,
                         isp = excluded.isp,
                         updated_at = excluded.updated_at"#,
                )
                .bind(ip)
                .bind(&loc.country)
                .bind(&loc.region)
                .bind(&loc.city)
                .bind(&loc.isp)
                .bind(&now)
                .execute(self.store.pool())
                .await;
                loc
            }
            Err(_) => IpLocation {
                ip: ip.to_owned(),
                country: String::new(),
                region: String::new(),
                city: String::new(),
                isp: String::new(),
                label: ip.to_owned(),
            },
        };
        self.cache.insert(ip.to_owned(), loc.clone());
        Ok(loc)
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
