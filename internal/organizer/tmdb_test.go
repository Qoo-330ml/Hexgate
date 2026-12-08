package organizer

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestTMDBSearchCachesNoMatch(t *testing.T) {
	var requests int32
	client := NewTMDBClient("api-key", "zh-CN", "CN")
	client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&requests, 1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"results":[]}`)),
		}, nil
	})

	for i := 0; i < 2; i++ {
		_, err := client.SearchTV(context.Background(), "The Ultimate Master of War", 2008)
		if err == nil {
			t.Fatal("expected no-match error")
		}
	}

	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Fatalf("got %d TMDB requests, want 2", got)
	}
}

func TestTMDBTitleCandidatesStripCJKTrailingSeasonNumber(t *testing.T) {
	got := tmdbTitleCandidates("双世宠妃3")
	want := []string{"双世宠妃3", "双世宠妃"}
	for _, candidate := range want {
		found := false
		for _, item := range got {
			if item == candidate {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("candidates %v missing %q", got, candidate)
		}
	}
}

func TestTMDBTitleCandidatesStripCJKTrailingEditionYearWithoutAliases(t *testing.T) {
	got := tmdbTitleCandidates("歌手2026")
	want := []string{"歌手2026", "歌手"}
	if len(got) != len(want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %#v, want %#v", got, want)
		}
	}
}

func TestTMDBSearchMovieIncludesClassificationMetadata(t *testing.T) {
	client := NewTMDBClient("api-key", "zh-CN", "CN")
	client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{}`
		switch req.URL.Path {
		case "/3/search/movie":
			body = `{"results":[{"id":10,"title":"Test Movie","release_date":"2024-01-02","vote_average":8,"popularity":9}]}`
		case "/3/movie/10":
			body = `{"id":10,"title":"测试电影","original_language":"zh","release_date":"2024-01-02","genres":[{"id":16},{"id":99}]}`
		default:
			t.Fatalf("unexpected path: %s", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	match, err := client.SearchMovie(context.Background(), "Test Movie", 2024)
	if err != nil {
		t.Fatal(err)
	}
	if match.Title != "测试电影" || match.OriginalLanguage != "zh" {
		t.Fatalf("unexpected match metadata: %+v", match)
	}
	if len(match.GenreIDs) != 2 || match.GenreIDs[0] != 16 || match.GenreIDs[1] != 99 {
		t.Fatalf("unexpected genre ids: %+v", match.GenreIDs)
	}
}

func TestTMDBSearchTVIncludesOriginCountry(t *testing.T) {
	client := NewTMDBClient("api-key", "zh-CN", "CN")
	client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{}`
		switch req.URL.Path {
		case "/3/search/tv":
			body = `{"results":[{"id":20,"name":"Test Show","first_air_date":"2024-01-02","vote_average":8,"popularity":9}]}`
		case "/3/tv/20":
			body = `{"id":20,"name":"测试剧","original_language":"ja","first_air_date":"2024-01-02","genres":[{"id":16}],"origin_country":["JP"],"seasons":[{"season_number":1,"name":"第一季","air_date":"2024-01-02","episode_count":12},{"season_number":0,"name":"特别篇","air_date":"2023-12-01","episode_count":2}]}`
		default:
			t.Fatalf("unexpected path: %s", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	match, err := client.SearchTV(context.Background(), "Test Show", 2024)
	if err != nil {
		t.Fatal(err)
	}
	if match.Title != "测试剧" || match.OriginalLanguage != "ja" {
		t.Fatalf("unexpected match metadata: %+v", match)
	}
	if len(match.OriginCountry) != 1 || match.OriginCountry[0] != "JP" {
		t.Fatalf("unexpected origin country: %+v", match.OriginCountry)
	}
	if len(match.Seasons) != 2 || match.Seasons[0].Number != 1 || match.Seasons[0].AirDateYear != 2024 || match.Seasons[0].EpisodeCount != 12 || match.Seasons[1].Number != 0 {
		t.Fatalf("unexpected seasons: %+v", match.Seasons)
	}
}

func TestFillTMDBDetailsIncludesSeasonsWithoutGenres(t *testing.T) {
	match := &TMDBMatch{}
	details := &tmdbDetailsResp{Seasons: []struct {
		SeasonNumber int    `json:"season_number"`
		Name         string `json:"name"`
		AirDate      string `json:"air_date"`
		EpisodeCount int    `json:"episode_count"`
	}{
		{SeasonNumber: 5, Name: "2026", AirDate: "2026-01-01", EpisodeCount: 43},
	}}

	fillTMDBDetails(match, details)
	if len(match.Seasons) != 1 || match.Seasons[0].Number != 5 || match.Seasons[0].AirDateYear != 2026 || match.Seasons[0].EpisodeCount != 43 {
		t.Fatalf("unexpected seasons: %+v", match.Seasons)
	}
}

func TestTMDBResultScorePrefersFullContainingTitleOverShortSubstring(t *testing.T) {
	query := "歌手2026"

	fullTitleScore := tmdbResultScore("", "歌手2026 · 马来西亚篇", "tv", query, 2026, "", "2026-05-30", 2, 7)
	shortSubstringScore := tmdbResultScore("", "2026", "tv", query, 2026, "", "2026-05-22", 4, 7)

	if fullTitleScore <= shortSubstringScore {
		t.Fatalf("full title score %.2f should beat short substring score %.2f", fullTitleScore, shortSubstringScore)
	}
}

func TestBestTMDBSearchResultPreservesAPIRelevanceForLocalizedTitles(t *testing.T) {
	decoded := tmdbSearchResp{Results: []tmdbSearchResult{
		{ID: 100, Name: "本地化正确标题", Popularity: 8, VoteAverage: 6},
		{ID: 200, Name: "热门但无关标题", Popularity: 30, VoteAverage: 9},
	}}

	best := bestTMDBSearchResult(decoded, "tv", "Untranslated Query", 0)
	if best.ID != 100 {
		t.Fatalf("got TMDB id %d, want API's first relevant result 100", best.ID)
	}
}

func TestTMDBSearchTriesAllYearCandidatesBeforeNoYearFallback(t *testing.T) {
	client := NewTMDBClient("api-key", "zh-CN", "CN")
	client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"results":[]}`
		switch req.URL.Path {
		case "/3/search/tv":
			query := req.URL.Query().Get("query")
			year := req.URL.Query().Get("first_air_date_year")
			switch {
			case query == "年度舞台2027" && year == "":
				body = `{"results":[{"id":200,"name":"年度舞台2027","first_air_date":"2027-01-01","vote_average":9,"popularity":30}]}`
			case query == "年度舞台" && year == "2014":
				body = `{"results":[{"id":100,"name":"年度舞台","first_air_date":"2014-01-01","vote_average":7,"popularity":10}]}`
			}
		case "/3/tv/100":
			body = `{"id":100,"name":"年度舞台","original_name":"年度舞台","first_air_date":"2014-01-01"}`
		case "/3/tv/200":
			body = `{"id":200,"name":"年度舞台2027","original_name":"年度舞台2027","first_air_date":"2027-01-01"}`
		default:
			t.Fatalf("unexpected path: %s", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	match, err := client.SearchTV(context.Background(), "年度舞台2027", 2014)
	if err != nil {
		t.Fatal(err)
	}
	if match.ID != 100 {
		t.Fatalf("got TMDB id %d (%q), want year-matched id 100", match.ID, match.Title)
	}
}
