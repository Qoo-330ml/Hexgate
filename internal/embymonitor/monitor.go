package embymonitor

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/iplocation"
)

type LogFunc func(level, category, message string, metadata ...any)

type PlaybackInfoFunc func(SessionState) PlaybackInfo
type BanFunc func(SessionState, int)
type IPThresholdFunc func(userID string) int
type RiskEventFunc func(RiskEvent)
type StopSessionFunc func(context.Context, string) (emby.StopSessionResult, error)
type PlaybackSessionFunc func(event string, state SessionState)

type PlaybackInfo struct {
	Source string
	Driver string
}

type RiskEvent struct {
	RuleType    string
	Action      string
	Result      string
	State       SessionState
	ActiveCount int
	Threshold   int
	Message     string
	Details     map[string]any
}

const (
	playbackLogCategory = "playback"
	banLogCategory      = "ban"

	riskRuleConcurrentIP = "multi_ip"
	riskActionAudit      = "audit"
	riskActionStop       = "stop_session"
	riskActionDisable    = "disable_user"
)

type Monitor struct {
	emby      *emby.Client
	location  *iplocation.Service
	cfg       gcfg.EmbyMonitorConfig
	logSystem LogFunc
	logger    *zap.SugaredLogger
	info      PlaybackInfoFunc
	ban       BanFunc
	threshold IPThresholdFunc
	risk      RiskEventFunc
	stop      StopSessionFunc
	playback  PlaybackSessionFunc

	mu             sync.Mutex
	activeSessions map[string]SessionState
	handledUsers   map[string]time.Time
	handledRisks   map[string]time.Time
	sessionErr     sessionErrorState
	cancel         context.CancelFunc
}

func (m *Monitor) SetBanHandler(fn BanFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ban = fn
}

func (m *Monitor) SetIPThresholdFunc(fn IPThresholdFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.threshold = fn
}

func (m *Monitor) SetRiskEventHandler(fn RiskEventFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.risk = fn
}

func (m *Monitor) SetStopSessionFunc(fn StopSessionFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stop = fn
}

func (m *Monitor) SetPlaybackSessionHandler(fn PlaybackSessionFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.playback = fn
}

type sessionErrorState struct {
	key       string
	count     int
	loggedAt  time.Time
	firstSeen time.Time
}

type SessionState struct {
	SessionID       string    `json:"session_id"`
	UserID          string    `json:"user_id"`
	UserName        string    `json:"user_name"`
	ItemID          string    `json:"item_id"`
	IP              string    `json:"ip"`
	IPType          string    `json:"ip_type"`
	Network         string    `json:"network"`
	Location        string    `json:"location"`
	Device          string    `json:"device"`
	Client          string    `json:"client"`
	Media           string    `json:"media"`
	Source          string    `json:"source"`
	Driver          string    `json:"driver"`
	PosterURL       string    `json:"poster_url"`
	PositionTicks   int64     `json:"position_ticks"`
	RunTimeTicks    int64     `json:"runtime_ticks"`
	ProgressPercent float64   `json:"progress_percent"`
	StartedAt       time.Time `json:"started_at"`
}

func New(cfg gcfg.EmbyMonitorConfig, embyClient *emby.Client, location *iplocation.Service, logger *zap.SugaredLogger, logSystem LogFunc, info ...PlaybackInfoFunc) *Monitor {
	var infoFunc PlaybackInfoFunc
	if len(info) > 0 {
		infoFunc = info[0]
	}
	return &Monitor{
		emby:      embyClient,
		location:  location,
		cfg:       normalizeConfig(cfg),
		logger:    logger,
		logSystem: logSystem,
		info:      infoFunc,
		stop: func(ctx context.Context, sessionID string) (emby.StopSessionResult, error) {
			if embyClient == nil {
				return emby.StopSessionResult{}, fmt.Errorf("Emby 未配置")
			}
			return embyClient.StopSession(ctx, sessionID)
		},
		activeSessions: make(map[string]SessionState),
		handledUsers:   make(map[string]time.Time),
		handledRisks:   make(map[string]time.Time),
	}
}

