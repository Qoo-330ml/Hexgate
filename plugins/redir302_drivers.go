package plugins

import (
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/netip"
	neturl "net/url"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func (r *Redir302) extractIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func (r *Redir302) setTrustedProxiesLocked(raw []string) {
	normalized := gcfg.NormalizeTrustedProxies(raw)
	prefixes, invalid := gcfg.ParseTrustedProxyPrefixes(normalized)
	r.TrustedProxies = normalized
	r.trustedProxyPrefixes = prefixes
	r.trustedProxyCompiled = true
	if len(invalid) > 0 && r.logger != nil {
		r.logger.Warn("忽略无效的 trusted_proxies 配置项", zap.Strings("invalid", invalid))
	}
}

func (r *Redir302) compileTrustedProxies() {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.trustedProxyCompiled && !r.LockTrustedProxies {
		return
	}
	r.setTrustedProxiesLocked(r.TrustedProxies)
}

func (r *Redir302) getTrustedProxyPrefixes() []netip.Prefix {
	if r == nil {
		return nil
	}
	r.stateMu.RLock()
	if r.trustedProxyCompiled {
		prefixes := r.trustedProxyPrefixes
		r.stateMu.RUnlock()
		return prefixes
	}
	raw := r.TrustedProxies
	r.stateMu.RUnlock()
	if len(raw) == 0 {
		return nil
	}
	prefixes, _ := gcfg.ParseTrustedProxyPrefixes(raw)
	return prefixes
}

func (r *Redir302) resolveClientIP(req *http.Request) (string, bool) {
	if req == nil {
		return "", false
	}
	return gcfg.ResolveClientIP(req.RemoteAddr, req.Header, r.getTrustedProxyPrefixes())
}

func (r *Redir302) requestClientIP(req *http.Request) string {
	clientIP, _ := r.resolveClientIP(req)
	return clientIP
}

func (r *Redir302) requestScheme(req *http.Request) string {
	if req == nil {
		return "http"
	}
	_, fromTrusted := r.resolveClientIP(req)
	if fromTrusted {
		if proto := normalizeForwardedProto(req.Header.Get("X-Forwarded-Proto")); proto != "" {
			return proto
		}
	}
	if req.TLS != nil {
		return "https"
	}
	return "http"
}

func normalizeForwardedProto(raw string) string {
	if raw == "" {
		return ""
	}
	first, _, _ := strings.Cut(raw, ",")
	switch strings.ToLower(strings.TrimSpace(first)) {
	case "http":
		return "http"
	case "https":
		return "https"
	default:
		return ""
	}
}

// applyForwardedClientHeaders converges forwarding headers for downstream services (Lux / Emby / Jellyfin):
// it strips Forwarded, overwrites X-Forwarded-For and X-Real-Ip with the single validated client IP,
// and propagates X-Forwarded-Proto / X-Forwarded-Host only from trusted proxies.
func (r *Redir302) applyForwardedClientHeaders(dst http.Header, req *http.Request) string {
	if dst == nil || req == nil {
		return ""
	}
	clientIP, fromTrusted := r.resolveClientIP(req)
	dst.Del("Forwarded")
	if clientIP != "" {
		dst.Set("X-Forwarded-For", clientIP)
		dst.Set("X-Real-Ip", clientIP)
	} else {
		dst.Del("X-Forwarded-For")
		dst.Del("X-Real-Ip")
	}

	proto := "http"
	if req.TLS != nil {
		proto = "https"
	}
	if fromTrusted {
		if incomingProto := normalizeForwardedProto(req.Header.Get("X-Forwarded-Proto")); incomingProto != "" {
			proto = incomingProto
		}
	}
	dst.Set("X-Forwarded-Proto", proto)

	host := strings.TrimSpace(req.Host)
	if fromTrusted {
		if incomingHost := strings.TrimSpace(req.Header.Get("X-Forwarded-Host")); incomingHost != "" {
			firstHost, _, _ := strings.Cut(incomingHost, ",")
			if trimmed := strings.TrimSpace(firstHost); trimmed != "" {
				host = trimmed
			}
		}
	}
	if host != "" {
		dst.Set("X-Forwarded-Host", host)
	} else {
		dst.Del("X-Forwarded-Host")
	}
	return clientIP
}

func standardSTRMHost(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if u, err := neturl.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	host = strings.TrimRight(host, "/")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return net.JoinHostPort(host, "2083")
}

func (r *Redir302) isStandardSTRMRequest(req *http.Request) bool {
	if req == nil || req.URL == nil || req.URL.Path != standardSTRMPath {
		return false
	}
	stdHost := r.getStandardSTRMHost()
	if stdHost != "" && strings.EqualFold(req.Host, stdHost) {
		return true
	}
	if ok, _, _ := r.verifySTRMSignatureWithPath(req); ok {
		return true
	}
	return false
}

func (r *Redir302) pickDriverForEmbyUser(clientIP, embyUserID string) *driverEntry {
	entries := r.snapshotDriverEntries()
	if userID := strings.TrimSpace(embyUserID); userID != "" {
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			for _, boundID := range entry.boundEmbyUsers {
				if strings.EqualFold(boundID, userID) {
					return entry
				}
			}
		}
	}
	return r.pickDriverByIP(clientIP)
}

