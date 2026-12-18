package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestCollectDian115AutoSigninInstances(t *testing.T) {
	cfg := &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "d1", Name: "颠影主号", Type: "dian115", Enabled: true, Extra: map[string]any{"auto_signin": true}},
				{ID: "d2", Name: "颠影字符串开关", Type: "DIAN115", Enabled: true, Extra: map[string]any{"auto_signin": "true"}},
				{ID: "d3", Name: "颠影未开签到", Type: "dian115", Enabled: true, Extra: map[string]any{"auto_signin": false}},
				{ID: "d4", Name: "颠影已禁用", Type: "dian115", Enabled: false, Extra: map[string]any{"auto_signin": true}},
				{ID: "tg1", Name: "TG", Type: "tg", Enabled: true, Extra: map[string]any{"auto_signin": true}},
			},
		},
	}
	got := collectDian115AutoSigninInstances(cfg)
	if len(got) != 2 {
		t.Fatalf("expected 2 enabled dian115 auto_signin instances, got %d: %+v", len(got), got)
	}
	if got[0].ID != "d1" || got[1].ID != "d2" {
		t.Fatalf("unexpected instance IDs: %+v", got)
	}
}

func TestShouldRunDian115StartupCatchupAt(t *testing.T) {
	loc := shanghaiLocation()
	before8 := time.Date(2026, 12, 18, 7, 59, 0, 0, loc)
	at8 := time.Date(2026, 12, 18, 8, 0, 0, 0, loc)
	after8 := time.Date(2026, 12, 18, 20, 30, 0, 0, loc)

	if shouldRunDian115StartupCatchupAt(before8) {
		t.Fatalf("expected false before 08:00 Shanghai time")
	}
	if !shouldRunDian115StartupCatchupAt(at8) {
		t.Fatalf("expected true at 08:00 Shanghai time")
	}
	if !shouldRunDian115StartupCatchupAt(after8) {
		t.Fatalf("expected true after 08:00 Shanghai time")
	}
}

func TestRegisterDian115AutoSigninScheduler(t *testing.T) {
	prevCron := cronScheduler
	prevMeta := cronSchedulerMeta
	defer func() {
		if cronScheduler != nil {
			cronScheduler.Stop()
		}
		cronScheduler = prevCron
		cronSchedulerMeta = prevMeta
	}()

	cronScheduler = cron.New(cron.WithSeconds())
	cronScheduler.Start()
	resetScheduledTaskMeta()

	// No enabled auto_signin -> nothing registered.
	registerDian115AutoSigninScheduler(&gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "d1", Name: "颠影", Type: "dian115", Enabled: true, Extra: map[string]any{"auto_signin": false}},
			},
		},
	})
	if tasks := listScheduledTasks(); len(tasks) != 0 {
		t.Fatalf("expected 0 scheduled tasks when auto_signin disabled, got %+v", tasks)
	}

	// Enabled auto_signin -> registers 颠影自动签到.
	registerDian115AutoSigninScheduler(&gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "d1", Name: "颠影", Type: "dian115", Enabled: true, Extra: map[string]any{"auto_signin": true}},
			},
		},
	})
	tasks := listScheduledTasks()
	if len(tasks) != 1 || tasks[0].Name != dian115AutoSigninTaskName {
		t.Fatalf("expected scheduled task %q, got %+v", dian115AutoSigninTaskName, tasks)
	}
}

func TestRunDian115AutoSigninWithExecutorLogsOutcomes(t *testing.T) {
	db := setupLogsTestDB(t)

	cfg := &gcfg.Config{
		System: gcfg.SystemConfig{Proxy: "http://127.0.0.1:7890"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "ok-inst", Name: "颠影主号", Type: "dian115", Enabled: true, Extra: map[string]any{"auto_signin": true, "signin_mode": "lucky"}},
				{ID: "already-inst", Name: "颠影副号", Type: "dian115", Enabled: true, Extra: map[string]any{"auto_signin": true}},
				{ID: "err-inst", Name: "颠影异常", Type: "dian115", Enabled: true, Extra: map[string]any{"auto_signin": true}},
			},
		},
	}

	var calls []string
	execFn := func(_ context.Context, inst gcfg.PluginInstance, sysProxy string, params map[string]any) (*vfsplugin.ActionResponse, error) {
		calls = append(calls, inst.ID)
		if sysProxy != "http://127.0.0.1:7890" {
			t.Fatalf("expected sysProxy forwarded, got %q", sysProxy)
		}
		if params["skip_if_done_today"] != true {
			t.Fatalf("expected skip_if_done_today=true, got %+v", params)
		}
		switch inst.ID {
		case "ok-inst":
			if params["mode"] != "lucky" {
				t.Fatalf("expected lucky mode for ok-inst, got %+v", params["mode"])
			}
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: "签到成功（+5 积分），当前积分 105",
				Data: map[string]any{
					"already_signed":     false,
					"skipped_local":      false,
					"points_delta":       5,
					"points_balance":     105,
					"consecutive_signin": 4,
				},
			}, nil
		case "already-inst":
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: "今日已签到",
				Data: map[string]any{
					"already_signed": true,
					"skipped_local":  true,
				},
			}, nil
		default:
			return nil, errors.New("network timeout")
		}
	}

	runDian115AutoSigninWithExecutor(context.Background(), cfg, "启动补签", true, execFn)
	if len(calls) != 3 {
		t.Fatalf("expected 3 executor calls, got %v", calls)
	}

	var logs []database.SystemLog
	if err := db.Order("id asc").Find(&logs).Error; err != nil {
		t.Fatalf("query system_logs failed: %v", err)
	}
	// ok-inst -> success, already-inst with skipped_local on 启动补签 -> suppressed, err-inst -> warn.
	if len(logs) != 2 {
		t.Fatalf("expected 2 system logs (success + warn, local startup skip suppressed), got %d: %+v", len(logs), logs)
	}
	if logs[0].Level != "success" || logs[0].Category != "subscription" || !strings.Contains(logs[0].Message, "颠影「颠影主号」启动补签成功") {
		t.Fatalf("unexpected first log: %+v", logs[0])
	}
	if logs[1].Level != "warn" || logs[1].Category != "subscription" || !strings.Contains(logs[1].Message, "颠影「颠影异常」启动补签失败") {
		t.Fatalf("unexpected second log: %+v", logs[1])
	}
}
