package database

import (
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database/migrations"
)

// openStartupTestDB 用生产同款 openDB（含 DSN/Pragma/连接池配置）打开一个空的文件库，
// 这样测试在 glebarez 纯 Go（CGO_ENABLED=0）与 cgo 驱动下都能跑。
func openStartupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := openDB(Config{DBPath: filepath.Join(t.TempDir(), "hexgate.db")})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func tableColumns(t *testing.T, db *gorm.DB, table string) map[string]bool {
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

func tableDDL(t *testing.T, db *gorm.DB, table string) string {
	t.Helper()
	var ddl string
	if err := db.Raw("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&ddl).Error; err != nil {
		t.Fatalf("read ddl of %s: %v", table, err)
	}
	return ddl
}

func indexDDL(t *testing.T, db *gorm.DB, index string) string {
	t.Helper()
	var ddl string
	if err := db.Raw("SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?", index).Scan(&ddl).Error; err != nil {
		t.Fatalf("read ddl of index %s: %v", index, err)
	}
	return ddl
}

// applyMigrationVersion 只跑指定版本迁移的 Up，用来构造「历史库逐步升级」的场景。
func applyMigrationVersion(t *testing.T, db *gorm.DB, version int) {
	t.Helper()
	for _, mg := range migrations.All() {
		if mg.Version != version {
			continue
		}
		if mg.Up == nil {
			t.Fatalf("migration v%d has no Up", version)
		}
		if err := mg.Up(db); err != nil {
			t.Fatalf("migration v%d (%s) up failed: %v", version, mg.Name, err)
		}
		return
	}
	t.Fatalf("migration v%d is not registered", version)
}

// TestInitStoreOnEmptyDatabaseSucceeds 覆盖生产启动链路：InitStore = Init(openDB)
// → RunMigrations → RepairCurrentSchema。
// 回归：空库上 RepairCurrentSchema 里的 AutoMigrate(OrganizerRecord) 曾在
// CREATE INDEX idx_organizer_records_pipeline 处报 "no such column: pipeline_job_id"，
// 导致全新安装直接启动失败。
func TestInitStoreOnEmptyDatabaseSucceeds(t *testing.T) {
	cfg := Config{DBPath: filepath.Join(t.TempDir(), "hexgate.db")}
	store, err := InitStore(cfg, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore on an empty database failed: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Logf("close store: %v", err)
		}
	})

	for _, table := range []string{"organizer_records", "share_transfer_snapshots", "media_pipeline_jobs", "system_logs"} {
		if !store.DB.Migrator().HasTable(table) {
			t.Fatalf("table %s was not created on an empty database", table)
		}
	}

	columns := tableColumns(t, store.DB, "organizer_records")
	for _, column := range []string{"pipeline_job_id", "remote_file_id", "pick_code", "sha1", "file_size", "created_at", "updated_at"} {
		if !columns[column] {
			t.Fatalf("organizer_records.%s is missing after startup (columns: %v)", column, columns)
		}
	}
	if ddl := indexDDL(t, store.DB, "idx_organizer_records_pipeline"); !strings.Contains(strings.ToUpper(ddl), "PIPELINE_JOB_ID") {
		t.Fatalf("organizer pipeline index is missing or wrong: %q", ddl)
	}

	// 幂等：再跑一次迁移 + 修复不应该失败，也不应该再把列/表改一遍。
	before := tableDDL(t, store.DB, "organizer_records")
	if err := RunMigrations(store.DB, zap.NewNop().Sugar()); err != nil {
		t.Fatalf("second RunMigrations failed: %v", err)
	}
	if err := RepairCurrentSchema(store.DB); err != nil {
		t.Fatalf("second RepairCurrentSchema failed: %v", err)
	}
	if after := tableDDL(t, store.DB, "organizer_records"); after != before {
		t.Fatalf("organizer_records was rebuilt by a repeated repair:\nbefore: %s\nafter:  %s", before, after)
	}
}

