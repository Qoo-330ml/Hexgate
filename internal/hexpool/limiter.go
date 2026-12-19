package hexpool

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

// AssistLimiter enforces QPS, hourly, daily, and concurrency limits on source-node
// status=7 challenge assistance so peer traffic never starves primary Emby playback.
type AssistLimiter struct {
	mu             sync.Mutex
	qpsLimiter     *rate.Limiter
	maxPerHour     int
	maxPerDay      int
	maxConcurrency int
	inFlight       int
	hourEvents     []time.Time
	dayEvents      []time.Time
	nowFunc        func() time.Time
}

func NewAssistLimiter(maxQPS float64, maxPerHour, maxPerDay, maxConcurrency int) *AssistLimiter {
	if maxQPS <= 0 {
		maxQPS = 0.2
	}
	if maxPerHour <= 0 {
		maxPerHour = 60
	}
	if maxPerDay <= 0 {
		maxPerDay = 300
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 2
	}
	return &AssistLimiter{
		qpsLimiter:     rate.NewLimiter(rate.Limit(maxQPS), 1),
		maxPerHour:     maxPerHour,
		maxPerDay:      maxPerDay,
		maxConcurrency: maxConcurrency,
		nowFunc:        time.Now,
	}
}

func (l *AssistLimiter) Reconfigure(maxQPS float64, maxPerHour, maxPerDay, maxConcurrency int) {
	if maxQPS <= 0 {
		maxQPS = 0.2
	}
	if maxPerHour <= 0 {
		maxPerHour = 60
	}
	if maxPerDay <= 0 {
		maxPerDay = 300
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 2
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.qpsLimiter = rate.NewLimiter(rate.Limit(maxQPS), 1)
	l.maxPerHour = maxPerHour
	l.maxPerDay = maxPerDay
	l.maxConcurrency = maxConcurrency
}

func (l *AssistLimiter) pruneLocked(now time.Time) {
	hourCutoff := now.Add(-time.Hour)
	dayCutoff := now.Add(-24 * time.Hour)
	hi := 0
	for _, ts := range l.hourEvents {
		if ts.After(hourCutoff) {
			l.hourEvents[hi] = ts
			hi++
		}
	}
	l.hourEvents = l.hourEvents[:hi]

	di := 0
	for _, ts := range l.dayEvents {
		if ts.After(dayCutoff) {
			l.dayEvents[di] = ts
			di++
		}
	}
	l.dayEvents = l.dayEvents[:di]
}

// Acquire tries to reserve one assist slot. Returns (releaseFunc, ok, reason).
func (l *AssistLimiter) Acquire() (func(), bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.nowFunc()
	l.pruneLocked(now)

	if l.inFlight >= l.maxConcurrency {
		return nil, false, "concurrency limit reached"
	}
	if len(l.hourEvents) >= l.maxPerHour {
		return nil, false, "hourly assist quota reached"
	}
	if len(l.dayEvents) >= l.maxPerDay {
		return nil, false, "daily assist quota reached"
	}
	if !l.qpsLimiter.AllowN(now, 1) {
		return nil, false, "assist qps limit reached"
	}

	l.inFlight++
	l.hourEvents = append(l.hourEvents, now)
	l.dayEvents = append(l.dayEvents, now)

	released := false
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if !released {
			released = true
			if l.inFlight > 0 {
				l.inFlight--
			}
		}
	}, true, ""
}

type AssistQuotaSnapshot struct {
	InFlight        int `json:"in_flight"`
	MaxConcurrency  int `json:"max_concurrency"`
	HourlyUsed      int `json:"hourly_used"`
	HourlyLimit     int `json:"hourly_limit"`
	HourlyRemaining int `json:"hourly_remaining"`
	DailyUsed       int `json:"daily_used"`
	DailyLimit      int `json:"daily_limit"`
	DailyRemaining  int `json:"daily_remaining"`
}

