package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v57AddOrganizerRemoteIdentity() []migration.Migration {
	return []migration.Migration{{
		Version: 57,
		Name:    "add_organizer_remote_identity",
		Up: func(db *gorm.DB) error {
			if !db.Migrator().HasTable("organizer_records") {
				return nil
			}
			columns := []struct {
				name       string
				definition string
			}{
				{name: "remote_file_id", definition: "TEXT"},
				{name: "pick_code", definition: "TEXT"},
				{name: "sha1", definition: "TEXT"},
				{name: "file_size", definition: "INTEGER NOT NULL DEFAULT 0"},
			}
			for _, column := range columns {
				if db.Migrator().HasColumn("organizer_records", column.name) {
					continue
				}
				if err := db.Exec("ALTER TABLE organizer_records ADD COLUMN " + column.name + " " + column.definition).Error; err != nil {
					return err
				}
			}
			return nil
		},
		Down: func(db *gorm.DB) error {
			for _, column := range []string{"file_size", "sha1", "pick_code", "remote_file_id"} {
				if db.Migrator().HasColumn("organizer_records", column) {
					if err := db.Migrator().DropColumn("organizer_records", column); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}}
}
