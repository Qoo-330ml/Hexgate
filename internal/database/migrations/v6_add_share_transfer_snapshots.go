package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v6AddShareTransferSnapshots() []migration.Migration {
	return []migration.Migration{
		{
			Version: 6,
			Name:    "add_share_transfer_snapshots",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS share_transfer_snapshots (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	share_code TEXT,
	receive_code TEXT,
	save_path TEXT,
	task_index INTEGER,
	top_level_json TEXT,
	files_json TEXT,
	status TEXT,
	skipped_count INTEGER,
	pending_count INTEGER,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_share_transfer_snapshots_lookup ON share_transfer_snapshots(share_code, save_path);
CREATE INDEX IF NOT EXISTS idx_share_transfer_snapshots_task ON share_transfer_snapshots(task_index);
CREATE INDEX IF NOT EXISTS idx_share_transfer_snapshots_status ON share_transfer_snapshots(status);
CREATE INDEX IF NOT EXISTS idx_share_transfer_snapshots_created ON share_transfer_snapshots(created_at);

CREATE TABLE IF NOT EXISTS share_transfer_original_names (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	original_name TEXT,
	normalized_name TEXT,
	original_path TEXT,
	share_code TEXT,
	save_path TEXT,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_share_transfer_original_names_normalized ON share_transfer_original_names(normalized_name);
CREATE INDEX IF NOT EXISTS idx_share_transfer_original_names_share ON share_transfer_original_names(share_code);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
DROP TABLE IF EXISTS share_transfer_original_names;
DROP TABLE IF EXISTS share_transfer_snapshots;
`).Error
			},
		},
	}
}
