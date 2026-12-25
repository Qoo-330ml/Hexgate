package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func openPlaybackStatTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "playback-stat.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&PlaybackDailyStat{}, &PlaybackStatDedupe{}, &EmbyPlaybackSession{}, &SystemLog{}); err != nil {
		t.Fatalf("automigrate failed: %v", err)
	}
	return db
}

func TestPlaybackStatCrossProcessMultiSourceDedupe(t *testing.T) {
	db := openPlaybackStatTestDB(t)
	base := time.Date(2026, 12, 25, 20, 0, 0, 0, time.Local)
	dateKey := base.Format("2006-01-02")

	// 模拟 Caddy 进程和 Server 进程各自持有独立的 PlaybackStatStore（无共享内存）。
	caddyStore := NewPlaybackStatStore()
	serverStore := NewPlaybackStatStore()

	// 1. Caddy 302 先收到播放请求（带 clientIP + itemID + 路径）
	recorded, err := caddyStore.RecordPlayback(db, PlaybackStatEvent{
		At:       base,
		Source:   "redir302",
		ItemID:   "item-42",
		MediaKey: "/115/Movies/Interstellar (2014).mkv",
		ClientIP: "10.0.0.8",
	})
	if err != nil || !recorded {
		t.Fatalf("first 302 record = (%v, %v), want (true, nil)", recorded, err)
	}

	// 2. 1 秒后播放器分段 Range 再次触发 302（同进程内存直接拦截）
	recorded, err = caddyStore.RecordPlayback(db, PlaybackStatEvent{
		At:       base.Add(time.Second),
		Source:   "redir302",
		ItemID:   "item-42",
		MediaKey: "/115/Movies/Interstellar (2014).mkv",
		ClientIP: "10.0.0.8",
	})
	if err != nil || recorded {
		t.Fatalf("repeat 302 record = (%v, %v), want (false, nil)", recorded, err)
	}

	// 3. 2 秒后 Server 进程收到 Emby Webhook（带 userID + itemID + 不同挂载前缀的路径）
	recorded, err = serverStore.RecordPlayback(db, PlaybackStatEvent{
		At:       base.Add(2 * time.Second),
		Source:   "emby_webhook",
		UserID:   "user-1",
		ItemID:   "item-42",
		MediaKey: "/media/strm/Movies/Interstellar (2014).mkv",
		ClientIP: "10.0.0.8",
	})
	if err != nil || recorded {
		t.Fatalf("webhook cross-process dedupe = (%v, %v), want (false, nil)", recorded, err)
	}

	// 4. 5 秒后 Server 进程 Emby 播放监控轮询发现会话（即便 IP 为空，也能经 Webhook 补写的 uitem 命中去重）
	recorded, err = serverStore.RecordPlayback(db, PlaybackStatEvent{
		At:        base.Add(5 * time.Second),
		Source:    "emby_monitor",
		SessionID: "sess-1",
		UserID:    "user-1",
		ItemID:    "item-42",
		MediaKey:  "Interstellar (2014)",
	})
	if err != nil || recorded {
		t.Fatalf("monitor cross-source dedupe = (%v, %v), want (false, nil)", recorded, err)
	}

	// 5. 2 分钟后同一用户切到下一集（itemID 与文件名不同）-> 必须计 +1
	recorded, err = serverStore.RecordPlayback(db, PlaybackStatEvent{
		At:        base.Add(2 * time.Minute),
		Source:    "emby_monitor",
		SessionID: "sess-1",
		UserID:    "user-1",
		ItemID:    "item-43",
		MediaKey:  "/115/TV/Show.S01E02.mkv",
		ClientIP:  "10.0.0.8",
	})
	if err != nil || !recorded {
		t.Fatalf("next episode record = (%v, %v), want (true, nil)", recorded, err)
	}

	// 6. 超过 15 分钟窗口后重新播放 item-42 -> 必须计 +1
	recorded, err = caddyStore.RecordPlayback(db, PlaybackStatEvent{
		At:       base.Add(16 * time.Minute),
		Source:   "redir302",
		ItemID:   "item-42",
		MediaKey: "/115/Movies/Interstellar (2014).mkv",
		ClientIP: "10.0.0.8",
	})
	if err != nil || !recorded {
		t.Fatalf("replay after dedupe window = (%v, %v), want (true, nil)", recorded, err)
	}

	counts, err := serverStore.ListRange(db, dateKey, dateKey)
	if err != nil {
		t.Fatalf("ListRange failed: %v", err)
	}
	if got := counts[dateKey]; got != 3 {
		t.Fatalf("daily count = %d, want 3", got)
	}
}

func TestBackfillPlaybackDailyStatsMergesHistoryIdempotently(t *testing.T) {
	db := openPlaybackStatTestDB(t)
	day1 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.Local)
	day2 := time.Date(2026, 12, 21, 18, 0, 0, 0, time.Local)
	day1Key := day1.Format("2006-01-02")
	day2Key := day2.Format("2006-01-02")

	// day1: sessions 有 3 条，logs 有 2 条（1 条旧格式 + 1 条 hexlog 新格式），应取 max(3, 2) = 3
	for i := 0; i < 3; i++ {
		if err := db.Create(&EmbyPlaybackSession{
			SessionID: "s-" + string(rune('a'+i)),
			StartedAt: day1.Add(time.Duration(i) * time.Hour),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	logs := []SystemLog{
		{Level: "info", Category: "playback", Message: "播放 (开始) | 用户=alice", CreatedAt: day1},
		{Level: "info", Category: "playback", Message: "alice 开始播放《A》", Metadata: `{"schema":"hexgate.log.v1","action":"playback.start"}`, CreatedAt: day1.Add(time.Hour)},
		// 非 playback.start 的播放日志（如 playback.end、preheat）不应计入
		{Level: "info", Category: "playback", Message: "alice 结束播放《A》", Metadata: `{"schema":"hexgate.log.v1","action":"playback.end"}`, CreatedAt: day1.Add(2 * time.Hour)},
		{Level: "info", Category: "playback", Message: "已预热播放直链", Metadata: `{"schema":"hexgate.log.v1","action":"playback.preheat"}`, CreatedAt: day1.Add(3 * time.Hour)},
		// day2: 只有 2 条日志，无 session，应补回 2 条
		{Level: "info", Category: "playback", Message: "bob 开始播放《B》", Metadata: `{"schema":"hexgate.log.v1","action":"playback.start"}`, CreatedAt: day2},
		{Level: "info", Category: "playback", Message: "bob 开始播放《C》", Metadata: `{"schema":"hexgate.log.v1","action":"playback.start"}`, CreatedAt: day2.Add(time.Hour)},
	}
	if err := db.Create(&logs).Error; err != nil {
		t.Fatal(err)
	}

	if err := backfillPlaybackDailyStats(db); err != nil {
		t.Fatalf("first backfill failed: %v", err)
	}
	// 再次执行必须幂等，不重复叠加
	if err := backfillPlaybackDailyStats(db); err != nil {
		t.Fatalf("second backfill failed: %v", err)
	}

	counts, err := NewPlaybackStatStore().ListRange(db, day1Key, day2Key)
	if err != nil {
		t.Fatalf("ListRange failed: %v", err)
	}
	if counts[day1Key] != 3 || counts[day2Key] != 2 {
		t.Fatalf("backfilled counts = %+v, want {%s:3, %s:2}", counts, day1Key, day2Key)
	}
}
