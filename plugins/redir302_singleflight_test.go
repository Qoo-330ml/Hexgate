package plugins

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"go.uber.org/zap"
)

const (
	sharedFetchPickCode  = "pick-code"
	sharedFetchPath115   = "ms-media/movie.mkv"
	sharedFetchUserAgent = "SenPlayer/6.0.3"
	sharedFetchCDNURL    = "https://cdn.example.test/movie.mkv?t=1"
	refreshedFetchCDNURL = "https://cdn.example.test/movie.mkv?t=2"
)

// newRedirectTestEntry 构造一个用假取链实现替代 115 cookie 驱动的 driverEntry。
// dualDriver 刻意保持 nil：证明取链与 driver 类型判断都是 nil 安全的。
// waitForCondition 轮询等待条件成立，用于验证异步（后台刷新）路径的最终状态。
func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

func newRedirectTestEntry(name, cdnURL string, calls *atomic.Int32) *driverEntry {
	return &driverEntry{
		name: name,
		resolveStreamFunc: func(_ context.Context, req vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
			calls.Add(1)
			return &vfsplugin.StreamResolution{URL: cdnURL, FileName: "movie.mkv", Header: http.Header{"User-Agent": []string{req.UserAgent}}}, nil
		},
	}
}

type redirectCallResult struct {
	url     string
	trace   string
	account string
}

type redirectCallCase struct {
	name  string
	setup func(r *Redir302)
	call  func(r *Redir302, ctx context.Context, preferred *driverEntry, force bool) *redirectCallResult
}

func redirectCallCases() []redirectCallCase {
	return []redirectCallCase{
		{
			name: "pickcode",
			call: func(r *Redir302, ctx context.Context, preferred *driverEntry, force bool) *redirectCallResult {
				_, url, _, trace, _, _, account := r.redirectBy115PickCode(ctx, sharedFetchPickCode, preferred, "", "", sharedFetchUserAgent, force)
				return &redirectCallResult{url: url, trace: trace, account: account}
			},
		},
		{
			name: "path",
			setup: func(r *Redir302) {
				r.pathPickCodeCache.Store(sharedFetchPath115, sharedFetchPickCode)
			},
			call: func(r *Redir302, ctx context.Context, preferred *driverEntry, force bool) *redirectCallResult {
				_, url, _, trace, _, _, account := r.redirectBy115Path(ctx, sharedFetchPath115, preferred, "203.0.113.7", "", sharedFetchUserAgent, force)
				return &redirectCallResult{url: url, trace: trace, account: account}
			},
		},
	}
}

func redirectTestCacheKey(caseName string) string {
	if caseName == "path" {
		return sharedFetchPath115 + "|ua=" + sharedFetchUserAgent
	}
	return pickCodeDownloadCacheKey(sharedFetchPickCode, sharedFetchUserAgent)
}

func assertShortCacheTTL(t *testing.T, entry *downloadURLCacheEntry) {
	t.Helper()
	remaining := time.Until(entry.expiresAt)
	if remaining <= 0 || remaining > redirectRefreshUnchangedTTL {
		t.Fatalf("cache TTL = %v, want (0, %v]", remaining, redirectRefreshUnchangedTTL)
	}
}

func assertFullCacheTTL(t *testing.T, entry *downloadURLCacheEntry, cacheTTL int) {
	t.Helper()
	remaining := time.Until(entry.expiresAt)
	if remaining < time.Duration(cacheTTL)*time.Second-time.Second {
		t.Fatalf("cache TTL = %v, want about %ds", remaining, cacheTTL)
	}
}

