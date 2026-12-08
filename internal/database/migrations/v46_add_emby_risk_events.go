package migrations

import (
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

type embyRiskEventMigrationModel struct {
	ID           uint   `gorm:"primaryKey"`
	RuleType     string `gorm:"index:idx_emby_risk_events_rule;size:64"`
	Action       string `gorm:"index:idx_emby_risk_events_action;size:32"`
	Result       string `gorm:"index:idx_emby_risk_events_result;size:32"`
	EmbyUserID   string `gorm:"index:idx_emby_risk_events_user;size:128"`
	EmbyUserName string `gorm:"size:128"`
	SessionID    string `gorm:"size:128"`
	ItemID       string `gorm:"size:128"`
	Media        string `gorm:"size:512"`
	Source       string `gorm:"size:1024"`
	Driver       string `gorm:"size:128"`
	IP           string `gorm:"size:64"`
	Network      string `gorm:"size:128"`
	Location     string `gorm:"size:256"`
	Client       string `gorm:"size:128"`
	Device       string `gorm:"size:128"`
	ActiveCount  int
	Threshold    int
	Message      string    `gorm:"type:text"`
	Details      string    `gorm:"type:text"`
	CreatedAt    time.Time `gorm:"autoCreateTime;index:idx_emby_risk_events_created"`
}

func (embyRiskEventMigrationModel) TableName() string { return "emby_risk_events" }

type embyPlaybackSessionMigrationModel struct {
	ID                  uint       `gorm:"primaryKey"`
	SessionID           string     `gorm:"index:idx_emby_playback_sessions_session;size:128"`
	EmbyUserID          string     `gorm:"index:idx_emby_playback_sessions_user;size:128"`
	EmbyUserName        string     `gorm:"size:128"`
	ItemID              string     `gorm:"index:idx_emby_playback_sessions_item;size:128"`
	Media               string     `gorm:"size:512"`
	Source              string     `gorm:"size:1024"`
	Driver              string     `gorm:"size:128"`
	IP                  string     `gorm:"size:64"`
	Network             string     `gorm:"index:idx_emby_playback_sessions_network;size:128"`
	Location            string     `gorm:"size:256"`
	Client              string     `gorm:"size:128"`
	Device              string     `gorm:"size:128"`
	StartedAt           time.Time  `gorm:"index:idx_emby_playback_sessions_started"`
	EndedAt             *time.Time `gorm:"index:idx_emby_playback_sessions_ended"`
	DurationSeconds     int64
	LastProgressPercent float64
	CreatedAt           time.Time `gorm:"autoCreateTime"`
	UpdatedAt           time.Time `gorm:"autoUpdateTime"`
}

func (embyPlaybackSessionMigrationModel) TableName() string { return "emby_playback_sessions" }

func v46AddEmbyRiskEvents() []migration.Migration {
	return []migration.Migration{
		{
			Version: 46,
			Name:    "add_emby_risk_events",
			Up: func(db *gorm.DB) error {
				return autoMigrateModels(db, &embyRiskEventMigrationModel{}, &embyPlaybackSessionMigrationModel{})
			},
			Down: func(db *gorm.DB) error {
				if err := db.Exec(`DROP TABLE IF EXISTS emby_playback_sessions;`).Error; err != nil {
					return err
				}
				return db.Exec(`DROP TABLE IF EXISTS emby_risk_events;`).Error
			},
		},
	}
}
