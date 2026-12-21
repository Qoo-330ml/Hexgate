package database

import (
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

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

	for _, model := range currentSchemaModels() {
		if !store.DB.Migrator().HasTable(model) {
			t.Fatalf("table for %T was not created on an empty database", model)
		}
	}

	columns := tableColumns(t, store.DB, "organizer_records")
	for _, column := range []string{"pipeline_job_id", "remote_file_id", "pick_code", "sha1", "file_size", "created_at", "updated_at"} {
		if !columns[column] {
			t.Fatalf("organizer_records.%s is missing after startup (columns: %v)", column, columns)
		}
	}

	for index, fragment := range map[string]string{
		"idx_organizer_records_pipeline":        "WHERE pipeline_job_id > 0",
		"idx_share_transfer_snapshots_pipeline": "WHERE pipeline_job_id > 0",
		"idx_system_logs_visible_created":       "WHERE category <> 'playback_route'",
		"idx_system_logs_category_created":      "category",
		"idx_files_cid_name":                    "cid",
		"idx_emby_shadow_episode_created":       "emby_date_created",
		"idx_hexpool_pub_enabled_driver_id":     "driver_name",
		"idx_candidates_compact_empty":          "WHERE compact_search_text = ''",
	} {
		ddl := indexDDL(t, store.DB, index)
		if !strings.Contains(ddl, fragment) {
			t.Fatalf("index %s DDL = %q, want fragment %q", index, ddl, fragment)
		}
	}

	statuses, err := MigratorStatus(store.DB, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("MigratorStatus failed: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Version != 1 || !statuses[0].Applied {
		t.Fatalf("unexpected migration statuses: %+v", statuses)
	}

	// Idempotency: running migrations and repair again must not recreate tables.
	before := tableDDL(t, store.DB, "organizer_records")
	if err := RunMigrations(store.DB, zap.NewNop().Sugar()); err != nil {
		t.Fatalf("second RunMigrations failed: %v", err)
	}
	if err := RepairCurrentSchema(store.DB); err != nil {
		t.Fatalf("second RepairCurrentSchema failed: %v", err)
	}
	if after := tableDDL(t, store.DB, "organizer_records"); after != before {
		t.Fatalf("organizer_records was rebuilt by repeated repair:\nbefore: %s\nafter:  %s", before, after)
	}
}

func TestRepairCurrentSchemaAddsMissingColumnsWithoutRecreatingTable(t *testing.T) {
	db := openStartupTestDB(t)
	if err := db.Exec(`CREATE TABLE organizer_records (id INTEGER PRIMARY KEY AUTOINCREMENT, task_index INTEGER, status TEXT, original_name TEXT)`).Error; err != nil {
		t.Fatalf("create minimal organizer_records: %v", err)
	}
	if err := db.Exec(`INSERT INTO organizer_records (task_index, status, original_name) VALUES (1, 'success', 'movie.mkv')`).Error; err != nil {
		t.Fatalf("insert row: %v", err)
	}

	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("RepairCurrentSchema failed: %v", err)
	}

	columns := tableColumns(t, db, "organizer_records")
	for _, column := range tableModelColumnNames(t, db, &OrganizerRecord{}) {
		if !columns[column] {
			t.Fatalf("organizer_records.%s was not added by repair", column)
		}
	}
	if ddl := indexDDL(t, db, "idx_organizer_records_pipeline"); !strings.Contains(ddl, "WHERE pipeline_job_id > 0") {
		t.Fatalf("partial index missing: %q", ddl)
	}

	var row struct {
		TaskIndex    int
		Status       string
		OriginalName string
	}
	if err := db.Table("organizer_records").First(&row).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if row.TaskIndex != 1 || row.Status != "success" || row.OriginalName != "movie.mkv" {
		t.Fatalf("row changed after additive repair: %+v", row)
	}
}

func tableModelColumnNames(t *testing.T, db *gorm.DB, model any) []string {
	t.Helper()
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(model); err != nil {
		t.Fatalf("parse model %T: %v", model, err)
	}
	return append([]string(nil), stmt.Schema.DBNames...)
}

