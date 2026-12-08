package plugins

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"go.uber.org/zap"
)

const expiryTestUserAgent = "SenPlayer/6.0.3"

// testCDNURL 构造一条 115 风格的直链，t= 原样拼接，便于覆盖非法取值。
func testCDNURL(rawT string) string {
	return "https://cdnfhnfile.115.com/abc123/movie.mkv?t=" + rawT + "&u=1&s=2&k=3"
}

func testCDNURLWithUnix(seconds int64) string {
	return testCDNURL(strconv.FormatInt(seconds, 10))
}

// testCDNURLExpiringAt 按“now + offset”生成带 t= 的直链（now 需为整秒）。
func testCDNURLExpiringAt(now time.Time, offset time.Duration) string {
	return testCDNURLWithUnix(now.Add(offset).Unix())
}

// 直链 t= 解析：仅接受合理区间内的正整数 unix 秒。
func TestDownloadURLExpiry(t *testing.T) {
	now := time.Unix(1794000000, 0)

	valid := []struct {
		name   string
		rawURL string
		want   time.Time
	}{
		{name: "远未来", rawURL: testCDNURLExpiringAt(now, 5*24*time.Hour), want: now.Add(5 * 24 * time.Hour)},
		{name: "刚过期一小时", rawURL: testCDNURLExpiringAt(now, -time.Hour), want: now.Add(-time.Hour)},
		{name: "29 天后", rawURL: testCDNURLExpiringAt(now, 29*24*time.Hour), want: now.Add(29 * 24 * time.Hour)},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			expiry, ok := downloadURLExpiry(tc.rawURL, now)
			if !ok {
				t.Fatalf("downloadURLExpiry(%q) = false, want true", tc.rawURL)
			}
			if !expiry.Equal(tc.want) {
				t.Fatalf("expiry = %v, want %v", expiry, tc.want)
			}
		})
	}

	invalid := []struct {
		name   string
		rawURL string
	}{
		{name: "空串", rawURL: ""},
		{name: "缺少 t", rawURL: "https://cdnfhnfile.115.com/abc123/movie.mkv?u=1&s=2"},
		{name: "t 为空", rawURL: testCDNURL("")},
		{name: "非数字", rawURL: testCDNURL("abc")},
		{name: "带小数", rawURL: testCDNURL("1794000000.5")},
		{name: "零", rawURL: testCDNURL("0")},
		{name: "负数", rawURL: testCDNURL("-1794000000")},
		{name: "过去过远", rawURL: testCDNURLExpiringAt(now, -25*time.Hour)},
		{name: "未来过远", rawURL: testCDNURLExpiringAt(now, 31*24*time.Hour)},
		{name: "缺少 host", rawURL: "/abc123/movie.mkv?t=1794000000"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if expiry, ok := downloadURLExpiry(tc.rawURL, now); ok {
				t.Fatalf("downloadURLExpiry(%q) = %v/true, want false", tc.rawURL, expiry)
			}
		})
	}
}

// downloadCacheTTL 各分支：长有效期被 24h 封顶、按剩余寿命的 20% 扣安全余量、
// 剩余不足余量时只缓存一半、已过期只做短缓存、解析失败回落 cache_ttl。
func TestDownloadCacheTTL(t *testing.T) {
	now := time.Unix(1794000000, 0)

	cases := []struct {
		name     string
		cacheTTL int
		rawURL   string
		want     time.Duration
	}{
		{
			name:     "约 5 天有效期被 24h 封顶",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 5*24*time.Hour),
			want:     maxDownloadCacheTTL,
		},
		{
			name:     "约 39 小时有效期被 24h 封顶",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 39*time.Hour),
			want:     maxDownloadCacheTTL,
		},
		{
			name:     "剩余 3 小时按 20% 扣 36 分钟",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 3*time.Hour),
			want:     3*time.Hour - 36*time.Minute,
		},
		{
			name:     "剩余 30 分钟按 20% 扣 6 分钟",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 30*time.Minute),
			want:     24 * time.Minute,
		},
		{
			name:     "剩余 10 分钟（小文件档）按 20% 扣 2 分钟",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 10*time.Minute),
			want:     8 * time.Minute,
		},
		{
			name:     "剩余 90 秒按余量下限扣 30 秒",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 90*time.Second),
			want:     60 * time.Second,
		},
		{
			name:     "剩余 40 秒只扣下限后落到缓存下限",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 40*time.Second),
			want:     minDownloadCacheTTL,
		},
		{
			name:     "剩余 20 秒不足余量，只缓存一半",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 20*time.Second),
			want:     10 * time.Second,
		},
		{
			name:     "剩余 5 秒不会缓存超过剩余寿命",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, 5*time.Second),
			want:     5 * time.Second,
		},
		{
			name:     "已过期只做短缓存",
			cacheTTL: 1800,
			rawURL:   testCDNURLExpiringAt(now, -time.Minute),
			want:     shortDownloadCacheTTL,
		},
		{
			name:     "缺少 t 回落 cache_ttl",
			cacheTTL: 1800,
			rawURL:   "https://cdnfhnfile.115.com/abc123/movie.mkv?u=1&s=2",
			want:     1800 * time.Second,
		},
		{
			name:     "非法 t 回落 cache_ttl",
			cacheTTL: 1800,
			rawURL:   testCDNURL("abc"),
			want:     1800 * time.Second,
		},
		{
			name:     "cache_ttl 未配置时不低于下限",
			cacheTTL: 0,
			rawURL:   "https://cdnfhnfile.115.com/abc123/movie.mkv",
			want:     minDownloadCacheTTL,
		},
		{
			name:     "cache_ttl 为负时结果不为负",
			cacheTTL: -100,
			rawURL:   "https://cdnfhnfile.115.com/abc123/movie.mkv",
			want:     minDownloadCacheTTL,
		},
		{
			name:     "负 cache_ttl 叠加 30 分钟剩余仍按 t= 缓存",
			cacheTTL: -100,
			rawURL:   testCDNURLExpiringAt(now, 30*time.Minute),
			want:     24 * time.Minute,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &Redir302{CacheTTL: tc.cacheTTL, logger: zap.NewNop()}
			if got := r.downloadCacheTTL(tc.rawURL, now); got != tc.want {
				t.Fatalf("downloadCacheTTL(%q) = %v, want %v", tc.rawURL, got, tc.want)
			}
		})
	}
}

