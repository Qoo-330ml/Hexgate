package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v44AddEmbyInviteAccountExpiry() []migration.Migration {
	return []migration.Migration{
		{
			Version: 44,
			Name:    "add_emby_invite_account_expiry",
			Up: func(db *gorm.DB) error {
				if !db.Migrator().HasColumn("emby_invites", "account_expiry_date") {
					return db.Exec(`ALTER TABLE emby_invites ADD COLUMN account_expiry_date DATETIME;`).Error
				}
				return nil
			},
			Down: func(db *gorm.DB) error {
				return nil
			},
		},
	}
}
