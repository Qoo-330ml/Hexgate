package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestEventBusCoalescingAndTopicFilter(t *testing.T) {
	bus := NewEventBus(25 * time.Millisecond)

	_, allCh, unsubAll := bus.Subscribe(nil)
	defer unsubAll()
	_, subOnlyCh, unsubSub := bus.Subscribe([]string{"subscriptions"})
	defer unsubSub()

	bus.Publish("logs", map[string]any{"category": "subscription"})
	bus.Publish("subscriptions", map[string]any{"id": 42})
	bus.Publish("logs", nil)

	select {
	case ev := <-allCh:
		if len(ev.Topics) != 2 || ev.Topics[0] != "logs" || ev.Topics[1] != "subscriptions" {
			t.Fatalf("unexpected coalesced topics: %+v", ev.Topics)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for coalesced event")
	}

	select {
	case ev := <-subOnlyCh:
		if len(ev.Topics) != 1 || ev.Topics[0] != "subscriptions" || ev.Topic != "subscriptions" {
			t.Fatalf("unexpected filtered event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for filtered event")
	}
}

func TestConfigOptimisticLockHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevPath := configPath
	prevLogger := logger
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	logger = zap.NewNop().Sugar()
	defer func() {
		configPath = prevPath
		logger = prevLogger
	}()

	initial := &gcfg.Config{}
	initial.Admin.User = "admin"
	if err := gcfg.Save(configPath, initial); err != nil {
		t.Fatalf("seed config failed: %v", err)
	}

	r := gin.New()
	r.GET("/api/config", getConfig)
	r.PUT("/api/config", putConfig)

	// 1. GET returns revision header and ETag.
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	r.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("GET /api/config status = %d, body = %s", w1.Code, w1.Body.String())
	}
	rev1 := w1.Header().Get(configRevisionHeader)
	if rev1 == "" || w1.Header().Get("ETag") == "" {
		t.Fatalf("expected revision and ETag headers, got rev=%q etag=%q", rev1, w1.Header().Get("ETag"))
	}

	var getBody struct {
		Data     gcfg.Config `json:"data"`
		Revision string      `json:"revision"`
	}
	if err := json.Unmarshal(w1.Body.Bytes(), &getBody); err != nil {
		t.Fatalf("unmarshal GET body: %v", err)
	}
	if getBody.Revision != rev1 {
		t.Fatalf("body revision %q != header revision %q", getBody.Revision, rev1)
	}

	// 2. PUT with matching If-Match succeeds and advances revision.
	getBody.Data.Admin.User = "admin2"
	payload2, _ := json.Marshal(map[string]any{"data": getBody.Data})
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewReader(payload2))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("If-Match", `"`+rev1+`"`)
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("PUT with valid revision status = %d, body = %s", w2.Code, w2.Body.String())
	}
	rev2 := w2.Header().Get(configRevisionHeader)
	if rev2 == "" || rev2 == rev1 {
		t.Fatalf("expected new revision, got %q (old %q)", rev2, rev1)
	}

	// 3. PUT with stale revision returns 412 Precondition Failed.
	getBody.Data.Admin.User = "stale_overwrite"
	payload3, _ := json.Marshal(map[string]any{"data": getBody.Data})
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewReader(payload3))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set(configRevisionHeader, rev1)
	r.ServeHTTP(w3, req3)
	if w3.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 on stale revision, got %d body=%s", w3.Code, w3.Body.String())
	}
	if got := w3.Header().Get(configRevisionHeader); got != rev2 {
		t.Fatalf("412 response revision = %q, want %q", got, rev2)
	}

	// Give background afterConfigSaved goroutine a moment to settle under nop logger.
	time.Sleep(30 * time.Millisecond)
}

func TestUserPreferencesHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&database.UserPreference{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	prevStore := store
	store = &database.Store{
		DB:              db,
		UserPreferences: database.NewUserPreferenceStore(),
	}
	defer func() { store = prevStore }()

	r := gin.New()
	r.GET("/api/user/preferences", listUserPreferences)
	r.GET("/api/user/preferences/:key", getUserPreference)
	r.PUT("/api/user/preferences/:key", putUserPreference)
	r.DELETE("/api/user/preferences/:key", deleteUserPreference)

	// Missing key returns exists=false with 200 OK.
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/api/user/preferences/subs.viewMode", nil))
	if w1.Code != http.StatusOK || !strings.Contains(w1.Body.String(), `"exists":false`) {
		t.Fatalf("unexpected get missing response: code=%d body=%s", w1.Code, w1.Body.String())
	}

	// Put key stores JSON value.
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPut, "/api/user/preferences/subs.viewMode", strings.NewReader(`{"value":"poster"}`))
	req2.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"value":"poster"`) {
		t.Fatalf("unexpected put response: code=%d body=%s", w2.Code, w2.Body.String())
	}

	// List returns map.
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, httptest.NewRequest(http.MethodGet, "/api/user/preferences", nil))
	if w3.Code != http.StatusOK || !strings.Contains(w3.Body.String(), `"subs.viewMode":"poster"`) {
		t.Fatalf("unexpected list response: code=%d body=%s", w3.Code, w3.Body.String())
	}
}

func TestStreamServerEventsSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevBus := defaultEventBus
	defaultEventBus = NewEventBus(10 * time.Millisecond)
	defer func() { defaultEventBus = prevBus }()

	r := gin.New()
	r.GET("/api/events", streamServerEvents)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "/api/events?topics=config,subscriptions", nil).WithContext(ctx)
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		r.ServeHTTP(w, req)
		close(done)
	}()

	time.Sleep(25 * time.Millisecond)
	PublishServerEvent("config", map[string]any{"revision": "abc123"})
	time.Sleep(40 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSE handler did not exit after cancel")
	}

	body := w.Body.String()
	if !strings.Contains(body, "event: ready") || !strings.Contains(body, "event: change") || !strings.Contains(body, `"config"`) {
		t.Fatalf("unexpected SSE stream body:\n%s", body)
	}
}
