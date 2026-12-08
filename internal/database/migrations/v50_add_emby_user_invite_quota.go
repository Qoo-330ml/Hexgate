package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v50AddEmbyUserInviteQuota() []migration.Migration {
	return []migration.Migration{
		{
			Version: 50,
			Name:    "add_emby_user_invite_quota",
			Up: func(db *gorm.DB) error {
				if !db.Migrator().HasColumn("emby_user_accounts", "invite_quota") {
					return db.Exec(`ALTER TABLE emby_user_accounts ADD COLUMN invite_quota INTEGER DEFAULT 0;`).Error
				}
				return nil
			},
			Down: func(db *gorm.DB) error {
				return nil
			},
		},
	}
}
