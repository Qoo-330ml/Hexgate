package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestHexPoolManualAddPathsEndpointForbidden(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.POST("/api/hexpool/publish/paths", postHexPoolPublishPathsHandler)

	req := httptest.NewRequest(http.MethodPost, "/api/hexpool/publish/paths", bytes.NewBufferString(`{"driver_name":"115主号","paths":["/video"]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("POST /api/hexpool/publish/paths: expected 403 Forbidden, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestHexPoolPublishedToggleAndDeletePersistUserDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origStore := store
	origCfg := config
	origPath := configPath
	hexPoolMgrMu.Lock()
	origMgr := hexPoolMgr
	hexPoolMgr = nil
	hexPoolMgrMu.Unlock()
	defer func() {
		store = origStore
		config = origCfg
		configPath = origPath
		hexPoolMgrMu.Lock()
		hexPoolMgr = origMgr
		hexPoolMgrMu.Unlock()
	}()

	tmpDir := t.TempDir()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.AutoMigrate(&database.HexPoolPublishedFile{}, &database.HexPoolTransferLog{}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	store = &database.Store{
		DB:      db,
		HexPool: database.NewHexPoolStore(),
	}

	tmpCfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := &gcfg.Config{HexPool: gcfg.HexPoolConfig{Enabled: false}}
	if err := gcfg.Save(tmpCfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	configPath = tmpCfgPath
	config = cfg

	item := &database.HexPoolPublishedFile{
		DriverName:    "115主号",
		SHA1:          strings.Repeat("a", 40),
		FileSize:      200 * 1024 * 1024,
		FileName:      "Test.2025.1080p.mkv",
		FilePath:      "/video/Test.2025.1080p.mkv",
		PickCode:      "pc_test",
		PublishOrigin: "strm",
		PublishedAt:   time.Now().UTC(),
		Enabled:       true,
	}
	if err := store.HexPool.UpsertPublished(store.DB, item); err != nil {
		t.Fatalf("seed published item: %v", err)
	}

	r := gin.New()
	r.GET("/api/hexpool/published", listHexPoolPublishedHandler)
	r.PUT("/api/hexpool/published/:id", toggleHexPoolPublishedHandler)
	r.DELETE("/api/hexpool/published/:id", deleteHexPoolPublishedHandler)

	// 1. Disable via PUT /api/hexpool/published/:id
	req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/hexpool/published/%d", item.ID), bytes.NewBufferString(`{"enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT disable expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// Verify status=disabled lists it and UpsertPublished does not resurrect it.
	wList := httptest.NewRecorder()
	r.ServeHTTP(wList, httptest.NewRequest(http.MethodGet, "/api/hexpool/published?status=disabled", nil))
	if wList.Code != http.StatusOK || !strings.Contains(wList.Body.String(), "Test.2025.1080p.mkv") {
		t.Fatalf("expected disabled item in status=disabled list, got %d: %s", wList.Code, wList.Body.String())
	}
	rescanItem := *item
	rescanItem.ID = 0
	rescanItem.Enabled = true
	rescanItem.UserDisabled = false
	if err := store.HexPool.UpsertPublished(store.DB, &rescanItem); err != nil {
		t.Fatalf("rescan UpsertPublished: %v", err)
	}
	if rescanItem.Enabled || !rescanItem.UserDisabled {
		t.Fatalf("expected UpsertPublished to keep user_disabled=true and enabled=false, got %+v", rescanItem)
	}

	// 2. Restore via PUT /api/hexpool/published/:id
	reqRestore := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/hexpool/published/%d", item.ID), bytes.NewBufferString(`{"enabled":true}`))
	reqRestore.Header.Set("Content-Type", "application/json")
	wRestore := httptest.NewRecorder()
	r.ServeHTTP(wRestore, reqRestore)
	if wRestore.Code != http.StatusOK {
		t.Fatalf("PUT restore expected 200, got %d: %s", wRestore.Code, wRestore.Body.String())
	}
	if _, err := store.HexPool.FindEnabledBySHA1(store.DB, item.SHA1); err != nil {
		t.Fatalf("expected item enabled after restore: %v", err)
	}

	// 3. Soft-exclude via DELETE /api/hexpool/published/:id
	wDel := httptest.NewRecorder()
	r.ServeHTTP(wDel, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/hexpool/published/%d", item.ID), nil))
	if wDel.Code != http.StatusOK {
		t.Fatalf("DELETE expected 200, got %d: %s", wDel.Code, wDel.Body.String())
	}
	if cnt := store.HexPool.CountUserDisabledPublished(store.DB); cnt != 1 {
		t.Fatalf("expected 1 user-disabled item after DELETE, got %d", cnt)
	}
}

func TestPutHexPoolConfigStripsManualPublishScopeFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origPath := configPath
	origCfg := config
	defer func() {
		configPath = origPath
		config = origCfg
	}()

	tmpCfgPath := filepath.Join(t.TempDir(), "config.yaml")
	initial := &gcfg.Config{
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "电影", Enabled: false, Path: "/video/电影"},
			},
		},
	}
	if err := gcfg.Save(tmpCfgPath, initial); err != nil {
		t.Fatalf("save initial config: %v", err)
	}
	configPath = tmpCfgPath
	config = initial

	r := gin.New()
	r.PUT("/api/hexpool/config", putHexPoolConfigHandler)

	body := `{
		"enabled": false,
		"publish_mode": "manual",
		"publish_driver": "custom-115",
		"publish_dirs": ["/custom/dir"],
		"exclude_dirs": [" 私密 ", "私密", "/影音/私人录像/", ""],
		"min_file_size_mb": 100,
		"exclude_samples": true,
		"only_recognized_media": true,
		"auto_sync_interval_min": 60,
		"assist_enabled": false
	}`
	req := httptest.NewRequest(http.MethodPut, "/api/hexpool/config", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Config gcfg.HexPoolConfig `json:"config"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Config.PublishMode != "" || resp.Config.PublishDriver != "" || len(resp.Config.PublishDirs) != 0 {
		t.Fatalf("expected manual publish scope fields stripped, got %+v", resp.Config)
	}
	if !resp.Config.AssistEnabled {
		t.Fatalf("expected assist_enabled forced true in response, got %+v", resp.Config)
	}
	if len(resp.Config.ExcludeDirs) != 2 || resp.Config.ExcludeDirs[0] != "私密" || resp.Config.ExcludeDirs[1] != "/影音/私人录像" {
		t.Fatalf("expected normalized exclude_dirs, got %+v", resp.Config.ExcludeDirs)
	}
	if resp.Config.MinFileSizeMB != 100 || !resp.Config.ExcludeSamples || !resp.Config.OnlyRecognizedMedia {
		t.Fatalf("expected purity filter fields persisted, got %+v", resp.Config)
	}
	saved, err := gcfg.Load(tmpCfgPath)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if saved.HexPool.PublishMode != "" || saved.HexPool.PublishDriver != "" || len(saved.HexPool.PublishDirs) != 0 {
		t.Fatalf("expected manual publish scope fields stripped in saved yaml, got %+v", saved.HexPool)
	}
	if !saved.HexPool.AssistEnabled {
		t.Fatalf("expected assist_enabled forced true in saved yaml, got %+v", saved.HexPool)
	}
	if len(saved.HexPool.ExcludeDirs) != 2 || saved.HexPool.MinFileSizeMB != 100 || !saved.HexPool.ExcludeSamples || !saved.HexPool.OnlyRecognizedMedia {
		t.Fatalf("expected filter fields saved in yaml, got %+v", saved.HexPool)
	}
}
