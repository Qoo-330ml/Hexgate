package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type stubLifeEventVFSDriver struct {
	name             string
	loginCheckCalls  atomic.Int32
	listChangesCalls atomic.Int32
	cursor           string
	changes          []vfs.Change
	truncated        bool
}

func (s *stubLifeEventVFSDriver) Kind() vfs.Kind      { return vfs.Kind115 }
func (s *stubLifeEventVFSDriver) AccountName() string { return s.name }
func (s *stubLifeEventVFSDriver) LoginCheck(context.Context) error {
	s.loginCheckCalls.Add(1)
	return nil
}
func (s *stubLifeEventVFSDriver) List(context.Context, string) ([]vfs.Entry, error) { return nil, nil }
func (s *stubLifeEventVFSDriver) StatByPath(context.Context, string) (*vfs.Entry, error) {
	return nil, nil
}
func (s *stubLifeEventVFSDriver) StatByID(context.Context, string) (*vfs.Entry, error) {
	return nil, nil
}
func (s *stubLifeEventVFSDriver) MakeDir(context.Context, string, string) (*vfs.Entry, error) {
	return nil, nil
}
func (s *stubLifeEventVFSDriver) Move(context.Context, string, ...string) error { return nil }
func (s *stubLifeEventVFSDriver) Copy(context.Context, string, ...string) error { return nil }
func (s *stubLifeEventVFSDriver) Rename(context.Context, string, string) error  { return nil }
func (s *stubLifeEventVFSDriver) Delete(context.Context, ...string) error       { return nil }
func (s *stubLifeEventVFSDriver) ResolveStream(context.Context, string, string) (*vfs.StreamResolution, error) {
	return nil, nil
}
func (s *stubLifeEventVFSDriver) ExecuteAction(_ context.Context, actionID string, _ map[string]any) (*vfsplugin.ActionResponse, error) {
	if actionID == "list_changes" {
		s.listChangesCalls.Add(1)
		changes := s.changes
		if changes == nil {
			changes = []vfs.Change{}
		}
		return &vfsplugin.ActionResponse{
			OK: true,
			Data: map[string]any{
				"cursor":    s.cursor,
				"truncated": s.truncated,
				"changes":   changes,
			},
		}, nil
	}
	return &vfsplugin.ActionResponse{OK: true}, nil
}

func TestPoll115LifeEventsOnceResolvesDriverOnceAndSkipsLoginCheck(t *testing.T) {
	_, _, cleanup := setupPhase3ServerTest(t)
	defer cleanup()

	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "Movies", Enabled: true, Path: "/Movies", DriverName: "main-115"},
				{Name: "TV", Enabled: true, Path: "/TV", DriverName: "main-115"},
			},
			LifeEvents: gcfg.StrmLifeEventsConfig{
				Enabled:             true,
				PollIntervalSeconds: 15,
				ErrorBackoffSeconds: 30,
				InitMode:            "latest",
			},
		},
	}

	stub := &stubLifeEventVFSDriver{name: "main-115", cursor: "1001"}
	var resolveCalls atomic.Int32

	prevResolver := resolveLifeEventDriver
	resolveLifeEventDriver = func(_ *gcfg.Config, _ string) (*resolvedServerDriver, error) {
		resolveCalls.Add(1)
		return &resolvedServerDriver{
			Driver:      dualdriver.NewVFSDriver(stub),
			Name:        "main-115",
			StorageType: "115",
		}, nil
	}
	defer func() { resolveLifeEventDriver = prevResolver }()

	results := poll115LifeEventsOnce(context.Background(), cfg)
	if len(results) != 1 {
		t.Fatalf("expected 1 account poll result, got %d (%+v)", len(results), results)
	}
	if results[0].Error != "" || !results[0].Initialized || results[0].Cursor != "1001" {
		t.Fatalf("unexpected poll result: %+v", results[0])
	}
	if resolveCalls.Load() != 1 {
		t.Fatalf("expected driver to be resolved exactly once per poll cycle (not twice or per task), got %d", resolveCalls.Load())
	}
	if stub.loginCheckCalls.Load() != 0 {
		t.Fatalf("life-event poll must not invoke LoginCheck, got %d", stub.loginCheckCalls.Load())
	}
	if stub.listChangesCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 ListChanges call, got %d", stub.listChangesCalls.Load())
	}
}

func TestResolveServerDualDriverLazySkipsLoginCheck(t *testing.T) {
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
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "ol-lazy-test",
					Name:     "ol-lazy-test",
					Type:     "openlist",
					Category: "storage",
					Enabled:  true,
					BaseURL:  openSrv.URL,
					Token:    "secret",
				},
			},
		},
	}

	res, err := resolveServerDualDriverLazy(cfg, "ol-lazy-test")
	if err != nil {
		t.Fatalf("resolveServerDualDriverLazy failed: %v", err)
	}
	if res == nil || res.Name != "ol-lazy-test" {
		t.Fatalf("unexpected resolved driver: %+v", res)
	}
	if apiHits.Load() != 0 {
		t.Fatalf("resolveServerDualDriverLazy must skip LoginCheck, got %d OpenList API calls", apiHits.Load())
	}
}