// 并发取链中某个调用者取消，不应中断共享取链：
// 已进入 flight 的结果调用者仍能拿到结果，且底层 DownloadInfoWithUA 只被调用一次。
//
// 这里用取链真正开始执行的信号（started）来门控，而不是 sleep/定时器：
// 取消调用者只在 flight 已存在时启动并发起取消，因此它不会成为新的 leader。
func TestRedirectSharedFetchSurvivesFirstCallerCancel(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			var startOnce sync.Once

			entry := &driverEntry{
				name: "primary",
				resolveStreamFunc: func(ctx context.Context, _ vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
					calls.Add(1)
					startOnce.Do(func() { close(started) })
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return &vfsplugin.StreamResolution{URL: sharedFetchCDNURL, FileName: "movie.mkv"}, nil
				},
			}
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}
			if tc.setup != nil {
				tc.setup(r)
			}

			// 结果调用者：由它进入 flight 并阻塞在取链中。
			resultDone := make(chan *redirectCallResult, 1)
			go func() {
				resultDone <- tc.call(r, context.Background(), nil, false)
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("shared fetch did not start")
			}

			// 取消调用者：flight 已存在，最多只会加入共享取链。
			cancelCtx, cancelCanceled := context.WithCancel(context.Background())
			canceledDone := make(chan *redirectCallResult, 1)
			go func() {
				canceledDone <- tc.call(r, cancelCtx, nil, false)
			}()
			cancelCanceled()

			select {
			case result := <-canceledDone:
				if result.url != "" {
					t.Fatalf("canceled caller should get empty URL, got %q", result.url)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("canceled caller did not return early")
			}

			// 取链尚未放行：结果调用者必须仍在等待，说明取消没有打断共享取链。
			select {
			case result := <-resultDone:
				t.Fatalf("shared fetch finished before release: %+v", result)
			default:
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("DownloadInfoWithUA calls = %d, want 1", got)
			}

			close(release)
			select {
			case result := <-resultDone:
				if result.url != sharedFetchCDNURL {
					t.Fatalf("result caller URL = %q, want %q", result.url, sharedFetchCDNURL)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("shared fetch did not deliver its result")
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("DownloadInfoWithUA calls = %d, want 1 (shared fetch must not be repeated)", got)
			}

			// 共享取链完成后照常写入缓存。
			cached := tc.call(r, context.Background(), nil, false)
			if cached.trace != "cache hit" || cached.url != sharedFetchCDNURL {
				t.Fatalf("cached result = %+v, want cache hit for %q", cached, sharedFetchCDNURL)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("DownloadInfoWithUA calls after cache hit = %d, want 1", got)
			}
		})
	}
}

// 进入时 ctx 已取消的调用者应立即返回，且不额外触发对 115 的请求。
func TestRedirectCanceledCallerDoesNotTriggerFetch(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			entry := newRedirectTestEntry("primary", sharedFetchCDNURL, &calls)
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}
			if tc.setup != nil {
				tc.setup(r)
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			result := tc.call(r, ctx, nil, false)
			if result.url != "" || result.trace != "canceled" {
				t.Fatalf("canceled caller result = %+v, want empty URL with trace canceled", result)
			}
			if got := calls.Load(); got != 0 {
				t.Fatalf("DownloadInfoWithUA calls = %d, want 0 for already-canceled caller", got)
			}
		})
	}
}

// 取链 panic 必须被就地 recover：singleflight 会在独立 goroutine 中重新 panic，
// 不 recover 会直接让进程崩溃。
func TestRedirectSharedFetchRecoversPanic(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			entry := &driverEntry{
				name: "panicking",
				resolveStreamFunc: func(context.Context, vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
					calls.Add(1)
					panic("boom")
				},
			}
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}
			if tc.setup != nil {
				tc.setup(r)
			}

			result := tc.call(r, context.Background(), nil, false)
			if result.url != "" {
				t.Fatalf("panicking fetch should return empty URL, got %q", result.url)
			}
			if result.trace != "panic" {
				t.Fatalf("panicking fetch trace = %q, want panic", result.trace)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("DownloadInfoWithUA calls = %d, want 1", got)
			}

			// panic 后 singleflight 已清理该 key，后续调用仍能正常执行（再次 panic 但进程不崩）。
			again := tc.call(r, context.Background(), nil, false)
			if again.trace != "panic" {
				t.Fatalf("second panicking fetch trace = %q, want panic", again.trace)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("DownloadInfoWithUA calls after second panic = %d, want 2", got)
			}
		})
	}
}

