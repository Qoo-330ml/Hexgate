package server

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/embymonitor"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/httpx"
	"github.com/Qoo-330ml/Hexgate/internal/iplocation"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const banReasonConcurrentIP = "concurrent_ip"

func reloadEmbySessionMonitor() {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		logger.Warnf("加载配置失败，无法重载 Emby 播放监控: %v", err)
		return
	}
	if locationService == nil {
		locationService = iplocation.NewService(cfg.IPLocation, store)
	} else {
		locationService.SetStore(store)
		locationService.UpdateConfig(cfg.IPLocation)
	}

	enabled := cfg.EmbyMonitor.Enabled && embyConfigured(cfg)
	if !enabled {
		if embySessionMonitor != nil {
			embySessionMonitor.Stop()
			embySessionMonitor = nil
		}
		return
	}

	embyClient := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey)
	if embySessionMonitor == nil {
		embySessionMonitor = newEmbySessionMonitor(cfg, embyClient)
		embySessionMonitor.Start()
		return
	}
	embySessionMonitor.Stop()
	embySessionMonitor = newEmbySessionMonitor(cfg, embyClient)
	embySessionMonitor.Start()
}

func newEmbySessionMonitor(cfg *gcfg.Config, embyClient *emby.Client) *embymonitor.Monitor {
	monitor := embymonitor.New(cfg.EmbyMonitor, embyClient, locationService, logger, store.LogSystem, lookupEmbyPlaybackInfo)
	monitor.SetBanHandler(recordConcurrentIPBan)
	monitor.SetIPThresholdFunc(embyUserIPThreshold)
	monitor.SetRiskEventHandler(recordEmbyRiskEvent)
	monitor.SetPlaybackSessionHandler(recordEmbyPlaybackSession)
	return monitor
}

func embyUserIPThreshold(userID string) int {
	userID = strings.TrimSpace(userID)
	if userID == "" || store == nil || store.DB == nil || store.EmbyUserAccounts == nil {
		return 0
	}
	account, err := store.EmbyUserAccounts.GetByEmbyUserID(store.DB, userID)
	if err != nil || account == nil {
		return 0
	}
	return account.IPThreshold
}

func recordConcurrentIPBan(state embymonitor.SessionState, count int) {
	recordEmbyUserBanState(state.UserID, state.UserName, banReasonConcurrentIP, "多 IP 并发播放封禁")
	userLabel := firstNonEmpty(state.UserName, state.UserID)
	hexlog.New("info", "ban", "ban.concurrent_ip_recorded").
		Narrative("已记录用户「%s」的多 IP 并发播放封禁状态（同时活跃 %d 个会话，IP %s）", userLabel, count, firstNonEmpty(state.IP, "未知")).
		Metric("活跃会话", fmt.Sprintf("%d 个", count), "bad").
		Group("风控", hexlog.F("用户", userLabel), hexlog.Mono("IP", firstNonEmpty(state.IP, "未知")), hexlog.F("规则", "多 IP 并发播放")).
		Emit(store)
}

func recordEmbyUserBanState(userID, userName, reason, message string) {
	userID = strings.TrimSpace(userID)
	if userID == "" || store == nil || store.DB == nil {
		return
	}
	now := time.Now()
	state := database.EmbyUserBanState{
		EmbyUserID:   userID,
		EmbyUserName: strings.TrimSpace(userName),
		Reason:       reason,
		Active:       true,
		Message:      message,
		UpdatedAt:    now,
	}
	_ = store.DB.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "emby_user_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"emby_user_name": state.EmbyUserName,
			"reason":         state.Reason,
			"active":         true,
			"message":        state.Message,
			"updated_at":     now,
			"cleared_at":     nil,
		}),
	}).Create(&state).Error
}

func clearEmbyUserBanState(userID, reason string) {
	if store == nil || store.DB == nil {
		return
	}
	now := time.Now()
	q := store.DB.Model(&database.EmbyUserBanState{}).Where("emby_user_id = ? AND active = ?", userID, true)
	if strings.TrimSpace(reason) != "" {
		q = q.Where("reason = ?", reason)
	}
	_ = q.Updates(map[string]any{"active": false, "cleared_at": now, "updated_at": now}).Error
}