func normalizeConfig(cfg gcfg.EmbyMonitorConfig) gcfg.EmbyMonitorConfig {
	if cfg.CheckIntervalSeconds <= 0 {
		cfg.CheckIntervalSeconds = 10
	}
	if cfg.AlertThreshold <= 0 {
		cfg.AlertThreshold = 2
	}
	if cfg.IPv6PrefixLength <= 0 || cfg.IPv6PrefixLength > 128 {
		cfg.IPv6PrefixLength = 64
	}
	cfg.RiskAction = normalizeRiskAction(cfg.RiskAction)
	cfg.ConcurrentStream.RiskAction = normalizeRiskActionWithFallback(cfg.ConcurrentStream.RiskAction, riskActionStop)
	if cfg.ConcurrentStream.MaxStreams <= 0 {
		cfg.ConcurrentStream.MaxStreams = 1
	}
	if cfg.ConcurrentStream.CooldownSeconds <= 0 {
		cfg.ConcurrentStream.CooldownSeconds = 60
	}
	cfg.ClientControl.RiskAction = normalizeRiskActionWithFallback(cfg.ClientControl.RiskAction, riskActionAudit)
	if cfg.ClientControl.CooldownSeconds <= 0 {
		cfg.ClientControl.CooldownSeconds = 300
	}
	return cfg
}

func normalizeRiskAction(action string) string {
	return normalizeRiskActionWithFallback(action, riskActionDisable)
}

func normalizeRiskActionWithFallback(action, fallback string) string {
	switch strings.TrimSpace(action) {
	case riskActionAudit, riskActionStop, riskActionDisable:
		return strings.TrimSpace(action)
	default:
		return fallback
	}
}

func (m *Monitor) Start() {
	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.mu.Unlock()

	go m.loop(ctx)
}

func (m *Monitor) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.activeSessions = make(map[string]SessionState)
	m.handledUsers = make(map[string]time.Time)
	m.handledRisks = make(map[string]time.Time)
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Monitor) UpdateConfig(cfg gcfg.EmbyMonitorConfig) {
	m.mu.Lock()
	m.cfg = normalizeConfig(cfg)
	m.mu.Unlock()
}

func (m *Monitor) Status() []SessionState {
	m.mu.Lock()
	defer m.mu.Unlock()
	sessions := make([]SessionState, 0, len(m.activeSessions))
	for _, session := range m.activeSessions {
		sessions = append(sessions, session)
	}
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].StartedAt.Equal(sessions[j].StartedAt) {
			return sessions[i].SessionID < sessions[j].SessionID
		}
		return sessions[i].StartedAt.Before(sessions[j].StartedAt)
	})
	return sessions
}

func (m *Monitor) loop(ctx context.Context) {
	m.writeLog("info", "Emby 播放会话监控已启动")
	for {
		m.process(ctx)
		interval := time.Duration(m.currentConfig().CheckIntervalSeconds) * time.Second
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			m.writeLog("info", "Emby 播放会话监控已停止")
			return
		case <-timer.C:
		}
	}
}

func (m *Monitor) process(ctx context.Context) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	sessions, err := m.emby.Sessions(reqCtx)
	if err != nil {
		m.handleSessionFetchError(err)
		return
	}
	m.handleSessionFetchRecovered()

	current := make(map[string]emby.Session)
	for _, session := range sessions {
		if session.NowPlayingItem == nil || session.ID == "" {
			continue
		}
		current[session.ID] = session
	}

	m.mu.Lock()
	known := make(map[string]bool, len(m.activeSessions))
	for id := range m.activeSessions {
		known[id] = true
	}
	m.mu.Unlock()

	for id, session := range current {
		if !known[id] {
			m.recordStart(ctx, session)
			continue
		}
		m.updatePlaybackState(id, session)
	}

	m.mu.Lock()
	var ended []SessionState
	for id, state := range m.activeSessions {
		if _, ok := current[id]; !ok {
			delete(m.activeSessions, id)
			m.writeLogLocked("info", formatPlaybackEndLog(state, time.Since(state.StartedAt).Truncate(time.Second)))
			ended = append(ended, state)
		}
	}
	m.mu.Unlock()
	for _, state := range ended {
		m.emitPlaybackSession("end", state)
	}

	m.evaluateSessionRisks()
}

func (m *Monitor) recordStart(ctx context.Context, session emby.Session) {
	cfg := m.currentConfig()
	ip := ExtractIP(session.RemoteEndPoint)
	ipType := ipVersion(ip)
	network := NetworkKey(ip, cfg.IPv6PrefixLength)
	location := "未知位置"
	if isInternalIP(ip) {
		location = "内网地址"
	} else if m.location != nil && ip != "" {
		location = m.location.Lookup(ctx, ip).Formatted
	}
	state := SessionState{
		SessionID: session.ID,
		UserID:    session.UserID,
		UserName:  firstNonEmpty(session.UserName, session.UserID, "未知用户"),
		ItemID:    session.NowPlayingItem.ID,
		IP:        ip,
		IPType:    ipType,
		Network:   network,
		Location:  location,
		Device:    firstNonEmpty(session.DeviceName, "未知设备"),
		Client:    firstNonEmpty(session.Client, "未知客户端"),
		Media:     mediaName(session.NowPlayingItem),
		Source:    mediaPath(session.NowPlayingItem),
		PosterURL: m.posterURL(session.NowPlayingItem),
		StartedAt: time.Now(),
	}
	state.PositionTicks, state.RunTimeTicks, state.ProgressPercent = playbackProgress(session)
	m.enrichPlaybackInfo(&state)

	m.mu.Lock()
	m.activeSessions[session.ID] = state
	m.writeLogLocked("info", formatPlaybackStartLog(state))
	shouldDisable, count := m.shouldDisableLocked(state, cfg)
	threshold := m.riskThresholdLocked(state.UserID, cfg)
	m.mu.Unlock()

	if shouldDisable {
		m.handleConcurrentIPRisk(state, count, threshold, cfg)
	}
	m.emitPlaybackSession("start", state)
}

