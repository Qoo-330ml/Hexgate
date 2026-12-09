package server

import (
	"bytes"
	"encoding/json"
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
	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestOpenAPISpecAndMCPToolsFlow(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.PendingDeletion{}, &database.SystemLog{}); err != nil {
		t.Fatal(err)
	}
	prevStore := store
	store = &database.Store{
		DB:               db,
		PendingDeletions: database.NewPendingDeletionStore(),
		SystemLogs:       database.NewSystemLogStore(),
	}
	defer func() { store = prevStore }()

	item := &database.PendingDeletion{
		Source:       "emby_sync",
		RemoteFileID: "f-100",
		RemotePath:   "/movies/Sample.mkv",
		SizeBytes:    2 << 30,
		Status:       database.PendingDeletionStatusPending,
		PurgeAfter:   time.Now().Add(48 * time.Hour),
	}
	if err := store.CreatePendingDeletion(item); err != nil {
		t.Fatal(err)
	}
	driver115.SetAccountDailyBudget("mcp-test-acct", 1000)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/openapi.json", serveOpenAPISpec)
	r.POST("/api/mcp", handleMCPEndpoint)

	// 1. OpenAPI spec check
	specRec := httptest.NewRecorder()
	r.ServeHTTP(specRec, httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil))
	if specRec.Code != http.StatusOK {
		t.Fatalf("openapi status = %d", specRec.Code)
	}
	var spec map[string]any
	if err := json.Unmarshal(specRec.Body.Bytes(), &spec); err != nil {
		t.Fatal(err)
	}
	if spec["openapi"] != "3.0.3" {
		t.Fatalf("openapi = %v, want 3.0.3", spec["openapi"])
	}
	if !strings.Contains(specRec.Body.String(), `"x-cli-dangerous":"confirm"`) {
		t.Fatalf("expected x-cli-dangerous annotation in OpenAPI spec")
	}

	// 2. MCP initialize + tools/list
	initRec := callMCP(t, r, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if !strings.Contains(initRec, `"hexgate-mcp"`) {
		t.Fatalf("unexpected initialize response: %s", initRec)
	}
	listRec := callMCP(t, r, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if !strings.Contains(listRec, `"accounts_budget_status"`) || !strings.Contains(listRec, `"deletions_pending_restore"`) {
		t.Fatalf("unexpected tools/list response: %s", listRec)
	}

	// 3. MCP tools/call: share_transfer_execute requires confirm=true
	deniedRec := callMCP(t, r, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"share_transfer_execute","arguments":{"link":"https://115.com/s/abc"}}}`)
	if !strings.Contains(deniedRec, `"isError":true`) {
		t.Fatalf("expected confirm guardrail error, got: %s", deniedRec)
	}

	// 4. MCP tools/call: deletions_pending_list + deletions_pending_restore
	pendingRec := callMCP(t, r, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"deletions_pending_list","arguments":{"status":"pending"}}}`)
	if !strings.Contains(pendingRec, `/movies/Sample.mkv`) {
		t.Fatalf("expected pending item in MCP output: %s", pendingRec)
	}
	restoreRec := callMCP(t, r, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"deletions_pending_restore","arguments":{"id":1}}}`)
	if !strings.Contains(restoreRec, `\"restored_id\": 1`) {
		t.Fatalf("expected restored_id 1, got: %s", restoreRec)
	}
}

func callMCP(t *testing.T, r *gin.Engine, payload string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MCP HTTP status = %d, body=%s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestShortcutTokenRotateAndRevoke(t *testing.T) {
	oldConfigPath := configPath
	defer func() { configPath = oldConfigPath }()

	configPath = filepath.Join(t.TempDir(), "config.yaml")
	if err := gcfg.Save(configPath, &gcfg.Config{}); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/shortcut/token/rotate", rotateShortcutToken)
	r.DELETE("/api/shortcut/token", revokeShortcutToken)
	r.GET("/api/shortcut/search", handleShortcutSearch)

	rotRec := httptest.NewRecorder()
	r.ServeHTTP(rotRec, httptest.NewRequest(http.MethodPost, "/api/shortcut/token/rotate", nil))
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate status = %d, body=%s", rotRec.Code, rotRec.Body.String())
	}
	var rotResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rotRec.Body.Bytes(), &rotResp); err != nil || rotResp.Token == "" {
		t.Fatalf("invalid rotate token resp: %s", rotRec.Body.String())
	}

	// Bad token rejected
	badRec := httptest.NewRecorder()
	r.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/api/shortcut/search?q=Dune&token=wrong", nil))
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d, want 401", badRec.Code)
	}

	// Valid token reaches query validation (400 when q missing)
	okRec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/shortcut/search", nil)
	req.Header.Set("X-Shortcut-Token", rotResp.Token)
	r.ServeHTTP(okRec, req)
	if okRec.Code != http.StatusBadRequest {
		t.Fatalf("valid token without q status = %d, want 400", okRec.Code)
	}

	// Revoke invalidates token
	revRec := httptest.NewRecorder()
	r.ServeHTTP(revRec, httptest.NewRequest(http.MethodDelete, "/api/shortcut/token", nil))
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke status = %d", revRec.Code)
	}
	afterRevoke := httptest.NewRecorder()
	reqAfter := httptest.NewRequest(http.MethodGet, "/api/shortcut/search?q=Dune", nil)
	reqAfter.Header.Set("X-Shortcut-Token", rotResp.Token)
	r.ServeHTTP(afterRevoke, reqAfter)
	if afterRevoke.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", afterRevoke.Code)
	}
}
