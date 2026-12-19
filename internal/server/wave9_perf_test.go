package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
)

func TestSharedMetadataClientsCacheAndRotate(t *testing.T) {
	resetSharedMetadataClients()
	defer resetSharedMetadataClients()

	cfg1 := &gcfg.Config{}
	cfg1.Organizer.TMDBAPIKey = "key-a"
	cfg1.Organizer.Language = "zh-CN"
	cfg1.Organizer.Region = "CN"

	c1, err1 := getSharedTMDBClient(cfg1)
	c2, err2 := getSharedTMDBClient(cfg1)
	if err1 != nil || err2 != nil {
		t.Fatalf("unexpected proxy err: %v %v", err1, err2)
	}
	if c1 == nil || c1 != c2 {
		t.Fatalf("expected shared TMDBClient instance to be reused for identical config")
	}

	cfg2 := &gcfg.Config{}
	cfg2.Organizer.TMDBAPIKey = "key-b"
	cfg2.Organizer.Language = "zh-CN"
	cfg2.Organizer.Region = "CN"
	c3, err3 := getSharedTMDBClient(cfg2)
	if err3 != nil || c3 == nil || c3 == c1 {
		t.Fatalf("expected rotated TMDBClient when API key changes")
	}

	d1 := getSharedDoubanClient()
	d2 := getSharedDoubanClient()
	if d1 == nil || d1 != d2 {
		t.Fatalf("expected shared DoubanClient instance to be reused")
	}
}

