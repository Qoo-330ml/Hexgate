package strm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type fakeIncrementalStrmDriver struct {
	dirByPathCalls int
	typedCalls     int
	lastFileType   int
	changesCalls   int
	nextPage       *vfs.ChangePage
	nextErr        error
	treeFiles      []vfs.File
}

func (f *fakeIncrementalStrmDriver) GetFileByPath(_ context.Context, _ string) (*vfs.File, error) {
	return &vfs.File{ID: "cid_root", Name: "video", IsDirFlag: 1}, nil
}

func (f *fakeIncrementalStrmDriver) GetDirByPath(_ context.Context, _ string) (*vfs.File, error) {
	f.dirByPathCalls++
	return &vfs.File{ID: "cid_root", Name: "video", IsDirFlag: 1}, nil
}

func (f *fakeIncrementalStrmDriver) ListFiles(_ context.Context, _ string) ([]vfs.File, error) {
	return nil, nil
}

func (f *fakeIncrementalStrmDriver) ExportStrmDirTreeEntriesWithType(_ context.Context, _, _ string, _ time.Duration, fileType int) ([]vfs.File, error) {
	f.typedCalls++
	f.lastFileType = fileType
	return f.treeFiles, nil
}

func (f *fakeIncrementalStrmDriver) ListChanges(_ context.Context, cursor string) (*vfs.ChangePage, error) {
	f.changesCalls++
	if cursor == "" {
		return &vfs.ChangePage{Cursor: "500"}, nil
	}
	if f.nextErr != nil {
		return nil, f.nextErr
	}
	return f.nextPage, nil
}

func TestStrm115FileTypeFilter(t *testing.T) {
	pureVideo := GenConfig{MediaExtMap: map[string]bool{".mkv": true, ".mp4": true}}
	if got := strm115FileTypeFilter(TaskConfig{DownloadMetadata: false}, pureVideo); got != 4 {
		t.Fatalf("expected type=4 for pure video without metadata, got %d", got)
	}
	if got := strm115FileTypeFilter(TaskConfig{DownloadMetadata: true}, pureVideo); got != 0 {
		t.Fatalf("expected type=0 when DownloadMetadata is true, got %d", got)
	}
	withISO := GenConfig{MediaExtMap: map[string]bool{".mkv": true, ".iso": true}}
	if got := strm115FileTypeFilter(TaskConfig{DownloadMetadata: false}, withISO); got != 0 {
		t.Fatalf("expected type=0 when .iso is included, got %d", got)
	}
}

