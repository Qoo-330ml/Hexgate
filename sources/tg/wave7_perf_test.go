package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func seedWave7HistoryIndex(tb testing.TB, count int) *historyIndexStore {
	tb.Helper()
	store, err := openHistoryIndex(tb.TempDir())
	if err != nil {
		tb.Fatalf("openHistoryIndex: %v", err)
	}
	tb.Cleanup(func() { _ = store.Close() })

	now := time.Now().Unix()
	ch1 := make([]vfsplugin.SourceItem, 0, count/2)
	ch2 := make([]vfsplugin.SourceItem, 0, count-count/2)
	for i := 0; i < count; i++ {
		title := fmt.Sprintf("Movie.Alpha.%04d.2025.2160p.REMUX.HDR.中字", i)
		tmdb := 10000 + i
		if i == count-7 {
			title = "沙丘2 Dune Part Two 2024 2160p UHD BluRay REMUX 特效中字"
			tmdb = 693134
		}
		item := vfsplugin.SourceItem{
			ExternalID:  fmt.Sprintf("tg:ext-%05d", i),
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       title,
			Subtitle:    fmt.Sprintf("TG 频道发布 #%d", i),
			DetailURL:   fmt.Sprintf("https://t.me/share115/%d", 1000+i),
			DownloadURL: fmt.Sprintf("https://115cdn.com/s/sw%06d", i),
			ReceiveCode: "a1b2",
			TMDBID:      tmdb,
			PublishedAt: now - int64(i*60),
		}
		if i%2 == 0 {
			ch1 = append(ch1, item)
		} else {
			ch2 = append(ch2, item)
		}
	}
	n, err := store.UpsertChannelBatches(context.Background(), []channelUpsertBatch{
		{ChannelKey: "share115_a", ChannelLabel: "115分享A", Items: ch1},
		{ChannelKey: "share115_b", ChannelLabel: "115分享B", Items: ch2},
	})
	if err != nil {
		tb.Fatalf("UpsertChannelBatches: %v", err)
	}
	if n != count {
		tb.Fatalf("expected %d upserted items, got %d", count, n)
	}
	return store
}

func TestHistoryIndexFTS5SearchAndConcurrentReads(t *testing.T) {
	store := seedWave7HistoryIndex(t, 400)
	if !store.ftsEnabled {
		t.Log("FTS5 not enabled in this sqlite build; fallback LIKE path verified")
	}

	ctx := context.Background()
	items, err := store.Search(ctx, historySearchOptions{
		Query:              "Dune Part Two",
		IncludeAllChannels: true,
		Limit:              10,
	})
	if err != nil {
		t.Fatalf("Search(Dune Part Two) failed: %v", err)
	}
	if len(items) != 1 || items[0].TMDBID != 693134 {
		t.Fatalf("unexpected search hits: %+v", items)
	}

	// Concurrent reads against the read-only connection pool + concurrent stats.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if id%2 == 0 {
					res, sErr := store.Search(ctx, historySearchOptions{
						Query:              "沙丘2",
						IncludeAllChannels: true,
						Limit:              5,
					})
					if sErr != nil || len(res) != 1 {
						t.Errorf("concurrent search failed: len=%d err=%v", len(res), sErr)
						return
					}
				} else {
					res, sErr := store.Search(ctx, historySearchOptions{
						TMDBID:             693134,
						IncludeAllChannels: true,
						Limit:              5,
					})
					if sErr != nil || len(res) != 1 {
						t.Errorf("concurrent TMDB search failed: len=%d err=%v", len(res), sErr)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func BenchmarkHistoryIndex_SearchFTS5_2000(b *testing.B) {
	store := seedWave7HistoryIndex(b, 2000)
	if !store.ftsEnabled {
		b.Skip("sqlite build lacks FTS5")
	}
	ctx := context.Background()
	opts := historySearchOptions{
		Query:              "Dune Part Two",
		IncludeAllChannels: true,
		Limit:              20,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := store.Search(ctx, opts)
		if err != nil || len(res) != 1 {
			b.Fatalf("search failed: len=%d err=%v", len(res), err)
		}
	}
}

func BenchmarkHistoryIndex_SearchLIKE_2000(b *testing.B) {
	store := seedWave7HistoryIndex(b, 2000)
	store.ftsEnabled = false
	ctx := context.Background()
	opts := historySearchOptions{
		Query:              "Dune Part Two",
		IncludeAllChannels: true,
		Limit:              20,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := store.Search(ctx, opts)
		if err != nil || len(res) != 1 {
			b.Fatalf("search failed: len=%d err=%v", len(res), err)
		}
	}
}

func BenchmarkHistoryIndex_UpsertChannelBatches_200(b *testing.B) {
	store, err := openHistoryIndex(b.TempDir())
	if err != nil {
		b.Fatalf("openHistoryIndex: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Now().Unix()
	items := make([]vfsplugin.SourceItem, 200)
	for i := range items {
		items[i] = vfsplugin.SourceItem{
			ExternalID:  fmt.Sprintf("tg:bench-%04d", i),
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       fmt.Sprintf("Bench.Show.S01E%02d.2160p.WEB-DL", i+1),
			DetailURL:   fmt.Sprintf("https://t.me/bench/%d", 5000+i),
			DownloadURL: fmt.Sprintf("https://115cdn.com/s/bench%04d", i),
			PublishedAt: now - int64(i*10),
		}
	}
	batches := []channelUpsertBatch{
		{ChannelKey: "bench_a", ChannelLabel: "Bench A", Items: items[:100]},
		{ChannelKey: "bench_b", ChannelLabel: "Bench B", Items: items[100:]},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.UpsertChannelBatches(ctx, batches); err != nil {
			b.Fatalf("UpsertChannelBatches: %v", err)
		}
	}
}
