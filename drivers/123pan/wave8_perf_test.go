package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func Test123Pan_Wave8_CoalescedAuthListCachedStatAndDirectNegCache(t *testing.T) {
	var tokenCalls atomic.Int32
	var listCalls atomic.Int32
	var detailCalls atomic.Int32
	var directCalls atomic.Int32
	var downloadCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/access_token":
			time.Sleep(15 * time.Millisecond)
			tokenCalls.Add(1)
			exp := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"accessToken": "tok-w8", "expiredAt": exp},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/file/list":
			time.Sleep(10 * time.Millisecond)
			listCalls.Add(1)
			switch r.URL.Query().Get("parentFileId") {
			case "0":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"lastFileId": -1,
						"fileList": []map[string]any{
							{"fileId": 101, "filename": "Movies", "type": 1, "parentFileId": 0, "trashed": 0},
						},
					},
				})
			case "101":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"lastFileId": -1,
						"fileList": []map[string]any{
							{"fileId": 202, "filename": "demo.mkv", "type": 0, "size": 5000, "parentFileId": 101, "etag": "abc123", "trashed": 0},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"lastFileId": -1, "fileList": []any{}}})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/file/detail":
			detailCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"fileID": 202, "filename": "demo.mkv", "type": 0, "size": 5000, "parentFileID": 101},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/direct-link/url":
			directCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 40001, "message": "direct link disabled"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/file/download_info":
			downloadCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"downloadUrl": "https://cdn.123pan.test/demo.mkv?sig=w8"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{
		ID:            "123-w8",
		Name:          "123-w8",
		BaseURL:       srv.URL,
		ClientID:      "cid-w8",
		ClientSecret:  "csec-w8",
		UseDirectLink: true,
		StateDir:      t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	// 1. 12 concurrent List("/Movies") coalesce auth and directory listings.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entries, err := drv.List(context.Background(), "/Movies")
			if err != nil {
				t.Errorf("List failed: %v", err)
				return
			}
			if len(entries) != 1 || entries[0].Name != "demo.mkv" {
				t.Errorf("unexpected entries: %+v", entries)
			}
		}()
	}
	wg.Wait()

	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced access_token call, got %d", got)
	}
	if got := listCalls.Load(); got > 2 {
		t.Fatalf("expected <=2 coalesced file/list calls (root + Movies), got %d", got)
	}

	// 2. Subsequent StatByPath and StatByID hit EntryCache with 0 upstream API calls.
	beforeList := listCalls.Load()
	entry, err := drv.StatByPath(context.Background(), "/Movies/demo.mkv")
	if err != nil || entry == nil || entry.ID != "202" || entry.Size != 5000 {
		t.Fatalf("StatByPath cache hit failed: entry=%+v err=%v", entry, err)
	}
	entryByID, err := drv.StatByID(context.Background(), "202")
	if err != nil || entryByID == nil || entryByID.Name != "demo.mkv" {
		t.Fatalf("StatByID cache hit failed: entry=%+v err=%v", entryByID, err)
	}
	if listCalls.Load() != beforeList || detailCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls on cached StatByPath/StatByID, got listDelta=%d detail=%d", listCalls.Load()-beforeList, detailCalls.Load())
	}

	// 3. Direct-link negative cache avoids repeated failing direct-link API calls.
	for i := 0; i < 3; i++ {
		st, err := drv.ResolveStream(context.Background(), "202", "Infuse/8")
		if err != nil || st == nil || st.URL == "" {
			t.Fatalf("ResolveStream #%d failed: st=%+v err=%v", i, st, err)
		}
	}
	if got := directCalls.Load(); got != 1 {
		t.Fatalf("expected direct-link negative cache to limit failures to 1 call, got %d", got)
	}
	if got := downloadCalls.Load(); got != 3 {
		t.Fatalf("expected 3 fallback download_info calls, got %d", got)
	}
}

func Benchmark123Pan_StatByPath_Cached(b *testing.B) {
	drv, err := NewDriver(Config{
		ID:      "123-bench",
		Name:    "123-bench",
		Token:   "static-tok",
		BaseURL: "http://127.0.0.1:1",
	})
	if err != nil {
		b.Fatalf("NewDriver: %v", err)
	}
	drv.cache.Put(vfsplugin.Entry{
		ID:    "202",
		Ref:   "202",
		Name:  "demo.mkv",
		Path:  "/Movies/demo.mkv",
		Size:  5000,
		IsDir: false,
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e, err := drv.StatByPath(context.Background(), "/Movies/demo.mkv")
		if err != nil || e.ID != "202" {
			b.Fatalf("StatByPath failed: e=%+v err=%v", e, err)
		}
	}
}
