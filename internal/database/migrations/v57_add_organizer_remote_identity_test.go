package migrations

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestV57AddsRemoteIdentityWithoutRebuildingOrganizerRecords(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
CREATE TABLE organizer_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    status TEXT
);
INSERT INTO organizer_records(status) VALUES ('failed');
`).Error; err != nil {
		t.Fatal(err)
	}

	if err := v57AddOrganizerRemoteIdentity()[0].Up(db); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"remote_file_id", "pick_code", "sha1", "file_size"} {
		if !db.Migrator().HasColumn("organizer_records", column) {
			t.Fatalf("organizer_records.%s was not added", column)
		}
	}

	var row struct {
		ID           uint
		Status       string
		RemoteFileID string
		PickCode     string
		SHA1         string
		FileSize     int64
	}
	if err := db.Table("organizer_records").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.ID != 1 || row.Status != "failed" {
		t.Fatalf("legacy organizer row changed: %+v", row)
	}
	if row.RemoteFileID != "" || row.PickCode != "" || row.SHA1 != "" || row.FileSize != 0 {
		t.Fatalf("legacy organizer identity defaults = %+v", row)
	}
}
