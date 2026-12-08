package plugins

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func newCacheInvalidationTestRedir() *Redir302 {
	return &Redir302{logger: zap.NewNop(), CacheTTL: 300}
}

func seedDownloadCacheEntry(r *Redir302, cacheKey, accountName string, now time.Time) {
	r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
		url:         "https://cdn.example.com/" + cacheKey,
		expiresAt:   now.Add(time.Hour),
		driverName:  accountName,
		accountName: accountName,
	})
}

func seedLastIssuedEntry(r *Redir302, cacheKey, accountName string, now time.Time) {
	r.lastIssuedURL.Store(cacheKey, &downloadURLLastIssued{
		url:         "https://cdn.example.com/" + cacheKey,
		expiresAt:   now.Add(time.Hour),
		accountName: accountName,
	})
}

func syncMapHas(cache *sync.Map, key string) bool {
	_, ok := cache.Load(key)
	return ok
}

func TestPurgeDownloadCachesForAccount(t *testing.T) {
	now := time.Now()
	r := newCacheInvalidationTestRedir()

	seedDownloadCacheEntry(r, "__pickcode:pc-a|ua=UA1", "acct-a", now)
	seedDownloadCacheEntry(r, "media/a.mkv|ua=UA1", "acct-a", now)
	seedDownloadCacheEntry(r, "__pickcode:pc-b|ua=UA1", "acct-b", now)
	seedLastIssuedEntry(r, "__pickcode:pc-a|ua=UA1", "acct-a", now)
	// 没有 accountName 的旧记录：靠 cacheKey 关联删除。
	seedLastIssuedEntry(r, "media/a.mkv|ua=UA1", "", now)
	seedLastIssuedEntry(r, "__pickcode:pc-b|ua=UA1", "acct-b", now)
	r.instantRedirectCache.Store("instant|media/a.mkv|1|SHA|acct-a", &instantRedirectCacheEntry{
		downloadURL:   "https://cdn.example.com/instant-a",
		expireAt:      now.Add(time.Hour),
		targetAccount: "acct-a",
	})
	r.instantRedirectCache.Store("instant|media/a.mkv|1|SHA|acct-b", &instantRedirectCacheEntry{
		downloadURL:   "https://cdn.example.com/instant-b",
		expireAt:      now.Add(time.Hour),
		targetAccount: "acct-b",
	})
	r.instantSourceDLCache.Store("acct-a|pc-a", &instantSourceDownloadCacheEntry{expireAt: now.Add(time.Hour)})
	r.instantSourceCache.Store("source|acct-a|media/a.mkv", &instantSourceCacheEntry{expireAt: now.Add(time.Hour)})

	removed := r.purgeDownloadCachesForAccount("acct-a")
	// 2 个 downloadCache + 2 个 lastIssuedURL + 3 个秒传缓存。
	if removed != 7 {
		t.Fatalf("expected 7 purged entries, got %d", removed)
	}
	for _, key := range []string{"__pickcode:pc-a|ua=UA1", "media/a.mkv|ua=UA1"} {
		if syncMapHas(&r.downloadCache, key) {
			t.Fatalf("expected download cache %q to be purged", key)
		}
		if syncMapHas(&r.lastIssuedURL, key) {
			t.Fatalf("expected last issued URL %q to be purged", key)
		}
	}
	if !syncMapHas(&r.downloadCache, "__pickcode:pc-b|ua=UA1") {
		t.Fatal("expected other account download cache to be kept")
	}
	if !syncMapHas(&r.lastIssuedURL, "__pickcode:pc-b|ua=UA1") {
		t.Fatal("expected other account last issued URL to be kept")
	}
	if syncMapHas(&r.instantRedirectCache, "instant|media/a.mkv|1|SHA|acct-a") {
		t.Fatal("expected instant redirect cache for removed account to be purged")
	}
	if !syncMapHas(&r.instantRedirectCache, "instant|media/a.mkv|1|SHA|acct-b") {
		t.Fatal("expected instant redirect cache for other account to be kept")
	}
	if syncMapHas(&r.instantSourceDLCache, "acct-a|pc-a") {
		t.Fatal("expected instant source download cache for removed account to be purged")
	}
	if syncMapHas(&r.instantSourceCache, "source|acct-a|media/a.mkv") {
		t.Fatal("expected instant source cache for removed account to be purged")
	}
}

