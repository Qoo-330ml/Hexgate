package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v52RemoveAffCodes() []migration.Migration {
	return []migration.Migration{{
		Version: 52,
		Name:    "remove_aff_codes",
		Up: func(db *gorm.DB) error {
			for table, statements := range map[string][]string{
				"emby_user_accounts": {"DROP INDEX IF EXISTS idx_emby_user_accounts_aff_code", "ALTER TABLE emby_user_accounts DROP COLUMN aff_code"},
				"emby_invites":       {"DROP INDEX IF EXISTS idx_emby_invites_aff_code", "ALTER TABLE emby_invites DROP COLUMN aff_code"},
			} {
				if db.Migrator().HasColumn(table, "aff_code") {
					for _, statement := range statements {
						if err := db.Exec(statement).Error; err != nil {
							return err
						}
					}
				}
			}
			return nil
		},
		Down: func(db *gorm.DB) error { return nil },
	}}
}
