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

func TestUploadRecordGetLatestReusableForRemote(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&UploadRecord{}); err != nil {
		t.Fatalf("migrate upload records: %v", err)
	}

	store := NewUploadRecordStore()
	records := []UploadRecord{
		{
			TaskName:   "upload",
			FileName:   "sha1-skipped.mkv",
			FilePath:   "/media/sha1-skipped.mkv",
			RemotePath: "/video/movies",
			FileSize:   100,
			Sha1:       "AAA111",
			Status:     "skipped",
			Message:    "远程已存在相同文件(SHA1匹配)",
		},
		{
			TaskName:   "upload",
			FileName:   "conflict-skipped.mkv",
			FilePath:   "/media/conflict-skipped.mkv",
			RemotePath: "/video/movies",
			FileSize:   100,
			Sha1:       "BBB222",
			Status:     "skipped",
			Message:    "远程存在同名文件(冲突策略:跳过)",
		},
		{
			TaskName:   "upload",
			FileName:   "uploaded-other-remote.mkv",
			FilePath:   "/media/uploaded-other-remote.mkv",
			RemotePath: "/video/tv",
			FileSize:   200,
			Sha1:       "CCC333",
			Status:     "uploaded",
			Message:    "上传成功",
		},
	}
	if err := store.BatchCreate(db, records); err != nil {
		t.Fatalf("create records: %v", err)
	}

	got, err := store.GetLatestReusableForRemote(db, "upload", "/media/sha1-skipped.mkv", "video/movies", 100)
	if err != nil || got == nil || got.Sha1 != "AAA111" {
		t.Fatalf("expected SHA1-matched skipped record to be reusable, got=%+v err=%v", got, err)
	}

	got, err = store.GetLatestReusableForRemote(db, "upload", "/media/conflict-skipped.mkv", "video/movies", 100)
	if err != nil || got != nil {
		t.Fatalf("conflict-skipped record must not be treated as uploaded reusable record, got=%+v err=%v", got, err)
	}

	got, err = store.GetLatestReusableForRemote(db, "upload", "/media/uploaded-other-remote.mkv", "video/movies", 200)
	if err != nil || got != nil {
		t.Fatalf("record for different remote_path must not match, got=%+v err=%v", got, err)
	}

	// Remote root "/" must NOT act as a wildcard matching "/video/tv".
	got, err = store.GetLatestReusableForRemote(db, "upload", "/media/uploaded-other-remote.mkv", "/", 200)
	if err != nil || got != nil {
		t.Fatalf("remote root '/' must not match '/video/tv', got=%+v err=%v", got, err)
	}

	// Driver isolation: record uploaded to driverA must not satisfy driverB.
	if err := store.Create(db, &UploadRecord{
		TaskName:   "upload",
		DriverName: "driverA",
		FileName:   "multi-driver.mkv",
		FilePath:   "/media/multi-driver.mkv",
		RemotePath: "/video/movies",
		FileSize:   300,
		Sha1:       "DDD444",
		Status:     "uploaded",
		Message:    "上传成功",
	}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetLatestReusableForTarget(db, "upload", "driverB", "/media/multi-driver.mkv", "/video/movies", 300)
	if err != nil || got != nil {
		t.Fatalf("record for driverA must not be reused for driverB, got=%+v err=%v", got, err)
	}
	got, err = store.GetLatestReusableForTarget(db, "upload", "driverA", "/media/multi-driver.mkv", "/video/movies", 300)
	if err != nil || got == nil || got.Sha1 != "DDD444" {
		t.Fatalf("expected driverA record to match driverA, got=%+v err=%v", got, err)
	}
}