func recordEmbyRiskEvent(event embymonitor.RiskEvent) {
	if store == nil || store.DB == nil {
		return
	}
	details := ""
	if len(event.Details) > 0 {
		if b, err := json.Marshal(event.Details); err == nil {
			details = string(b)
		}
	}
	state := event.State
	if err := store.DB.Create(&database.EmbyRiskEvent{
		RuleType:     event.RuleType,
		Action:       event.Action,
		Result:       event.Result,
		EmbyUserID:   state.UserID,
		EmbyUserName: state.UserName,
		SessionID:    state.SessionID,
		ItemID:       state.ItemID,
		Media:        state.Media,
		Source:       state.Source,
		Driver:       state.Driver,
		IP:           state.IP,
		Network:      state.Network,
		Location:     state.Location,
		Client:       state.Client,
		Device:       state.Device,
		ActiveCount:  event.ActiveCount,
		Threshold:    event.Threshold,
		Message:      event.Message,
		Details:      details,
	}).Error; err != nil {
		logger.Warnf("记录 Emby 风控事件失败: %v", err)
	}
}

func recordServerPlaybackStat(ev database.PlaybackStatEvent) {
	if store == nil || store.DB == nil {
		return
	}
	recorded, err := store.RecordPlaybackStat(ev)
	if err != nil {
		if logger != nil {
			logger.Warnf("记录播放统计失败: %v", err)
		}
		return
	}
	if recorded {
		invalidateEmbyHeatmapCache()
	}
}

func recordEmbyPlaybackSession(event string, state embymonitor.SessionState) {
	if store == nil || store.DB == nil || strings.TrimSpace(state.SessionID) == "" {
		return
	}
	switch event {
	case "start":
		record := embyPlaybackSessionRecord(state)
		if err := store.DB.Create(&record).Error; err != nil {
			logger.Warnf("记录 Emby 播放会话失败: %v", err)
		}
		startedAt := state.StartedAt
		if startedAt.IsZero() {
			startedAt = time.Now()
		}
		recordServerPlaybackStat(database.PlaybackStatEvent{
			At:        startedAt,
			Source:    "emby_monitor",
			SessionID: state.SessionID,
			UserID:    state.UserID,
			ItemID:    state.ItemID,
			MediaKey:  firstNonEmpty(state.Source, state.Media),
			ClientIP:  state.IP,
		})
	case "end":
		endedAt := time.Now()
		duration := int64(0)
		if !state.StartedAt.IsZero() {
			duration = int64(endedAt.Sub(state.StartedAt).Seconds())
			if duration < 0 {
				duration = 0
			}
		}
		updates := map[string]any{
			"ended_at":              endedAt,
			"duration_seconds":      duration,
			"last_progress_percent": state.ProgressPercent,
			"source":                state.Source,
			"driver":                state.Driver,
			"media":                 state.Media,
		}
		tx := store.DB.Model(&database.EmbyPlaybackSession{}).
			Where("session_id = ? AND ended_at IS NULL", state.SessionID).
			Updates(updates)
		if tx.Error != nil {
			logger.Warnf("更新 Emby 播放会话失败: %v", tx.Error)
			return
		}
		if tx.RowsAffected == 0 {
			record := embyPlaybackSessionRecord(state)
			record.EndedAt = &endedAt
			record.DurationSeconds = duration
			if err := store.DB.Create(&record).Error; err != nil {
				logger.Warnf("补记 Emby 播放会话失败: %v", err)
			}
		}
	}
}

func embyPlaybackSessionRecord(state embymonitor.SessionState) database.EmbyPlaybackSession {
	return database.EmbyPlaybackSession{
		SessionID:           state.SessionID,
		EmbyUserID:          state.UserID,
		EmbyUserName:        state.UserName,
		ItemID:              state.ItemID,
		Media:               state.Media,
		Source:              state.Source,
		Driver:              state.Driver,
		IP:                  state.IP,
		Network:             state.Network,
		Location:            state.Location,
		Client:              state.Client,
		Device:              state.Device,
		StartedAt:           state.StartedAt,
		LastProgressPercent: state.ProgressPercent,
	}
}

