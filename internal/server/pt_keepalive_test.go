package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

func setupPTKeepaliveTestEnv(t *testing.T, initialCfg *gcfg.Config, fixedNow time.Time) (*gin.Engine, *time.Time, *[]notification.Message) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	tmpDir := t.TempDir()
	cfgFile := filepath.Join(tmpDir, "config.yaml")
	if initialCfg == nil {
		initialCfg = &gcfg.Config{}
	}
	if err := gcfg.Save(cfgFile, initialCfg); err != nil {
		t.Fatalf("save test config: %v", err)
	}

	now := fixedNow
	var alerts []notification.Message

	prevCfgPath := configPath
	prevStore := store
	prevNowFn := ptKeepaliveNowFn
	prevNotifyFn := ptKeepaliveNotifyFn

	configPath = cfgFile
	store = nil
	ptKeepaliveNowFn = func() time.Time { return now }
	ptKeepaliveNotifyFn = func(event string, msg notification.Message) {
		alerts = append(alerts, msg)
	}
	t.Cleanup(func() {
		configPath = prevCfgPath
		store = prevStore
		ptKeepaliveNowFn = prevNowFn
		ptKeepaliveNotifyFn = prevNotifyFn
	})

	r := gin.New()
	ptAdmin := r.Group("/api/pt")
	ptAdmin.GET("/keepalive/status", getPTKeepaliveStatusHandler)
	ptAdmin.POST("/keepalive/run-all", runPTKeepaliveAllHandler)
	ptAdmin.POST("/keepalive/:instance_id/run", runPTKeepaliveInstanceHandler)
	ptAdmin.POST("/keepalive/:instance_id/manual-login", recordPTManualLoginHandler)

	return r, &now, &alerts
}

