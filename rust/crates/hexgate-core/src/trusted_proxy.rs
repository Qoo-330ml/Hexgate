//! Strict trusted-proxy CIDR validation and right-to-left `X-Forwarded-For` client IP resolution,
//! strictly aligned with Go's `internal/gcfg/trusted_proxies.go`.

use std::collections::HashSet;
use std::fmt;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};

use crate::error::{HexError, Result};

/// Canonical shorthand token expanding to built-in private/loopback proxy ranges.
pub const TRUSTED_PROXY_PRIVATE_RANGES_TOKEN: &str = "private_ranges";

const PRIVATE_PROXY_RANGE_CIDRS: &[&str] = &[
    "127.0.0.0/8",
    "10.0.0.0/8",
    "172.16.0.0/12",
    "192.168.0.0/16",
    "::1/128",
    "fc00::/7",
];

/// Return the built-in private/loopback CIDR list represented by `"private_ranges"`.
pub fn private_proxy_ranges_cidr() -> &'static [&'static str] {
    PRIVATE_PROXY_RANGE_CIDRS
}

/// Normalized IPv4 or IPv6 CIDR prefix (with IPv4-mapped IPv6 addresses unmapped to IPv4).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum IpPrefix {
    V4 { network: u32, prefix_len: u8 },
    V6 { network: u128, prefix_len: u8 },
}

impl IpPrefix {
    pub fn from_ip(ip: IpAddr) -> Self {
        match unmap_ip(ip) {
            IpAddr::V4(v4) => Self::V4 {
                network: u32::from(v4),
                prefix_len: 32,
            },
            IpAddr::V6(v6) => Self::V6 {
                network: u128::from(v6),
                prefix_len: 128,
            },
        }
    }

    pub fn parse(cidr: &str) -> Result<Self> {
        let (addr_str, bits_str) = cidr
            .trim()
            .split_once('/')
            .ok_or_else(|| HexError::InvalidInput(format!("invalid CIDR {cidr:?}")))?;
        let bits: u8 = bits_str
            .trim()
            .parse()
            .map_err(|_| HexError::InvalidInput(format!("invalid CIDR prefix length in {cidr:?}")))?;
        let ip: IpAddr = addr_str
            .trim()
            .parse()
            .map_err(|_| HexError::InvalidInput(format!("invalid CIDR address in {cidr:?}")))?;
        match ip {
            IpAddr::V4(v4) => {
                if bits > 32 {
                    return Err(HexError::InvalidInput(format!(
                        "IPv4 prefix length {bits} > 32 in {cidr:?}"
                    )));
                }
                let mask = v4_mask(bits);
                Ok(Self::V4 {
                    network: u32::from(v4) & mask,
                    prefix_len: bits,
                })
            }
            IpAddr::V6(v6) => {
                if bits > 128 {
                    return Err(HexError::InvalidInput(format!(
                        "IPv6 prefix length {bits} > 128 in {cidr:?}"
                    )));
                }
                if let Some(v4) = v6.to_ipv4_mapped()
                    && bits >= 96
                {
                    let v4_bits = bits - 96;
                    let mask = v4_mask(v4_bits);
                    return Ok(Self::V4 {
                        network: u32::from(v4) & mask,
                        prefix_len: v4_bits,
                    });
                }
                let mask = v6_mask(bits);
                Ok(Self::V6 {
                    network: u128::from(v6) & mask,
                    prefix_len: bits,
                })
            }
        }
    }

    pub fn contains(&self, ip: IpAddr) -> bool {
        match (*self, unmap_ip(ip)) {
            (
                Self::V4 {
                    network,
                    prefix_len,
                },
                IpAddr::V4(v4),
            ) => (u32::from(v4) & v4_mask(prefix_len)) == network,
            (
                Self::V6 {
                    network,
                    prefix_len,
                },
                IpAddr::V6(v6),
            ) => (u128::from(v6) & v6_mask(prefix_len)) == network,
            _ => false,
        }
    }
}

impl fmt::Display for IpPrefix {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match *self {
            Self::V4 {
                network,
                prefix_len,
            } => write!(f, "{}/{prefix_len}", Ipv4Addr::from(network)),
            Self::V6 {
                network,
                prefix_len,
            } => write!(f, "{}/{prefix_len}", Ipv6Addr::from(network)),
        }
    }
}

