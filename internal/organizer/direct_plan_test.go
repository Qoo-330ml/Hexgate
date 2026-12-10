package organizer

import (
	"context"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestPlanDirectTargets_TVWithCategoryAndExtrasSkip(t *testing.T) {
	season3 := 3
	plan, err := PlanDirectTargets(context.Background(), DirectTargetInput{
		Task: gcfg.OrganizerTask{
			Name:           "识别整理",
			TaskType:       "cloud",
			TVDestPath:     "video/每日更新/tv",
			TVNamingFields: []string{"quality", "source", "video_codec", "audio_codec", "release_group"},
		},
		TVPolicy: gcfg.CategoryPolicy{
			{Name: "日韩动漫", GenreIDs: "16", OriginCountry: "JP"},
			{Name: "国产剧", OriginCountry: "CN"},
		},
		MediaType:  "tv",
		TMDBID:     94664,
		Title:      "无职转生～到了异世界就拿出真本事～",
		Year:       2021,
		SeasonHint: &season3,
		Match: &TMDBMatch{
			ID:               94664,
			Type:             "tv",
			Title:            "无职转生～到了异世界就拿出真本事～",
			Year:             2021,
			GenreIDs:         []int{16, 10759},
			OriginCountry:    []string{"JP"},
			OriginalLanguage: "ja",
		},
		Files: []string{
			"/media/downloads/video/show/Mushoku.Tensei.Jobless.Reincarnation.S03E08.2026.1080p.CR.WEB-DL.H.264.AAC-FROGWeb.mkv",
			"/media/downloads/video/show/Mushoku.Tensei.NCOP.1080p.mkv",
		},
	})
	if err != nil {
		t.Fatalf("PlanDirectTargets failed: %v", err)
	}
	if plan.RemoteRoot != "video/每日更新/tv" {
		t.Fatalf("RemoteRoot = %q", plan.RemoteRoot)
	}
	if len(plan.Files) != 2 {
		t.Fatalf("len(Files) = %d, want 2", len(plan.Files))
	}

	ep := plan.Files[0]
	if ep.Skip {
		t.Fatalf("expected S03E08 not to be skipped")
	}
	wantDir := "video/每日更新/tv/日韩动漫/无职转生～到了异世界就拿出真本事～ (2021)/Season 3"
	if ep.RemoteDir != wantDir {
		t.Fatalf("RemoteDir = %q, want %q", ep.RemoteDir, wantDir)
	}
	if !strings.HasPrefix(ep.RemoteFileName, "无职转生～到了异世界就拿出真本事～ - S03E08") || !strings.HasSuffix(ep.RemoteFileName, ".mkv") {
		t.Fatalf("unexpected RemoteFileName = %q", ep.RemoteFileName)
	}
	if !strings.HasPrefix(ep.StageRelPath, "日韩动漫/无职转生～到了异世界就拿出真本事～ (2021)/Season 3/") {
		t.Fatalf("unexpected StageRelPath = %q", ep.StageRelPath)
	}
	if ep.Season != 3 || ep.Episode != 8 {
		t.Fatalf("got S%02dE%02d, want S03E08", ep.Season, ep.Episode)
	}

	extra := plan.Files[1]
	if !extra.Skip {
		t.Fatalf("expected NCOP extra to be skipped")
	}
}

func TestPlanDirectTargets_MovieAndFallbackOnMissingTMDBForCategoryPolicy(t *testing.T) {
	// Without TMDB API key and with a country-dependent policy, PlanDirectTargets must return error
	// so caller falls back safely instead of uploading into the wrong category folder.
	_, err := PlanDirectTargets(context.Background(), DirectTargetInput{
		Task: gcfg.OrganizerTask{
			MovieDestPath: "video/每日更新/movie",
		},
		MoviePolicy: gcfg.CategoryPolicy{
			{Name: "华语电影", OriginalLanguage: "zh"},
			{Name: "外语电影"},
		},
		MediaType: "movie",
		TMDBID:    12345,
		Title:     "测试电影",
		Year:      2025,
		Files:     []string{"/media/downloads/video/test.2025.2160p.mkv"},
	})
	if err == nil {
		t.Fatalf("expected error when category policy requires TMDB metadata but API key is missing")
	}

	// With resolved TMDB match, movie target is planned cleanly.
	plan, err := PlanDirectTargets(context.Background(), DirectTargetInput{
		Task: gcfg.OrganizerTask{
			MovieDestPath:     "video/每日更新/movie",
			MovieNamingFields: []string{"quality", "video_codec"},
		},
		MoviePolicy: gcfg.CategoryPolicy{
			{Name: "华语电影", OriginalLanguage: "zh"},
			{Name: "外语电影"},
		},
		MediaType: "movie",
		TMDBID:    12345,
		Title:     "测试电影",
		Year:      2025,
		Match: &TMDBMatch{
			ID:               12345,
			Type:             "movie",
			Title:            "测试电影",
			Year:             2025,
			OriginalLanguage: "zh",
		},
		Files: []string{"/media/downloads/video/Test.Movie.2025.2160p.H265.mkv"},
	})
	if err != nil {
		t.Fatalf("PlanDirectTargets movie failed: %v", err)
	}
	if len(plan.Files) != 1 {
		t.Fatalf("len(Files) = %d", len(plan.Files))
	}
	got := plan.Files[0]
	wantDir := "video/每日更新/movie/华语电影/测试电影 (2025)"
	if got.RemoteDir != wantDir {
		t.Fatalf("RemoteDir = %q, want %q", got.RemoteDir, wantDir)
	}
	if got.RemoteFileName != "测试电影 (2025) - 2160p - HEVC.mkv" {
		t.Fatalf("RemoteFileName = %q", got.RemoteFileName)
	}
}