func TestLifeEventStrmDispatcherCoalescesDuplicateTasks(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	doneCh := make(chan int, 16)

	var (
		mu       sync.Mutex
		execSeq  []int
		firstHit bool
	)
	disp := newLifeEventStrmDispatcher(func(_ context.Context, taskIndex int) error {
		mu.Lock()
		execSeq = append(execSeq, taskIndex)
		isFirst := !firstHit && taskIndex == 0
		if isFirst {
			firstHit = true
		}
		mu.Unlock()

		if isFirst {
			close(firstStarted)
			<-releaseFirst
		}
		doneCh <- taskIndex
		return nil
	})

	disp.Enqueue([]int{0, 1})
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first task to start")
	}

	// Simulate 5 rapid life-event poll ticks while task 0 is still running.
	// Task 1 is already pending (must stay coalesced to 1 run); task 0 is running so it
	// should coalesce into at most 1 follow-up pass after the current run finishes.
	for i := 0; i < 5; i++ {
		disp.Enqueue([]int{0, 1})
	}
	close(releaseFirst)

	for i := 0; i < 3; i++ {
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for coalesced task #%d", i+1)
		}
	}

	// Ensure no extra uncoalesced runs arrive.
	select {
	case extra := <-doneCh:
		t.Fatalf("unexpected extra uncoalesced execution for task %d", extra)
	case <-time.After(80 * time.Millisecond):
	}

	mu.Lock()
	got := append([]int(nil), execSeq...)
	mu.Unlock()
	if len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 0 {
		t.Fatalf("expected coalesced execution order [0 1 0], got %v", got)
	}
}