// 强制刷新时所有账号都返回与旧链接相同的 URL：接受最后一个账号的结果，
// 并只写短 TTL、标记 stale（旧链接可能已失效）。
func TestRefreshUnchangedURLKeepsLastAccountWithShortTTL(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var aCalls, bCalls atomic.Int32
			a := newRedirectTestEntry("a", sharedFetchCDNURL, &aCalls)
			b := newRedirectTestEntry("b", sharedFetchCDNURL, &bCalls)
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{a, b}}
			if tc.setup != nil {
				tc.setup(r)
			}

			cacheKey := redirectTestCacheKey(tc.name)
			r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
				url:        sharedFetchCDNURL,
				expiresAt:  time.Now().Add(time.Minute),
				fileName:   "movie.mkv",
				driverName: "a",
			})

			// forceRefresh 从当前账号（a）的下一个账号 b 开始取链：
			// b 返回相同 URL 时继续尝试 a，a 仍相同且已是最后一个账号，才接受结果。
			result := tc.call(r, context.Background(), a, true)
			if result.url != sharedFetchCDNURL {
				t.Fatalf("refresh URL = %q, want %q", result.url, sharedFetchCDNURL)
			}
			if result.trace != "refresh unchanged" {
				t.Fatalf("refresh trace = %q, want refresh unchanged", result.trace)
			}
			if result.account != "a" {
				t.Fatalf("refresh account = %q, want a (last refreshed account)", result.account)
			}
			if got := aCalls.Load(); got != 1 {
				t.Fatalf("account a DownloadInfoWithUA calls = %d, want 1", got)
			}
			if got := bCalls.Load(); got != 1 {
				t.Fatalf("account b DownloadInfoWithUA calls = %d, want 1", got)
			}

			cached, ok := r.getDownloadCacheEntry(cacheKey)
			if !ok {
				t.Fatal("unchanged refresh result should still be cached")
			}
			if cached.url != sharedFetchCDNURL || cached.driverName != "a" {
				t.Fatalf("cached entry = %+v, want URL %q from account a", cached, sharedFetchCDNURL)
			}
			assertShortCacheTTL(t, cached)

			record, ok := r.getLastIssuedDownloadURL(cacheKey, time.Now())
			if !ok {
				t.Fatal("last issued URL should be recorded")
			}
			if !time.Now().Before(record.staleUntil) {
				t.Fatalf("stale marker should be active, staleUntil = %v", record.staleUntil)
			}
		})
	}
}

// 刷新时第一个账号返回相同 URL，但后续账号能拿到新链接：
// 必须继续切换账号（保留多账号恢复能力），并按完整 TTL 缓存新链接。
func TestRefreshFallsThroughWhenEarlierAccountReturnsUnchangedURL(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var aCalls, bCalls atomic.Int32
			a := newRedirectTestEntry("a", refreshedFetchCDNURL, &aCalls)
			b := newRedirectTestEntry("b", sharedFetchCDNURL, &bCalls)
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{a, b}}
			if tc.setup != nil {
				tc.setup(r)
			}

			cacheKey := redirectTestCacheKey(tc.name)
			r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
				url:        sharedFetchCDNURL,
				expiresAt:  time.Now().Add(time.Minute),
				fileName:   "movie.mkv",
				driverName: "a",
			})

			result := tc.call(r, context.Background(), a, true)
			if result.url != refreshedFetchCDNURL {
				t.Fatalf("refresh URL = %q, want %q", result.url, refreshedFetchCDNURL)
			}
			if result.trace != "refresh ok" {
				t.Fatalf("refresh trace = %q, want refresh ok", result.trace)
			}
			if result.account != "a" {
				t.Fatalf("refresh account = %q, want a", result.account)
			}
			if got := bCalls.Load(); got != 1 {
				t.Fatalf("account b DownloadInfoWithUA calls = %d, want 1", got)
			}
			if got := aCalls.Load(); got != 1 {
				t.Fatalf("account a DownloadInfoWithUA calls = %d, want 1", got)
			}

			cached, ok := r.getDownloadCacheEntry(cacheKey)
			if !ok {
				t.Fatal("refreshed URL should be cached")
			}
			if cached.url != refreshedFetchCDNURL {
				t.Fatalf("cached URL = %q, want %q", cached.url, refreshedFetchCDNURL)
			}
			assertFullCacheTTL(t, cached, r.CacheTTL)
		})
	}
}