func TestRepairCurrentSchemaDowngradesUniqueEmbyShadowItemIndex(t *testing.T) {
	db := openStartupTestDB(t)
	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("initial RepairCurrentSchema failed: %v", err)
	}
	// 模拟老版本数据库：先删普通索引，建回 UNIQUE INDEX idx_emby_shadow_episode_item。
	if err := db.Exec(`DROP INDEX IF EXISTS idx_emby_shadow_episode_item`).Error; err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if err := db.Exec(`CREATE UNIQUE INDEX idx_emby_shadow_episode_item ON emby_shadow_episodes(item_id)`).Error; err != nil {
		t.Fatalf("create legacy unique index: %v", err)
	}
	if err := db.Create(&EmbyShadowEpisode{
		ItemID:        "legacy-multi",
		SeriesID:      "series-1",
		SeriesName:    "Show",
		TMDBID:        500,
		SeasonNumber:  1,
		EpisodeNumber: 1,
	}).Error; err != nil {
		t.Fatalf("seed legacy episode: %v", err)
	}

	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("RepairCurrentSchema downgrade failed: %v", err)
	}

	ddl := indexDDL(t, db, "idx_emby_shadow_episode_item")
	if ddl == "" || strings.Contains(strings.ToUpper(ddl), "UNIQUE") {
		t.Fatalf("idx_emby_shadow_episode_item DDL = %q, want non-unique index", ddl)
	}

	// 同一个 ItemID 展开第 2 集应能成功写入。
	if err := db.Create(&EmbyShadowEpisode{
		ItemID:        "legacy-multi",
		SeriesID:      "series-1",
		SeriesName:    "Show",
		TMDBID:        500,
		SeasonNumber:  1,
		EpisodeNumber: 2,
	}).Error; err != nil {
		t.Fatalf("insert second episode with same item_id failed: %v", err)
	}
}

func TestRepairCurrentSchemaBackfillsCompactSearchTextAndSkipsGenericSeasonKeywords(t *testing.T) {
	db := openStartupTestDB(t)
	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("initial RepairCurrentSchema: %v", err)
	}

	// 模拟历史库中 compact_search_text 为空的旧记录。
	if err := db.Exec(`
		INSERT INTO resource_candidates (fingerprint, source_kind, title, subtitle, compact_search_text)
		VALUES ('fp-legacy-1', 'torrent', 'The.Bear.S01E01.2160p', '熊家餐馆 第1季', ''),
		       ('fp-other-1', 'torrent', 'Other.Show.S01E01.1080p', '别的剧 第1季', '')
	`).Error; err != nil {
		t.Fatalf("seed legacy candidates: %v", err)
	}

	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("backfill RepairCurrentSchema: %v", err)
	}

	var emptyCount int64
	if err := db.Model(&ResourceCandidate{}).Where("compact_search_text = ''").Count(&emptyCount).Error; err != nil {
		t.Fatalf("count empty compact_search_text: %v", err)
	}
	if emptyCount != 0 {
		t.Fatalf("expected 0 empty compact_search_text rows after repair, got %d", emptyCount)
	}

	var bear ResourceCandidate
	if err := db.Where("fingerprint = ?", "fp-legacy-1").First(&bear).Error; err != nil {
		t.Fatalf("read backfilled row: %v", err)
	}
	wantCompact := buildCandidateCompactSearchText("The.Bear.S01E01.2160p", "熊家餐馆 第1季")
	if bear.CompactSearchText != wantCompact {
		t.Fatalf("CompactSearchText = %q, want %q", bear.CompactSearchText, wantCompact)
	}

	for _, generic := range []string{"第1季", "第一季", "Season 1", "S02", "特别篇", "Specials"} {
		if !IsGenericSeasonKeyword(generic) {
			t.Errorf("IsGenericSeasonKeyword(%q) = false, want true", generic)
		}
	}
	for _, realTitle := range []string{"披荆斩棘", "庆余年第二季", "The Bear"} {
		if IsGenericSeasonKeyword(realTitle) {
			t.Errorf("IsGenericSeasonKeyword(%q) = true, want false", realTitle)
		}
	}
}