func TestPTKeepaliveMTeamManualLoginAndCountdownAlerts(t *testing.T) {
	baseNow := time.Date(2026, 12, 1, 10, 0, 0, 0, shanghaiLocation())
	r, nowPtr, alerts := setupPTKeepaliveTestEnv(t, &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "pt-mteam",
					Name:     "M-Team",
					Category: "source",
					Type:     "pt",
					Enabled:  true,
					BaseURL:  "https://kp.m-team.cc",
					Token:    "api-key-123",
					Extra: map[string]any{
						"site_id":                  "mteam",
						"driver":                   "mteam_api",
						"keepalive_enabled":        true, // must be forced false
						"auto_checkin":             true, // must be forced false
						"manual_login_remind_days": 25,
					},
				},
			},
		},
	}, baseNow)

	// 1. Initial status should be unrecorded + manual_only + 40d threshold.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/pt/keepalive/status", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET status returned %d: %s", w.Code, w.Body.String())
	}
	var statusResp struct {
		Data ptKeepaliveStatusPayload `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &statusResp); err != nil {
		t.Fatal(err)
	}
	if len(statusResp.Data.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(statusResp.Data.Items))
	}
	mt := statusResp.Data.Items[0]
	if mt.KeepaliveMode != ptcatalog.KeepaliveModeManualOnly || mt.KeepaliveEnabled || mt.AutoCheckin || mt.CheckinSupported {
		t.Fatalf("mteam safety policy violated: %+v", mt)
	}
	if mt.InactivityDays != 40 || mt.Health != "unrecorded" {
		t.Fatalf("expected 40d & unrecorded, got %+v", mt)
	}

	// 2. Manual login punch-in resets countdown to OK.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/pt/keepalive/pt-mteam/manual-login", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("manual-login failed %d: %s", w.Code, w.Body.String())
	}

	// 3. Advance 26 days -> manual_due alert fires once and deduplicates on immediate repeat tick.
	*nowPtr = baseNow.Add(26 * 24 * time.Hour)
	execCalls := 0
	mockExec := func(ctx context.Context, pluginID string, inst gcfg.PluginInstance, actionID string, sysProxy string, params map[string]any) (*vfsplugin.ActionResponse, error) {
		execCalls++
		return &vfsplugin.ActionResponse{OK: true}, nil
	}
	payload, executed := runPTKeepaliveTick(context.Background(), false, false, mockExec)
	if executed != 0 || execCalls != 0 {
		t.Fatalf("mteam must never execute plugin HTTP actions, got executed=%d calls=%d", executed, execCalls)
	}
	if payload.Items[0].Health != "manual_due" || payload.Items[0].DaysUntilInactivity == nil || *payload.Items[0].DaysUntilInactivity != 14 {
		t.Fatalf("expected manual_due with 14 days left, got %+v", payload.Items[0])
	}
	if len(*alerts) != 1 {
		t.Fatalf("expected 1 manual_due alert, got %d", len(*alerts))
	}

	// Repeat tick 2 hours later: cooldown suppresses duplicate alert.
	*nowPtr = nowPtr.Add(2 * time.Hour)
	runPTKeepaliveTick(context.Background(), false, false, mockExec)
	if len(*alerts) != 1 {
		t.Fatalf("expected alert deduplication within 72h cooldown, got %d", len(*alerts))
	}

	// 4. Advance to day 36 (>= 40-5=35) -> escalates to overdue alert.
	*nowPtr = baseNow.Add(36 * 24 * time.Hour)
	payload, _ = runPTKeepaliveTick(context.Background(), false, false, mockExec)
	if payload.Items[0].Health != "overdue" {
		t.Fatalf("expected overdue on day 36, got %+v", payload.Items[0])
	}
	if len(*alerts) != 2 {
		t.Fatalf("expected escalated overdue alert, got %d", len(*alerts))
	}
}

func TestPTKeepaliveWebVisitCheckinAndCookieRecovery(t *testing.T) {
	baseNow := time.Date(2026, 12, 10, 9, 30, 0, 0, shanghaiLocation())
	r, nowPtr, alerts := setupPTKeepaliveTestEnv(t, &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "pt-ourbits",
					Name:     "OurBits",
					Category: "source",
					Type:     "pt",
					Enabled:  true,
					BaseURL:  "https://ourbits.club",
					Token:    "c_secure_uid=100",
					Extra: map[string]any{
						"site_id":                 "ourbits",
						"driver":                  "nexusphp",
						"keepalive_enabled":       true,
						"keepalive_interval_days": 3,
						"auto_checkin":            true,
					},
				},
				{
					ID:       "pt-hdsky",
					Name:     "HDSky",
					Category: "source",
					Type:     "pt",
					Enabled:  true,
					BaseURL:  "https://hdsky.me",
					Token:    "c_secure_uid=200",
					Extra: map[string]any{
						"site_id":      "hdsky",
						"driver":       "nexusphp",
						"auto_checkin": true, // hdsky has image captcha -> must be blocked
					},
				},
			},
		},
	}, baseNow)

	calls := map[string]int{}
	ourbitsMode := "ok"
	mockExec := func(ctx context.Context, pluginID string, inst gcfg.PluginInstance, actionID string, sysProxy string, params map[string]any) (*vfsplugin.ActionResponse, error) {
		calls[inst.ID+":"+actionID]++
		if inst.ID == "pt-ourbits" && actionID == "keepalive" {
			if ourbitsMode == "expired" {
				return &vfsplugin.ActionResponse{
					OK:      false,
					Message: "Cookie 已失效",
					Data:    map[string]any{"status": "cookie_expired"},
				}, nil
			}
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: "网页保活成功",
				Data:    map[string]any{"status": "ok"},
			}, nil
		}
		if inst.ID == "pt-ourbits" && actionID == "checkin" {
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: "签到成功 · +100 魔力 · 连续 5 天",
				Data: map[string]any{
					"status":             "ok",
					"points_delta":       100,
					"consecutive_signin": 5,
				},
			}, nil
		}
		if inst.ID == "pt-hdsky" && actionID == "keepalive" {
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: "网页保活成功",
				Data:    map[string]any{"status": "ok"},
			}, nil
		}
		t.Errorf("unexpected action call: %s %s", inst.ID, actionID)
		return &vfsplugin.ActionResponse{OK: false}, nil
	}

	// 1. First tick runs keepalive+checkin for ourbits, and ONLY keepalive for hdsky.
	payload, executed := runPTKeepaliveTick(context.Background(), false, false, mockExec)
	if executed != 2 {
		t.Fatalf("expected 2 executed sites, got %d", executed)
	}
	if calls["pt-ourbits:keepalive"] != 1 || calls["pt-ourbits:checkin"] != 1 {
		t.Fatalf("expected ourbits keepalive=1 checkin=1, got %+v", calls)
	}
	if calls["pt-hdsky:keepalive"] != 1 || calls["pt-hdsky:checkin"] != 0 {
		t.Fatalf("expected hdsky keepalive=1 checkin=0, got %+v", calls)
	}
	if payload.Summary.OK != 2 || payload.Summary.NeedAttention != 0 {
		t.Fatalf("expected 2 OK, got summary=%+v", payload.Summary)
	}

	// Verify next keepalive is randomized in the future (daytime) and repeat tick 1h later does nothing.
	*nowPtr = baseNow.Add(1 * time.Hour)
	_, executed2 := runPTKeepaliveTick(context.Background(), false, false, mockExec)
	if executed2 != 0 {
		t.Fatalf("expected 0 executed on repeat tick 1h later, got %d", executed2)
	}

	// 2. Manual checkin on unsupported hdsky returns unsupported without calling plugin.
	body := bytes.NewBufferString(`{"mode":"checkin"}`)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/pt/keepalive/pt-hdsky/run", body)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("hdsky run checkin returned %d: %s", w.Code, w.Body.String())
	}
	var runResp struct {
		Data ptKeepaliveRunResult `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &runResp); err != nil {
		t.Fatal(err)
	}
	if runResp.Data.OK || runResp.Data.CheckinStatus != "unsupported" {
		t.Fatalf("expected unsupported for hdsky checkin, got %+v", runResp.Data)
	}

	// 3. Cookie expiration triggers alert and skips checkin; onPTCookiesSynced clears it.
	*nowPtr = baseNow.Add(5 * 24 * time.Hour)
	ourbitsMode = "expired"
	payload, _ = runPTKeepaliveTick(context.Background(), false, false, mockExec)
	if calls["pt-ourbits:checkin"] != 1 {
		t.Fatalf("checkin should be skipped when keepalive reports cookie_expired, calls=%+v", calls)
	}
	if len(*alerts) != 1 {
		t.Fatalf("expected 1 cookie_expired alert, got %d", len(*alerts))
	}
	if payload.Summary.ExpiredOrChallenge != 1 {
		t.Fatalf("expected ExpiredOrChallenge=1, got %+v", payload.Summary)
	}

	// Simulate CookieCloud/extension syncing new cookie for pt-ourbits.
	onPTCookiesSynced([]string{"pt-ourbits"})
	cfg, _ := gcfg.Load(configPath)
	recovered := buildPTKeepaliveStatusPayload(cfg, *nowPtr)
	if recovered.Summary.ExpiredOrChallenge != 0 {
		t.Fatalf("expected cookie_expired cleared after cookie sync, got %+v", recovered)
	}
}
