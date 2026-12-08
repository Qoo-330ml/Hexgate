package database

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestMediaPipelineJobStorePersistsLockedIdentityAndRecoveryState(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&MediaPipelineJob{}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMediaPipelineJobStore()
	season := 1
	job := &MediaPipelineJob{
		CorrelationID:       "pipeline-test-1",
		IdentityMode:        "locked",
		Origin:              "subscription",
		SubscriptionID:      27,
		MediaType:           "tv",
		TMDBID:              106449,
		CanonicalTitle:      "凡人修仙传",
		OriginalTitle:       "A Record of a Mortal's Journey to Immortality",
		MediaYear:           2020,
		SeasonNumber:        &season,
		StartEpisodeNumber:  1,
		TotalEpisodeCount:   26,
		OrganizerTaskIndex:  2,
		STRMTaskIndexesJSON: "[3]",
		Stage:               MediaPipelineStageOrganize,
		Status:              MediaPipelineStatusPending,
	}
	if err := jobs.Create(db, job); err != nil {
		t.Fatal(err)
	}
	if job.ID == 0 {
		t.Fatal("pipeline job ID was not assigned")
	}
	if err := jobs.Update(db, job.ID, map[string]any{
		"snapshot_id": 898,
		"status":      MediaPipelineStatusRunning,
		"attempts":    gorm.Expr("attempts + 1"),
	}); err != nil {
		t.Fatal(err)
	}

	got, err := jobs.Get(db, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.MediaType != "tv" || got.TMDBID != 106449 || got.CanonicalTitle != "凡人修仙传" || got.SnapshotID != 898 || got.Attempts != 1 {
		t.Fatalf("identity/state did not round trip: %+v", got)
	}
	recoverable, err := jobs.ListRecoverable(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(recoverable) != 1 || recoverable[0].ID != job.ID {
		t.Fatalf("recoverable jobs = %+v, want job %d", recoverable, job.ID)
	}
}

func TestMediaPipelineJobStoreDoesNotRecoverInterruptedTransfer(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&MediaPipelineJob{}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMediaPipelineJobStore()
	job := &MediaPipelineJob{
		CorrelationID: "pipeline-transfer",
		IdentityMode:  "locked",
		MediaType:     "movie",
		TMDBID:        1,
		Stage:         MediaPipelineStageTransfer,
		Status:        MediaPipelineStatusRunning,
	}
	if err := jobs.Create(db, job); err != nil {
		t.Fatal(err)
	}

	recoverable, err := jobs.ListRecoverable(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(recoverable) != 0 {
		t.Fatalf("interrupted transfer must require review, got %+v", recoverable)
	}
}