func TestStrmIncrementalTrackerLifecycle(t *testing.T) {
	outDir := t.TempDir()
	drv := &fakeIncrementalStrmDriver{
		treeFiles: []vfs.File{
			{ID: "cid_s1", CID: "cid_root", Name: "Show", Path: "video/Show", IsDirFlag: 1},
			{ID: "f1", CID: "cid_s1", Name: "Show.S01E01.mkv", Path: "video/Show/Show.S01E01.mkv", PickCode: "pc_e1"},
		},
	}

	task := TaskConfig{
		Name:       "TV",
		Path:       "/video",
		Mode:       "skip",
		StrmFormat: "pickcode",
	}
	cfg := GenConfig{
		RedirectHost: "http://127.0.0.1:2083",
		MediaExtMap:  map[string]bool{".mkv": true, ".mp4": true},
	}
	noopLog := func(string, ...interface{}) {}

	// 1. Full scan uses GetDirByPath + ExportStrmDirTreeEntriesWithType(type=4) and populates DirMap/FileMap.
	startCursor := CaptureStartCursor(context.Background(), drv)
	stats, err := GenerateForPath(context.Background(), drv, "/video", outDir, task, cfg, noopLog)
	if err != nil {
		t.Fatalf("GenerateForPath failed: %v", err)
	}
	if drv.dirByPathCalls != 1 || drv.typedCalls != 1 || drv.lastFileType != 4 {
		t.Fatalf("expected GetDirByPath=1 typedCalls=1 fileType=4, got dir=%d typed=%d ft=%d", drv.dirByPathCalls, drv.typedCalls, drv.lastFileType)
	}
	if stats.Created != 1 || stats.RootCID != "cid_root" || stats.DirMap["cid_s1"] != "video/Show" || stats.FileMap["f1"] != "video/Show/Show.S01E01.mkv" {
		t.Fatalf("unexpected baseline stats: %+v", stats)
	}

	tracker := NewIncrementalTracker(24 * time.Hour)
	tracker.RecordFullSyncBaseline("115-main", "/video", outDir, startCursor, stats)

	// 2. No changes -> 1 ListChanges call, 0 full scans.
	drv.nextPage = &vfs.ChangePage{Cursor: "500"}
	inc1, handled, err := tracker.TryIncrementalSync(context.Background(), drv, "115-main", "/video", outDir, true, task, cfg, noopLog)
	if err != nil || !handled || !inc1.Incremental || inc1.Created != 0 {
		t.Fatalf("expected handled noop incremental sync, got stats=%+v handled=%v err=%v", inc1, handled, err)
	}
	if drv.typedCalls != 1 {
		t.Fatalf("expected 0 extra full scans, got %d", drv.typedCalls)
	}

	// 3. New season subdir + new episode added -> writes new .strm with 0 extra scans.
	drv.nextPage = &vfs.ChangePage{
		Cursor: "510",
		Changes: []vfs.Change{
			{EventID: 508, Kind: vfs.ChangeDirCreated, RemoteID: "cid_s2", ParentID: "cid_s1", Name: "Season 02", IsDir: true},
			{EventID: 510, Kind: vfs.ChangeAdded, RemoteID: "f2", ParentID: "cid_s2", Name: "Show.S02E01.mkv", PickCode: "pc_e2"},
		},
	}
	inc2, handled, err := tracker.TryIncrementalSync(context.Background(), drv, "115-main", "/video", outDir, true, task, cfg, noopLog)
	if err != nil || !handled || inc2.Created != 1 {
		t.Fatalf("expected incremental create=1, got stats=%+v handled=%v err=%v", inc2, handled, err)
	}
	ep2Strm := filepath.Join(outDir, "Show", "Season 02", "Show.S02E01.strm")
	body, rerr := os.ReadFile(ep2Strm)
	if rerr != nil || !strings.Contains(string(body), "pickcode=pc_e2") {
		t.Fatalf("expected new .strm written with pickcode=pc_e2, got body=%q err=%v", string(body), rerr)
	}

	// 4. Episode 1 removed -> deletes old .strm incrementally.
	drv.nextPage = &vfs.ChangePage{
		Cursor: "520",
		Changes: []vfs.Change{
			{EventID: 520, Kind: vfs.ChangeRemoved, RemoteID: "f1", ParentID: "cid_s1", Name: "Show.S01E01.mkv"},
		},
	}
	inc3, handled, err := tracker.TryIncrementalSync(context.Background(), drv, "115-main", "/video", outDir, true, task, cfg, noopLog)
	if err != nil || !handled || inc3.RemovedStrm != 1 {
		t.Fatalf("expected incremental RemovedStrm=1, got stats=%+v handled=%v err=%v", inc3, handled, err)
	}
	ep1Strm := filepath.Join(outDir, "Show", "Show.S01E01.strm")
	if _, statErr := os.Stat(ep1Strm); !os.IsNotExist(statErr) {
		t.Fatalf("expected deleted episode .strm to be removed, statErr=%v", statErr)
	}

	// 5. Subdirectory rename -> returns handled=false to trigger safe full rescan.
	drv.nextPage = &vfs.ChangePage{
		Cursor: "530",
		Changes: []vfs.Change{
			{EventID: 530, Kind: vfs.ChangeRenamed, RemoteID: "cid_s1", ParentID: "cid_root", Name: "Show Renamed", IsDir: true},
		},
	}
	_, handled, err = tracker.TryIncrementalSync(context.Background(), drv, "115-main", "/video", outDir, true, task, cfg, noopLog)
	if err != nil || handled {
		t.Fatalf("expected handled=false fallback on dir rename, got handled=%v err=%v", handled, err)
	}
}

