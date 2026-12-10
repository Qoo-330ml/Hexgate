package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestExtractAndBuildCaddyPreheatURLSupportsStorageSTRM(t *testing.T) {
	cfg := &gcfg.Config{
		System: gcfg.SystemConfig{Host: "http://emby.local:2083"},
	}
	rawSTRM := "http://emby.local:2083/strm/api/302?storage=openlist-box&path=%2FTV%2FShow%2FS01E02.mkv"
	source := extractServer115SourceFromString(rawSTRM, standardSTRMHostForServer(cfg.System.Host))
	name, storagePath, ok := embyServerStorageFromCacheValue(source)
	if !ok || name != "openlist-box" || storagePath != "/TV/Show/S01E02.mkv" {
		t.Fatalf("unexpected extracted storage source: source=%q name=%q path=%q ok=%v", source, name, storagePath, ok)
	}

	preheatURL, host, isStorage, err := buildCaddyPreheatURL(cfg, source, "u-1")
	if err != nil {
		t.Fatalf("buildCaddyPreheatURL error: %v", err)
	}
	if !isStorage || host != "emby.local:2083" {
		t.Fatalf("expected storage preheat for host emby.local:2083, got isStorage=%v host=%q", isStorage, host)
	}
	q := preheatURL.Query()
	if q.Get("storage") != "openlist-box" || q.Get("path") != "/TV/Show/S01E02.mkv" || q.Get("UserId") != "u-1" {
		t.Fatalf("unexpected preheat query: %s", preheatURL.String())
	}

	dir := t.TempDir()
	strmFile := filepath.Join(dir, "S01E02.strm")
	if err := os.WriteFile(strmFile, []byte(rawSTRM+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cdnsourceFromSTRMFile(strmFile, cfg); got != "" {
		t.Fatalf("expected cdnsourceFromSTRMFile to skip storage STRM, got %q", got)
	}
}

func TestHandleEmbyDeletedPathDeletesWebDAVByStrmStorageParam(t *testing.T) {
	var deletedPath string
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodOptions:
			w.Header().Set("DAV", "1, 2")
			w.WriteHeader(http.StatusOK)
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Media/Movies/Dune.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength>4096</D:getcontentlength><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
		case http.MethodDelete:
			deletedPath = r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer davSrv.Close()

	dir := t.TempDir()
	strmPath := filepath.Join(dir, "Dune.strm")
	strmContent := "http://127.0.0.1:2083/strm/api/302?storage=mock-dav&path=%2FMovies%2FDune.mkv\n"
	if err := os.WriteFile(strmPath, []byte(strmContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{
			OutputDir: dir,
		},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "webdav-mock-dav",
					Name:     "mock-dav",
					Type:     "webdav",
					Category: "storage",
					Enabled:  true,
					BaseURL:  davSrv.URL + "/dav",
					RootPath: "/Media",
					Username: "alice",
					Password: "secret",
				},
			},
		},
		Emby: gcfg.EmbyConfig{
			DeleteRemote115Enabled: true,
		},
	}

	res, err := handleEmbyDeletedPath(context.Background(), cfg, strmPath)
	if err != nil {
		t.Fatalf("handleEmbyDeletedPath failed: %v", err)
	}
	if !res.LocalDeleted || !res.RemoteDeleted || res.Remote115Path != "Movies/Dune.mkv" {
		t.Fatalf("unexpected delete result: %+v", res)
	}
	if deletedPath != "/dav/Media/Movies/Dune.mkv" {
		t.Fatalf("expected WebDAV DELETE /dav/Media/Movies/Dune.mkv, got %q", deletedPath)
	}
	if _, err := os.Stat(strmPath); !os.IsNotExist(err) {
		t.Fatalf("expected local STRM file to be removed, stat err=%v", err)
	}
}

func TestBuildConfiguredAccountsIncludesActiveStorages(t *testing.T) {
	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			MainCookies: []gcfg.CookieEntry{
				{Name: "115-main", Cookie: "UID=1;CID=2;SEID=3", Enabled: true},
				{Name: "115-disabled", Cookie: "UID=2;CID=3;SEID=4", Enabled: false},
			},
		},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-alist-main", Name: "alist-main", Type: "OpenList", Category: "storage", BaseURL: "http://127.0.0.1:5244", Enabled: true},
				{ID: "webdav-nas-dav", Name: "nas-dav", Type: "webdav", Category: "storage", BaseURL: "http://127.0.0.1:8080/dav", Enabled: true},
				{ID: "webdav-off-dav", Name: "off-dav", Type: "webdav", Category: "storage", BaseURL: "http://127.0.0.1:8080/off", Enabled: false},
			},
		},
	}

	accounts := buildConfiguredAccounts(cfg)
	if len(accounts) != 3 {
		t.Fatalf("expected 3 active accounts/storages, got %d: %+v", len(accounts), accounts)
	}
	if accounts[0].Name != "115-main" || accounts[0].Type != "cookie" {
		t.Fatalf("unexpected first account: %+v", accounts[0])
	}
	if accounts[1].Name != "alist-main" || accounts[1].Type != "openlist" {
		t.Fatalf("unexpected second account: %+v", accounts[1])
	}
	if accounts[2].Name != "nas-dav" || accounts[2].Type != "webdav" {
		t.Fatalf("unexpected third account: %+v", accounts[2])
	}

	gin.SetMode(gin.TestMode)
	tmpCfgPath := filepath.Join(t.TempDir(), "config.yml")
	if err := gcfg.Save(tmpCfgPath, cfg); err != nil {
		t.Fatalf("save temp config: %v", err)
	}
	oldConfigPath := configPath
	configPath = tmpCfgPath
	defer func() { configPath = oldConfigPath }()

	router := gin.New()
	router.GET("/api/accounts", getAccounts)
	req := httptest.NewRequest(http.MethodGet, "/api/accounts", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"alist-main"`) || !strings.Contains(rec.Body.String(), `"nas-dav"`) {
		t.Fatalf("unexpected /api/accounts response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		Accounts []configuredAccountInfo `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil || len(parsed.Accounts) != 3 {
		t.Fatalf("unexpected decoded accounts: err=%v parsed=%+v", err, parsed)
	}
}