// 安全余量按剩余寿命的 20% 收取，并夹在 [30s, 1h] 区间内。
func TestDownloadURLSafetyMarginFor(t *testing.T) {
	cases := []struct {
		remaining time.Duration
		want      time.Duration
	}{
		{remaining: 5 * 24 * time.Hour, want: downloadURLSafetyMargin},
		{remaining: 2 * time.Hour, want: 24 * time.Minute},
		{remaining: 90 * time.Second, want: minDownloadURLSafetyMargin},
		{remaining: 10 * time.Second, want: minDownloadURLSafetyMargin},
		{remaining: 0, want: minDownloadURLSafetyMargin},
		{remaining: -time.Minute, want: minDownloadURLSafetyMargin},
	}
	for _, tc := range cases {
		if got := downloadURLSafetyMarginFor(tc.remaining); got != tc.want {
			t.Fatalf("downloadURLSafetyMarginFor(%v) = %v, want %v", tc.remaining, got, tc.want)
		}
	}
}

// 取链写缓存后条目 expiresAt 按 t= 计算（这里 5 天有效期被 24h 封顶）。
func TestFetchStoresCacheEntryWithURLExpiryTTL(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			cdnURL := testCDNURLExpiringAt(time.Unix(time.Now().Unix(), 0), 5*24*time.Hour)
			entry := newRedirectTestEntry("primary", cdnURL, &calls)
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}
			if tc.setup != nil {
				tc.setup(r)
			}

			result := tc.call(r, context.Background(), nil, false)
			if result.url != cdnURL {
				t.Fatalf("url = %q, want %q", result.url, cdnURL)
			}
			cached, ok := r.getDownloadCacheEntry(redirectTestCacheKey(tc.name))
			if !ok {
				t.Fatal("successful fetch should be cached")
			}
			remaining := time.Until(cached.expiresAt)
			if remaining < maxDownloadCacheTTL-time.Minute || remaining > maxDownloadCacheTTL+time.Minute {
				t.Fatalf("cache TTL = %v, want about %v", remaining, maxDownloadCacheTTL)
			}

			// lastIssuedURL 记录不短于缓存条目。
			record, ok := r.getLastIssuedDownloadURL(redirectTestCacheKey(tc.name), time.Now())
			if !ok {
				t.Fatal("last issued URL record should exist")
			}
			if record.expiresAt.Before(cached.expiresAt) {
				t.Fatalf("record expiresAt = %v, want not before cache entry %v", record.expiresAt, cached.expiresAt)
			}
		})
	}
}

// “刷新未变”的短 TTL 优先级更高，不能被 t= 算出的长 TTL 放大。
func TestUnchangedRefreshKeepsShortTTLWithURLExpiry(t *testing.T) {
	for _, tc := range redirectCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			cdnURL := testCDNURLExpiringAt(time.Unix(time.Now().Unix(), 0), 5*24*time.Hour)
			entry := newRedirectTestEntry("primary", cdnURL, &calls)
			r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}
			if tc.setup != nil {
				tc.setup(r)
			}

			if first := tc.call(r, context.Background(), nil, false); first.url != cdnURL {
				t.Fatalf("first url = %q, want %q", first.url, cdnURL)
			}
			// 缓存条目仍然有效时，强制刷新退化为「先发旧链 + 后台刷新」：
			// 起播路径立即拿到旧链接，不再同步等一次 115 取链。
			forced := tc.call(r, context.Background(), nil, true)
			if forced.url != cdnURL {
				t.Fatalf("forced url = %q, want cached %q (stale-while-revalidate)", forced.url, cdnURL)
			}
			// 后台刷新完成后，「刷新未变」的结果仍然只写短 TTL。
			waitForCondition(t, 2*time.Second, func() bool {
				cached, ok := r.getDownloadCacheEntry(redirectTestCacheKey(tc.name))
				return ok && time.Until(cached.expiresAt) <= time.Minute
			})
			if got := calls.Load(); got < 2 {
				t.Fatalf("driver calls = %d, want >= 2 (background refresh should run)", got)
			}
		})
	}
}