func embyConfigured(cfg *gcfg.Config) bool {
	if cfg == nil {
		return false
	}
	return strings.TrimSpace(cfg.Emby.URL) != "" && strings.TrimSpace(cfg.Emby.APIKey) != ""
}

func getEmbyMonitorStatus(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	running := embySessionMonitor != nil && cfg.EmbyMonitor.Enabled && embyConfigured(cfg)
	sessions := []embymonitor.SessionState{}
	if embySessionMonitor != nil {
		sessions = embySessionMonitor.Status()
	}
	rewriteEmbyMonitorPosterURLs(cfg, sessions)
	c.JSON(http.StatusOK, gin.H{
		"enabled":         cfg.EmbyMonitor.Enabled,
		"running":         running,
		"emby_configured": embyConfigured(cfg),
		"sessions":        sessions,
	})
}

const embyHeatmapCacheTTL = 60 * time.Second

type embyHeatmapPoint struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

type embyHeatmapWeek struct {
	StartDate string `json:"start_date"`
	EndDate   string `json:"end_date"`
}

type embyHeatmapPayload struct {
	Points   []embyHeatmapPoint `json:"points"`
	Weeks    []embyHeatmapWeek  `json:"weeks"`
	Total    int                `json:"total"`
	MaxCount int                `json:"max_count"`
}

type embyHeatmapCacheEntry struct {
	db        *gorm.DB
	startUnix int64
	expiresAt time.Time
	payload   []byte
}

var (
	embyHeatmapCacheMu sync.RWMutex
	embyHeatmapCache   embyHeatmapCacheEntry
)

func invalidateEmbyHeatmapCache() {
	embyHeatmapCacheMu.Lock()
	embyHeatmapCache = embyHeatmapCacheEntry{}
	embyHeatmapCacheMu.Unlock()
}

func computeEmbyPlaybackHeatmapJSON(db *gorm.DB, now time.Time) ([]byte, error) {
	const (
		weeks     = 12
		totalDays = weeks * 7
	)
	currentWeekStart := now.AddDate(0, 0, -int(now.Weekday()+6)%7)
	currentWeekStart = time.Date(currentWeekStart.Year(), currentWeekStart.Month(), currentWeekStart.Day(), 0, 0, 0, 0, currentWeekStart.Location())
	start := currentWeekStart.AddDate(0, 0, -(weeks-1)*7)
	endDate := currentWeekStart.AddDate(0, 0, 6)

	startStr := start.Format("2006-01-02")
	endStr := endDate.Format("2006-01-02")

	statStore := database.NewPlaybackStatStore()
	dailyCounts, err := statStore.ListRange(db, startStr, endStr)
	if err != nil {
		return nil, err
	}

	items := make([]embyHeatmapPoint, totalDays)
	dayLabels := make([]string, totalDays)
	total := 0
	maxCount := 0
	for day := 0; day < totalDays; day++ {
		dateStr := start.AddDate(0, 0, day).Format("2006-01-02")
		dayLabels[day] = dateStr
		count := dailyCounts[dateStr]
		total += count
		if count > maxCount {
			maxCount = count
		}
		items[day] = embyHeatmapPoint{
			Date:  dateStr,
			Count: count,
		}
	}

	weekItems := make([]embyHeatmapWeek, weeks)
	for week := 0; week < weeks; week++ {
		weekItems[week] = embyHeatmapWeek{
			StartDate: dayLabels[week*7],
			EndDate:   dayLabels[week*7+6],
		}
	}

	return json.Marshal(embyHeatmapPayload{
		Points:   items,
		Weeks:    weekItems,
		Total:    total,
		MaxCount: maxCount,
	})
}

