package migrations

import (
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestV56AddsMediaPipelineLinksWithoutRebuildingLegacyRows(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
CREATE TABLE share_transfer_snapshots (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    status TEXT
);
CREATE TABLE organizer_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    status TEXT
);
INSERT INTO share_transfer_snapshots(status) VALUES ('pending'), ('completed');
INSERT INTO organizer_records(status) VALUES ('success');
`).Error; err != nil {
		t.Fatal(err)
	}

	if err := v56AddMediaPipelineJobs()[0].Up(db); err != nil {
		t.Fatal(err)
	}
	if !db.Migrator().HasTable("media_pipeline_jobs") {
		t.Fatal("media_pipeline_jobs table was not created")
	}
	if !db.Migrator().HasColumn("share_transfer_snapshots", "pipeline_job_id") {
		t.Fatal("snapshot pipeline link was not added")
	}
	if !db.Migrator().HasColumn("organizer_records", "pipeline_job_id") {
		t.Fatal("organizer record pipeline link was not added")
	}
	var organizerIndexSQL string
	if err := db.Raw("SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?", "idx_organizer_records_pipeline").Scan(&organizerIndexSQL).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(organizerIndexSQL, "WHERE pipeline_job_id > 0") {
		t.Fatalf("organizer pipeline index is not partial: %s", organizerIndexSQL)
	}

	var statuses []string
	if err := db.Table("share_transfer_snapshots").Order("id").Pluck("status", &statuses).Error; err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || statuses[0] != "needs_review" || statuses[1] != "completed" {
		t.Fatalf("legacy snapshot statuses = %v", statuses)
	}
}
