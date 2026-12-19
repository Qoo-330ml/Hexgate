package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestGuangyaPan_Wave8_ConcurrentRaceSafeListAndCachedStat(t *testing.T) {
	var refreshCalls atomic.Int32
	var listCalls atomic.Int32
	var detailCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/auth/token":
			time.Sleep(10 * time.Millisecond)
			refreshCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "gy-w8-at",
				"refresh_token": "gy-w8-rt",
				"expires_in":    7200,
			})
		case "/userres/v1/file/get_file_list":
			time.Sleep(10 * time.Millisecond)
			listCalls.Add(1)
			var body struct {
				ParentID string `json:"parentId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body.ParentID {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "dir-1", "fileName": "Anime", "resType": 2, "utime": 1700000000},
						},
					},
				})
			case "dir-1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"total": 1,
						"list": []map[string]any{
							{"fileId": "file-1", "parentId": "dir-1", "fileName": "ep01.mkv", "fileSize": 8888, "resType": 1, "md5": "deadbeef", "utime": 1700000001},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"total": 0, "list": []any{}}})
			}
		case "/userres/v1/file/get_file_detail":
			detailCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"fileInfo": map[string]any{"fileId": "file-1", "parentId": "dir-1", "fileName": "ep01.mkv", "fileSize": 8888, "resType": 1}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	targetURL, _ := url.Parse(srv.URL)
	httpCli := &http.Client{
		Transport: &rewriteTransport{target: targetURL, base: srv.Client().Transport},
		Timeout:   10 * time.Second,
	}

	drv, err := NewDriver(Config{
		ID:           "gy-w8",
		Name:         "gy-w8",
		RefreshToken: "init-rt",
		StateDir:     t.TempDir(),
		HTTPClient:   httpCli,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	// 1. 12 concurrent List("/Anime") exercise race-safe client mutex + listFlight coalescing.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entries, err := drv.List(context.Background(), "/Anime")
			if err != nil {
				t.Errorf("List failed: %v", err)
				return
			}
			if len(entries) != 1 || entries[0].Name != "ep01.mkv" {
				t.Errorf("unexpected entries: %+v", entries)
			}
		}()
	}
	wg.Wait()

	if got := listCalls.Load(); got > 2 {
		t.Fatalf("expected <=2 coalesced get_file_list calls, got %d", got)
	}

	// 2. Subsequent StatByPath and StatByID hit EntryCache with 0 upstream API calls.
	beforeList := listCalls.Load()
	e, err := drv.StatByPath(context.Background(), "/Anime/ep01.mkv")
	if err != nil || e == nil || e.ID != "file-1" || e.Size != 8888 {
		t.Fatalf("StatByPath cache hit failed: e=%+v err=%v", e, err)
	}
	e2, err := drv.StatByID(context.Background(), "file-1")
	if err != nil || e2 == nil || e2.Name != "ep01.mkv" {
		t.Fatalf("StatByID cache hit failed: e=%+v err=%v", e2, err)
	}
	if listCalls.Load() != beforeList || detailCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls on cached StatByPath/StatByID, got listDelta=%d detail=%d", listCalls.Load()-beforeList, detailCalls.Load())
	}
}

func BenchmarkGuangyaPan_StatByPath_Cached(b *testing.B) {
	drv, err := NewDriver(Config{
		ID:          "gy-bench",
		Name:        "gy-bench",
		AccessToken: "static-at",
	})
	if err != nil {
		b.Fatalf("NewDriver: %v", err)
	}
	drv.cache.Put(vfsplugin.Entry{
		ID:    "file-1",
		Ref:   "file-1",
		Name:  "ep01.mkv",
		Path:  "/Anime/ep01.mkv",
		Size:  8888,
		IsDir: false,
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e, err := drv.StatByPath(context.Background(), "/Anime/ep01.mkv")
		if err != nil || e.ID != "file-1" {
			b.Fatalf("StatByPath failed: e=%+v err=%v", e, err)
		}
	}
}
