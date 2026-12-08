package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v42AddEmbyUserExpiry() []migration.Migration {
	return []migration.Migration{
		{
			Version: 42,
			Name:    "add_emby_user_expiry",
			Up: func(db *gorm.DB) error {
				if !db.Migrator().HasColumn("emby_user_accounts", "expires_at") {
					if err := db.Exec(`ALTER TABLE emby_user_accounts ADD COLUMN expires_at DATETIME;`).Error; err != nil {
						return err
					}
				}
				if !db.Migrator().HasColumn("emby_user_accounts", "never_expires") {
					if err := db.Exec(`ALTER TABLE emby_user_accounts ADD COLUMN never_expires BOOLEAN DEFAULT false;`).Error; err != nil {
						return err
					}
				}
				return db.Exec(`CREATE INDEX IF NOT EXISTS idx_emby_user_accounts_expires_at ON emby_user_accounts(expires_at);`).Error
			},
			Down: func(db *gorm.DB) error {
				return nil
			},
		},
	}
}
