package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestSourceOrderAndDeleteHexPoolEndpoints(t *testing.T) {
	cfgDir := t.TempDir()
	cfgFile := filepath.Join(cfgDir, "config.yaml")
	initialCfg := &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "tg-1", Name: "TG", Type: "tg", Category: "source", Enabled: true},
				{ID: "pt-mteam", Name: "M-Team", Type: "pt", Category: "source", Enabled: true},
			},
		},
		HexPool: gcfg.HexPoolConfig{
			Enabled:        true,
			PoolURL:        "https://pool.example.com",
			NodeID:         "node-1",
			NodeToken:      "tok-1",
			ApplySecret:    "sec-1",
			ApprovalStatus: "approved",
		},
	}
	raw, _ := yaml.Marshal(initialCfg)
	if err := os.WriteFile(cfgFile, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	prevCfgPath := configPath
	prevConfig := config
	configPath = cfgFile
	config = initialCfg
	defer func() {
		configPath = prevCfgPath
		config = prevConfig
	}()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/sources/order", getSourceOrderHandler)
	r.PUT("/api/sources/order", updateSourceOrderHandler)
	r.DELETE("/api/hexpool/connection", deleteHexPoolConnectionHandler)

	// 1. PUT /api/sources/order persists normalized order and reorders instances.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/sources/order", bytes.NewBufferString(`{"source_ids":["pt-mteam","hexpool_rapid","tg-1"]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/sources/order failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var putResp struct {
		OK          bool     `json:"ok"`
		SourceOrder []string `json:"source_order"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("decode putResp: %v", err)
	}
	if !reflect.DeepEqual(putResp.SourceOrder, []string{"pt-mteam", "hexpool", "tg-1"}) {
		t.Fatalf("putResp.SourceOrder = %v", putResp.SourceOrder)
	}

	// 2. GET /api/sources/order returns saved order.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sources/order", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/sources/order failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var getResp struct {
		SourceOrder []string `json:"source_order"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("decode getResp: %v", err)
	}
	if !reflect.DeepEqual(getResp.SourceOrder, []string{"pt-mteam", "hexpool", "tg-1"}) {
		t.Fatalf("getResp.SourceOrder = %v", getResp.SourceOrder)
	}

	// 3. DELETE /api/hexpool/connection clears credentials and removes hexpool from source_order.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/hexpool/connection", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/hexpool/connection failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	reloaded, err := gcfg.Load(cfgFile)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if reloaded.HexPool.Enabled || reloaded.HexPool.PoolURL != "" || reloaded.HexPool.NodeID != "" || reloaded.HexPool.NodeToken != "" || reloaded.HexPool.ApprovalStatus != "" {
		t.Fatalf("expected HexPool connection fields cleared, got %+v", reloaded.HexPool)
	}
	if !reflect.DeepEqual(reloaded.Subscription.SourceOrder, []string{"pt-mteam", "tg-1"}) {
		t.Fatalf("expected hexpool removed from SourceOrder, got %v", reloaded.Subscription.SourceOrder)
	}
}

func TestActiveSearchRespectsGlobalSourceOrder(t *testing.T) {
	cfg := &gcfg.Config{}
	cfg.HexPool.Enabled = true
	cfg.HexPool.PoolURL = "https://pool.example.com"
	cfg.HexPool.NodeToken = "secret-token"
	cfg.Subscription.SourceOrder = []string{"tmdb-1", "hexpool", "pansou-1"}

	deps := &sourceSearchDeps{
		cfg: cfg,
		sources: &stubSearchSourceCatalog{
			sources: []subscription.SourceInstanceDescriptor{
				{ID: "pansou-1", Name: "PanSou", PluginType: "pansou", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
				{ID: "tmdb-1", Name: "TMDB Source", PluginType: "tmdbsrc", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
			},
			results: map[string]*vfsplugin.SourceItemsResponse{
				"pansou-1": {
					Items: []vfsplugin.SourceItem{
						{
							SourceKind:  "cloud_share",
							Provider:    "115",
							Title:       "Interstellar.2014.2160p.WEB-DL.mkv",
							DownloadURL: "https://115cdn.com/s/ps1",
							TMDBID:      157336,
						},
					},
				},
				"tmdb-1": {
					Items: []vfsplugin.SourceItem{
						{
							SourceKind:  "cloud_share",
							Provider:    "115",
							Title:       "Interstellar.2014.1080p.WEB-DL.mkv",
							DownloadURL: "https://115cdn.com/s/d1",
							TMDBID:      157336,
						},
					},
				},
			},
		},
		downloaders: &stubSearchDownloaderCatalog{},
		delivery: &stubSearchDelivery{
			hexpoolItems: []vfsplugin.SourceItem{
				{
					SourceKind: "hexpool_rapid",
					Provider:   "115",
					ExternalID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					SHA1:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					Title:      "Interstellar.2014.2160p.REMUX.mkv",
					TMDBID:     157336,
					SizeBytes:  10 << 30,
				},
			},
		},
	}

	r := newSourceSearchTestRouter(t, deps)

	// 1. /api/sources/search-meta returns sources sorted by global order + source_order.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sources/search-meta", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("search-meta failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var metaResp struct {
		Sources []struct {
			ID string `json:"id"`
		} `json:"sources"`
		SourceOrder []string `json:"source_order"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &metaResp); err != nil {
		t.Fatalf("decode metaResp: %v", err)
	}
	if len(metaResp.Sources) != 2 || metaResp.Sources[0].ID != "tmdb-1" || metaResp.Sources[1].ID != "pansou-1" {
		t.Fatalf("expected meta sources ordered [tmdb-1 pansou-1], got %+v", metaResp.Sources)
	}
	if !reflect.DeepEqual(metaResp.SourceOrder, []string{"tmdb-1", "hexpool", "pansou-1"}) {
		t.Fatalf("metaResp.SourceOrder = %v", metaResp.SourceOrder)
	}

	// 2. /api/sources/search returns source_stats & items ordered by global SourceOrder.
	body := `{"query":"Interstellar","tmdb_id":157336,"kind":"movie","year":2014,"include_hexpool":true}`
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/sources/search", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("search failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var searchResp struct {
		SourceStats []struct {
			SourceID string `json:"source_id"`
		} `json:"source_stats"`
		Items []struct {
			SourceInstanceID string `json:"source_instance_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("decode searchResp: %v", err)
	}
	var statIDs []string
	for _, st := range searchResp.SourceStats {
		statIDs = append(statIDs, st.SourceID)
	}
	if !reflect.DeepEqual(statIDs, []string{"tmdb-1", "hexpool", "pansou-1"}) {
		t.Fatalf("source_stats order = %v, want [tmdb-1 hexpool pansou-1]", statIDs)
	}
	var itemSourceIDs []string
	for _, it := range searchResp.Items {
		itemSourceIDs = append(itemSourceIDs, it.SourceInstanceID)
	}
	if !reflect.DeepEqual(itemSourceIDs, []string{"tmdb-1", "hexpool", "pansou-1"}) {
		t.Fatalf("items source order = %v, want [tmdb-1 hexpool pansou-1]", itemSourceIDs)
	}
}
