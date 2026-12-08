package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v26AddEmbyUserGroupsInvites() []migration.Migration {
	return []migration.Migration{
		{
			Version: 26,
			Name:    "add_emby_user_groups_invites",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS emby_user_groups (
	id TEXT PRIMARY KEY,
	name TEXT,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emby_user_groups_name ON emby_user_groups(name);

CREATE TABLE IF NOT EXISTS emby_user_group_members (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	group_id TEXT,
	user_id TEXT,
	created_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emby_user_group_members_group_user ON emby_user_group_members(group_id, user_id);
CREATE INDEX IF NOT EXISTS idx_emby_user_group_members_user ON emby_user_group_members(user_id);

CREATE TABLE IF NOT EXISTS emby_invites (
	code TEXT PRIMARY KEY,
	expires_at DATETIME,
	max_uses INTEGER,
	used_count INTEGER DEFAULT 0,
	group_id TEXT,
	is_active BOOLEAN DEFAULT true,
	created_by TEXT,
	created_at DATETIME,
	updated_at DATETIME,
	used_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_emby_invites_expires ON emby_invites(expires_at);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
DROP TABLE IF EXISTS emby_invites;
DROP TABLE IF EXISTS emby_user_group_members;
DROP TABLE IF EXISTS emby_user_groups;
`).Error
			},
		},
	}
}
