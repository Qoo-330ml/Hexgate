package dualdriver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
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

	dd, err := NewPluginInstanceDualDriver(gcfg.PluginInstance{
		Name:    "quark-box",
		Type:    "openlist",
		Enabled: true,
		BaseURL: srv.URL,
		Token:   "tok-123",
	})
	if err != nil {
		t.Fatalf("NewPluginInstanceDualDriver failed: %v", err)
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

type stubLongActionVFSDriver struct {
	stubVFSDriver
	lastActionID string
	lastParams   map[string]any
	usedLong     bool
	resp         *vfsplugin.ActionResponse
	err          error
}

func (s *stubLongActionVFSDriver) ExecuteAction(_ context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	s.lastActionID = actionID
	s.lastParams = params
	s.usedLong = false
	return s.resp, s.err
}

func (s *stubLongActionVFSDriver) ExecuteActionLong(_ context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	s.lastActionID = actionID
	s.lastParams = params
	s.usedLong = true
	return s.resp, s.err
}

func TestDualDriverListFlatFilesWithPaths(t *testing.T) {
	stub := &stubLongActionVFSDriver{
		stubVFSDriver: stubVFSDriver{kind: vfs.Kind115, name: "acc115"},
		resp: &vfsplugin.ActionResponse{
			OK: true,
			Data: map[string]any{
				"truncated": true,
				"entries": []vfsplugin.Entry{
					{
						ID:       "f1",
						ParentID: "cid_s1",
						Name:     "Show.S01E01.mkv",
						Path:     "video/Show/Season 01/Show.S01E01.mkv",
						Size:     2048,
						Hash:     "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
						Ref:      "pc_1",
					},
				},
			},
		},
	}
	d := NewVFSDriver(stub)
	files, truncated, err := d.ListFlatFilesWithPaths(
		vfs.WithBackgroundPriority(context.Background()),
		"cid_root",
		"/video/Show",
		500,
		[]string{".mkv", ".mp4"},
	)
	if err != nil {
		t.Fatalf("ListFlatFilesWithPaths error: %v", err)
	}
	if !stub.usedLong || stub.lastActionID != "list_flat_files" {
		t.Fatalf("expected ExecuteActionLong(list_flat_files), got usedLong=%v action=%q", stub.usedLong, stub.lastActionID)
	}
	if bg, _ := stub.lastParams["background"].(bool); !bg {
		t.Fatalf("expected background=true in params, got %+v", stub.lastParams)
	}
	if !truncated || len(files) != 1 || files[0].PickCode != "pc_1" || files[0].Sha1 != "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" {
		t.Fatalf("unexpected result: truncated=%v files=%+v", truncated, files)
	}
}

func TestDualDriverExportStrmDirTreeEntries(t *testing.T) {
	stub := &stubLongActionVFSDriver{
		stubVFSDriver: stubVFSDriver{kind: vfs.Kind115, name: "acc115"},
		resp: &vfsplugin.ActionResponse{
			OK: true,
			Data: map[string]any{
				"entries": []vfsplugin.Entry{
					{
						ID:       "f1",
						ParentID: "cid_root",
						Name:     "Movie.mkv",
						Path:     "video/Movie.mkv",
						Size:     1024,
						Ref:      "pc_movie",
					},
				},
			},
		},
	}
	d := NewVFSDriver(stub)
	files, err := d.ExportStrmDirTreeEntries(context.Background(), "cid_root", "/video", 5*time.Minute)
	if err != nil {
		t.Fatalf("ExportStrmDirTreeEntries error: %v", err)
	}
	if !stub.usedLong || stub.lastActionID != "export_strm_dir_tree" {
		t.Fatalf("expected ExecuteActionLong(export_strm_dir_tree), got usedLong=%v action=%q", stub.usedLong, stub.lastActionID)
	}
	if len(files) != 1 || files[0].PickCode != "pc_movie" {
		t.Fatalf("unexpected entries: %+v", files)
	}
}

func TestDualDriverListChangesGetDirByPathAndTypeFilter(t *testing.T) {
	// 1. ExportStrmDirTreeEntriesWithType passes file_type=4
	stub := &stubLongActionVFSDriver{
		stubVFSDriver: stubVFSDriver{kind: vfs.Kind115, name: "acc115"},
		resp: &vfsplugin.ActionResponse{
			OK:   true,
			Data: map[string]any{"entries": []vfsplugin.Entry{}},
		},
	}
	d := NewVFSDriver(stub)
	if _, err := d.ExportStrmDirTreeEntriesWithType(context.Background(), "cid_root", "/video", time.Minute, 4); err != nil {
		t.Fatalf("ExportStrmDirTreeEntriesWithType error: %v", err)
	}
	if ft, _ := stub.lastParams["file_type"].(int); ft != 4 {
		t.Fatalf("expected file_type=4, got %+v", stub.lastParams)
	}

	// 2. GetDirByPath calls get_dir_by_path action
	stub.resp = &vfsplugin.ActionResponse{
		OK: true,
		Data: map[string]any{
			"entry": vfsplugin.Entry{ID: "cid_movies", Name: "Movies", IsDir: true},
		},
	}
	dir, err := d.GetDirByPath(context.Background(), "/Movies")
	if err != nil || dir == nil || dir.ID != "cid_movies" {
		t.Fatalf("GetDirByPath unexpected result: dir=%+v err=%v", dir, err)
	}
	if stub.lastActionID != "get_dir_by_path" {
		t.Fatalf("expected action get_dir_by_path, got %q", stub.lastActionID)
	}

	// 3. ListChanges calls list_changes action and decodes ChangePage
	stub.resp = &vfsplugin.ActionResponse{
		OK: true,
		Data: map[string]any{
			"cursor":    "9001",
			"truncated": false,
			"changes": []vfs.Change{
				{
					EventID:  9001,
					Kind:     vfs.ChangeAdded,
					RemoteID: "f_new",
					ParentID: "cid_movies",
					Name:     "New.Movie.2026.mkv",
					PickCode: "pc_new",
					Sha1:     "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
				},
			},
		},
	}
	page, err := d.ListChanges(vfs.WithBackgroundPriority(context.Background()), "8000")
	if err != nil || page == nil {
		t.Fatalf("ListChanges error: %v", err)
	}
	if stub.lastActionID != "list_changes" {
		t.Fatalf("expected action list_changes, got %q", stub.lastActionID)
	}
	if page.Cursor != "9001" || len(page.Changes) != 1 || page.Changes[0].RemoteID != "f_new" {
		t.Fatalf("unexpected ChangePage: %+v", page)
	}
}

type stubCountingLongActionVFSDriver struct {
	stubLongActionVFSDriver
	actions []string
}

func (s *stubCountingLongActionVFSDriver) ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	s.actions = append(s.actions, actionID)
	return s.stubLongActionVFSDriver.ExecuteAction(ctx, actionID, params)
}

func (s *stubCountingLongActionVFSDriver) ExecuteActionLong(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	s.actions = append(s.actions, actionID)
	return s.stubLongActionVFSDriver.ExecuteActionLong(ctx, actionID, params)
}

func TestExportStrmDirTreeEntriesWithTypeAbortsFallbackOnRateLimit(t *testing.T) {
	stub := &stubCountingLongActionVFSDriver{
		stubLongActionVFSDriver: stubLongActionVFSDriver{
			stubVFSDriver: stubVFSDriver{kind: vfs.Kind115, name: "acc115"},
			err:           vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 限流冷却中"),
		},
	}
	d := NewVFSDriver(stub)
	_, err := d.ExportStrmDirTreeEntriesWithType(context.Background(), "cid_root", "/video", 30*time.Second, 4)
	if err == nil {
		t.Fatal("expected rate-limit error to propagate")
	}
	if len(stub.actions) != 1 || stub.actions[0] != "export_strm_dir_tree" {
		t.Fatalf("expected NO fallback export after rate limit, got actions=%v", stub.actions)
	}
}