func TestPurgeCachesForConfigCookieChanges(t *testing.T) {
	now := time.Now()
	driverEntryFor := func(name, cookie string) *driverEntry {
		return &driverEntry{name: name, configName: name, cookie: cookie}
	}
	cookieEntryFor := func(name, cookie string) gcfg.CookieEntry {
		return gcfg.CookieEntry{Name: name, Enabled: true, Cookie: cookie}
	}
	mainConfig := func(entries ...gcfg.CookieEntry) *gcfg.Config {
		return &gcfg.Config{Cookies: gcfg.CookiesConfig{MainCookies: entries}}
	}

	t.Run("unchanged cookies keep caches", func(t *testing.T) {
		r := newCacheInvalidationTestRedir()
		oldDrivers := []*driverEntry{driverEntryFor("acct-a", "COOKIE-A"), driverEntryFor("acct-b", "COOKIE-B")}
		seedDownloadCacheEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)
		seedDownloadCacheEntry(r, "__pickcode:pc-b|ua=UA", "acct-b", now)

		cfg := mainConfig(cookieEntryFor("acct-a", "COOKIE-A"), cookieEntryFor("acct-b", "COOKIE-B"))
		if removed := r.purgeCachesForConfigCookieChanges(cfg, oldDrivers, nil); removed != 0 {
			t.Fatalf("expected no purge for unchanged cookies, got %d", removed)
		}
		if !syncMapHas(&r.downloadCache, "__pickcode:pc-a|ua=UA") || !syncMapHas(&r.downloadCache, "__pickcode:pc-b|ua=UA") {
			t.Fatal("expected caches to be kept when cookie set is unchanged")
		}
	})

	t.Run("replaced cookie purges only affected account", func(t *testing.T) {
		r := newCacheInvalidationTestRedir()
		oldDrivers := []*driverEntry{driverEntryFor("acct-a", "COOKIE-A"), driverEntryFor("acct-b", "COOKIE-B")}
		seedDownloadCacheEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)
		seedDownloadCacheEntry(r, "__pickcode:pc-b|ua=UA", "acct-b", now)
		seedLastIssuedEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)

		cfg := mainConfig(cookieEntryFor("acct-a", "COOKIE-A-NEW"), cookieEntryFor("acct-b", "COOKIE-B"))
		if removed := r.purgeCachesForConfigCookieChanges(cfg, oldDrivers, nil); removed != 2 {
			t.Fatalf("expected 2 purged entries for replaced cookie, got %d", removed)
		}
		if syncMapHas(&r.downloadCache, "__pickcode:pc-a|ua=UA") || syncMapHas(&r.lastIssuedURL, "__pickcode:pc-a|ua=UA") {
			t.Fatal("expected replaced account caches to be purged")
		}
		if !syncMapHas(&r.downloadCache, "__pickcode:pc-b|ua=UA") {
			t.Fatal("expected unaffected account cache to be kept")
		}
	})

	t.Run("removed guest purges instant caches", func(t *testing.T) {
		r := newCacheInvalidationTestRedir()
		oldGuests := []*guestEntry{{name: "guest-1", configName: "g1", cookie: "GUEST-1"}}
		r.instantRedirectCache.Store("instant|media/a.mkv|1|SHA|guest-1", &instantRedirectCacheEntry{
			downloadURL:   "https://cdn.example.com/guest-1",
			expireAt:      now.Add(time.Hour),
			targetAccount: "guest-1",
		})

		if removed := r.purgeCachesForConfigCookieChanges(mainConfig(), nil, oldGuests); removed != 1 {
			t.Fatalf("expected 1 purged instant entry, got %d", removed)
		}
		if syncMapHas(&r.instantRedirectCache, "instant|media/a.mkv|1|SHA|guest-1") {
			t.Fatal("expected removed guest instant cache to be purged")
		}
	})

	t.Run("config snapshot avoids purging on runtime login failure", func(t *testing.T) {
		r := newCacheInvalidationTestRedir()
		oldDrivers := []*driverEntry{driverEntryFor("acct-a", "COOKIE-A")}
		seedDownloadCacheEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)

		cfg := mainConfig(cookieEntryFor("acct-a", "COOKIE-A"))
		r.configCookieFingerprints = configCookieFingerprints(cfg)
		// 模拟重建时 LoginCheck 瞬时失败导致运行时账号为空：配置集合未变，不应清缓存。
		if removed := r.purgeCachesForConfigCookieChanges(cfg, oldDrivers, nil); removed != 0 {
			t.Fatalf("expected no purge when only runtime login failed, got %d", removed)
		}
		if !syncMapHas(&r.downloadCache, "__pickcode:pc-a|ua=UA") {
			t.Fatal("expected caches to be kept when configured cookie set is unchanged")
		}
	})
}

