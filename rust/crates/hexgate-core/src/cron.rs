//! Pure-Rust 5-field (standard) and 6-field (`robfig/cron` second-precision) Cron parser & evaluator.

use chrono::{DateTime, Datelike, Duration, NaiveDate, NaiveDateTime, TimeZone, Timelike, Utc};

use crate::error::{HexError, Result};

#[derive(Debug, Clone, PartialEq, Eq)]
struct CronField {
    mask: u64,
    is_wildcard: bool,
}

impl CronField {
    fn contains(&self, val: u32) -> bool {
        val < 64 && (self.mask & (1u64 << val)) != 0
    }
}

/// Parsed 5-field (`min hour dom month dow`) or 6-field (`sec min hour dom month dow`) Cron schedule.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CronSchedule {
    expr: String,
    seconds: CronField,
    minutes: CronField,
    hours: CronField,
    dom: CronField,
    months: CronField,
    dow: CronField,
    has_seconds_field: bool,
}

impl CronSchedule {
    /// Parse a 5-field, 6-field, or standard descriptor (`@hourly`, `@daily`, `@midnight`,
    /// `@weekly`, `@monthly`, `@yearly`, `@annually`) Cron expression.
    pub fn parse(raw: &str) -> Result<Self> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return Err(HexError::Parse("cron expression is empty".into()));
        }

        let normalized = match trimmed.to_ascii_lowercase().as_str() {
            "@yearly" | "@annually" => "0 0 1 1 *",
            "@monthly" => "0 0 1 * *",
            "@weekly" => "0 0 * * 0",
            "@daily" | "@midnight" => "0 0 * * *",
            "@hourly" => "0 * * * *",
            _ => trimmed,
        };

        let parts: Vec<&str> = normalized.split_whitespace().collect();
        let (sec_str, min_str, hour_str, dom_str, mon_str, dow_str, has_seconds_field) =
            match parts.len() {
                5 => (
                    "0", parts[0], parts[1], parts[2], parts[3], parts[4], false,
                ),
                6 => (
                    parts[0], parts[1], parts[2], parts[3], parts[4], parts[5], true,
                ),
                n => {
                    return Err(HexError::Parse(format!(
                        "invalid cron expression {raw:?}: expected 5 or 6 fields, got {n}"
                    )));
                }
            };

        let seconds = parse_field(sec_str, 0, 59, false, None)?;
        let minutes = parse_field(min_str, 0, 59, false, None)?;
        let hours = parse_field(hour_str, 0, 23, false, None)?;
        let dom = parse_field(dom_str, 1, 31, true, None)?;
        let months = parse_field(mon_str, 1, 12, false, Some(parse_month_name))?;
        let dow = parse_dow_field(dow_str)?;

        Ok(Self {
            expr: trimmed.to_owned(),
            seconds,
            minutes,
            hours,
            dom,
            months,
            dow,
            has_seconds_field,
        })
    }

    pub fn expression(&self) -> &str {
        &self.expr
    }

    pub fn has_seconds_field(&self) -> bool {
        self.has_seconds_field
    }

    /// Report whether `dt` matches this schedule (second-accurate; 5-field expressions match at second `0`).
    pub fn matches<Tz: TimeZone>(&self, dt: &DateTime<Tz>) -> bool {
        self.matches_naive(dt.naive_local())
    }

    /// Report whether `dt` matches at minute granularity (ignoring seconds).
    pub fn matches_minute<Tz: TimeZone>(&self, dt: &DateTime<Tz>) -> bool {
        let naive = dt.naive_local();
        self.months.contains(naive.month())
            && self.day_matches(naive.day(), naive.weekday().num_days_from_sunday())
            && self.hours.contains(naive.hour())
            && self.minutes.contains(naive.minute())
    }

    pub fn matches_naive(&self, dt: NaiveDateTime) -> bool {
        self.months.contains(dt.month())
            && self.day_matches(dt.day(), dt.weekday().num_days_from_sunday())
            && self.hours.contains(dt.hour())
            && self.minutes.contains(dt.minute())
            && self.seconds.contains(dt.second())
    }

    /// Compute the earliest UTC timestamp strictly after `after` matching this schedule.
    pub fn next_after(&self, after: DateTime<Utc>) -> Option<DateTime<Utc>> {
        self.next_after_naive(after.naive_utc())
            .map(|naive| Utc.from_utc_datetime(&naive))
    }

    /// Compute the earliest `NaiveDateTime` strictly after `after` matching this schedule.
    pub fn next_after_naive(&self, after: NaiveDateTime) -> Option<NaiveDateTime> {
        let base = after.with_nanosecond(0)?;
        let mut t = base + Duration::seconds(1);
        let max_year = after.year() + 5;

        while t.year() <= max_year {
            if !self.months.contains(t.month()) {
                let (ny, nm) = if t.month() == 12 {
                    (t.year() + 1, 1)
                } else {
                    (t.year(), t.month() + 1)
                };
                t = NaiveDate::from_ymd_opt(ny, nm, 1)?.and_hms_opt(0, 0, 0)?;
                continue;
            }
            if !self.day_matches(t.day(), t.weekday().num_days_from_sunday()) {
                let next_day = t.date().succ_opt()?;
                t = next_day.and_hms_opt(0, 0, 0)?;
                continue;
            }
            if !self.hours.contains(t.hour()) {
                let next_hour = (t + Duration::hours(1))
                    .with_minute(0)?
                    .with_second(0)?;
                t = next_hour;
                continue;
            }
            if !self.minutes.contains(t.minute()) {
                let next_min = (t + Duration::minutes(1)).with_second(0)?;
                t = next_min;
                continue;
            }
            if !self.seconds.contains(t.second()) {
                t += Duration::seconds(1);
                continue;
            }
            return Some(t);
        }
        None
    }

    fn day_matches(&self, dom: u32, dow_sun0: u32) -> bool {
        match (self.dom.is_wildcard, self.dow.is_wildcard) {
            (true, true) => true,
            (false, true) => self.dom.contains(dom),
            (true, false) => self.dow.contains(dow_sun0),
            // Standard Vixie / robfig/cron semantics: when both dom and dow are restricted,
            // either matching fires the schedule.
            (false, false) => self.dom.contains(dom) || self.dow.contains(dow_sun0),
        }
    }
}

