package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/cookiesync"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func setupPTCookieSyncTestRouter(t *testing.T, initialCfg *gcfg.Config) (*gin.Engine, string) {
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

	prevCfgPath := configPath
	prevStore := store
	configPath = cfgFile
	store = nil
	t.Cleanup(func() {
		configPath = prevCfgPath
		store = prevStore
	})

	r := gin.New()
	admin := r.Group("/api/pt")
	admin.GET("/sites/catalog", listPTSiteCatalogHandler)
	admin.GET("/cookie-sync/config", getPTCookieSyncConfigHandler)
	admin.PUT("/cookie-sync/config", putPTCookieSyncConfigHandler)
	admin.POST("/cookie-sync/run", runPTCookieCloudSyncHandler)
	admin.POST("/cookie-sync/extension-token/rotate", rotatePTExtensionTokenHandler)
	admin.DELETE("/cookie-sync/extension-token", revokePTExtensionTokenHandler)

	ext := r.Group("/api/pt/extension")
	ext.Use(ptExtensionCORSMiddleware())
	ext.OPTIONS("/*path", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	ext.Use(ptExtensionAuthMiddleware())
	ext.GET("/ping", ptExtensionPingHandler)
	ext.GET("/sites", ptExtensionSitesHandler)
	ext.POST("/cookies", ptExtensionPushCookiesHandler)

	return r, cfgFile
}

