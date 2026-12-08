package migration

import (
	"time"

	"gorm.io/gorm"
)

type Migration struct {
	Version int
	Name    string
	Up      func(db *gorm.DB) error
	Down    func(db *gorm.DB) error
}

type SchemaMigration struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Version   int       `gorm:"uniqueIndex;column:version" json:"version"`
	Name      string    `gorm:"size:256" json:"name"`
	Batch     int       `json:"batch"`
	AppliedAt time.Time `json:"applied_at"`
}

func (SchemaMigration) TableName() string { return "schema_migrations" }

type MigrationStatus struct {
	Version int
	Name    string
	Applied bool
}