// 剩余寿命已经不足安全余量的直链只做短缓存（不超过剩余时间的一半）。
func TestCacheEntryTTLShrinksWhenURLNearExpiry(t *testing.T) {
	var calls atomic.Int32
	cdnURL := testCDNURLExpiringAt(time.Unix(time.Now().Unix(), 0), 20*time.Second)
	entry := newRedirectTestEntry("primary", cdnURL, &calls)
	r := &Redir302{CacheTTL: 1800, logger: zap.NewNop(), driverEntries: []*driverEntry{entry}}

	if _, url, _, _, _, _, _ := r.redirectBy115PickCode(context.Background(), sharedFetchPickCode, nil, sharedFetchUserAgent, false); url != cdnURL {
		t.Fatalf("url = %q, want %q", url, cdnURL)
	}
	cached, ok := r.getDownloadCacheEntry(pickCodeDownloadCacheKey(sharedFetchPickCode, sharedFetchUserAgent))
	if !ok {
		t.Fatal("successful fetch should be cached")
	}
	if remaining := time.Until(cached.expiresAt); remaining <= 0 || remaining > 60*time.Second {
		t.Fatalf("cache TTL = %v, want (0, 60s]", remaining)
	}
}

// instant 秒传的重定向缓存同样按 t= 计算，解析失败时回落 cache_ttl。
func TestInstantRedirectCacheTTLUsesURLExpiry(t *testing.T) {
	now := time.Unix(time.Now().Unix(), 0)
	r := &Redir302{CacheTTL: 1800, logger: zap.NewNop()}
	source := &models.File{Name: "movie.mkv", Size: 1, Sha1: "ABC"}

	cases := []struct {
		name      string
		url       string
		wantAbout time.Duration
	}{
		{name: "长有效期封顶 24h", url: testCDNURLExpiringAt(now, 5*24*time.Hour), wantAbout: maxDownloadCacheTTL},
		{name: "剩余 30 分钟按 20% 扣余量", url: testCDNURLExpiringAt(now, 30*time.Minute), wantAbout: 24 * time.Minute},
		{name: "无 t 回落 cache_ttl", url: "https://cdnfhnfile.115.com/abc123/movie.mkv", wantAbout: 1800 * time.Second},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := instantRedirectCacheKey("media/movie.mkv", source.Size, source.Sha1, "g1")
			r.storeInstantRedirectCache(key, "media/movie.mkv", source, "g1", "/Hexgate/media/movie.mkv", "pc-"+strconv.Itoa(i), &models.DownloadInfo{URL: tc.url})
			cached, ok := r.getInstantRedirectCache(key)
			if !ok {
				t.Fatal("instant redirect cache entry should exist")
			}
			remaining := time.Until(cached.expireAt)
			if remaining < tc.wantAbout-time.Minute || remaining > tc.wantAbout+time.Minute {
				t.Fatalf("instant cache TTL = %v, want about %v", remaining, tc.wantAbout)
			}
		})
	}
}

// lastIssuedURL 记录保留时长跟随 t=：不短于缓存条目，且始终覆盖 stale 窗口。
func TestLastIssuedURLRetentionFollowsURLExpiry(t *testing.T) {
	now := time.Unix(1794000000, 0)

	long := &Redir302{CacheTTL: 1800, logger: zap.NewNop()}
	long.recordLastIssuedDownloadURL("long", testCDNURLExpiringAt(now, 5*24*time.Hour), now, false)
	longRecord, ok := long.getLastIssuedDownloadURL("long", now)
	if !ok {
		t.Fatal("long TTL record should exist")
	}
	if !longRecord.expiresAt.Equal(now.Add(maxDownloadCacheTTL)) {
		t.Fatalf("record expiresAt = %v, want %v (t= 封顶)", longRecord.expiresAt, now.Add(maxDownloadCacheTTL))
	}

	// 剩余寿命很短时缓存只有 10s，记录保留仍要覆盖 stale 窗口，便于「刷新未变」标记生效。
	short := &Redir302{CacheTTL: 10, logger: zap.NewNop()}
	short.recordLastIssuedDownloadURL("short", testCDNURLExpiringAt(now, 20*time.Second), now, false)
	shortRecord, ok := short.getLastIssuedDownloadURL("short", now)
	if !ok {
		t.Fatal("short TTL record should exist")
	}
	if !shortRecord.expiresAt.Equal(now.Add(redirectRefreshStaleWindow)) {
		t.Fatalf("record expiresAt = %v, want %v (stale window)", shortRecord.expiresAt, now.Add(redirectRefreshStaleWindow))
	}
}
