package p115

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/sdk"
)

func setupMock115LoginHTTP(t *testing.T, statusHits, navHits, verHits *atomic.Int32) func() {
	t.Helper()

	origClientFactory := newSDKHTTPClient
	origNow := loginCheckCache.now

	ClearLoginCheckCache()
	cachedAppVerState.Lock()
	origVer := cachedAppVerState.version
	origVerFetchedAt := cachedAppVerState.fetchedAt
	cachedAppVerState.version = ""
	cachedAppVerState.fetchedAt = time.Time{}
	cachedAppVerState.Unlock()

	newSDKHTTPClient = func(string) *http.Client {
		return &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "status":
					statusHits.Add(1)
					return jsonHTTPResponse(`{"state":true}`), nil
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "nav":
					navHits.Add(1)
					return jsonHTTPResponse(`{"state":true,"data":{"user_id":66778899,"user_name":"Tester115"}}`), nil
				case strings.Contains(req.URL.Host, "appversion.115.com"):
					verHits.Add(1)
					return jsonHTTPResponse(`{"state":true,"data":{"android":{"version_code":"39.1.1"}}}`), nil
				default:
					t.Errorf("unexpected 115 HTTP request: %s", req.URL.String())
					return jsonHTTPResponse(`{"state":false}`), nil
				}
			}),
		}
	}

	return func() {
		newSDKHTTPClient = origClientFactory
		loginCheckCache.Lock()
		loginCheckCache.now = origNow
		loginCheckCache.entries = make(map[string]cachedLoginCheckEntry)
		loginCheckCache.Unlock()
		cachedAppVerState.Lock()
		cachedAppVerState.version = origVer
		cachedAppVerState.fetchedAt = origVerFetchedAt
		cachedAppVerState.Unlock()
	}
}

func resetBudgetForTest(quotaKey string) {
	st := getOrCreateAccountBudget(quotaKey)
	st.mu.Lock()
	st.cooldownUntil = time.Time{}
	st.lastRateLimitAt = time.Time{}
	st.rateLimitStrikes = 0
	st.used = 0
	st.dailyBudget = DefaultDailyBudget
	st.mu.Unlock()
}

