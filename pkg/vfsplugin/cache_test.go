package vfsplugin

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEntryCache_TTLAndBoundedEviction(t *testing.T) {
	c := NewEntryCache(40*time.Millisecond, 20)
	c.SetRootID("root-0")

	if id, ok := c.GetID("/"); !ok || id != "root-0" {
		t.Fatalf("expected root-0, got %q ok=%v", id, ok)
	}

	batch := make([]Entry, 0, 35)
	for i := 0; i < 35; i++ {
		batch = append(batch, Entry{
			ID:   fmt.Sprintf("id-%d", i),
			Name: fmt.Sprintf("file-%d.mkv", i),
			Path: fmt.Sprintf("/Movies/file-%d.mkv", i),
			Size: int64(i + 1),
		})
	}
	c.PutBatch(batch)

	// Bounded eviction must cap byPath well under unbounded growth while preserving root.
	if n := c.Len(); n > 20 {
		t.Fatalf("expected bounded len <= 20, got %d", n)
	}
	if id, ok := c.GetID("/"); !ok || id != "root-0" {
		t.Fatalf("expected root-0 preserved after eviction, got %q ok=%v", id, ok)
	}

	// Put a fresh entry and verify Get / GetID / GetByID / GetName.
	e := Entry{ID: "fresh-1", Name: "fresh.mkv", Path: "/Movies/fresh.mkv", Size: 42}
	c.Put(e)
	if got, ok := c.Get("/Movies/fresh.mkv"); !ok || got.ID != "fresh-1" || got.Size != 42 {
		t.Fatalf("Get mismatch: %+v ok=%v", got, ok)
	}
	if got, ok := c.GetByID("fresh-1"); !ok || got.Name != "fresh.mkv" {
		t.Fatalf("GetByID mismatch: %+v ok=%v", got, ok)
	}
	if name, ok := c.GetName("fresh-1"); !ok || name != "fresh.mkv" {
		t.Fatalf("GetName mismatch: %q ok=%v", name, ok)
	}

	// Wait for TTL expiry; normal entry expires, root survives.
	time.Sleep(60 * time.Millisecond)
	if _, ok := c.Get("/Movies/fresh.mkv"); ok {
		t.Fatalf("expected /Movies/fresh.mkv to expire after TTL")
	}
	if _, ok := c.GetByID("fresh-1"); ok {
		t.Fatalf("expected fresh-1 to expire after TTL")
	}
	if id, ok := c.GetID("/"); !ok || id != "root-0" {
		t.Fatalf("expected root-0 to never expire on TTL, got %q ok=%v", id, ok)
	}

	// Clear drops entries while keeping root binding.
	c.Put(e)
	c.Clear()
	if _, ok := c.Get("/Movies/fresh.mkv"); ok {
		t.Fatalf("expected cache cleared")
	}
	if id, ok := c.GetID("/"); !ok || id != "root-0" {
		t.Fatalf("expected root-0 preserved after Clear, got %q ok=%v", id, ok)
	}
}

func TestFlightGroup_CoalesceAndCancel(t *testing.T) {
	var fg FlightGroup[string]
	var calls atomic.Int32
	gate := make(chan struct{})

	const workers = 16
	var wg sync.WaitGroup
	results := make([]string, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			val, err := fg.Do(context.Background(), "same-key", func(ctx context.Context) (string, error) {
				calls.Add(1)
				<-gate
				return "shared-value", nil
			})
			results[idx] = val
			errs[idx] = err
		}(i)
	}

	// Wait until leader is inside fn.
	deadline := time.Now().Add(time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 in-flight call, got %d", calls.Load())
	}

	// A follower with a short timeout must return context.DeadlineExceeded without aborting the leader.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, cErr := fg.Do(cancelCtx, "same-key", func(ctx context.Context) (string, error) {
		t.Errorf("follower should not execute fn")
		return "", nil
	})
	if cErr != context.DeadlineExceeded {
		t.Fatalf("expected context.DeadlineExceeded for timed-out follower, got %v", cErr)
	}

	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 leader execution, got %d", calls.Load())
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil || results[i] != "shared-value" {
			t.Fatalf("worker %d got val=%q err=%v", i, results[i], errs[i])
		}
	}
}

func BenchmarkEntryCache_GetHit(b *testing.B) {
	c := NewEntryCache(time.Minute, 20000)
	c.Put(Entry{ID: "f-100", Name: "movie.mkv", Path: "/Movies/movie.mkv", Size: 1024})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := c.Get("/Movies/movie.mkv"); !ok {
			b.Fatal("cache miss")
		}
	}
}

func BenchmarkEntryCache_PutBatch_1000(b *testing.B) {
	entries := make([]Entry, 1000)
	for i := range entries {
		entries[i] = Entry{
			ID:   fmt.Sprintf("id-%d", i),
			Name: fmt.Sprintf("ep-%03d.mkv", i),
			Path: fmt.Sprintf("/TV/Show/ep-%03d.mkv", i),
			Size: int64(i * 1024),
		}
	}
	c := NewEntryCache(time.Minute, 20000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.PutBatch(entries)
	}
}

func BenchmarkFlightGroup_Coalesced(b *testing.B) {
	var fg FlightGroup[int]
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			v, err := fg.Do(context.Background(), "hot-key", func(ctx context.Context) (int, error) {
				return 42, nil
			})
			if err != nil || v != 42 {
				b.Fatalf("unexpected result: v=%d err=%v", v, err)
			}
		}
	})
}
