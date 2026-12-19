package hexpool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

func seedPublishedFiles(t *testing.T, store *database.Store, count int) []database.HexPoolPublishedFile {
	t.Helper()
	now := time.Now().UTC()
	rows := make([]database.HexPoolPublishedFile, 0, count)
	for i := 0; i < count; i++ {
		sha := fmt.Sprintf("%040X", i+1)
		item := &database.HexPoolPublishedFile{
			DriverName:    "115主号",
			SHA1:          sha,
			FileSize:      512 * 1024 * 1024,
			FileName:      fmt.Sprintf("Movie.%03d.2024.1080p.mkv", i+1),
			FilePath:      fmt.Sprintf("/video/movies/Movie.%03d.2024.1080p.mkv", i+1),
			PickCode:      fmt.Sprintf("pc_%03d", i+1),
			MediaType:     "movie",
			TMDBTitle:     fmt.Sprintf("Movie %03d", i+1),
			PublishOrigin: "strm",
			PublishedAt:   now,
			Enabled:       true,
		}
		if err := store.HexPool.UpsertPublished(store.DB, item); err != nil {
			t.Fatalf("seed UpsertPublished #%d failed: %v", i, err)
		}
		rows = append(rows, *item)
	}
	return rows
}

func TestPrunePublishedRows_GatewayFailurePreservesLocalEnabled(t *testing.T) {
	store := openTestHexgateStore(t)
	rows := seedPublishedFiles(t, store, 250) // 2 batches: 200 + 50

	var mu sync.Mutex
	deletedOnGateway := make(map[string]bool)
	var failSecondBatch atomic.Bool
	failSecondBatch.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hexpool/v1/resources/batch-delete" {
			http.NotFound(w, r)
			return
		}
		var req hexpoolproto.BatchDeleteRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if len(req.SHA1s) == 50 && failSecondBatch.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"gateway busy"}`))
			return
		}
		mu.Lock()
		for _, sha := range req.SHA1s {
			deletedOnGateway[sha] = true
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hexpoolproto.BatchDeleteResponse{Deleted: len(req.SHA1s)})
	}))
	defer srv.Close()

	cfg := gcfg.HexPoolConfig{
		Enabled:   true,
		PoolURL:   srv.URL,
		NodeToken: "tok-test",
	}
	mgr := NewManager(ManagerOptions{
		Store: store,
		ConfigLoader: func() *gcfg.Config {
			return &gcfg.Config{HexPool: cfg}
		},
		GWHTTPClient:             srv.Client(),
		GatewayBatchTimeout:      200 * time.Millisecond,
		GatewayBatchMaxAttempts:  2,
		GatewayBatchRetryBackoff: 5 * time.Millisecond,
	})

	sum1 := &PublishSyncSummary{}
	err := mgr.prunePublishedRows(context.Background(), cfg, rows, nil, sum1)
	if err == nil {
		t.Fatalf("expected error when 2nd batch fails on gateway")
	}
	if sum1.Pruned != 200 || sum1.RemovedFromGateway != 200 {
		t.Fatalf("expected 1st chunk (200) committed locally and on gateway, got %+v", sum1)
	}
	if rem := store.HexPool.CountEnabledPublished(store.DB); rem != 50 {
		t.Fatalf("expected remaining 50 failed rows to stay enabled locally for retry, got %d", rem)
	}

	// Recover gateway and re-run prune on remaining enabled rows -> finishes cleanly with zero orphans.
	failSecondBatch.Store(false)
	remainingRows, err := store.HexPool.ListAllEnabledPublished(store.DB)
	if err != nil {
		t.Fatalf("ListAllEnabledPublished: %v", err)
	}
	if len(remainingRows) != 50 {
		t.Fatalf("expected 50 remaining enabled rows, got %d", len(remainingRows))
	}
	sum2 := &PublishSyncSummary{}
	if err := mgr.prunePublishedRows(context.Background(), cfg, remainingRows, nil, sum2); err != nil {
		t.Fatalf("second prune after gateway recovery failed: %v", err)
	}
	if sum2.Pruned != 50 || sum2.RemovedFromGateway != 50 {
		t.Fatalf("expected remaining 50 pruned & removed, got %+v", sum2)
	}
	if rem := store.HexPool.CountEnabledPublished(store.DB); rem != 0 {
		t.Fatalf("expected 0 enabled rows after recovery, got %d", rem)
	}
	mu.Lock()
	totalGWDeleted := len(deletedOnGateway)
	mu.Unlock()
	if totalGWDeleted != 250 {
		t.Fatalf("expected all 250 SHA1s deleted on gateway, got %d", totalGWDeleted)
	}
}

func TestPrunePublishedRows_AdaptiveSplitOnTimeout(t *testing.T) {
	store := openTestHexgateStore(t)
	rows := seedPublishedFiles(t, store, 60)

	var mu sync.Mutex
	var batchSizes []int
	deletedOnGateway := make(map[string]bool)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hexpoolproto.BatchDeleteRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		batchSizes = append(batchSizes, len(req.SHA1s))
		mu.Unlock()

		// Simulate gateway timing out whenever batch > 30 SHA1s, succeeding quickly for <= 30.
		if len(req.SHA1s) > 30 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		}

		mu.Lock()
		for _, sha := range req.SHA1s {
			deletedOnGateway[sha] = true
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hexpoolproto.BatchDeleteResponse{Deleted: len(req.SHA1s)})
	}))
	defer srv.Close()

	cfg := gcfg.HexPoolConfig{
		Enabled:   true,
		PoolURL:   srv.URL,
		NodeToken: "tok-test",
	}
	mgr := NewManager(ManagerOptions{
		Store: store,
		ConfigLoader: func() *gcfg.Config {
			return &gcfg.Config{HexPool: cfg}
		},
		GWHTTPClient:             srv.Client(),
		GatewayBatchTimeout:      50 * time.Millisecond,
		GatewayBatchMaxAttempts:  2,
		GatewayBatchRetryBackoff: 5 * time.Millisecond,
	})

	sum := &PublishSyncSummary{}
	if err := mgr.prunePublishedRows(context.Background(), cfg, rows, nil, sum); err != nil {
		t.Fatalf("expected adaptive split to succeed, got error: %v", err)
	}
	if sum.Pruned != 60 || sum.RemovedFromGateway != 60 {
		t.Fatalf("expected all 60 pruned & removed, got %+v", sum)
	}
	if rem := store.HexPool.CountEnabledPublished(store.DB); rem != 0 {
		t.Fatalf("expected 0 enabled rows remaining, got %d", rem)
	}
	mu.Lock()
	sizesCopy := append([]int(nil), batchSizes...)
	totalDeleted := len(deletedOnGateway)
	mu.Unlock()
	if totalDeleted != 60 {
		t.Fatalf("expected 60 SHA1s deleted on gateway, got %d", totalDeleted)
	}
	// Expect initial 60 timed out, then split into 30 + 30.
	if len(sizesCopy) != 3 || sizesCopy[0] != 60 || sizesCopy[1] != 30 || sizesCopy[2] != 30 {
		t.Fatalf("expected batch sequence [60 30 30], got %v", sizesCopy)
	}
}

func TestPrunePublishedRows_TransientRetryAndNonRetryable401(t *testing.T) {
	t.Run("retries 502 and succeeds on 3rd attempt", func(t *testing.T) {
		store := openTestHexgateStore(t)
		rows := seedPublishedFiles(t, store, 5)

		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n <= 2 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":"bad gateway"}`))
				return
			}
			var req hexpoolproto.BatchDeleteRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hexpoolproto.BatchDeleteResponse{Deleted: len(req.SHA1s)})
		}))
		defer srv.Close()

		cfg := gcfg.HexPoolConfig{Enabled: true, PoolURL: srv.URL, NodeToken: "tok"}
		mgr := NewManager(ManagerOptions{
			Store:                    store,
			ConfigLoader:             func() *gcfg.Config { return &gcfg.Config{HexPool: cfg} },
			GWHTTPClient:             srv.Client(),
			GatewayBatchTimeout:      200 * time.Millisecond,
			GatewayBatchMaxAttempts:  3,
			GatewayBatchRetryBackoff: 5 * time.Millisecond,
		})

		sum := &PublishSyncSummary{}
		if err := mgr.prunePublishedRows(context.Background(), cfg, rows, nil, sum); err != nil {
			t.Fatalf("expected retry to succeed, got %v", err)
		}
		if calls.Load() != 3 || sum.Pruned != 5 || sum.RemovedFromGateway != 5 {
			t.Fatalf("unexpected calls=%d summary=%+v", calls.Load(), sum)
		}
	})

	t.Run("fails fast on 401 without retries", func(t *testing.T) {
		store := openTestHexgateStore(t)
		rows := seedPublishedFiles(t, store, 3)

		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid token"}`))
		}))
		defer srv.Close()

		cfg := gcfg.HexPoolConfig{Enabled: true, PoolURL: srv.URL, NodeToken: "bad-tok"}
		mgr := NewManager(ManagerOptions{
			Store:                    store,
			ConfigLoader:             func() *gcfg.Config { return &gcfg.Config{HexPool: cfg} },
			GWHTTPClient:             srv.Client(),
			GatewayBatchTimeout:      200 * time.Millisecond,
			GatewayBatchMaxAttempts:  3,
			GatewayBatchRetryBackoff: 5 * time.Millisecond,
		})

		sum := &PublishSyncSummary{}
		err := mgr.prunePublishedRows(context.Background(), cfg, rows, nil, sum)
		if err == nil {
			t.Fatalf("expected 401 error")
		}
		if calls.Load() != 1 {
			t.Fatalf("expected fail-fast (1 call) on 401, got %d", calls.Load())
		}
		if rem := store.HexPool.CountEnabledPublished(store.DB); rem != 3 {
			t.Fatalf("expected local rows untouched on 401, got %d enabled", rem)
		}
	})
}