func TestLoginCheckCachesWithinTTLAndTracksBudget(t *testing.T) {
	var statusHits, navHits, verHits atomic.Int32
	cleanup := setupMock115LoginHTTP(t, &statusHits, &navHits, &verHits)
	defer cleanup()

	curTime := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	loginCheckCache.Lock()
	loginCheckCache.now = func() time.Time { return curTime }
	loginCheckCache.Unlock()

	cookie := "UID=66778899_A1_1710000000; CID=cid1; SEID=seid1; KID=kid1"
	quotaKey := QuotaKeyForCookie(cookie, "main-cache-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	d1 := &Driver115{cookie: cookie, accountName: "main-cache-test"}
	if err := d1.LoginCheck(); err != nil {
		t.Fatalf("first LoginCheck failed: %v", err)
	}
	if statusHits.Load() != 1 || navHits.Load() != 1 {
		t.Fatalf("first LoginCheck should hit status=1 nav=1, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}
	if d1.GetUserID() != "66778899" || d1.GetUserName() != "Tester115" {
		t.Fatalf("unexpected user metadata: uid=%q name=%q", d1.GetUserID(), d1.GetUserName())
	}
	if snap := GetAccountBudgetSnapshot(quotaKey); snap.Used != 2 {
		t.Fatalf("expected budget Used=2 after live LoginCheck, got %d", snap.Used)
	}

	// Second call on same driver within TTL must hit cache with 0 network requests.
	if err := d1.LoginCheck(); err != nil {
		t.Fatalf("second LoginCheck failed: %v", err)
	}
	if statusHits.Load() != 1 || navHits.Load() != 1 {
		t.Fatalf("cached LoginCheck should not send HTTP requests, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}
	if snap := GetAccountBudgetSnapshot(quotaKey); snap.Used != 2 {
		t.Fatalf("cached LoginCheck should not increment budget, got %d", snap.Used)
	}

	// A brand-new Driver115 instance with the same cookie should also reuse the cache and still initialize d.client.
	d2 := &Driver115{cookie: cookie, accountName: "main-cache-test"}
	if err := d2.LoginCheck(); err != nil {
		t.Fatalf("cached LoginCheck on fresh driver failed: %v", err)
	}
	if d2.client == nil {
		t.Fatalf("expected d2.client to be initialized on cache hit")
	}
	if d2.GetUserID() != "66778899" || d2.GetUserName() != "Tester115" {
		t.Fatalf("expected d2 metadata from cache, got uid=%q name=%q", d2.GetUserID(), d2.GetUserName())
	}
	if statusHits.Load() != 1 || navHits.Load() != 1 {
		t.Fatalf("fresh driver cache hit should not call status/nav, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}

	// Different cookie string for the same UID must miss cache and probe live.
	rotatedCookie := "UID=66778899_A1_1710000001; CID=cid2; SEID=seid2; KID=kid2"
	d3 := &Driver115{cookie: rotatedCookie, accountName: "main-cache-test"}
	if err := d3.LoginCheck(); err != nil {
		t.Fatalf("rotated cookie LoginCheck failed: %v", err)
	}
	if statusHits.Load() != 2 || navHits.Load() != 2 {
		t.Fatalf("rotated cookie must bypass old cache entry, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}

	// Advancing past TTL must re-verify live.
	curTime = curTime.Add(loginCheckCacheTTL + time.Second)
	if err := d1.LoginCheck(); err != nil {
		t.Fatalf("post-TTL LoginCheck failed: %v", err)
	}
	if statusHits.Load() != 3 || navHits.Load() != 3 {
		t.Fatalf("expired cache must trigger live check, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}
}

func TestLoginCheckFreshBypassesCache(t *testing.T) {
	var statusHits, navHits, verHits atomic.Int32
	cleanup := setupMock115LoginHTTP(t, &statusHits, &navHits, &verHits)
	defer cleanup()

	cookie := "UID=66778899_B1_1710000000; CID=cid1; SEID=seid1; KID=kid1"
	quotaKey := QuotaKeyForCookie(cookie, "main-fresh-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	d := &Driver115{cookie: cookie, accountName: "main-fresh-test"}
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("initial LoginCheck failed: %v", err)
	}
	if err := d.LoginCheckFresh(); err != nil {
		t.Fatalf("LoginCheckFresh failed: %v", err)
	}
	if statusHits.Load() != 2 || navHits.Load() != 2 {
		t.Fatalf("LoginCheckFresh should always probe live, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}
}

func TestLoginCheckInvalidatedByAuthKickout(t *testing.T) {
	var statusHits, navHits, verHits atomic.Int32
	cleanup := setupMock115LoginHTTP(t, &statusHits, &navHits, &verHits)
	defer cleanup()

	cookie := "UID=66778899_C1_1710000000; CID=cid1; SEID=seid1; KID=kid1"
	quotaKey := QuotaKeyForCookie(cookie, "main-kickout-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	d := &Driver115{cookie: cookie, accountName: "main-kickout-test"}
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("initial LoginCheck failed: %v", err)
	}
	if statusHits.Load() != 1 {
		t.Fatalf("expected 1 initial status hit, got %d", statusHits.Load())
	}

	// Simulate an API response returning 115 JSON kickout errno 990001 on any request using this quotaKey.
	kickClient := sdkdriver.New(sdkdriver.WithClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(`{"state":false,"errno":990001,"error":"请重新登录"}`), nil
		}),
	}))
	attachRestyMiddleware(kickClient, "main-kickout-test", quotaKey)
	if _, err := kickClient.Client.R().Get("https://webapi.115.com/files"); err != nil {
		t.Fatalf("simulated request failed: %v", err)
	}

	// Cache must be evicted immediately, forcing the next LoginCheck to hit 115 live.
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("post-kickout LoginCheck failed: %v", err)
	}
	if statusHits.Load() != 2 || navHits.Load() != 2 {
		t.Fatalf("kickout must invalidate LoginCheck cache, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}
}

func TestLoginCheckBlockedDuringRateLimitCooldown(t *testing.T) {
	var statusHits, navHits, verHits atomic.Int32
	cleanup := setupMock115LoginHTTP(t, &statusHits, &navHits, &verHits)
	defer cleanup()

	cookie := "UID=66778899_D1_1710000000; CID=cid1; SEID=seid1; KID=kid1"
	quotaKey := QuotaKeyForCookie(cookie, "main-cooldown-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	d := &Driver115{cookie: cookie, accountName: "main-cooldown-test"}
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("initial LoginCheck failed: %v", err)
	}
	if statusHits.Load() != 1 || navHits.Load() != 1 {
		t.Fatalf("expected 1 initial status/nav hit, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}

	// Activate 405/429 cooldown for this 115 UID.
	if dur := RecordAccountRateLimited(quotaKey); dur <= 0 {
		t.Fatalf("expected positive cooldown duration, got %v", dur)
	}

	// Both LoginCheck and LoginCheckFresh must immediately fail with ErrRateLimitCooldown and send 0 HTTP requests.
	if err := d.LoginCheck(); !errors.Is(err, ErrRateLimitCooldown) {
		t.Fatalf("expected ErrRateLimitCooldown from LoginCheck, got %v", err)
	}
	if err := d.LoginCheckFresh(); !errors.Is(err, ErrRateLimitCooldown) {
		t.Fatalf("expected ErrRateLimitCooldown from LoginCheckFresh, got %v", err)
	}
	if statusHits.Load() != 1 || navHits.Load() != 1 {
		t.Fatalf("cooldown must block all LoginCheck HTTP requests, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}
}

func statusHTTPResponse(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

func TestLoginCheckGetUserAuthKickoutFailsAndDoesNotCache(t *testing.T) {
	origClientFactory := newSDKHTTPClient
	defer func() {
		newSDKHTTPClient = origClientFactory
		ClearLoginCheckCache()
	}()
	ClearLoginCheckCache()

	var statusHits, navHits atomic.Int32
	newSDKHTTPClient = func(string) *http.Client {
		return &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "status":
					statusHits.Add(1)
					return jsonHTTPResponse(`{"state":true}`), nil
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "nav":
					navHits.Add(1)
					return jsonHTTPResponse(`{"state":false,"errno":990001,"error":"请重新登录"}`), nil
				default:
					return jsonHTTPResponse(`{"state":true,"data":{"android":{"version_code":"39.1.1"}}}`), nil
				}
			}),
		}
	}

	cookie := "UID=77889901_A1_1710000000; CID=cid1; SEID=seid1; KID=kid1"
	quotaKey := QuotaKeyForCookie(cookie, "getuser-kickout-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	d := &Driver115{cookie: cookie, accountName: "getuser-kickout-test"}
	err := d.LoginCheck()
	if err == nil {
		t.Fatalf("expected LoginCheck to fail when GetUser returns kickout errno 990001")
	}
	if !errors.Is(err, sdkdriver.ErrExpiredCookie) && !errors.Is(err, sdkdriver.ErrNotLogin) {
		t.Fatalf("expected ErrExpiredCookie or ErrNotLogin, got %v", err)
	}
	if _, ok := lookupLoginCheckCache(loginCheckCacheKey(cookie, "")); ok {
		t.Fatalf("kickout on GetUser must not leave a positive LoginCheck cache entry")
	}
	if statusHits.Load() != 1 || navHits.Load() != 1 {
		t.Fatalf("expected status=1 nav=1, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}
}

func TestLoginCheckGetUserRateLimitFailsWithCooldownAndDoesNotCache(t *testing.T) {
	origClientFactory := newSDKHTTPClient
	defer func() {
		newSDKHTTPClient = origClientFactory
		ClearLoginCheckCache()
	}()
	ClearLoginCheckCache()

	newSDKHTTPClient = func(string) *http.Client {
		return &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "status":
					return jsonHTTPResponse(`{"state":true}`), nil
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "nav":
					return statusHTTPResponse(http.StatusMethodNotAllowed, `<html>405 Not Allowed</html>`), nil
				default:
					return jsonHTTPResponse(`{"state":true,"data":{"android":{"version_code":"39.1.1"}}}`), nil
				}
			}),
		}
	}

	cookie := "UID=77889902_A1_1710000000; CID=cid1; SEID=seid1; KID=kid1"
	quotaKey := QuotaKeyForCookie(cookie, "getuser-405-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	d := &Driver115{cookie: cookie, accountName: "getuser-405-test"}
	err := d.LoginCheck()
	if !errors.Is(err, ErrRateLimitCooldown) {
		t.Fatalf("expected ErrRateLimitCooldown when GetUser triggers HTTP 405, got %v", err)
	}
	if _, ok := lookupLoginCheckCache(loginCheckCacheKey(cookie, "")); ok {
		t.Fatalf("405 on GetUser must not populate positive LoginCheck cache")
	}
}

func TestLoginCheckGetUserTransientErrorSkipsPositiveCache(t *testing.T) {
	origClientFactory := newSDKHTTPClient
	defer func() {
		newSDKHTTPClient = origClientFactory
		ClearLoginCheckCache()
	}()
	ClearLoginCheckCache()

	var statusHits, navHits atomic.Int32
	newSDKHTTPClient = func(string) *http.Client {
		return &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "status":
					statusHits.Add(1)
					return jsonHTTPResponse(`{"state":true}`), nil
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "nav":
					if navHits.Add(1) == 1 {
						return statusHTTPResponse(http.StatusInternalServerError, `upstream error`), nil
					}
					return jsonHTTPResponse(`{"state":true,"data":{"user_id":77889903,"user_name":"RecoveredUser"}}`), nil
				default:
					return jsonHTTPResponse(`{"state":true,"data":{"android":{"version_code":"39.1.1"}}}`), nil
				}
			}),
		}
	}

	cookie := "UID=77889903_A1_1710000000; CID=cid1; SEID=seid1; KID=kid1"
	quotaKey := QuotaKeyForCookie(cookie, "getuser-500-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	d := &Driver115{cookie: cookie, accountName: "getuser-500-test"}
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("transient GetUser 500 should still allow LoginCheck when CookieCheck succeeded, got %v", err)
	}
	if _, ok := lookupLoginCheckCache(loginCheckCacheKey(cookie, "")); ok {
		t.Fatalf("transient GetUser failure must skip writing positive cache")
	}

	// Next call probes live, recovers user_name, and populates cache.
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("second LoginCheck failed: %v", err)
	}
	if d.GetUserName() != "RecoveredUser" {
		t.Fatalf("expected user_name RecoveredUser after live retry, got %q", d.GetUserName())
	}
	if statusHits.Load() != 2 || navHits.Load() != 2 {
		t.Fatalf("expected status=2 nav=2, got status=%d nav=%d", statusHits.Load(), navHits.Load())
	}
}

func TestLoginCheckCacheHitRebuildsClientWhenCookieOrProxyChanges(t *testing.T) {
	origClientFactory := newSDKHTTPClient
	defer func() {
		newSDKHTTPClient = origClientFactory
		ClearLoginCheckCache()
	}()
	ClearLoginCheckCache()

	var statusHits, navHits atomic.Int32
	var seenProxies []string
	newSDKHTTPClient = func(proxy string) *http.Client {
		seenProxies = append(seenProxies, proxy)
		return &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "status":
					statusHits.Add(1)
					return jsonHTTPResponse(`{"state":true}`), nil
				case strings.Contains(req.URL.Host, "my.115.com") && req.URL.Query().Get("ac") == "nav":
					n := navHits.Add(1)
					if n == 1 {
						return jsonHTTPResponse(`{"state":true,"data":{"user_id":77889911,"user_name":"UserA"}}`), nil
					}
					return jsonHTTPResponse(`{"state":true,"data":{"user_id":77889922,"user_name":"UserB"}}`), nil
				default:
					return jsonHTTPResponse(`{"state":true,"data":{"android":{"version_code":"39.1.1"}}}`), nil
				}
			}),
		}
	}

	cookieA := "UID=77889911_A1_1710000000; CID=cidA; SEID=seidA; KID=kidA"
	cookieB := "UID=77889922_A1_1710000000; CID=cidB; SEID=seidB; KID=kidB"
	resetBudgetForTest(QuotaKeyForCookie(cookieA, "reuse-a"))
	resetBudgetForTest(QuotaKeyForCookie(cookieB, "reuse-b"))
	defer resetBudgetForTest(QuotaKeyForCookie(cookieA, "reuse-a"))
	defer resetBudgetForTest(QuotaKeyForCookie(cookieB, "reuse-b"))

	// Warm cache for cookieA on d, and cookieB (without proxy and with proxy) on helper drivers.
	d := &Driver115{cookie: cookieA, accountName: "reuse-a"}
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("cookieA LoginCheck failed: %v", err)
	}
	cliA := d.client

	dWarmB := &Driver115{cookie: cookieB, accountName: "reuse-b"}
	if err := dWarmB.LoginCheck(); err != nil {
		t.Fatalf("cookieB LoginCheck failed: %v", err)
	}
	dWarmBProxy := &Driver115{cookie: cookieB, accountName: "reuse-b", proxy: "http://127.0.0.1:8888"}
	if err := dWarmBProxy.LoginCheck(); err != nil {
		t.Fatalf("cookieB proxy LoginCheck failed: %v", err)
	}
	hitsBeforeReuse := statusHits.Load()

	// Reuse d with cookieB via FromJSON: cache hit must rebuild d.client and update user metadata.
	rawB, _ := json.Marshal(map[string]string{"cookie": cookieB})
	if err := d.FromJSON(rawB); err != nil {
		t.Fatalf("FromJSON failed: %v", err)
	}
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("reused driver cookieB LoginCheck failed: %v", err)
	}
	if statusHits.Load() != hitsBeforeReuse {
		t.Fatalf("expected cache hit on reused driver, statusHits grew from %d to %d", hitsBeforeReuse, statusHits.Load())
	}
	if d.client == nil || d.client == cliA {
		t.Fatalf("expected d.client to be rebuilt when cookie changed on reused Driver115")
	}
	if d.GetUserID() != "77889922" || d.GetUserName() != "UserB" {
		t.Fatalf("expected updated metadata for UserB, got uid=%q name=%q", d.GetUserID(), d.GetUserName())
	}
	cliB := d.client

	// Now change proxy via SetProxy on the same Driver115: cache hit for (cookieB, proxy) must rebuild d.client too.
	d.SetProxy("http://127.0.0.1:8888")
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("reused driver proxy LoginCheck failed: %v", err)
	}
	if statusHits.Load() != hitsBeforeReuse {
		t.Fatalf("expected cache hit on proxy change, statusHits grew from %d to %d", hitsBeforeReuse, statusHits.Load())
	}
	if d.client == nil || d.client == cliB {
		t.Fatalf("expected d.client to be rebuilt when proxy changed on reused Driver115")
	}
	if len(seenProxies) == 0 || seenProxies[len(seenProxies)-1] != "http://127.0.0.1:8888" {
		t.Fatalf("expected rebuilt client to use new proxy, seenProxies=%v", seenProxies)
	}
}
