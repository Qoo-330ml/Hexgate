package database

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

func TestStoreAsyncLogBatcherAndFlush(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "log-batcher.db")
	st, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	}()

	st.EnableAsyncLogBatching()

	const total = 80
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < total; i++ {
			st.LogSystem("info", "batch_test", fmt.Sprintf("sys-msg-%d", i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < total; i++ {
			st.LogApiRequest(EventCDNRedirect, CategoryCDN, "GET", fmt.Sprintf("https://example.test/%d", i), "", "", 302, 5, true, "", "127.0.0.1", nil)
		}
	}()
	wg.Wait()

	// 显式 Flush 后应立即全部可见
	st.FlushLogs()

	var sysCount, apiCount int64
	if err := st.DB.Model(&SystemLog{}).Where("category = ?", "batch_test").Count(&sysCount).Error; err != nil {
		t.Fatalf("count system_logs failed: %v", err)
	}
	if sysCount != total {
		t.Fatalf("system_logs count = %d, want %d", sysCount, total)
	}

	logs, apiTotal, err := st.QueryApiRequestLogs(ApiRequestLogQuery{EventType: EventCDNRedirect, Limit: 200})
	if err != nil {
		t.Fatalf("QueryApiRequestLogs failed: %v", err)
	}
	apiCount = int64(len(logs))
	if apiTotal != total || apiCount != total {
		t.Fatalf("api_request_logs total=%d len=%d, want %d", apiTotal, apiCount, total)
	}
}

func TestDeleteOlderThanBatchedAndRunCleanup(t *testing.T) {
	origYield := cleanupBatchYield
	cleanupBatchYield = 0
	t.Cleanup(func() { cleanupBatchYield = origYield })

	dbPath := filepath.Join(t.TempDir(), "cleanup-batched.db")
	st, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	}()

	now := time.Now()
	old40d := now.AddDate(0, 0, -40)
	old100d := now.AddDate(0, 0, -100)
	recent := now.Add(-1 * time.Hour)

	// 写入超过单个分片（batchSize=25）的旧系统日志与若干新日志，验证多分片循环删除
	sysRows := make([]SystemLog, 0, 65)
	for i := 0; i < 55; i++ {
		sysRows = append(sysRows, SystemLog{Level: "info", Category: "old", Message: fmt.Sprintf("old-%d", i), CreatedAt: old40d})
	}
	for i := 0; i < 10; i++ {
		sysRows = append(sysRows, SystemLog{Level: "info", Category: "new", Message: fmt.Sprintf("new-%d", i), CreatedAt: recent})
	}
	if err := st.SystemLogs.BatchCreate(st.DB, sysRows); err != nil {
		t.Fatalf("seed system_logs failed: %v", err)
	}

	deleted, err := deleteOlderThanBatched(st.DB, "system_logs", "id", "created_at", now.AddDate(0, 0, -30), "", 25)
	if err != nil {
		t.Fatalf("deleteOlderThanBatched failed: %v", err)
	}
	if deleted != 55 {
		t.Fatalf("deleted = %d, want 55", deleted)
	}
	var remaining int64
	if err := st.DB.Model(&SystemLog{}).Count(&remaining).Error; err != nil {
		t.Fatalf("count remaining system_logs failed: %v", err)
	}
	if remaining != 10 {
		t.Fatalf("remaining system_logs = %d, want 10", remaining)
	}

	// 验证 RunCleanup 覆盖新增清理表（emby_playback_sessions / emby_risk_events / ip_location_cache / path_pickcode / emby_path_cache）
	endedOld := old100d
	endedRecent := recent
	sessions := []EmbyPlaybackSession{
		{SessionID: "s-old-ended", StartedAt: old100d, EndedAt: &endedOld},
		{SessionID: "s-old-active", StartedAt: old100d, EndedAt: nil}, // 未结束会话不应被清理
		{SessionID: "s-recent", StartedAt: recent, EndedAt: &endedRecent},
	}
	if err := st.DB.Create(&sessions).Error; err != nil {
		t.Fatalf("seed sessions failed: %v", err)
	}

	risks := []EmbyRiskEvent{
		{RuleType: "ip", Action: "warn", Result: "ok", CreatedAt: old100d},
		{RuleType: "ip", Action: "warn", Result: "ok", CreatedAt: recent},
	}
	if err := st.DB.Create(&risks).Error; err != nil {
		t.Fatalf("seed risk events failed: %v", err)
	}

	ips := []IPLocationCache{
		{IP: "1.1.1.1", ExpiresAt: old40d},
		{IP: "8.8.8.8", ExpiresAt: now.Add(24 * time.Hour)},
	}
	if err := st.DB.Create(&ips).Error; err != nil {
		t.Fatalf("seed ip cache failed: %v", err)
	}

	if err := st.DB.Exec("INSERT INTO path_pickcode (path, pick_code, binding_generation, updated_at) VALUES (?, ?, 0, ?), (?, ?, 0, ?)",
		"/old/a.mkv", "p1", old40d, "/new/b.mkv", "p2", recent).Error; err != nil {
		t.Fatalf("seed path_pickcode failed: %v", err)
	}
	if err := st.DB.Exec("INSERT INTO emby_path_cache (item_id, path_115, updated_at) VALUES (?, ?, ?), (?, ?, ?)",
		"item-old", "/old/a.mkv", old40d, "item-new", "/new/b.mkv", recent).Error; err != nil {
		t.Fatalf("seed emby_path_cache failed: %v", err)
	}

	if err := st.RunCleanup(); err != nil {
		t.Fatalf("RunCleanup failed: %v", err)
	}

	assertCount := func(table string, want int64) {
		t.Helper()
		var got int64
		if err := st.DB.Table(table).Count(&got).Error; err != nil {
			t.Fatalf("count %s failed: %v", table, err)
		}
		if got != want {
			t.Fatalf("table %s count = %d, want %d", table, got, want)
		}
	}
	assertCount("emby_playback_sessions", 2) // old-active + recent
	assertCount("emby_risk_events", 1)
	assertCount("ip_location_cache", 1)
	assertCount("path_pickcode", 1)
	assertCount("emby_path_cache", 1)
}

