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

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type stubLifeEventVFSDriver struct {
	name             string
	loginCheckCalls  atomic.Int32
	listChangesCalls atomic.Int32
	cursor           string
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
		return &vfsplugin.ActionResponse{
			OK: true,
			Data: map[string]any{
				"cursor":    s.cursor,
				"truncated": false,
				"changes":   []vfs.Change{},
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
