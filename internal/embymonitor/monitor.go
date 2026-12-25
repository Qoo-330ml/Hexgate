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
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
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

type sessionEnrichState struct {
	itemID   string
	attempts int
	done     bool
}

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
	enrichState    map[string]sessionEnrichState
	handledUsers   map[string]time.Time
	handledRisks   map[string]time.Time
	lastRiskPrune  time.Time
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
		enrichState:    make(map[string]sessionEnrichState),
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
	m.emitEvent(hexlog.New("info", playbackLogCategory, "playback.monitor_started").
		Narrative("Emby 播放会话监控已启动").
		Group("监控", hexlog.F("状态", "运行中")))
	for {
		m.process(ctx)
		interval := time.Duration(m.currentConfig().CheckIntervalSeconds) * time.Second
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			m.emitEvent(hexlog.New("info", playbackLogCategory, "playback.monitor_stopped").
				Narrative("Emby 播放会话监控已停止").
				Group("监控", hexlog.F("状态", "已停止")))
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
			delete(m.enrichState, id)
			ended = append(ended, state)
		}
	}
	m.mu.Unlock()
	for _, state := range ended {
		m.emitEvent(buildPlaybackEndEvent(state, time.Since(state.StartedAt).Truncate(time.Second)))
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
		// 外部 IP 归属地查询施加严格短超时，防止外网抖动卡死整个 Emby 10s 会话轮询与风控循环。
		lookupCtx, lookupCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		if info := m.location.Lookup(lookupCtx, ip); strings.TrimSpace(info.Formatted) != "" {
			location = info.Formatted
		}
		lookupCancel()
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
	threshold := m.riskThreshold(state.UserID, cfg)

	m.mu.Lock()
	m.activeSessions[session.ID] = state
	if m.enrichState == nil {
		m.enrichState = make(map[string]sessionEnrichState)
	}
	m.enrichState[session.ID] = sessionEnrichState{
		itemID:   state.ItemID,
		attempts: 1,
		done:     state.Source != "" && state.Driver != "",
	}
	shouldDisable, count := m.shouldDisableWithThresholdLocked(state, cfg, threshold)
	m.mu.Unlock()

	m.emitEvent(buildPlaybackStartEvent(state))
	if shouldDisable {
		m.handleConcurrentIPRisk(state, count, threshold, cfg)
	}
	m.emitPlaybackSession("start", state)
}