fn v4_mask(bits: u8) -> u32 {
    if bits == 0 {
        0
    } else {
        u32::MAX << (32 - bits)
    }
}

fn v6_mask(bits: u8) -> u128 {
    if bits == 0 {
        0
    } else {
        u128::MAX << (128 - bits)
    }
}

/// Unmap IPv4-mapped IPv6 addresses (`::ffff:a.b.c.d`) to plain IPv4.
pub fn unmap_ip(ip: IpAddr) -> IpAddr {
    match ip {
        IpAddr::V4(v4) => IpAddr::V4(v4),
        IpAddr::V6(v6) => match v6.to_ipv4_mapped() {
            Some(v4) => IpAddr::V4(v4),
            None => IpAddr::V6(v6),
        },
    }
}

/// Split comma/semicolon/whitespace-separated trusted proxy tokens, canonicalize `"private"`
/// to `"private_ranges"`, and deduplicate entries preserving order.
pub fn normalize_trusted_proxies(raw: &[String]) -> Vec<String> {
    let mut seen = HashSet::new();
    let mut out = Vec::new();
    for item in raw {
        for part in item.split([',', ';', ' ', '\t', '\r', '\n']) {
            let token = part.trim();
            if token.is_empty() {
                continue;
            }
            let lower = token.to_ascii_lowercase();
            let (canon, key) = if lower == TRUSTED_PROXY_PRIVATE_RANGES_TOKEN || lower == "private"
            {
                (
                    TRUSTED_PROXY_PRIVATE_RANGES_TOKEN.to_owned(),
                    TRUSTED_PROXY_PRIVATE_RANGES_TOKEN.to_owned(),
                )
            } else {
                (token.to_owned(), lower)
            };
            if seen.insert(key) {
                out.push(canon);
            }
        }
    }
    out
}

/// Parse a single trusted proxy entry (IP, CIDR, or `"private"` / `"private_ranges"`).
/// Explicitly rejects `"*"` and malformed tokens.
pub fn parse_trusted_proxy_entry(entry: &str) -> Result<(Vec<IpPrefix>, String)> {
    let token = entry.trim();
    if token.is_empty() {
        return Err(HexError::InvalidInput("empty trusted proxy entry".into()));
    }
    if token == "*" {
        return Err(HexError::InvalidInput(
            "wildcard \"*\" is forbidden in trusted_proxies".into(),
        ));
    }
    let lower = token.to_ascii_lowercase();
    if lower == TRUSTED_PROXY_PRIVATE_RANGES_TOKEN || lower == "private" {
        let prefixes = PRIVATE_PROXY_RANGE_CIDRS
            .iter()
            .map(|c| IpPrefix::parse(c).expect("static private CIDR"))
            .collect();
        return Ok((prefixes, TRUSTED_PROXY_PRIVATE_RANGES_TOKEN.to_owned()));
    }
    if token.contains('/') {
        let prefix = IpPrefix::parse(token)?;
        let label = prefix.to_string();
        return Ok((vec![prefix], label));
    }
    let stripped = token.trim_start_matches('[').trim_end_matches(']');
    let addr: IpAddr = stripped.parse().map_err(|_| {
        HexError::InvalidInput(format!("invalid IP or CIDR in trusted_proxies: {token:?}"))
    })?;
    let prefix = IpPrefix::from_ip(addr);
    let label = prefix.to_string();
    Ok((vec![prefix], label))
}

/// Validate that every entry in `raw` is a valid IP, CIDR, or `"private"` / `"private_ranges"`
/// (rejecting `"*"` and any illegal entries).
pub fn validate_trusted_proxies(raw: &[String]) -> Result<()> {
    for entry in normalize_trusted_proxies(raw) {
        let _ = parse_trusted_proxy_entry(&entry)?;
    }
    Ok(())
}

/// Parse all valid entries into deduplicated [`IpPrefix`] values and return invalid tokens separately.
pub fn parse_trusted_proxy_prefixes(raw: &[String]) -> (Vec<IpPrefix>, Vec<String>) {
    let normalized = normalize_trusted_proxies(raw);
    let mut seen = HashSet::new();
    let mut prefixes = Vec::new();
    let mut invalid = Vec::new();
    for entry in normalized {
        match parse_trusted_proxy_entry(&entry) {
            Ok((parsed, _)) => {
                for p in parsed {
                    if seen.insert(p) {
                        prefixes.push(p);
                    }
                }
            }
            Err(_) => invalid.push(entry),
        }
    }
    (prefixes, invalid)
}

