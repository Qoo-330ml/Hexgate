package database

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openReviewTestStore(t *testing.T, name string) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), name)
	db, err := openDB(Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&BindingGenerationState{}, &Subscription{}, &SubscriptionWantedItem{}, &ResourceCandidate{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return &Store{
		DB:                 db,
		BindingGenerations: NewBindingGenerationStore(),
		Subscriptions:      NewSubscriptionStore(),
	}
}

func TestBindingGenerationStore_ColdCacheDoesNotDowngradeGlobalHighWater(t *testing.T) {
	st := openReviewTestStore(t, "bg_review.db")

	// Create scopeA at gen=1, then bump scopeB so global reaches gen=3 while scopeA stays at gen=1.
	if _, _, err := st.BindingGenerations.EnsureAndCheck(st.DB, "scopeA", "fpA", "/A", "init"); err != nil {
		t.Fatalf("init scopeA: %v", err)
	}
	if _, err := st.BindingGenerations.Bump(st.DB, "scopeB", "rebind1"); err != nil {
		t.Fatalf("bump1: %v", err)
	}
	if _, err := st.BindingGenerations.Bump(st.DB, "scopeB", "rebind2"); err != nil {
		t.Fatalf("bump2: %v", err)
	}

	// Simulate cold restart cache.
	st.BindingGenerations.InvalidateHighWaterCache(st.DB)

	// Calling EnsureAndCheck on older unchanged scopeA (gen=1) must NOT pollute HighWater cache with 1.
	genA, bumped, err := st.BindingGenerations.EnsureAndCheck(st.DB, "scopeA", "fpA", "/A", "check")
	if err != nil || bumped || genA != 1 {
		t.Fatalf("EnsureAndCheck(scopeA) = (%d, %v, %v), want (1, false, nil)", genA, bumped, err)
	}
	hw, err := st.BindingGenerations.HighWater(st.DB)
	if err != nil {
		t.Fatalf("HighWater: %v", err)
	}
	if hw != 3 {
		t.Fatalf("HighWater = %d, want 3 (must not be downgraded by older scopeA)", hw)
	}
}

func TestSubscriptionStore_UpsertCandidatesBatchConcurrentAndClaimLargeIDs(t *testing.T) {
	st := openReviewTestStore(t, "sub_review.db")

	// Concurrent overlapping UpsertCandidatesBatch must not fail with UNIQUE TOCTOU.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			batch := make([]*ResourceCandidate, 0, 20)
			for i := 0; i < 20; i++ {
				batch = append(batch, &ResourceCandidate{
					Fingerprint: fmt.Sprintf("fp-shared-%02d", i),
					SourceKind:  "pt",
					Provider:    fmt.Sprintf("site-%d", worker),
					Title:       fmt.Sprintf("Movie %02d", i),
					ObservedAt:  time.Now().UTC(),
				})
			}
			if _, err := st.Subscriptions.UpsertCandidatesBatch(st.DB, batch); err != nil {
				errCh <- err
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent UpsertCandidatesBatch failed: %v", err)
	}

	// ClaimWantedItems with >200 IDs must chunk and claim all eligible items.
	sub := &Subscription{MediaItemID: 1, Status: "active"}
	if err := st.DB.Create(sub).Error; err != nil {
		t.Fatalf("create sub: %v", err)
	}
	wanted := make([]SubscriptionWantedItem, 0, 240)
	for i := 1; i <= 240; i++ {
		wanted = append(wanted, SubscriptionWantedItem{
			SubscriptionID: sub.ID,
			MediaItemID:    1,
			Kind:           "episode",
			SeasonNumber:   1,
			EpisodeNumber:  i,
			InScope:        true,
			Status:         "wanted",
		})
	}
	if err := st.DB.CreateInBatches(&wanted, 100).Error; err != nil {
		t.Fatalf("create wanted: %v", err)
	}
	ids := make([]uint, 0, len(wanted))
	for _, w := range wanted {
		ids = append(ids, w.ID)
	}
	claimed, err := st.Subscriptions.ClaimWantedItems(st.DB, ids, []string{"wanted"}, "downloading")
	if err != nil {
		t.Fatalf("ClaimWantedItems: %v", err)
	}
	if len(claimed) != 240 {
		t.Fatalf("claimed = %d, want 240", len(claimed))
	}
}
