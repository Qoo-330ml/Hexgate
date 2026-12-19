package iplocation

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func setupIPLocationTestStore(t testing.TB) (*database.Store, *atomic.Int64) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&database.IPLocationCache{}); err != nil {
		t.Fatal(err)
	}
	var queries atomic.Int64
	if err := db.Callback().Query().Before("gorm:query").Register("wave4_count_ip_queries", func(tx *gorm.DB) {
		queries.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	st := &database.Store{
		DB:               db,
		IPLocationCaches: database.NewIPLocationCacheStore(),
	}
	return st, &queries
}

func TestLookupMemoryCacheSkipsDBOnHit(t *testing.T) {
	t.Setenv("HEXGATE_CLOUD_URL", "")
	st, queries := setupIPLocationTestStore(t)

	now := time.Now()
	if err := st.SaveIPLocationCache(&database.IPLocationCache{
		IP:         "203.0.113.42",
		Provider:   "hiofd",
		Location:   "中国 上海",
		ISP:        "电信",
		Formatted:  "中国 上海 电信",
		UploadedAt: &now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	svc := NewService(gcfg.IPLocationConfig{
		CacheTTLSeconds: 3600,
		TimeoutSeconds:  5,
	}, st)

	queries.Store(0)

	// 首次查询：内存未命中，回源 SQLite 并回填内存缓存。
	info := svc.Lookup(context.Background(), "203.0.113.42")
	if info.Formatted != "中国 上海 电信" {
		t.Fatalf("first lookup formatted = %q, want %q", info.Formatted, "中国 上海 电信")
	}
	firstQueries := queries.Load()
	if firstQueries == 0 {
		t.Fatal("expected initial DB lookup query on cold memory cache")
	}

	// 后续 20 次热查询必须直接命中内存缓存，0 次 SQLite 查询。
	for i := 0; i < 20; i++ {
		got := svc.Lookup(context.Background(), "203.0.113.42")
		if got.Formatted != "中国 上海 电信" {
			t.Fatalf("cached lookup #%d formatted = %q", i, got.Formatted)
		}
	}
	if gotQueries := queries.Load(); gotQueries != firstQueries {
		t.Fatalf("expected 0 extra DB queries on warm memory cache, got +%d (before=%d, after=%d)",
			gotQueries-firstQueries, firstQueries, gotQueries)
	}
}

func TestMemoryCacheBoundedEviction(t *testing.T) {
	svc := NewService(gcfg.IPLocationConfig{CacheTTLSeconds: 3600})
	total := maxMemoryCacheEntries + 512
	for i := 0; i < total; i++ {
		ip := fmt.Sprintf("198.51.%d.%d", i/256, i%256)
		svc.setCache(ip, Info{IP: ip, Provider: "test", Formatted: "test"})
	}
	svc.mu.RLock()
	size := len(svc.cache)
	svc.mu.RUnlock()
	if size > maxMemoryCacheEntries {
		t.Fatalf("memory cache size = %d, exceeds bound %d", size, maxMemoryCacheEntries)
	}
}

func TestLookupAndUpdateConfigConcurrentRace(t *testing.T) {
	t.Setenv("HEXGATE_CLOUD_URL", "")
	svc := NewService(gcfg.IPLocationConfig{CacheTTLSeconds: 3600, TimeoutSeconds: 5})
	svc.setCache("203.0.113.8", Info{IP: "203.0.113.8", Provider: "test", Formatted: "测试地区"})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = svc.Lookup(context.Background(), "127.0.0.1")
				_, _ = svc.cached("203.0.113.8")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 40; j++ {
			svc.UpdateConfig(gcfg.IPLocationConfig{
				CacheTTLSeconds: 1800 + j,
				TimeoutSeconds:  5 + j%3,
			})
			svc.setCache("203.0.113.8", Info{IP: "203.0.113.8", Provider: "test", Formatted: "测试地区"})
		}
	}()
	wg.Wait()
}

func BenchmarkIPLocationLookup_MemoryHit(b *testing.B) {
	b.Setenv("HEXGATE_CLOUD_URL", "")
	st, _ := setupIPLocationTestStore(b)
	now := time.Now()
	if err := st.SaveIPLocationCache(&database.IPLocationCache{
		IP:         "203.0.113.99",
		Provider:   "hiofd",
		Location:   "中国 北京",
		ISP:        "联通",
		Formatted:  "中国 北京 联通",
		UploadedAt: &now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}); err != nil {
		b.Fatal(err)
	}
	svc := NewService(gcfg.IPLocationConfig{CacheTTLSeconds: 3600}, st)
	ctx := context.Background()
	_ = svc.Lookup(ctx, "203.0.113.99") // warm memory cache

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		info := svc.Lookup(ctx, "203.0.113.99")
		if info.Formatted == "" {
			b.Fatal("empty formatted location")
		}
	}
}
