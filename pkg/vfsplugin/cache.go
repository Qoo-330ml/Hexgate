package vfsplugin

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// DefaultEntryCacheTTL is the default time-to-live for cached path/entry metadata in drivers.
	DefaultEntryCacheTTL = 90 * time.Second
	// DefaultEntryCacheMaxEntries bounds memory usage of driver path/ID caches.
	DefaultEntryCacheMaxEntries = 20000
)

type cachedEntry struct {
	entry     Entry
	hasFull   bool
	expiresAt int64
}

// EntryCache provides a bounded, TTL-expiring, thread-safe path -> Entry / ID and ID -> Entry
// metadata cache shared by storage drivers to accelerate StatByPath, StatByID, ResolveStream, and listings.
type EntryCache struct {
	ttl        time.Duration
	maxEntries int

	mu      sync.RWMutex
	byPath  map[string]cachedEntry
	byID    map[string]cachedEntry
	hasRoot bool
	rootID  string
}

// NewEntryCache creates a bounded TTL EntryCache. Zero/negative arguments fall back to defaults.
func NewEntryCache(ttl time.Duration, maxEntries int) *EntryCache {
	if ttl <= 0 {
		ttl = DefaultEntryCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultEntryCacheMaxEntries
	}
	return &EntryCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		byPath:     make(map[string]cachedEntry),
		byID:       make(map[string]cachedEntry),
	}
}

// SetRootID records the driver's resolved effective root folder ID so it persists across Clear calls.
func (c *EntryCache) SetRootID(id string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.rootID = id
	c.hasRoot = true
	c.byPath["/"] = cachedEntry{
		entry:     Entry{ID: id, Name: "/", Path: "/", IsDir: true, Ref: id},
		hasFull:   true,
		expiresAt: 0, // root binding never expires on TTL
	}
	c.mu.Unlock()
}

// Get returns a fresh full Entry for cleanPath if present in cache and unexpired.
func (c *EntryCache) Get(cleanPath string) (Entry, bool) {
	if c == nil || cleanPath == "" {
		return Entry{}, false
	}
	now := time.Now().UnixNano()
	c.mu.RLock()
	item, ok := c.byPath[cleanPath]
	c.mu.RUnlock()
	if !ok || !item.hasFull {
		return Entry{}, false
	}
	if item.expiresAt > 0 && now > item.expiresAt {
		return Entry{}, false
	}
	return item.entry, true
}

// GetID returns a fresh ID for cleanPath if cached (either full entry or ID-only) and unexpired.
func (c *EntryCache) GetID(cleanPath string) (string, bool) {
	if c == nil || cleanPath == "" {
		return "", false
	}
	now := time.Now().UnixNano()
	c.mu.RLock()
	if cleanPath == "/" && c.hasRoot {
		id := c.rootID
		c.mu.RUnlock()
		return id, true
	}
	item, ok := c.byPath[cleanPath]
	c.mu.RUnlock()
	if !ok {
		return "", false
	}
	if item.expiresAt > 0 && now > item.expiresAt {
		return "", false
	}
	return item.entry.ID, item.entry.ID != ""
}

// GetByID returns a fresh full Entry for id if present in cache and unexpired.
func (c *EntryCache) GetByID(id string) (Entry, bool) {
	if c == nil || id == "" {
		return Entry{}, false
	}
	now := time.Now().UnixNano()
	c.mu.RLock()
	item, ok := c.byID[id]
	c.mu.RUnlock()
	if !ok || !item.hasFull {
		return Entry{}, false
	}
	if item.expiresAt > 0 && now > item.expiresAt {
		return Entry{}, false
	}
	return item.entry, true
}

// GetName returns a cached display name for an entry ID if unexpired.
func (c *EntryCache) GetName(id string) (string, bool) {
	if c == nil || id == "" {
		return "", false
	}
	now := time.Now().UnixNano()
	c.mu.RLock()
	item, ok := c.byID[id]
	c.mu.RUnlock()
	if !ok {
		return "", false
	}
	if item.expiresAt > 0 && now > item.expiresAt {
		return "", false
	}
	return item.entry.Name, item.entry.Name != ""
}

// Put inserts a single full Entry (and its ID -> Name mapping) into the cache.
func (c *EntryCache) Put(entry Entry) {
	if c == nil {
		return
	}
	exp := time.Now().Add(c.ttl).UnixNano()
	c.mu.Lock()
	c.putLocked(entry, exp)
	c.evictIfNeededLocked(time.Now().UnixNano())
	c.mu.Unlock()
}

// PutBatch inserts a slice of Entries under a single write lock, amortizing locking and eviction.
func (c *EntryCache) PutBatch(entries []Entry) {
	if c == nil || len(entries) == 0 {
		return
	}
	now := time.Now()
	exp := now.Add(c.ttl).UnixNano()
	c.mu.Lock()
	for i := range entries {
		c.putLocked(entries[i], exp)
	}
	c.evictIfNeededLocked(now.UnixNano())
	c.mu.Unlock()
}

