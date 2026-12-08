package plugins

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func storeRawDownloadEntry(r *Redir302, key string, expiresAt time.Time) {
	r.downloadCache.Store(key, &downloadURLCacheEntry{url: "http://x/" + key, expiresAt: expiresAt})
}

func downloadCacheLen(r *Redir302) int {
	n := 0
	r.downloadCache.Range(func(_, _ any) bool { n++; return true })
	return n
}

func TestMaybeCleanDownloadCacheThrottled(t *testing.T) {
	r := newCacheInvalidationTestRedir()
	now := time.Now()
	r.cleanDownloadCache(now) // 记录清理时间
	storeRawDownloadEntry(r, "expired", now.Add(-time.Minute))
	r.maybeCleanDownloadCache(now.Add(time.Second))
	if _, ok := r.downloadCache.Load("expired"); !ok {
		t.Fatal("间隔内不应触发完整清理")
	}
	r.maybeCleanDownloadCache(now.Add(downloadCacheCleanInterval + time.Second))
	if _, ok := r.downloadCache.Load("expired"); ok {
		t.Fatal("超过间隔后应清掉过期条目")
	}
}

func TestMaybeCleanDownloadCacheWriteBurstTriggers(t *testing.T) {
	r := newCacheInvalidationTestRedir()
	now := time.Now()
	r.cleanDownloadCache(now)
	storeRawDownloadEntry(r, "expired", now.Add(-time.Minute))
	for i := 0; i < downloadCacheCleanWriteBurst; i++ {
		r.maybeCleanDownloadCache(now)
	}
	if _, ok := r.downloadCache.Load("expired"); ok {
		t.Fatal("写入次数达到阈值应触发清理")
	}
}

func TestCleanDownloadCacheEvictsEarliestExpiry(t *testing.T) {
	r := newCacheInvalidationTestRedir()
	now := time.Now()
	total := maxDownloadCacheEntries + 10
	for i := 0; i < total; i++ {
		storeRawDownloadEntry(r, fmt.Sprintf("k%05d", i), now.Add(time.Hour+time.Duration(i)*time.Second))
	}
	r.cleanDownloadCache(now)
	if got := downloadCacheLen(r); got != maxDownloadCacheEntries {
		t.Fatalf("条目数 = %d, 期望 %d", got, maxDownloadCacheEntries)
	}
	for i := 0; i < 10; i++ {
		if _, ok := r.downloadCache.Load(fmt.Sprintf("k%05d", i)); ok {
			t.Fatalf("最早过期的 k%05d 应被淘汰", i)
		}
	}
	if _, ok := r.downloadCache.Load(fmt.Sprintf("k%05d", total-1)); !ok {
		t.Fatal("最晚过期的条目应保留")
	}
}

func TestMaybeCleanDownloadCacheConcurrent(t *testing.T) {
	r := newCacheInvalidationTestRedir()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				r.storeDownloadCacheEntry(fmt.Sprintf("g%d-%d", g, i), &downloadURLCacheEntry{
					url: "http://x", expiresAt: time.Now().Add(time.Hour),
				})
			}
		}(g)
	}
	wg.Wait()
}
