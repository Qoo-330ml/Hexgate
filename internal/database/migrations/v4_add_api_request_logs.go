package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v4AddApiRequestLogs() []migration.Migration {
	return []migration.Migration{
		{
			Version: 4,
			Name:    "add_api_request_logs_table",
			Up: func(db *gorm.DB) error {
				return db.Exec(`
CREATE TABLE IF NOT EXISTS api_request_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	event_type TEXT,
	category TEXT,
	method TEXT,
	url TEXT,
	status_code INTEGER,
	driver_type TEXT,
	account_name TEXT,
	duration INTEGER,
	is_success INTEGER,
	error_msg TEXT,
	request_size INTEGER,
	response_size INTEGER,
	client_ip TEXT,
	extra TEXT,
	created_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_api_request_logs_event_type ON api_request_logs(event_type);
CREATE INDEX IF NOT EXISTS idx_api_request_logs_category ON api_request_logs(category);
CREATE INDEX IF NOT EXISTS idx_api_request_logs_driver_type ON api_request_logs(driver_type);
CREATE INDEX IF NOT EXISTS idx_api_request_logs_account ON api_request_logs(account_name);
CREATE INDEX IF NOT EXISTS idx_api_request_logs_success ON api_request_logs(is_success);
CREATE INDEX IF NOT EXISTS idx_api_request_logs_created ON api_request_logs(created_at);
`).Error
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`
DROP TABLE IF EXISTS api_request_logs;
`).Error
			},
		},
	}
}
