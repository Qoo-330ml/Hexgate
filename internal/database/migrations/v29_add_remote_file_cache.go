package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v29AddRemoteFileCache() []migration.Migration {
	return []migration.Migration{
		{
			Version: 29,
			Name:    "add_remote_file_cache",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS remote_file_dir_cache (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	driver_name TEXT,
	path TEXT,
	folder_id TEXT,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_remote_file_dir_cache_driver_path ON remote_file_dir_cache(driver_name, path);

CREATE TABLE IF NOT EXISTS remote_file_cache (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	driver_name TEXT,
	parent_path TEXT,
	path TEXT,
	file_id TEXT,
	parent_id TEXT,
	name TEXT,
	is_dir BOOLEAN,
	size INTEGER,
	modified_at INTEGER,
	pick_code TEXT,
	sha1 TEXT,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_remote_file_cache_driver_path ON remote_file_cache(driver_name, path);
CREATE INDEX IF NOT EXISTS idx_remote_file_cache_parent ON remote_file_cache(driver_name, parent_path);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
DROP TABLE IF EXISTS remote_file_cache;
DROP TABLE IF EXISTS remote_file_dir_cache;
`).Error
			},
		},
	}
}
