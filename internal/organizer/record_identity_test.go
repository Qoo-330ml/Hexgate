package organizer

import (
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestUpdateOrganizerRecordIdentityPersistsRemoteFileIdentity(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.OrganizerRecord{}); err != nil {
		t.Fatal(err)
	}
	store := &database.Store{
		DB:               db,
		OrganizerRecords: database.NewOrganizerRecordStore(),
	}
	record := &database.OrganizerRecord{Status: "planned", OriginalName: "Upon Entry.2023.mkv"}
	if err := store.CreateOrganizerRecord(record); err != nil {
		t.Fatal(err)
	}
	service := &Service{store: store}

	service.updateOrganizerRecordIdentity(record.ID, &models.File{
		ID:       "file-upon-entry",
		PickCode: "pc-upon-entry",
		Sha1:     "UPON-ENTRY-SHA1",
		Size:     123456,
	})

	got, err := store.GetOrganizerRecord(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.RemoteFileID != "file-upon-entry" || got.PickCode != "pc-upon-entry" || got.SHA1 != "UPON-ENTRY-SHA1" || got.FileSize != 123456 {
		t.Fatalf("persisted organizer identity = %+v", got)
	}
}
