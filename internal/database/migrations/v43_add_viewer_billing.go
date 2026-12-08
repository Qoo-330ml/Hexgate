package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v43AddViewerBilling() []migration.Migration {
	return []migration.Migration{
		{
			Version: 43,
			Name:    "add_viewer_billing",
			Up: func(db *gorm.DB) error {
				if err := db.Exec(`
CREATE TABLE IF NOT EXISTS emby_user_ban_states (
	emby_user_id TEXT PRIMARY KEY,
	emby_user_name TEXT,
	reason TEXT,
	active BOOLEAN DEFAULT true,
	message TEXT,
	created_at DATETIME,
	updated_at DATETIME,
	cleared_at DATETIME
);`).Error; err != nil {
					return err
				}
				if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_emby_user_ban_states_reason ON emby_user_ban_states(reason);`).Error; err != nil {
					return err
				}
				if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_emby_user_ban_states_active ON emby_user_ban_states(active);`).Error; err != nil {
					return err
				}
				if err := db.Exec(`
CREATE TABLE IF NOT EXISTS emby_playback_orders (
	order_id TEXT PRIMARY KEY,
	emby_user_id TEXT,
	emby_user_name TEXT,
	order_type TEXT,
	plan_key TEXT,
	plan_name TEXT,
	duration_days INTEGER,
	amount_cents INTEGER,
	pay_type TEXT,
	provider TEXT,
	provider_order_id TEXT,
	status TEXT,
	pay_url TEXT,
	qr_code TEXT,
	notify_raw TEXT,
	last_error TEXT,
	created_at DATETIME,
	updated_at DATETIME,
	paid_at DATETIME,
	expires_at DATETIME
);`).Error; err != nil {
					return err
				}
				if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_emby_playback_orders_emby_user_id ON emby_playback_orders(emby_user_id);`).Error; err != nil {
					return err
				}
				if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_emby_playback_orders_order_type ON emby_playback_orders(order_type);`).Error; err != nil {
					return err
				}
				if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_emby_playback_orders_status ON emby_playback_orders(status);`).Error; err != nil {
					return err
				}
				return db.Exec(`CREATE INDEX IF NOT EXISTS idx_emby_playback_orders_expires_at ON emby_playback_orders(expires_at);`).Error
			},
			Down: func(db *gorm.DB) error {
				if err := db.Exec(`DROP TABLE IF EXISTS emby_playback_orders;`).Error; err != nil {
					return err
				}
				return db.Exec(`DROP TABLE IF EXISTS emby_user_ban_states;`).Error
			},
		},
	}
}