func (l *AssistLimiter) Snapshot() AssistQuotaSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(l.nowFunc())
	hrRem := l.maxPerHour - len(l.hourEvents)
	if hrRem < 0 {
		hrRem = 0
	}
	dayRem := l.maxPerDay - len(l.dayEvents)
	if dayRem < 0 {
		dayRem = 0
	}
	return AssistQuotaSnapshot{
		InFlight:        l.inFlight,
		MaxConcurrency:  l.maxConcurrency,
		HourlyUsed:      len(l.hourEvents),
		HourlyLimit:     l.maxPerHour,
		HourlyRemaining: hrRem,
		DailyUsed:       len(l.dayEvents),
		DailyLimit:      l.maxPerDay,
		DailyRemaining:  dayRem,
	}
}

// downloadURLCacheEntry caches short-lived source CDN download URLs locally to reduce 115 API QPS
// when multiple peers request range challenges for the same hot file within ~2 minutes.
type downloadURLCacheEntry struct {
	info      *vfs.DownloadInfo
	expiresAt time.Time
}

type DownloadURLCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]downloadURLCacheEntry
}

func NewDownloadURLCache(ttl time.Duration) *DownloadURLCache {
	if ttl <= 0 {
		ttl = 120 * time.Second
	}
	return &DownloadURLCache{
		ttl:     ttl,
		entries: make(map[string]downloadURLCacheEntry),
	}
}

func (c *DownloadURLCache) key(driverName, pickCode, ua string) string {
	return driverName + "\x00" + pickCode + "\x00" + ua
}

func (c *DownloadURLCache) Get(driverName, pickCode, ua string) (*vfs.DownloadInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.key(driverName, pickCode, ua)
	entry, ok := c.entries[k]
	if !ok || time.Now().After(entry.expiresAt) || entry.info == nil {
		if ok {
			delete(c.entries, k)
		}
		return nil, false
	}
	cloned := &vfs.DownloadInfo{
		URL:    entry.info.URL,
		Header: cloneHeader(entry.info.Header),
	}
	return cloned, true
}

const (
	maxDynamicDownloadURLTTL   = 45 * time.Minute
	downloadURLExpirySafetyGap = 5 * time.Minute
	maxDownloadURLEntries      = 1024
	maxReceiveDirCacheEntries  = 256
)

func computeDownloadURLExpiry(rawURL string, now time.Time, fallbackTTL time.Duration) time.Time {
	if fallbackTTL <= 0 {
		fallbackTTL = 120 * time.Second
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && parsed != nil {
		if tStr := strings.TrimSpace(parsed.Query().Get("t")); tStr != "" {
			if unixSec, perr := strconv.ParseInt(tStr, 10, 64); perr == nil && unixSec > 0 {
				exp := time.Unix(unixSec, 0)
				remaining := exp.Sub(now)
				if remaining > 15*time.Second {
					ttl := remaining - downloadURLExpirySafetyGap
					if ttl < 15*time.Second {
						ttl = remaining / 2
					}
					if ttl > maxDynamicDownloadURLTTL {
						ttl = maxDynamicDownloadURLTTL
					}
					return now.Add(ttl)
				}
			}
		}
	}
	return now.Add(fallbackTTL)
}

func (c *DownloadURLCache) Set(driverName, pickCode, ua string, info *vfs.DownloadInfo) {
	if info == nil || info.URL == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	k := c.key(driverName, pickCode, ua)
	if len(c.entries) >= maxDownloadURLEntries {
		if _, exists := c.entries[k]; !exists {
			for ek, v := range c.entries {
				if now.After(v.expiresAt) {
					delete(c.entries, ek)
				}
			}
			if len(c.entries) >= maxDownloadURLEntries {
				evictTarget := maxDownloadURLEntries / 10
				evicted := 0
				for ek := range c.entries {
					delete(c.entries, ek)
					evicted++
					if evicted >= evictTarget {
						break
					}
				}
			}
		}
	}
	c.entries[k] = downloadURLCacheEntry{
		info: &vfs.DownloadInfo{
			URL:    info.URL,
			Header: cloneHeader(info.Header),
		},
		expiresAt: computeDownloadURLExpiry(info.URL, now, c.ttl),
	}
}

func (c *DownloadURLCache) Delete(driverName, pickCode, ua string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, c.key(driverName, pickCode, ua))
}

