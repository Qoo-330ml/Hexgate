package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v7AddOrganizerRecords() []migration.Migration {
	return []migration.Migration{
		{
			Version: 7,
			Name:    "add_organizer_records",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS organizer_records (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_index INTEGER,
	task_name TEXT,
	media_type TEXT,
	status TEXT,
	original_name TEXT,
	original_path TEXT,
	current_path TEXT,
	target_name TEXT,
	target_path TEXT,
	tmdb_id INTEGER,
	tmdb_title TEXT,
	tmdb_year INTEGER,
	season INTEGER,
	episode INTEGER,
	quality TEXT,
	source TEXT,
	video_codec TEXT,
	message TEXT,
	manual_override BOOLEAN DEFAULT false,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_organizer_records_task ON organizer_records(task_index);
CREATE INDEX IF NOT EXISTS idx_organizer_records_media_type ON organizer_records(media_type);
CREATE INDEX IF NOT EXISTS idx_organizer_records_status ON organizer_records(status);
CREATE INDEX IF NOT EXISTS idx_organizer_records_original_path ON organizer_records(original_path);
CREATE INDEX IF NOT EXISTS idx_organizer_records_current_path ON organizer_records(current_path);
CREATE INDEX IF NOT EXISTS idx_organizer_records_tmdb_id ON organizer_records(tmdb_id);
CREATE INDEX IF NOT EXISTS idx_organizer_records_manual ON organizer_records(manual_override);
CREATE INDEX IF NOT EXISTS idx_organizer_records_created ON organizer_records(created_at);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`DROP TABLE IF EXISTS organizer_records;`).Error
			},
		},
	}
}
