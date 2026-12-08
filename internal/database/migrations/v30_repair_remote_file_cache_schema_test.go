package migrations

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestV30RepairRemoteFileCacheSchemaAddsMissingSize(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.Exec(`
CREATE TABLE remote_file_cache (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	driver_name TEXT,
	parent_path TEXT,
	path TEXT
);
`).Error; err != nil {
		t.Fatalf("create old remote_file_cache: %v", err)
	}
	if err := v30RepairRemoteFileCacheSchema()[0].Up(db); err != nil {
		t.Fatalf("repair schema: %v", err)
	}

	var count int
	if err := db.Raw("SELECT COUNT(*) FROM pragma_table_info('remote_file_cache') WHERE name = ?", "size").Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("expected size column to be added")
	}
}
