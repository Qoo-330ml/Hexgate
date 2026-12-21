package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestHandlePluginOAuthCallbackPersistsSchemaFields(t *testing.T) {
	gin.SetMode(gin.TestMode)

	oldCfgPath := configPath
	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	configPath = tmpCfg
	t.Cleanup(func() { configPath = oldCfgPath })

	cfg := &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "oauthdemo-main",
					Name:     "演示 OAuth 源",
					Category: "source",
					Type:     "oauthdemo",
					Enabled:  false, // keep false so test won't dial live UDS client
					Extra:    map[string]any{"channel": "default"},
				},
			},
		},
	}
	if err := gcfg.Save(tmpCfg, cfg); err != nil {
		t.Fatalf("save config failed: %v", err)
	}

	manifest := &vfsplugin.Manifest{
		ID:          "oauthdemo",
		DisplayName: "演示 OAuth 插件",
		AuthFlows: []vfsplugin.AuthFlowSpec{
			{
				ID:             "oauth_login",
				Title:          "一键登录",
				Kind:           "oauth",
				CallbackAction: "finish_oauth",
			},
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{Key: "channel", Type: "select"},
				{Key: "channel_access_token", Type: "password", Secret: true},
				{Key: "channel_account_label", Type: "text"},
			},
		},
	}

	var gotAction string
	var gotParams map[string]any
	r := gin.New()
	handler := func(c *gin.Context) {
		act, disp, ok := resolvePluginOAuthCallbackAction(manifest)
		if !ok {
			t.Fatalf("expected oauth action resolved")
		}
		handlePluginOAuthCallbackWithExec(c, "oauthdemo", disp, act, manifest, func(_ context.Context, _ string, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
			gotAction = actionID
			gotParams = params
			return &vfsplugin.ActionResponse{
				OK:      true,
				Message: "授权完成",
				Data: map[string]any{
					"instance_id": "oauthdemo-main",
					"persist_extra": map[string]any{
						"channel_access_token":  "tok-secret-123",
						"channel_account_label": "DemoUser (500 积分)",
						"unlisted_ignored_key":  "must-be-filtered",
						"_internal":             "must-be-filtered",
					},
				},
			}, nil
		})
	}
	r.GET("/api/plugins/:id/oauth/callback", handler)
	r.GET("/api/plugins/:id/oauth/callback/:session_id", handler)

	// Test path with session_id
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/plugins/oauthdemo/oauth/callback/sess-99?code=abc&state=st1", nil)
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "演示 OAuth 插件 账号授权成功") {
		t.Fatalf("expected plugin display name in html, got: %s", rec.Body.String())
	}
	if gotAction != "finish_oauth" {
		t.Fatalf("expected action finish_oauth, got %q", gotAction)
	}
	if extraStringValue(gotParams, "session_id") != "sess-99" || extraStringValue(gotParams, "code") != "abc" {
		t.Fatalf("unexpected callback params: %+v", gotParams)
	}

	reloaded, err := gcfg.Load(tmpCfg)
	if err != nil {
		t.Fatalf("reload config failed: %v", err)
	}
	inst := reloaded.FindPluginInstanceAny("oauthdemo-main")
	if inst == nil {
		t.Fatalf("instance missing after reload")
	}
	if extraStringValue(inst.Extra, "channel_access_token") != "tok-secret-123" {
		t.Fatalf("expected persisted token, got %+v", inst.Extra)
	}
	if extraStringValue(inst.Extra, "channel_account_label") != "DemoUser (500 积分)" {
		t.Fatalf("expected persisted account label, got %+v", inst.Extra)
	}
	if _, leaked := inst.Extra["unlisted_ignored_key"]; leaked {
		t.Fatalf("unexpected non-schema key persisted into Extra")
	}

	// Test path without :session_id (required by strict callback providers)
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/api/plugins/oauthdemo/oauth/callback?state=st2&token=tk-2", nil)
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for root callback path, got %d", rec2.Code)
	}
	if extraStringValue(gotParams, "access_token") != "tk-2" {
		t.Fatalf("expected token alias mapped to access_token, got %+v", gotParams)
	}
}
