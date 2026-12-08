package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v2AddFileExtraIndexes() []migration.Migration {
	return []migration.Migration{
		{
			Version: 2,
			Name:    "add_files_cid_name_composite_index",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE INDEX IF NOT EXISTS idx_files_cid_name ON files(cid, name);
CREATE INDEX IF NOT EXISTS idx_files_is_dir ON files(is_dir);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
DROP INDEX IF EXISTS idx_files_cid_name;
DROP INDEX IF EXISTS idx_files_is_dir;
`).Error
			},
		},
	}
}
