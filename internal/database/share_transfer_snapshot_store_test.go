package database

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestShareTransferSnapshotStoreListPendingOrdersBatch(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&ShareTransferSnapshot{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	store := NewShareTransferSnapshotStore()
	now := time.Now()
	rows := []ShareTransferSnapshot{
		{ShareCode: "later", SavePath: "video/待整理", TaskIndex: 1, Status: "pending", CreatedAt: now.Add(time.Second)},
		{ShareCode: "pipeline-bound", SavePath: "video/待整理", TaskIndex: 1, PipelineJobID: 9, Status: "pending", CreatedAt: now},
		{ShareCode: "other-task", SavePath: "video/待整理", TaskIndex: 2, Status: "pending", CreatedAt: now},
		{ShareCode: "done", SavePath: "video/待整理", TaskIndex: 1, Status: "completed", CreatedAt: now},
		{ShareCode: "first", SavePath: "video/待整理", TaskIndex: 1, Status: "pending", CreatedAt: now},
	}
	for i := range rows {
		if err := store.Create(db, &rows[i]); err != nil {
			t.Fatalf("create row %d: %v", i, err)
		}
	}

	got, err := store.ListPending(db, "video/待整理", 1)
	if err != nil {
		t.Fatalf("ListPending returned error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2: %+v", len(got), got)
	}
	if got[0].ShareCode != "first" || got[1].ShareCode != "later" {
		t.Fatalf("unexpected order: %+v", got)
	}
}

func TestShareTransferSnapshotStoreFindsProcessingSnapshotForRetry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&ShareTransferSnapshot{}); err != nil {
		t.Fatal(err)
	}
	store := NewShareTransferSnapshotStore()
	wanted := ShareTransferSnapshot{PipelineJobID: 7, ShareCode: "retry", SavePath: "video/待整理", TaskIndex: 1, Status: "processing"}
	if err := store.Create(db, &wanted); err != nil {
		t.Fatal(err)
	}

	got, err := store.FindPending(db, wanted.ID, "video/待整理", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != wanted.ID || got.PipelineJobID != 7 {
		t.Fatalf("got %+v, want processing snapshot %d", got, wanted.ID)
	}
}

func TestShareTransferSnapshotStoreFindsOnePendingSnapshot(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&ShareTransferSnapshot{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	store := NewShareTransferSnapshotStore()
	wanted := ShareTransferSnapshot{ShareCode: "wanted", SavePath: "video/待整理", TaskIndex: 1, Status: "pending"}
	other := ShareTransferSnapshot{ShareCode: "other", SavePath: "video/待整理", TaskIndex: 1, Status: "pending"}
	for _, row := range []*ShareTransferSnapshot{&wanted, &other} {
		if err := store.Create(db, row); err != nil {
			t.Fatalf("create row: %v", err)
		}
	}

	got, err := store.FindPending(db, wanted.ID, "video/待整理", 1)
	if err != nil {
		t.Fatalf("FindPending returned error: %v", err)
	}
	if got.ID != wanted.ID || got.ShareCode != "wanted" {
		t.Fatalf("got %+v, want snapshot %d", got, wanted.ID)
	}
}