func (m *Monitor) updatePlaybackState(id string, session emby.Session) {
	position, runtime, percent := playbackProgress(session)
	media := mediaName(session.NowPlayingItem)
	source := mediaPath(session.NowPlayingItem)
	poster := m.posterURL(session.NowPlayingItem)
	itemID := session.NowPlayingItem.ID

	m.mu.Lock()
	state, ok := m.activeSessions[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	itemChanged := itemID != "" && itemID != state.ItemID
	if itemChanged {
		state.ItemID = itemID
		state.Driver = ""
	}
	state.Media = media
	if source != "" {
		state.Source = source
	}
	state.PosterURL = poster
	state.PositionTicks = position
	state.RunTimeTicks = runtime
	state.ProgressPercent = percent

	if m.enrichState == nil {
		m.enrichState = make(map[string]sessionEnrichState)
	}
	es := m.enrichState[id]
	if itemChanged || es.itemID != state.ItemID {
		es = sessionEnrichState{itemID: state.ItemID}
	}
	needEnrich := m.info != nil && !es.done && es.attempts < 3 && (state.Source == "" || state.Driver == "")
	if !needEnrich {
		m.activeSessions[id] = state
		m.enrichState[id] = es
		m.mu.Unlock()
		return
	}
	snapshot := state
	m.mu.Unlock()

	// Run external/DB playback info lookup outside m.mu to avoid blocking Status() and dashboard APIs.
	m.enrichPlaybackInfo(&snapshot)

	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.activeSessions[id]
	if !ok {
		return
	}
	cur.Media = media
	if snapshot.Source != "" {
		cur.Source = snapshot.Source
	} else if source != "" {
		cur.Source = source
	}
	if snapshot.Driver != "" {
		cur.Driver = snapshot.Driver
	} else if itemChanged {
		cur.Driver = ""
	}
	if itemChanged {
		cur.ItemID = itemID
	}
	cur.PosterURL = poster
	cur.PositionTicks = position
	cur.RunTimeTicks = runtime
	cur.ProgressPercent = percent
	m.activeSessions[id] = cur

	es.attempts++
	if cur.Source != "" && cur.Driver != "" {
		es.done = true
	}
	m.enrichState[id] = es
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
	return m.shouldDisableWithThresholdLocked(state, cfg, m.riskThresholdLocked(state.UserID, cfg))
}

func (m *Monitor) shouldDisableWithThresholdLocked(state SessionState, cfg gcfg.EmbyMonitorConfig, threshold int) (bool, int) {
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
	if count < threshold {
		return false, count
	}
	now := time.Now()
	if len(m.handledUsers) > 64 {
		for uid, ts := range m.handledUsers {
			if now.Sub(ts) >= 10*time.Minute {
				delete(m.handledUsers, uid)
			}
		}
	}
	if last, ok := m.handledUsers[state.UserID]; ok && now.Sub(last) < 10*time.Minute {
		return false, count
	}
	m.handledUsers[state.UserID] = now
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

func (m *Monitor) riskThreshold(userID string, cfg gcfg.EmbyMonitorConfig) int {
	m.mu.Lock()
	fn := m.threshold
	m.mu.Unlock()
	threshold := cfg.AlertThreshold
	if fn != nil {
		if custom := fn(userID); custom > 0 {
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
		ev := buildRiskAuditEvent(state, count, threshold)
		msg := ev.Message()
		m.emitEvent(ev)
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
	ev := buildStopTriggeredEvent(state, count, threshold)
	msg := ev.Message()
	m.emitEvent(ev)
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
		m.emitEvent(buildStopFailedEvent(state, err, result))
	} else {
		m.emitEvent(buildStopSuccessEvent(state))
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
		ev := buildStopTriggeredEvent(event.State, event.ActiveCount, event.Threshold)
		msg = ev.Message()
		m.emitEvent(ev)
	} else {
		m.writeCategoryLog("warn", banLogCategory, msg)
	}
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
		m.emitEvent(buildStopFailedEvent(event.State, err, result))
	} else {
		event.Result = "session_stopped"
		m.emitEvent(buildStopSuccessEvent(event.State))
	}
	m.emitRiskEvent(event)
}

func (m *Monitor) disableUserForEvent(event RiskEvent) {
	if m.emby == nil || event.State.UserID == "" {
		return
	}
	msg := event.Message
	if strings.TrimSpace(msg) == "" {
		ev := buildBanTriggeredEvent("error", event.State, event.ActiveCount)
		msg = ev.Message()
		m.emitEvent(ev)
	} else {
		m.writeCategoryLog("error", banLogCategory, msg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	event.Message = msg
	if err := m.emby.DisableUser(ctx, event.State.UserID); err != nil {
		event.Result = "disable_failed"
		event.Details = mergeDetails(event.Details, map[string]any{"error": err.Error()})
		m.emitEvent(buildBanFailedEvent(event.State, err))
		m.emitRiskEvent(event)
		return
	}
	event.Result = "user_disabled"
	m.emitEvent(buildBanSuccessEvent(event.State))
	m.emitRiskEvent(event)
}

func (m *Monitor) disableUser(state SessionState, count, threshold int) {
	if m.emby == nil || state.UserID == "" {
		return
	}
	m.mu.Lock()
	sessions := m.userSessionsLocked(state.UserID)
	m.mu.Unlock()
	ev := buildBanTriggeredEvent("warn", state, count)
	msg := ev.Message()
	m.emitEvent(ev)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.emby.DisableUser(ctx, state.UserID); err != nil {
		m.emitEvent(buildBanFailedEvent(state, err))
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
	banMsg := formatConcurrentBanSuccessLog(state, sessions, time.Now())
	m.emitEvent(hexlog.New("error", banLogCategory, "ban.block").
		Narrative("%s", banMsg).
		Group("风控",
			hexlog.F("用户", state.UserName),
			hexlog.Mono("IP", formatIPWithType(state.IP, state.IPType)),
			hexlog.F("设备", playbackDeviceLabel(state)),
			hexlog.F("位置", strings.ReplaceAll(state.Location, " | ", " / ")),
		).
		Data("banned", true))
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
	if len(m.handledRisks) > 64 || (len(m.handledRisks) > 0 && now.Sub(m.lastRiskPrune) > time.Minute) {
		for handledKey, handledAt := range m.handledRisks {
			if now.Sub(handledAt) > 30*time.Minute {
				delete(m.handledRisks, handledKey)
			}
		}
		m.lastRiskPrune = now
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
		count := m.sessionErr.count
		firstSeen := m.sessionErr.firstSeen
		msg = fmt.Sprintf("%s（连续 %d 次，首次 %s）", msg, count, firstSeen.Format("15:04:05"))
		m.sessionErr.loggedAt = now
		m.mu.Unlock()
		m.emitEvent(hexlog.New("warn", playbackLogCategory, "playback.session_fetch_failed").
			Narrative("%s", msg).
			Metric("连续失败", fmt.Sprintf("%d 次", count), "warn").
			Group("诊断",
				hexlog.Mono("首次出现", firstSeen.Format("15:04:05")),
				hexlog.Mono("错误详情", err.Error()),
			))
		return
	}
	m.sessionErr = sessionErrorState{key: msg, count: 1, loggedAt: now, firstSeen: now}
	m.mu.Unlock()

	m.emitEvent(hexlog.New("warn", playbackLogCategory, "playback.session_fetch_failed").
		Narrative("%s", msg).
		Error(err))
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
		m.emitEvent(hexlog.New("info", playbackLogCategory, "playback.session_recovered").
			Narrative("Emby 播放会话拉取已恢复（此前连续失败 %d 次）", count).
			Metric("此前失败", fmt.Sprintf("%d 次", count), "good").
			Group("诊断", hexlog.Mono("首次故障", firstSeen.Format("15:04:05"))))
	}
}

func (m *Monitor) writeLog(level, message string) {
	m.writeCategoryLog(level, playbackLogCategory, message)
}

func (m *Monitor) writeCategoryLog(level, category, message string) {
	ev := hexlog.New(level, category, category+".event").Narrative("%s", message)
	if m.logSystem != nil {
		ev.Emit(logFuncSink{fn: m.logSystem})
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

type logFuncSink struct {
	fn LogFunc
}

func (s logFuncSink) LogSystem(level, category, message string, metadata ...any) {
	if s.fn != nil {
		s.fn(level, category, message, metadata...)
	}
}

func (m *Monitor) emitEvent(ev *hexlog.Event) {
	if ev == nil {
		return
	}
	if m.logSystem != nil {
		ev.Emit(logFuncSink{fn: m.logSystem})
	}
	if m.logger != nil {
		m.logger.Info(ev.Message())
	}
}

func buildPlaybackStartEvent(state SessionState) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	media := firstNonEmpty(state.Media, "未知媒体")
	progress := playbackProgressLabel(state)
	detailParts := make([]string, 0, 2)
	if progress != "" {
		detailParts = append(detailParts, "进度 "+progress)
	}
	if strings.TrimSpace(state.Driver) != "" {
		detailParts = append(detailParts, "经 "+strings.TrimSpace(state.Driver))
	}
	suffix := ""
	if len(detailParts) > 0 {
		suffix = "（" + strings.Join(detailParts, "，") + "）"
	}
	ev := hexlog.New("info", playbackLogCategory, "playback.start").
		Narrative("%s 开始播放《%s》%s", user, media, suffix).
		Metric("进度", progress).
		Group("播放",
			hexlog.F("媒体", media),
			hexlog.F("进度", progress),
			hexlog.Mono("来源", playbackLogSource(state)),
		).
		Group("会话",
			hexlog.F("Emby 用户", user),
			hexlog.F("115 账号", state.Driver),
			hexlog.F("设备", playbackDeviceLabel(state)),
		).
		Group("网络",
			hexlog.Mono("IP", formatIPWithType(state.IP, state.IPType)),
			hexlog.F("归属地", strings.ReplaceAll(state.Location, " | ", " / ")),
		)
	return ev
}

func buildPlaybackEndEvent(state SessionState, duration time.Duration) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	media := firstNonEmpty(state.Media, "未知媒体")
	progress := playbackProgressLabel(state)
	durText := hexlog.FormatDuration(duration)
	if durText == "" {
		durText = duration.String()
	}
	detailParts := make([]string, 0, 2)
	if durText != "" {
		detailParts = append(detailParts, "观看 "+durText)
	}
	if progress != "" {
		detailParts = append(detailParts, "停留在 "+progress)
	}
	suffix := ""
	if len(detailParts) > 0 {
		suffix = "（" + strings.Join(detailParts, "，") + "）"
	}
	return hexlog.New("info", playbackLogCategory, "playback.end").
		Narrative("%s 结束播放《%s》%s", user, media, suffix).
		DurationText(durText).
		Metric("进度", progress).
		Group("播放",
			hexlog.F("媒体", media),
			hexlog.F("进度", progress),
			hexlog.Mono("来源", playbackLogSource(state)),
		).
		Group("会话",
			hexlog.F("Emby 用户", user),
			hexlog.F("115 账号", state.Driver),
			hexlog.F("设备", playbackDeviceLabel(state)),
		)
}

func buildBanTriggeredEvent(level string, state SessionState, count int) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	return hexlog.New(level, banLogCategory, "ban.triggered").
		Narrative("用户「%s」触发多 IP 并发封禁规则（同时活跃 %d 个会话，IP %s）", user, count, formatIPWithType(state.IP, state.IPType)).
		Metric("并发会话", fmt.Sprintf("%d 个", count), "bad").
		Group("风控",
			hexlog.F("用户", user),
			hexlog.F("设备", playbackDeviceLabel(state)),
			hexlog.Mono("IP", formatIPWithType(state.IP, state.IPType)),
			hexlog.F("归属地", strings.ReplaceAll(state.Location, " | ", " / ")),
			hexlog.F("115 账号", state.Driver),
			hexlog.Mono("来源", playbackLogSource(state)),
		)
}

func buildRiskAuditEvent(state SessionState, count, threshold int) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	return hexlog.New("warn", banLogCategory, "risk.audit").
		Narrative("风控审计命中：用户「%s」多 IP 并发会话达到 %d/%d（已仅记录未拦截）", user, count, threshold).
		Metric("会话", fmt.Sprintf("%d/%d", count, threshold), "warn").
		Group("风控",
			hexlog.F("规则", "多 IP 并发"),
			hexlog.F("用户", user),
			hexlog.F("设备", playbackDeviceLabel(state)),
			hexlog.Mono("IP", formatIPWithType(state.IP, state.IPType)),
			hexlog.F("归属地", strings.ReplaceAll(state.Location, " | ", " / ")),
			hexlog.Mono("来源", playbackLogSource(state)),
		)
}

func buildStopTriggeredEvent(state SessionState, count, threshold int) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	return hexlog.New("warn", banLogCategory, "risk.stop_triggered").
		Narrative("用户「%s」多 IP 并发会话达到 %d/%d，正在强制停止当前播放会话", user, count, threshold).
		Metric("会话", fmt.Sprintf("%d/%d", count, threshold), "warn").
		Group("风控",
			hexlog.F("规则", "多 IP 并发"),
			hexlog.F("用户", user),
			hexlog.Mono("Session", state.SessionID),
			hexlog.Mono("IP", formatIPWithType(state.IP, state.IPType)),
			hexlog.F("设备", playbackDeviceLabel(state)),
			hexlog.Mono("来源", playbackLogSource(state)),
		)
}

func buildStopFailedEvent(state SessionState, err error, result emby.StopSessionResult) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	errText := "未确认停止"
	if err != nil {
		errText = err.Error()
	}
	if len(result.Attempts) > 0 {
		errText = errText + "；尝试=" + formatStopAttempts(result.Attempts)
	}
	return hexlog.New("error", banLogCategory, "risk.stop_failed").
		Narrative("强制停止用户「%s」的播放会话失败", user).
		Group("风控",
			hexlog.F("用户", user),
			hexlog.Mono("Session", state.SessionID),
			hexlog.Mono("来源", playbackLogSource(state)),
		).
		Group("诊断", hexlog.Mono("详情", errText))
}

