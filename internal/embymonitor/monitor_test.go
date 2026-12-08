package embymonitor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"go.uber.org/zap"
)

func TestExtractIP(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "ipv4 with port", in: "203.0.113.8:8096", want: "203.0.113.8"},
		{name: "bracketed ipv6", in: "[2408:8440:7a80:1df:d0db:53ff:fe1b:410e]:8096", want: "2408:8440:7a80:1df:d0db:53ff:fe1b:410e"},
		{name: "plain ipv6", in: "2408:8440:7a80:1df:d0db:53ff:fe1b:410e", want: "2408:8440:7a80:1df:d0db:53ff:fe1b:410e"},
		{name: "ipv6 with zone", in: "fe80::1%en0", want: "fe80::1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ExtractIP(tt.in); got != tt.want {
				t.Fatalf("ExtractIP(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNetworkKey(t *testing.T) {
	if got := NetworkKey("203.0.113.8", 64); got != "203.0.113.8" {
		t.Fatalf("ipv4 network = %q", got)
	}
	if got := NetworkKey("2408:8440:7a80:1df:d0db:53ff:fe1b:410e", 64); got != "2408:8440:7a80:1df::/64" {
		t.Fatalf("ipv6 /64 network = %q", got)
	}
}

func TestIsInternalIP(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{ip: "192.168.50.114", want: true},
		{ip: "10.0.0.2", want: true},
		{ip: "172.16.0.2", want: true},
		{ip: "127.0.0.1", want: true},
		{ip: "fe80::1", want: true},
		{ip: "64.181.235.38", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.ip, func(t *testing.T) {
			if got := isInternalIP(tt.ip); got != tt.want {
				t.Fatalf("isInternalIP(%q) = %v, want %v", tt.ip, got, tt.want)
			}
		})
	}
}

func TestMonitorLogsUsePlaybackCategory(t *testing.T) {
	var gotLevel, gotCategory, gotMessage string
	monitor := New(gcfgZero(), nil, nil, zap.NewNop().Sugar(), func(level, category, message string, metadata ...any) {
		gotLevel = level
		gotCategory = category
		gotMessage = message
	})

	monitor.writeLog("info", "Emby 播放会话监控已启动")

	if gotLevel != "info" {
		t.Fatalf("level = %q, want info", gotLevel)
	}
	if gotCategory != playbackLogCategory {
		t.Fatalf("category = %q, want %q", gotCategory, playbackLogCategory)
	}
	if gotMessage != "Emby 播放会话监控已启动" {
		t.Fatalf("message = %q", gotMessage)
	}
}

func TestMonitorBanLogsUseBanCategory(t *testing.T) {
	var gotCategory string
	monitor := New(gcfgZero(), nil, nil, zap.NewNop().Sugar(), func(level, category, message string, metadata ...any) {
		gotCategory = category
	})

	monitor.writeCategoryLog("error", banLogCategory, "Emby 用户已禁用")

	if gotCategory != banLogCategory {
		t.Fatalf("category = %q, want %q", gotCategory, banLogCategory)
	}
}

func TestMonitorThrottlesRepeatedSessionFetchErrors(t *testing.T) {
	var logs []string
	monitor := New(gcfgZero(), nil, nil, zap.NewNop().Sugar(), func(level, category, message string, metadata ...any) {
		logs = append(logs, level+"|"+category+"|"+message)
	})

	err := errors.New("EOF")
	monitor.handleSessionFetchError(err)
	monitor.handleSessionFetchError(err)
	monitor.handleSessionFetchError(err)

	if len(logs) != 1 {
		t.Fatalf("logs = %d, want 1", len(logs))
	}
	if !strings.Contains(logs[0], "获取 Emby 播放会话失败: EOF") {
		t.Fatalf("first log = %q", logs[0])
	}

	monitor.handleSessionFetchRecovered()
	if len(logs) != 2 {
		t.Fatalf("logs after recover = %d, want 2", len(logs))
	}
	if !strings.Contains(logs[1], "此前连续失败 3 次") {
		t.Fatalf("recover log = %q", logs[1])
	}
}

func TestMonitorStatusSortsSessionsByStartedAt(t *testing.T) {
	monitor := New(gcfgZero(), nil, nil, zap.NewNop().Sugar(), nil)
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	monitor.activeSessions = map[string]SessionState{
		"later": {
			SessionID: "later",
			StartedAt: base.Add(2 * time.Minute),
		},
		"same-b": {
			SessionID: "same-b",
			StartedAt: base.Add(time.Minute),
		},
		"same-a": {
			SessionID: "same-a",
			StartedAt: base.Add(time.Minute),
		},
		"first": {
			SessionID: "first",
			StartedAt: base,
		},
	}

	sessions := monitor.Status()
	got := []string{}
	for _, session := range sessions {
		got = append(got, session.SessionID)
	}
	want := []string{"first", "same-a", "same-b", "later"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Status order = %v, want %v", got, want)
		}
	}
}