// 强制刷新前缓存被上层预删除（handleSTRM 的 forceRefresh 分支）时，
// 仍需借助 lastIssuedURL 识别“链接未变”，且后续非强制取到同一 URL 时保持短 TTL。
func TestRefreshUnchangedURLAfterCachePreDeleteKeepsShortTTL(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			entry := newRedirectTestEntry("primary", sharedFetchCDNURL, &calls)
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}
			if tc.setup != nil {
				tc.setup(r)
			}
			cacheKey := redirectTestCacheKey(tc.name)

			// 1) 正常下发一次：写入缓存与 lastIssuedURL。
			first := tc.call(r, context.Background(), nil, false)
			if first.url != sharedFetchCDNURL || first.trace != "ok" {
				t.Fatalf("first fetch = %+v, want %q/ok", first, sharedFetchCDNURL)
			}
			cached, ok := r.getDownloadCacheEntry(cacheKey)
			if !ok {
				t.Fatal("first fetch should be cached")
			}
			assertFullCacheTTL(t, cached, r.CacheTTL)
			if _, ok := r.getLastIssuedDownloadURL(cacheKey, time.Now()); !ok {
				t.Fatal("first fetch should record last issued URL")
			}

			// 2) 模拟 handleSTRM 在 forceRefresh 时先删除缓存。
			r.downloadCache.Delete(cacheKey)

			forced := tc.call(r, context.Background(), nil, true)
			if forced.url != sharedFetchCDNURL || forced.trace != "refresh unchanged" {
				t.Fatalf("forced refresh = %+v, want %q/refresh unchanged", forced, sharedFetchCDNURL)
			}
			cached, ok = r.getDownloadCacheEntry(cacheKey)
			if !ok {
				t.Fatal("unchanged refresh result should be cached")
			}
			assertShortCacheTTL(t, cached)

			// 3) 短缓存过期后再做一次非强制取链，仍拿到同一 URL：stale 窗口内保持短 TTL。
			r.downloadCache.Delete(cacheKey)
			again := tc.call(r, context.Background(), nil, false)
			if again.url != sharedFetchCDNURL || again.trace != "ok" {
				t.Fatalf("non-forced fetch = %+v, want %q/ok", again, sharedFetchCDNURL)
			}
			cached, ok = r.getDownloadCacheEntry(cacheKey)
			if !ok {
				t.Fatal("non-forced fetch should be cached")
			}
			assertShortCacheTTL(t, cached)

			if got := calls.Load(); got != 3 {
				t.Fatalf("DownloadInfoWithUA calls = %d, want 3", got)
			}
		})
	}
}

