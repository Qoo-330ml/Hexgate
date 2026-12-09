package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestCheckBatchDeletionGuardBlocksOverLimit(t *testing.T) {
	if err := checkBatchDeletionGuard(50, 10<<30, 50, 200); err != nil {
		t.Fatalf("50 files / 10GB should pass guard, got %v", err)
	}
	if err := checkBatchDeletionGuard(51, 10<<30, 50, 200); !errors.Is(err, errBatchDeletionGuardTriggered) {
		t.Fatalf("51 files should trip guard, got %v", err)
	}
	if err := checkBatchDeletionGuard(5, 201<<30, 50, 200); !errors.Is(err, errBatchDeletionGuardTriggered) {
		t.Fatalf("201GB should trip guard, got %v", err)
	}
}

func TestCleanupGeneratedStrmBlocksOver50Orphans(t *testing.T) {
	root := t.TempDir()
	var expected []string
	// Keep 300 files (>80% coverage even with 55 orphans)
	for i := 0; i < 300; i++ {
		rel := filepath.Join("movies", fmt.Sprintf("keep-%03d.strm", i))
		writeStrmCleanupTestFile(t, filepath.Join(root, rel))
		expected = append(expected, rel)
	}
	for i := 0; i < 55; i++ {
		rel := filepath.Join("movies", fmt.Sprintf("orphan-%03d.strm", i))
		writeStrmCleanupTestFile(t, filepath.Join(root, rel))
	}
	deleted, err := cleanupGeneratedStrm(root, expected)
	if !errors.Is(err, errUnsafeStrmCleanup) {
		t.Fatalf("err = %v, want errUnsafeStrmCleanup for >50 orphans", err)
	}
	if deleted != 0 {
		t.Fatalf("deleted = %d, want 0", deleted)
	}
}

func TestRunDuePendingDeletionsEnforcesBatchGuard(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.PendingDeletion{}, &database.SystemLog{}); err != nil {
		t.Fatal(err)
	}
	prevStore := store
	store = &database.Store{
		DB:               db,
		PendingDeletions: database.NewPendingDeletionStore(),
		SystemLogs:       database.NewSystemLogStore(),
	}
	defer func() { store = prevStore }()

	past := time.Now().Add(-1 * time.Hour)
	for i := 0; i < 52; i++ {
		if err := store.CreatePendingDeletion(&database.PendingDeletion{
			Source:       "emby_sync",
			RemoteFileID: "",
			RemotePath:   "/movies/test",
			SizeBytes:    1 << 30,
			Status:       database.PendingDeletionStatusPending,
			PurgeAfter:   past,
		}); err != nil {
			t.Fatalf("create pending deletion #%d: %v", i, err)
		}
	}
	cfg := &gcfg.Config{Emby: gcfg.EmbyConfig{AutoDeleteBatchLimitFiles: 50, AutoDeleteBatchLimitGB: 200}}
	purged, err := runDuePendingDeletions(context.Background(), cfg, true)
	if !errors.Is(err, errBatchDeletionGuardTriggered) {
		t.Fatalf("runDuePendingDeletions() err = %v, want errBatchDeletionGuardTriggered", err)
	}
	if purged != 0 {
		t.Fatalf("purged = %d, want 0", purged)
	}
}