func TestMonitorUsesCustomIPThreshold(t *testing.T) {
	monitor := New(gcfg.EmbyMonitorConfig{AlertThreshold: 2}, nil, nil, zap.NewNop().Sugar(), nil)
	monitor.activeSessions = map[string]SessionState{
		"a": {SessionID: "a", UserID: "user-1", UserName: "test", Network: "203.0.113.1"},
		"b": {SessionID: "b", UserID: "user-1", UserName: "test", Network: "203.0.113.2"},
	}
	monitor.SetIPThresholdFunc(func(userID string) int {
		if userID == "user-1" {
			return 3
		}
		return 0
	})

	disabled, count := monitor.shouldDisableLocked(SessionState{UserID: "user-1", UserName: "test", Network: "203.0.113.2"}, monitor.currentConfig())

	if disabled {
		t.Fatalf("disabled = true, want false")
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}
}

func TestMonitorUsesDefaultIPThresholdWhenNoCustomThreshold(t *testing.T) {
	monitor := New(gcfg.EmbyMonitorConfig{AlertThreshold: 2}, nil, nil, zap.NewNop().Sugar(), nil)
	monitor.activeSessions = map[string]SessionState{
		"a": {SessionID: "a", UserID: "user-1", UserName: "test", Network: "203.0.113.1"},
		"b": {SessionID: "b", UserID: "user-1", UserName: "test", Network: "203.0.113.2"},
	}

	disabled, count := monitor.shouldDisableLocked(SessionState{UserID: "user-1", UserName: "test", Network: "203.0.113.2"}, monitor.currentConfig())

	if !disabled {
		t.Fatalf("disabled = false, want true")
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}
}

func TestMonitorDoesNotDisableSameIPConcurrentPlayback(t *testing.T) {
	monitor := New(gcfg.EmbyMonitorConfig{AlertThreshold: 2}, nil, nil, zap.NewNop().Sugar(), nil)
	monitor.activeSessions = map[string]SessionState{
		"a": {SessionID: "a", UserID: "user-1", UserName: "test", Network: "203.0.113.1"},
		"b": {SessionID: "b", UserID: "user-1", UserName: "test", Network: "203.0.113.1"},
	}

	disabled, count := monitor.shouldDisableLocked(SessionState{UserID: "user-1", UserName: "test", Network: "203.0.113.1"}, monitor.currentConfig())

	if disabled || count != 1 {
		t.Fatalf("disabled = %v, count = %d; want false, 1", disabled, count)
	}
}

func TestMonitorAuditRiskActionEmitsRiskEvent(t *testing.T) {
	monitor := New(gcfg.EmbyMonitorConfig{RiskAction: "audit"}, nil, nil, zap.NewNop().Sugar(), nil)
	var event RiskEvent
	monitor.SetRiskEventHandler(func(e RiskEvent) {
		event = e
	})

	state := riskTestState()
	monitor.handleConcurrentIPRisk(state, 2, 2, monitor.currentConfig())

	if event.RuleType != riskRuleConcurrentIP {
		t.Fatalf("RuleType = %q, want %q", event.RuleType, riskRuleConcurrentIP)
	}
	if event.Action != riskActionAudit {
		t.Fatalf("Action = %q, want %q", event.Action, riskActionAudit)
	}
	if event.Result != "logged" {
		t.Fatalf("Result = %q, want logged", event.Result)
	}
	if event.State.SessionID != state.SessionID || event.ActiveCount != 2 || event.Threshold != 2 {
		t.Fatalf("unexpected event: %#v", event)
	}
}

func TestMonitorStopSessionRiskActionUsesStopFunc(t *testing.T) {
	monitor := New(gcfg.EmbyMonitorConfig{RiskAction: "stop_session"}, nil, nil, zap.NewNop().Sugar(), nil)
	var stoppedSessionID string
	monitor.SetStopSessionFunc(func(ctx context.Context, sessionID string) (emby.StopSessionResult, error) {
		stoppedSessionID = sessionID
		return emby.StopSessionResult{
			OK:             true,
			Verified:       true,
			SessionStopped: true,
			Attempts:       []emby.StopSessionAttempt{{Method: "Sessions/session-1/Playing/Stop", OK: true}},
		}, nil
	})
	var event RiskEvent
	monitor.SetRiskEventHandler(func(e RiskEvent) {
		event = e
	})

	state := riskTestState()
	monitor.handleConcurrentIPRisk(state, 2, 2, monitor.currentConfig())

	if stoppedSessionID != state.SessionID {
		t.Fatalf("stopped session = %q, want %q", stoppedSessionID, state.SessionID)
	}
	if event.Action != riskActionStop || event.Result != "session_stopped" {
		t.Fatalf("unexpected event action/result: %#v", event)
	}
	if event.Details["verified"] != true {
		t.Fatalf("verified detail = %#v, want true", event.Details["verified"])
	}
}

