package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v24AddEmbyShadowEpisodes() []migration.Migration {
	return []migration.Migration{
		{
			Version: 24,
			Name:    "add_emby_shadow_episodes",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS emby_shadow_episodes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	item_id TEXT,
	series_id TEXT,
	series_name TEXT,
	tmdb_id INTEGER,
	season_number INTEGER,
	episode_number INTEGER,
	path TEXT,
	emby_date_created DATETIME,
	emby_date_last_saved DATETIME,
	seen_at DATETIME,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emby_shadow_episode_item ON emby_shadow_episodes(item_id);
CREATE INDEX IF NOT EXISTS idx_emby_shadow_episode_series ON emby_shadow_episodes(series_id);
CREATE INDEX IF NOT EXISTS idx_emby_shadow_episode_tmdb ON emby_shadow_episodes(tmdb_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emby_shadow_episode_unique ON emby_shadow_episodes(tmdb_id, season_number, episode_number);
CREATE INDEX IF NOT EXISTS idx_emby_shadow_episode_seen ON emby_shadow_episodes(seen_at);
CREATE TABLE IF NOT EXISTS emby_shadow_sync_state (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT,
	last_synced DATETIME,
	updated_at DATETIME,
	created_at DATETIME
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emby_shadow_sync_state_name ON emby_shadow_sync_state(name);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return nil
			},
		},
	}
}
