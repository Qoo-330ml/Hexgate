package server

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestCloudOffline115ListCacheInvalidateDoesNotBlockOnInflightRPC(t *testing.T) {
	// 1. Singleflight coalescing: two concurrent callers for the same page issue only 1 RPC.
	sfCache := newCloudOffline115ListCache(30 * time.Second)
	sfEntered := make(chan struct{})
	sfRelease := make(chan struct{})
	var sfCalls atomic.Int32
	var sfWG sync.WaitGroup
	sfWG.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer sfWG.Done()
			tasks, _, err := sfCache.getPage(context.Background(), "115-sf", 1, func(_ context.Context, _ int) ([]cloudOffline115Task, error) {
				if sfCalls.Add(1) == 1 {
					close(sfEntered)
				}
				<-sfRelease
				return []cloudOffline115Task{{InfoHash: "shared-hash", Name: "shared"}}, nil
			})
			if err != nil || len(tasks) != 1 || tasks[0].InfoHash != "shared-hash" {
				t.Errorf("unexpected singleflight result: tasks=%+v err=%v", tasks, err)
			}
		}()
	}
	select {
	case <-sfEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for singleflight fetchFn")
	}
	time.Sleep(15 * time.Millisecond)
	close(sfRelease)
	sfWG.Wait()
	if got := sfCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight coalescing to invoke fetchFn once, got %d", got)
	}

	// 2. Non-blocking invalidate during slow RPC + stale response must not pollute cache.
	cache := newCloudOffline115ListCache(30 * time.Second)
	entered := make(chan struct{})
	release := make(chan struct{})
	var fetchCount atomic.Int32

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = cache.getPage(context.Background(), "115-main", 1, func(_ context.Context, page int) ([]cloudOffline115Task, error) {
			if fetchCount.Add(1) == 1 {
				close(entered)
			}
			<-release
			return []cloudOffline115Task{{InfoHash: "stale-hash", Name: "stale"}}, nil
		})
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fetchFn to start")
	}

	// Invalidate must complete immediately without waiting for the blocked network RPC.
	invStart := time.Now()
	cache.invalidate("115-main")
	if elapsed := time.Since(invStart); elapsed > 100*time.Millisecond {
		t.Fatalf("invalidate blocked on in-flight RPC for %v", elapsed)
	}

	close(release)
	wg.Wait()

	// Because invalidate() occurred while the first RPC was in flight, the stale result must NOT be cached.
	freshTasks, _, err := cache.getPage(context.Background(), "115-main", 1, func(_ context.Context, _ int) ([]cloudOffline115Task, error) {
		fetchCount.Add(1)
		return []cloudOffline115Task{{InfoHash: "fresh-hash", Name: "fresh"}}, nil
	})
	if err != nil {
		t.Fatalf("fresh getPage failed: %v", err)
	}
	if len(freshTasks) != 1 || freshTasks[0].InfoHash != "fresh-hash" {
		t.Fatalf("expected fresh-hash after mid-flight invalidate, got %+v", freshTasks)
	}
	if got := fetchCount.Load(); got != 2 {
		t.Fatalf("expected second RPC after mid-flight invalidate, got %d", got)
	}
}

func TestActiveSearchDoesNotMintPayloadTokenBeforeFiltering(t *testing.T) {
	sourcePayloadTokens.mu.Lock()
	beforeCount := len(sourcePayloadTokens.entries)
	sourcePayloadTokens.mu.Unlock()

	raw := vfsplugin.SourceItem{
		ExternalID:  "noise-999",
		Title:       "Completely Unrelated Documentary 2020 1080p",
		SourceKind:  "torrent",
		DownloadURL: "https://pt.example.com/download.php?id=999&passkey=TOPSECRET",
	}
	item, cand, parsed, pendingToken := buildActiveSearchResultItem("pt-1", "PT", "pt", raw)
	if item.PayloadToken != "" {
		t.Fatalf("buildActiveSearchResultItem must defer token minting until after filtering, got %q", item.PayloadToken)
	}
	if item.DownloadURL != "" {
		t.Fatalf("PT download URL must still be redacted before filtering, got %q", item.DownloadURL)
	}
	if pendingToken == nil || pendingToken.downloadURL == "" {
		t.Fatalf("expected pendingToken metadata to be returned for deferred minting")
	}

	req := activeSourceSearchRequest{Query: "沙丘2", OriginalTitle: "Dune: Part Two", Kind: "movie", Year: 2024}
	pq := prepareActiveSearchQuery(req)
	relevant, _ := evaluateActiveSearchRelevancePrepared(pq, "pt", raw, item, cand, parsed)
	if relevant {
		t.Fatal("expected unrelated item to be filtered out")
	}

	sourcePayloadTokens.mu.Lock()
	afterCount := len(sourcePayloadTokens.entries)
	sourcePayloadTokens.mu.Unlock()
	if afterCount != beforeCount {
		t.Fatalf("filtered item must not mint payload tokens, before=%d after=%d", beforeCount, afterCount)
	}
}

