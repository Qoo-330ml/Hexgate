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

func TestCloud189_Wave8_CoalescedSessionListAndCachedStat(t *testing.T) {
	var refreshCalls atomic.Int32
	var sessionCalls atomic.Int32
	var listCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/oauth2/refreshToken.do":
			time.Sleep(15 * time.Millisecond)
			refreshCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":       0,
				"accessToken":  "189-w8-at",
				"refreshToken": "189-w8-rt",
				"expiresIn":    3600,
			})
		case "/getSessionForPC.action":
			time.Sleep(10 * time.Millisecond)
			sessionCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"res_code":            0,
				"loginName":           "13900001111",
				"sessionKey":          "sess-key-w8",
				"sessionSecret":       "0123456789abcdef0123456789abcdef",
				"familySessionKey":    "fam-key-w8",
				"familySessionSecret": "fedcba9876543210fedcba9876543210",
			})
		case "/listFiles.action":
			time.Sleep(10 * time.Millisecond)
			listCalls.Add(1)
			switch r.URL.Query().Get("folderId") {
			case "-11":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"fileListAO": map[string]any{
						"count": 1,
						"folderList": []map[string]any{
							{"id": "1001", "parentId": "-11", "name": "Movies", "lastOpTime": "2026-05-01 10:00:00"},
						},
						"fileList": []any{},
					},
				})
			case "1001":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"fileListAO": map[string]any{
						"count":      1,
						"folderList": []any{},
						"fileList": []map[string]any{
							{"id": "2002", "name": "4k.mkv", "size": 123456, "md5": "ABCD", "lastOpTime": "2026-05-02 11:00:00"},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"fileListAO": map[string]any{"count": 0, "folderList": []any{}, "fileList": []any{}},
				})
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{
		ID:           "189-w8",
		Name:         "189-w8",
		APIURL:       srv.URL,
		AuthURL:      srv.URL,
		UploadURL:    srv.URL,
		RefreshToken: "init-rt",
		StateDir:     t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	// 1. 12 concurrent List("/Movies") coalesce token refresh, session init, and folder listings.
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
			if len(entries) != 1 || entries[0].Name != "4k.mkv" {
				t.Errorf("unexpected entries: %+v", entries)
			}
		}()
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced refreshToken call, got %d", got)
	}
	if got := sessionCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced getSessionForPC call, got %d", got)
	}
	if got := listCalls.Load(); got > 2 {
		t.Fatalf("expected <=2 coalesced listFiles calls, got %d", got)
	}

	// 2. Subsequent StatByPath hits EntryCache with 0 upstream calls.
	beforeList := listCalls.Load()
	e, err := drv.StatByPath(context.Background(), "/Movies/4k.mkv")
	if err != nil || e == nil || e.ID != "2002" || e.Size != 123456 {
		t.Fatalf("StatByPath cache hit failed: e=%+v err=%v", e, err)
	}
	if listCalls.Load() != beforeList {
		t.Fatalf("expected 0 upstream calls on cached StatByPath, got delta=%d", listCalls.Load()-beforeList)
	}
}

func BenchmarkCloud189_StatByPath_Cached(b *testing.B) {
	drv, err := NewDriver(Config{
		ID:          "189-bench",
		Name:        "189-bench",
		AccessToken: "static-at",
		APIURL:      "http://127.0.0.1:1",
	})
	if err != nil {
		b.Fatalf("NewDriver: %v", err)
	}
	drv.cache.Put(vfsplugin.Entry{
		ID:    "2002",
		Ref:   "2002",
		Name:  "4k.mkv",
		Path:  "/Movies/4k.mkv",
		Size:  123456,
		IsDir: false,
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e, err := drv.StatByPath(context.Background(), "/Movies/4k.mkv")
		if err != nil || e.ID != "2002" {
			b.Fatalf("StatByPath failed: e=%+v err=%v", e, err)
		}
	}
}
