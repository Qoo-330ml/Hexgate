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

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"gopkg.in/yaml.v3"
)

type apiTestDriver struct{ name string }

func (d *apiTestDriver) Kind() vfsplugin.Kind               { return "mockplug" }
func (d *apiTestDriver) AccountName() string                { return d.name }
func (d *apiTestDriver) LoginCheck(_ context.Context) error { return nil }
func (d *apiTestDriver) List(_ context.Context, _ string) ([]vfsplugin.Entry, error) {
	return []vfsplugin.Entry{{ID: "/Movie", Name: "Movie", Path: "/Movie", IsDir: true}}, nil
}
func (d *apiTestDriver) StatByPath(_ context.Context, p string) (*vfsplugin.Entry, error) {
	return &vfsplugin.Entry{ID: p, Name: filepath.Base(p), Path: p}, nil
}
func (d *apiTestDriver) StatByID(_ context.Context, id string) (*vfsplugin.Entry, error) {
	return &vfsplugin.Entry{ID: id, Name: filepath.Base(id), Path: id}, nil
}
func (d *apiTestDriver) MakeDir(_ context.Context, parent, name string) (*vfsplugin.Entry, error) {
	return &vfsplugin.Entry{ID: parent + "/" + name, Name: name, Path: parent + "/" + name, IsDir: true}, nil
}
func (d *apiTestDriver) Move(_ context.Context, _ string, _ ...string) error { return nil }
func (d *apiTestDriver) Copy(_ context.Context, _ string, _ ...string) error { return nil }
func (d *apiTestDriver) Rename(_ context.Context, _, _ string) error         { return nil }
func (d *apiTestDriver) Delete(_ context.Context, _ ...string) error         { return nil }
func (d *apiTestDriver) ResolveStream(_ context.Context, ref, _ string) (*vfsplugin.StreamResolution, error) {
	return &vfsplugin.StreamResolution{URL: "https://cdn.example.com" + ref, Mode: vfsplugin.StreamModeRedirect}, nil
}
func (d *apiTestDriver) ExecuteAction(_ context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	return &vfsplugin.ActionResponse{OK: true, Message: "ok:" + actionID, Data: params}, nil
}

type apiTestPlugin struct{}

func (apiTestPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          "mockplug",
		DisplayName: "Mock Plugin",
		Version:     "1.0.0",
		APIVersion:  vfsplugin.APIVersion,
		DefaultPolicy: &vfsplugin.HostPolicyDefaults{
			APIQPS:        3,
			DownloadQPS:   2,
			MaxConcurrent: 5,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{Key: "token", Label: "Token", Type: "password", Required: true},
			},
		},
		AuthFlows: []vfsplugin.AuthFlowSpec{{ID: "oauth", Title: "OAuth", Kind: "oauth"}},
		Actions:   []vfsplugin.ActionSpec{{ID: "ping", Title: "Ping"}},
	}
}

func (apiTestPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	return &apiTestDriver{name: cfg.Name}, nil
}

func (apiTestPlugin) StartAuthFlow(_ context.Context, flowID string, _ map[string]any) (*vfsplugin.AuthStartResponse, error) {
	return &vfsplugin.AuthStartResponse{SessionID: "sess-1", Status: "pending", AuthURL: "https://example.com/" + flowID}, nil
}

func (apiTestPlugin) PollAuthFlow(_ context.Context, _ string, sessionID string) (*vfsplugin.AuthStatusResponse, error) {
	return &vfsplugin.AuthStatusResponse{SessionID: sessionID, Status: "completed", Result: map[string]any{"token": "fresh"}}, nil
}

func (apiTestPlugin) ExecutePluginAction(_ context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	return &vfsplugin.ActionResponse{OK: true, Message: "plugin:" + actionID, Data: params}, nil
}

func TestPluginManagementEndpoints(t *testing.T) {
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-srv-plug-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	ln, srv, err := vfsplugin.StartUDS(sock, apiTestPlugin{})
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	pluginhost.Default().RegisterSocket("mockplug", sock)

	cfgDir := t.TempDir()
	cfgFile := filepath.Join(cfgDir, "config.yaml")
	raw, _ := yaml.Marshal(&gcfg.Config{})
	if err := os.WriteFile(cfgFile, raw, 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	prevCfgPath := configPath
	configPath = cfgFile
	defer func() { configPath = prevCfgPath }()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	pluginsGroup := r.Group("/api/plugins")
	pluginsGroup.GET("", listPluginsHandler)
	pluginsGroup.POST("/:id/instances", upsertPluginInstanceHandler)
	pluginsGroup.PUT("/:id/instances/:instance_id", upsertPluginInstanceHandler)
	pluginsGroup.DELETE("/:id/instances/:instance_id", deletePluginInstanceHandler)
	pluginsGroup.POST("/:id/instances/test", testPluginInstanceHandler)
	pluginsGroup.POST("/:id/auth/:flow/start", startPluginAuthFlowHandler)
	pluginsGroup.GET("/:id/auth/:flow/status", pollPluginAuthFlowHandler)
	pluginsGroup.POST("/:id/actions/:action", executePluginLevelActionHandler)
	pluginsGroup.POST("/:id/instances/:instance_id/actions/:action", executePluginActionHandler)

	// 1. Upsert instance with host-level QPS + BoundEmbyUsers
	body := `{"name":"mock-1","type":"mockplug","enabled":true,"token":"abc","host_policy":{"qps":2.5,"download_qps":1.2,"max_concurrent":3,"bound_emby_users":[{"id":"u1","name":"Alice"}]}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/plugins/mockplug/instances", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. List plugins + instances
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/plugins", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list plugins failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Plugins   []pluginhost.PluginDescriptor `json:"plugins"`
		Instances []gcfg.PluginInstance         `json:"instances"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list failed: %v", err)
	}
	if len(listResp.Instances) != 1 || listResp.Instances[0].HostPolicy.QPS != 2.5 || listResp.Instances[0].HostPolicy.BoundEmbyUsers[0].ID != "u1" {
		t.Fatalf("unexpected instances in list: %+v", listResp.Instances)
	}

	// 3. Test ephemeral connection
	rec = httptest.NewRecorder()
	testReq := httptest.NewRequest(http.MethodPost, "/api/plugins/mockplug/instances/test", bytes.NewBufferString(body))
	testReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, testReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("test instance failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Execute Auth flow & Action
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/plugins/mockplug/auth/oauth/start", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("auth start failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/plugins/mockplug/auth/oauth/status?session_id=sess-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("auth poll failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	actReq := httptest.NewRequest(http.MethodPost, "/api/plugins/mockplug/instances/mockplug-mock-1/actions/ping", bytes.NewBufferString(`{"params":{"check":true}}`))
	actReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, actReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("execute action failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	plugActReq := httptest.NewRequest(http.MethodPost, "/api/plugins/mockplug/actions/global_ping", bytes.NewBufferString(`{"params":{"scope":"global"}}`))
	plugActReq.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, plugActReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "plugin:global_ping") {
		t.Fatalf("execute plugin-level action failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	cookieCfg := &gcfg.Config{}
	cookieCfg.Cookies.MainCookies = []gcfg.CookieEntry{{Name: "main-1", Cookie: "UID=1; CID=2; SEID=3; KID=4", Enabled: true}}
	if rpcCfg, ok := find115CookieRPCConfig(cookieCfg, "main-1"); !ok || rpcCfg.Token == "" {
		t.Fatalf("find115CookieRPCConfig failed: ok=%v cfg=%+v", ok, rpcCfg)
	}

	// 5. Delete instance
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/plugins/mockplug/instances/mockplug-mock-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete instance failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