// TestRepairCurrentSchemaAddsColumnsToLegacyOrganizerRecords 覆盖「历史库」：
// v7 建表语句带制表符且没有 pipeline_job_id / remote_file_id / pick_code / sha1 /
// file_size。修复必须只补列，不能重建表（旧实现会重建表并吞掉尾部列）。
func TestRepairCurrentSchemaAddsColumnsToLegacyOrganizerRecords(t *testing.T) {
	db := openStartupTestDB(t)
	applyMigrationVersion(t, db, 7)
	if err := db.Exec("INSERT INTO organizer_records (task_index, status, original_name) VALUES (1, 'success', 'movie.mkv')").Error; err != nil {
		t.Fatalf("insert legacy organizer record: %v", err)
	}

	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("RepairCurrentSchema on a legacy organizer_records table failed: %v", err)
	}

	columns := tableColumns(t, db, "organizer_records")
	for _, column := range tableModelColumnNames(t, db, &OrganizerRecord{}) {
		if !columns[column] {
			t.Fatalf("organizer_records.%s was not added by repair (columns: %v)", column, columns)
		}
	}
	if ddl := indexDDL(t, db, "idx_organizer_records_pipeline"); !strings.Contains(strings.ToUpper(ddl), "PIPELINE_JOB_ID") {
		t.Fatalf("organizer pipeline index was not created: %q", ddl)
	}

	var row struct {
		TaskIndex     int
		Status        string
		OriginalName  string
		PipelineJobID uint
		FileSize      int64
	}
	if err := db.Table("organizer_records").First(&row).Error; err != nil {
		t.Fatalf("read legacy organizer record: %v", err)
	}
	if row.TaskIndex != 1 || row.Status != "success" || row.OriginalName != "movie.mkv" {
		t.Fatalf("legacy organizer record changed: %+v", row)
	}
	if row.PipelineJobID != 0 || row.FileSize != 0 {
		t.Fatalf("legacy organizer defaults = %+v", row)
	}

	// 幂等：第二次修复不应改动结构。
	before := tableDDL(t, db, "organizer_records")
	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("second RepairCurrentSchema failed: %v", err)
	}
	if after := tableDDL(t, db, "organizer_records"); after != before {
		t.Fatalf("organizer_records changed on repeated repair:\nbefore: %s\nafter:  %s", before, after)
	}
}

// TestRepairCurrentSchemaKeepsOrganizerSchemaAfterStepwiseMigrations 覆盖
// 「v7 老 schema + 逐步迁移（v17/v56/v57）后再修复」的升级路径。
// 回归：旧实现会在修复阶段触发 sqlite 驱动的 AlterColumn → recreateTable，
// 按 sqlite_master 里带制表符的建表语句重建表，丢掉 created_at/updated_at/
// pipeline_job_id 等列，随后建索引报 no such column。
func TestRepairCurrentSchemaKeepsOrganizerSchemaAfterStepwiseMigrations(t *testing.T) {
	db := openStartupTestDB(t)
	for _, version := range []int{7, 17, 56, 57} {
		applyMigrationVersion(t, db, version)
	}
	if err := db.Exec("INSERT INTO organizer_records (task_index, status, pipeline_job_id) VALUES (1, 'success', 42)").Error; err != nil {
		t.Fatalf("insert organizer record: %v", err)
	}

	before := tableColumns(t, db, "organizer_records")
	beforeDDL := tableDDL(t, db, "organizer_records")

	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("RepairCurrentSchema after stepwise migrations failed: %v", err)
	}

	after := tableColumns(t, db, "organizer_records")
	for column := range before {
		if !after[column] {
			t.Fatalf("organizer_records.%s was dropped by repair (before: %v, after: %v)", column, before, after)
		}
	}
	if afterDDL := tableDDL(t, db, "organizer_records"); afterDDL != beforeDDL {
		t.Fatalf("organizer_records was rebuilt by repair:\nbefore: %s\nafter:  %s", beforeDDL, afterDDL)
	}

	// v56 建的是部分索引，修复不能把它换成普通索引，也不能删掉。
	if ddl := indexDDL(t, db, "idx_organizer_records_pipeline"); !strings.Contains(ddl, "WHERE pipeline_job_id > 0") {
		t.Fatalf("partial organizer pipeline index was changed by repair: %q", ddl)
	}

	var row struct {
		PipelineJobID uint
	}
	if err := db.Table("organizer_records").First(&row).Error; err != nil {
		t.Fatalf("read organizer record: %v", err)
	}
	if row.PipelineJobID != 42 {
		t.Fatalf("organizer pipeline link = %d, want 42", row.PipelineJobID)
	}
}

// tableModelColumnNames 返回模型声明中的全部列名。
func tableModelColumnNames(t *testing.T, db *gorm.DB, model any) []string {
	t.Helper()
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		t.Fatalf("parse model %T: %v", model, err)
	}
	return append([]string(nil), stmt.Schema.DBNames...)
}
