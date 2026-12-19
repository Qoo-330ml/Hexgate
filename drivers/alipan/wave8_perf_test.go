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

func TestAlipan_Wave8_CoalescedRefreshDriveListAndCachedStat(t *testing.T) {
	var refreshCalls atomic.Int32
	var driveInfoCalls atomic.Int32
	var listCalls atomic.Int32
	var getCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/access_token":
			time.Sleep(15 * time.Millisecond)
			refreshCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ali-w8-tok",
				"refresh_token": "ali-w8-rt",
			})
		case "/adrive/v1.0/user/getDriveInfo":
			time.Sleep(10 * time.Millisecond)
			driveInfoCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user_id":           "u-1",
				"resource_drive_id": "drv-res",
			})
		case "/adrive/v1.0/openFile/list":
			time.Sleep(10 * time.Millisecond)
			listCalls.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["parent_file_id"] {
			case "root":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{"file_id": "f-dir", "parent_file_id": "root", "name": "TV", "type": "folder"},
					},
				})
			case "f-dir":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{"file_id": "f-vid", "parent_file_id": "f-dir", "name": "s01e01.mkv", "type": "file", "size": 4096, "content_hash": "SHA1DEMO"},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			}
		case "/adrive/v1.0/openFile/get":
			getCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"file_id": "f-vid", "name": "s01e01.mkv", "type": "file", "size": 4096})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{
		ID:            "ali-w8",
		Name:          "ali-w8",
		BaseURL:       srv.URL,
		APIURLAddress: srv.URL + "/oauth/access_token",
		RefreshToken:  "init-rt",
		UseOnlineAPI:  true,
		DriveType:     "resource",
		StateDir:      t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	// 1. 12 concurrent List("/TV") coalesce token refresh, getDriveInfo, and directory listings.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entries, err := drv.List(context.Background(), "/TV")
			if err != nil {
				t.Errorf("List failed: %v", err)
				return
			}
			if len(entries) != 1 || entries[0].Name != "s01e01.mkv" {
				t.Errorf("unexpected entries: %+v", entries)
			}
		}()
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced token refresh, got %d", got)
	}
	if got := driveInfoCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced getDriveInfo call, got %d", got)
	}
	if got := listCalls.Load(); got > 2 {
		t.Fatalf("expected <=2 coalesced openFile/list calls, got %d", got)
	}

	// 2. Subsequent StatByPath and StatByID hit EntryCache with 0 upstream API calls.
	beforeList := listCalls.Load()
	e, err := drv.StatByPath(context.Background(), "/TV/s01e01.mkv")
	if err != nil || e == nil || e.ID != "f-vid" {
		t.Fatalf("StatByPath cache hit failed: e=%+v err=%v", e, err)
	}
	e2, err := drv.StatByID(context.Background(), "f-vid")
	if err != nil || e2 == nil || e2.Name != "s01e01.mkv" {
		t.Fatalf("StatByID cache hit failed: e=%+v err=%v", e2, err)
	}
	if listCalls.Load() != beforeList || getCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls on cached StatByPath/StatByID, got listDelta=%d get=%d", listCalls.Load()-beforeList, getCalls.Load())
	}
}

func BenchmarkAlipan_StatByPath_Cached(b *testing.B) {
	drv, err := NewDriver(Config{
		ID:          "ali-bench",
		Name:        "ali-bench",
		AccessToken: "static-tok",
		BaseURL:     "http://127.0.0.1:1",
	})
	if err != nil {
		b.Fatalf("NewDriver: %v", err)
	}
	drv.cache.Put(vfsplugin.Entry{
		ID:    "f-vid",
		Ref:   "f-vid",
		Name:  "s01e01.mkv",
		Path:  "/TV/s01e01.mkv",
		Size:  4096,
		IsDir: false,
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e, err := drv.StatByPath(context.Background(), "/TV/s01e01.mkv")
		if err != nil || e.ID != "f-vid" {
			b.Fatalf("StatByPath failed: e=%+v err=%v", e, err)
		}
	}
}
