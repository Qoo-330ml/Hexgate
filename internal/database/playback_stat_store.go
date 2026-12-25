package database

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultPlaybackStatDedupeWindow = 15 * time.Minute
	playbackStatDedupeSweepEvery    = 64
	playbackStatLocalSweepThreshold = 256
)

// PlaybackStatEvent 描述一次来自任意采集源（Emby 播放监控、Webhook、302 直链）的播放开始事件。
type PlaybackStatEvent struct {
	At        time.Time
	Source    string // "emby_monitor" | "emby_webhook" | "redir302"
	SessionID string
	UserID    string
	ItemID    string
	MediaKey  string
	ClientIP  string
}

type PlaybackStatStore struct {
	dedupeWindow time.Duration

	mu        sync.Mutex
	localSeen map[string]time.Time
	dbOps     uint64
}

func NewPlaybackStatStore() *PlaybackStatStore {
	return &PlaybackStatStore{
		dedupeWindow: defaultPlaybackStatDedupeWindow,
		localSeen:    make(map[string]time.Time),
	}
}

func (s *PlaybackStatStore) window() time.Duration {
	if s != nil && s.dedupeWindow > 0 {
		return s.dedupeWindow
	}
	return defaultPlaybackStatDedupeWindow
}

// RecordPlayback 对播放事件执行「进程内快速防重 + 跨进程 SQLite 原子去重 + 日计数 +1」。
// 返回值 recorded 为 true 表示本次事件实际使对应日期的播放次数加 1。
func (s *PlaybackStatStore) RecordPlayback(db *gorm.DB, ev PlaybackStatEvent) (bool, error) {
	if db == nil {
		return false, nil
	}
	now := ev.At
	if now.IsZero() {
		now = time.Now()
	}
	window := s.window()
	keys := buildPlaybackStatDedupeKeys(ev)

	// 第一层：进程内快速拦截。只有当本事件携带的所有维度 key 都已在本进程窗口内记录过时才直接跳过，
	// 避免后续同进程的新维度（如 Webhook 补充了 userID）漏写入跨进程去重表。
	if len(keys) > 0 && s.allSeenLocally(keys, now) {
		return false, nil
	}

	expiresAt := now.Add(window)
	dateStr := now.In(time.Local).Format("2006-01-02")
	recorded := false

	err := db.Transaction(func(tx *gorm.DB) error {
		alreadyRecorded := false
		if len(keys) > 0 {
			var existing []string
			if err := tx.Model(&PlaybackStatDedupe{}).
				Where("dedupe_key IN ? AND expires_at > ?", keys, now).
				Pluck("dedupe_key", &existing).Error; err != nil {
				return err
			}
			alreadyRecorded = len(existing) > 0

			rows := make([]PlaybackStatDedupe, 0, len(keys))
			for _, k := range keys {
				rows = append(rows, PlaybackStatDedupe{
					DedupeKey: k,
					ExpiresAt: expiresAt,
				})
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "dedupe_key"}},
				DoUpdates: clause.Assignments(map[string]any{
					"expires_at": expiresAt,
				}),
			}).Create(&rows).Error; err != nil {
				return err
			}
		}

		if !alreadyRecorded {
			if err := tx.Exec(
				`INSERT INTO playback_daily_stats (date, count, updated_at)
				 VALUES (?, 1, ?)
				 ON CONFLICT(date) DO UPDATE SET count = count + 1, updated_at = excluded.updated_at`,
				dateStr, now,
			).Error; err != nil {
				return err
			}
			recorded = true
		}

		if s.shouldSweepDB() {
			_ = tx.Where("expires_at <= ?", now).Delete(&PlaybackStatDedupe{}).Error
		}
		return nil
	})
	if err != nil {
		return false, err
	}

	if len(keys) > 0 {
		s.rememberLocally(keys, expiresAt, now)
	}
	return recorded, nil
}

// ListRange 查询 [startDate, endDate] 闭区间内的每日播放次数，最多返回区间天数行。
func (s *PlaybackStatStore) ListRange(db *gorm.DB, startDate, endDate string) (map[string]int, error) {
	result := make(map[string]int)
	if db == nil {
		return result, nil
	}
	var rows []PlaybackDailyStat
	if err := db.Model(&PlaybackDailyStat{}).
		Select("date, count").
		Where("date >= ? AND date <= ?", startDate, endDate).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Date != "" && row.Count > 0 {
			result[row.Date] = row.Count
		}
	}
	return result, nil
}

func (s *PlaybackStatStore) allSeenLocally(keys []string, now time.Time) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		exp, ok := s.localSeen[k]
		if !ok || !exp.After(now) {
			return false
		}
	}
	return true
}

func (s *PlaybackStatStore) rememberLocally(keys []string, expiresAt, now time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.localSeen == nil {
		s.localSeen = make(map[string]time.Time)
	}
	for _, k := range keys {
		s.localSeen[k] = expiresAt
	}
	if len(s.localSeen) > playbackStatLocalSweepThreshold {
		for k, exp := range s.localSeen {
			if !exp.After(now) {
				delete(s.localSeen, k)
			}
		}
	}
}

func (s *PlaybackStatStore) shouldSweepDB() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	s.dbOps++
	should := s.dbOps%playbackStatDedupeSweepEvery == 0
	s.mu.Unlock()
	return should
}

