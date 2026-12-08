package plugins

import (
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestStaleWhileRevalidate(t *testing.T) {
	now := time.Unix(1794000000, 0)
	cases := []struct {
		name  string
		entry *downloadURLCacheEntry
		want  bool
	}{
		{
			name:  "无缓存条目",
			entry: nil,
			want:  false,
		},
		{
			name:  "缓存已过期",
			entry: &downloadURLCacheEntry{url: testCDNURLExpiringAt(now, 5*time.Hour), expiresAt: now.Add(-time.Second)},
			want:  false,
		},
		{
			name:  "剩余有效期充足",
			entry: &downloadURLCacheEntry{url: testCDNURLExpiringAt(now, 5*time.Hour), expiresAt: now.Add(time.Hour)},
			want:  true,
		},
		{
			name:  "直链剩余不足 60 秒",
			entry: &downloadURLCacheEntry{url: testCDNURLExpiringAt(now, 30*time.Second), expiresAt: now.Add(time.Hour)},
			want:  false,
		},
		{
			name:  "直链已过期（t 落在合理区间外）",
			entry: &downloadURLCacheEntry{url: "https://cdn.example.test/movie.mkv?t=1", expiresAt: now.Add(time.Hour)},
			want:  false,
		},
		{
			name:  "没有 t 参数时按缓存有效期判断",
			entry: &downloadURLCacheEntry{url: "https://cdn.example.test/movie.mkv", expiresAt: now.Add(time.Minute)},
			want:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := staleWhileRevalidate(tc.entry, now); got != tc.want {
				t.Fatalf("staleWhileRevalidate() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaimBackgroundRefreshThrottles(t *testing.T) {
	r := &Redir302{logger: zap.NewNop()}
	now := time.Now()
	if !r.claimBackgroundRefresh("k", now) {
		t.Fatal("first claim should succeed")
	}
	if r.claimBackgroundRefresh("k", now.Add(swrRefreshInterval-time.Second)) {
		t.Fatal("second claim within interval should be rejected")
	}
	if !r.claimBackgroundRefresh("k", now.Add(swrRefreshInterval+time.Second)) {
		t.Fatal("claim after interval should succeed")
	}
	if !r.claimBackgroundRefresh("other", now) {
		t.Fatal("claim for another key should succeed")
	}
}

func TestLookupFreshEmbySource(t *testing.T) {
	r := &Redir302{logger: zap.NewNop()}
	itemID := "333662"

	if got := r.lookupFreshEmbySource(itemID); got != "" {
		t.Fatalf("empty cache = %q, want empty", got)
	}
	r.rememberEmbySource(itemID, "video/tv/ep01.mkv")
	if got := r.lookupFreshEmbySource(itemID); got != "video/tv/ep01.mkv" {
		t.Fatalf("cached source = %q, want video/tv/ep01.mkv", got)
	}
	// 过期后不再命中，避免用户切版本后长期指向旧文件。
	r.embySourceCache.Store(itemID, &timedStringEntry{
		value:     "video/tv/old.mkv",
		expiresAt: time.Now().Add(-time.Second),
	})
	if got := r.lookupFreshEmbySource(itemID); got != "" {
		t.Fatalf("expired cache = %q, want empty", got)
	}
	// 空值不写入。
	r.rememberEmbySource(itemID, "")
	if got := r.lookupFreshEmbySource(itemID); got != "" {
		t.Fatalf("after empty remember = %q, want empty", got)
	}
}

func TestLogCDNRedirectAsyncNeverBlocks(t *testing.T) {
	// 队列满时必须直接丢弃，不能阻塞 302 响应。
	done := make(chan struct{})
	go func() {
		for i := 0; i < cap(cdnRedirectLogQueue)+16; i++ {
			logCDNRedirectAsync(cdnRedirectLogEntry{method: "GET", cdnURL: "https://cdn.example.test/a.mkv"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("logCDNRedirectAsync blocked when queue is full")
	}
}