func TestBaselineCustomIndexesCreated(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "indexes.db")
	st, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	}()

	expected := []string{
		"idx_emby_shadow_episode_path",
		"idx_hexpool_pub_enabled_updated",
		"idx_media_segments_status_updated",
		"idx_emby_user_accounts_name_nocase",
		"idx_emby_playback_sessions_sess_ended",
		"idx_upload_records_task_path_created",
		"idx_path_pickcode_updated",
		"idx_emby_path_cache_updated",
	}
	for _, name := range expected {
		var found string
		if err := st.DB.Raw("SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?", name).Scan(&found).Error; err != nil {
			t.Fatalf("query index %s failed: %v", name, err)
		}
		if found != name {
			t.Fatalf("expected index %s to exist, got %q", name, found)
		}
	}
}

func TestOrganizerRecordStoreMetaTableCache(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "org-meta.db")
	db, err := openDB(Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("openDB failed: %v", err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() {
		if sqlDB != nil {
			_ = sqlDB.Close()
		}
	})

	// 先只迁移 OrganizerRecord（不含 OrganizerRecordMeta），确认不误缓存负结果
	if err := db.AutoMigrate(&OrganizerRecord{}); err != nil {
		t.Fatalf("migrate OrganizerRecord failed: %v", err)
	}
	orgStore := NewOrganizerRecordStore()
	if orgStore.hasMetaTable(db) {
		t.Fatal("expected hasMetaTable=false before OrganizerRecordMeta exists")
	}

	// 补建 OrganizerRecordMeta 后应检测到并写入正缓存
	if err := db.AutoMigrate(&OrganizerRecordMeta{}); err != nil {
		t.Fatalf("migrate OrganizerRecordMeta failed: %v", err)
	}
	if !orgStore.hasMetaTable(db) {
		t.Fatal("expected hasMetaTable=true after OrganizerRecordMeta migrated")
	}

	rec := &OrganizerRecord{
		TaskIndex:          0,
		OriginalPath:       "/a/b.mkv",
		Status:             "success",
		IdentityConfidence: "high",
		ReviewReason:       "exact_tmdb",
	}
	if err := orgStore.Create(db, rec); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	got, err := orgStore.Get(db, rec.ID)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if got.IdentityConfidence != "high" || got.ReviewReason != "exact_tmdb" {
		t.Fatalf("meta mismatch: got confidence=%q reason=%q", got.IdentityConfidence, got.ReviewReason)
	}

	// 验证不同 gorm.DB 句柄复用同一个 *sql.DB 仍命中缓存
	sessionDB := db.Session(&gorm.Session{})
	if !orgStore.hasMetaTable(sessionDB) {
		t.Fatal("expected cloned gorm session to hit cached metaTablePresent")
	}
}
