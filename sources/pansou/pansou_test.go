package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestPanSouSearchAndDiagnose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/api/search":
			if r.Header.Get("Authorization") != "Bearer secret-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"merged_by_type": map[string]any{
						"115": []map[string]any{
							{
								"url":      "https://115cdn.com/s/sw3abc123?password=z9x8",
								"note":     "沙丘2 Dune Part Two 2024 2160p REMUX",
								"source":   "tg:share115",
								"datetime": "2026-10-01T12:00:00Z",
							},
						},
						"quark": []map[string]any{
							{
								"url":      "https://pan.quark.cn/s/abcdef123456",
								"password": "q1w2",
								"note":     "沙丘2 2024 4K HDR",
								"source":   "tg:quark4k",
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &PanSouPlugin{}
	inst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pansou-test",
		Name:    "Local PanSou",
		Type:    "pansou",
		BaseURL: srv.URL,
		Token:   "secret-tok",
	})
	if err != nil {
		t.Fatalf("build instance: %v", err)
	}
	src := inst.(vfsplugin.SourceSearcher)
	res, err := src.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Query: "沙丘2"})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(res.Items))
	}
	found115 := false
	for _, it := range res.Items {
		if it.Provider == "115" {
			found115 = true
			if it.ReceiveCode != "z9x8" {
				t.Fatalf("expected receive_code z9x8, got %q", it.ReceiveCode)
			}
			if it.SourceKind != "cloud_share" {
				t.Fatalf("expected cloud_share, got %q", it.SourceKind)
			}
		}
	}
	if !found115 {
		t.Fatalf("expected 115 item in results: %+v", res.Items)
	}

	diag, err := inst.(vfsplugin.SourceDiagnoser).DiagnoseSource(context.Background())
	if err != nil || !diag.OK || diag.SampleCount != 2 {
		t.Fatalf("unexpected diagnose result: diag=%+v err=%v", diag, err)
	}
}
