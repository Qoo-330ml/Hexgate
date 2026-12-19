package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestDian115DetailCacheSingleflightAndReloginInvalidation(t *testing.T) {
	mock, srv := newMockPortalServer(t)
	defer srv.Close()

	inst := buildTestInstance(t, srv.URL, mock.validToken, nil)
	inst.client.detailCacheTTL = 30 * time.Second

	// 1. Concurrent SearchSources for the same TMDB ID collapse into 1 HTTP detail call.
	const callers = 6
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for c := 0; c < callers; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{
				TMDBID: 27205,
				Kind:   "movie",
			})
			if err != nil {
				errs <- err
				return
			}
			if len(res.Items) != 2 {
				errs <- fmt.Errorf("expected 2 items, got %d", len(res.Items))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent SearchSources error: %v", err)
	}

	mock.mu.Lock()
	callsAfterBurst := mock.detailCalls
	mock.mu.Unlock()
	if callsAfterBurst != 1 {
		t.Fatalf("expected 1 detail call after concurrent burst + cache, got %d", callsAfterBurst)
	}

	// 2. Subsequent search within TTL hits memory cache with 0 extra detail calls.
	if _, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{TMDBID: 27205, Kind: "movie"}); err != nil {
		t.Fatalf("cached SearchSources failed: %v", err)
	}
	mock.mu.Lock()
	callsAfterCache := mock.detailCalls
	mock.mu.Unlock()
	if callsAfterCache != 1 {
		t.Fatalf("expected cache hit with 1 total detail call, got %d", callsAfterCache)
	}

	// 3. Clearing cache (as relogin does) forces a fresh fetch.
	inst.client.clearDetailCache()
	if _, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{TMDBID: 27205, Kind: "movie"}); err != nil {
		t.Fatalf("post-clear SearchSources failed: %v", err)
	}
	mock.mu.Lock()
	callsAfterClear := mock.detailCalls
	mock.mu.Unlock()
	if callsAfterClear != 2 {
		t.Fatalf("expected 2 detail calls after cache clear, got %d", callsAfterClear)
	}
}

func TestDian115WaitRequestSlotNonBlockingCancel(t *testing.T) {
	cli := newDian115Client("https://example.invalid", "tok", "", "", nil, nil, 300*time.Millisecond, 4)

	// First slot returns immediately.
	if err := cli.waitRequestSlot(context.Background(), false); err != nil {
		t.Fatalf("first waitRequestSlot: %v", err)
	}

	// Second slot will sleep ~300ms outside reqMu; while it sleeps, reserveUnlockSlot must NOT block!
	ctx, cancel := context.WithCancel(context.Background())
	waitErr := make(chan error, 1)
	go func() {
		waitErr <- cli.waitRequestSlot(ctx, false)
	}()

	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	if err := cli.reserveUnlockSlot(); err != nil {
		t.Fatalf("reserveUnlockSlot failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("reserveUnlockSlot blocked on reqMu during waitRequestSlot sleep: %v", elapsed)
	}

	cancel()
	if err := <-waitErr; !vfsplugin.IsCanceled(err) {
		t.Fatalf("expected canceled error, got %v", err)
	}
}

func BenchmarkDian115_UnmarshalResourceDetail_50Shares(b *testing.B) {
	shares := make([]map[string]any, 50)
	for i := range shares {
		shares[i] = map[string]any{
			"id":                   7000 + i,
			"resource_id":          1001,
			"status":               "active",
			"share_kind":           "115",
			"unlock_cost":          8,
			"is_unlocked":          false,
			"total_size_bytes":     42949672960,
			"total_size_human":     "40.00 GB",
			"title_override":       fmt.Sprintf("Inception.2010.2160p.UHD.BluRay.REMUX.%02d", i),
			"season":               1,
			"seasons":              []int{1},
			"episodes":             []int{1, 2, 3, 4, 5, 6},
			"episode_count":        6,
			"has_chinese_subtitle": true,
			"subtitle_label":       "特效中字",
			"file_list":            []string{"S01E01.mkv", "S01E02.mkv", "S01E03.mkv", "S01E04.mkv"},
			"created_at":           "2026-12-01T10:00:00Z",
			"tag_decoded": map[string]any{
				"resolution":  "2160p",
				"source":      "REMUX",
				"video_codec": "HEVC",
				"audio_codec": "Atmos",
				"hdr":         "HDR10",
				"chn_sub":     "中字",
			},
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"code": "ok",
		"resource": map[string]any{
			"id":         1001,
			"title":      "盗梦空间",
			"media_type": "movie",
			"tmdb_id":    27205,
			"imdb_id":    "tt1375666",
			"year":       2010,
		},
		"shares": shares,
	})

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var out portalResourceDetailResponse
		if err := json.Unmarshal(raw, &out); err != nil || len(out.Shares) != 50 {
			b.Fatalf("unmarshal failed: len=%d err=%v", len(out.Shares), err)
		}
	}
}

func BenchmarkDian115_StoreGetUnlocked(b *testing.B) {
	store := newStateStore("", "bench")
	now := time.Now()
	for id := int64(1); id <= 500; id++ {
		store.SaveUnlocked(UnlockedShareRecord{
			ShareID:    id,
			ResourceID: 1001,
			URL:        fmt.Sprintf("https://115cdn.com/s/sw%06d", id),
			CostPoints: 5,
		}, now)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := store.GetUnlocked(250); !ok {
			b.Fatal("expected hit")
		}
	}
}
