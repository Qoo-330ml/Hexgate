package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenListExportTreeEntriesConcurrentDeterministicAndCache(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var getCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/fs/list":
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			inFlight.Add(-1)

			p, _ := req["path"].(string)
			var content []map[string]any
			if p == "/" {
				for i := 1; i <= 6; i++ {
					content = append(content, map[string]any{
						"name":   fmt.Sprintf("dir%d", i),
						"is_dir": true,
					})
				}
			} else {
				content = append(content, map[string]any{
					"name":   "movie.mkv",
					"size":   2048,
					"is_dir": false,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    200,
				"message": "success",
				"data": map[string]any{
					"content": content,
					"total":   len(content),
				},
			})
		case "/api/fs/get":
			getCalls.Add(1)
			p, _ := req["path"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    200,
				"message": "success",
				"data": map[string]any{
					"name":    "movie.mkv",
					"size":    2048,
					"is_dir":  false,
					"raw_url": "https://cdn.example/" + p,
				},
			})
		case "/api/fs/remove":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    200,
				"message": "success",
				"data":    nil,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{Name: "ol-perf", BaseURL: srv.URL, Token: "tok"})
	if err != nil {
		t.Fatalf("NewDriver error: %v", err)
	}
	defer drv.Close()

	ctx := context.Background()
	entries, err := drv.ExportTreeEntries(ctx, "/", "/", 5*time.Second)
	if err != nil {
		t.Fatalf("ExportTreeEntries error: %v", err)
	}
	if len(entries) != 12 {
		t.Fatalf("expected 12 entries (6 dirs + 6 files), got %d", len(entries))
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent directory listing (maxInFlight >= 2), got %d", maxInFlight.Load())
	}
	for i := 0; i < 6; i++ {
		wantDir := fmt.Sprintf("/dir%d", i+1)
		if entries[i].Path != wantDir {
			t.Fatalf("entries[%d].Path = %q, want %q", i, entries[i].Path, wantDir)
		}
		wantFile := fmt.Sprintf("/dir%d/movie.mkv", i+1)
		if entries[6+i].Path != wantFile {
			t.Fatalf("entries[%d].Path = %q, want %q", 6+i, entries[6+i].Path, wantFile)
		}
	}

	// StatByPath should hit EntryCache populated during ExportTreeEntries/List with 0 /api/fs/get calls.
	st, err := drv.StatByPath(ctx, "/dir1/movie.mkv")
	if err != nil {
		t.Fatalf("StatByPath error: %v", err)
	}
	if st.Size != 2048 || getCalls.Load() != 0 {
		t.Fatalf("expected cache hit (size=2048, getCalls=0), got size=%d getCalls=%d", st.Size, getCalls.Load())
	}

	// Delete must invalidate cache so next StatByPath hits /api/fs/get.
	if err := drv.Delete(ctx, "/dir1/movie.mkv"); err != nil {
		t.Fatalf("Delete error: %v", err)
	}
	if _, err := drv.StatByPath(ctx, "/dir1/movie.mkv"); err != nil {
		t.Fatalf("StatByPath after delete error: %v", err)
	}
	if getCalls.Load() != 1 {
		t.Fatalf("expected cache invalidation after Delete (getCalls=1), got %d", getCalls.Load())
	}
}
