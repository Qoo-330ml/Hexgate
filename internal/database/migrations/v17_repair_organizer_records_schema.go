package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/gorm"
)

func v17RepairOrganizerRecordsSchema() []migration.Migration {
	return []migration.Migration{
		{
			Version: 17,
			Name:    "repair_organizer_records_schema",
			Up: func(db *gorm.DB) error {
				return repairOrganizerRecordsColumns(db)
			},
			Down: func(db *gorm.DB) error {
				return nil
			},
		},
	}
}

func repairOrganizerRecordsColumns(db *gorm.DB) error {
	missing, err := missingOrganizerColumns(db)
	if err != nil {
		return err
	}
	for _, col := range missing {
		if err := db.Exec("ALTER TABLE organizer_records ADD COLUMN " + col + " DATETIME").Error; err != nil {
			return err
		}
	}
	return nil
}

func missingOrganizerColumns(db *gorm.DB) ([]string, error) {
	var missing []string
	for _, col := range []string{"created_at", "updated_at"} {
		var count int
		if err := db.Raw("SELECT COUNT(*) FROM pragma_table_info('organizer_records') WHERE name = ?", col).Scan(&count).Error; err != nil {
			return nil, err
		}
		if count == 0 {
			missing = append(missing, col)
		}
	}
	return missing, nil
}
