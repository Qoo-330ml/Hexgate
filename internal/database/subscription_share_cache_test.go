package database

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestSubscriptionShareListCacheAndSkipStore(t *testing.T) {
	store, err := InitStore(Config{DBPath: filepath.Join(t.TempDir(), "sub-share-cache.db")}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	type demoEntry struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	gz, err := EncodeShareCacheJSON([]demoEntry{{ID: "f1", Name: "Show.S01E01.mkv"}})
	if err != nil {
		t.Fatalf("encode gzip: %v", err)
	}

	if err := store.Subscriptions.UpsertShareListCache(store.DB, &SubscriptionShareListCache{
		ShareCode:   "SW3ABC123",
		Provider:    "115",
		Status:      ShareListCacheStatusOK,
		ShareTitle:  "Demo Pack",
		EntriesGzip: gz,
		ExpiresAt:   now.Add(7 * 24 * time.Hour),
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("upsert positive cache: %v", err)
	}

	got, err := store.Subscriptions.GetShareListCache(store.DB, "sw3abc123", now.Add(24*time.Hour))
	if err != nil || got == nil {
		t.Fatalf("expected cache hit, got=%+v err=%v", got, err)
	}
	if got.Status != ShareListCacheStatusOK || got.ShareTitle != "Demo Pack" {
		t.Fatalf("unexpected row: %+v", got)
	}
	var decoded []demoEntry
	if err := DecodeShareCacheJSON(got.EntriesGzip, &decoded); err != nil {
		t.Fatalf("decode gzip: %v", err)
	}
	if len(decoded) != 1 || decoded[0].Name != "Show.S01E01.mkv" {
		t.Fatalf("unexpected decoded entries: %+v", decoded)
	}

	// Overwrite with negative expired status (24h TTL).
	if err := store.Subscriptions.UpsertShareListCache(store.DB, &SubscriptionShareListCache{
		ShareCode: "sw3abc123",
		Provider:  "115",
		Status:    ShareListCacheStatusExpired,
		ExpiresAt: now.Add(24 * time.Hour),
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert negative cache: %v", err)
	}
	gotNeg, err := store.Subscriptions.GetShareListCache(store.DB, "sw3abc123", now.Add(2*time.Hour))
	if err != nil || gotNeg == nil || gotNeg.Status != ShareListCacheStatusExpired || len(gotNeg.EntriesGzip) != 0 {
		t.Fatalf("expected negative expired row, got=%+v err=%v", gotNeg, err)
	}

	// Expired lookup returns (nil, nil), and prune removes it.
	gotAfter, err := store.Subscriptions.GetShareListCache(store.DB, "sw3abc123", now.Add(25*time.Hour))
	if err != nil || gotAfter != nil {
		t.Fatalf("expected nil after expiry, got=%+v err=%v", gotAfter, err)
	}
	pruned, err := store.Subscriptions.PruneExpiredShareListCache(store.DB, now.Add(25*time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("expected 1 pruned cache row, got=%d err=%v", pruned, err)
	}

	// Share skip union merge, expiry reset, and prune.
	if err := store.Subscriptions.MergeShareSkipUnits(store.DB, 42, "SW3PACK1", []string{"s1e2", "s1e3"}, now.Add(7*24*time.Hour), now); err != nil {
		t.Fatalf("merge skip 1: %v", err)
	}
	if err := store.Subscriptions.MergeShareSkipUnits(store.DB, 42, "sw3pack1", []string{"s1e3", "s1e4"}, now.Add(7*24*time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatalf("merge skip 2: %v", err)
	}
	skipRow, err := store.Subscriptions.GetShareSkip(store.DB, 42, "sw3pack1", now.Add(2*time.Hour))
	if err != nil || skipRow == nil {
		t.Fatalf("expected skip hit, got=%+v err=%v", skipRow, err)
	}
	if skipRow.HitCount != 2 {
		t.Fatalf("expected HitCount=2, got %d", skipRow.HitCount)
	}
	wantUnits := []string{"s1e2", "s1e3", "s1e4"}
	if gotUnits := DecodeShareSkipUnits(skipRow.CheckedUnitsJSON); !reflect.DeepEqual(gotUnits, wantUnits) {
		t.Fatalf("expected merged units %v, got %v", wantUnits, gotUnits)
	}

	// After expiry, GetShareSkip returns nil and a new Merge resets HitCount=1 and units.
	later := now.Add(8 * 24 * time.Hour)
	if expiredRow, err := store.Subscriptions.GetShareSkip(store.DB, 42, "sw3pack1", later); err != nil || expiredRow != nil {
		t.Fatalf("expected expired skip nil, got=%+v err=%v", expiredRow, err)
	}
	if err := store.Subscriptions.MergeShareSkipUnits(store.DB, 42, "sw3pack1", []string{"s2e1"}, later.Add(7*24*time.Hour), later); err != nil {
		t.Fatalf("merge skip after expiry: %v", err)
	}
	resetRow, err := store.Subscriptions.GetShareSkip(store.DB, 42, "sw3pack1", later.Add(time.Minute))
	if err != nil || resetRow == nil || resetRow.HitCount != 1 {
		t.Fatalf("expected reset skip HitCount=1, got=%+v err=%v", resetRow, err)
	}
	if gotUnits := DecodeShareSkipUnits(resetRow.CheckedUnitsJSON); !reflect.DeepEqual(gotUnits, []string{"s2e1"}) {
		t.Fatalf("expected reset units [s2e1], got %v", gotUnits)
	}
	prunedSkips, err := store.Subscriptions.PruneExpiredShareSkips(store.DB, later.Add(8*24*time.Hour))
	if err != nil || prunedSkips != 1 {
		t.Fatalf("expected 1 pruned skip row, got=%d err=%v", prunedSkips, err)
	}
}