func getEmbyPlaybackHeatmap(c *gin.Context) {
	now := time.Now()
	currentWeekStart := now.AddDate(0, 0, -int(now.Weekday()+6)%7)
	currentWeekStart = time.Date(currentWeekStart.Year(), currentWeekStart.Month(), currentWeekStart.Day(), 0, 0, 0, 0, currentWeekStart.Location())
	startUnix := currentWeekStart.AddDate(0, 0, -(12-1)*7).Unix()
	refresh := c.Query("refresh") == "1" || strings.EqualFold(c.Query("refresh"), "true")

	if !refresh {
		embyHeatmapCacheMu.RLock()
		cached := embyHeatmapCache
		embyHeatmapCacheMu.RUnlock()
		if cached.db == store.DB && cached.startUnix == startUnix && now.Before(cached.expiresAt) && len(cached.payload) > 0 {
			c.Data(http.StatusOK, "application/json; charset=utf-8", cached.payload)
			return
		}
	}

	payload, err := computeEmbyPlaybackHeatmapJSON(store.DB, now)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	embyHeatmapCacheMu.Lock()
	embyHeatmapCache = embyHeatmapCacheEntry{
		db:        store.DB,
		startUnix: startUnix,
		expiresAt: now.Add(embyHeatmapCacheTTL),
		payload:   payload,
	}
	embyHeatmapCacheMu.Unlock()

	c.Data(http.StatusOK, "application/json; charset=utf-8", payload)
}

func listEmbyRiskEvents(c *gin.Context) {
	page, pageSize := monitorPagination(c)
	query := store.DB.Model(&database.EmbyRiskEvent{})
	if value := strings.TrimSpace(c.Query("user")); value != "" {
		like := "%" + value + "%"
		query = query.Where("emby_user_id LIKE ? OR emby_user_name LIKE ?", like, like)
	}
	if value := strings.TrimSpace(c.Query("rule_type")); value != "" && value != "all" {
		query = query.Where("rule_type = ?", value)
	}
	if value := strings.TrimSpace(c.Query("result")); value != "" && value != "all" {
		query = query.Where("result = ?", value)
	}
	if value := strings.TrimSpace(c.Query("action")); value != "" && value != "all" {
		query = query.Where("action = ?", value)
	}
	query = applyMonitorDateRange(query, "created_at", c.Query("from"), c.Query("to"))

	var total int64
	if err := query.Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var rows []database.EmbyRiskEvent
	if err := query.Order("created_at DESC").
		Limit(pageSize).
		Offset((page - 1) * pageSize).
		Find(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": rows, "total": total, "page": page, "page_size": pageSize})
}

func listEmbyPlaybackSessions(c *gin.Context) {
	page, pageSize := monitorPagination(c)
	query := store.DB.Model(&database.EmbyPlaybackSession{})
	if value := strings.TrimSpace(c.Query("user")); value != "" {
		like := "%" + value + "%"
		query = query.Where("emby_user_id LIKE ? OR emby_user_name LIKE ?", like, like)
	}
	if value := strings.TrimSpace(c.Query("media")); value != "" {
		query = query.Where("media LIKE ?", "%"+value+"%")
	}
	if value := strings.TrimSpace(c.Query("client")); value != "" {
		query = query.Where("client LIKE ? OR device LIKE ?", "%"+value+"%", "%"+value+"%")
	}
	if value := strings.TrimSpace(c.Query("ip")); value != "" {
		query = query.Where("ip LIKE ? OR network LIKE ?", "%"+value+"%", "%"+value+"%")
	}
	query = applyMonitorDateRange(query, "started_at", c.Query("from"), c.Query("to"))

	var total int64
	if err := query.Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var rows []database.EmbyPlaybackSession
	if err := query.Order("started_at DESC").
		Limit(pageSize).
		Offset((page - 1) * pageSize).
		Find(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": rows, "total": total, "page": page, "page_size": pageSize})
}

func listEmbyClientCandidates(c *gin.Context) {
	cfg, err := gcfg.LoadReadOnly(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	var ignored []database.EmbyClientCandidateIgnore
	if err := store.DB.Select("id").Find(&ignored).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ignoredIDs := map[string]struct{}{}
	for _, item := range ignored {
		ignoredIDs[item.ID] = struct{}{}
	}

	var sessions []database.EmbyPlaybackSession
	if err := store.DB.
		Select("client, device, started_at, media, emby_user_id").
		Where("client <> '' OR device <> ''").
		Order("started_at DESC").
		Limit(1000).
		Find(&sessions).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	type candidateAgg struct {
		Client      string
		Device      string
		Count       int64
		LastSeen    time.Time
		RecentMedia string
		Users       map[string]struct{}
	}
	byID := map[string]*candidateAgg{}
	for _, session := range sessions {
		client := strings.TrimSpace(session.Client)
		device := strings.TrimSpace(session.Device)
		if client == "" && device == "" {
			continue
		}
		if clientCandidateMatchesRules(client, device, cfg.EmbyMonitor.ClientControl.Rules) {
			continue
		}
		id := embyClientCandidateID(client, device)
		if _, ok := ignoredIDs[id]; ok {
			continue
		}
		item := byID[id]
		if item == nil {
			item = &candidateAgg{Client: client, Device: device, LastSeen: session.StartedAt, RecentMedia: session.Media, Users: map[string]struct{}{}}
			byID[id] = item
		}
		item.Count++
		if session.StartedAt.After(item.LastSeen) {
			item.LastSeen = session.StartedAt
			item.RecentMedia = session.Media
		}
		if strings.TrimSpace(session.EmbyUserID) != "" {
			item.Users[session.EmbyUserID] = struct{}{}
		}
	}

	rows := make([]gin.H, 0, len(byID))
	for id, item := range byID {
		rows = append(rows, gin.H{
			"id":           id,
			"client":       item.Client,
			"device":       item.Device,
			"count":        item.Count,
			"last_seen":    item.LastSeen,
			"user_count":   len(item.Users),
			"recent_media": item.RecentMedia,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		left, _ := rows[i]["last_seen"].(time.Time)
		right, _ := rows[j]["last_seen"].(time.Time)
		return left.After(right)
	})
	c.JSON(http.StatusOK, gin.H{"data": rows})
}

func ignoreEmbyClientCandidate(c *gin.Context) {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少候选词 ID"})
		return
	}
	var req struct {
		Client string `json:"client"`
		Device string `json:"device"`
	}
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
			return
		}
	}
	if err := store.DB.FirstOrCreate(&database.EmbyClientCandidateIgnore{
		ID:     id,
		Client: strings.TrimSpace(req.Client),
		Device: strings.TrimSpace(req.Device),
	}).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "候选词已忽略"})
}

