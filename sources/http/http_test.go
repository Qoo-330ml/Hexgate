package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestHTTPJSONTemplateSearchAndFieldMap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "my-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("tmdb_id") != "693134" {
			t.Errorf("unexpected tmdb_id query: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"payload": map[string]any{
				"records": []map[string]any{
					{
						"slug":       "rec-1",
						"res_title":  "Dune Part Two 2024 2160p WEB-DL",
						"share_link": "https://115.com/s/sw3xyz999?password=k1m2",
						"pan":        "115",
						"meta":       map[string]any{"tmdb": 693134},
					},
				},
			},
		})
	}))
	defer srv.Close()

	plug := &HTTPJSONSourcePlugin{}
	inst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "http-hdhive",
		Name:    "Custom API",
		Type:    "http",
		BaseURL: srv.URL,
		Token:   "my-key",
		Extra: map[string]any{
			"auth_header":    "X-API-Key",
			"auth_prefix":    "",
			"search_path":    "/v1/search?q={query}&tmdb_id={tmdb_id}",
			"items_path":     "payload.records",
			"field_map_json": `{"external_id":"slug","title":"res_title","url":"share_link","provider":"pan","tmdb_id":"meta.tmdb"}`,
		},
	})
	if err != nil {
		t.Fatalf("build instance: %v", err)
	}
	res, err := inst.(vfsplugin.SourceSearcher).SearchSources(context.Background(), vfsplugin.SourceSearchRequest{
		Query:  "Dune",
		TMDBID: 693134,
	})
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(res.Items))
	}
	it := res.Items[0]
	if it.ExternalID != "rec-1" || it.TMDBID != 693134 || it.Provider != "115" || it.ReceiveCode != "k1m2" {
		t.Fatalf("unexpected mapped item: %+v", it)
	}
}
