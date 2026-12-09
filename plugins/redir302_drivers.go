package plugins

import (
	"fmt"
	"math/rand"
	"net"
	"net/http"
	neturl "net/url"
	"strings"
	"time"
)

func (r *Redir302) extractIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func isTrustedProxyRemoteAddr(remoteAddr string) bool {
	ip := parseRemoteIP(remoteAddr)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

func (r *Redir302) requestClientIP(req *http.Request) string {
	if req == nil {
		return ""
	}
	if isTrustedProxyRemoteAddr(req.RemoteAddr) {
		if ip := strings.TrimSpace(req.Header.Get("X-Real-Ip")); ip != "" {
			return ip
		}
		if forwardedFor := strings.TrimSpace(req.Header.Get("X-Forwarded-For")); forwardedFor != "" {
			if ip := strings.TrimSpace(strings.Split(forwardedFor, ",")[0]); ip != "" {
				return ip
			}
		}
	}
	return r.extractIP(req.RemoteAddr)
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
	if stdHost == "" {
		return false
	}
	return strings.EqualFold(req.Host, stdHost)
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
	fmt.Printf("[redir302] %s STICKY NEW | ip=%s -> cookie=%s (idx=%d, ttl=%ds)\n",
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
