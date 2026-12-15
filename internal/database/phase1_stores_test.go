package database

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestUserPreferenceStoreCRUD(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&UserPreference{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	s := NewUserPreferenceStore()
	saved, err := s.Upsert(db, "admin", "subs.viewMode", `"poster"`)
	if err != nil {
		t.Fatalf("upsert failed: %v", err)
	}
	if saved.ValueJSON != `"poster"` {
		t.Fatalf("got %q, want %q", saved.ValueJSON, `"poster"`)
	}

	updated, err := s.Upsert(db, "admin", "subs.viewMode", `"detail"`)
	if err != nil {
		t.Fatalf("second upsert failed: %v", err)
	}
	if updated.ValueJSON != `"detail"` {
		t.Fatalf("got %q, want %q", updated.ValueJSON, `"detail"`)
	}

	items, err := s.ListByUser(db, "admin")
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 preference, got %d", len(items))
	}

	if err := s.Delete(db, "admin", "subs.viewMode"); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	items, err = s.ListByUser(db, "admin")
	if err != nil || len(items) != 0 {
		t.Fatalf("expected empty after delete, got len=%d err=%v", len(items), err)
	}
}

func TestLogAnomalyThrottleStore(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&LogAnomalyThrottle{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	fp1 := BuildLogAnomalyFingerprint("strm", "", "115 API failed for file 12345 at https://api.115.com/a")
	fp2 := BuildLogAnomalyFingerprint("strm", "", "115 API failed for file 98765 at https://api.115.com/b")
	if fp1 != fp2 {
		t.Fatalf("expected normalized fingerprints to match: %q vs %q", fp1, fp2)
	}

	s := NewLogAnomalyThrottleStore()
	base := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)

	allow, suppressed, err := s.Evaluate(db, fp1, "strm", "STRM 失败", base, 10*time.Minute)
	if err != nil || !allow || suppressed != 0 {
		t.Fatalf("first eval: allow=%v suppressed=%d err=%v", allow, suppressed, err)
	}

	// Within cooldown: suppressed twice.
	allow, _, err = s.Evaluate(db, fp1, "strm", "STRM 失败", base.Add(2*time.Minute), 10*time.Minute)
	if err != nil || allow {
		t.Fatalf("second eval should be suppressed: allow=%v err=%v", allow, err)
	}
	allow, _, err = s.Evaluate(db, fp1, "strm", "STRM 失败", base.Add(5*time.Minute), 10*time.Minute)
	if err != nil || allow {
		t.Fatalf("third eval should be suppressed: allow=%v err=%v", allow, err)
	}

	// After cooldown: allowed again and reports 2 suppressed anomalies.
	allow, suppressed, err = s.Evaluate(db, fp1, "strm", "STRM 失败", base.Add(11*time.Minute), 10*time.Minute)
	if err != nil || !allow || suppressed != 2 {
		t.Fatalf("post-cooldown eval: allow=%v suppressed=%d err=%v", allow, suppressed, err)
	}
}