func TestStrmIncrementalRateLimitAndNonMediaDeleteDoNotFallback(t *testing.T) {
	outDir := t.TempDir()
	drv := &fakeIncrementalStrmDriver{
		treeFiles: []vfs.File{
			{ID: "cid_s1", CID: "cid_root", Name: "Show", Path: "video/Show", IsDirFlag: 1},
			{ID: "f1", CID: "cid_s1", Name: "Show.S01E01.mkv", Path: "video/Show/Show.S01E01.mkv", PickCode: "pc_e1"},
		},
	}
	task := TaskConfig{Name: "TV", Path: "/video", Mode: "skip", StrmFormat: "pickcode"}
	cfg := GenConfig{RedirectHost: "http://127.0.0.1:2083", MediaExtMap: map[string]bool{".mkv": true, ".mp4": true}}
	noopLog := func(string, ...interface{}) {}

	startCursor := CaptureStartCursor(context.Background(), drv)
	stats, err := GenerateForPath(context.Background(), drv, "/video", outDir, task, cfg, noopLog)
	if err != nil {
		t.Fatalf("GenerateForPath failed: %v", err)
	}
	tracker := NewIncrementalTracker(24 * time.Hour)
	tracker.RecordFullSyncBaseline("115-main", "/video", outDir, startCursor, stats)

	// 1. Rate-limit / cooldown error on ListChanges must return handled=true + err (NO full-scan fallback).
	drv.nextErr = vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 限流冷却中")
	_, handled, err := tracker.TryIncrementalSync(context.Background(), drv, "115-main", "/video", outDir, true, task, cfg, noopLog)
	if !handled || err == nil {
		t.Fatalf("expected handled=true with rate-limit error to prevent full-scan fallback, got handled=%v err=%v", handled, err)
	}
	drv.nextErr = nil

	// 2. Deleting an unindexed non-media file (.nfo / .jpg / .srt) inside a tracked dir must stay incremental.
	drv.nextPage = &vfs.ChangePage{
		Cursor: "525",
		Changes: []vfs.Change{
			{EventID: 525, Kind: vfs.ChangeRemoved, RemoteID: "f_nfo", ParentID: "cid_s1", Name: "Show.S01E01.nfo"},
			{EventID: 526, Kind: vfs.ChangeRemoved, RemoteID: "f_jpg", ParentID: "cid_s1", Name: "poster.jpg"},
		},
	}
	inc, handled, err := tracker.TryIncrementalSync(context.Background(), drv, "115-main", "/video", outDir, true, task, cfg, noopLog)
	if err != nil || !handled || inc == nil || !inc.Incremental {
		t.Fatalf("expected non-media deletions to stay incremental, got inc=%+v handled=%v err=%v", inc, handled, err)
	}

	// 3. Deleting an unindexed media file (.mkv) inside a tracked dir still falls back safely.
	drv.nextPage = &vfs.ChangePage{
		Cursor: "530",
		Changes: []vfs.Change{
			{EventID: 530, Kind: vfs.ChangeRemoved, RemoteID: "f_unknown_mkv", ParentID: "cid_s1", Name: "Show.S01E99.mkv"},
		},
	}
	_, handled, err = tracker.TryIncrementalSync(context.Background(), drv, "115-main", "/video", outDir, true, task, cfg, noopLog)
	if err != nil || handled {
		t.Fatalf("expected unindexed media file deletion to trigger fallback, got handled=%v err=%v", handled, err)
	}
}
