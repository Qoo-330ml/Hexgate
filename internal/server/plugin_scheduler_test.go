package server

import (
	"context"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestCollectPluginScheduledInstancesAndExecution(t *testing.T) {
	hour8 := 8
	spec := vfsplugin.ScheduledActionSpec{
		ID:               "auto_signin",
		ActionID:         "checkin",
		Title:            "自动签到",
		DefaultCron:      "0 5 8 * * *",
		EnableExtraKey:   "auto_signin",
		ModeExtraKey:     "signin_mode",
		CatchupAfterHour: &hour8,
	}

	cfg := &gcfg.Config{
		System: gcfg.SystemConfig{Proxy: "http://127.0.0.1:7890"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "demo-1", Name: "主号", Type: "demopriv", Category: "source", Enabled: true, Extra: map[string]any{"auto_signin": true, "signin_mode": "lucky"}},
				{ID: "demo-2", Name: "小号", Type: "demopriv", Category: "source", Enabled: true, Extra: map[string]any{"auto_signin": "true"}},
				{ID: "demo-3", Name: "关闭签到", Type: "demopriv", Category: "source", Enabled: true, Extra: map[string]any{"auto_signin": false}},
				{ID: "demo-4", Name: "禁用实例", Type: "demopriv", Category: "source", Enabled: false, Extra: map[string]any{"auto_signin": true}},
				{ID: "other-1", Name: "其他插件", Type: "pansou", Category: "source", Enabled: true, Extra: map[string]any{"auto_signin": true}},
			},
		},
	}

	targets := collectPluginScheduledInstances(cfg, "demopriv", spec)
	if len(targets) != 2 {
		t.Fatalf("expected 2 scheduled instances, got %d", len(targets))
	}

	type call struct {
		pluginID string
		instID   string
		actionID string
		mode     string
		skip     bool
	}
	var calls []call
	runPluginScheduledActionWithExecutor(
		context.Background(),
		cfg,
		"demopriv",
		"演示私有源",
		spec,
		"定时自动签到",
		true,
		func(_ context.Context, pluginID string, inst gcfg.PluginInstance, actionID string, _ string, params map[string]any) (*vfsplugin.ActionResponse, error) {
			calls = append(calls, call{
				pluginID: pluginID,
				instID:   inst.ID,
				actionID: actionID,
				mode:     pluginExtraString(params, "mode"),
				skip:     pluginExtraBool(params, "skip_if_done_today"),
			})
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: "签到成功 +10",
				Data: map[string]any{
					"points_delta":   10,
					"points_balance": 120,
				},
			}, nil
		},
	)

	if len(calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(calls))
	}
	if calls[0].instID != "demo-1" || calls[0].mode != "lucky" || !calls[0].skip || calls[0].actionID != "checkin" {
		t.Fatalf("unexpected first call: %+v", calls[0])
	}
	if calls[1].instID != "demo-2" || calls[1].mode != "normal" || !calls[1].skip {
		t.Fatalf("unexpected second call: %+v", calls[1])
	}
}

func TestShouldRunScheduledCatchupAt(t *testing.T) {
	loc := shanghaiLocation()
	before := time.Date(2026, 6, 1, 7, 59, 0, 0, loc)
	at := time.Date(2026, 6, 1, 8, 0, 0, 0, loc)
	after := time.Date(2026, 6, 1, 14, 30, 0, 0, loc)

	if shouldRunScheduledCatchupAt(before, 8) {
		t.Fatalf("expected false before 08:00")
	}
	if !shouldRunScheduledCatchupAt(at, 8) {
		t.Fatalf("expected true at 08:00")
	}
	if !shouldRunScheduledCatchupAt(after, 8) {
		t.Fatalf("expected true after 08:00")
	}
}