/// Parse an IP token (optionally quoted, bracketed, with `:port` or IPv6 `%zone`)
/// and unmap IPv4-mapped IPv6 addresses to IPv4.
pub fn parse_client_ip_token(raw: &str) -> Option<IpAddr> {
    let s = raw.trim().trim_matches('"').trim();
    if s.is_empty() {
        return None;
    }
    if let Some(ip) = parse_bare_ip(s) {
        return Some(ip);
    }
    if let Ok(sock) = s.parse::<SocketAddr>() {
        return Some(unmap_ip(sock.ip()));
    }
    // Handle bracketed IPv6 with zone + port like `[fe80::1%eth0]:8080`
    if let Some(rest) = s.strip_prefix('[')
        && let Some((host, _port)) = rest.split_once("]:")
    {
        return parse_bare_ip(host);
    }
    None
}

fn parse_bare_ip(raw: &str) -> Option<IpAddr> {
    let mut s = raw.trim();
    if let Some(inner) = s.strip_prefix('[').and_then(|x| x.strip_suffix(']')) {
        s = inner;
    }
    if let Some((before_zone, _)) = s.split_once('%') {
        s = before_zone;
    }
    if s.is_empty() {
        return None;
    }
    s.parse::<IpAddr>().ok().map(unmap_ip)
}

/// Report whether `addr` matches any configured trusted proxy prefix.
pub fn is_ip_trusted(addr: IpAddr, trusted: &[IpPrefix]) -> bool {
    if trusted.is_empty() {
        return false;
    }
    let unmapped = unmap_ip(addr);
    trusted.iter().any(|p| p.contains(unmapped))
}