func (m *Monitor) updatePlaybackState(id string, session emby.Session) {
	position, runtime, percent := playbackProgress(session)
	m.mu.Lock()
	defer m.mu.Unlock()
	state, ok := m.activeSessions[id]
	if !ok {
		return
	}
	state.Media = mediaName(session.NowPlayingItem)
	if source := mediaPath(session.NowPlayingItem); source != "" {
		state.Source = source
	}
	state.PosterURL = m.posterURL(session.NowPlayingItem)
	state.PositionTicks = position
	state.RunTimeTicks = runtime
	state.ProgressPercent = percent
	m.enrichPlaybackInfo(&state)
	m.activeSessions[id] = state
}

func (m *Monitor) enrichPlaybackInfo(state *SessionState) {
	if m.info == nil || state == nil {
		return
	}
	info := m.info(*state)
	if strings.TrimSpace(info.Source) != "" {
		state.Source = strings.TrimSpace(info.Source)
	}
	if strings.TrimSpace(info.Driver) != "" {
		state.Driver = strings.TrimSpace(info.Driver)
	}
}

func (m *Monitor) evaluateSessionRisks() {
	cfg := m.currentConfig()
	if !cfg.ConcurrentStream.Enabled && !cfg.ClientControl.Enabled {
		return
	}
	m.mu.Lock()
	sessions := make([]SessionState, 0, len(m.activeSessions))
	for _, session := range m.activeSessions {
		sessions = append(sessions, session)
	}
	m.mu.Unlock()
	if cfg.ConcurrentStream.Enabled {
		m.evaluateConcurrentStreamRisk(sessions, cfg)
	}
	if cfg.ClientControl.Enabled {
		m.evaluateClientControlRisk(sessions, cfg)
	}
}

func (m *Monitor) evaluateConcurrentStreamRisk(sessions []SessionState, cfg gcfg.EmbyMonitorConfig) {
	maxStreams := cfg.ConcurrentStream.MaxStreams
	if maxStreams <= 0 {
		maxStreams = 1
	}
	byUser := map[string][]SessionState{}
	for _, session := range sessions {
		if session.UserID == "" || isWhitelisted(session.UserName, cfg.Whitelist) {
			continue
		}
		byUser[session.UserID] = append(byUser[session.UserID], session)
	}
	for _, userSessions := range byUser {
		if len(userSessions) <= maxStreams {
			continue
		}
		sort.Slice(userSessions, func(i, j int) bool {
			return userSessions[i].StartedAt.Before(userSessions[j].StartedAt)
		})
		for _, session := range userSessions[maxStreams:] {
			key := "concurrent:" + session.UserID + ":" + session.SessionID
			if m.riskRecentlyHandled(key, time.Duration(cfg.ConcurrentStream.CooldownSeconds)*time.Second) {
				continue
			}
			m.handleRiskAction(RiskEvent{
				RuleType:    "concurrent_stream",
				Action:      normalizeRiskActionWithFallback(cfg.ConcurrentStream.RiskAction, riskActionStop),
				State:       session,
				ActiveCount: len(userSessions),
				Threshold:   maxStreams,
				Message:     formatConcurrentStreamLog(session, len(userSessions), maxStreams),
			}, key, cfg.ConcurrentStream.CooldownSeconds)
		}
	}
}

func (m *Monitor) evaluateClientControlRisk(sessions []SessionState, cfg gcfg.EmbyMonitorConfig) {
	action := normalizeRiskActionWithFallback(cfg.ClientControl.RiskAction, riskActionAudit)
	for _, session := range sessions {
		if isWhitelisted(session.UserName, cfg.Whitelist) {
			continue
		}
		for _, rule := range cfg.ClientControl.Rules {
			if !rule.Enabled || !clientRuleMatches(session, rule.Match) {
				continue
			}
			key := "client:" + session.SessionID + ":" + strings.ToLower(strings.TrimSpace(rule.Name))
			if m.riskRecentlyHandled(key, time.Duration(cfg.ClientControl.CooldownSeconds)*time.Second) {
				continue
			}
			m.handleRiskAction(RiskEvent{
				RuleType:  "client_control",
				Action:    action,
				State:     session,
				Threshold: 1,
				Message:   formatClientControlLog(session, rule.Name),
				Details:   map[string]any{"rule": rule.Name, "match": rule.Match},
			}, key, cfg.ClientControl.CooldownSeconds)
			break
		}
	}
}