func TestPTSiteCatalogAndCookieCloudSync(t *testing.T) {
	uuid := "cc-uuid-001"
	pass := "cc-pass-999"
	now := time.Now()

	payloadBytes, err := json.Marshal(cookiesync.CookieCloudData{
		UpdateTime: now.Format(time.RFC3339),
		CookieData: map[string][]cookiesync.BrowserCookie{
			"hdsky.me": {
				{Name: "c_secure_uid", Value: "888", Domain: ".hdsky.me"},
				{Name: "c_secure_pass", Value: "newpass", Domain: "hdsky.me"},
			},
			"audiences.me": {
				{Name: "c_secure_uid", Value: "999", Domain: "audiences.me"},
			},
			"kp.m-team.cc": {
				{Name: "mt_cookie", Value: "should_not_override_apikey", Domain: "kp.m-team.cc"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cookiesync.EncryptCookieCloudPayload(uuid, pass, payloadBytes)
	if err != nil {
		t.Fatal(err)
	}

	ccSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/get/"+uuid {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"encrypted": encrypted})
	}))
	defer ccSrv.Close()

	r, cfgFile := setupPTCookieSyncTestRouter(t, &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "pt-hdsky",
					Name:     "HDSky",
					Category: "source",
					Type:     "pt",
					Enabled:  true,
					BaseURL:  "https://hdsky.me",
					Token:    "old_cookie=1",
					Extra:    map[string]any{"site_id": "hdsky", "driver": "nexusphp"},
				},
				{
					ID:       "pt-mteam",
					Name:     "M-Team",
					Category: "source",
					Type:     "pt",
					Enabled:  true,
					BaseURL:  "https://kp.m-team.cc",
					Token:    "original-api-key",
					Extra:    map[string]any{"site_id": "mteam", "driver": "mteam_api"},
				},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			PTCookieSync: gcfg.PTCookieSyncConfig{
				CookieCloudEnabled:    true,
				CookieCloudURL:        ccSrv.URL,
				CookieCloudUUID:       uuid,
				CookieCloudPassword:   pass,
				CookieCloudAutoCreate: true,
			},
		},
	})

	// 1. Check catalog reports configured status for hdsky & mteam
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/pt/sites/catalog", nil)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%s", rec.Code, rec.Body.String())
	}
	var catResp struct {
		Sites []ptSiteCatalogItem `json:"sites"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &catResp); err != nil {
		t.Fatal(err)
	}
	if len(catResp.Sites) < 25 {
		t.Fatalf("expected >= 25 catalog sites, got %d", len(catResp.Sites))
	}
	var sawHDSkyConfigured bool
	for _, s := range catResp.Sites {
		if s.ID == "hdsky" && s.Configured && s.InstanceID == "pt-hdsky" {
			sawHDSkyConfigured = true
		}
	}
	if !sawHDSkyConfigured {
		t.Fatalf("expected hdsky to be marked configured in catalog")
	}

	// 2. Dry-run should report updated + created without modifying config
	dryRec := httptest.NewRecorder()
	dryReq := httptest.NewRequest(http.MethodPost, "/api/pt/cookie-sync/run", bytes.NewBufferString(`{"dry_run":true}`))
	dryReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(dryRec, dryReq)
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dry run status=%d body=%s", dryRec.Code, dryRec.Body.String())
	}
	var dryResp struct {
		Data ptCookieSyncReport `json:"data"`
	}
	_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)
	if dryResp.Data.Updated != 1 || dryResp.Data.Created != 1 || dryResp.Data.Skipped != 1 {
		t.Fatalf("unexpected dry run report: %+v", dryResp.Data)
	}
	cfgAfterDry, _ := gcfg.Load(cfgFile)
	if len(cfgAfterDry.Plugins.Instances) != 2 {
		t.Fatalf("dry run must not persist changes")
	}

	// 3. Real run updates HDSky, creates Audiences, leaves M-Team API key untouched
	runRec := httptest.NewRecorder()
	runReq := httptest.NewRequest(http.MethodPost, "/api/pt/cookie-sync/run", bytes.NewBufferString(`{"dry_run":false}`))
	runReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(runRec, runReq)
	if runRec.Code != http.StatusOK {
		t.Fatalf("real sync status=%d body=%s", runRec.Code, runRec.Body.String())
	}
	cfgAfterRun, _ := gcfg.Load(cfgFile)
	if len(cfgAfterRun.Plugins.Instances) != 3 {
		t.Fatalf("expected 3 instances after auto-create, got %d", len(cfgAfterRun.Plugins.Instances))
	}
	byID := map[string]gcfg.PluginInstance{}
	for _, inst := range cfgAfterRun.Plugins.Instances {
		byID[inst.ID] = inst
	}
	if byID["pt-hdsky"].Token != "c_secure_pass=newpass; c_secure_uid=888" {
		t.Fatalf("unexpected hdsky token: %q", byID["pt-hdsky"].Token)
	}
	if byID["pt-mteam"].Token != "original-api-key" {
		t.Fatalf("mteam api key must not be overwritten, got %q", byID["pt-mteam"].Token)
	}
	if byID["pt-audiences"].Token != "c_secure_uid=999" || byID["pt-audiences"].BaseURL != "https://audiences.me" {
		t.Fatalf("unexpected auto-created audiences instance: %+v", byID["pt-audiences"])
	}
}

func TestPTExtensionSyncAuthAndPush(t *testing.T) {
	r, cfgFile := setupPTCookieSyncTestRouter(t, &gcfg.Config{
		Subscription: gcfg.SubscriptionConfig{
			PTCookieSync: gcfg.PTCookieSyncConfig{
				ExtensionAutoCreate: true,
			},
		},
	})

	// Unauthorized before token exists
	unauthRec := httptest.NewRecorder()
	r.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/pt/extension/ping", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRec.Code)
	}

	// CORS preflight should return 204
	optRec := httptest.NewRecorder()
	r.ServeHTTP(optRec, httptest.NewRequest(http.MethodOptions, "/api/pt/extension/cookies", nil))
	if optRec.Code != http.StatusNoContent || optRec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("unexpected CORS preflight response: code=%d headers=%v", optRec.Code, optRec.Header())
	}

	// Rotate token via admin endpoint
	rotRec := httptest.NewRecorder()
	r.ServeHTTP(rotRec, httptest.NewRequest(http.MethodPost, "/api/pt/cookie-sync/extension-token/rotate", nil))
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate failed: %d %s", rotRec.Code, rotRec.Body.String())
	}
	var rotResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rotRec.Body.Bytes(), &rotResp)
	if rotResp.Token == "" {
		t.Fatalf("expected non-empty rotated token")
	}

	// Ping with token
	pingRec := httptest.NewRecorder()
	pingReq := httptest.NewRequest(http.MethodGet, "/api/pt/extension/ping", nil)
	pingReq.Header.Set("Authorization", "Bearer "+rotResp.Token)
	r.ServeHTTP(pingRec, pingReq)
	if pingRec.Code != http.StatusOK {
		t.Fatalf("ping failed: %d %s", pingRec.Code, pingRec.Body.String())
	}

	// Sites list excludes API-key only sites like mteam
	sitesRec := httptest.NewRecorder()
	sitesReq := httptest.NewRequest(http.MethodGet, "/api/pt/extension/sites", nil)
	sitesReq.Header.Set("X-Sync-Token", rotResp.Token)
	r.ServeHTTP(sitesRec, sitesReq)
	if sitesRec.Code != http.StatusOK {
		t.Fatalf("extension sites failed: %d %s", sitesRec.Code, sitesRec.Body.String())
	}
	if bytes.Contains(sitesRec.Body.Bytes(), []byte(`"site_id":"mteam"`)) {
		t.Fatalf("mteam api-key site should not be exposed in cookie extension site list")
	}

	// Push cookie by URL alone -> auto-matches hdhome & creates instance
	pushBody := `{"url":"https://www.hdhome.org/torrents.php","cookies":[{"name":"c_secure_uid","value":"555"}],"user_agent":"Mozilla/5.0 Test"}`
	pushRec := httptest.NewRecorder()
	pushReq := httptest.NewRequest(http.MethodPost, "/api/pt/extension/cookies", bytes.NewBufferString(pushBody))
	pushReq.Header.Set("Content-Type", "application/json")
	pushReq.Header.Set("X-Sync-Token", rotResp.Token)
	r.ServeHTTP(pushRec, pushReq)
	if pushRec.Code != http.StatusOK {
		t.Fatalf("push failed: %d %s", pushRec.Code, pushRec.Body.String())
	}
	cfgAfter, _ := gcfg.Load(cfgFile)
	if len(cfgAfter.Plugins.Instances) != 1 || cfgAfter.Plugins.Instances[0].ID != "pt-hdhome" || cfgAfter.Plugins.Instances[0].Token != "c_secure_uid=555" {
		t.Fatalf("unexpected instances after extension push: %+v", cfgAfter.Plugins.Instances)
	}
}

func TestPTSearchPolicyConfigAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tmp := t.TempDir()
	cfgFile := filepath.Join(tmp, "config.yaml")
	if err := gcfg.Save(cfgFile, &gcfg.Config{}); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	prevCfgPath := configPath
	configPath = cfgFile
	defer func() { configPath = prevCfgPath }()

	r := gin.New()
	r.GET("/api/pt/cookie-sync/config", getPTCookieSyncConfigHandler)
	r.PUT("/api/pt/cookie-sync/config", putPTCookieSyncConfigHandler)

	// Default values before PUT
	getRec := httptest.NewRecorder()
	r.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/pt/cookie-sync/config", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET config failed: %d %s", getRec.Code, getRec.Body.String())
	}
	var getResp struct {
		Data struct {
			PTSearchMode            string `json:"pt_search_mode"`
			PTFallback24hEnabled    bool   `json:"pt_fallback_24h_enabled"`
			PTVerifyRSSMetadata     bool   `json:"pt_verify_rss_metadata"`
			FeedPollIntervalMinutes int    `json:"feed_poll_interval_minutes"`
		} `json:"data"`
	}
	_ = json.Unmarshal(getRec.Body.Bytes(), &getResp)
	if getResp.Data.PTSearchMode != "initial_then_rss" || getResp.Data.PTFallback24hEnabled || !getResp.Data.PTVerifyRSSMetadata || getResp.Data.FeedPollIntervalMinutes != 20 {
		t.Fatalf("unexpected default PT policy: %+v", getResp.Data)
	}

	// Update policy fields
	putBody := `{"pt_search_mode":"initial_then_rss","pt_fallback_24h_enabled":true,"pt_verify_rss_metadata":false,"feed_poll_interval_minutes":10}`
	putRec := httptest.NewRecorder()
	putReq := httptest.NewRequest(http.MethodPut, "/api/pt/cookie-sync/config", bytes.NewBufferString(putBody))
	putReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT config failed: %d %s", putRec.Code, putRec.Body.String())
	}

	cfgAfter, err := gcfg.Load(cfgFile)
	if err != nil {
		t.Fatalf("reload cfg: %v", err)
	}
	if cfgAfter.Subscription.EffectivePTSearchMode() != "initial_then_rss" ||
		!cfgAfter.Subscription.PTFallback24hEnabled ||
		cfgAfter.Subscription.EffectivePTVerifyRSSMetadata() ||
		cfgAfter.Subscription.EffectiveFeedPollIntervalMinutes() != 10 {
		t.Fatalf("unexpected persisted PT policy: %+v", cfgAfter.Subscription)
	}
}