func buildPlaybackStatDedupeKeys(ev PlaybackStatEvent) []string {
	sessionID := strings.TrimSpace(ev.SessionID)
	userID := strings.TrimSpace(ev.UserID)
	itemID := strings.TrimSpace(ev.ItemID)
	clientIP := normalizePlaybackStatIP(ev.ClientIP)
	mediaKey := normalizePlaybackStatMediaKey(ev.MediaKey)

	set := make(map[string]struct{}, 5)
	add := func(k string) {
		if k == "" {
			return
		}
		if len(k) > 256 {
			k = k[:256]
		}
		set[k] = struct{}{}
	}

	if sessionID != "" && itemID != "" {
		add("sess:" + sessionID + "|" + itemID)
	}
	if userID != "" && itemID != "" {
		add("uitem:" + userID + "|" + itemID)
	}
	if clientIP != "" && itemID != "" {
		add("ipitem:" + clientIP + "|" + itemID)
	}
	if clientIP != "" && mediaKey != "" {
		add("ipmedia:" + clientIP + "|" + mediaKey)
	}
	if userID != "" && mediaKey != "" && itemID == "" {
		add("umedia:" + userID + "|" + mediaKey)
	}

	if len(set) == 0 {
		switch {
		case sessionID != "":
			add("sess:" + sessionID)
		case itemID != "":
			add("item:" + itemID)
		case mediaKey != "":
			add("media:" + mediaKey)
		}
	}

	if len(set) == 0 {
		return nil
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func normalizePlaybackStatIP(raw string) string {
	ip := strings.ToLower(strings.TrimSpace(raw))
	ip = strings.TrimPrefix(ip, "::ffff:")
	return ip
}

func normalizePlaybackStatMediaKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, prefix := range []string{"来源=", "路径="} {
		s = strings.TrimPrefix(s, prefix)
	}
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "pickcode:") {
		code := strings.TrimSpace(lower[len("pickcode:"):])
		if code != "" {
			return "pickcode:" + code
		}
	}
	if strings.HasPrefix(lower, "pickcode=") {
		code := strings.TrimSpace(lower[len("pickcode="):])
		if code != "" {
			return "pickcode:" + code
		}
	}
	// storage:name\x00/path 格式提取路径段
	if idx := strings.IndexByte(s, '\x00'); idx >= 0 {
		s = strings.TrimSpace(s[idx+1:])
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.Contains(s, "/") {
		base := strings.TrimSpace(path.Base(strings.TrimRight(s, "/")))
		if base != "" && base != "." && base != "/" {
			return strings.ToLower(base)
		}
	}
	return strings.ToLower(strings.Trim(s, "/"))
}

// RecordPlaybackStat 在 Store 上记录一次播放事件（供 server 与 plugins 共用）。
func (s *Store) RecordPlaybackStat(ev PlaybackStatEvent) (bool, error) {
	if s == nil || s.DB == nil {
		return false, nil
	}
	ps := s.PlaybackStats
	if ps == nil {
		ps = NewPlaybackStatStore()
	}
	return ps.RecordPlayback(s.DB, ev)
}

// backfillPlaybackDailyStats 在 playback_daily_stats 为空时，幂等地从历史 emby_playback_sessions
// 与 system_logs 中一次性回填每日播放次数。对同一天取两表计数的较大值，避免历史双计或遗漏。
func backfillPlaybackDailyStats(db *gorm.DB) error {
	if db == nil || !db.Migrator().HasTable(&PlaybackDailyStat{}) {
		return nil
	}
	var probe int
	if err := db.Raw("SELECT 1 FROM playback_daily_stats LIMIT 1").Scan(&probe).Error; err != nil {
		return fmt.Errorf("probe playback_daily_stats failed: %w", err)
	}
	if probe == 1 {
		return nil
	}

	sessionCounts := make(map[string]int)
	if db.Migrator().HasTable(&EmbyPlaybackSession{}) {
		var rows []struct {
			StartedAt time.Time
		}
		if err := db.Model(&EmbyPlaybackSession{}).Select("started_at").Find(&rows).Error; err != nil {
			return fmt.Errorf("backfill playback_daily_stats from sessions failed: %w", err)
		}
		for _, row := range rows {
			if row.StartedAt.IsZero() {
				continue
			}
			dateStr := row.StartedAt.In(time.Local).Format("2006-01-02")
			sessionCounts[dateStr]++
		}
	}

	logCounts := make(map[string]int)
	if db.Migrator().HasTable(&SystemLog{}) {
		var rows []struct {
			CreatedAt time.Time
		}
		if err := db.Model(&SystemLog{}).
			Select("created_at").
			Where("category = ?", "playback").
			Where("message LIKE ? OR metadata LIKE ?", "播放 (开始)%", `%"action":"playback.start"%`).
			Find(&rows).Error; err != nil {
			return fmt.Errorf("backfill playback_daily_stats from logs failed: %w", err)
		}
		for _, row := range rows {
			if row.CreatedAt.IsZero() {
				continue
			}
			dateStr := row.CreatedAt.In(time.Local).Format("2006-01-02")
			logCounts[dateStr]++
		}
	}

	merged := make(map[string]int, len(sessionCounts)+len(logCounts))
	for d, c := range sessionCounts {
		merged[d] = c
	}
	for d, c := range logCounts {
		if c > merged[d] {
			merged[d] = c
		}
	}
	if len(merged) == 0 {
		return nil
	}

	now := time.Now()
	stats := make([]PlaybackDailyStat, 0, len(merged))
	for d, c := range merged {
		if c <= 0 {
			continue
		}
		stats = append(stats, PlaybackDailyStat{
			Date:      d,
			Count:     c,
			UpdatedAt: now,
		})
	}
	sort.Slice(stats, func(i, j int) bool { return stats[i].Date < stats[j].Date })
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&stats, 200).Error; err != nil {
		return fmt.Errorf("insert backfilled playback_daily_stats failed: %w", err)
	}
	return nil
}