type cachedReceiveDir struct {
	dir       *vfs.File
	expiresAt time.Time
}

type cachedReceiveSHA1s struct {
	items     map[string]string
	expiresAt time.Time
}

// receiveDirCache caches resolved receive directories and their SHA1 maps for a short TTL
// so consecutive single-file receives reuse directory lookups and ListFiles results.
type receiveDirCache struct {
	mu       sync.Mutex
	ttl      time.Duration
	dirs     map[string]cachedReceiveDir
	existing map[string]cachedReceiveSHA1s
}

func newReceiveDirCache(ttl time.Duration) *receiveDirCache {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	return &receiveDirCache{
		ttl:      ttl,
		dirs:     make(map[string]cachedReceiveDir),
		existing: make(map[string]cachedReceiveSHA1s),
	}
}

func (c *receiveDirCache) GetDir(key string) (*vfs.File, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.dirs[key]
	if !ok || entry.dir == nil || time.Now().After(entry.expiresAt) {
		if ok {
			delete(c.dirs, key)
		}
		return nil, false
	}
	cp := *entry.dir
	return &cp, true
}

func (c *receiveDirCache) SetDir(key string, dir *vfs.File) {
	if c == nil || dir == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.dirs) >= maxReceiveDirCacheEntries {
		if _, exists := c.dirs[key]; !exists {
			for ek, v := range c.dirs {
				if now.After(v.expiresAt) {
					delete(c.dirs, ek)
				}
			}
			if len(c.dirs) >= maxReceiveDirCacheEntries {
				evictTarget := maxReceiveDirCacheEntries / 4
				evicted := 0
				for ek := range c.dirs {
					delete(c.dirs, ek)
					evicted++
					if evicted >= evictTarget {
						break
					}
				}
			}
		}
	}
	cp := *dir
	c.dirs[key] = cachedReceiveDir{
		dir:       &cp,
		expiresAt: now.Add(c.ttl),
	}
}

func (c *receiveDirCache) DeleteDir(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.dirs, key)
}

func (c *receiveDirCache) LookupSHA1(listKey, sha1 string) (string, bool, bool) {
	if c == nil {
		return "", false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.existing[listKey]
	if !ok || entry.items == nil || time.Now().After(entry.expiresAt) {
		if ok {
			delete(c.existing, listKey)
		}
		return "", false, false
	}
	fileID, found := entry.items[sha1]
	return fileID, found, true
}

func (c *receiveDirCache) SetSHA1Map(listKey string, items map[string]string) {
	if c == nil || items == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.existing) >= maxReceiveDirCacheEntries {
		if _, exists := c.existing[listKey]; !exists {
			for ek, v := range c.existing {
				if now.After(v.expiresAt) {
					delete(c.existing, ek)
				}
			}
			if len(c.existing) >= maxReceiveDirCacheEntries {
				evictTarget := maxReceiveDirCacheEntries / 4
				evicted := 0
				for ek := range c.existing {
					delete(c.existing, ek)
					evicted++
					if evicted >= evictTarget {
						break
					}
				}
			}
		}
	}
	copied := make(map[string]string, len(items))
	for k, v := range items {
		copied[k] = v
	}
	c.existing[listKey] = cachedReceiveSHA1s{
		items:     copied,
		expiresAt: now.Add(c.ttl),
	}
}

func (c *receiveDirCache) RecordSHA1(listKey, sha1, fileID string) {
	if c == nil || sha1 == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.existing[listKey]
	if !ok || entry.items == nil || time.Now().After(entry.expiresAt) {
		return
	}
	entry.items[sha1] = fileID
	c.existing[listKey] = entry
}

func cloneHeader(h http.Header) http.Header {
	if h == nil {
		return make(http.Header)
	}
	return h.Clone()
}