func TestRemoveRuntimeCookiePurgesAccountCaches(t *testing.T) {
	now := time.Now()
	r := newCacheInvalidationTestRedir()
	r.driverEntries = []*driverEntry{
		{dualDriver: dualdriver.NewDualDriver(nil), name: "acct-a", configName: "a", cookie: "COOKIE-A"},
		{dualDriver: dualdriver.NewDualDriver(nil), name: "acct-b", configName: "b", cookie: "COOKIE-B"},
	}
	seedDownloadCacheEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)
	seedDownloadCacheEntry(r, "__pickcode:pc-b|ua=UA", "acct-b", now)
	seedLastIssuedEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)

	if !r.removeRuntimeCookieLocked("a", "COOKIE-A") {
		t.Fatal("expected cookie to be removed")
	}
	if len(r.driverEntries) != 1 || r.driverEntries[0].name != "acct-b" {
		t.Fatalf("expected only acct-b to remain, got %#v", r.driverEntries)
	}
	if syncMapHas(&r.downloadCache, "__pickcode:pc-a|ua=UA") || syncMapHas(&r.lastIssuedURL, "__pickcode:pc-a|ua=UA") {
		t.Fatal("expected removed account caches to be purged")
	}
	if !syncMapHas(&r.downloadCache, "__pickcode:pc-b|ua=UA") {
		t.Fatal("expected other account cache to be kept")
	}
}

func TestHandleCacheInvalidateByPickCode(t *testing.T) {
	now := time.Now()
	r := newCacheInvalidationTestRedir()
	seedDownloadCacheEntry(r, "__pickcode:pc1", "acct-a", now)
	seedDownloadCacheEntry(r, "__pickcode:pc1|ua=UA1", "acct-a", now)
	seedDownloadCacheEntry(r, "__pickcode:pc1|ua=UA2", "acct-b", now)
	seedLastIssuedEntry(r, "__pickcode:pc1|ua=UA1", "acct-a", now)
	seedLastIssuedEntry(r, "__pickcode:pc1|ua=UA2", "acct-b", now)
	// 前缀相同的其他 pickcode 不能被误删。
	seedDownloadCacheEntry(r, "__pickcode:pc10|ua=UA1", "acct-a", now)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/cache/invalidate", strings.NewReader(`{"pickcode":"pc1"}`))
	if err := r.handleCacheInvalidate(rec, req); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", rec.Code)
	}
	var resp struct {
		Removed int `json:"removed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Removed != 5 {
		t.Fatalf("expected 5 removed entries across all UAs, got %d", resp.Removed)
	}
	for _, key := range []string{"__pickcode:pc1", "__pickcode:pc1|ua=UA1", "__pickcode:pc1|ua=UA2"} {
		if syncMapHas(&r.downloadCache, key) {
			t.Fatalf("expected %q to be purged", key)
		}
	}
	if syncMapHas(&r.lastIssuedURL, "__pickcode:pc1|ua=UA1") || syncMapHas(&r.lastIssuedURL, "__pickcode:pc1|ua=UA2") {
		t.Fatal("expected pickcode last issued URLs to be purged")
	}
	if !syncMapHas(&r.downloadCache, "__pickcode:pc10|ua=UA1") {
		t.Fatal("expected same-prefix pickcode to be kept")
	}
}

func TestHandleCacheInvalidateByPath(t *testing.T) {
	now := time.Now()
	r := newCacheInvalidationTestRedir()
	seedDownloadCacheEntry(r, "media/a.mkv", "acct-a", now)
	seedDownloadCacheEntry(r, "media/a.mkv|ua=UA1", "acct-a", now)
	seedDownloadCacheEntry(r, "media/a.mkv|ip=1.2.3.4|ua=UA2", "acct-a", now)
	seedLastIssuedEntry(r, "media/a.mkv|ua=UA1", "acct-a", now)
	seedLastIssuedEntry(r, "media/a.mkv|ip=1.2.3.4|ua=UA2", "acct-a", now)
	seedDownloadCacheEntry(r, "media/ab.mkv|ua=UA1", "acct-a", now)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/cache/invalidate", strings.NewReader(`{"path":"media/a.mkv"}`))
	if err := r.handleCacheInvalidate(rec, req); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", rec.Code)
	}
	var resp struct {
		Removed int `json:"removed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Removed != 5 {
		t.Fatalf("expected 5 removed entries for path variants, got %d", resp.Removed)
	}
	for _, key := range []string{"media/a.mkv", "media/a.mkv|ua=UA1", "media/a.mkv|ip=1.2.3.4|ua=UA2"} {
		if syncMapHas(&r.downloadCache, key) {
			t.Fatalf("expected %q to be purged", key)
		}
	}
	if !syncMapHas(&r.downloadCache, "media/ab.mkv|ua=UA1") {
		t.Fatal("expected sibling path cache to be kept")
	}
}