func buildStopSuccessEvent(state SessionState) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	return hexlog.New("warn", banLogCategory, "risk.stop_ok").
		Narrative("已成功终止用户「%s」的异常播放会话", user).
		Group("风控",
			hexlog.F("用户", user),
			hexlog.Mono("Session", state.SessionID),
			hexlog.Mono("来源", playbackLogSource(state)),
		)
}

func buildBanFailedEvent(state SessionState, err error) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	return hexlog.New("error", banLogCategory, "ban.failed").
		Narrative("封禁 Emby 用户「%s」失败", user).
		Group("风控", hexlog.F("用户", user), hexlog.Mono("来源", playbackLogSource(state))).
		Error(err)
}

func buildBanSuccessEvent(state SessionState) *hexlog.Event {
	user := firstNonEmpty(state.UserName, state.UserID, "未知用户")
	return hexlog.New("error", banLogCategory, "ban.block").
		Narrative("已禁用 Emby 用户「%s」（IP %s）", user, formatIPWithType(state.IP, state.IPType)).
		Group("风控",
			hexlog.F("用户", user),
			hexlog.Mono("IP", formatIPWithType(state.IP, state.IPType)),
			hexlog.F("115 账号", state.Driver),
			hexlog.Mono("来源", playbackLogSource(state)),
		).
		Data("banned", true)
}