func clientRuleMatches(session SessionState, matches []string) bool {
	haystack := strings.ToLower(strings.Join([]string{session.Client, session.Device}, " "))
	for _, match := range matches {
		match = strings.ToLower(strings.TrimSpace(match))
		if match != "" && strings.Contains(haystack, match) {
			return true
		}
	}
	return false
}

func (m *Monitor) shouldDisableLocked(state SessionState, cfg gcfg.EmbyMonitorConfig) (bool, int) {
	if isWhitelisted(state.UserName, cfg.Whitelist) || state.UserID == "" || state.Network == "" {
		return false, 0
	}
	networks := map[string]bool{}
	for _, session := range m.activeSessions {
		if session.UserID == state.UserID && session.Network != "" {
			networks[session.Network] = true
		}
	}
	count := len(networks)
	threshold := m.riskThresholdLocked(state.UserID, cfg)
	if count < threshold {
		return false, count
	}
	if last, ok := m.handledUsers[state.UserID]; ok && time.Since(last) < 10*time.Minute {
		return false, count
	}
	m.handledUsers[state.UserID] = time.Now()
	return true, count
}

func (m *Monitor) riskThresholdLocked(userID string, cfg gcfg.EmbyMonitorConfig) int {
	threshold := cfg.AlertThreshold
	if m.threshold != nil {
		if custom := m.threshold(userID); custom > 0 {
			threshold = custom
		}
	}
	if threshold <= 0 {
		threshold = 2
	}
	return threshold
}

func (m *Monitor) handleConcurrentIPRisk(state SessionState, count, threshold int, cfg gcfg.EmbyMonitorConfig) {
	action := normalizeRiskAction(cfg.RiskAction)
	switch action {
	case riskActionAudit:
		msg := formatRiskAuditLog(state, count, threshold)
		m.writeCategoryLog("warn", banLogCategory, msg)
		m.emitRiskEvent(RiskEvent{
			RuleType:    riskRuleConcurrentIP,
			Action:      action,
			Result:      "logged",
			State:       state,
			ActiveCount: count,
			Threshold:   threshold,
			Message:     msg,
		})
	case riskActionStop:
		m.stopSessionForRisk(state, count, threshold)
	default:
		m.disableUser(state, count, threshold)
	}
}

func (m *Monitor) handleRiskAction(event RiskEvent, key string, cooldownSeconds int) {
	event.Action = normalizeRiskAction(event.Action)
	switch event.Action {
	case riskActionAudit:
		event.Result = "logged"
		m.writeCategoryLog("warn", banLogCategory, event.Message)
		m.emitRiskEvent(event)
	case riskActionStop:
		m.stopSessionForEvent(event)
	case riskActionDisable:
		m.disableUserForEvent(event)
	}
	m.markRiskHandled(key, time.Duration(cooldownSeconds)*time.Second)
}

func (m *Monitor) stopSessionForRisk(state SessionState, count, threshold int) {
	msg := formatStopTriggeredLog(state, count, threshold)
	m.writeCategoryLog("warn", banLogCategory, msg)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	m.mu.Lock()
	stop := m.stop
	m.mu.Unlock()
	var result emby.StopSessionResult
	var err error
	if stop == nil {
		err = fmt.Errorf("停止播放处理器未配置")
	} else {
		result, err = stop(ctx, state.SessionID)
	}
	eventResult := "session_stopped"
	details := map[string]any{"attempts": result.Attempts, "verified": result.Verified}
	if err != nil || !result.SessionStopped {
		eventResult = "stop_failed"
		if err != nil {
			details["error"] = err.Error()
		}
		m.writeCategoryLog("error", banLogCategory, formatStopFailedLog(state, err, result))
	} else {
		m.writeCategoryLog("warn", banLogCategory, formatStopSuccessLog(state))
	}
	m.emitRiskEvent(RiskEvent{
		RuleType:    riskRuleConcurrentIP,
		Action:      riskActionStop,
		Result:      eventResult,
		State:       state,
		ActiveCount: count,
		Threshold:   threshold,
		Message:     msg,
		Details:     details,
	})
}

