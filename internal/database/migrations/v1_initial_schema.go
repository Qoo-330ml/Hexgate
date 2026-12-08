package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v1InitialSchema() []migration.Migration {
	return []migration.Migration{
		{
			Version: 1,
			Name:    "create_initial_tables",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS files (
	fid TEXT PRIMARY KEY,
	cid TEXT,
	name TEXT,
	path TEXT,
	size INTEGER,
	pick_code TEXT,
	sha1 TEXT,
	is_dir INTEGER,
	type INTEGER,
	mod_time INTEGER,
	create_time INTEGER,
	thumb_url TEXT,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_files_cid ON files(cid);
CREATE INDEX IF NOT EXISTS idx_files_name ON files(name);
CREATE UNIQUE INDEX IF NOT EXISTS idx_files_path ON files(path);
CREATE INDEX IF NOT EXISTS idx_files_pick_code ON files(pick_code);
CREATE INDEX IF NOT EXISTS idx_files_sha1 ON files(sha1);

CREATE TABLE IF NOT EXISTS path_pickcode (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	path TEXT,
	pick_code TEXT,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_path_pickcode_path ON path_pickcode(path);
CREATE INDEX IF NOT EXISTS idx_path_pickcode_pickcode ON path_pickcode(pick_code);

CREATE TABLE IF NOT EXISTS emby_path_cache (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	item_id TEXT,
	path_115 TEXT,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emby_path_item_id ON emby_path_cache(item_id);

CREATE TABLE IF NOT EXISTS transfer_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	path TEXT,
	src TEXT,
	dst TEXT,
	status TEXT,
	size INTEGER,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_transfer_logs_path ON transfer_logs(path);
CREATE INDEX IF NOT EXISTS idx_transfer_logs_status ON transfer_logs(status);

CREATE TABLE IF NOT EXISTS upload_records (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_name TEXT,
	file_name TEXT,
	file_path TEXT,
	remote_path TEXT,
	file_size INTEGER,
	sha1 TEXT,
	status TEXT,
	message TEXT,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_upload_records_task ON upload_records(task_name);
CREATE INDEX IF NOT EXISTS idx_upload_records_status ON upload_records(status);

CREATE TABLE IF NOT EXISTS system_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	level TEXT,
	category TEXT,
	message TEXT,
	metadata TEXT,
	created_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_system_logs_level ON system_logs(level);
CREATE INDEX IF NOT EXISTS idx_system_logs_category ON system_logs(category);
CREATE INDEX IF NOT EXISTS idx_system_logs_created ON system_logs(created_at);

CREATE TABLE IF NOT EXISTS strm_task_records (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_name TEXT,
	status TEXT,
	total_files INTEGER,
	processed_files INTEGER,
	error_message TEXT,
	started_at DATETIME,
	completed_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_strm_task_records_task ON strm_task_records(task_name);
CREATE INDEX IF NOT EXISTS idx_strm_task_records_status ON strm_task_records(status);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
DROP TABLE IF EXISTS strm_task_records;
DROP TABLE IF EXISTS system_logs;
DROP TABLE IF EXISTS upload_records;
DROP TABLE IF EXISTS transfer_logs;
DROP TABLE IF EXISTS emby_path_cache;
DROP TABLE IF EXISTS path_pickcode;
DROP TABLE IF EXISTS files;
`).Error
			},
		},
	}
}
