package dualdriver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type stubVFSDriver struct {
	kind       vfs.Kind
	name       string
	driverType string
}

func (s *stubVFSDriver) Kind() vfs.Kind                                    { return s.kind }
func (s *stubVFSDriver) AccountName() string                               { return s.name }
func (s *stubVFSDriver) LoginCheck(context.Context) error                  { return nil }
func (s *stubVFSDriver) List(context.Context, string) ([]vfs.Entry, error) { return nil, nil }
func (s *stubVFSDriver) StatByPath(context.Context, string) (*vfs.Entry, error) {
	return nil, nil
}
func (s *stubVFSDriver) StatByID(context.Context, string) (*vfs.Entry, error) { return nil, nil }
func (s *stubVFSDriver) MakeDir(context.Context, string, string) (*vfs.Entry, error) {
	return nil, nil
}
func (s *stubVFSDriver) Move(context.Context, string, ...string) error { return nil }
func (s *stubVFSDriver) Copy(context.Context, string, ...string) error { return nil }
func (s *stubVFSDriver) Rename(context.Context, string, string) error  { return nil }
func (s *stubVFSDriver) Delete(context.Context, ...string) error       { return nil }
func (s *stubVFSDriver) ResolveStream(context.Context, string, string) (*vfs.StreamResolution, error) {
	return nil, nil
}
func (s *stubVFSDriver) LastDownloadDriverType() string { return s.driverType }

func TestLastDownloadDriverTypeForKind115Plugin(t *testing.T) {
	d := NewVFSDriver(&stubVFSDriver{kind: vfs.Kind115, name: "acc", driverType: "115"})
	if got := d.LastDownloadDriverType(); got != "115" {
		t.Fatalf("115 插件驱动类型应为 115, got %q", got)
	}
	if !d.HasCookie() || !d.SupportsRapidUpload() {
		t.Fatalf("Kind115 插件应启用 115 能力")
	}
}

func TestLastDownloadDriverTypeConcurrentReads(t *testing.T) {
	d := NewVFSDriver(&stubVFSDriver{kind: vfs.Kind115, name: "acc"})

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if got := d.LastDownloadDriverType(); got != "115" {
					t.Errorf("并发读取应恒为 115, got %q", got)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestLastDownloadDriverTypeWithoutDriver(t *testing.T) {
	d := NewVFSDriver(nil)
	if got := d.LastDownloadDriverType(); got != "" {
		t.Fatalf("无驱动时应返回空字符串, got %q", got)
	}
	if _, err := d.DownloadInfoWithUA(context.Background(), "pick", "ua"); err == nil {
		t.Fatal("无驱动时取链应返回错误")
	}
	if _, err := d.GetDownloadURLWithUA(context.Background(), "pick", "ua"); err == nil {
		t.Fatal("无驱动时获取链接应返回错误")
	}
	if d.LastDownloadDriverType() != "" {
		t.Fatal("失败的取链不应改变驱动类型")
	}
}

func TestHasOpenIsAlwaysFalse(t *testing.T) {
	d := NewVFSDriver(&stubVFSDriver{kind: vfs.Kind115})
	if d.HasOpen() {
		t.Fatal("当前实现已统一插件化")
	}
	if !d.HasCookie() {
		t.Fatal("Kind115 应报告 115 插件能力")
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