func (r *Redir302) pickDriverByIP(clientIP string) *driverEntry {
	entries := r.snapshotDriverEntries()
	if len(entries) == 0 {
		return nil
	}
	if len(entries) == 1 {
		return entries[0]
	}

	now := time.Now()
	if cached, ok := r.stickyMap.Load(clientIP); ok {
		se := cached.(*stickyEntry)
		if now.Before(se.expiresAt) && se.entryIdx < len(entries) {
			selected := entries[se.entryIdx]
			if fallback := r.driverWithoutActivePlayback(entries, selected); fallback != nil {
				return fallback
			}
			return selected
		}
		r.stickyMap.Delete(clientIP)
	}

	idx := rand.Intn(len(entries))
	for i := range entries {
		candidateIdx := (idx + i) % len(entries)
		if !r.hasActivePlaybackForAccount(entries[candidateIdx].name) {
			idx = candidateIdx
			break
		}
	}
	stickyTTL := r.StickyTTL
	if stickyTTL <= 0 {
		stickyTTL = 14400
	}
	stickyCount := 0
	r.stickyMap.Range(func(k, v any) bool {
		stickyCount++
		if se, ok := v.(*stickyEntry); !ok || now.After(se.expiresAt) {
			r.stickyMap.Delete(k)
			stickyCount--
		}
		return stickyCount < maxStickyMapEntries
	})
	if stickyCount >= maxStickyMapEntries {
		r.clearStickyMap()
	}
	r.stickyMap.Store(clientIP, &stickyEntry{
		entryIdx:  idx,
		expiresAt: now.Add(time.Duration(stickyTTL) * time.Second),
	})

	selected := entries[idx]
	debugLogf("[hexgate·302] %s 新建粘性会话 ip=%s -> 账号=%s (idx=%d, ttl=%ds)\n",
		time.Now().Format("15:04:05"), clientIP, selected.name, idx, stickyTTL)
	return selected
}

func (r *Redir302) driverWithoutActivePlayback(entries []*driverEntry, selected *driverEntry) *driverEntry {
	if selected == nil || !r.hasActivePlaybackForAccount(selected.name) {
		return nil
	}
	for _, entry := range entries {
		if entry != selected && !r.hasActivePlaybackForAccount(entry.name) {
			return entry
		}
	}
	return nil
}

func orderedDriverEntries(entries []*driverEntry, preferred *driverEntry, forceRefresh bool) []*driverEntry {
	if len(entries) < 2 || preferred == nil {
		return entries
	}
	if !forceRefresh {
		ordered := []*driverEntry{preferred}
		for _, entry := range entries {
			if entry != preferred {
				ordered = append(ordered, entry)
			}
		}
		return ordered
	}
	start := -1
	for i, entry := range entries {
		if entry == preferred {
			start = i
			break
		}
	}
	if start < 0 {
		return entries
	}
	start = (start + 1) % len(entries)
	ordered := make([]*driverEntry, 0, len(entries))
	for i := range entries {
		ordered = append(ordered, entries[(start+i)%len(entries)])
	}
	return ordered
}

func (r *Redir302) findDriverEntry(name string) *driverEntry {
	if name == "" {
		return nil
	}
	for _, entry := range r.snapshotDriverEntries() {
		if entry != nil && (entry.name == name || entry.configName == name || entry.instanceID == name) {
			return entry
		}
	}
	return nil
}

func entryName(entry *driverEntry) string {
	if entry == nil {
		return ""
	}
	return entry.name
}

func entryDriverType(entry *driverEntry) string {
	if entry == nil {
		return ""
	}
	if entry.vfsDriver != nil {
		return entry.vfsDriver.LastDownloadDriverType()
	}
	return "115"
}

func cookieEntryDisplayName(name, fallback string, index int) string {
	name = strings.TrimSpace(name)
	if name != "" {
		return name
	}
	return fmt.Sprintf("%s#%d", fallback, index+1)
}
