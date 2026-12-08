package server

import (
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestAdvanceCompletedOrganizerPipelineResumesAtSTRM(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.MediaPipelineJob{}, &database.ShareTransferSnapshot{}); err != nil {
		t.Fatal(err)
	}
	originalStore := store
	defer func() { store = originalStore }()
	store = &database.Store{
		DB:                db,
		MediaPipelineJobs: database.NewMediaPipelineJobStore(),
		ShareTransfers:    database.NewShareTransferSnapshotStore(),
	}
	job := database.MediaPipelineJob{
		CorrelationID:    "restart-window",
		Stage:            database.MediaPipelineStageOrganize,
		Status:           database.MediaPipelineStatusRunning,
		AutoGenerateSTRM: true,
	}
	if err := store.CreateMediaPipelineJob(&job); err != nil {
		t.Fatal(err)
	}
	snapshot := database.ShareTransferSnapshot{PipelineJobID: job.ID, Status: "completed"}
	if err := store.CreateShareTransferSnapshot(&snapshot); err != nil {
		t.Fatal(err)
	}
	job.SnapshotID = snapshot.ID
	if err := store.UpdateMediaPipelineJob(job.ID, map[string]any{"snapshot_id": snapshot.ID}); err != nil {
		t.Fatal(err)
	}

	if stop := advanceCompletedOrganizerPipeline(&job); stop {
		t.Fatal("completed organizer pipeline should continue with STRM")
	}
	got, err := store.GetMediaPipelineJob(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stage != database.MediaPipelineStageSTRM || got.Status != database.MediaPipelineStatusPending {
		t.Fatalf("pipeline state = %s/%s, want strm/pending", got.Stage, got.Status)
	}
}

func TestSTRMEntriesForMediaPipelineRetainLockedIdentity(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.OrganizerRecord{}); err != nil {
		t.Fatal(err)
	}
	originalStore := store
	defer func() { store = originalStore }()
	store = &database.Store{DB: db, OrganizerRecords: database.NewOrganizerRecordStore()}
	if err := store.CreateOrganizerRecord(&database.OrganizerRecord{
		PipelineJobID: 77,
		Status:        "success",
		CurrentPath:   "video/剧集/订阅剧名 (2020)/Season 1/订阅剧名 - S01E02.mkv",
	}); err != nil {
		t.Fatal(err)
	}

	entries, err := strmEntriesForMediaPipeline(77, "tv", 106449)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].MediaType != "tv" || entries[0].TMDBID != 106449 || entries[0].PipelineJobID != 77 {
		t.Fatalf("typed STRM entries = %+v", entries)
	}
}
