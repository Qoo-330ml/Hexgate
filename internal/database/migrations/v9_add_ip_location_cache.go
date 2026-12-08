package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v9AddIPLocationCache() []migration.Migration {
	return []migration.Migration{
		{
			Version: 9,
			Name:    "add_ip_location_cache",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS ip_location_cache (
	ip TEXT PRIMARY KEY,
	provider TEXT,
	location TEXT,
	district TEXT,
	street TEXT,
	isp TEXT,
	latitude REAL,
	longitude REAL,
	formatted TEXT,
	uploaded_at DATETIME,
	expires_at DATETIME NOT NULL,
	created_at DATETIME,
	updated_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_ip_location_cache_expires_at ON ip_location_cache(expires_at);
CREATE INDEX IF NOT EXISTS idx_ip_location_cache_uploaded_at ON ip_location_cache(uploaded_at);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`DROP TABLE IF EXISTS ip_location_cache;`).Error
			},
		},
	}
}
