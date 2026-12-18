package dualdriver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

func TestResolveConfiguredDriverSkipLoginCheck(t *testing.T) {
	var apiHits atomic.Int32
	openSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/fs/list":
			apiHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{"content": []map[string]any{}},
			})
		case "/api/fs/get":
			apiHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{"name": "/", "is_dir": true},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404})
		}
	}))
	defer openSrv.Close()

	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			QPS: 1,
			MainCookies: []gcfg.CookieEntry{
				{
					Name:    "main-115",
					Enabled: true,
					Cookie:  "UID=123456_A1_1710000000; CID=cid1; SEID=seid1; KID=kid1",
				},
			},
		},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "ol-resolve-skip-test",
					Name:     "ol-resolve-skip-test",
					Type:     "openlist",
					Category: "storage",
					Enabled:  true,
					BaseURL:  openSrv.URL,
					Token:    "tok",
				},
			},
		},
	}

	// 1. Default options perform LoginCheck on OpenList plugin.
	res, err := ResolveConfiguredDriver(cfg, "ol-resolve-skip-test", ResolveOptions{AllowDefault: true})
	if err != nil {
		t.Fatalf("ResolveConfiguredDriver default failed: %v", err)
	}
	if res.StorageType != "openlist" || apiHits.Load() == 0 {
		t.Fatalf("expected LoginCheck to probe OpenList, got type=%q hits=%d", res.StorageType, apiHits.Load())
	}
	hitsAfterDefault := apiHits.Load()

	// 2. SkipLoginCheck skips LoginCheck on non-115 plugin drivers.
	res, err = ResolveConfiguredDriver(cfg, "ol-resolve-skip-test", ResolveOptions{
		AllowDefault:   true,
		SkipLoginCheck: true,
	})
	if err != nil {
		t.Fatalf("ResolveConfiguredDriver with SkipLoginCheck failed: %v", err)
	}
	if res.StorageType != "openlist" || apiHits.Load() != hitsAfterDefault {
		t.Fatalf("SkipLoginCheck should not call LoginCheck on plugin, got hits=%d want=%d", apiHits.Load(), hitsAfterDefault)
	}

	// 3. SkipLoginCheck skips LoginCheck on 115 Cookie drivers (resolves lazily without RPC LoginCheck).
	res115, err := ResolveConfiguredDriver(cfg, "main-115", ResolveOptions{
		AllowDefault:   true,
		SkipLoginCheck: true,
	})
	if err != nil {
		t.Fatalf("ResolveConfiguredDriver 115 with SkipLoginCheck failed: %v", err)
	}
	if res115 == nil || res115.Driver == nil {
		t.Fatalf("expected non-nil 115 resolved driver")
	}
	if res115.StorageType != string(vfs.Kind115) || res115.Name != "main-115" {
		t.Fatalf("unexpected 115 resolved metadata: %+v", res115)
	}
}
