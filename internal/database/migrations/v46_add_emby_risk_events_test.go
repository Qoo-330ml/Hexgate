package migrations

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestV46AddEmbyRiskEventsCreatesTable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}

	if err := v46AddEmbyRiskEvents()[0].Up(db); err != nil {
		t.Fatal(err)
	}

	for _, column := range []string{"rule_type", "action", "result", "emby_user_id", "session_id", "active_count", "threshold", "details"} {
		var count int
		if err := db.Raw("SELECT COUNT(*) FROM pragma_table_info('emby_risk_events') WHERE name = ?", column).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("column %s count = %d, want 1", column, count)
		}
	}
	for _, column := range []string{"session_id", "emby_user_id", "item_id", "started_at", "ended_at", "duration_seconds", "last_progress_percent"} {
		var count int
		if err := db.Raw("SELECT COUNT(*) FROM pragma_table_info('emby_playback_sessions') WHERE name = ?", column).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("playback column %s count = %d, want 1", column, count)
		}
	}
}
