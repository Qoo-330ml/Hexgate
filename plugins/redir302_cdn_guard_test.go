package plugins

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestClassifyCDNFailure(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   cdnFailureKind
	}{
		{name: "非 403", status: 206, body: "", want: cdnFailureNone},
		{name: "pmt 限流", status: 403, body: `{"message":"115 pmt 4-2","status":403}`, want: cdnFailureTransient},
		{name: "签名失效", status: 403, body: `{"message":"invalid signature","status":403}`, want: cdnFailureStaleLink},
		{name: "链接过期", status: 403, body: `{"message":"request expired","status":403}`, want: cdnFailureStaleLink},
		{name: "其他 403", status: 403, body: `{"message":"forbidden"}`, want: cdnFailureNone},
		{name: "大小写不敏感", status: 403, body: `{"message":"Invalid Signature"}`, want: cdnFailureStaleLink},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyCDNFailure(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("classifyCDNFailure(%d, %q) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

func TestDecideCDNRetry(t *testing.T) {
	cases := []struct {
		name      string
		kind      cdnFailureKind
		attempt   int
		hasRef    bool
		refreshed bool
		want      cdnRetryDecision
	}{
		{name: "首次瞬时限流退避重试", kind: cdnFailureTransient, attempt: 0, want: cdnRetryDecision{retry: true, delay: cdnTransientRetryDelay}},
		{name: "第二次不再重试", kind: cdnFailureTransient, attempt: 1, want: cdnRetryDecision{}},
		{name: "签名失效且有刷新回调", kind: cdnFailureStaleLink, attempt: 0, hasRef: true, want: cdnRetryDecision{retry: true, refresh: true}},
		{name: "签名失效但没刷新回调", kind: cdnFailureStaleLink, attempt: 0, want: cdnRetryDecision{}},
		{name: "已刷新过不再刷新", kind: cdnFailureStaleLink, attempt: 0, hasRef: true, refreshed: true, want: cdnRetryDecision{}},
		{name: "其他失败不重试", kind: cdnFailureNone, attempt: 0, hasRef: true, want: cdnRetryDecision{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decideCDNRetry(tc.kind, tc.attempt, tc.hasRef, tc.refreshed); got != tc.want {
				t.Fatalf("decideCDNRetry() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCDNOutboundGuardLimitsPerURLConcurrency(t *testing.T) {
	g := newCDNOutboundGuard(rate.Inf, 100, 2)
	ctx := context.Background()

	release1, err := g.acquire(ctx, "https://cdn/a.mkv")
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	release2, err := g.acquire(ctx, "https://cdn/a.mkv")
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	// 同一链接的第 3 个并发必须排队，不能直接拿到。
	blockedCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	if _, err := g.acquire(blockedCtx, "https://cdn/a.mkv"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("third acquire error = %v, want context deadline exceeded", err)
	}
	// 不同链接互不影响。
	releaseOther, err := g.acquire(ctx, "https://cdn/b.mkv")
	if err != nil {
		t.Fatalf("other url acquire: %v", err)
	}
	releaseOther()
	// 释放一个槽后应能立刻拿到。
	release1()
	release3, err := g.acquire(ctx, "https://cdn/a.mkv")
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	release3()
	release2()
}

func TestCDNOutboundGuardRateLimitBlocks(t *testing.T) {
	// 1 QPS burst 1：连续两次 acquire，第二次要等约 1s。
	g := newCDNOutboundGuard(rate.Limit(1), 1, 1)
	ctx := context.Background()
	release, err := g.acquire(ctx, "u")
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	release()
	tightCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	// rate.Wait 在令牌不足且 deadline 太近时返回的是自己的错误文本，这里只要求失败。
	if _, err := g.acquire(tightCtx, "u2"); err == nil {
		t.Fatal("second acquire should fail: token bucket has no token within deadline")
	}
}

func TestProxyCDNWithClientRetriesTransientFailure(t *testing.T) {
	var hits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"115 pmt 4-2","status":403}`))
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("DATA"))
	}))
	defer cdn.Close()

	r := &Redir302{logger: zap.NewNop()}
	req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/strm/api/302?path=x", nil)
	rec := httptest.NewRecorder()

	r.proxyCDNWithClient(rec, req, cdn.URL+"/a.mkv", cdn.Client(), nil, "a.mkv")

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if body := rec.Body.String(); body != "DATA" {
		t.Fatalf("body = %q, want DATA", body)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("cdn hits = %d, want 2 (retry once)", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

func TestProxyCDNWithClientRefreshesStaleLink(t *testing.T) {
	var oldHits, newHits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old.mkv":
			oldHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"invalid signature","status":403}`))
		case "/new.mkv":
			newHits.Add(1)
			if r.Header.Get("User-Agent") != "Player/1.0" {
				t.Errorf("refreshed UA = %q, want Player/1.0", r.Header.Get("User-Agent"))
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("NEW"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer cdn.Close()

	refreshCalls := atomic.Int32{}
	refresh := func(context.Context) (string, http.Header, bool) {
		refreshCalls.Add(1)
		h := http.Header{}
		h.Set("User-Agent", "Player/1.0")
		return cdn.URL + "/new.mkv", h, true
	}

	r := &Redir302{logger: zap.NewNop()}
	req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/strm/api/302?path=x", nil)
	rec := httptest.NewRecorder()

	r.proxyCDNWithClient(rec, req, cdn.URL+"/old.mkv", cdn.Client(), nil, "a.mkv", refresh)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); body != "NEW" {
		t.Fatalf("body = %q, want NEW", body)
	}
	if refreshCalls.Load() != 1 || oldHits.Load() != 1 || newHits.Load() != 1 {
		t.Fatalf("refresh=%d old=%d new=%d, want 1/1/1", refreshCalls.Load(), oldHits.Load(), newHits.Load())
	}
}

func TestProxyCDNWithClientForwardsUnrecoverable403(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"115 pmt 4-2","status":403}`))
	}))
	defer cdn.Close()

	r := &Redir302{logger: zap.NewNop()}
	req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/strm/api/302?path=x", nil)
	rec := httptest.NewRecorder()

	r.proxyCDNWithClient(rec, req, cdn.URL+"/a.mkv", cdn.Client(), nil, "a.mkv")

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "115 pmt") {
		t.Fatalf("body = %q, want upstream error body", rec.Body.String())
	}
}

// 同一个文件、UA 只差首尾空白时必须共用一条链接：115 侧会 trim UA，
// 但缓存 key 不 trim 就会各取一次链。
func TestUserAgentIsTrimmedForLinkCache(t *testing.T) {
	var calls atomic.Int32
	var mu sync.Mutex
	var seen []string
	const cdnURL = "https://cdnfhnline.115.com/abc/movie.mkv"
	entry := &driverEntry{
		name: "primary",
		resolveStreamFunc: func(_ context.Context, req vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
			calls.Add(1)
			mu.Lock()
			seen = append(seen, req.UserAgent)
			mu.Unlock()
			return &vfsplugin.StreamResolution{URL: cdnURL, FileName: "movie.mkv"}, nil
		},
	}
	r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}

	if _, url, _, _, _, _, _ := r.redirectBy115PickCode(context.Background(), "pc-ua", nil, "", "", "Player/1.0", false); url != cdnURL {
		t.Fatalf("url = %q, want %q", url, cdnURL)
	}
	if _, url, _, _, _, _, _ := r.redirectBy115PickCode(context.Background(), "pc-ua", nil, "", "", "  Player/1.0 ", false); url != cdnURL {
		t.Fatalf("second url = %q, want %q", url, cdnURL)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("driver calls = %d, want 1 (UA 首尾空白应共用缓存)", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "Player/1.0" {
		t.Fatalf("driver saw UAs %v, want [Player/1.0]", seen)
	}
}

func TestRedirectCDNSetsNoStoreAndVary(t *testing.T) {
	r := &Redir302{logger: zap.NewNop()}
	req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/strm/api/302?path=x", nil)
	req.Header.Set("User-Agent", "Player/1.0")
	rec := httptest.NewRecorder()

	cdnURL := "https://cdnfhnfile.115.com/abc/movie.mkv?t=1794806810&u=1"
	r.redirectCDN(rec, req, cdnURL, "movie.mkv", nil)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != cdnURL {
		t.Fatalf("Location = %q, want %q", got, cdnURL)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "User-Agent") {
		t.Fatalf("Vary = %q, want User-Agent", got)
	}
}

func TestRedirectCDNRelayFallbackProxiesBytes(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("RELAY-OK"))
	}))
	defer cdn.Close()

	r := &Redir302{logger: zap.NewNop(), cdnClient: cdn.Client()}
	req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/strm/api/302?path=x&relay=1", nil)
	rec := httptest.NewRecorder()

	r.redirectCDN(rec, req, cdn.URL+"/movie.mkv", "movie.mkv", nil)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if rec.Body.String() != "RELAY-OK" {
		t.Fatalf("body = %q, want RELAY-OK", rec.Body.String())
	}
}

func TestStripCrossOriginCredentials(t *testing.T) {
	prevReq := httptest.NewRequest(http.MethodGet, "https://api.example.com/a", nil)
	nextSame := httptest.NewRequest(http.MethodGet, "https://api.example.com/b", nil)
	nextSame.Header.Set("Cookie", "a=1")
	nextSame.Header.Set("Authorization", "Bearer x")
	nextSame.Header.Set("User-Agent", "Player/1.0")
	if err := stripCrossOriginCredentials(nextSame, []*http.Request{prevReq}); err != nil {
		t.Fatalf("same-origin redirect err = %v", err)
	}
	if nextSame.Header.Get("Cookie") == "" || nextSame.Header.Get("Authorization") == "" {
		t.Fatal("same-origin redirect should preserve headers")
	}

	nextCross := httptest.NewRequest(http.MethodGet, "https://cdn.other.com/file.mkv", nil)
	nextCross.Header.Set("Cookie", "a=1")
	nextCross.Header.Set("Authorization", "Bearer x")
	nextCross.Header.Set("X-Emby-Token", "tok")
	nextCross.Header.Set("User-Agent", "Player/1.0")
	if err := stripCrossOriginCredentials(nextCross, []*http.Request{prevReq}); err != nil {
		t.Fatalf("cross-origin redirect err = %v", err)
	}
	if nextCross.Header.Get("Cookie") != "" || nextCross.Header.Get("Authorization") != "" || nextCross.Header.Get("X-Emby-Token") != "" {
		t.Fatal("cross-origin redirect must strip credential headers")
	}
	if nextCross.Header.Get("User-Agent") != "Player/1.0" {
		t.Fatal("cross-origin redirect should preserve User-Agent")
	}
}

func TestDeviceReadSlotGuardSharesSameStreamAndExpires(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	g := newDeviceReadSlotGuard(2, 45*time.Second)
	g.now = func() time.Time { return now }

	if !g.Acquire("acct1", "movie1|1.1.1.1|Infuse") {
		t.Fatal("1st stream should acquire slot")
	}
	// Concurrent range request on same stream reuses slot
	if !g.Acquire("acct1", "movie1|1.1.1.1|Infuse") {
		t.Fatal("same stream should reuse existing slot")
	}
	if !g.Acquire("acct1", "movie2|2.2.2.2|Infuse") {
		t.Fatal("2nd distinct stream should acquire slot")
	}
	if g.Acquire("acct1", "movie3|3.3.3.3|Infuse") {
		t.Fatal("3rd distinct stream should be rejected when maxSlots=2")
	}
	now = now.Add(46 * time.Second)
	if !g.Acquire("acct1", "movie3|3.3.3.3|Infuse") {
		t.Fatal("expired slots should be released after idle TTL")
	}
}
