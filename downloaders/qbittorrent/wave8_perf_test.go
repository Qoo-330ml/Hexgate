package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestQB_Wave8_IncrementalSyncCompletedFilesAndCoalescedAuth(t *testing.T) {
	var loginCalls atomic.Int32
	var maindataCalls atomic.Int32
	var filesCalls atomic.Int32
	var lastRID atomic.Int64

	hashes := []string{
		"1111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222",
		"3333333333333333333333333333333333333333",
		"4444444444444444444444444444444444444444",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			time.Sleep(15 * time.Millisecond)
			loginCalls.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-wave8"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v5.0.0"))
		case "/api/v2/sync/maindata":
			n := maindataCalls.Add(1)
			rid := r.URL.Query().Get("rid")
			if rid == "0" {
				lastRID.Store(0)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid": 12,
					"server_state": map[string]any{
						"free_space_on_disk": int64(9876543210),
					},
				})
				return
			}
			if rid == "12" {
				lastRID.Store(12)
				// Delta omits server_state when free space did not change.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"rid": 12 + int(n),
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"rid": 99})
		case "/api/v2/torrents/info":
			list := make([]map[string]any, 0, len(hashes))
			for i, h := range hashes {
				prog := 1.0
				state := "uploading"
				if i == len(hashes)-1 {
					prog = 0.5 // still downloading -> must not be cached as completed
					state = "downloading"
				}
				list = append(list, map[string]any{
					"hash":     h,
					"name":     fmt.Sprintf("Torrent-%d", i),
					"state":    state,
					"progress": prog,
					"size":     1024,
				})
			}
			_ = json.NewEncoder(w).Encode(list)
		case "/api/v2/torrents/files":
			filesCalls.Add(1)
			h := r.URL.Query().Get("hash")
			prog := 1.0
			if h == hashes[len(hashes)-1] {
				prog = 0.5
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"index": 0, "name": "video.mkv", "size": 1024, "progress": prog, "priority": 1},
			})
		case "/api/v2/torrents/filePrio":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	inst, err := (&qbPlugin{}).BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		Name:     "qb-wave8",
		BaseURL:  srv.URL,
		Username: "admin",
		Password: "secret",
		Extra:    map[string]any{"default_save_path": "/downloads"},
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	qb := inst.(*qbInstance)
	defer qb.Close()

	// 1. Concurrent auth & status calls coalesce login and sync/maindata.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := qb.GetDownloaderStatus(context.Background())
			if err != nil {
				t.Errorf("GetDownloaderStatus failed: %v", err)
				return
			}
			if st.FreeSpaceBytes != 9876543210 {
				t.Errorf("expected free space 9876543210, got %d", st.FreeSpaceBytes)
			}
		}()
	}
	wg.Wait()
	if got := loginCalls.Load(); got != 1 {
		t.Fatalf("expected coalesced single login call, got %d", got)
	}

	// 2. Subsequent GetDownloaderStatus sends incremental rid=12 and keeps cached FreeSpaceBytes.
	st2, err := qb.GetDownloaderStatus(context.Background())
	if err != nil {
		t.Fatalf("second GetDownloaderStatus: %v", err)
	}
	if lastRID.Load() != 12 {
		t.Fatalf("expected incremental rid=12 on second sync, got %d", lastRID.Load())
	}
	if st2.FreeSpaceBytes != 9876543210 {
		t.Fatalf("expected preserved cached free space 9876543210, got %d", st2.FreeSpaceBytes)
	}

	// 3. ListTasks with IncludeFiles fetches all 4 torrents on first poll, then only the 1 incomplete torrent on second poll.
	res1, err := qb.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{IncludeFiles: true})
	if err != nil {
		t.Fatalf("ListTasks #1: %v", err)
	}
	if len(res1.Tasks) != 4 || filesCalls.Load() != 4 {
		t.Fatalf("expected 4 tasks and 4 file fetches, got tasks=%d filesCalls=%d", len(res1.Tasks), filesCalls.Load())
	}

	res2, err := qb.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{IncludeFiles: true})
	if err != nil {
		t.Fatalf("ListTasks #2: %v", err)
	}
	if len(res2.Tasks) != 4 {
		t.Fatalf("expected 4 tasks on #2, got %d", len(res2.Tasks))
	}
	if got := filesCalls.Load(); got != 5 {
		t.Fatalf("expected only 1 additional file fetch (for incomplete torrent), got total %d", got)
	}

	// 4. SetFileSelection invalidates cached files for that torrent when selection changes.
	if _, err := qb.SetFileSelection(context.Background(), vfsplugin.DownloaderSelectFilesRequest{
		InfoHash:        hashes[0],
		SelectedIndices: []int{},
	}); err != nil {
		t.Fatalf("SetFileSelection: %v", err)
	}
	if _, err := qb.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{IncludeFiles: true}); err != nil {
		t.Fatalf("ListTasks #3: %v", err)
	}
	// SetFileSelection called fetchFiles (+1 -> 6), then ListTasks #3 fetched invalidated hashes[0] + incomplete hashes[3] (+2 -> 8).
	if got := filesCalls.Load(); got != 8 {
		t.Fatalf("expected 8 total file fetches after invalidation, got %d", got)
	}
}

func BenchmarkQB_ListTasks_CachedCompletedFiles_20(b *testing.B) {
	hashes := make([]string, 20)
	list := make([]map[string]any, 20)
	for i := 0; i < 20; i++ {
		h := fmt.Sprintf("%040x", i+1)
		hashes[i] = h
		list[i] = map[string]any{
			"hash":     h,
			"name":     fmt.Sprintf("Show.S01E%02d", i+1),
			"state":    "uploading",
			"progress": 1.0,
			"size":     1024 * 1024,
		}
	}
	infoBytes, _ := json.Marshal(list)
	filesBytes, _ := json.Marshal([]map[string]any{
		{"index": 0, "name": "episode.mkv", "size": 1024 * 1024, "progress": 1.0, "priority": 1},
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/torrents/info":
			_, _ = w.Write(infoBytes)
		case "/api/v2/torrents/files":
			_, _ = w.Write(filesBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	inst, _ := (&qbPlugin{}).BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		Name:    "qb-bench",
		BaseURL: srv.URL,
	})
	qb := inst.(*qbInstance)
	defer qb.Close()

	// Warm completed files cache.
	if _, err := qb.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{IncludeFiles: true}); err != nil {
		b.Fatalf("warmup: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := qb.ListTasks(context.Background(), vfsplugin.DownloaderListRequest{IncludeFiles: true})
		if err != nil || len(res.Tasks) != 20 {
			b.Fatalf("ListTasks failed: err=%v len=%d", err, len(res.Tasks))
		}
	}
}