// stale 标记只在保留窗口内生效：窗口过期后，同一 URL 恢复为完整 CacheTTL。
func TestStaleDownloadURLMarkerExpires(t *testing.T) {
	var calls atomic.Int32
	entry := newRedirectTestEntry("primary", sharedFetchCDNURL, &calls)
	r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}
	cacheKey := redirectTestCacheKey("pickcode")
	r.lastIssuedURL.Store(cacheKey, &downloadURLLastIssued{
		url:        sharedFetchCDNURL,
		expiresAt:  time.Now().Add(time.Hour),
		staleUntil: time.Now().Add(-time.Second),
	})

	_, url, _, trace, _, _, _ := r.redirectBy115PickCode(context.Background(), sharedFetchPickCode, nil, "", "", sharedFetchUserAgent, false)
	if trace != "ok" {
		t.Fatalf("trace = %q, want ok", trace)
	}
	if url != sharedFetchCDNURL {
		t.Fatalf("url = %q, want %q", url, sharedFetchCDNURL)
	}
	cached, ok := r.getDownloadCacheEntry(cacheKey)
	if !ok {
		t.Fatal("fetch should be cached")
	}
	assertFullCacheTTL(t, cached, r.CacheTTL)
}

// 强制刷新不能加入非强制取链的 flight：force 与非 force 的 groupKey 不同，
// 否则强制刷新会拿到未标 unchanged 的非强制结果。
func TestForceRefreshDoesNotJoinNonForcedFlight(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			var startOnce sync.Once

			entry := &driverEntry{
				name: "primary",
				resolveStreamFunc: func(ctx context.Context, _ vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
					if calls.Add(1) == 1 {
						// 非强制取链先进入 flight 并阻塞。
						startOnce.Do(func() { close(started) })
						select {
						case <-release:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						return &vfsplugin.StreamResolution{URL: refreshedFetchCDNURL, FileName: "movie.mkv"}, nil
					}
					// 强制刷新应独立取链，直接返回旧链接（未变化）。
					return &vfsplugin.StreamResolution{URL: sharedFetchCDNURL, FileName: "movie.mkv"}, nil
				},
			}
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}
			if tc.setup != nil {
				tc.setup(r)
			}
			cacheKey := redirectTestCacheKey(tc.name)
			// 只记录“上次下发的链接”（不写 downloadCache），保证非强制调用会真正取链。
			r.recordLastIssuedDownloadURL(cacheKey, sharedFetchCDNURL, time.Now(), false)

			normalDone := make(chan *redirectCallResult, 1)
			go func() {
				normalDone <- tc.call(r, context.Background(), nil, false)
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("non-forced fetch did not start")
			}

			forcedDone := make(chan *redirectCallResult, 1)
			go func() {
				forcedDone <- tc.call(r, context.Background(), nil, true)
			}()
			select {
			case forced := <-forcedDone:
				if forced.trace != "refresh unchanged" {
					t.Fatalf("forced trace = %q, want refresh unchanged (must not join non-forced flight)", forced.trace)
				}
				if forced.url != sharedFetchCDNURL {
					t.Fatalf("forced url = %q, want %q", forced.url, sharedFetchCDNURL)
				}
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("forced refresh joined/hung on the non-forced flight")
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("DownloadInfoWithUA calls = %d, want 2 (forced refresh must run its own fetch)", got)
			}

			close(release)
			select {
			case normal := <-normalDone:
				if normal.url != refreshedFetchCDNURL {
					t.Fatalf("non-forced url = %q, want %q", normal.url, refreshedFetchCDNURL)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("non-forced fetch did not deliver its result")
			}
		})
	}
}

