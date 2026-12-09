package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestPhase4MCPSubscriptionToolsAndWeChatCommands(t *testing.T) {
	oldConfigPath := configPath
	prevStore := store
	defer func() {
		configPath = oldConfigPath
		store = prevStore
	}()

	dir := t.TempDir()
	configPath = filepath.Join(dir, "config.yaml")
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo-key"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{{ID: "115-main", Name: "115主号", Type: "115", Enabled: true}},
		},
		Subscription: gcfg.SubscriptionConfig{Enabled: true, DefaultStorageID: "115-main"},
	}
	if err := gcfg.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	db, err := database.Init(database.Config{DBPath: filepath.Join(dir, "server.db")})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.RepairCurrentSchema(db); err != nil {
		t.Fatal(err)
	}
	store = &database.Store{
		DB:                 db,
		EmbyShadowEpisodes: database.NewEmbyShadowEpisodeStore(),
		Subscriptions:      database.NewSubscriptionStore(),
		PendingDeletions:   database.NewPendingDeletionStore(),
		SystemLogs:         database.NewSystemLogStore(),
	}

	// Seed a media item + subscription + waiting wanted item with expected import time.
	media := &database.MediaItem{Kind: "tv", TMDBID: 55001, Title: "三体", Year: 2023}
	if _, err := store.Subscriptions.UpsertMediaItem(db, media); err != nil {
		t.Fatal(err)
	}
	sub := &database.Subscription{
		MediaItemID:     media.ID,
		Status:          database.SubscriptionStatusActive,
		SelectionMode:   database.SelectionModeSmart,
		TargetStorageID: "115-main",
		UpgradeEnabled:  true,
		LastActivityAt:  time.Now().UTC(),
	}
	if err := store.Subscriptions.CreateSubscription(db, sub); err != nil {
		t.Fatal(err)
	}
	expAt := time.Now().UTC().Add(90 * time.Minute).Format(time.RFC3339)
	w := database.SubscriptionWantedItem{
		SubscriptionID:     sub.ID,
		MediaItemID:        media.ID,
		Kind:               "tv",
		SeasonNumber:       1,
		EpisodeNumber:      1,
		InScope:            true,
		Status:             database.WantedStatusWaiting,
		SelectionStateJSON: `{"phase":"waiting","expected_import_at":"` + expAt + `","reason":"等待2160p"}`,
	}
	if err := store.Subscriptions.SaveWantedItems(db, []database.SubscriptionWantedItem{w}); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/openapi.json", serveOpenAPISpec)
	r.POST("/api/mcp", handleMCPEndpoint)
	r.POST("/api/subscriptions/:id/wanted/:wanted_id/reselect", reselectWantedHandler)

	// 1. OpenAPI & MCP tools/list include new Phase 4 subscription tools.
	listResp := callMCP(t, r, `{"jsonrpc":"2.0","id":10,"method":"tools/list"}`)
	for _, toolName := range []string{
		"subscriptions_health",
		"subscriptions_list",
		"subscriptions_detail",
		"subscriptions_discover",
		"subscriptions_create",
		"subscriptions_search_now",
		"downloaders_landing_health",
	} {
		if !strings.Contains(listResp, `"`+toolName+`"`) {
			t.Fatalf("missing MCP tool %s in tools/list", toolName)
		}
	}

	// 2. MCP tools/call: subscriptions_health & subscriptions_list
	healthResp := callMCP(t, r, `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"subscriptions_health","arguments":{}}}`)
	if strings.Contains(healthResp, `"isError":true`) || !strings.Contains(healthResp, "TMDB") {
		t.Fatalf("unexpected subscriptions_health response: %s", healthResp)
	}
	subsResp := callMCP(t, r, `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"subscriptions_list","arguments":{"status":"all"}}}`)
	if strings.Contains(subsResp, `"isError":true`) || !strings.Contains(subsResp, "三体") {
		t.Fatalf("unexpected subscriptions_list response: %s", subsResp)
	}

	// 3. WeChat Work text helpers: list subscriptions & pipeline health.
	wxList := wechatWorkSubscriptionsList()
	if !strings.Contains(wxList, "三体") || !strings.Contains(wxList, "预计") {
		t.Fatalf("expected WeChat subscription list with predicted import time, got: %s", wxList)
	}
	wxHealth := wechatWorkSubscriptionHealth()
	if !strings.Contains(wxHealth, "TMDB") {
		t.Fatalf("unexpected WeChat health output: %s", wxHealth)
	}

	// 4. Reselect endpoint resets waiting item back to wanted.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/subscriptions/1/wanted/1/reselect", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"wanted"`) {
		t.Fatalf("reselect failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