func TestMonitorStopSessionRiskActionRecordsFailure(t *testing.T) {
	monitor := New(gcfg.EmbyMonitorConfig{RiskAction: "stop_session"}, nil, nil, zap.NewNop().Sugar(), nil)
	monitor.SetStopSessionFunc(func(ctx context.Context, sessionID string) (emby.StopSessionResult, error) {
		return emby.StopSessionResult{
			OK:       true,
			Verified: true,
			Attempts: []emby.StopSessionAttempt{{Method: "Sessions/session-1/Playing/Stop", OK: true}},
		}, nil
	})
	var event RiskEvent
	monitor.SetRiskEventHandler(func(e RiskEvent) {
		event = e
	})

	monitor.handleConcurrentIPRisk(riskTestState(), 2, 2, monitor.currentConfig())

	if event.Result != "stop_failed" {
		t.Fatalf("Result = %q, want stop_failed", event.Result)
	}
}

func TestMonitorConcurrentStreamStopsExcessSession(t *testing.T) {
	monitor := New(gcfg.EmbyMonitorConfig{
		ConcurrentStream: gcfg.ConcurrentStreamControlConfig{
			Enabled:    true,
			MaxStreams: 1,
			RiskAction: "stop_session",
		},
	}, nil, nil, zap.NewNop().Sugar(), nil)
	base := time.Date(2026, 6, 26, 10, 0, 0, 0, time.UTC)
	monitor.activeSessions = map[string]SessionState{
		"old": {SessionID: "old", UserID: "user-1", UserName: "test", StartedAt: base, Media: "A"},
		"new": {SessionID: "new", UserID: "user-1", UserName: "test", StartedAt: base.Add(time.Minute), Media: "B"},
	}
	var stopped []string
	monitor.SetStopSessionFunc(func(ctx context.Context, sessionID string) (emby.StopSessionResult, error) {
		stopped = append(stopped, sessionID)
		return emby.StopSessionResult{OK: true, Verified: true, SessionStopped: true}, nil
	})
	var event RiskEvent
	monitor.SetRiskEventHandler(func(e RiskEvent) {
		event = e
	})

	monitor.evaluateSessionRisks()

	if len(stopped) != 1 || stopped[0] != "new" {
		t.Fatalf("stopped = %v, want [new]", stopped)
	}
	if event.RuleType != "concurrent_stream" || event.Result != "session_stopped" {
		t.Fatalf("unexpected event: %#v", event)
	}
}

func TestMonitorClientControlAuditsMatchingClientOncePerCooldown(t *testing.T) {
	monitor := New(gcfg.EmbyMonitorConfig{
		ClientControl: gcfg.ClientControlConfig{
			Enabled:         true,
			RiskAction:      "audit",
			CooldownSeconds: 300,
			Rules: []gcfg.ClientControlRule{{
				Name:    "Infuse",
				Enabled: true,
				Match:   []string{"infuse"},
			}},
		},
	}, nil, nil, zap.NewNop().Sugar(), nil)
	monitor.activeSessions = map[string]SessionState{
		"s1": {SessionID: "s1", UserID: "user-1", UserName: "test", Client: "Infuse", Device: "Apple TV"},
	}
	var events []RiskEvent
	monitor.SetRiskEventHandler(func(e RiskEvent) {
		events = append(events, e)
	})

	monitor.evaluateSessionRisks()
	monitor.evaluateSessionRisks()

	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	if events[0].RuleType != "client_control" || events[0].Action != riskActionAudit || events[0].Result != "logged" {
		t.Fatalf("unexpected event: %#v", events[0])
	}
}