/// Quick validation check for 5- or 6-field Cron expressions.
pub fn is_valid_cron(expr: &str) -> bool {
    CronSchedule::parse(expr).is_ok()
}

fn parse_month_name(tok: &str) -> Option<u32> {
    match tok.to_ascii_uppercase().as_str() {
        "JAN" => Some(1),
        "FEB" => Some(2),
        "MAR" => Some(3),
        "APR" => Some(4),
        "MAY" => Some(5),
        "JUN" => Some(6),
        "JUL" => Some(7),
        "AUG" => Some(8),
        "SEP" => Some(9),
        "OCT" => Some(10),
        "NOV" => Some(11),
        "DEC" => Some(12),
        _ => None,
    }
}

fn parse_dow_name(tok: &str) -> Option<u32> {
    match tok.to_ascii_uppercase().as_str() {
        "SUN" => Some(0),
        "MON" => Some(1),
        "TUE" => Some(2),
        "WED" => Some(3),
        "THU" => Some(4),
        "FRI" => Some(5),
        "SAT" => Some(6),
        _ => None,
    }
}

fn parse_dow_field(raw: &str) -> Result<CronField> {
    let parsed = parse_field(raw, 0, 7, true, Some(parse_dow_name))?;
    let mut mask = parsed.mask;
    // Map Sunday=7 onto bit 0.
    if (mask & (1u64 << 7)) != 0 {
        mask |= 1u64 << 0;
        mask &= !(1u64 << 7);
    }
    Ok(CronField {
        mask,
        is_wildcard: parsed.is_wildcard,
    })
}

fn parse_field(
    raw: &str,
    min: u32,
    max: u32,
    allow_question: bool,
    name_parser: Option<fn(&str) -> Option<u32>>,
) -> Result<CronField> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err(HexError::Parse("empty cron field".into()));
    }
    if trimmed == "*" || (allow_question && trimmed == "?") {
        let mut mask = 0u64;
        for v in min..=max {
            mask |= 1u64 << v;
        }
        return Ok(CronField {
            mask,
            is_wildcard: true,
        });
    }

    let mut mask = 0u64;
    for item in trimmed.split(',') {
        let part = item.trim();
        if part.is_empty() {
            return Err(HexError::Parse(format!(
                "empty list element in cron field {raw:?}"
            )));
        }

        let (range_part, step) = if let Some((lhs, rhs)) = part.split_once('/') {
            let step: u32 = rhs.trim().parse().map_err(|_| {
                HexError::Parse(format!("invalid step {rhs:?} in cron field {raw:?}"))
            })?;
            if step == 0 {
                return Err(HexError::Parse(format!(
                    "step cannot be 0 in cron field {raw:?}"
                )));
            }
            (lhs.trim(), step)
        } else {
            (part, 1u32)
        };

        let (start, end) = if range_part == "*" || (allow_question && range_part == "?") {
            (min, max)
        } else if let Some((a, b)) = range_part.split_once('-') {
            let start = parse_atom(a.trim(), min, max, name_parser)?;
            let end = parse_atom(b.trim(), min, max, name_parser)?;
            if start > end {
                return Err(HexError::Parse(format!(
                    "range start {start} > end {end} in cron field {raw:?}"
                )));
            }
            (start, end)
        } else {
            let val = parse_atom(range_part, min, max, name_parser)?;
            if part.contains('/') {
                (val, max)
            } else {
                (val, val)
            }
        };

        let mut cur = start;
        while cur <= end {
            mask |= 1u64 << cur;
            cur = cur.saturating_add(step);
        }
    }

    if mask == 0 {
        return Err(HexError::Parse(format!(
            "cron field {raw:?} matched no values"
        )));
    }
    Ok(CronField {
        mask,
        is_wildcard: false,
    })
}

