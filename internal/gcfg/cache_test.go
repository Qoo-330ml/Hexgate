package gcfg

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func buildRealisticTestConfig() *Config {
	preheat := true
	cfg := &Config{}
	cfg.Emby.URL = "http://emby.local:8096"
	cfg.Emby.APIKey = "emby-secret-key"
	cfg.Emby.PlaybackPreheatEnabled = &preheat
	cfg.Emby.EventNotifyEvents = []string{"playback.start", "playback.stop", "library.new"}
	cfg.System.TrustedProxies = []string{"127.0.0.1/32", "10.0.0.0/8", "192.168.0.0/16"}
	cfg.HexPool.ExcludeDirs = []string{"Sample", "Extras", "BDMV"}
	cfg.Subscription.DefaultDeliveryOrder = []string{"115_share", "pt", "cloud_offline"}
	for i := 0; i < 6; i++ {
		cfg.Cookies.MainCookies = append(cfg.Cookies.MainCookies, CookieEntry{
			Name:    fmt.Sprintf("main-%d", i),
			Enabled: true,
			Cookie:  fmt.Sprintf("UID=%d_A1_1700000000; CID=cid_%d; SEID=seid_%d", 10000+i, i, i),
			BoundEmbyUsers: []BoundEmbyUser{
				{ID: fmt.Sprintf("u-%d", i), Name: fmt.Sprintf("user-%d", i)},
			},
		})
	}
	return cfg
}

func TestLoadCacheIsolationAndInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Cleanup(func() { InvalidateCache(path) })

	orig := buildRealisticTestConfig()
	if err := Save(path, orig); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	first, err := Load(path)
	if err != nil {
		t.Fatalf("first Load failed: %v", err)
	}
	// 修改返回对象中的标量、切片元素、嵌套切片和指针，验证不会污染缓存快照。
	first.Emby.URL = "http://mutated.example"
	first.Cookies.MainCookies[0].Name = "mutated-cookie"
	first.Cookies.MainCookies[0].BoundEmbyUsers[0].Name = "mutated-user"
	first.System.TrustedProxies[0] = "0.0.0.0/0"
	if first.Emby.PlaybackPreheatEnabled != nil {
		*first.Emby.PlaybackPreheatEnabled = !*first.Emby.PlaybackPreheatEnabled
	}

	second, err := Load(path)
	if err != nil {
		t.Fatalf("second Load failed: %v", err)
	}
	if second.Emby.URL != "http://emby.local:8096" {
		t.Fatalf("cache polluted: Emby.URL = %q", second.Emby.URL)
	}
	if second.Cookies.MainCookies[0].Name != "main-0" {
		t.Fatalf("cache polluted: MainCookies[0].Name = %q", second.Cookies.MainCookies[0].Name)
	}
	if second.Cookies.MainCookies[0].BoundEmbyUsers[0].Name != "user-0" {
		t.Fatalf("cache polluted: BoundEmbyUsers[0].Name = %q", second.Cookies.MainCookies[0].BoundEmbyUsers[0].Name)
	}
	if second.System.TrustedProxies[0] != "127.0.0.1/32" {
		t.Fatalf("cache polluted: TrustedProxies[0] = %q", second.System.TrustedProxies[0])
	}

	// 通过 Update 修改后应立即失效缓存并读到新值。
	if err := Update(path, func(c *Config) error {
		c.Emby.URL = "http://updated.local:8096"
		return nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	third, err := Load(path)
	if err != nil {
		t.Fatalf("third Load failed: %v", err)
	}
	if third.Emby.URL != "http://updated.local:8096" {
		t.Fatalf("expected updated Emby.URL, got %q", third.Emby.URL)
	}

	// 外部进程直接改写文件（改变内容长度/mtime/inode）后，Load 必须自动识别失效。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tmpExternal := path + ".ext"
	replaced := []byte(string(raw) + "\n# external modification marker\n")
	if err := os.WriteFile(tmpExternal, replaced, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpExternal, path); err != nil {
		t.Fatal(err)
	}
	fourth, err := Load(path)
	if err != nil {
		t.Fatalf("fourth Load after external rename failed: %v", err)
	}
	if fourth.Emby.URL != "http://updated.local:8096" {
		t.Fatalf("unexpected Emby.URL after external rename: %q", fourth.Emby.URL)
	}
}

func TestLoadCacheConcurrentRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Cleanup(func() { InvalidateCache(path) })

	if err := Save(path, buildRealisticTestConfig()); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				cfg, err := Load(path)
				if err != nil {
					t.Errorf("worker %d load failed: %v", id, err)
					return
				}
				// 并发写本地副本，确认无共享切片/指针竞态。
				if len(cfg.Cookies.MainCookies) > 0 {
					cfg.Cookies.MainCookies[0].Name = fmt.Sprintf("local-%d-%d", id, j)
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 10; j++ {
			err := Update(path, func(c *Config) error {
				c.Emby.DetailPreheatDelayMs = 100 + j
				return nil
			})
			if err != nil {
				t.Errorf("Update failed: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestLoadReadOnlyZeroCopyAndInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Cleanup(func() { InvalidateCache(path) })

	if err := Save(path, buildRealisticTestConfig()); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	first, err := LoadReadOnly(path)
	if err != nil {
		t.Fatalf("first LoadReadOnly failed: %v", err)
	}
	second, err := LoadReadOnly(path)
	if err != nil {
		t.Fatalf("second LoadReadOnly failed: %v", err)
	}
	if first != second {
		t.Fatalf("expected LoadReadOnly to return shared cached snapshot pointer")
	}

	// Update 会立即失效缓存，不受 stat 节流窗口限制。
	if err := Update(path, func(c *Config) error {
		c.Emby.URL = "http://readonly-updated.local:8096"
		return nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	third, err := LoadReadOnly(path)
	if err != nil {
		t.Fatalf("third LoadReadOnly failed: %v", err)
	}
	if third.Emby.URL != "http://readonly-updated.local:8096" {
		t.Fatalf("expected updated Emby.URL, got %q", third.Emby.URL)
	}
}

func BenchmarkLoad_Cached(b *testing.B) {
	path := filepath.Join(b.TempDir(), "config.yaml")
	b.Cleanup(func() { InvalidateCache(path) })
	if err := Save(path, buildRealisticTestConfig()); err != nil {
		b.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg, err := Load(path)
		if err != nil || cfg == nil {
			b.Fatalf("Load failed: %v", err)
		}
	}
}

func BenchmarkLoad_Uncached(b *testing.B) {
	path := filepath.Join(b.TempDir(), "config.yaml")
	b.Cleanup(func() { InvalidateCache(path) })
	if err := Save(path, buildRealisticTestConfig()); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg, err := loadUncached(path)
		if err != nil || cfg == nil {
			b.Fatalf("loadUncached failed: %v", err)
		}
	}
}