func TestFormatPlaybackLogs(t *testing.T) {
	state := SessionState{
		UserName:        "test",
		Media:           "用武之地 (2025)",
		IP:              "64.181.235.38",
		IPType:          "IPv4",
		Location:        "中国湖北省武汉市 | 联通",
		Client:          "Oracle",
		Device:          "Mac",
		Source:          "video/show/用武之地 (2025)/用武之地.mkv",
		Driver:          "QAndroid",
		RunTimeTicks:    45 * 60 * 10000000,
		ProgressPercent: 40,
	}

	start := formatPlaybackStartLog(state)
	wantStart := "播放 (开始) | 资源=用武之地 (2025) | Emby用户=test | 进度=40% | 115账号=QAndroid | 设备=Oracle · Mac | IP=64.181.235.38 (IPv4) | 位置=中国湖北省武汉市 / 联通 | 来源=video/show/用武之地 (2025)/用武之地.mkv"
	if start != wantStart {
		t.Fatalf("start log = %q, want %q", start, wantStart)
	}

	end := formatPlaybackEndLog(state, 20*time.Second)
	wantEnd := "播放 (停止) | 资源=用武之地 (2025) | 来源=video/show/用武之地 (2025)/用武之地.mkv | Emby用户=test | 115账号=QAndroid | 进度=40% | 时长=20s"
	if end != wantEnd {
		t.Fatalf("end log = %q, want %q", end, wantEnd)
	}
}

func TestFormatBanLogs(t *testing.T) {
	state := SessionState{
		UserID:   "user-1",
		UserName: "test",
		Media:    "用武之地 (2025)",
		IP:       "64.181.235.38",
		IPType:   "IPv4",
		Location: "中国湖北省武汉市 | 联通",
		Client:   "Oracle",
		Device:   "Mac",
		Source:   "video/show/用武之地 (2025)/用武之地.mkv",
		Driver:   "QAndroid",
	}

	triggered := formatBanTriggeredLog(state, 2)
	wantTriggered := "封禁 (触发) | 来源=video/show/用武之地 (2025)/用武之地.mkv | 用户=test | 会话=2 | IP=64.181.235.38 (IPv4) | 驱动=QAndroid | 设备=Oracle · Mac | 位置=中国湖北省武汉市 / 联通"
	if triggered != wantTriggered {
		t.Fatalf("triggered log = %q, want %q", triggered, wantTriggered)
	}

	failed := formatBanFailedLog(state, errors.New("network failed"))
	wantFailed := "封禁 (失败) | 来源=video/show/用武之地 (2025)/用武之地.mkv | 用户=test | 错误=network failed"
	if failed != wantFailed {
		t.Fatalf("failed log = %q, want %q", failed, wantFailed)
	}

	success := formatBanSuccessLog(state)
	wantSuccess := "封禁 (成功) | 来源=video/show/用武之地 (2025)/用武之地.mkv | 用户=test | IP=64.181.235.38 (IPv4) | 驱动=QAndroid"
	if success != wantSuccess {
		t.Fatalf("success log = %q, want %q", success, wantSuccess)
	}
}

func TestFormatConcurrentBanSuccessLog(t *testing.T) {
	now := time.Date(2026, 6, 30, 22, 5, 0, 0, time.Local)
	sessions := []SessionState{
		{UserID: "user-1", UserName: "test", Media: "古灵精探 S01E21", IP: "120.235.134.219", IPType: "IPv4", Location: "广东惠州 · 移动", Client: "VidHub", Device: "iPad", StartedAt: now.Add(-33 * time.Minute)},
		{UserID: "user-1", UserName: "test", Media: "古灵精探 S01E22", IP: "113.67.1.2", IPType: "IPv4", Location: "广东广州 · 电信", Client: "Infuse", Device: "iPhone", StartedAt: now.Add(-18 * time.Minute)},
	}

	got := formatConcurrentBanSuccessLog(sessions[1], sessions, now)
	for _, want := range []string{
		"用户：test",
		"原因：同一账号在不同 IP、设备、地区同时播放，重叠 18 分钟",
		"资源：古灵精探 S01E21",
		"时间：21:32–22:05",
		"IP：120.235.134.219 (IPv4)",
		"归属地：广东惠州 · 移动",
		"重叠时段：21:47–22:05（18 分钟）",
		"差异：IP、设备、归属地、播放资源",
		"结果：封禁成功",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("log missing %q:\n%s", want, got)
		}
	}
}

func gcfgZero() gcfg.EmbyMonitorConfig {
	return gcfg.EmbyMonitorConfig{}
}

func riskTestState() SessionState {
	return SessionState{
		SessionID: "session-1",
		UserID:    "user-1",
		UserName:  "test",
		ItemID:    "item-1",
		IP:        "203.0.113.8",
		IPType:    "IPv4",
		Network:   "203.0.113.8",
		Location:  "测试位置",
		Client:    "Emby Web",
		Device:    "Chrome",
		Media:     "测试影片",
		Source:    "movies/test.mkv",
		Driver:    "115-A",
	}
}
