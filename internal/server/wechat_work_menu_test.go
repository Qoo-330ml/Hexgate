package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
)

func newTestSystemLogStore(t *testing.T) *database.Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&database.SystemLog{}); err != nil {
		t.Fatalf("migrate system_logs: %v", err)
	}
	return &database.Store{
		DB:         db,
		SystemLogs: database.NewSystemLogStore(),
	}
}

func TestSyncWeChatWorkMenusOnDemandAndQuietSuccess(t *testing.T) {
	var createCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok"}`))
		case "/cgi-bin/menu/delete":
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		case "/cgi-bin/menu/create":
			createCalls.Add(1)
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	prevStore := store
	prevLogger := logger
	prevSender := notificationSender
	store = newTestSystemLogStore(t)
	logger = zap.NewNop().Sugar()
	notificationSender = notification.NewSender()
	resetWeChatWorkMenuSyncState()
	defer func() {
		store = prevStore
		logger = prevLogger
		notificationSender = prevSender
		resetWeChatWorkMenuSyncState()
	}()

	cfg := gcfg.Config{}
	cfg.Notification.WeChatWorkApps = []gcfg.WeChatWorkAppNotificationConfig{{
		Name:     "通知 #2",
		Enabled:  true,
		CorpID:   "corp1",
		AgentID:  "1000002",
		Secret:   "sec1",
		ProxyURL: srv.URL,
	}}

	// 1) Seeding on startup avoids unnecessary sync on unrelated config saves.
	seedWeChatWorkMenuSyncState(cfg)
	syncWeChatWorkMenus(cfg)
	if got := createCalls.Load(); got != 0 {
		t.Fatalf("expected 0 menu sync calls after startup seed, got %d", got)
	}

	// 2) Changing Secret triggers a single sync, without writing noisy info logs to DB.
	cfg.Notification.WeChatWorkApps[0].Secret = "sec2"
	syncWeChatWorkMenus(cfg)
	if got := createCalls.Load(); got != 1 {
		t.Fatalf("expected 1 menu sync call after secret change, got %d", got)
	}
	logs, total, err := store.SystemLogs.List(store.DB, database.SystemLogQuery{})
	if err != nil {
		t.Fatalf("list system logs: %v", err)
	}
	if total != 0 || len(logs) != 0 {
		t.Fatalf("expected 0 system logs on successful menu sync, got %d: %+v", total, logs)
	}

	// 3) Repeating with unchanged WeChat Work config skips API call.
	cfg.Admin.User = "other_change"
	syncWeChatWorkMenus(cfg)
	if got := createCalls.Load(); got != 1 {
		t.Fatalf("expected unchanged app to be skipped, got %d calls", got)
	}

	// 4) Disabling then re-enabling triggers sync again.
	cfg.Notification.WeChatWorkApps[0].Enabled = false
	syncWeChatWorkMenus(cfg)
	cfg.Notification.WeChatWorkApps[0].Enabled = true
	syncWeChatWorkMenus(cfg)
	if got := createCalls.Load(); got != 2 {
		t.Fatalf("expected 2 menu sync calls after disable+re-enable, got %d", got)
	}
}

func TestSyncWeChatWorkMenusLogsWarningOnceOnFailure(t *testing.T) {
	var createCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok"}`))
		case "/cgi-bin/menu/delete":
			createCalls.Add(1)
			_, _ = w.Write([]byte(`{"errcode":40001,"errmsg":"invalid credential"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	prevStore := store
	prevLogger := logger
	prevSender := notificationSender
	store = newTestSystemLogStore(t)
	logger = zap.NewNop().Sugar()
	notificationSender = notification.NewSender()
	resetWeChatWorkMenuSyncState()
	defer func() {
		store = prevStore
		logger = prevLogger
		notificationSender = prevSender
		resetWeChatWorkMenuSyncState()
	}()

	cfg := gcfg.Config{}
	cfg.Notification.WeChatWorkApps = []gcfg.WeChatWorkAppNotificationConfig{{
		Name:     "通知 #2",
		Enabled:  true,
		CorpID:   "corp1",
		AgentID:  "1000002",
		Secret:   "bad_sec",
		ProxyURL: srv.URL,
	}}

	syncWeChatWorkMenus(cfg)
	syncWeChatWorkMenus(cfg) // unrelated config save should not spam failure warnings

	if got := createCalls.Load(); got != 1 {
		t.Fatalf("expected 1 failed attempt for unchanged config, got %d", got)
	}
	logs, total, err := store.SystemLogs.List(store.DB, database.SystemLogQuery{Level: "warn", Category: "wechatwork"})
	if err != nil {
		t.Fatalf("list system logs: %v", err)
	}
	if total != 1 || len(logs) != 1 {
		t.Fatalf("expected 1 warn log on failure, got %d: %+v", total, logs)
	}
}

func TestAfterConfigSavedDoesNotEmitConfigSavedSystemLog(t *testing.T) {
	prevPath := configPath
	prevStore := store
	prevLogger := logger
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	store = newTestSystemLogStore(t)
	logger = zap.NewNop().Sugar()
	resetWeChatWorkMenuSyncState()
	defer func() {
		configPath = prevPath
		store = prevStore
		logger = prevLogger
		resetWeChatWorkMenuSyncState()
	}()

	cfg := gcfg.Config{}
	cfg.Admin.User = "admin"
	if err := gcfg.Save(configPath, &cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	afterConfigSaved(cfg)

	logs, total, err := store.SystemLogs.List(store.DB, database.SystemLogQuery{})
	if err != nil {
		t.Fatalf("list system logs: %v", err)
	}
	if total != 0 || len(logs) != 0 {
		t.Fatalf("expected 0 system logs from afterConfigSaved, got %d: %+v", total, logs)
	}
}
