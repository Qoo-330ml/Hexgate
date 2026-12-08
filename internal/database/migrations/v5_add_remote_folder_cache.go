package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v5AddRemoteFolderCache() []migration.Migration {
	return []migration.Migration{
		{
			Version: 5,
			Name:    "add_remote_folder_cache",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS remote_dir_cache (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	driver_name TEXT,
	driver_type TEXT,
	path TEXT,
	folder_id TEXT,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_remote_dir_cache_driver_path ON remote_dir_cache(driver_name, path);

CREATE TABLE IF NOT EXISTS remote_folder_cache (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	driver_name TEXT,
	driver_type TEXT,
	parent_path TEXT,
	path TEXT,
	folder_id TEXT,
	name TEXT,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_remote_folder_cache_driver_path ON remote_folder_cache(driver_name, path);
CREATE INDEX IF NOT EXISTS idx_remote_folder_cache_parent ON remote_folder_cache(driver_name, parent_path);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
DROP TABLE IF EXISTS remote_folder_cache;
DROP TABLE IF EXISTS remote_dir_cache;
`).Error
			},
		},
	}
}