func BenchmarkActiveSearchRelevance_Prepared_200(b *testing.B) {
	req := activeSourceSearchRequest{
		Query:         "庆余年",
		OriginalTitle: "Joy of Life",
		Aliases:       []string{"慶餘年", "Qing Yu Nian", "Joy of Life S02"},
		Kind:          "tv",
		Year:          2024,
	}
	type sample struct {
		raw    vfsplugin.SourceItem
		item   activeSearchResultItem
		cand   matcher.CandidateInput
		parsed matcher.ParsedCandidate
	}
	samples := make([]sample, 200)
	for i := range samples {
		title := fmt.Sprintf("Unrelated Show %03d S01E01 2024 2160p WEB-DL H265", i)
		if i%10 == 0 {
			title = fmt.Sprintf("庆余年 第二季 Joy.of.Life.S02E%02d.2024.2160p.WEB-DL.H265", i/10+1)
		}
		raw := vfsplugin.SourceItem{
			ExternalID: fmt.Sprintf("ext-%d", i),
			Title:      title,
			Subtitle:   "简介：这是一段很长的剧情简介，包含无关演员和导演信息",
			SourceKind: "cloud_share",
		}
		item, cand, parsed, _ := buildActiveSearchResultItem("tg-1", "TG", "tg", raw)
		samples[i] = sample{raw: raw, item: item, cand: cand, parsed: parsed}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pq := prepareActiveSearchQuery(req)
		for j := range samples {
			s := &samples[j]
			_, _ = evaluateActiveSearchRelevancePrepared(pq, "tg", s.raw, s.item, s.cand, s.parsed)
		}
	}
}

func BenchmarkActiveSearchRelevance_Unprepared_200(b *testing.B) {
	req := activeSourceSearchRequest{
		Query:         "庆余年",
		OriginalTitle: "Joy of Life",
		Aliases:       []string{"慶餘年", "Qing Yu Nian", "Joy of Life S02"},
		Kind:          "tv",
		Year:          2024,
	}
	type sample struct {
		raw    vfsplugin.SourceItem
		item   activeSearchResultItem
		cand   matcher.CandidateInput
		parsed matcher.ParsedCandidate
	}
	samples := make([]sample, 200)
	for i := range samples {
		title := fmt.Sprintf("Unrelated Show %03d S01E01 2024 2160p WEB-DL H265", i)
		if i%10 == 0 {
			title = fmt.Sprintf("庆余年 第二季 Joy.of.Life.S02E%02d.2024.2160p.WEB-DL.H265", i/10+1)
		}
		raw := vfsplugin.SourceItem{
			ExternalID: fmt.Sprintf("ext-%d", i),
			Title:      title,
			Subtitle:   "简介：这是一段很长的剧情简介，包含无关演员和导演信息",
			SourceKind: "cloud_share",
		}
		item, cand, parsed, _ := buildActiveSearchResultItem("tg-1", "TG", "tg", raw)
		samples[i] = sample{raw: raw, item: item, cand: cand, parsed: parsed}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range samples {
			s := &samples[j]
			_, _ = evaluateActiveSearchRelevance(req, "tg", s.raw, s.item, s.cand, s.parsed)
		}
	}
}