func formatPlaybackStartLog(state SessionState) string {
	return buildPlaybackStartEvent(state).Message()
}

func formatPlaybackEndLog(state SessionState, duration time.Duration) string {
	return buildPlaybackEndEvent(state, duration).Message()
}

func formatBanTriggeredLog(state SessionState, count int) string {
	return buildBanTriggeredEvent("warn", state, count).Message()
}

func formatRiskAuditLog(state SessionState, count, threshold int) string {
	return buildRiskAuditEvent(state, count, threshold).Message()
}

func formatStopTriggeredLog(state SessionState, count, threshold int) string {
	return buildStopTriggeredEvent(state, count, threshold).Message()
}

func formatStopFailedLog(state SessionState, err error, result emby.StopSessionResult) string {
	return buildStopFailedEvent(state, err, result).Message()
}

func formatStopSuccessLog(state SessionState) string {
	return buildStopSuccessEvent(state).Message()
}

func formatConcurrentStreamLog(state SessionState, count, limit int) string {
	return fmt.Sprintf("用户「%s」同时播放数超限（%d/%d，设备 %s，IP %s）",
		firstNonEmpty(state.UserName, state.UserID, "未知用户"), count, limit, playbackDeviceLabel(state), formatIPWithType(state.IP, state.IPType))
}

func formatClientControlLog(state SessionState, ruleName string) string {
	return fmt.Sprintf("用户「%s」命中客户端风控规则「%s」（设备 %s，IP %s）",
		firstNonEmpty(state.UserName, state.UserID, "未知用户"), ruleName, playbackDeviceLabel(state), formatIPWithType(state.IP, state.IPType))
}

func formatBanFailedLog(state SessionState, err error) string {
	return buildBanFailedEvent(state, err).Message()
}

func formatBanSuccessLog(state SessionState) string {
	return buildBanSuccessEvent(state).Message()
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
