package dualdriver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

func TestLastDownloadDriverTypeIsCookieWhenOnlyCookieDriver(t *testing.T) {
	d := NewDualDriver(&driver115.Driver115{})
	if got := d.LastDownloadDriverType(); got != "cookie" {
		t.Fatalf("只有 cookie 驱动时应恒为 cookie, got %q", got)
	}
}

func TestLastDownloadDriverTypeConcurrentReads(t *testing.T) {
	d := NewDualDriver(&driver115.Driver115{})

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if got := d.LastDownloadDriverType(); got != "cookie" {
					t.Errorf("并发读取应恒为 cookie, got %q", got)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestLastDownloadDriverTypeWithoutDriver(t *testing.T) {
	d := NewDualDriver(nil)
	if got := d.LastDownloadDriverType(); got != "" {
		t.Fatalf("无驱动时应返回空字符串, got %q", got)
	}
	if _, err := d.DownloadInfoWithUA(context.Background(), "pick", "ua"); err == nil {
		t.Fatal("无 cookie 驱动时取链应返回错误")
	}
	if _, err := d.GetDownloadURLWithUA(context.Background(), "pick", "ua"); err == nil {
		t.Fatal("无 cookie 驱动时获取链接应返回错误")
	}
	if d.LastDownloadDriverType() != "" {
		t.Fatal("失败的取链不应改变驱动类型")
	}
}

func TestHasOpenIsAlwaysFalse(t *testing.T) {
	d := NewDualDriver(&driver115.Driver115{})
	if d.HasOpen() {
		t.Fatal("当前实现不支持 open 驱动")
	}
	if !d.HasCookie() {
		t.Fatal("应识别出 cookie 驱动")
	}
	if d.LastDownloadDriverType() != "cookie" {
		t.Fatal("取链来源应恒为 cookie")
	}
}

func TestVFSDriverDelegationThroughDualDriver(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/fs/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"content": []map[string]any{
						{"name": "Movie.mkv", "size": 4096, "is_dir": false},
					},
				},
			})
		case "/api/fs/get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"name":    "Movie.mkv",
					"size":    4096,
					"is_dir":  false,
					"raw_url": "https://cdn.example.com/Movie.mkv",
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "message": "not found"})
		}
	}))
	defer srv.Close()

	dd, err := NewStorageDualDriver(gcfg.StorageEntry{
		Name:    "quark-box",
		Type:    "openlist",
		Enabled: true,
		BaseURL: srv.URL,
		Token:   "tok-123",
	})
	if err != nil {
		t.Fatalf("NewStorageDualDriver failed: %v", err)
	}
	if dd.HasCookie() {
		t.Fatal("VFS storage driver should report HasCookie() == false")
	}
	if !dd.HasStorage() || dd.Kind() != vfs.KindOpenList {
		t.Fatalf("expected openlist storage, got kind=%q hasStorage=%v", dd.Kind(), dd.HasStorage())
	}
	if dd.LastDownloadDriverType() != "openlist" || dd.GetAccountName() != "quark-box" {
		t.Fatalf("unexpected metadata: type=%q name=%q", dd.LastDownloadDriverType(), dd.GetAccountName())
	}

	files, err := dd.ListFiles(context.Background(), "0")
	if err != nil {
		t.Fatalf("ListFiles error: %v", err)
	}
	if len(files) != 1 || files[0].Name != "Movie.mkv" || files[0].ID != "/Movie.mkv" {
		t.Fatalf("unexpected files: %+v", files)
	}

	dl, err := dd.DownloadInfoWithUA(context.Background(), "/Movie.mkv", "Emby/4.8")
	if err != nil {
		t.Fatalf("DownloadInfoWithUA error: %v", err)
	}
	if dl.URL != "https://cdn.example.com/Movie.mkv" {
		t.Fatalf("unexpected download URL: %q", dl.URL)
	}
}
