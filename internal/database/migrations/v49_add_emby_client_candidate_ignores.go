package migrations

import (
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

type embyClientCandidateIgnoreMigrationModel struct {
	ID        string    `gorm:"primaryKey;size:40"`
	Client    string    `gorm:"size:128"`
	Device    string    `gorm:"size:128"`
	CreatedAt time.Time `gorm:"autoCreateTime"`
}

func (embyClientCandidateIgnoreMigrationModel) TableName() string {
	return "emby_client_candidate_ignores"
}

func v49AddEmbyClientCandidateIgnores() []migration.Migration {
	return []migration.Migration{
		{
			Version: 49,
			Name:    "add_emby_client_candidate_ignores",
			Up: func(db *gorm.DB) error {
				return autoMigrateModels(db, &embyClientCandidateIgnoreMigrationModel{})
			},
			Down: func(db *gorm.DB) error {
				return db.Exec(`DROP TABLE IF EXISTS emby_client_candidate_ignores;`).Error
			},
		},
	}
}
