package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestSourcePluginUDSLifecycleSearchAndDiagnose(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/api/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"merged_by_type": map[string]any{
						"115": []map[string]any{
							{
								"url":  "https://115cdn.com/s/sw3e2etest?password=a1b2",
								"note": "三体 2023 S01 2160p HDR10",
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	runDir, err := os.MkdirTemp("/tmp", "hg-src-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	mgr := NewManager(Options{RunDir: runDir})
	defer mgr.StopAll()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := vfsplugin.InstanceConfig{
		ID:      "pansou-e2e",
		Name:    "PanSou E2E",
		Type:    "pansou",
		Enabled: true,
		BaseURL: upstream.URL,
	}

	samples, manifest, err := mgr.TestEphemeralInstance(ctx, cfg)
	if err != nil {
		t.Fatalf("TestEphemeralInstance failed: %v", err)
	}
	if manifest.NormalizedCategory() != vfsplugin.CategorySource {
		t.Fatalf("expected source category, got %q", manifest.NormalizedCategory())
	}
	if samples != 1 {
		t.Fatalf("expected 1 sample from diagnose, got %d", samples)
	}

	srcCli, err := mgr.AcquireSourceClient(cfg, HostPolicy{MinIntervalSec: 0.01, JitterRatio: 0.1})
	if err != nil {
		t.Fatalf("AcquireSourceClient failed: %v", err)
	}
	res, err := srcCli.SearchSources(ctx, vfsplugin.SourceSearchRequest{Query: "三体"})
	if err != nil {
		t.Fatalf("SearchSources failed: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].Provider != "115" || res.Items[0].ReceiveCode != "a1b2" {
		t.Fatalf("unexpected source items: %+v", res.Items)
	}
	diag, err := srcCli.DiagnoseSource(ctx)
	if err != nil || !diag.OK || diag.SampleCount != 1 {
		t.Fatalf("unexpected diagnose response: diag=%+v err=%v", diag, err)
	}
}
