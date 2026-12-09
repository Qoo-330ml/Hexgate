package migrations

import (
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

type v60PendingDeletion struct {
	ID           uint      `gorm:"primaryKey"`
	Source       string    `gorm:"size:32;index:idx_pending_deletions_source"`
	DriverName   string    `gorm:"size:128"`
	RemoteFileID string    `gorm:"size:64;index:idx_pending_deletions_remote_id"`
	RemotePath   string    `gorm:"size:1024"`
	LocalPath    string    `gorm:"size:1024"`
	SizeBytes    int64
	Reason       string    `gorm:"size:255"`
	Status       string    `gorm:"size:32;index:idx_pending_deletions_status"`
	PurgeAfter   time.Time `gorm:"index:idx_pending_deletions_purge_after"`
	ErrorMessage string    `gorm:"size:1024"`
	CreatedAt    time.Time `gorm:"autoCreateTime"`
	UpdatedAt    time.Time `gorm:"autoUpdateTime"`
}

func (v60PendingDeletion) TableName() string { return "pending_deletions" }

type v60OrganizerCorrection struct {
	ID              uint      `gorm:"primaryKey"`
	NormalizedTitle string    `gorm:"size:255;index:idx_org_correction_lookup"`
	MediaYear       int       `gorm:"index:idx_org_correction_lookup"`
	MediaType       string    `gorm:"size:16;index:idx_org_correction_lookup"`
	BadTMDBID       int       `gorm:"index:idx_org_correction_bad"`
	CorrectedTMDBID int
	CorrectedTitle  string    `gorm:"size:255"`
	CreatedAt       time.Time `gorm:"autoCreateTime"`
	UpdatedAt       time.Time `gorm:"autoUpdateTime"`
}

func (v60OrganizerCorrection) TableName() string { return "organizer_corrections" }

type v60OrganizerRecordMeta struct {
	RecordID           uint      `gorm:"primaryKey"`
	IdentityConfidence string    `gorm:"size:32"`
	ReviewReason       string    `gorm:"size:255"`
	CreatedAt          time.Time `gorm:"autoCreateTime"`
	UpdatedAt          time.Time `gorm:"autoUpdateTime"`
}

func (v60OrganizerRecordMeta) TableName() string { return "organizer_record_metas" }

func v60AddMovieClawEnhancements() []migration.Migration {
	return []migration.Migration{{
		Version: 60,
		Name:    "add_movieclaw_enhancements",
		Up: func(db *gorm.DB) error {
			return autoMigrateModels(db, &v60PendingDeletion{}, &v60OrganizerCorrection{}, &v60OrganizerRecordMeta{})
		},
		Down: func(db *gorm.DB) error {
			_ = db.Migrator().DropTable(&v60OrganizerRecordMeta{})
			_ = db.Migrator().DropTable(&v60OrganizerCorrection{})
			_ = db.Migrator().DropTable(&v60PendingDeletion{})
			return nil
		},
	}}
}
