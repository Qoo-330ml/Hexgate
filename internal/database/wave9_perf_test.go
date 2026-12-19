package database

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestWave9PickCodeIndexesUsedByQueryPlanner(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "wave9_idx.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if sqlDB, sErr := db.DB(); sErr == nil {
		defer sqlDB.Close()
	}

	if err := RepairCurrentSchema(db); err != nil {
		t.Fatalf("RepairCurrentSchema failed: %v", err)
	}

	checkIndexPlan := func(query string, expectedIdx string) {
		t.Helper()
		var rows []struct {
			Detail string `gorm:"column:detail"`
		}
		if err := db.Raw("EXPLAIN QUERY PLAN " + query).Scan(&rows).Error; err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN failed for %q: %v", query, err)
		}
		joined := ""
		for _, r := range rows {
			joined += r.Detail + " | "
		}
		if !strings.Contains(joined, expectedIdx) {
			t.Fatalf("expected query plan to use %s, got: %s", expectedIdx, joined)
		}
	}

	checkIndexPlan(
		"SELECT * FROM organizer_records WHERE pick_code IN ('pc1', 'pc2') ORDER BY updated_at DESC",
		"idx_organizer_records_pick_code",
	)
	checkIndexPlan(
		"SELECT * FROM remote_file_cache WHERE pick_code IN ('pc1', 'pc2') ORDER BY updated_at DESC",
		"idx_remote_file_cache_pick_code",
	)
}
