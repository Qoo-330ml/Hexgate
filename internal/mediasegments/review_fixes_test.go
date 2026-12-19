package mediasegments

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

func openReviewSegmentStore(t *testing.T, dbPath string) *database.Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=5000&_journal_mode=WAL"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.MediaSegment{},
		&database.MediaSeasonIntroMark{},
		&database.SegmentSourceCircuitState{},
		&database.SegmentBackfillQueue{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return &database.Store{
		DB:            db,
		MediaSegments: database.NewMediaSegmentStore(),
	}
}

func TestCircuitBreaker_CrossProcessRecordFailurePreservesLongerOpenWindow(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "circuit_review.db")
	stA := openReviewSegmentStore(t, dbPath)
	stB := openReviewSegmentStore(t, dbPath)

	cbA := NewCircuitBreaker(stA)
	cbB := NewCircuitBreaker(stB)
	now := time.Now().UTC()

	// Warm store B's local cache with healthy/empty state.
	if ok, _ := cbB.Allow("introdb", now); !ok {
		t.Fatal("expected initial Allow=true")
	}

	// Process A records a 401 auth failure -> opens 30m circuit in SQLite.
	st1 := cbA.RecordFailure("introdb", http.StatusUnauthorized, "unauthorized", 0, now)
	if st1 == nil || st1.OpenUntil == nil || st1.OpenUntil.Sub(now) < 25*time.Minute {
		t.Fatalf("expected 30m auth open window, got %+v", st1)
	}

	// Process B (with stale local cache!) records a single transient 500 error.
	// It MUST read fresh SQLite state and preserve the 30m OpenUntil window instead of erasing it to nil!
	st2 := cbB.RecordFailure("introdb", http.StatusInternalServerError, "500", 0, now.Add(time.Second))
	if st2 == nil || st2.OpenUntil == nil || st2.OpenUntil.Sub(now) < 25*time.Minute {
		t.Fatalf("transient failure in process B must not erase 30m auth OpenUntil, got %+v", st2)
	}
	if st2.ConsecutiveFailures < 2 {
		t.Fatalf("expected ConsecutiveFailures >= 2 from fresh SQLite state, got %d", st2.ConsecutiveFailures)
	}
}

func TestMergeChaptersJSON_HandlesNullChapterAndMalformedChaptersSafely(t *testing.T) {
	segs := []ResolvedSegment{
		{SegmentType: TypeIntro, StartMs: 1000, EndMs: 30000, Status: StatusOK, Source: SourceIntroDB},
	}

	// 1. Chapters array containing null element must NOT panic.
	bodyWithNull := []byte(`{"Id":"1","Chapters":[null,{"StartPositionTicks":0,"Name":"Start"}]}`)
	merged, changed := MergeChaptersJSON(bodyWithNull, segs)
	if !changed {
		t.Fatal("expected Chapters to be merged")
	}
	var parsed struct {
		Chapters []map[string]any `json:"Chapters"`
	}
	if err := json.Unmarshal(merged, &parsed); err != nil {
		t.Fatalf("merged JSON invalid: %v", err)
	}
	if len(parsed.Chapters) != 3 {
		t.Fatalf("expected 3 non-null chapters, got %d", len(parsed.Chapters))
	}

	// 2. Non-array / malformed Chapters must leave original body untouched.
	badBody := []byte(`{"Id":"1","Chapters":[invalid]}`)
	out, changed := MergeChaptersJSON(badBody, segs)
	if changed || string(out) != string(badBody) {
		t.Fatalf("malformed Chapters should not be overwritten: changed=%v out=%s", changed, string(out))
	}
}
