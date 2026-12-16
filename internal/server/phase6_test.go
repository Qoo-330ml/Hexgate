package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type phase6MockPlugin struct {
	id string
}

func (p phase6MockPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          p.id,
		DisplayName: "Phase6 Sandbox Plugin",
		Version:     "2.0.0",
		APIVersion:  vfsplugin.APIVersion,
		SettingsSchema: &vfsplugin.SettingsSchema{
			Version: 1,
			Sections: []vfsplugin.SettingsSection{
				{
					ID:    "conn",
					Title: "连接与凭证",
					Fields: []vfsplugin.SchemaField{
						{Key: "base_url", Label: "服务地址", Type: "url", Required: true},
						{Key: "token", Label: "访问令牌", Type: "password", Secret: true},
						{Key: "webhook_secret", Label: "Webhook 密钥", Type: "password", Secret: true},
						{Key: "target_lib", Label: "目标媒体库", Type: "select", OptionsAction: "form_options"},
						{Key: "public_note", Label: "备注", Type: "text"},
					},
				},
			},
		},
		UIEntry: &vfsplugin.PluginUIEntry{
			Enabled:     true,
			Title:       "自定义控制台",
			EntryPath:   "index.html",
			Height:      540,
			Permissions: []string{"config:read", "config:write", "notify"},
		},
		Actions: []vfsplugin.ActionSpec{
			{ID: "ping", Title: "Ping"},
		},
	}
}

func (p phase6MockPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	return &apiTestDriver{name: cfg.Name}, nil
}

func (p phase6MockPlugin) GetFormOptions(_ context.Context, req vfsplugin.FormOptionsRequest) (*vfsplugin.FormOptionsResponse, error) {
	return &vfsplugin.FormOptionsResponse{
		OK:       true,
		FieldKey: req.FieldKey,
		Options: []vfsplugin.SchemaOption{
			{Label: "4K 电影", Value: "lib-4k", Description: "主库"},
			{Label: "动画番剧", Value: "lib-anime"},
		},
	}, nil
}

func (p phase6MockPlugin) ReadUIAsset(_ context.Context, assetPath string) (*vfsplugin.UIAsset, error) {
	switch assetPath {
	case "index.html":
		return &vfsplugin.UIAsset{
			ContentType: "text/html; charset=utf-8",
			Data:        []byte(`<!doctype html><html><body><div id="app">Sandboxed UI</div></body></html>`),
		}, nil
	default:
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "asset not found: %s", assetPath)
	}
}

