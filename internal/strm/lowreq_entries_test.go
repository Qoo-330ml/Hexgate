package strm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type lowReqStrmDriver struct {
	byPath         map[string]*vfs.File
	getByPathCalls []string
	listCalls      int
	nextErr        error
}

func (d *lowReqStrmDriver) GetFileByPath(_ context.Context, path string) (*vfs.File, error) {
	d.getByPathCalls = append(d.getByPathCalls, path)
	if d.nextErr != nil {
		return nil, d.nextErr
	}
	if f, ok := d.byPath[cleanRemotePath(path)]; ok {
		cp := *f
		return &cp, nil
	}
	return nil, fmt.Errorf("not found: %s", path)
}

func (d *lowReqStrmDriver) ListFiles(_ context.Context, _ string) ([]vfs.File, error) {
	d.listCalls++
	if d.nextErr != nil {
		return nil, d.nextErr
	}
	return nil, nil
}

func (d *lowReqStrmDriver) ListFilesAll(_ context.Context, _ string) ([]vfs.File, error) {
	return nil, nil
}

func (d *lowReqStrmDriver) GetDownloadURL(_ context.Context, _ string, _ string) (string, error) {
	return "", nil
}

func (d *lowReqStrmDriver) Download(_ context.Context, _ string, _ string) error {
	return nil
}

func TestGenerateForEntriesSkipsPickCodeLookupWhenStrmAlreadyExists(t *testing.T) {
	outDir := t.TempDir()
	existingStrm := filepath.Join(outDir, "Show", "E01.strm")
	if err := os.MkdirAll(filepath.Dir(existingStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingStrm, []byte("http://127.0.0.1:2083/strm/api/302?pickcode=oldpc&path=%2Fvideo%2FShow%2FE01.mkv"), 0o644); err != nil {
		t.Fatal(err)
	}

	drv := &lowReqStrmDriver{
		byPath: map[string]*vfs.File{
			"video/Show/E02.mkv": {ID: "2", Name: "E02.mkv", PickCode: "pc02"},
		},
	}
	task := TaskConfig{
		Name:       "tv",
		Path:       "/video",
		Mode:       "skip",
		StrmFormat: "pickcode",
	}
	cfg := GenConfig{
		RedirectHost: "http://127.0.0.1:2083",
		MediaExtMap:  map[string]bool{".mkv": true},
	}
	entries := []MediaEntry{
		{Path: "/video/Show/E01.mkv"},
		{Path: "/video/Show/E02.mkv"},
	}

	stats, err := GenerateForEntries(context.Background(), drv, "/video", outDir, entries, task, cfg, func(string, ...interface{}) {})
	if err != nil {
		t.Fatalf("GenerateForEntries failed: %v", err)
	}
	if stats.Created != 1 || stats.Skipped != 1 {
		t.Fatalf("expected created=1 skipped=1, got created=%d skipped=%d", stats.Created, stats.Skipped)
	}
	if len(drv.getByPathCalls) != 1 || cleanRemotePath(drv.getByPathCalls[0]) != "video/Show/E02.mkv" {
		t.Fatalf("expected GetFileByPath only for missing E02.mkv, got %v", drv.getByPathCalls)
	}

	// Second run: both .strm files now exist -> 0 remote API calls!
	drv.getByPathCalls = nil
	drv.listCalls = 0
	stats2, err := GenerateForEntries(context.Background(), drv, "/video", outDir, entries, task, cfg, func(string, ...interface{}) {})
	if err != nil {
		t.Fatalf("second GenerateForEntries failed: %v", err)
	}
	if stats2.Skipped != 2 || stats2.Created != 0 {
		t.Fatalf("expected skipped=2 created=0, got skipped=%d created=%d", stats2.Skipped, stats2.Created)
	}
	if len(drv.getByPathCalls) != 0 || drv.listCalls != 0 {
		t.Fatalf("expected 0 remote API calls when all .strm exist, got getByPath=%v listCalls=%d", drv.getByPathCalls, drv.listCalls)
	}
}

func TestGenerateForEntriesAbortsOnRateLimitError(t *testing.T) {
	outDir := t.TempDir()
	drv := &lowReqStrmDriver{
		nextErr: vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 每日请求预算已耗尽"),
	}
	task := TaskConfig{
		Name:       "tv",
		Path:       "/video",
		Mode:       "skip",
		StrmFormat: "pickcode",
	}
	cfg := GenConfig{
		RedirectHost: "http://127.0.0.1:2083",
		MediaExtMap:  map[string]bool{".mkv": true},
	}
	entries := []MediaEntry{
		{Path: "/video/Show1/E01.mkv"},
		{Path: "/video/Show2/E02.mkv"},
		{Path: "/video/Show3/E03.mkv"},
		{Path: "/video/Show4/E04.mkv"},
	}

	stats, err := GenerateForEntries(context.Background(), drv, "/video", outDir, entries, task, cfg, func(string, ...interface{}) {})
	if err == nil {
		t.Fatalf("expected error reporting 1 failed entry on rate-limit abort")
	}
	if len(drv.getByPathCalls) != 1 {
		t.Fatalf("expected early abort after 1st rate-limited call, got %d calls: %v", len(drv.getByPathCalls), drv.getByPathCalls)
	}
	if stats.Failed != 1 {
		t.Fatalf("expected failed=1, got %d", stats.Failed)
	}
}