func TestPoll115LifeEventsPrefiltersSubtreeAndReusesPrefetchedPage(t *testing.T) {
	_, _, cleanup := setupPhase3ServerTest(t)
	defer cleanup()

	moviesOut := t.TempDir()
	tvOut := t.TempDir()
	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "Movies", Enabled: true, Path: "/Movies", OutputDir: moviesOut, DriverName: "main-115"},
				{Name: "TV", Enabled: true, Path: "/TV", OutputDir: tvOut, DriverName: "main-115"},
			},
			LifeEvents: gcfg.StrmLifeEventsConfig{
				Enabled:             true,
				PollIntervalSeconds: 60,
				ErrorBackoffSeconds: 60,
				InitMode:            "latest",
			},
		},
	}

	// 预置初始游标与两份任务基线（并同步落盘到 SQLite）
	gen := currentBindingGenerationForAccount("main-115")
	if err := store.StrmLifeEvents.UpsertState(store.DB, &database.StrmLifeEventState{
		AccountKey:        "main-115",
		BindingGeneration: gen,
		Cursor:            "1000",
		InitMode:          "latest",
	}); err != nil {
		t.Fatalf("UpsertState failed: %v", err)
	}
	strmIncrementalTracker.SetPersistence(dbLifeEventPersistence{})
	defer strmIncrementalTracker.SetPersistence(nil)
	strmIncrementalTracker.InvalidateDriver("main-115")
	defer strmIncrementalTracker.InvalidateDriver("main-115")

	strmIncrementalTracker.RecordFullSyncBaselineWithGeneration("main-115", "/Movies", moviesOut, "1000", gen, &strm.GenerateStats{
		RootCID: "cid_movies",
		DirMap:  map[string]string{"cid_movies": "Movies"},
		FileMap: map[string]string{},
	})
	strmIncrementalTracker.RecordFullSyncBaselineWithGeneration("main-115", "/TV", tvOut, "1000", gen, &strm.GenerateStats{
		RootCID: "cid_tv",
		DirMap:  map[string]string{"cid_tv": "TV"},
		FileMap: map[string]string{},
	})

	var (
		enqueuedMu    sync.Mutex
		enqueuedTasks []int
		enqueuedPages []*vfs.ChangePage
		dispatchedCh  = make(chan struct{}, 4)
	)
	prevDispatcher := lifeEventDispatcher
	lifeEventDispatcher = newLifeEventStrmDispatcherWithPage(func(_ context.Context, taskIndex int, page *vfs.ChangePage) error {
		enqueuedMu.Lock()
		enqueuedTasks = append(enqueuedTasks, taskIndex)
		enqueuedPages = append(enqueuedPages, page)
		enqueuedMu.Unlock()
		dispatchedCh <- struct{}{}
		return nil
	})
	defer func() { lifeEventDispatcher = prevDispatcher }()

	stub := &stubLifeEventVFSDriver{
		name:   "main-115",
		cursor: "1020",
		changes: []vfs.Change{
			{EventID: 1020, Kind: vfs.ChangeAdded, RemoteID: "f_m1", ParentID: "cid_movies", Name: "Blade.mkv", PickCode: "pc1020"},
		},
	}
	prevResolver := resolveLifeEventDriver
	resolveLifeEventDriver = func(_ *gcfg.Config, _ string) (*resolvedServerDriver, error) {
		return &resolvedServerDriver{
			Driver:      dualdriver.NewVFSDriver(stub),
			Name:        "main-115",
			StorageType: "115",
		}, nil
	}
	defer func() { resolveLifeEventDriver = prevResolver }()

	// 1. 仅命中 Movies 子树：应只唤醒 task 0 并透传 prefetchedPage，跳过 task 1 且推进 task 1 持久化游标
	results := poll115LifeEventsOnce(context.Background(), cfg)
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("unexpected poll results: %+v", results)
	}
	if len(results[0].TriggeredTasks) != 1 || results[0].TriggeredTasks[0] != 0 {
		t.Fatalf("expected only task 0 triggered, got %v", results[0].TriggeredTasks)
	}
	select {
	case <-dispatchedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for dispatched task 0")
	}

	enqueuedMu.Lock()
	if len(enqueuedTasks) != 1 || enqueuedTasks[0] != 0 {
		t.Fatalf("expected dispatcher to run only task 0, got %v", enqueuedTasks)
	}
	if enqueuedPages[0] == nil || enqueuedPages[0].Cursor != "1020" || len(enqueuedPages[0].Changes) != 1 {
		t.Fatalf("expected prefetchedPage forwarded to task 0, got %+v", enqueuedPages[0])
	}
	enqueuedMu.Unlock()

	// 验证 TV 基线在 SQLite 中的游标已原地推进至 1020
	rows, err := store.StrmLifeEvents.ListBaselines(store.DB)
	if err != nil {
		t.Fatalf("ListBaselines failed: %v", err)
	}
	tvCursor := ""
	for _, r := range rows {
		if r.RootPath == "TV" {
			tvCursor = r.Cursor
		}
	}
	if tvCursor != "1020" {
		t.Fatalf("expected TV persisted baseline cursor advanced to 1020, got %q", tvCursor)
	}

	// 2. 无关目录事件（例如收件箱）：0 任务被唤醒，且事件直接标记去重
	stub.cursor = "1030"
	stub.changes = []vfs.Change{
		{EventID: 1030, Kind: vfs.ChangeAdded, RemoteID: "f_inbox", ParentID: "cid_inbox_other", Name: "raw.mkv"},
	}
	results2 := poll115LifeEventsOnce(context.Background(), cfg)
	if len(results2) != 1 || len(results2[0].TriggeredTasks) != 0 {
		t.Fatalf("expected 0 triggered tasks for unrelated dir event, got %+v", results2)
	}
	unseen, err := store.StrmLifeEvents.FilterUnprocessedIDs(store.DB, "main-115", []string{"1030"})
	if err != nil || unseen["1030"] {
		t.Fatalf("expected unrelated event 1030 marked processed, unseen=%+v err=%v", unseen, err)
	}
}

func TestLifeEventStrmDispatcherMergesPrefetchedPages(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	doneCh := make(chan struct{}, 8)

	var (
		mu       sync.Mutex
		gotPages []*vfs.ChangePage
		runIdx   int
	)
	disp := newLifeEventStrmDispatcherWithPage(func(_ context.Context, _ int, page *vfs.ChangePage) error {
		mu.Lock()
		runIdx++
		curRun := runIdx
		gotPages = append(gotPages, page)
		mu.Unlock()
		if curRun == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		doneCh <- struct{}{}
		return nil
	})

	disp.EnqueueWithPage([]int{0}, &vfs.ChangePage{
		Cursor:  "100",
		Changes: []vfs.Change{{EventID: 100, Name: "a.mkv"}},
	})
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first run")
	}

	// 任务 0 执行期间连续到达两批事件，应合并为 1 次带去重后完整 Changes 的跟进执行
	disp.EnqueueWithPage([]int{0}, &vfs.ChangePage{
		Cursor:  "101",
		Changes: []vfs.Change{{EventID: 101, Name: "b.mkv"}},
	})
	disp.EnqueueWithPage([]int{0}, &vfs.ChangePage{
		Cursor:  "102",
		Changes: []vfs.Change{{EventID: 101, Name: "b.mkv"}, {EventID: 102, Name: "c.mkv"}},
	})
	close(releaseFirst)

	for i := 0; i < 2; i++ {
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for run #%d", i+1)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotPages) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(gotPages))
	}
	merged := gotPages[1]
	if merged == nil || merged.Cursor != "102" || len(merged.Changes) != 2 {
		t.Fatalf("expected merged follow-up page cursor=102 with 2 deduped changes, got %+v", merged)
	}
}
