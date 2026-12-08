package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v8AddEmbyUserAccounts() []migration.Migration {
	return []migration.Migration{
		{
			Version: 8,
			Name:    "add_emby_user_accounts",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS emby_user_accounts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	emby_user_id TEXT,
	emby_user_name TEXT,
	display_name TEXT,
	role TEXT DEFAULT 'user',
	enabled BOOLEAN DEFAULT true,
	cookie TEXT,
	account_name TEXT,
	account_user_id TEXT,
	account_user_name TEXT,
	bound_at DATETIME,
	last_login_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emby_user_accounts_emby_user_id ON emby_user_accounts(emby_user_id);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`DROP TABLE IF EXISTS emby_user_accounts;`).Error
			},
		},
	}
}