func (m *Monitor) stopSessionForEvent(event RiskEvent) {
	msg := event.Message
	if strings.TrimSpace(msg) == "" {
		msg = formatStopTriggeredLog(event.State, event.ActiveCount, event.Threshold)
	}
	m.writeCategoryLog("warn", banLogCategory, msg)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	m.mu.Lock()
	stop := m.stop
	m.mu.Unlock()
	var result emby.StopSessionResult
	var err error
	if stop == nil {
		err = fmt.Errorf("停止播放处理器未配置")
	} else {
		result, err = stop(ctx, event.State.SessionID)
	}
	event.Message = msg
	event.Details = mergeDetails(event.Details, map[string]any{"attempts": result.Attempts, "verified": result.Verified})
	if err != nil || !result.SessionStopped {
		event.Result = "stop_failed"
		if err != nil {
			event.Details["error"] = err.Error()
		}
		m.writeCategoryLog("error", banLogCategory, formatStopFailedLog(event.State, err, result))
	} else {
		event.Result = "session_stopped"
		m.writeCategoryLog("warn", banLogCategory, formatStopSuccessLog(event.State))
	}
	m.emitRiskEvent(event)
}

func (m *Monitor) disableUserForEvent(event RiskEvent) {
	if m.emby == nil || event.State.UserID == "" {
		return
	}
	msg := event.Message
	if strings.TrimSpace(msg) == "" {
		msg = formatBanTriggeredLog(event.State, event.ActiveCount)
	}
	m.writeCategoryLog("error", banLogCategory, msg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	event.Message = msg
	if err := m.emby.DisableUser(ctx, event.State.UserID); err != nil {
		event.Result = "disable_failed"
		event.Details = mergeDetails(event.Details, map[string]any{"error": err.Error()})
		m.writeCategoryLog("error", banLogCategory, formatBanFailedLog(event.State, err))
		m.emitRiskEvent(event)
		return
	}
	event.Result = "user_disabled"
	m.writeCategoryLog("error", banLogCategory, formatBanSuccessLog(event.State))
	m.emitRiskEvent(event)
}

func (m *Monitor) disableUser(state SessionState, count, threshold int) {
	if m.emby == nil || state.UserID == "" {
		return
	}
	m.mu.Lock()
	sessions := m.userSessionsLocked(state.UserID)
	m.mu.Unlock()
	msg := formatBanTriggeredLog(state, count)
	m.writeCategoryLog("warn", banLogCategory, msg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.emby.DisableUser(ctx, state.UserID); err != nil {
		m.writeCategoryLog("error", banLogCategory, formatBanFailedLog(state, err))
		m.emitRiskEvent(RiskEvent{
			RuleType:    riskRuleConcurrentIP,
			Action:      riskActionDisable,
			Result:      "disable_failed",
			State:       state,
			ActiveCount: count,
			Threshold:   threshold,
			Message:     msg,
			Details:     map[string]any{"error": err.Error()},
		})
		return
	}
	m.writeCategoryLog("error", banLogCategory, formatConcurrentBanSuccessLog(state, sessions, time.Now()))
	m.emitRiskEvent(RiskEvent{
		RuleType:    riskRuleConcurrentIP,
		Action:      riskActionDisable,
		Result:      "user_disabled",
		State:       state,
		ActiveCount: count,
		Threshold:   threshold,
		Message:     msg,
	})
	m.mu.Lock()
	ban := m.ban
	m.mu.Unlock()
	if ban != nil {
		ban(state, count)
	}
}

func (m *Monitor) userSessionsLocked(userID string) []SessionState {
	sessions := make([]SessionState, 0)
	for _, session := range m.activeSessions {
		if session.UserID == userID {
			sessions = append(sessions, session)
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].StartedAt.Before(sessions[j].StartedAt) })
	return sessions
}

func (m *Monitor) emitRiskEvent(event RiskEvent) {
	m.mu.Lock()
	risk := m.risk
	m.mu.Unlock()
	if risk != nil {
		risk(event)
	}
}

func (m *Monitor) emitPlaybackSession(event string, state SessionState) {
	m.mu.Lock()
	playback := m.playback
	m.mu.Unlock()
	if playback != nil {
		playback(event, state)
	}
}

func (m *Monitor) riskRecentlyHandled(key string, cooldown time.Duration) bool {
	if key == "" {
		return false
	}
	if cooldown <= 0 {
		cooldown = time.Minute
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for handledKey, handledAt := range m.handledRisks {
		if now.Sub(handledAt) > 30*time.Minute {
			delete(m.handledRisks, handledKey)
		}
	}
	if handledAt, ok := m.handledRisks[key]; ok && now.Sub(handledAt) < cooldown {
		return true
	}
	return false
}

func (m *Monitor) markRiskHandled(key string, cooldown time.Duration) {
	if key == "" || cooldown <= 0 {
		return
	}
	m.mu.Lock()
	m.handledRisks[key] = time.Now()
	m.mu.Unlock()
}

func mergeDetails(base, extra map[string]any) map[string]any {
	if base == nil {
		base = map[string]any{}
	}
	for key, value := range extra {
		base[key] = value
	}
	return base
}

func (m *Monitor) currentConfig() gcfg.EmbyMonitorConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

func (m *Monitor) handleSessionFetchError(err error) {
	msg := fmt.Sprintf("获取 Emby 播放会话失败: %v", err)
	now := time.Now()

	m.mu.Lock()
	if m.sessionErr.key == msg {
		m.sessionErr.count++
		if now.Sub(m.sessionErr.loggedAt) < 10*time.Minute {
			m.mu.Unlock()
			if m.logger != nil {
				m.logger.Warnf("[playback] %s", msg)
			}
			return
		}
		msg = fmt.Sprintf("%s（连续 %d 次，首次: %s）", msg, m.sessionErr.count, m.sessionErr.firstSeen.Format("15:04:05"))
		m.sessionErr.loggedAt = now
		m.mu.Unlock()
		m.writeLog("warn", msg)
		return
	}
	m.sessionErr = sessionErrorState{key: msg, count: 1, loggedAt: now, firstSeen: now}
	m.mu.Unlock()

	m.writeLog("warn", msg)
}

func (m *Monitor) handleSessionFetchRecovered() {
	m.mu.Lock()
	if m.sessionErr.count == 0 {
		m.mu.Unlock()
		return
	}
	count := m.sessionErr.count
	firstSeen := m.sessionErr.firstSeen
	m.sessionErr = sessionErrorState{}
	m.mu.Unlock()

	if count > 1 {
		m.writeLog("info", fmt.Sprintf("Emby 播放会话获取已恢复（此前连续失败 %d 次，首次: %s）", count, firstSeen.Format("15:04:05")))
	}
}

func (m *Monitor) writeLog(level, message string) {
	m.writeCategoryLog(level, playbackLogCategory, message)
}

func (m *Monitor) writeCategoryLog(level, category, message string) {
	if m.logSystem != nil {
		m.logSystem(level, category, message)
	}
	if m.logger != nil {
		switch level {
		case "error":
			m.logger.Error(message)
		case "warn":
			m.logger.Warn(message)
		default:
			m.logger.Info(message)
		}
	}
}

func (m *Monitor) writeLogLocked(level, message string) {
	if m.logSystem != nil {
		m.logSystem(level, playbackLogCategory, message)
	}
	if m.logger != nil {
		switch level {
		case "error":
			m.logger.Error(message)
		case "warn":
			m.logger.Warn(message)
		default:
			m.logger.Info(message)
		}
	}
}

func formatPlaybackStartLog(state SessionState) string {
	return structuredLog("播放 (开始)",
		logField("资源", state.Media),
		logField("Emby用户", state.UserName),
		logField("进度", playbackProgressLabel(state)),
		logField("115账号", state.Driver),
		logField("设备", playbackDeviceLabel(state)),
		logField("IP", formatIPWithType(state.IP, state.IPType)),
		logField("位置", state.Location),
		logField("来源", playbackLogSource(state)),
	)
}

func formatPlaybackEndLog(state SessionState, duration time.Duration) string {
	return structuredLog("播放 (停止)",
		logField("资源", state.Media),
		logField("来源", playbackLogSource(state)),
		logField("Emby用户", state.UserName),
		logField("115账号", state.Driver),
		logField("进度", playbackProgressLabel(state)),
		logField("时长", duration.String()),
	)
}

func formatBanTriggeredLog(state SessionState, count int) string {
	return structuredLog("封禁 (触发)",
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("会话", fmt.Sprintf("%d", count)),
		logField("IP", formatIPWithType(state.IP, state.IPType)),
		logField("驱动", state.Driver),
		logField("设备", playbackDeviceLabel(state)),
		logField("位置", state.Location),
	)
}

func formatRiskAuditLog(state SessionState, count, threshold int) string {
	return structuredLog("风控 (审计)",
		logField("规则", "多 IP 并发"),
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("会话", fmt.Sprintf("%d/%d", count, threshold)),
		logField("IP", formatIPWithType(state.IP, state.IPType)),
		logField("设备", playbackDeviceLabel(state)),
		logField("位置", state.Location),
	)
}

func formatStopTriggeredLog(state SessionState, count, threshold int) string {
	return structuredLog("风控 (停止播放)",
		logField("规则", "多 IP 并发"),
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("会话", fmt.Sprintf("%d/%d", count, threshold)),
		logField("Session", state.SessionID),
		logField("IP", formatIPWithType(state.IP, state.IPType)),
		logField("设备", playbackDeviceLabel(state)),
	)
}

func formatStopFailedLog(state SessionState, err error, result emby.StopSessionResult) string {
	errText := "未确认停止"
	if err != nil {
		errText = err.Error()
	}
	if len(result.Attempts) > 0 {
		errText = errText + "；尝试=" + formatStopAttempts(result.Attempts)
	}
	return structuredLog("风控 (停止失败)",
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("Session", state.SessionID),
		logField("错误", errText),
	)
}

func formatStopSuccessLog(state SessionState) string {
	return structuredLog("风控 (停止成功)",
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("Session", state.SessionID),
	)
}

func formatConcurrentStreamLog(state SessionState, count, limit int) string {
	return structuredLog("风控 (同播超限)",
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("会话", fmt.Sprintf("%d/%d", count, limit)),
		logField("Session", state.SessionID),
		logField("设备", playbackDeviceLabel(state)),
		logField("IP", formatIPWithType(state.IP, state.IPType)),
	)
}

func formatClientControlLog(state SessionState, ruleName string) string {
	return structuredLog("风控 (客户端命中)",
		logField("规则", ruleName),
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("Session", state.SessionID),
		logField("设备", playbackDeviceLabel(state)),
		logField("IP", formatIPWithType(state.IP, state.IPType)),
	)
}

func formatBanFailedLog(state SessionState, err error) string {
	return structuredLog("封禁 (失败)",
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("错误", fmt.Sprint(err)),
	)
}

func formatBanSuccessLog(state SessionState) string {
	return structuredLog("封禁 (成功)",
		logField("来源", playbackLogSource(state)),
		logField("用户", state.UserName),
		logField("IP", formatIPWithType(state.IP, state.IPType)),
		logField("驱动", state.Driver),
	)
}

func formatConcurrentBanSuccessLog(state SessionState, sessions []SessionState, now time.Time) string {
	if len(sessions) < 2 {
		return formatBanSuccessLog(state)
	}
	overlapStart := sessions[0].StartedAt
	for _, session := range sessions[1:] {
		if session.StartedAt.After(overlapStart) {
			overlapStart = session.StartedAt
		}
	}
	overlap := now.Sub(overlapStart).Truncate(time.Minute)
	if overlap < 0 {
		overlap = 0
	}
	differences := sessionDifferences(sessions)
	reasonDifferences := strings.TrimSuffix(strings.ReplaceAll(differences, "归属地", "地区"), "、播放资源")
	lines := []string{
		"用户：" + state.UserName,
		fmt.Sprintf("原因：同一账号在不同 %s同时播放，重叠 %s", reasonDifferences, durationMinutes(overlap)),
	}
	for i, session := range sessions {
		lines = append(lines, "", fmt.Sprintf("播放 %d", i+1),
			"资源："+session.Media,
			fmt.Sprintf("时间：%s–%s", session.StartedAt.Format("15:04"), now.Format("15:04")),
			"IP："+formatIPWithType(session.IP, session.IPType),
			"归属地："+session.Location,
			"设备："+playbackDeviceLabel(session),
		)
	}
	lines = append(lines, "", "判定依据",
		fmt.Sprintf("重叠时段：%s–%s（%s）", overlapStart.Format("15:04"), now.Format("15:04"), durationMinutes(overlap)),
		"差异："+differences,
		"结果：封禁成功",
	)
	return strings.Join(lines, "\n")
}

func durationMinutes(duration time.Duration) string {
	return fmt.Sprintf("%d 分钟", int(duration.Minutes()))
}

func sessionDifferences(sessions []SessionState) string {
	fields := []struct {
		name  string
		value func(SessionState) string
	}{
		{"IP", func(s SessionState) string { return s.IP }},
		{"设备", playbackDeviceLabel},
		{"归属地", func(s SessionState) string { return s.Location }},
		{"播放资源", func(s SessionState) string { return s.Media }},
	}
	differences := make([]string, 0, len(fields))
	for _, field := range fields {
		first := field.value(sessions[0])
		for _, session := range sessions[1:] {
			if field.value(session) != first {
				differences = append(differences, field.name)
				break
			}
		}
	}
	return strings.Join(differences, "、")
}

func playbackLogSource(state SessionState) string {
	return firstNonEmpty(state.Source, state.Media)
}

func playbackDeviceLabel(state SessionState) string {
	client := strings.TrimSpace(state.Client)
	device := strings.TrimSpace(state.Device)
	if client != "" && device != "" && !strings.EqualFold(client, device) {
		return client + " · " + device
	}
	if client != "" {
		return client
	}
	return device
}

func formatStopAttempts(attempts []emby.StopSessionAttempt) string {
	parts := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		status := "failed"
		if attempt.OK {
			status = "ok"
		} else if attempt.Status != "" {
			status = attempt.Status
		} else if attempt.Error != "" {
			status = attempt.Error
		}
		parts = append(parts, attempt.Method+":"+status)
	}
	return strings.Join(parts, ",")
}

func playbackProgressLabel(state SessionState) string {
	if state.RunTimeTicks <= 0 && state.ProgressPercent <= 0 {
		return ""
	}
	percent := state.ProgressPercent
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	if percent == float64(int(percent)) {
		return fmt.Sprintf("%.0f%%", percent)
	}
	return fmt.Sprintf("%.1f%%", percent)
}

func structuredLog(action string, fields ...string) string {
	parts := []string{action}
	for _, field := range fields {
		if field != "" {
			parts = append(parts, field)
		}
	}
	return strings.Join(parts, " | ")
}

func logField(key, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	value = strings.ReplaceAll(value, "|", "/")
	return fmt.Sprintf("%s=%s", key, value)
}

func formatIPWithType(ip, ipType string) string {
	ip = strings.TrimSpace(ip)
	ipType = strings.TrimSpace(ipType)
	if ip == "" {
		return ""
	}
	if ipType == "" {
		return ip
	}
	return fmt.Sprintf("%s (%s)", ip, ipType)
}

func ExtractIP(remoteEndpoint string) string {
	remoteEndpoint = strings.TrimSpace(remoteEndpoint)
	if remoteEndpoint == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(remoteEndpoint); err == nil {
		return strings.Trim(host, "[]")
	}
	if strings.HasPrefix(remoteEndpoint, "[") {
		if end := strings.Index(remoteEndpoint, "]"); end > 0 {
			return remoteEndpoint[1:end]
		}
	}
	if parsed := net.ParseIP(remoteEndpoint); parsed != nil {
		return remoteEndpoint
	}
	if strings.Count(remoteEndpoint, ":") == 1 {
		host, _, ok := strings.Cut(remoteEndpoint, ":")
		if ok && net.ParseIP(host) != nil {
			return host
		}
	}
	withoutZone, _, _ := strings.Cut(remoteEndpoint, "%")
	if parsed := net.ParseIP(withoutZone); parsed != nil {
		return withoutZone
	}
	return remoteEndpoint
}

func NetworkKey(ip string, ipv6PrefixLength int) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	if addr.Is4() {
		return addr.String()
	}
	if ipv6PrefixLength <= 0 || ipv6PrefixLength > 128 {
		ipv6PrefixLength = 64
	}
	prefix, err := addr.Prefix(ipv6PrefixLength)
	if err != nil {
		return addr.String()
	}
	return prefix.Masked().String()
}