func TestPhase6PluginSecretsFormOptionsTicketAndBridgeGuard(t *testing.T) {
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-phase6-plug-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })
	ln, srv, err := vfsplugin.StartUDS(sock, phase6MockPlugin{id: "phase6demo"})
	if err != nil {
		t.Fatalf("StartUDS failed: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	pluginhost.Default().RegisterSocket("phase6demo", sock)

	cfgDir := t.TempDir()
	cfgFile := filepath.Join(cfgDir, "config.yaml")
	initialCfg := &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "phase6demo-main",
					Name:     "Main Demo",
					Type:     "phase6demo",
					Category: "source",
					Enabled:  true,
					BaseURL:  "https://demo.example.com",
					Password: "top-secret-password",
					Token:    "top-secret-token",
					Extra: map[string]any{
						"webhook_secret": "whsec_live_12345",
						"public_note":    "hello-world",
					},
					HostPolicy: gcfg.PluginHostPolicy{
						QPS:           2.0,
						MaxConcurrent: 4,
					},
				},
			},
		},
	}
	raw, _ := yaml.Marshal(initialCfg)
	if err := os.WriteFile(cfgFile, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	prevCfgPath := configPath
	configPath = cfgFile
	defer func() { configPath = prevCfgPath }()

	// Use an isolated controllable ticket store clock for deterministic expiry testing.
	prevTickets := defaultPluginUITickets
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	testTickets := newPluginUITicketStore()
	testTickets.now = func() time.Time { return now }
	defaultPluginUITickets = testTickets
	defer func() { defaultPluginUITickets = prevTickets }()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/plugins/:id/ui-assets/*filepath", servePluginUIAssetHandler)
	pg := r.Group("/api/plugins")
	pg.GET("/:id/secrets/:key", getPluginSecretHandler)
	pg.POST("/:id/form-options", queryPluginFormOptionsHandler)
	pg.POST("/:id/ui-ticket", issuePluginUITicketHandler)
	pg.GET("/:id/instances/:instance_id/ui-config", getPluginUIBridgeConfigHandler)
	pg.PATCH("/:id/instances/:instance_id/ui-config", savePluginUIBridgeConfigHandler)

	// 1. On-demand secret reveal for declared secret fields
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/plugins/phase6demo/secrets/webhook_secret?instance_id=phase6demo-main", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("get secret failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}
	var secResp struct {
		HasValue bool   `json:"has_value"`
		Value    string `json:"value"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &secResp); err != nil || !secResp.HasValue || secResp.Value != "whsec_live_12345" {
		t.Fatalf("unexpected secret response: %+v err=%v", secResp, err)
	}

	// Non-secret field MUST be forbidden on /secrets/:key
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/plugins/phase6demo/secrets/public_note?instance_id=phase6demo-main", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-secret field, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Dynamic form-options query
	rec = httptest.NewRecorder()
	optReq := httptest.NewRequest(http.MethodPost, "/api/plugins/phase6demo/form-options", bytes.NewBufferString(`{"field_key":"target_lib","instance_id":"phase6demo-main"}`))
	optReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, optReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("form-options failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var optResp vfsplugin.FormOptionsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &optResp); err != nil || !optResp.OK || len(optResp.Options) != 2 {
		t.Fatalf("unexpected form-options: %+v err=%v", optResp, err)
	}

	// 3. Mint 60s one-time ui-ticket & fetch static UI asset
	rec = httptest.NewRecorder()
	tReq := httptest.NewRequest(http.MethodPost, "/api/plugins/phase6demo/ui-ticket", bytes.NewBufferString(`{"instance_id":"phase6demo-main"}`))
	tReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, tReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("issue ui-ticket failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var ticketResp struct {
		Ticket     string `json:"ticket"`
		EntryURL   string `json:"entry_url"`
		TTLSeconds int    `json:"ttl_seconds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ticketResp); err != nil || ticketResp.Ticket == "" || ticketResp.TTLSeconds != 60 {
		t.Fatalf("unexpected ticket response: %+v err=%v", ticketResp, err)
	}

	// Cross-plugin use of ticket MUST fail without consuming the original ticket
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/plugins/otherplugin/ui-assets/index.html?ticket="+ticketResp.Ticket, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for cross-plugin ticket, got %d", rec.Code)
	}

	// First valid fetch succeeds with strict CSP headers
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ticketResp.EntryURL, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sandboxed UI") {
		t.Fatalf("serve ui-asset failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "connect-src 'none'") || !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("missing strict CSP headers: %q", csp)
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff/no-referrer headers")
	}

	// Replay of the exact same ticket MUST fail (strictly single-use)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ticketResp.EntryURL, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on single-use ticket replay, got %d", rec.Code)
	}

	// Ticket expiry (>60s) MUST fail
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/plugins/phase6demo/ui-ticket", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("issue 2nd ticket failed: code=%d", rec.Code)
	}
	var ticket2 struct {
		EntryURL string `json:"entry_url"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ticket2)
	now = now.Add(61 * time.Second)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ticket2.EntryURL, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired ticket, got %d", rec.Code)
	}

	// 4. Bridge ui-config GET masks secrets
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/plugins/phase6demo/instances/phase6demo-main/ui-config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("get ui-config failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "top-secret-password") || strings.Contains(rec.Body.String(), "whsec_live_12345") {
		t.Fatalf("ui-config leaked raw secrets: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), pluginSecretMaskSentinel) {
		t.Fatalf("expected masked sentinel in ui-config: %s", rec.Body.String())
	}

	// 5. Bridge ui-config PATCH MUST forbid mutating enabled / host_policy / permissions
	forbiddenPayloads := []string{
		`{"enabled":false}`,
		`{"host_policy":{"qps":999}}`,
		`{"permissions":["admin"]}`,
		`{"extra":{"enabled":false}}`,
		`{"id":"hijacked"}`,
	}
	for _, payload := range forbiddenPayloads {
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/plugins/phase6demo/instances/phase6demo-main/ui-config", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for forbidden bridge payload %s, got %d body=%s", payload, rec.Code, rec.Body.String())
		}
	}

	// 6. Valid Bridge ui-config PATCH updates allowed fields while preserving masked secrets & enabled state
	rec = httptest.NewRecorder()
	patchBody := `{"base_url":"https://updated.example.com","password":"••••••••","extra":{"webhook_secret":"••••••••","public_note":"updated-note"}}`
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/plugins/phase6demo/instances/phase6demo-main/ui-config", bytes.NewBufferString(patchBody))
	patchReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, patchReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid patch ui-config failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	reloaded, err := gcfg.Load(cfgFile)
	if err != nil {
		t.Fatalf("reload config failed: %v", err)
	}
	inst := reloaded.Plugins.Instances[0]
	if !inst.Enabled || inst.BaseURL != "https://updated.example.com" {
		t.Fatalf("unexpected updated instance: %+v", inst)
	}
	if inst.Password != "top-secret-password" || inst.Extra["webhook_secret"] != "whsec_live_12345" {
		t.Fatalf("masked secrets were overwritten instead of preserved: pwd=%q extra=%+v", inst.Password, inst.Extra)
	}
	if inst.Extra["public_note"] != "updated-note" {
		t.Fatalf("public_note was not updated: %+v", inst.Extra)
	}
}