func TestEmbyMediaUpdatedBatchAndMediaFoldersCache(t *testing.T) {
	embyFoldersCache.invalidateAll()
	defer embyFoldersCache.invalidateAll()

	var folderCalls atomic.Int32
	var updateCalls atomic.Int32
	var lastBatchLen atomic.Int32
	var includeNewLibrary atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/MediaFolders":
			folderCalls.Add(1)
			items := []map[string]any{
				{"Id": "lib1", "Name": "Movies", "Locations": []string{"/media/movies"}},
			}
			if includeNewLibrary.Load() {
				items = append(items, map[string]any{
					"Id": "lib2", "Name": "Anime", "Locations": []string{"/media/anime"},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": items})
		case "/Library/Media/Updated":
			updateCalls.Add(1)
			var body struct {
				Updates []emby.MediaUpdateItem `json:"Updates"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastBatchLen.Store(int32(len(body.Updates)))
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &gcfg.Config{}
	cfg.Emby.URL = srv.URL
	cfg.Emby.APIKey = "test-key"

	// First batch: 1 MediaFolders call + 1 batched MediaUpdated call with 3 deduplicated paths.
	err := notifyEmbyMediaUpdatedBatch(cfg, []string{
		"/media/movies/A.strm",
		"/media/movies/B.strm",
		"/media/movies/A.strm", // duplicate
		"/media/movies/C.strm",
	}, "Deleted")
	if err != nil {
		t.Fatalf("first batch notify failed: %v", err)
	}
	if folderCalls.Load() != 1 || updateCalls.Load() != 1 || lastBatchLen.Load() != 3 {
		t.Fatalf("expected folders=1 updates=1 batchLen=3, got folders=%d updates=%d batchLen=%d",
			folderCalls.Load(), updateCalls.Load(), lastBatchLen.Load())
	}

	// Second batch within TTL: 0 additional MediaFolders calls!
	err = notifyEmbyMediaUpdatedBatch(cfg, []string{"/media/movies/D.strm"}, "Created")
	if err != nil {
		t.Fatalf("second batch notify failed: %v", err)
	}
	if folderCalls.Load() != 1 || updateCalls.Load() != 2 {
		t.Fatalf("expected cached MediaFolders (folders=1, updates=2), got folders=%d updates=%d",
			folderCalls.Load(), updateCalls.Load())
	}

	// Newly added Emby library triggers one cache-bypass refresh and succeeds cleanly.
	includeNewLibrary.Store(true)
	err = notifyEmbyMediaUpdatedBatch(cfg, []string{"/media/anime/EP01.strm"}, "Created")
	if err != nil {
		t.Fatalf("new library notify should succeed after cache refresh, got: %v", err)
	}
	if folderCalls.Load() != 2 || updateCalls.Load() != 3 {
		t.Fatalf("expected 1 forced MediaFolders refresh (folders=2, updates=3), got folders=%d updates=%d",
			folderCalls.Load(), updateCalls.Load())
	}
}

func TestStrmDeleteWatcherDebouncesBulkDeletesIntoSingleBatch(t *testing.T) {
	dir := t.TempDir()
	files := make([]string, 5)
	for i := range files {
		p := filepath.Join(dir, "ep"+string(rune('1'+i))+".strm")
		if err := os.WriteFile(p, []byte("http://example.com/v"), 0o644); err != nil {
			t.Fatal(err)
		}
		files[i] = p
	}

	var (
		mu      sync.Mutex
		batches [][]string
		doneCh  = make(chan struct{}, 1)
	)
	w, err := newStrmDeleteWatcher("")
	if err != nil {
		t.Fatalf("newStrmDeleteWatcher failed: %v", err)
	}
	w.debounce = 80 * time.Millisecond
	w.maxBatch = 50
	w.onFlush = func(paths []string) {
		mu.Lock()
		batches = append(batches, append([]string(nil), paths...))
		total := 0
		for _, b := range batches {
			total += len(b)
		}
		mu.Unlock()
		if total >= len(files) {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	}
	if err := w.fw.Add(dir); err != nil {
		w.stop()
		t.Fatal(err)
	}
	go w.loop()
	defer w.stop()

	for _, p := range files {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for debounced delete batch")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(batches) > 2 {
		t.Fatalf("expected bulk 5 deletes debounced into 1-2 batches, got %d batches: %v", len(batches), batches)
	}
}

func TestDownloadCompleteOrganizerPrunePreventsUnboundedGrowth(t *testing.T) {
	mon := &downloadCompleteOrganizerMonitor{
		states:     make(map[string]downloadTorrentWatchState),
		hintsByKey: make(map[string]downloadHintEntry),
	}
	now := time.Now()
	old := now.Add(-72 * time.Hour)

	mon.states["qb1:alive"] = downloadTorrentWatchState{handled: true, lastSeen: now}
	mon.states["qb1:vanished"] = downloadTorrentWatchState{handled: true, lastSeen: now}
	mon.states["qb2:ancient"] = downloadTorrentWatchState{handled: true, lastSeen: old}
	mon.hintsByKey["qb1:recent_hint"] = downloadHintEntry{hint: subscription.MediaPipelineHint{TMDBID: 100}, recordedAt: now.Add(-1 * time.Minute)}
	mon.states["qb1:recent_hint"] = downloadTorrentWatchState{incomplete: true, lastSeen: now}
	mon.hintsByKey["qb2:stale_hint"] = downloadHintEntry{hint: subscription.MediaPipelineHint{TMDBID: 200}, recordedAt: old}

	mon.prune("qb1", map[string]struct{}{"qb1:alive": {}}, now)

	if _, ok := mon.states["qb1:alive"]; !ok {
		t.Fatalf("expected live key to be kept")
	}
	if _, ok := mon.states["qb1:vanished"]; ok {
		t.Fatalf("expected vanished key to be pruned")
	}
	if _, ok := mon.states["qb2:ancient"]; ok {
		t.Fatalf("expected ancient state beyond TTL to be pruned")
	}
	if _, ok := mon.states["qb1:recent_hint"]; !ok {
		t.Fatalf("expected recently registered hint state to be preserved briefly")
	}
	if _, ok := mon.hintsByKey["qb2:stale_hint"]; ok {
		t.Fatalf("expected stale hint beyond TTL to be pruned")
	}
}

func TestNextSegmentBackfillIntervalAdaptive(t *testing.T) {
	if got := nextSegmentBackfillInterval(0, 8); got != segmentBackfillIdleInterval {
		t.Fatalf("empty queue interval = %v, want %v", got, segmentBackfillIdleInterval)
	}
	if got := nextSegmentBackfillInterval(3, 8); got != segmentBackfillRetryDelay {
		t.Fatalf("partial batch interval = %v, want %v", got, segmentBackfillRetryDelay)
	}
	if got := nextSegmentBackfillInterval(8, 8); got != segmentBackfillActiveDelay {
		t.Fatalf("full batch interval = %v, want %v", got, segmentBackfillActiveDelay)
	}
}

func TestDirectCacheHandlerConcurrentEndpointFanout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	makeSlowEndpoint := func(key string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(80 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(redir302DirectCacheResp{
				Count:    1,
				CacheTTL: 300,
				Items: []directCacheItemView{
					{Key: key, PickCode: "pc-" + key, CreatedAt: time.Now()},
				},
			})
		}))
	}

	s1 := makeSlowEndpoint("k1")
	defer s1.Close()
	s2 := makeSlowEndpoint("k2")
	defer s2.Close()
	s3 := makeSlowEndpoint("k3")
	defer s3.Close()

	redir302AdminOverrideMu.Lock()
	prevOverride := redir302AdminOverride
	redir302AdminOverride = []string{s1.URL, s2.URL, s3.URL}
	redir302AdminOverrideMu.Unlock()
	defer func() {
		redir302AdminOverrideMu.Lock()
		redir302AdminOverride = prevOverride
		redir302AdminOverrideMu.Unlock()
	}()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/playback/direct-cache", nil)

	start := time.Now()
	getPlaybackDirectCacheHandler(c)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Count              int `json:"count"`
		ReachableEndpoints int `json:"reachable_endpoints"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response failed: %v", err)
	}
	if payload.Count != 3 || payload.ReachableEndpoints != 3 {
		t.Fatalf("unexpected direct cache payload: %+v", payload)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("expected concurrent fanout across 3x80ms endpoints (<200ms), took %v", elapsed)
	}
}

func BenchmarkServer_GetSharedTMDBClient_Hit(b *testing.B) {
	resetSharedMetadataClients()
	defer resetSharedMetadataClients()

	cfg := &gcfg.Config{}
	cfg.Organizer.TMDBAPIKey = "bench-key"
	cfg.Organizer.Language = "zh-CN"
	cfg.Organizer.Region = "CN"
	if _, err := getSharedTMDBClient(cfg); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cli, err := getSharedTMDBClient(cfg)
		if err != nil || cli == nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkServer_EmbyFoldersCache_Hit(b *testing.B) {
	embyFoldersCache.invalidateAll()
	defer embyFoldersCache.invalidateAll()

	embyFoldersCache.mu.Lock()
	embyFoldersCache.entries[embyFoldersCache.key("http://127.0.0.1:8096", "k")] = embyMediaFoldersCacheEntry{
		folders:   []emby.MediaFolder{{ID: "1", Name: "Movies", Paths: []string{"/media/movies"}}},
		expiresAt: time.Now().Add(time.Minute),
	}
	embyFoldersCache.mu.Unlock()

	ctx := context.Background()
	cli := emby.NewClient("http://127.0.0.1:8096", "k")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		folders, err := embyFoldersCache.get(ctx, cli, "http://127.0.0.1:8096", "k", false)
		if err != nil || len(folders) != 1 {
			b.Fatalf("cache miss: %v %d", err, len(folders))
		}
	}
}
