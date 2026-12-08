package migrations

import (
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// openMigrationsTestDB 打开一个内存库，只建出迁移记录表，用来手工逐版跑 Up。
func openMigrationsTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&migration.SchemaMigration{}); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	return db
}

func migrationByVersion(t *testing.T, version int) migration.Migration {
	t.Helper()
	for _, mg := range All() {
		if mg.Version == version {
			return mg
		}
	}
	t.Fatalf("migration v%d is not registered", version)
	return migration.Migration{}
}

func columnSet(t *testing.T, db *gorm.DB, table string) map[string]bool {
	t.Helper()
	var names []string
	if err := db.Raw("SELECT name FROM pragma_table_info(?)", table).Scan(&names).Error; err != nil {
		t.Fatalf("read columns of %s: %v", table, err)
	}
	columns := make(map[string]bool, len(names))
	for _, name := range names {
		columns[name] = true
	}
	return columns
}

func tableDDLText(t *testing.T, db *gorm.DB, table string) string {
	t.Helper()
	var ddl string
	if err := db.Raw("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&ddl).Error; err != nil {
		t.Fatalf("read ddl of %s: %v", table, err)
	}
	return ddl
}