func monitorPagination(c *gin.Context) (int, int) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize
}

func applyMonitorDateRange(query *gorm.DB, column, from, to string) *gorm.DB {
	if fromTime, ok := parseMonitorDate(from, false); ok {
		query = query.Where(column+" >= ?", fromTime)
	}
	if toTime, ok := parseMonitorDate(to, true); ok {
		query = query.Where(column+" < ?", toTime)
	}
	return query
}

func parseMonitorDate(value string, end bool) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	if t, err := time.ParseInLocation("2006-01-02", value, time.Local); err == nil {
		if end {
			t = t.AddDate(0, 0, 1)
		}
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func embyClientCandidateID(client, device string) string {
	sum := sha1.Sum([]byte(strings.ToLower(strings.TrimSpace(client)) + "\x00" + strings.ToLower(strings.TrimSpace(device))))
	return hex.EncodeToString(sum[:])
}

func clientCandidateMatchesRules(client, device string, rules []gcfg.ClientControlRule) bool {
	haystack := strings.ToLower(strings.Join([]string{client, device}, " "))
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		for _, match := range rule.Match {
			match = strings.ToLower(strings.TrimSpace(match))
			if match != "" && strings.Contains(haystack, match) {
				return true
			}
		}
	}
	return false
}

func rewriteEmbyMonitorPosterURLs(cfg *gcfg.Config, sessions []embymonitor.SessionState) {
	if cfg == nil || strings.TrimSpace(cfg.Emby.URL) == "" {
		return
	}
	embyBase, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.Emby.URL), "/"))
	if err != nil {
		return
	}
	for i := range sessions {
		itemID := embyPosterItemIDFromImageURL(embyBase, sessions[i].PosterURL)
		if itemID != "" {
			sessions[i].PosterURL = "/api/emby/monitor/poster/" + url.PathEscape(itemID)
		}
	}
}

func embyPosterItemIDFromImageURL(embyBase *url.URL, rawURL string) string {
	return embyImageItemIDFromImageURL(embyBase, rawURL)
}

