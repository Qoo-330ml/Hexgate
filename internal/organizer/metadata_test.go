package organizer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestScrapeMovieMetadataWritesNFOAndTMDBImages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/3/movie/10":
			_, _ = w.Write([]byte(`{
				"id":10,"title":"测试电影","original_title":"Test Movie","overview":"剧情简介",
				"tagline":"宣传语","release_date":"2024-01-02","runtime":120,"vote_average":8.6,
				"poster_path":"/poster.jpg","backdrop_path":"/backdrop.jpg",
				"genres":[{"name":"剧情"}],"production_countries":[{"name":"中国"}],
				"credits":{"cast":[{"id":1,"name":"Actor Name","character":"主角","order":0,"profile_path":"/actor.jpg"}],"crew":[{"name":"导演甲","job":"Director"}]},
				"images":{"logos":[{"file_path":"/logo.png"}]}
			}`))
		case "/3/person/1/alternative_names":
			_, _ = w.Write([]byte(`{"results":[{"name":"演员甲"}]}`))
		case "/image/poster.jpg", "/image/backdrop.jpg", "/image/logo.png":
			_, _ = w.Write([]byte("image"))
		default:
			t.Fatalf("unexpected path: %s", req.URL.Path)
		}
	}))
	defer server.Close()

	oldHosts := tmdbAPIHosts
	oldImageBase := tmdbImageBaseURL
	tmdbAPIHosts = []string{server.URL}
	tmdbImageBaseURL = server.URL + "/image"
	defer func() {
		tmdbAPIHosts = oldHosts
		tmdbImageBaseURL = oldImageBase
	}()

	root := t.TempDir()
	videoPath := filepath.Join(root, "测试电影 (2024)", "测试电影 (2024).mkv")
	if err := os.MkdirAll(filepath.Dir(videoPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(videoPath, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	client := NewTMDBClient("api-key", "zh-CN", "CN")
	err := scrapeMetadata(context.Background(), client, gcfg.LocalMetadataConfig{
		Enabled: true, NFO: true, Poster: true, Backdrop: true, Logo: true,
	}, &TMDBMatch{ID: 10, Title: "测试电影", Year: 2024, Type: "movie"}, videoPath, ParsedName{})
	if err != nil {
		t.Fatal(err)
	}

	nfo, err := os.ReadFile(strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + ".nfo")
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"<title>测试电影</title>", "<name>演员甲</name>", "<role>主角</role>", "<director>导演甲</director>"} {
		if !strings.Contains(string(nfo), expected) {
			t.Fatalf("NFO missing %q:\n%s", expected, nfo)
		}
	}
	for _, name := range []string{"poster.jpg", "fanart.jpg", "logo.png"} {
		if _, err := os.Stat(filepath.Join(filepath.Dir(videoPath), name)); err != nil {
			t.Fatalf("%s missing: %v", name, err)
		}
	}
}

func TestScrapeTVMetadataWritesShowAndEpisodeNFO(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/3/tv/20":
			_, _ = w.Write([]byte(`{
				"id":20,"name":"测试剧","original_name":"Test Show","overview":"剧集简介",
				"first_air_date":"2024-01-02","episode_run_time":[45],"vote_average":8.2,
				"genres":[{"name":"悬疑"}],
				"credits":{"cast":[{"id":2,"name":"演员乙","character":"角色乙","order":0}],"crew":[]},
				"images":{"logos":[]},"external_ids":{"tvdb_id":123}
			}`))
		case "/3/tv/20/season/1/episode/2":
			_, _ = w.Write([]byte(`{
				"name":"第二集","overview":"分集简介","air_date":"2024-01-03","vote_average":8.1,
				"credits":{"cast":[],"guest_stars":[],"crew":[{"name":"导演乙","job":"Director"}]}
			}`))
		default:
			t.Fatalf("unexpected path: %s", req.URL.Path)
		}
	}))
	defer server.Close()

	oldHosts := tmdbAPIHosts
	tmdbAPIHosts = []string{server.URL}
	defer func() { tmdbAPIHosts = oldHosts }()

	root := t.TempDir()
	videoPath := filepath.Join(root, "测试剧 (2024)", "Season 01", "测试剧 - S01E02.mkv")
	if err := os.MkdirAll(filepath.Dir(videoPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(videoPath, []byte("video"), 0644); err != nil {
		t.Fatal(err)
	}
	client := NewTMDBClient("api-key", "zh-CN", "CN")
	err := scrapeMetadata(context.Background(), client, gcfg.LocalMetadataConfig{
		Enabled: true, NFO: true,
	}, &TMDBMatch{ID: 20, Title: "测试剧", Year: 2024, Type: "tv"}, videoPath, ParsedName{Season: 1, Episode: 2})
	if err != nil {
		t.Fatal(err)
	}

	showNFO, err := os.ReadFile(filepath.Join(root, "测试剧 (2024)", "tvshow.nfo"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(showNFO), "<tvshow>") || !strings.Contains(string(showNFO), "<title>测试剧</title>") {
		t.Fatalf("unexpected tvshow.nfo:\n%s", showNFO)
	}
	episodeNFO, err := os.ReadFile(strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + ".nfo")
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"<title>第二集</title>", "<season>1</season>", "<episode>2</episode>", "<director>导演乙</director>"} {
		if !strings.Contains(string(episodeNFO), expected) {
			t.Fatalf("episode NFO missing %q:\n%s", expected, episodeNFO)
		}
	}
}