// PutID caches a path -> ID mapping without full Entry metadata.
func (c *EntryCache) PutID(cleanPath, id string) {
	if c == nil || cleanPath == "" || id == "" {
		return
	}
	now := time.Now()
	exp := now.Add(c.ttl).UnixNano()
	c.mu.Lock()
	if cleanPath != "/" || !c.hasRoot {
		if existing, ok := c.byPath[cleanPath]; ok && existing.hasFull && existing.entry.ID == id {
			existing.expiresAt = exp
			c.byPath[cleanPath] = existing
		} else {
			c.byPath[cleanPath] = cachedEntry{
				entry:     Entry{ID: id, Path: cleanPath, Ref: id},
				hasFull:   false,
				expiresAt: exp,
			}
		}
	}
	c.evictIfNeededLocked(now.UnixNano())
	c.mu.Unlock()
}

// Clear drops all cached entries while preserving the resolved root mapping (if any).
func (c *EntryCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.byPath = make(map[string]cachedEntry)
	c.byID = make(map[string]cachedEntry)
	if c.hasRoot {
		c.byPath["/"] = cachedEntry{
			entry:     Entry{ID: c.rootID, Name: "/", Path: "/", IsDir: true, Ref: c.rootID},
			hasFull:   true,
			expiresAt: 0,
		}
	}
	c.mu.Unlock()
}

// Len returns the current number of cached path entries (primarily for diagnostics and tests).
func (c *EntryCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.byPath)
	c.mu.RUnlock()
	return n
}

func (c *EntryCache) putLocked(entry Entry, exp int64) {
	if entry.Path != "" && (entry.Path != "/" || !c.hasRoot) {
		c.byPath[entry.Path] = cachedEntry{
			entry:     entry,
			hasFull:   true,
			expiresAt: exp,
		}
	}
	if entry.ID != "" {
		c.byID[entry.ID] = cachedEntry{
			entry:     entry,
			hasFull:   true,
			expiresAt: exp,
		}
	}
}

func (c *EntryCache) evictIfNeededLocked(nowNano int64) {
	if len(c.byPath) > c.maxEntries {
		for k, v := range c.byPath {
			if v.expiresAt > 0 && nowNano > v.expiresAt {
				delete(c.byPath, k)
			}
		}
		target := c.maxEntries * 3 / 4
		if len(c.byPath) > c.maxEntries {
			for k, v := range c.byPath {
				if len(c.byPath) <= target {
					break
				}
				if v.expiresAt == 0 {
					continue
				}
				delete(c.byPath, k)
			}
		}
	}
	if len(c.byID) > c.maxEntries {
		for k, v := range c.byID {
			if v.expiresAt > 0 && nowNano > v.expiresAt {
				delete(c.byID, k)
			}
		}
		target := c.maxEntries * 3 / 4
		if len(c.byID) > c.maxEntries {
			for k := range c.byID {
				if len(c.byID) <= target {
					break
				}
				delete(c.byID, k)
			}
		}
	}
}

const defaultFlightTimeout = 5 * time.Minute

type flightCall[T any] struct {
	done     chan struct{}
	val      T
	err      error
	waiters  int
	cancelFn context.CancelFunc
}

// FlightGroup coalesces concurrent calls for the same key so only one execution runs in flight.
// Waiting callers still honor their own context cancellation, while the shared flight stays alive
// until all waiters have left or the flight completes.
type FlightGroup[T any] struct {
	mu    sync.Mutex
	calls map[string]*flightCall[T]
}

// Do executes fn at most once for concurrent callers sharing key and returns the shared result.
func (g *FlightGroup[T]) Do(ctx context.Context, key string, fn func(context.Context) (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}

	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*flightCall[T])
	}
	c, ok := g.calls[key]
	if ok {
		c.waiters++
		g.mu.Unlock()
	} else {
		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultFlightTimeout)
		c = &flightCall[T]{
			done:     make(chan struct{}),
			waiters:  1,
			cancelFn: cancel,
		}
		g.calls[key] = c
		g.mu.Unlock()

		go func() {
			completed := false
			defer func() {
				if r := recover(); r != nil {
					c.err = fmt.Errorf("flight panic: %v", r)
				} else if !completed && c.err == nil {
					c.err = fmt.Errorf("flight aborted unexpectedly")
				}
				c.cancelFn()
				g.mu.Lock()
				if g.calls[key] == c {
					delete(g.calls, key)
				}
				g.mu.Unlock()
				close(c.done)
			}()
			c.val, c.err = fn(flightCtx)
			completed = true
		}()
	}

	select {
	case <-c.done:
		return c.val, c.err
	case <-ctx.Done():
		g.mu.Lock()
		c.waiters--
		if c.waiters <= 0 {
			c.cancelFn()
		}
		g.mu.Unlock()
		var zero T
		return zero, ctx.Err()
	}
}

// NewPooledTransport clones http.DefaultTransport with raised per-host keep-alive pools so
// concurrent driver requests reuse TCP/TLS connections instead of hitting the default limit of 2.
func NewPooledTransport(insecureTLS bool) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 64
	transport.MaxIdleConnsPerHost = 16
	transport.IdleConnTimeout = 90 * time.Second
	if insecureTLS {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}
		transport.TLSClientConfig.InsecureSkipVerify = true
	}
	return transport
}

// DrainAndClose drains a bounded number of trailing bytes from an HTTP response body before
// closing it so net/http can return the underlying connection to the keep-alive pool.
func DrainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}