/// Determine the real client IP for an HTTP request using explicit `trusted_proxies` validation
/// and right-to-left `X-Forwarded-For` stripping (stopping immediately on malformed tokens):
///
/// - If `remote_addr` does not match `trusted`, forwarding headers are ignored (`(remote_ip, false)`).
/// - If `remote_addr` matches `trusted`, `X-Forwarded-For` values are walked right-to-left,
///   stripping trusted proxy hops until the first untrusted valid IP is found.
/// - On a malformed token in `X-Forwarded-For`, leftward traversal stops immediately to prevent spoofing.
/// - If all valid hops in `X-Forwarded-For` are trusted, returns the earliest (leftmost) valid trusted hop.
/// - Only when `X-Forwarded-For` has no non-empty tokens does it fall back to `X-Real-Ip`.
pub fn resolve_client_ip(
    remote_addr: &str,
    x_forwarded_for: &[&str],
    x_real_ip: Option<&str>,
    trusted: &[IpPrefix],
) -> (String, bool) {
    let Some(remote_ip) = parse_client_ip_token(remote_addr) else {
        let host = remote_addr.trim();
        if let Some((h, _)) = host.rsplit_once(':')
            && !h.contains(':')
        {
            return (h.trim().to_owned(), false);
        }
        return (host.to_owned(), false);
    };

    if !is_ip_trusted(remote_ip, trusted) {
        return (remote_ip.to_string(), false);
    }

    if !x_forwarded_for.is_empty() {
        let joined = x_forwarded_for.join(",");
        let parts: Vec<&str> = joined.split(',').collect();
        let mut has_non_empty_token = false;
        let mut earliest_trusted: Option<IpAddr> = None;

        for part in parts.iter().rev() {
            let trimmed = part.trim();
            if trimmed.is_empty() {
                continue;
            }
            has_non_empty_token = true;
            let Some(addr) = parse_client_ip_token(trimmed) else {
                // Stop walking left past malformed tokens so untrusted left-side values cannot be spoofed.
                break;
            };
            if !is_ip_trusted(addr, trusted) {
                return (addr.to_string(), true);
            }
            earliest_trusted = Some(addr);
        }

        if let Some(addr) = earliest_trusted {
            return (addr.to_string(), true);
        }
        if has_non_empty_token {
            return (remote_ip.to_string(), true);
        }
    }

    if let Some(real_ip) = x_real_ip
        && let Some(addr) = parse_client_ip_token(real_ip)
    {
        return (addr.to_string(), true);
    }

    (remote_ip.to_string(), true)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn normalizes_validates_and_rejects_wildcard() {
        let got = normalize_trusted_proxies(&[
            " 192.168.10.6/32, private ".into(),
            "10.0.0.0/8\n192.168.10.6/32".into(),
            "PRIVATE_RANGES".into(),
        ]);
        assert_eq!(got, vec!["192.168.10.6/32", "private_ranges", "10.0.0.0/8"]);
        assert!(validate_trusted_proxies(&got).is_ok());
        assert!(validate_trusted_proxies(&["192.168.10.6".into(), "2001:db8::/32".into()]).is_ok());
        assert!(validate_trusted_proxies(&["*".into()]).is_err());
        assert!(validate_trusted_proxies(&["192.168.10.6/32".into(), "not-an-ip".into()]).is_err());
        assert!(validate_trusted_proxies(&["192.168.10.6/33".into()]).is_err());
    }

    #[test]
    fn resolve_client_ip_matches_all_go_security_cases() {
        let (lucky, invalid) = parse_trusted_proxy_prefixes(&["192.168.10.6/32".into()]);
        assert!(invalid.is_empty());
        let (multi, _) =
            parse_trusted_proxy_prefixes(&["192.168.10.6/32".into(), "10.0.0.2/32".into()]);
        let (priv_ranges, _) = parse_trusted_proxy_prefixes(&["private".into()]);

        // 1. Empty trusted ignores XFF & X-Real-Ip
        assert_eq!(
            resolve_client_ip("192.168.10.6:54321", &["180.164.8.134"], Some("1.2.3.4"), &[]),
            ("192.168.10.6".into(), false)
        );
        // 2. Untrusted remote ignores XFF
        assert_eq!(
            resolve_client_ip(
                "192.168.10.99:54321",
                &["180.164.8.134"],
                Some("1.2.3.4"),
                &lucky
            ),
            ("192.168.10.99".into(), false)
        );
        // 3. Trusted proxy strips self from right and returns public IP
        assert_eq!(
            resolve_client_ip(
                "192.168.10.6:54321",
                &["180.164.8.134, 192.168.10.6"],
                None,
                &lucky
            ),
            ("180.164.8.134".into(), true)
        );
        // 4. Spoofed leftmost XFF ignored by walking right-to-left
        assert_eq!(
            resolve_client_ip(
                "192.168.10.6:54321",
                &["1.1.1.1, 180.164.8.134"],
                Some("2.2.2.2"),
                &lucky
            ),
            ("180.164.8.134".into(), true)
        );
        // 5. Multi-hop trusted proxies across multiple header values
        assert_eq!(
            resolve_client_ip(
                "192.168.10.6:54321",
                &["1.1.1.1, 180.164.8.134", "10.0.0.2"],
                None,
                &multi
            ),
            ("180.164.8.134".into(), true)
        );
        // 6. private_ranges preserves LAN client when all hops are private
        assert_eq!(
            resolve_client_ip(
                "192.168.10.6:54321",
                &["192.168.10.50, 192.168.10.6"],
                None,
                &priv_ranges
            ),
            ("192.168.10.50".into(), true)
        );
        // 7. IPv4-mapped IPv6 remote matches IPv4 CIDR
        assert_eq!(
            resolve_client_ip(
                "[::ffff:192.168.10.6]:54321",
                &["240e:3b4:1234::56, ::ffff:192.168.10.6"],
                None,
                &lucky
            ),
            ("240e:3b4:1234::56".into(), true)
        );
        // 8. Fallback to X-Real-Ip when XFF absent
        assert_eq!(
            resolve_client_ip("192.168.10.6:54321", &[], Some("180.164.8.134"), &lucky),
            ("180.164.8.134".into(), true)
        );
        // 9. Malformed rightmost XFF stops leftward walk and falls back to remote_ip
        assert_eq!(
            resolve_client_ip(
                "192.168.10.6:54321",
                &["180.164.8.134, not-an-ip"],
                Some("2.2.2.2"),
                &lucky
            ),
            ("192.168.10.6".into(), true)
        );
    }
}
