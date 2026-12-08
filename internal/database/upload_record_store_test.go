package database

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestUploadRecordListExcludesStatus(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&UploadRecord{}); err != nil {
		t.Fatalf("migrate upload records: %v", err)
	}

	store := NewUploadRecordStore()
	records := []UploadRecord{
		{TaskName: "upload", FileName: "ok.mkv", FilePath: "/tmp/ok.mkv", Status: "uploaded"},
		{TaskName: "upload", FileName: "skip.mkv", FilePath: "/tmp/skip.mkv", Status: "skipped"},
		{TaskName: "upload", FileName: "fail.mkv", FilePath: "/tmp/fail.mkv", Status: "failed"},
	}
	if err := store.BatchCreate(db, records); err != nil {
		t.Fatalf("create records: %v", err)
	}

	got, total, err := store.List(db, UploadRecordQuery{ExcludeStatus: "skipped"})
	if err != nil {
		t.Fatalf("list records: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2", total)
	}
	for _, record := range got {
		if record.Status == "skipped" {
			t.Fatalf("unexpected skipped record: %+v", record)
		}
	}
}
