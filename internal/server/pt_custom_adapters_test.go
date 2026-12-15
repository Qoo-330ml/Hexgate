package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/pkg/ptadapter"
)

func TestCustomPTAdapterLifecyclePreviewRollbackAndExport(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&database.CustomPTSiteAdapter{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	prevStore := store
	prevCfgPath := configPath
	store = &database.Store{
		DB:               db,
		CustomPTAdapters: database.NewCustomPTSiteAdapterStore(),
	}
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	defer func() {
		store = prevStore
		configPath = prevCfgPath
	}()

	mockPT := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"id":"88","title":"Oppenheimer.2023.2160p","size":1024,"seeders":9}]}`))
	}))
	defer mockPT.Close()
	mockURL, _ := neturl.Parse(mockPT.URL)

	r := gin.New()
	r.GET("/api/pt/custom-adapters", listCustomPTAdaptersHandler)
	r.GET("/api/pt/custom-adapters/ai-instructions", getCustomPTAdapterAIInstructionsHandler)
	r.POST("/api/pt/custom-adapters", importCustomPTAdapterHandler)
	r.PUT("/api/pt/custom-adapters/:id/enabled", setCustomPTAdapterEnabledHandler)
	r.PUT("/api/pt/custom-adapters/:id/settings", updateCustomPTAdapterSettingsHandler)
	r.POST("/api/pt/custom-adapters/:id/rollback", rollbackCustomPTAdapterHandler)
	r.GET("/api/pt/custom-adapters/:id/export", exportCustomPTAdapterHandler)
	r.POST("/api/pt/custom-adapters/:id/preview", previewCustomPTAdapterHandler)
	r.DELETE("/api/pt/custom-adapters/:id", deleteCustomPTAdapterHandler)

	pkgV1 := ptadapter.AdapterPackage{
		FormatVersion: 1,
		ID:            "my-json-pt",
		Name:          "My JSON PT",
		Version:       "1.0.0",
		Domains:       []string{mockURL.Hostname()},
		Operations:    []string{"latest", "search", "download"},
		SettingsFields: []ptadapter.SettingField{
			{Key: "secret_key", Label: "Secret Key", Secret: true},
		},
		Script: `
function search(ctx) {
  var r = http_get(absolute_url("/api?q=" + url_encode(ctx.input.query)));
  var d = json_parse(r.body);
  return d.items.map(function (it) {
    return { torrent_id: String(it.id), title: it.title, size_bytes: it.size, seeders: it.seeders };
  });
}
function latest(ctx) { return search(ctx); }
function download(ctx) { return { torrent_base64: "" }; }
`,
	}
	rawV1, _ := json.Marshal(pkgV1)

	// 1. Import v1 -> defaults to enabled=false.
	body1, _ := json.Marshal(map[string]any{"package_json": string(rawV1)})
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/api/pt/custom-adapters", bytes.NewReader(body1)))
	if w1.Code != http.StatusOK || !strings.Contains(w1.Body.String(), `"enabled":false`) {
		t.Fatalf("import v1 failed: code=%d body=%s", w1.Code, w1.Body.String())
	}

	// 2. Save secret setting -> export MUST NOT leak secret.
	wSec := httptest.NewRecorder()
	r.ServeHTTP(wSec, httptest.NewRequest(http.MethodPut, "/api/pt/custom-adapters/my-json-pt/settings", strings.NewReader(`{"settings":{"secret_key":"super-secret-value"}}`)))
	if wSec.Code != http.StatusOK {
		t.Fatalf("save settings failed: %d %s", wSec.Code, wSec.Body.String())
	}
	wExp := httptest.NewRecorder()
	r.ServeHTTP(wExp, httptest.NewRequest(http.MethodGet, "/api/pt/custom-adapters/my-json-pt/export", nil))
	if wExp.Code != http.StatusOK || strings.Contains(wExp.Body.String(), "super-secret-value") {
		t.Fatalf("export leaked secret or failed: code=%d body=%s", wExp.Code, wExp.Body.String())
	}

	// 3. Preview rejects "download" (read-only safety) and succeeds on "search".
	wPrevBad := httptest.NewRecorder()
	r.ServeHTTP(wPrevBad, httptest.NewRequest(http.MethodPost, "/api/pt/custom-adapters/my-json-pt/preview", strings.NewReader(`{"operation":"download"}`)))
	if wPrevBad.Code != http.StatusBadRequest {
		t.Fatalf("expected preview to reject download, got %d", wPrevBad.Code)
	}

	prevPayload, _ := json.Marshal(map[string]any{"operation": "search", "query": "Oppenheimer", "base_url": mockPT.URL})
	wPrevOK := httptest.NewRecorder()
	r.ServeHTTP(wPrevOK, httptest.NewRequest(http.MethodPost, "/api/pt/custom-adapters/my-json-pt/preview", bytes.NewReader(prevPayload)))
	if wPrevOK.Code != http.StatusOK || !strings.Contains(wPrevOK.Body.String(), "Oppenheimer.2023.2160p") {
		t.Fatalf("preview search failed: code=%d body=%s", wPrevOK.Code, wPrevOK.Body.String())
	}

	// 4. Replace with v2 -> rollback restores v1.
	pkgV2 := pkgV1
	pkgV2.Version = "2.0.0"
	rawV2, _ := json.Marshal(pkgV2)
	body2, _ := json.Marshal(map[string]any{"package_json": string(rawV2)})
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/api/pt/custom-adapters", bytes.NewReader(body2)))
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"has_rollback":true`) {
		t.Fatalf("replace v2 failed: code=%d body=%s", w2.Code, w2.Body.String())
	}

	wRb := httptest.NewRecorder()
	r.ServeHTTP(wRb, httptest.NewRequest(http.MethodPost, "/api/pt/custom-adapters/my-json-pt/rollback", nil))
	if wRb.Code != http.StatusOK || !strings.Contains(wRb.Body.String(), `"version":"1.0.0"`) {
		t.Fatalf("rollback failed: code=%d body=%s", wRb.Code, wRb.Body.String())
	}

	// 5. AI instructions download works.
	wAI := httptest.NewRecorder()
	r.ServeHTTP(wAI, httptest.NewRequest(http.MethodGet, "/api/pt/custom-adapters/ai-instructions", nil))
	if wAI.Code != http.StatusOK || !strings.Contains(wAI.Body.String(), "Hexgate 自定义 PT 站点适配开发规范") {
		t.Fatalf("ai guide failed: code=%d", wAI.Code)
	}
}