func embyImageItemIDFromImageURL(embyBase *url.URL, rawURL string) string {
	posterURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || posterURL.Scheme == "" || posterURL.Host == "" {
		return ""
	}
	if embyBase == nil || !strings.EqualFold(posterURL.Scheme, embyBase.Scheme) || !strings.EqualFold(posterURL.Host, embyBase.Host) {
		return ""
	}
	parts := strings.Split(strings.Trim(posterURL.EscapedPath(), "/"), "/")
	for i := 0; i+2 < len(parts); i++ {
		if strings.EqualFold(parts[i], "Items") && strings.EqualFold(parts[i+2], "Images") {
			itemID, err := url.PathUnescape(parts[i+1])
			if err != nil {
				return ""
			}
			return strings.TrimSpace(itemID)
		}
	}
	return ""
}

func serveEmbyMonitorPoster(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !embyConfigured(cfg) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Emby 未配置"})
		return
	}
	itemID := strings.TrimSpace(c.Param("item_id"))
	if itemID == "" {
		c.Status(http.StatusNotFound)
		return
	}
	embyURL := strings.TrimRight(strings.TrimSpace(cfg.Emby.URL), "/") + "/Items/" + url.PathEscape(itemID) + "/Images/Primary"
	u, err := url.Parse(embyURL)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Emby 地址无效"})
		return
	}
	q := u.Query()
	q.Set("api_key", cfg.Emby.APIKey)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, u.String(), nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建 Emby 图片请求失败"})
		return
	}
	resp, err := httpx.Streaming().Do(req)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "获取 Emby 图片失败"})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.Status(resp.StatusCode)
		return
	}
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		c.Header("Content-Type", contentType)
	}
	c.Header("Cache-Control", "public, max-age=3600")
	c.Status(resp.StatusCode)
	_, _ = io.Copy(c.Writer, resp.Body)
}

func lookupEmbyPlaybackInfo(state embymonitor.SessionState) embymonitor.PlaybackInfo {
	info := embymonitor.PlaybackInfo{Source: strings.TrimSpace(state.Source)}
	if store == nil || store.DB == nil {
		return info
	}
	if state.ItemID != "" {
		if source, err := store.GetEmbyPath(state.ItemID); err == nil && strings.TrimSpace(source) != "" {
			info.Source = strings.TrimSpace(source)
		}
	}
	info.Driver = findRecentPlaybackDriver(info.Source, state.IP)
	return info
}

func findRecentPlaybackDriver(source, clientIP string) string {
	if store == nil || store.DB == nil {
		return ""
	}
	var logs []database.SystemLog
	tx := store.DB.
		Select("message").
		Where("category IN ?", []string{"playback", "playback_route"}).
		Where("message LIKE ? OR message LIKE ? OR message LIKE ?", "%115账号=%", "%存储账号=%", "%驱动=%").
		Where("created_at >= ?", time.Now().Add(-30*time.Minute)).
		Order("created_at DESC").
		Limit(80)
	if strings.TrimSpace(clientIP) != "" {
		tx = tx.Where("message LIKE ?", "%客户端="+strings.TrimSpace(clientIP)+"%")
	}
	if err := tx.Find(&logs).Error; err != nil {
		return ""
	}
	for _, log := range logs {
		fields := parseStructuredLogFields(log.Message)
		driver := strings.TrimSpace(firstNonEmpty(fields["115账号"], fields["存储账号"], fields["驱动"]))
		if driver == "" {
			continue
		}
		if playbackSourceMatches(source, firstNonEmpty(fields["来源"], fields["路径"])) {
			return driver
		}
	}
	return ""
}

func parseStructuredLogFields(message string) map[string]string {
	fields := map[string]string{}
	parts := strings.Split(message, " | ")
	for _, part := range parts[1:] {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key != "" {
			fields[key] = value
		}
	}
	return fields
}

func playbackSourceMatches(a, b string) bool {
	a = normalizePlaybackSource(a)
	b = normalizePlaybackSource(b)
	if a == "" || b == "" {
		return false
	}
	return a == b || strings.Contains(a, b) || strings.Contains(b, a)
}

func normalizePlaybackSource(source string) string {
	source = strings.TrimSpace(source)
	source = strings.TrimPrefix(source, "来源=")
	source = strings.TrimPrefix(source, "路径=")
	return strings.Trim(strings.TrimSpace(source), "/")
}