func TestPrunePublishedRows_SharedSHA1AcrossRowsSkipsGatewayDelete(t *testing.T) {
	store := openTestHexgateStore(t)
	now := time.Now().UTC()
	sharedSHA := "1111111111111111111111111111111111111111"

	rowA := &database.HexPoolPublishedFile{
		DriverName: "115主号", SHA1: sharedSHA, FileSize: 500 * 1024 * 1024,
		FileName: "Shared.2024.mkv", FilePath: "/video/a/Shared.2024.mkv",
		PickCode: "pc_a", MediaType: "movie", PublishOrigin: "strm", PublishedAt: now, Enabled: true,
	}
	rowB := &database.HexPoolPublishedFile{
		DriverName: "115副号", SHA1: sharedSHA, FileSize: 500 * 1024 * 1024,
		FileName: "Shared.2024.mkv", FilePath: "/video/b/Shared.2024.mkv",
		PickCode: "pc_b", MediaType: "movie", PublishOrigin: "strm", PublishedAt: now, Enabled: true,
	}
	if err := store.HexPool.UpsertPublished(store.DB, rowA); err != nil {
		t.Fatalf("upsert rowA: %v", err)
	}
	if err := store.HexPool.UpsertPublished(store.DB, rowB); err != nil {
		t.Fatalf("upsert rowB: %v", err)
	}

	var gwCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := gcfg.HexPoolConfig{Enabled: true, PoolURL: srv.URL, NodeToken: "tok"}
	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return &gcfg.Config{HexPool: cfg} },
		GWHTTPClient: srv.Client(),
	})

	sum := &PublishSyncSummary{}
	if err := mgr.prunePublishedRows(context.Background(), cfg, []database.HexPoolPublishedFile{*rowA}, nil, sum); err != nil {
		t.Fatalf("prune rowA failed: %v", err)
	}
	if gwCalls.Load() != 0 {
		t.Fatalf("expected 0 gateway calls while sibling rowB still holds SHA1, got %d", gwCalls.Load())
	}
	if sum.Pruned != 1 || sum.RemovedFromGateway != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if cnt := store.HexPool.CountEnabledPublished(store.DB); cnt != 1 {
		t.Fatalf("expected rowB to remain enabled, got %d enabled", cnt)
	}
}

