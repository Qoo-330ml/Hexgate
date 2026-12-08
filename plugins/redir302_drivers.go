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

func (r *Redir302) requestClientIP(req *http.Request) string {
	if req == nil {
		return ""
	}
	if ip := strings.TrimSpace(req.Header.Get("X-Real-Ip")); ip != "" {
		return ip
	}
	if forwardedFor := strings.TrimSpace(req.Header.Get("X-Forwarded-For")); forwardedFor != "" {
		if ip := strings.TrimSpace(strings.Split(forwardedFor, ",")[0]); ip != "" {
			return ip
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
	if r.StandardSTRMHost == "" {
		return false
	}
	return strings.EqualFold(req.Host, r.StandardSTRMHost)
}

func (r *Redir302) pickDriverByIP(clientIP string) *driverEntry {
	if len(r.driverEntries) == 0 {
		return nil
	}
	if len(r.driverEntries) == 1 {
		return r.driverEntries[0]
	}

	now := time.Now()
	if cached, ok := r.stickyMap.Load(clientIP); ok {
		se := cached.(*stickyEntry)
		if now.Before(se.expiresAt) && se.entryIdx < len(r.driverEntries) {
			selected := r.driverEntries[se.entryIdx]
			if fallback := r.driverWithoutActivePlayback(selected); fallback != nil {
				return fallback
			}
			return selected
		}
		r.stickyMap.Delete(clientIP)
	}

	idx := rand.Intn(len(r.driverEntries))
	for i := range r.driverEntries {
		candidateIdx := (idx + i) % len(r.driverEntries)
		if !r.hasActivePlaybackForAccount(r.driverEntries[candidateIdx].name) {
			idx = candidateIdx
			break
		}
	}
	stickyTTL := r.StickyTTL
	if stickyTTL <= 0 {
		stickyTTL = 14400
	}
	r.stickyMap.Store(clientIP, &stickyEntry{
		entryIdx:  idx,
		expiresAt: now.Add(time.Duration(stickyTTL) * time.Second),
	})

	selected := r.driverEntries[idx]
	fmt.Printf("[redir302] %s STICKY NEW | ip=%s -> cookie=%s (idx=%d, ttl=%ds)\n",
		time.Now().Format("15:04:05"), clientIP, selected.name, idx, stickyTTL)
	return selected
}

func (r *Redir302) driverWithoutActivePlayback(selected *driverEntry) *driverEntry {
	if selected == nil || !r.hasActivePlaybackForAccount(selected.name) {
		return nil
	}
	for _, entry := range r.driverEntries {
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

func (r *Redir302) pickGuestByIP(_ string) *guestEntry {
	return r.pickLeastRecentlyUsedGuest()
}

func (r *Redir302) pickLeastRecentlyUsedGuest() *guestEntry {
	if len(r.guestEntries) == 0 {
		return nil
	}
	r.guestUseMu.Lock()
	defer r.guestUseMu.Unlock()
	if r.guestLastUsed == nil {
		r.guestLastUsed = make(map[string]time.Time)
	}
	selected := r.guestEntries[0]
	selectedAt := r.guestLastUsed[selected.name]
	for _, entry := range r.guestEntries[1:] {
		usedAt := r.guestLastUsed[entry.name]
		if usedAt.Before(selectedAt) {
			selected = entry
			selectedAt = usedAt
		}
	}
	r.guestLastUsed[selected.name] = time.Now()
	return selected
}

func (r *Redir302) pickGuestForEmbyUser(embyUserID string) *guestEntry {
	if embyUserID == "" || r.embyUserGuests == nil {
		return nil
	}
	return r.embyUserGuests[embyUserID]
}

func (r *Redir302) pickGuestForRequest(req *http.Request, clientIP string) *guestEntry {
	if guest := r.pickGuestForEmbyUser(embyUserIDFromRequest(req)); guest != nil {
		return guest
	}
	return r.pickGuestByIP(clientIP)
}

func (r *Redir302) findDriverEntry(name string) *driverEntry {
	if name == "" {
		return nil
	}
	for _, entry := range r.driverEntries {
		if entry.name == name {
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
	if entry == nil || entry.dualDriver == nil {
		return ""
	}
	return entry.dualDriver.LastDownloadDriverType()
}

func cookieEntryDisplayName(name, fallback string, index int) string {
	name = strings.TrimSpace(name)
	if name != "" {
		return name
	}
	return fmt.Sprintf("%s#%d", fallback, index+1)
}