fn parse_atom(
    tok: &str,
    min: u32,
    max: u32,
    name_parser: Option<fn(&str) -> Option<u32>>,
) -> Result<u32> {
    let val = if let Ok(n) = tok.parse::<u32>() {
        n
    } else if let Some(parser) = name_parser
        && let Some(n) = parser(tok)
    {
        n
    } else {
        return Err(HexError::Parse(format!("invalid cron token {tok:?}")));
    };
    if val < min || val > max {
        return Err(HexError::Parse(format!(
            "cron value {val} out of bounds [{min}, {max}]"
        )));
    }
    Ok(val)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn utc(y: i32, m: u32, d: u32, hh: u32, mm: u32, ss: u32) -> DateTime<Utc> {
        Utc.with_ymd_and_hms(y, m, d, hh, mm, ss).unwrap()
    }

    #[test]
    fn parses_five_field_cron_and_computes_next_after() {
        let sched = CronSchedule::parse("*/10 * * * *").unwrap();
        assert!(!sched.has_seconds_field());
        assert!(sched.matches(&utc(2026, 6, 15, 12, 20, 0)));
        assert!(!sched.matches(&utc(2026, 6, 15, 12, 20, 5)));
        assert_eq!(
            sched.next_after(utc(2026, 6, 15, 12, 20, 0)),
            Some(utc(2026, 6, 15, 12, 30, 0))
        );
        assert_eq!(
            sched.next_after(utc(2026, 6, 15, 12, 55, 10)),
            Some(utc(2026, 6, 15, 13, 0, 0))
        );

        let daily = CronSchedule::parse("20 4 * * *").unwrap();
        assert_eq!(
            daily.next_after(utc(2026, 6, 15, 4, 20, 0)),
            Some(utc(2026, 6, 16, 4, 20, 0))
        );
    }

    #[test]
    fn parses_six_field_robfig_cron_ranges_lists_and_names() {
        let sched = CronSchedule::parse("15,45 */5 8-18 * JAN,JUN MON-FRI").unwrap();
        assert!(sched.has_seconds_field());
        // 2026-06-15 is Monday
        assert!(sched.matches(&utc(2026, 6, 15, 8, 5, 15)));
        assert!(sched.matches(&utc(2026, 6, 15, 8, 5, 45)));
        assert!(!sched.matches(&utc(2026, 6, 15, 8, 5, 30)));
        assert!(!sched.matches(&utc(2026, 6, 14, 8, 5, 15))); // Sunday

        assert_eq!(
            sched.next_after(utc(2026, 6, 15, 8, 5, 15)),
            Some(utc(2026, 6, 15, 8, 5, 45))
        );
        assert_eq!(
            sched.next_after(utc(2026, 6, 15, 8, 5, 45)),
            Some(utc(2026, 6, 15, 8, 10, 15))
        );
    }

    #[test]
    fn supports_sunday_7_descriptors_and_rejects_invalid() {
        let sun = CronSchedule::parse("0 9 * * 7").unwrap();
        // 2026-06-14 is Sunday
        assert!(sun.matches(&utc(2026, 6, 14, 9, 0, 0)));

        let hourly = CronSchedule::parse("@hourly").unwrap();
        assert_eq!(
            hourly.next_after(utc(2026, 6, 15, 10, 15, 0)),
            Some(utc(2026, 6, 15, 11, 0, 0))
        );

        assert!(!is_valid_cron(""));
        assert!(!is_valid_cron("* * *"));
        assert!(!is_valid_cron("*/0 * * * *"));
        assert!(!is_valid_cron("60 * * * *"));
        assert!(!is_valid_cron("0 10-5 * * *"));
        assert!(!is_valid_cron("0 0 32 * *"));
    }
}