func TestSetPublishedUserDisabled_GatewayFailureDoesNotMutateLocalDB(t *testing.T) {
	store := openTestHexgateStore(t)
	rows := seedPublishedFiles(t, store, 1)

	var failGW atomic.Bool
	failGW.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failGW.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"unavailable"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hexpoolproto.BatchDeleteResponse{Deleted: 1})
	}))
	defer srv.Close()

	cfg := gcfg.HexPoolConfig{Enabled: true, PoolURL: srv.URL, NodeToken: "tok"}
	mgr := NewManager(ManagerOptions{
		Store:                    store,
		ConfigLoader:             func() *gcfg.Config { return &gcfg.Config{HexPool: cfg} },
		GWHTTPClient:             srv.Client(),
		GatewayBatchTimeout:      100 * time.Millisecond,
		GatewayBatchMaxAttempts:  2,
		GatewayBatchRetryBackoff: 5 * time.Millisecond,
	})

	if _, err := mgr.SetPublishedUserDisabled(context.Background(), rows[0].ID, true); err == nil {
		t.Fatalf("expected error when gateway delete fails")
	}
	got, err := store.HexPool.GetPublishedByID(store.DB, rows[0].ID)
	if err != nil {
		t.Fatalf("GetPublishedByID: %v", err)
	}
	if !got.Enabled || got.UserDisabled {
		t.Fatalf("expected local row unchanged after gateway failure, got enabled=%v user_disabled=%v", got.Enabled, got.UserDisabled)
	}

	failGW.Store(false)
	updated, err := mgr.SetPublishedUserDisabled(context.Background(), rows[0].ID, true)
	if err != nil {
		t.Fatalf("expected SetPublishedUserDisabled to succeed after gateway recovers, got %v", err)
	}
	if updated.Enabled || !updated.UserDisabled {
		t.Fatalf("expected row disabled after success, got %+v", updated)
	}
}