func isInternalIP(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast()
}

func ipVersion(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "未知"
	}
	if addr.Is4() {
		return "IPv4"
	}
	return "IPv6"
}

func mediaName(item *emby.SessionItem) string {
	if item == nil {
		return "未知内容"
	}
	if item.SeriesName != "" {
		return fmt.Sprintf("%s S%02dE%02d", item.SeriesName, item.ParentIndexNumber, item.IndexNumber)
	}
	if item.ProductionYear > 0 && item.Name != "" {
		return item.Name + " (" + strconv.Itoa(item.ProductionYear) + ")"
	}
	return firstNonEmpty(item.Name, "未知内容")
}

func mediaPath(item *emby.SessionItem) string {
	if item == nil {
		return ""
	}
	return strings.TrimSpace(item.Path)
}

func (m *Monitor) posterURL(item *emby.SessionItem) string {
	if item == nil || m.emby == nil {
		return ""
	}
	posterItemID := item.ID
	if strings.EqualFold(item.Type, "Episode") {
		posterItemID = firstNonEmpty(item.SeriesID, item.ParentThumbItemID, item.ParentID)
	} else if posterItemID == "" {
		posterItemID = firstNonEmpty(item.SeriesID, item.ParentThumbItemID, item.ParentID)
	}
	return m.emby.PrimaryImageURL(posterItemID)
}

func playbackProgress(session emby.Session) (int64, int64, float64) {
	position := session.PlayState.PositionTicks
	runtime := int64(0)
	if session.NowPlayingItem != nil {
		runtime = session.NowPlayingItem.RunTimeTicks
	}
	if position < 0 {
		position = 0
	}
	if runtime <= 0 {
		return position, runtime, 0
	}
	if position > runtime {
		position = runtime
	}
	percent := float64(position) / float64(runtime) * 100
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	return position, runtime, percent
}

func isWhitelisted(username string, whitelist []string) bool {
	username = strings.ToLower(strings.TrimSpace(username))
	for _, item := range whitelist {
		if strings.ToLower(strings.TrimSpace(item)) == username {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
