package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/subscription"
)

func TestDownloadCompleteMonitor_PruneKeepsHintForActiveTorrentOver48Hours(t *testing.T) {
	mon := &downloadCompleteOrganizerMonitor{
		states:     make(map[string]downloadTorrentWatchState),
		hintsByKey: make(map[string]downloadHintEntry),
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	oldRecorded := now.Add(-72 * time.Hour)

	mon.mu.Lock()
	mon.hintsByKey["qb1:slow-active"] = downloadHintEntry{
		hint:       subscription.MediaPipelineHint{TMDBID: 12345},
		recordedAt: oldRecorded,
	}
	mon.hintsByKey["qb1:dead-old"] = downloadHintEntry{
		hint:       subscription.MediaPipelineHint{TMDBID: 99999},
		recordedAt: oldRecorded,
	}
	mon.mu.Unlock()

	mon.prune("qb1", map[string]struct{}{"qb1:slow-active": {}}, now)

	hint, ok := mon.popHint("qb1:slow-active")
	if !ok || hint.TMDBID != 12345 {
		t.Fatalf("expected active >48h torrent hint to be preserved, got (%+v, %v)", hint, ok)
	}
	if _, ok := mon.popHint("qb1:dead-old"); ok {
		t.Fatal("expected disappeared >48h torrent hint to be pruned")
	}
}

func TestCloudOffline115ListCache_CallerCancelDoesNotAbortPeerWaiter(t *testing.T) {
	cache := newCloudOffline115ListCache(30 * time.Second)
	started := make(chan struct{})
	release := make(chan struct{})
	var fetches atomic.Int32

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	var wg sync.WaitGroup
	var err1, err2 error
	var tasks2 []cloudOffline115Task

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, err1 = cache.getPage(ctx1, "drv1", 1, func(fctx context.Context, page int) ([]cloudOffline115Task, error) {
			fetches.Add(1)
			close(started)
			select {
			case <-release:
				return []cloudOffline115Task{{InfoHash: "abc"}}, nil
			case <-fctx.Done():
				return nil, fctx.Err()
			}
		})
	}()

	<-started
	go func() {
		defer wg.Done()
		tasks2, _, err2 = cache.getPage(context.Background(), "drv1", 1, func(fctx context.Context, page int) ([]cloudOffline115Task, error) {
			fetches.Add(1)
			return nil, errors.New("unexpected duplicate fetch")
		})
	}()

	time.Sleep(15 * time.Millisecond)
	cancel1()
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err1)
	}
	if err2 != nil || len(tasks2) != 1 || tasks2[0].InfoHash != "abc" {
		t.Fatalf("caller 2 got (%+v, %v), want 1 task", tasks2, err2)
	}
	if fetches.Load() != 1 {
		t.Fatalf("expected 1 fetch call, got %d", fetches.Load())
	}
}
