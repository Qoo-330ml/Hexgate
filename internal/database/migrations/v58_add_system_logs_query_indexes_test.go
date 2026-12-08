package migrations

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestV58AddsSystemLogQueryIndexesIdempotently(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
CREATE TABLE system_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    level TEXT,
    category TEXT,
    message TEXT,
    metadata TEXT,
    created_at DATETIME
);
INSERT INTO system_logs(level, category, message, created_at) VALUES
    ('info', 'system', 'kept', '2024-05-01 12:00:00'),
    ('info', 'playback', '播放 (Emby direct) | 来源=/video/legacy.mkv', '2024-05-01 12:00:01');
`).Error; err != nil {
		t.Fatal(err)
	}

	migration := v58AddSystemLogsQueryIndexes()[0]
	if err := migration.Up(db); err != nil {
		t.Fatal(err)
	}
	for _, index := range []string{
		"idx_system_logs_category_created",
		"idx_system_logs_level_created",
		"idx_system_logs_visible_created",
	} {
		if !db.Migrator().HasIndex("system_logs", index) {
			t.Fatalf("index %s was not created", index)
		}
	}

	// 迁移必须幂等：重复执行不能报错，也不能再次改动数据。
	if err := migration.Up(db); err != nil {
		t.Fatalf("re-running migration failed: %v", err)
	}

	var count int64
	if err := db.Table("system_logs").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("system_logs rows = %d, want 2 (no history may be deleted)", count)
	}

	// 历史噪音行必须被回填到 playback_route，普通行保持不变。
	var backfilled, untouched int64
	if err := db.Table("system_logs").Where("category = 'playback_route' AND message LIKE '播放 (Emby direct)%'").Count(&backfilled).Error; err != nil {
		t.Fatal(err)
	}
	if backfilled != 1 {
		t.Fatalf("legacy Emby direct rows backfilled = %d, want 1", backfilled)
	}
	if err := db.Table("system_logs").Where("category = 'system' AND message = 'kept'").Count(&untouched).Error; err != nil {
		t.Fatal(err)
	}
	if untouched != 1 {
		t.Fatalf("unrelated rows changed, want 1 kept row, got %d", untouched)
	}

	if err := migration.Down(db); err != nil {
		t.Fatal(err)
	}
	for _, index := range []string{
		"idx_system_logs_category_created",
		"idx_system_logs_level_created",
		"idx_system_logs_visible_created",
	} {
		if db.Migrator().HasIndex("system_logs", index) {
			t.Fatalf("index %s was not dropped", index)
		}
	}
}

func TestV58BackfillsHistoricalPlaybackNoise(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
CREATE TABLE system_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    level TEXT,
    category TEXT,
    message TEXT,
    metadata TEXT,
    created_at DATETIME
);
INSERT INTO system_logs(level, category, message, created_at) VALUES
    ('info', 'playback', '播放 (Emby direct) | 来源=/video/a.mkv | 客户端=127.0.0.1', '2024-03-01 08:00:00'),
    ('info', '', '播放 (Emby direct) | 来源=/video/b.mkv', '2024-03-01 08:00:01'),
    ('info', 'playback', '播放 (Emby expired) | 来源=/video/c.mkv', '2024-03-01 08:00:02'),
    ('info', 'playback_route', '播放 (Emby direct) | 来源=/video/d.mkv', '2024-03-01 08:00:03'),
    ('info', 'system', '播放 (开始) | 来源=/video/e.mkv', '2024-03-01 08:00:04');
`).Error; err != nil {
		t.Fatal(err)
	}

	migration := v58AddSystemLogsQueryIndexes()[0]
	if err := migration.Up(db); err != nil {
		t.Fatal(err)
	}
	if err := migration.Up(db); err != nil {
		t.Fatalf("re-running migration failed: %v", err)
	}

	type row struct {
		Message  string
		Category string
	}
	var rows []row
	if err := db.Raw("SELECT message, category FROM system_logs ORDER BY id ASC").Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{"playback_route", "playback_route", "playback", "playback_route", "system"}
	if len(rows) != len(want) {
		t.Fatalf("rows = %d, want %d", len(rows), len(want))
	}
	for i, category := range want {
		if rows[i].Category != category {
			t.Fatalf("row %d (%q) category = %q, want %q", i, rows[i].Message, rows[i].Category, category)
		}
	}
}

func TestV58SkipsMissingSystemLogsTable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := v58AddSystemLogsQueryIndexes()[0].Up(db); err != nil {
		t.Fatalf("migration should tolerate a database without system_logs: %v", err)
	}
	if err := v58AddSystemLogsQueryIndexes()[0].Down(db); err != nil {
		t.Fatalf("down migration should tolerate a database without system_logs: %v", err)
	}
}
