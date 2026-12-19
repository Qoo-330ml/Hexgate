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

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestPanSouConcurrentFeedAndGETPreference(t *testing.T) {
	var postCalls atomic.Int32
	var getCalls atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/search" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPost {
			postCalls.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		getCalls.Add(1)
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		inFlight.Add(-1)

		kw := r.URL.Query().Get("kw")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"merged_by_type": map[string]any{
					"115": []map[string]any{
						{
							"url":      "https://115cdn.com/s/sw_" + kw + "?password=abcd",
							"note":     "Result " + kw + " 2160p",
							"source":   "tg:channel",
							"datetime": "2026-10-01T12:00:00Z",
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	plug := &PanSouPlugin{}
	raw, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pansou-wave7",
		Name:    "Wave7 PanSou",
		Type:    "pansou",
		BaseURL: srv.URL,
		Extra: map[string]any{
			"feed_keywords": "kw1,kw2,kw3,kw4",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := raw.(*panSouInstance)
	defer inst.Close()

	// Warm GET preference with a single search: 1 POST (405) + 1 GET (200).
	if _, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Query: "warm"}); err != nil {
		t.Fatalf("warm SearchSources: %v", err)
	}
	if postCalls.Load() != 1 || getCalls.Load() != 1 {
		t.Fatalf("expected 1 POST + 1 GET on warm search, got POST=%d GET=%d", postCalls.Load(), getCalls.Load())
	}

	// FetchFeed across 4 keywords should skip POST completely and execute concurrently.
	res, err := inst.FetchFeed(context.Background(), vfsplugin.SourceFeedRequest{Limit: 40})
	if err != nil {
		t.Fatalf("FetchFeed: %v", err)
	}
	if len(res.Items) != 4 {
		t.Fatalf("expected 4 items, got %d", len(res.Items))
	}
	if postCalls.Load() != 1 {
		t.Fatalf("expected preferGET to skip POST on subsequent queries, got POST=%d", postCalls.Load())
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent FetchFeed execution (maxInFlight>=2), got %d", maxInFlight.Load())
	}
	// Deterministic ordering by keyword list.
	if res.Items[0].Title != "Result kw1 2160p" || res.Items[3].Title != "Result kw4 2160p" {
		t.Fatalf("expected deterministic keyword ordering, got first=%q last=%q", res.Items[0].Title, res.Items[3].Title)
	}
}

func BenchmarkPanSou_ParsePayload_100(b *testing.B) {
	items115 := make([]map[string]any, 60)
	for i := range items115 {
		items115[i] = map[string]any{
			"url":      fmt.Sprintf("https://115cdn.com/s/sw%06d?password=z9x8", i),
			"note":     fmt.Sprintf("沙丘2 Dune Part Two %03d 2024 2160p REMUX", i),
			"source":   "tg:share115",
			"datetime": "2026-10-01T12:00:00Z",
			"size":     42949672960,
		}
	}
	itemsQuark := make([]map[string]any, 40)
	for i := range itemsQuark {
		itemsQuark[i] = map[string]any{
			"url":      fmt.Sprintf("https://pan.quark.cn/s/qk%06d", i),
			"password": "q1w2",
			"note":     fmt.Sprintf("沙丘2 %03d 2024 4K HDR", i),
			"source":   "tg:quark4k",
			"datetime": "2026-10-01 12:00:00",
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"code": 0,
		"data": map[string]any{
			"merged_by_type": map[string]any{
				"115":   items115,
				"quark": itemsQuark,
			},
		},
	})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := parsePanSouPayload(raw, nil)
		if err != nil || len(out) != 100 {
			b.Fatalf("parsePanSouPayload failed: len=%d err=%v", len(out), err)
		}
	}
}
