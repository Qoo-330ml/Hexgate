package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v45AddEmbyUserIPThreshold() []migration.Migration {
	return []migration.Migration{
		{
			Version: 45,
			Name:    "add_emby_user_ip_threshold",
			Up: func(db *gorm.DB) error {
				if !db.Migrator().HasColumn("emby_user_accounts", "ip_threshold") {
					return db.Exec(`ALTER TABLE emby_user_accounts ADD COLUMN ip_threshold INTEGER DEFAULT 0;`).Error
				}
				return nil
			},
			Down: func(db *gorm.DB) error {
				return nil
			},
		},
	}
}