func TestHandleCacheInvalidateAllAndAuth(t *testing.T) {
	now := time.Now()
	r := newCacheInvalidationTestRedir()
	seedDownloadCacheEntry(r, "__pickcode:pc1|ua=UA1", "acct-a", now)
	seedLastIssuedEntry(r, "__pickcode:pc1|ua=UA1", "acct-a", now)
	r.instantRedirectCache.Store("instant|media/a.mkv|1|SHA|guest-1", &instantRedirectCacheEntry{targetAccount: "guest-1"})
	r.instantSourceCache.Store("source|acct-a|media/a.mkv", &instantSourceCacheEntry{})
	r.instantSourceDLCache.Store("acct-a|pc1", &instantSourceDownloadCacheEntry{})

	// 非 POST 必须被拒绝，且不能清理任何缓存。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/cache/invalidate", nil)
	if err := r.handleCacheInvalidate(rec, req); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET, got %d", rec.Code)
	}
	if !syncMapHas(&r.downloadCache, "__pickcode:pc1|ua=UA1") {
		t.Fatal("expected caches to be kept after rejected method")
	}

	// 空条件必须报错。
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/cache/invalidate", strings.NewReader(`{}`))
	if err := r.handleCacheInvalidate(rec, req); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty conditions, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/admin/cache/invalidate", strings.NewReader(`{"all":true}`))
	if err := r.handleCacheInvalidate(rec, req); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", rec.Code)
	}
	var resp struct {
		Removed int `json:"removed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Removed != 5 {
		t.Fatalf("expected 5 removed entries for all=true, got %d", resp.Removed)
	}
	for _, cache := range []*sync.Map{&r.downloadCache, &r.lastIssuedURL, &r.instantRedirectCache, &r.instantSourceCache, &r.instantSourceDLCache} {
		if size := countSyncMap(cache); size != 0 {
			t.Fatalf("expected cache to be empty after all=true, got %d entries", size)
		}
	}
}

func countSyncMap(cache *sync.Map) int {
	count := 0
	cache.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}

func TestServeHTTPHandlesCacheInvalidateRoute(t *testing.T) {
	now := time.Now()
	r := newCacheInvalidationTestRedir()
	seedDownloadCacheEntry(r, "__pickcode:pc1|ua=UA1", "acct-a", now)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://hexgate.local/admin/cache/invalidate", strings.NewReader(`{"all":true}`))
	req.RemoteAddr = "192.0.2.10:1234"
	next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) error {
		t.Fatal("cache invalidate request should be handled by redir302")
		return nil
	})
	if err := r.ServeHTTP(rec, req, next); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d", rec.Code)
	}
	if countSyncMap(&r.downloadCache) != 0 {
		t.Fatal("expected download cache to be purged through route")
	}
}

func TestShouldRefreshOnPlaybackReopenThresholdAndCooldown(t *testing.T) {
	r := newCacheInvalidationTestRedir()
	base := time.Now()
	const (
		clientIP  = "1.2.3.4"
		source    = "path:media/a.mkv"
		userAgent = "SenPlayer"
	)

	if r.shouldRefreshOnPlaybackReopenAt(base, clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("first playback reopen must not force refresh")
	}
	if r.shouldRefreshOnPlaybackReopenAt(base.Add(time.Second), clientIP, source, userAgent, http.MethodGet, "bytes=0-") {
		t.Fatal("second playback reopen must not force refresh")
	}
	if !r.shouldRefreshOnPlaybackReopenAt(base.Add(2*time.Second), clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("third playback reopen within 30s must force refresh")
	}

	// 冷却期内即使再次达到 3 次也只统计，不再触发。
	if r.shouldRefreshOnPlaybackReopenAt(base.Add(3*time.Second), clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("forced refresh must be blocked during cooldown")
	}
	for i := 0; i < 2; i++ {
		if r.shouldRefreshOnPlaybackReopenAt(base.Add(time.Duration(4+i)*time.Second), clientIP, source, userAgent, http.MethodGet, "") {
			t.Fatal("forced refresh must stay blocked during cooldown")
		}
	}
	// 冷却按 (source, UA) 生效：其他客户端同样被挡住。
	if r.shouldRefreshOnPlaybackReopenAt(base.Add(10*time.Second), "5.6.7.8", source, userAgent, http.MethodGet, "") {
		t.Fatal("cooldown should also block other clients of the same source and user agent")
	}

	// 冷却结束后需要重新累计 3 次。
	after := base.Add(playbackReopenRefreshCooldown + 3*time.Second)
	if r.shouldRefreshOnPlaybackReopenAt(after, clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("first reopen after cooldown must not force refresh")
	}
	if r.shouldRefreshOnPlaybackReopenAt(after, clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("second reopen after cooldown must not force refresh")
	}
	if !r.shouldRefreshOnPlaybackReopenAt(after, clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("third reopen after cooldown must force refresh again")
	}
}

func TestShouldRefreshOnPlaybackReopenSkipsContinuationRanges(t *testing.T) {
	r := newCacheInvalidationTestRedir()
	base := time.Now()
	const (
		clientIP  = "1.2.3.4"
		source    = "pickcode:abc"
		userAgent = "SenPlayer"
	)

	for _, rangeHeader := range []string{"bytes=1024-", "bytes=0-,1024-"} {
		for i := 0; i < 5; i++ {
			if r.shouldRefreshOnPlaybackReopenAt(base, clientIP, source, userAgent, http.MethodGet, rangeHeader) {
				t.Fatalf("continuation range %q must not trigger reopen refresh", rangeHeader)
			}
		}
	}
	if r.shouldRefreshOnPlaybackReopenAt(base, clientIP, source, userAgent, http.MethodHead, "") {
		t.Fatal("HEAD must not trigger reopen refresh")
	}
	if r.shouldRefreshOnPlaybackReopenAt(base, "", source, userAgent, http.MethodGet, "") {
		t.Fatal("missing client IP must not trigger reopen refresh")
	}
	if r.shouldRefreshOnPlaybackReopenAt(base, clientIP, "", userAgent, http.MethodGet, "") {
		t.Fatal("missing source must not trigger reopen refresh")
	}

	// 续播请求不污染新开计数：仍然需要 3 次新开才触发。
	if r.shouldRefreshOnPlaybackReopenAt(base, clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("first reopen must not force refresh")
	}
	if r.shouldRefreshOnPlaybackReopenAt(base, clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("second reopen must not force refresh")
	}
	if !r.shouldRefreshOnPlaybackReopenAt(base, clientIP, source, userAgent, http.MethodGet, "") {
		t.Fatal("third reopen must force refresh")
	}
}

func TestShouldForceRefreshPlaybackKeepsRangeRepeatBehavior(t *testing.T) {
	r := newCacheInvalidationTestRedir()
	const (
		clientIP  = "1.2.3.4"
		source    = "path:media/b.mkv"
		userAgent = "SenPlayer"
	)

	for i := 0; i < 2; i++ {
		if r.shouldForceRefreshPlayback(clientIP, source, userAgent, http.MethodGet, "bytes=1024-") {
			t.Fatalf("range repeat %d must not force refresh yet", i+1)
		}
	}
	if !r.shouldForceRefreshPlayback(clientIP, source, userAgent, http.MethodGet, "bytes=1024-") {
		t.Fatal("third repeated range must still force refresh")
	}
}

func TestLoadConfigFromFilePurgesOnlyWhenCookiesChange(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("cookies:\n  main_cookies: []\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Run("no cookie change keeps caches", func(t *testing.T) {
		now := time.Now()
		r := newCacheInvalidationTestRedir()
		r.ConfigFile = configPath
		seedDownloadCacheEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)

		if _, err := r.loadConfigFromFile(true); err != nil {
			t.Fatal(err)
		}
		if !syncMapHas(&r.downloadCache, "__pickcode:pc-a|ua=UA") {
			t.Fatal("expected caches to be kept when cookie set is unchanged")
		}
	})

	t.Run("removed account purges caches", func(t *testing.T) {
		now := time.Now()
		r := newCacheInvalidationTestRedir()
		r.ConfigFile = configPath
		r.driverEntries = []*driverEntry{{name: "acct-a", configName: "acct-a", cookie: "COOKIE-A"}}
		seedDownloadCacheEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)
		seedLastIssuedEntry(r, "__pickcode:pc-a|ua=UA", "acct-a", now)

		if _, err := r.loadConfigFromFile(true); err != nil {
			t.Fatal(err)
		}
		if syncMapHas(&r.downloadCache, "__pickcode:pc-a|ua=UA") || syncMapHas(&r.lastIssuedURL, "__pickcode:pc-a|ua=UA") {
			t.Fatal("expected caches for removed account to be purged after config reload")
		}
	})
}
