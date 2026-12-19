package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestTR_Wave8_CoalescedDeltaSyncAndInvalidation(t *testing.T) {
	var rpcCalls atomic.Int32
	var deltaCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Transmission-Session-Id") != "sid-tr-w8" {
			w.Header().Set("X-Transmission-Session-Id", "sid-tr-w8")
			w.WriteHeader(http.StatusConflict)
			return
		}
		var req trRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		rpcCalls.Add(1)

		switch req.Method {
		case "torrent-get":
			if ids, ok := req.Arguments["ids"].(string); ok && ids == "recently-active" {
				deltaCalls.Add(1)
				// Update torrent #1 progress to 1.0 and remove torrent #2.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrents": []map[string]any{
							{"id": 1, "hashString": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "name": "Movie.A", "status": 6, "percentDone": 1.0, "totalSize": 1000},
						},
						"removed": []int{2},
					},
				})
				return
			}
			// Full sync returns 2 torrents.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{"id": 1, "hashString": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "name": "Movie.A", "status": 4, "percentDone": 0.4, "totalSize": 1000},
						{"id": 2, "hashString": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "name": "Movie.B", "status": 6, "percentDone": 1.0, "totalSize": 2000},
					},
				},
			})
		case "torrent-remove":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		}
	}))
	defer srv.Close()

	inst, err := (&trPlugin{}).BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		Name:    "tr-wave8",
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	tr := inst.(*trInstance)
	defer tr.Close()

	// 1. Initial full sync.
	res1, err := tr.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{})
	if err != nil {
		t.Fatalf("ListTasks #1: %v", err)
	}
	if len(res1.Tasks) != 2 || rpcCalls.Load() != 1 {
		t.Fatalf("expected 2 tasks and 1 RPC call, got tasks=%d rpc=%d", len(res1.Tasks), rpcCalls.Load())
	}

	// 2. Immediate second call within trListCoalesceTTL serves from memory (0 extra RPCs).
	res2, err := tr.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{})
	if err != nil {
		t.Fatalf("ListTasks #2: %v", err)
	}
	if len(res2.Tasks) != 2 || rpcCalls.Load() != 1 {
		t.Fatalf("expected cache hit with 1 total RPC, got tasks=%d rpc=%d", len(res2.Tasks), rpcCalls.Load())
	}

	// 3. Expire coalesce window -> triggers recently-active delta sync.
	tr.listMu.Lock()
	tr.lastSync = time.Now().Add(-2 * trListCoalesceTTL)
	tr.listMu.Unlock()

	res3, err := tr.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{})
	if err != nil {
		t.Fatalf("ListTasks #3: %v", err)
	}
	if deltaCalls.Load() != 1 {
		t.Fatalf("expected 1 recently-active delta call, got %d", deltaCalls.Load())
	}
	if len(res3.Tasks) != 1 || res3.Tasks[0].Name != "Movie.A" || res3.Tasks[0].Progress != 1.0 {
		t.Fatalf("delta merge mismatch: %+v", res3.Tasks)
	}

	// 4. Mutation invalidates cache and forces fresh full sync on next list.
	if _, err := tr.DeleteTasks(context.Background(), vfsplugin.DownloaderDeleteRequest{
		Hashes: []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	}); err != nil {
		t.Fatalf("DeleteTasks: %v", err)
	}
	res4, err := tr.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{})
	if err != nil {
		t.Fatalf("ListTasks #4: %v", err)
	}
	if len(res4.Tasks) != 2 {
		t.Fatalf("expected fresh full sync returning 2 tasks after invalidation, got %d", len(res4.Tasks))
	}
}

func BenchmarkTR_ListTasks_CoalescedCacheHit(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Transmission-Session-Id") != "sid-bench" {
			w.Header().Set("X-Transmission-Session-Id", "sid-bench")
			w.WriteHeader(http.StatusConflict)
			return
		}
		torrents := make([]map[string]any, 50)
		for i := range torrents {
			torrents[i] = map[string]any{
				"id": i + 1, "hashString": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"name": "Movie", "status": 6, "percentDone": 1.0, "totalSize": 1000,
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result":    "success",
			"arguments": map[string]any{"torrents": torrents},
		})
	}))
	defer srv.Close()

	inst, _ := (&trPlugin{}).BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		Name:    "tr-bench",
		BaseURL: srv.URL,
	})
	tr := inst.(*trInstance)
	defer tr.Close()

	if _, err := tr.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{}); err != nil {
		b.Fatalf("warmup: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.listMu.Lock()
		tr.lastSync = time.Now()
		tr.listMu.Unlock()
		res, err := tr.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{})
		if err != nil || len(res.Tasks) != 50 {
			b.Fatalf("ListTasks failed: err=%v len=%d", err, len(res.Tasks))
		}
	}
}
