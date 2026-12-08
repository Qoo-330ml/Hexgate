package migrations

import (
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v30RepairRemoteFileCacheSchema() []migration.Migration {
	return []migration.Migration{
		{
			Version: 30,
			Name:    "repair_remote_file_cache_schema",
			Up: func(db *gorm.DB) error {
				if err := db.Exec(`
CREATE TABLE IF NOT EXISTS remote_file_dir_cache (id INTEGER PRIMARY KEY AUTOINCREMENT);
CREATE TABLE IF NOT EXISTS remote_file_cache (id INTEGER PRIMARY KEY AUTOINCREMENT);
`).Error; err != nil {
					return err
				}
				if err := addMissingSQLiteColumns(db, "remote_file_dir_cache", map[string]string{
					"driver_name": "TEXT",
					"path":        "TEXT",
					"folder_id":   "TEXT",
					"updated_at":  "DATETIME",
				}); err != nil {
					return err
				}
				if err := addMissingSQLiteColumns(db, "remote_file_cache", map[string]string{
					"driver_name": "TEXT",
					"parent_path": "TEXT",
					"path":        "TEXT",
					"file_id":     "TEXT",
					"parent_id":   "TEXT",
					"name":        "TEXT",
					"is_dir":      "BOOLEAN",
					"size":        "INTEGER",
					"modified_at": "INTEGER",
					"pick_code":   "TEXT",
					"sha1":        "TEXT",
					"updated_at":  "DATETIME",
				}); err != nil {
					return err
				}
				return db.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_remote_file_dir_cache_driver_path ON remote_file_dir_cache(driver_name, path);
CREATE UNIQUE INDEX IF NOT EXISTS idx_remote_file_cache_driver_path ON remote_file_cache(driver_name, path);
CREATE INDEX IF NOT EXISTS idx_remote_file_cache_parent ON remote_file_cache(driver_name, parent_path);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return nil
			},
		},
	}
}

func addMissingSQLiteColumns(db *gorm.DB, table string, columns map[string]string) error {
	for name, typ := range columns {
		if strings.ContainsAny(name+typ, "'\"`;") {
			return fmt.Errorf("invalid column definition: %s %s", name, typ)
		}
		var count int
		if err := db.Raw("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", table, name).Scan(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			continue
		}
		if err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, name, typ)).Error; err != nil {
			return err
		}
	}
	return nil
}
