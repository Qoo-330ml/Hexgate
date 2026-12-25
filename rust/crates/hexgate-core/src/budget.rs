use std::sync::Arc;
use std::time::{Duration, Instant};

use chrono::{DateTime, Local, Utc};
use dashmap::DashMap;
use parking_lot::Mutex;
use serde::{Deserialize, Serialize};
use tokio::sync::Mutex as AsyncMutex;

use crate::error::{HexError, Result};

pub const DEFAULT_DAILY_BUDGET: u64 = 0;
pub const BACKGROUND_BUDGET_CUTOFF_RATIO: f64 = 0.70;

const COOLDOWN_DURATIONS_SECS: [u64; 4] = [60, 300, 900, 1800];

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RequestPriority {
    /// Interactive 302 playback or explicit user actions. Always prioritized.
    Foreground,
    /// Background STRM scan, upload, organizer, or subscription jobs.
    /// Automatically yields at 70% daily budget and during 405/429 cooldowns.
    Background,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct BudgetSnapshot {
    pub account_name: String,
    pub date: String,
    pub used: u64,
    pub daily_budget: u64,
    pub background_limit: u64,
    pub cooldown_until: Option<DateTime<Utc>>,
    pub rate_limit_strikes: u32,
    pub background_blocked: bool,
}

struct AccountBudgetState {
    account_name: String,
    date_key: String,
    used: u64,
    daily_budget: u64,
    cooldown_until: Option<DateTime<Utc>>,
    last_rate_limit_at: Option<DateTime<Utc>>,
    rate_limit_strikes: u32,
}

impl AccountBudgetState {
    fn new(account_name: String) -> Self {
        Self {
            account_name,
            date_key: today_key(),
            used: 0,
            daily_budget: DEFAULT_DAILY_BUDGET,
            cooldown_until: None,
            last_rate_limit_at: None,
            rate_limit_strikes: 0,
        }
    }

    fn roll_day_if_needed(&mut self) {
        let today = today_key();
        if self.date_key != today {
            self.date_key = today;
            self.used = 0;
        }
    }

    fn background_limit(&self) -> u64 {
        if self.daily_budget == 0 {
            0
        } else {
            ((self.daily_budget as f64) * BACKGROUND_BUDGET_CUTOFF_RATIO).floor() as u64
        }
    }

    fn snapshot(&mut self) -> BudgetSnapshot {
        self.roll_day_if_needed();
        let now = Utc::now();
        let in_cooldown = self.cooldown_until.is_some_and(|t| t > now);
        let bg_limit = self.background_limit();
        let budget_blocked = bg_limit > 0 && self.used >= bg_limit;
        BudgetSnapshot {
            account_name: self.account_name.clone(),
            date: self.date_key.clone(),
            used: self.used,
            daily_budget: self.daily_budget,
            background_limit: bg_limit,
            cooldown_until: if in_cooldown {
                self.cooldown_until
            } else {
                None
            },
            rate_limit_strikes: self.rate_limit_strikes,
            background_blocked: in_cooldown || budget_blocked,
        }
    }
}

/// Shared per-account 115 API budget & risk-control cooldown tracker.
#[derive(Clone, Default)]
pub struct AccountBudgetRegistry {
    items: Arc<DashMap<String, Arc<Mutex<AccountBudgetState>>>>,
    aliases: Arc<DashMap<String, String>>,
}

impl AccountBudgetRegistry {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn register_alias(&self, slot_name: &str, quota_key: &str) {
        let slot = slot_name.trim().to_ascii_lowercase();
        let key = quota_key.trim().to_owned();
        if slot.is_empty() || key.is_empty() || slot.eq_ignore_ascii_case(&key) {
            return;
        }
        self.aliases.insert(slot, key);
    }

    pub fn resolve_key(&self, account_name: &str) -> String {
        let trimmed = account_name.trim();
        if trimmed.is_empty() {
            return "_default".to_owned();
        }
        let lower = trimmed.to_ascii_lowercase();
        if let Some(mapped) = self.aliases.get(&lower) {
            return mapped.value().clone();
        }
        trimmed.to_owned()
    }

    fn entry(&self, account_name: &str) -> Arc<Mutex<AccountBudgetState>> {
        let key = self.resolve_key(account_name);
        self.items
            .entry(key.clone())
            .or_insert_with(|| Arc::new(Mutex::new(AccountBudgetState::new(key))))
            .clone()
    }

    pub fn set_daily_budget(&self, account_name: &str, daily_budget: u64) {
        let state = self.entry(account_name);
        let mut guard = state.lock();
        guard.daily_budget = daily_budget;
    }

    /// Check budget & cooldown and record 1 API call if allowed.
    pub fn acquire(&self, account_name: &str, priority: RequestPriority) -> Result<()> {
        let state = self.entry(account_name);
        let mut guard = state.lock();
        guard.roll_day_if_needed();
        let now = Utc::now();

        if priority == RequestPriority::Background {
            if let Some(until) = guard.cooldown_until {
                if until > now {
                    return Err(HexError::RateLimitCooldown {
                        account: guard.account_name.clone(),
                        until: until.to_rfc3339(),
                    });
                }
            }
            let bg_limit = guard.background_limit();
            if bg_limit > 0 && guard.used >= bg_limit {
                return Err(HexError::DailyBudgetExceeded {
                    account: guard.account_name.clone(),
                    used: guard.used,
                    limit: bg_limit,
                });
            }
        }

        guard.used += 1;
        Ok(())
    }

    /// Record a 405/429 rate-limit strike and enter progressive cooldown (1m -> 5m -> 15m -> 30m).
    pub fn record_rate_limit(&self, account_name: &str) -> DateTime<Utc> {
        let state = self.entry(account_name);
        let mut guard = state.lock();
        let now = Utc::now();

        // Reset escalation if last strike was > 2 hours ago.
        if let Some(last) = guard.last_rate_limit_at {
            if now.signed_duration_since(last).num_hours() >= 2 {
                guard.rate_limit_strikes = 0;
            }
        }
        guard.last_rate_limit_at = Some(now);
        let idx = (guard.rate_limit_strikes as usize).min(COOLDOWN_DURATIONS_SECS.len() - 1);
        guard.rate_limit_strikes = guard.rate_limit_strikes.saturating_add(1);
        let until = now + chrono::Duration::seconds(COOLDOWN_DURATIONS_SECS[idx] as i64);
        guard.cooldown_until = Some(until);
        until
    }

    pub fn snapshot(&self, account_name: &str) -> BudgetSnapshot {
        let state = self.entry(account_name);
        let mut guard = state.lock();
        guard.snapshot()
    }

    pub fn list_snapshots(&self) -> Vec<BudgetSnapshot> {
        self.items
            .iter()
            .map(|entry| entry.value().lock().snapshot())
            .collect()
    }
}

/// Simple, accurate async QPS pacer (no external rate-limit crate needed).
#[derive(Clone)]
pub struct ApiPacer {
    min_interval: Duration,
    next_allowed: Arc<AsyncMutex<Instant>>,
}

impl ApiPacer {
    pub fn new(qps: f64) -> Self {
        let interval = if qps <= 0.0 {
            Duration::ZERO
        } else {
            Duration::from_secs_f64(1.0 / qps)
        };
        Self {
            min_interval: interval,
            next_allowed: Arc::new(AsyncMutex::new(Instant::now())),
        }
    }

    pub async fn wait(&self) {
        if self.min_interval.is_zero() {
            return;
        }
        let mut guard = self.next_allowed.lock().await;
        let now = Instant::now();
        if *guard > now {
            let sleep_dur = *guard - now;
            *guard += self.min_interval;
            drop(guard);
            tokio::time::sleep(sleep_dur).await;
        } else {
            *guard = now + self.min_interval;
        }
    }
}

fn today_key() -> String {
    Local::now().format("%Y-%m-%d").to_string()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn background_cuts_off_at_70_percent_while_foreground_passes() {
        let reg = AccountBudgetRegistry::new();
        reg.register_alias("main", "uid:1001");
        reg.set_daily_budget("main", 10);

        for _ in 0..7 {
            reg.acquire("main", RequestPriority::Background).unwrap();
        }
        // 8th background request hits 70% cutoff
        assert!(matches!(
            reg.acquire("uid:1001", RequestPriority::Background),
            Err(HexError::DailyBudgetExceeded { .. })
        ));
        // Foreground playback request still succeeds
        reg.acquire("main", RequestPriority::Foreground).unwrap();
    }

    #[test]
    fn rate_limit_blocks_background_requests() {
        let reg = AccountBudgetRegistry::new();
        reg.record_rate_limit("acc1");
        assert!(matches!(
            reg.acquire("acc1", RequestPriority::Background),
            Err(HexError::RateLimitCooldown { .. })
        ));
        reg.acquire("acc1", RequestPriority::Foreground).unwrap();
    }
}
