package gcfg

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

const TrustedProxyPrivateRangesToken = "private_ranges"

var privateProxyRangeCIDRs = []string{
	"127.0.0.0/8",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"::1/128",
	"fc00::/7",
}

var privateProxyRangePrefixes = func() []netip.Prefix {
	out := make([]netip.Prefix, 0, len(privateProxyRangeCIDRs))
	for _, cidr := range privateProxyRangeCIDRs {
		out = append(out, netip.MustParsePrefix(cidr))
	}
	return out
}()

// PrivateProxyRangesCIDR returns a copy of the built-in private/loopback CIDR list
// represented by the "private_ranges" trusted_proxies shorthand.
func PrivateProxyRangesCIDR() []string {
	out := make([]string, len(privateProxyRangeCIDRs))
	copy(out, privateProxyRangeCIDRs)
	return out
}

// NormalizeTrustedProxies splits comma/whitespace-separated trusted proxy tokens,
// canonicalizes the "private" alias to "private_ranges", and deduplicates entries.
func NormalizeTrustedProxies(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		for _, part := range strings.FieldsFunc(item, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
		}) {
			token := strings.TrimSpace(part)
			if token == "" {
				continue
			}
			lower := strings.ToLower(token)
			if lower == TrustedProxyPrivateRangesToken || lower == "private" {
				token = TrustedProxyPrivateRangesToken
				lower = TrustedProxyPrivateRangesToken
			}
			if _, dup := seen[lower]; dup {
				continue
			}
			seen[lower] = struct{}{}
			out = append(out, token)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseTrustedProxyEntry parses a single trusted proxy entry (IP, CIDR, or "private_ranges").
func ParseTrustedProxyEntry(entry string) ([]netip.Prefix, string, error) {
	token := strings.TrimSpace(entry)
	if token == "" {
		return nil, "", fmt.Errorf("empty trusted proxy entry")
	}
	lower := strings.ToLower(token)
	if lower == TrustedProxyPrivateRangesToken || lower == "private" {
		out := make([]netip.Prefix, len(privateProxyRangePrefixes))
		copy(out, privateProxyRangePrefixes)
		return out, TrustedProxyPrivateRangesToken, nil
	}
	if strings.Contains(token, "/") {
		prefix, err := netip.ParsePrefix(token)
		if err != nil {
			return nil, "", fmt.Errorf("invalid CIDR %q: %w", token, err)
		}
		prefix = normalizePrefix(prefix)
		return []netip.Prefix{prefix}, prefix.String(), nil
	}
	addr, err := netip.ParseAddr(strings.Trim(token, "[]"))
	if err != nil {
		return nil, "", fmt.Errorf("invalid IP or CIDR %q: %w", token, err)
	}
	addr = addr.Unmap()
	prefix := netip.PrefixFrom(addr, addr.BitLen())
	return []netip.Prefix{prefix}, prefix.String(), nil
}

func normalizePrefix(p netip.Prefix) netip.Prefix {
	addr := p.Addr()
	if addr.Is4In6() && p.Bits() >= 96 {
		unmapped := addr.Unmap()
		return netip.PrefixFrom(unmapped, p.Bits()-96).Masked()
	}
	return p.Masked()
}

// ValidateTrustedProxies checks that every entry in raw is a valid IP, CIDR, or "private_ranges".
func ValidateTrustedProxies(raw []string) error {
	for _, entry := range NormalizeTrustedProxies(raw) {
		if _, _, err := ParseTrustedProxyEntry(entry); err != nil {
			return err
		}
	}
	return nil
}

// ParseTrustedProxyPrefixes parses all valid entries into deduplicated netip.Prefix values
// and returns any invalid entries separately so runtime reloads remain resilient.
func ParseTrustedProxyPrefixes(raw []string) ([]netip.Prefix, []string) {
	normalized := NormalizeTrustedProxies(raw)
	if len(normalized) == 0 {
		return nil, nil
	}
	seen := make(map[netip.Prefix]struct{}, len(normalized))
	prefixes := make([]netip.Prefix, 0, len(normalized))
	var invalid []string
	for _, entry := range normalized {
		parsed, _, err := ParseTrustedProxyEntry(entry)
		if err != nil {
			invalid = append(invalid, entry)
			continue
		}
		for _, p := range parsed {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			prefixes = append(prefixes, p)
		}
	}
	if len(prefixes) == 0 {
		prefixes = nil
	}
	return prefixes, invalid
}

// CaddyfileTrustedProxyArgs returns valid arguments suitable for Caddy's
// `servers { trusted_proxies static <args...> }` directive.
func CaddyfileTrustedProxyArgs(raw []string) []string {
	normalized := NormalizeTrustedProxies(raw)
	if len(normalized) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(normalized))
	out := make([]string, 0, len(normalized))
	for _, entry := range normalized {
		_, caddyToken, err := ParseTrustedProxyEntry(entry)
		if err != nil {
			continue
		}
		if _, dup := seen[caddyToken]; dup {
			continue
		}
		seen[caddyToken] = struct{}{}
		out = append(out, caddyToken)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseClientIPToken parses an IP token (optionally bracketed, with port or IPv6 zone)
// and unmaps IPv4-mapped IPv6 addresses to IPv4.
func ParseClientIPToken(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(strings.Trim(raw, `"`))
	if s == "" {
		return netip.Addr{}, false
	}
	if addr, ok := parseBareIPAddr(s); ok {
		return addr, true
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		if addr, ok := parseBareIPAddr(host); ok {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

func parseBareIPAddr(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if idx := strings.IndexByte(s, '%'); idx >= 0 {
		s = s[:idx]
	}
	if s == "" {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// IsIPTrusted reports whether addr matches any configured trusted proxy prefix.
func IsIPTrusted(addr netip.Addr, trusted []netip.Prefix) bool {
	if !addr.IsValid() || len(trusted) == 0 {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// ResolveClientIP determines the real client IP for an HTTP request using explicit
// trusted_proxies validation and right-to-left X-Forwarded-For stripping:
//   - If remoteAddr does not match trusted, forwarding headers are ignored and remoteAddr is returned.
//   - If remoteAddr matches trusted, X-Forwarded-For is walked from right to left, stripping trusted
//     proxy hops until the first untrusted IP is found.
//   - If all valid hops in X-Forwarded-For are trusted, the earliest (leftmost) valid trusted hop is returned.
//   - If X-Forwarded-For is absent, a valid X-Real-Ip header is used as a fallback; otherwise remoteAddr is returned.
func ResolveClientIP(remoteAddr string, header http.Header, trusted []netip.Prefix) (string, bool) {
	remoteIP, ok := ParseClientIPToken(remoteAddr)
	if !ok {
		host := strings.TrimSpace(remoteAddr)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = strings.TrimSpace(h)
		}
		return host, false
	}
	if !IsIPTrusted(remoteIP, trusted) {
		return remoteIP.String(), false
	}

	if header != nil {
		if xffValues := header.Values("X-Forwarded-For"); len(xffValues) > 0 {
			parts := strings.Split(strings.Join(xffValues, ","), ",")
			hasNonEmptyToken := false
			var earliestTrusted netip.Addr
			for i := len(parts) - 1; i >= 0; i-- {
				part := strings.TrimSpace(parts[i])
				if part == "" {
					continue
				}
				hasNonEmptyToken = true
				addr, valid := ParseClientIPToken(part)
				if !valid {
					// Stop walking left past malformed tokens so untrusted left-side values cannot be spoofed.
					break
				}
				if !IsIPTrusted(addr, trusted) {
					return addr.String(), true
				}
				earliestTrusted = addr
			}
			if earliestTrusted.IsValid() {
				return earliestTrusted.String(), true
			}
			if hasNonEmptyToken {
				return remoteIP.String(), true
			}
		}

		if rawRealIP := strings.TrimSpace(header.Get("X-Real-Ip")); rawRealIP != "" {
			if addr, valid := ParseClientIPToken(rawRealIP); valid {
				return addr.String(), true
			}
		}
	}

	return remoteIP.String(), true
}
