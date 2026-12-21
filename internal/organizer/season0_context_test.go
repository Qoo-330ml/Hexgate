package organizer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchSubscriptionDetails_IncludesNonEmptySeason0(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tv/86031"):
			_, _ = w.Write([]byte(`{
				"id": 86031,
				"name": "石纪元",
				"original_name": "Dr.STONE",
				"first_air_date": "2019-07-05",
				"original_language": "ja",
				"status": "Returning Series",
				"seasons": [
					{"season_number": 0, "name": "特别篇", "air_date": "2022-07-10", "episode_count": 3},
					{"season_number": 1, "name": "新石纪", "air_date": "2019-07-05", "episode_count": 24}
				]
			}`))
		case strings.HasSuffix(r.URL.Path, "/tv/86031/season/0"):
			_, _ = w.Write([]byte(`{
				"episodes": [
					{"episode_number": 1, "name": "SP1", "air_date": "2022-07-10"},
					{"episode_number": 2, "name": "SP2", "air_date": "2022-07-11"},
					{"episode_number": 3, "name": "石纪元 龙水", "air_date": "2022-07-10"}
				]
			}`))
		case strings.HasSuffix(r.URL.Path, "/tv/86031/season/1"):
			_, _ = w.Write([]byte(`{
				"episodes": [
					{"episode_number": 1, "name": "Stone World", "air_date": "2019-07-05"}
				]
			}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	oldHosts := tmdbAPIHosts
	tmdbAPIHosts = []string{srv.URL}
	defer func() { tmdbAPIHosts = oldHosts }()

	client := NewTMDBClient("test-key", "zh-CN", "CN")

	details, err := client.FetchSubscriptionDetails(context.Background(), "tv", 86031)
	if err != nil {
		t.Fatalf("FetchSubscriptionDetails failed: %v", err)
	}
	if len(details.Seasons) != 2 {
		t.Fatalf("expected 2 seasons (S00 + S01), got %d: %+v", len(details.Seasons), details.Seasons)
	}
	if details.Seasons[0].SeasonNumber != 0 || len(details.Seasons[0].Episodes) != 3 {
		t.Fatalf("expected Season 0 with 3 episodes, got %+v", details.Seasons[0])
	}
	if details.Seasons[1].SeasonNumber != 1 {
		t.Fatalf("expected Season 1 second, got %+v", details.Seasons[1])
	}
}

func TestValidateLockedPlanTree_Season0Lock(t *testing.T) {
	season0 := 0
	mediaExts := map[string]bool{".mkv": true}
	ctxS00 := MediaContext{
		Mode:         MediaIdentityLocked,
		MediaType:    "tv",
		TMDBID:       86031,
		SeasonNumber: &season0,
	}

	// Explicit S00E03 passes when locked to Season 0.
	rootOK := &treeNode{
		Name:  "root",
		IsDir: true,
		Children: []*treeNode{
			{Name: "石纪元 - S00E03 - 2160p.mkv"},
		},
	}
	if err := validateLockedPlanTree(rootOK, mediaExts, ctxS00); err != nil {
		t.Fatalf("expected S00E03 to pass Season 0 lock, got error: %v", err)
	}

	// Explicit S01E03 is rejected when locked to Season 0.
	rootMismatch := &treeNode{
		Name:  "root",
		IsDir: true,
		Children: []*treeNode{
			{Name: "石纪元 - S01E03 - 2160p.mkv"},
		},
	}
	if err := validateLockedPlanTree(rootMismatch, mediaExts, ctxS00); err == nil {
		t.Fatalf("expected S01E03 to be rejected when locked to Season 0")
	}

	// applySeasonFallback falls back to Season 0 with SeasonExplicit when locked to Season 0.
	node := &treeNode{Name: "石纪元 - E03.mkv"}
	parsed := ParseMediaName(node.Name)
	got := applySeasonFallback(node, parsed, ctxS00)
	if got.Season != 0 || !got.SeasonExplicit {
		t.Fatalf("expected fallback Season=0 SeasonExplicit=true, got Season=%d SeasonExplicit=%v", got.Season, got.SeasonExplicit)
	}
}