// lastIssuedURL 记录的保留时长至少覆盖 stale 窗口，避免 stale 标记先于记录失效。
func TestLastIssuedURLRetentionCoversStaleWindow(t *testing.T) {
	now := time.Now()

	shortTTL := &Redir302{CacheTTL: 10, logger: zap.NewNop()}
	shortTTL.recordLastIssuedDownloadURL("short", sharedFetchCDNURL, now, false)
	shortRecord, ok := shortTTL.getLastIssuedDownloadURL("short", now)
	if !ok {
		t.Fatal("short TTL record should exist")
	}
	if !shortRecord.expiresAt.Equal(now.Add(redirectRefreshStaleWindow)) {
		t.Fatalf("record expiresAt = %v, want %v (stale window)", shortRecord.expiresAt, now.Add(redirectRefreshStaleWindow))
	}

	longTTL := &Redir302{CacheTTL: 1800, logger: zap.NewNop()}
	longTTL.recordLastIssuedDownloadURL("long", sharedFetchCDNURL, now, false)
	longRecord, ok := longTTL.getLastIssuedDownloadURL("long", now)
	if !ok {
		t.Fatal("long TTL record should exist")
	}
	if !longRecord.expiresAt.Equal(now.Add(1800 * time.Second)) {
		t.Fatalf("record expiresAt = %v, want %v (CacheTTL)", longRecord.expiresAt, now.Add(1800*time.Second))
	}
}

// 过期记录会被删除。
func TestExpiredLastIssuedURLIsRemoved(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, logger: zap.NewNop()}
	now := time.Now()
	r.lastIssuedURL.Store("expired", &downloadURLLastIssued{
		url:       sharedFetchCDNURL,
		expiresAt: now.Add(-time.Second),
	})

	if _, ok := r.getLastIssuedDownloadURL("expired", now); ok {
		t.Fatal("expired record should not be returned")
	}
	if _, ok := r.lastIssuedURL.Load("expired"); ok {
		t.Fatal("expired record should be removed")
	}
}

// 写入 lastIssuedURL 时也要做容量裁剪，避免无界增长。
func TestRecordLastIssuedDownloadURLPrunesCache(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, logger: zap.NewNop()}
	now := time.Now()
	for i := 0; i <= maxDownloadCacheEntries; i++ {
		r.lastIssuedURL.Store("seed-"+strconv.Itoa(i), &downloadURLLastIssued{
			url:       sharedFetchCDNURL,
			expiresAt: now.Add(time.Hour),
		})
	}

	r.recordLastIssuedDownloadURL("new-key", refreshedFetchCDNURL, now, false)

	count := 0
	r.lastIssuedURL.Range(func(any, any) bool {
		count++
		return true
	})
	if count > maxDownloadCacheEntries {
		t.Fatalf("lastIssuedURL entries = %d, want <= %d", count, maxDownloadCacheEntries)
	}
}

// 取链报错时仍切换到下一个账号（多账号故障切换行为不变）。
func TestRefreshFallsBackToNextAccountOnError(t *testing.T) {
	var aCalls, bCalls atomic.Int32
	a := &driverEntry{
		name: "a",
		resolveStreamFunc: func(_ context.Context, _ vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
			aCalls.Add(1)
			return nil, errors.New("cookie expired")
		},
	}
	b := newRedirectTestEntry("b", sharedFetchCDNURL, &bCalls)
	r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{a, b}}

	entry, url, _, trace, _, _, account := r.redirectBy115PickCode(context.Background(), sharedFetchPickCode, nil, "", "", sharedFetchUserAgent, false)
	if entry != b || account != "b" {
		t.Fatalf("entry/account = %v/%q, want fallback to b", entry, account)
	}
	if url != sharedFetchCDNURL || trace != "ok" {
		t.Fatalf("url/trace = %q/%q, want %q/ok", url, trace, sharedFetchCDNURL)
	}
	if got := aCalls.Load(); got != 1 {
		t.Fatalf("account a calls = %d, want 1", got)
	}
	if got := bCalls.Load(); got != 1 {
		t.Fatalf("account b calls = %d, want 1", got)
	}

	// 正常取链（链接发生变化）仍按完整 CacheTTL 缓存。
	cached, ok := r.getDownloadCacheEntry(pickCodeDownloadCacheKey(sharedFetchPickCode, sharedFetchUserAgent))
	if !ok {
		t.Fatal("successful fetch should be cached")
	}
	assertFullCacheTTL(t, cached, r.CacheTTL)
}
