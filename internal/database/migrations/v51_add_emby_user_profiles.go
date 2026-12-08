package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

type embyUserProfileMigrationModel struct {
	ID        uint   `gorm:"primaryKey"`
	Email     string `gorm:"size:254"`
	AvatarURL string `gorm:"size:2048"`
	Theme     string `gorm:"size:16"`
	UITheme   string `gorm:"size:32"`
}

func (embyUserProfileMigrationModel) TableName() string { return "emby_user_accounts" }

func v51AddEmbyUserProfiles() []migration.Migration {
	return []migration.Migration{{
		Version: 51,
		Name:    "add_emby_user_profiles",
		Up: func(db *gorm.DB) error {
			return autoMigrateModels(db, &embyUserProfileMigrationModel{})
		},
		Down: func(db *gorm.DB) error { return nil },
	}}
}
