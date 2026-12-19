package strm

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type countingPathStrmDriver struct {
	filesByPath  map[string]*vfs.File
	childrenByID map[string][]vfs.File
	getCalls     map[string]int
	listCalls    int
}

func (d *countingPathStrmDriver) GetFileByPath(_ context.Context, path string) (*vfs.File, error) {
	clean := cleanRemotePath(path)
	if d.getCalls == nil {
		d.getCalls = make(map[string]int)
	}
	d.getCalls[clean]++
	if f, ok := d.filesByPath[clean]; ok {
		cp := *f
		return &cp, nil
	}
	return nil, fmt.Errorf("not found: %s", clean)
}

func (d *countingPathStrmDriver) ListFiles(_ context.Context, dirID string) ([]vfs.File, error) {
	d.listCalls++
	return d.childrenByID[dirID], nil
}

func TestRecordAddedEntriesDeduplicatesParentAndReusesCID(t *testing.T) {
	outDir := t.TempDir()
	tracker := NewIncrementalTracker(24 * time.Hour)
	tracker.RecordFullSyncBaseline("115-main", "/video", outDir, "100", &GenerateStats{
		RootCID: "cid_root",
		DirMap:  map[string]string{"cid_root": "video"},
		FileMap: map[string]string{},
	})

	// Case 1: file returns non-empty CID -> parent GetFileByPath should be called 0 times.
	drvWithCID := &countingPathStrmDriver{
		filesByPath: map[string]*vfs.File{
			"video/Show/Season 1": {ID: "cid_s1", Name: "Season 1", IsDirFlag: 1},
		},
	}
	entries := make([]MediaEntry, 0, 10)
	for i := 1; i <= 10; i++ {
		p := fmt.Sprintf("video/Show/Season 1/E%02d.mkv", i)
		drvWithCID.filesByPath[p] = &vfs.File{ID: fmt.Sprintf("f_%d", i), CID: "cid_s1", Name: fmt.Sprintf("E%02d.mkv", i)}
		entries = append(entries, MediaEntry{Path: p})
	}
	tracker.RecordAddedEntries("115-main", "/video", outDir, drvWithCID, entries)
	if got := drvWithCID.getCalls["video/Show/Season 1"]; got != 0 {
		t.Fatalf("expected 0 parent GetFileByPath calls when file.CID is populated, got %d", got)
	}

	// Case 2: file has empty CID -> parent GetFileByPath should be called ONCE across 10 sibling episodes.
	drvNoCID := &countingPathStrmDriver{
		filesByPath: map[string]*vfs.File{
			"video/Show/Season 2": {ID: "cid_s2", Name: "Season 2", IsDirFlag: 1},
		},
	}
	entries2 := make([]MediaEntry, 0, 10)
	for i := 1; i <= 10; i++ {
		p := fmt.Sprintf("video/Show/Season 2/E%02d.mkv", i)
		drvNoCID.filesByPath[p] = &vfs.File{ID: fmt.Sprintf("f2_%d", i), Name: fmt.Sprintf("E%02d.mkv", i)}
		entries2 = append(entries2, MediaEntry{Path: p})
	}
	tracker.RecordAddedEntries("115-main", "/video", outDir, drvNoCID, entries2)
	if got := drvNoCID.getCalls["video/Show/Season 2"]; got != 1 {
		t.Fatalf("expected parent GetFileByPath called once across 10 sibling episodes, got %d", got)
	}
}

func TestGenerateForEntriesBatchesParentListFiles(t *testing.T) {
	outDir := t.TempDir()
	children := make([]vfs.File, 0, 6)
	entries := make([]MediaEntry, 0, 6)
	for i := 1; i <= 6; i++ {
		name := fmt.Sprintf("Show.S01E%02d.mkv", i)
		children = append(children, vfs.File{
			ID:       fmt.Sprintf("f_%d", i),
			CID:      "cid_s1",
			Name:     name,
			PickCode: fmt.Sprintf("pc_%02d", i),
			Size:     1024 * 1024,
		})
		entries = append(entries, MediaEntry{Path: "video/Show/Season 1/" + name})
	}
	drv := &countingPathStrmDriver{
		filesByPath: map[string]*vfs.File{
			"video/Show/Season 1": {ID: "cid_s1", Name: "Season 1", IsDirFlag: 1},
		},
		childrenByID: map[string][]vfs.File{
			"cid_s1": children,
		},
	}

	task := TaskConfig{Name: "TV", Path: "/video", Mode: "overwrite", StrmFormat: "pickcode"}
	cfg := GenConfig{RedirectHost: "http://127.0.0.1:2083", MediaExtMap: map[string]bool{".mkv": true}}
	stats, err := GenerateForEntries(context.Background(), drv, "/video", outDir, entries, task, cfg, func(string, ...interface{}) {})
	if err != nil {
		t.Fatalf("GenerateForEntries failed: %v", err)
	}
	if stats.Created != 6 {
		t.Fatalf("expected 6 created STRM files, got %d", stats.Created)
	}
	if drv.listCalls != 1 {
		t.Fatalf("expected 1 batched ListFiles call, got %d", drv.listCalls)
	}
	if totalGet := len(drv.getCalls); totalGet != 1 || drv.getCalls["video/Show/Season 1"] != 1 {
		t.Fatalf("expected only 1 parent GetFileByPath call (0 per-file calls), got %v", drv.getCalls)
	}
}

func BenchmarkTryIncrementalSync_ZeroChange_10000Entries(b *testing.B) {
	outDir := b.TempDir()
	dirMap := make(map[string]string, 2001)
	fileMap := make(map[string]string, 10000)
	dirMap["cid_root"] = "video"
	for d := 0; d < 2000; d++ {
		dirID := fmt.Sprintf("cid_d_%d", d)
		dirPath := fmt.Sprintf("video/Show_%04d", d)
		dirMap[dirID] = dirPath
		for e := 0; e < 5; e++ {
			fileID := fmt.Sprintf("f_%d_%d", d, e)
			fileMap[fileID] = fmt.Sprintf("%s/S01E%02d.mkv", dirPath, e+1)
		}
	}

	tracker := NewIncrementalTracker(24 * time.Hour)
	tracker.RecordFullSyncBaseline("115-main", "/video", outDir, "1000", &GenerateStats{
		RootCID: "cid_root",
		DirMap:  dirMap,
		FileMap: fileMap,
	})
	drv := &fakeIncrementalStrmDriver{
		nextPage: &vfs.ChangePage{Cursor: "1001"},
	}
	task := TaskConfig{Name: "TV", Path: "/video", Mode: "skip", StrmFormat: "pickcode"}
	cfg := GenConfig{RedirectHost: "http://127.0.0.1:2083", MediaExtMap: map[string]bool{".mkv": true}}
	noopLog := func(string, ...interface{}) {}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stats, handled, err := tracker.TryIncrementalSync(context.Background(), drv, "115-main", "/video", outDir, true, task, cfg, noopLog)
		if err != nil || !handled || !stats.Incremental {
			b.Fatalf("unexpected sync result: stats=%+v handled=%v err=%v", stats, handled, err)
		}
	}
}