func TestDeriveGatewayPhaseContext_PreservesBudgetAfterScanAndHonorsCancel(t *testing.T) {
	mgr := NewManager(ManagerOptions{
		GatewayPhaseMinTimeout: 150 * time.Millisecond,
	})

	t.Run("grants fresh phase budget when scan exhausted outer deadline", func(t *testing.T) {
		syncStart := time.Now().Add(-300 * time.Millisecond)
		// Outer deadline was 320ms from syncStart (>= 150ms minBudget), leaving only ~20ms.
		parentCtx, parentCancel := context.WithDeadline(context.Background(), syncStart.Add(320*time.Millisecond))
		defer parentCancel()

		phaseCtx, phaseCancel := mgr.deriveGatewayPhaseContext(parentCtx, syncStart)
		defer phaseCancel()

		// Wait past parent deadline; phaseCtx should still be alive!
		time.Sleep(50 * time.Millisecond)
		if parentCtx.Err() != context.DeadlineExceeded {
			t.Fatalf("expected parentCtx to have reached DeadlineExceeded, got %v", parentCtx.Err())
		}
		if phaseCtx.Err() != nil {
			t.Fatalf("expected phaseCtx to still have budget after scan exhausted outer deadline, got %v", phaseCtx.Err())
		}
	})

	t.Run("honors explicit parent cancellation immediately", func(t *testing.T) {
		syncStart := time.Now().Add(-300 * time.Millisecond)
		parentCtx, parentCancel := context.WithDeadline(context.Background(), syncStart.Add(350*time.Millisecond))

		phaseCtx, phaseCancel := mgr.deriveGatewayPhaseContext(parentCtx, syncStart)
		defer phaseCancel()

		parentCancel()
		select {
		case <-phaseCtx.Done():
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("expected phaseCtx to cancel promptly when parentCtx is canceled")
		}
		if !errors.Is(parentCtx.Err(), context.Canceled) {
			t.Fatalf("expected parent canceled, got %v", parentCtx.Err())
		}
	})

	t.Run("does not extend callers with short initial budget", func(t *testing.T) {
		syncStart := time.Now()
		parentCtx, parentCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer parentCancel()

		phaseCtx, phaseCancel := mgr.deriveGatewayPhaseContext(parentCtx, syncStart)
		defer phaseCancel()

		time.Sleep(70 * time.Millisecond)
		if !errors.Is(phaseCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("expected short caller timeout to be preserved, got %v", phaseCtx.Err())
		}
	})
}
