package strm

import (
	"context"
	"strconv"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type fakeLifePersistence struct {
	seen     map[string]bool
	cursors  map[string]string
	gens     map[string]int64
	deltas   int64
}

func newFakeLifePersistence() *fakeLifePersistence {
	return &fakeLifePersistence{
		seen:    make(map[string]bool),
		cursors: make(map[string]string),
		gens:    make(map[string]int64),
	}
}

func (f *fakeLifePersistence) FilterUnprocessedEvents(accountKey string, eventIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(eventIDs))
	for _, id := range eventIDs {
		if !f.seen[accountKey+":"+id] {
			out[id] = true
		}
	}
	return out, nil
}

func (f *fakeLifePersistence) MarkEventsProcessed(accountKey string, changes []vfs.Change) error {
	for _, ch := range changes {
		if ch.EventID > 0 {
			f.seen[accountKey+":"+strconv.FormatInt(ch.EventID, 10)] = true
		}
	}
	return nil
}

func (f *fakeLifePersistence) SaveCursorState(accountKey string, bindingGeneration int64, cursor string, processedDelta int64) error {
	f.cursors[accountKey] = cursor
	f.gens[accountKey] = bindingGeneration
	f.deltas += processedDelta
	return nil
}

func TestIncrementalTrackerGenerationFencingAndDedupe(t *testing.T) {
	tracker := NewIncrementalTracker(DefaultFullSyncFallbackInterval)
	persist := newFakeLifePersistence()
	tracker.SetPersistence(persist)

	outputDir := t.TempDir()
	baseline := &GenerateStats{
		RootCID: "cid_root",
		DirMap:  map[string]string{"cid_root": "Movies"},
		FileMap: map[string]string{},
	}
	tracker.RecordFullSyncBaselineWithGeneration("main-115", "/Movies", outputDir, "100", 1, baseline)

	if persist.cursors["main-115"] != "100" || persist.gens["main-115"] != 1 {
		t.Fatalf("expected persisted cursor=100 gen=1, got %+v %+v", persist.cursors, persist.gens)
	}

	drv := &fakeIncrementalStrmDriver{
		nextPage: &vfs.ChangePage{
			Cursor: "105",
			Changes: []vfs.Change{
				{EventID: 105, Kind: vfs.ChangeAdded, RemoteID: "f1", ParentID: "cid_root", Name: "movie.mkv", PickCode: "pc105"},
			},
		},
	}
	cfg := GenConfig{
		RedirectHost: "http://127.0.0.1:2083",
		MediaExtMap:  map[string]bool{".mkv": true},
	}
	taskCfg := TaskConfig{Name: "Movies", Path: "/Movies", Mode: "skip", StrmFormat: "pickcode"}

	// 1. 相同代际执行增量同步：首次创建 1 个 STRM
	stats, handled, err := tracker.TryIncrementalSyncWithGeneration(
		context.Background(), drv, "main-115", "/Movies", outputDir, true, 1, taskCfg, cfg, nil,
	)
	if err != nil || !handled || stats == nil || stats.Created != 1 {
		t.Fatalf("expected incremental created=1, got handled=%v stats=%+v err=%v", handled, stats, err)
	}
	if !persist.seen["main-115:105"] || persist.cursors["main-115"] != "105" {
		t.Fatalf("expected event 105 marked processed and cursor advanced to 105")
	}

	// 2. 重放相同 EventID=105：应被幂等去重跳过，不重复生成
	stats2, handled2, err := tracker.TryIncrementalSyncWithGeneration(
		context.Background(), drv, "main-115", "/Movies", outputDir, true, 1, taskCfg, cfg, nil,
	)
	if err != nil || !handled2 || stats2 == nil || stats2.Created != 0 {
		t.Fatalf("expected deduplicated replay created=0, got handled=%v stats=%+v err=%v", handled2, stats2, err)
	}

	// 3. 绑定代际升至 2：必须拒绝旧基线，返回 handled=false 回退全量
	_, handled3, err := tracker.TryIncrementalSyncWithGeneration(
		context.Background(), drv, "main-115", "/Movies", outputDir, true, 2, taskCfg, cfg, nil,
	)
	if err != nil || handled3 {
		t.Fatalf("expected generation mismatch fallback handled=false, got handled=%v err=%v", handled3, err)
	}
	if tracker.HasBaseline("main-115", "/Movies", outputDir, 2) {
		t.Fatalf("stale baseline should have been invalidated on generation mismatch")
	}
}
