package playbackstate

import (
	"strings"
	"sync"
	"time"
)

type lease struct {
	accountName string
	sourceKey   string
	clientIP    string
	userAgent   string
	expiresAt   time.Time
}

var leases sync.Map

func Mark(accountName, sourceKey, clientIP, userAgent string, ttl time.Duration) {
	accountName = strings.TrimSpace(accountName)
	sourceKey = strings.TrimSpace(sourceKey)
	if accountName == "" || sourceKey == "" || ttl <= 0 {
		return
	}
	clientIP = strings.TrimSpace(clientIP)
	userAgent = strings.TrimSpace(userAgent)
	leases.Store(key(accountName, sourceKey, clientIP, userAgent), &lease{
		accountName: accountName,
		sourceKey:   sourceKey,
		clientIP:    clientIP,
		userAgent:   userAgent,
		expiresAt:   time.Now().Add(ttl),
	})
}

func HasLease(accountName, sourceKey, clientIP, userAgent string) bool {
	k := key(accountName, sourceKey, clientIP, userAgent)
	if cached, ok := leases.Load(k); ok {
		entry, _ := cached.(*lease)
		if entry != nil && time.Now().Before(entry.expiresAt) {
			return true
		}
		leases.Delete(k)
	}
	return false
}

func HasLeaseForSource(sourceKey, clientIP, userAgent string) bool {
	sourceKey = strings.TrimSpace(sourceKey)
	clientIP = strings.TrimSpace(clientIP)
	userAgent = strings.TrimSpace(userAgent)
	now := time.Now()
	found := false
	leases.Range(func(k, v any) bool {
		entry, _ := v.(*lease)
		if entry == nil || now.After(entry.expiresAt) {
			leases.Delete(k)
			return true
		}
		if entry.sourceKey == sourceKey && entry.clientIP == clientIP && entry.userAgent == userAgent {
			found = true
			return false
		}
		return true
	})
	return found
}

func HasActiveAccount(accountName string) bool {
	accountName = strings.TrimSpace(accountName)
	if accountName == "" {
		return false
	}
	now := time.Now()
	found := false
	leases.Range(func(k, v any) bool {
		entry, _ := v.(*lease)
		if entry == nil || now.After(entry.expiresAt) {
			leases.Delete(k)
			return true
		}
		if entry.accountName == accountName {
			found = true
			return false
		}
		return true
	})
	return found
}

func ResetForTest() {
	leases = sync.Map{}
}

func key(accountName, sourceKey, clientIP, userAgent string) string {
	return strings.Join([]string{
		strings.TrimSpace(accountName),
		strings.TrimSpace(sourceKey),
		strings.TrimSpace(clientIP),
		strings.TrimSpace(userAgent),
	}, "\x00")
}
