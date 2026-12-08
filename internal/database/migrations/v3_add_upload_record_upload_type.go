package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v3AddUploadRecordUploadType() []migration.Migration {
	return []migration.Migration{
		{
			Version: 3,
			Name:    "add_upload_records_upload_type",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
ALTER TABLE upload_records ADD COLUMN upload_type TEXT DEFAULT '';
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE upload_records_backup AS SELECT id, task_name, file_name, file_path, remote_path, file_size, sha1, status, message, created_at, updated_at FROM upload_records;
DROP TABLE upload_records;
CREATE TABLE upload_records (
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
INSERT INTO upload_records SELECT id, task_name, file_name, file_path, remote_path, file_size, sha1, status, message, created_at, updated_at FROM upload_records_backup;
DROP TABLE upload_records_backup;
CREATE INDEX IF NOT EXISTS idx_upload_records_task ON upload_records(task_name);
CREATE INDEX IF NOT EXISTS idx_upload_records_status ON upload_records(status);
`).Error
			},
		},
	}
}
