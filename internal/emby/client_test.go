package emby

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUsersReadsDisabledPolicy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users" {
			t.Fatalf("path = %q, want /Users", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"Id": "user-1", "Name": "alice", "PrimaryImageTag": "tag-1", "Policy": map[string]any{"IsDisabled": true}},
			{"Id": "user-2", "Name": "bob", "Policy": map[string]any{"IsDisabled": false}},
		})
	}))
	defer server.Close()

	users, err := NewClient(server.URL, "token").Users(context.Background())
	if err != nil {
		t.Fatalf("Users() error = %v", err)
	}
	if len(users) != 2 {
		t.Fatalf("len(users) = %d, want 2", len(users))
	}
	if !users[0].IsDisabled {
		t.Fatalf("users[0].IsDisabled = false, want true")
	}
	if users[1].IsDisabled {
		t.Fatalf("users[1].IsDisabled = true, want false")
	}
	if users[0].PrimaryImageTag != "tag-1" {
		t.Fatalf("users[0].PrimaryImageTag = %q, want tag-1", users[0].PrimaryImageTag)
	}
}

func TestUserReadsPrimaryImageTag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/user-1" {
			t.Fatalf("path = %q, want /Users/user-1", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":              "user-1",
			"Name":            "alice",
			"PrimaryImageTag": "tag-1",
			"Policy":          map[string]any{"IsDisabled": false},
		})
	}))
	defer server.Close()

	user, err := NewClient(server.URL, "token").User(context.Background(), "user-1")
	if err != nil {
		t.Fatalf("User() error = %v", err)
	}
	if user.PrimaryImageTag != "tag-1" {
		t.Fatalf("PrimaryImageTag = %q, want tag-1", user.PrimaryImageTag)
	}
}

func TestUserAvatarReadsPrimaryImage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/user-1/Images/Primary" {
			t.Fatalf("path = %q, want /Users/user-1/Images/Primary", r.URL.Path)
		}
		if r.URL.Query().Get("tag") != "tag-1" {
			t.Fatalf("tag = %q, want tag-1", r.URL.Query().Get("tag"))
		}
		if r.Header.Get("X-Emby-Token") != "token" {
			t.Fatalf("X-Emby-Token = %q, want token", r.Header.Get("X-Emby-Token"))
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(w, "png-data")
	}))
	defer server.Close()

	body, contentType, err := NewClient(server.URL, "token").UserAvatar(context.Background(), "user-1", "tag-1")
	if err != nil {
		t.Fatalf("UserAvatar() error = %v", err)
	}
	if string(body) != "png-data" || contentType != "image/png" {
		t.Fatalf("UserAvatar() = %q, %q", body, contentType)
	}
}

func TestSetUserDisabledUpdatesPolicy(t *testing.T) {
	var posted map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Policy": map[string]any{"EnablePlaybackRemuxing": true},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/Users/user-1/Policy":
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Fatalf("decode posted policy: %v", err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	if err := NewClient(server.URL, "token").SetUserDisabled(context.Background(), "user-1", false); err != nil {
		t.Fatalf("SetUserDisabled() error = %v", err)
	}
	if posted["IsDisabled"] != false {
		t.Fatalf("posted IsDisabled = %v, want false", posted["IsDisabled"])
	}
	if posted["EnablePlaybackRemuxing"] != true {
		t.Fatalf("posted EnablePlaybackRemuxing = %v, want true", posted["EnablePlaybackRemuxing"])
	}
}

func TestStopSessionStopsAndVerifiesSession(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Sessions/session-1/Playing/Stop":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/Sessions":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	result, err := NewClient(server.URL, "token").StopSession(context.Background(), "session-1")
	if err != nil {
		t.Fatalf("StopSession() error = %v", err)
	}
	if !result.OK || !result.Verified || !result.SessionStopped {
		t.Fatalf("unexpected result: %#v", result)
	}
	want := []string{"POST /Sessions/session-1/Playing/Stop", "GET /Sessions"}
	if len(requests) != len(want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
	for i := range want {
		if requests[i] != want[i] {
			t.Fatalf("requests = %v, want %v", requests, want)
		}
	}
}

func TestItemProviderIDsReadsSeriesTMDB(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Items" {
			t.Fatalf("path = %q, want /Items", r.URL.Path)
		}
		if r.URL.Query().Get("Ids") != "series-1" {
			t.Fatalf("Ids = %q, want series-1", r.URL.Query().Get("Ids"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Items": []map[string]any{
				{
					"Id":          "series-1",
					"Name":        "Her Punch Law",
					"Type":        "Series",
					"ProviderIds": map[string]string{"Tvdb": "1001", "Tmdb": "323686"},
				},
			},
		})
	}))
	defer server.Close()

	item, err := NewClient(server.URL, "token").ItemProviderIDs(context.Background(), "series-1")
	if err != nil {
		t.Fatalf("ItemProviderIDs() error = %v", err)
	}
	if got := item.ProviderIDs["Tmdb"]; got != "323686" {
		t.Fatalf("Tmdb = %q, want 323686", got)
	}
}

func TestTVEpisodesForShadowParsesMultiEpisodeAndMissingSeason(t *testing.T) {
	var sortBy, sortOrder string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sortBy = r.URL.Query().Get("SortBy")
		sortOrder = r.URL.Query().Get("SortOrder")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Items": []map[string]any{
				{
					"Id":                "ep-multi",
					"SeriesId":          "s-1",
					"SeriesName":        "Show A",
					"ParentIndexNumber": 1,
					"IndexNumber":       1,
					"IndexNumberEnd":    3,
					"Path":              "/Show A/S01E01-E03.strm",
				},
				{
					// 缺少 ParentIndexNumber（单季未标季号）应默认归入第 1 季
					"Id":          "ep-no-season",
					"SeriesId":    "s-2",
					"SeriesName":  "Show B",
					"IndexNumber": 5,
					"Path":        "/Show B/E05.strm",
				},
				{
					// 显式标为 0（Specials）仍应跳过
					"Id":                "ep-special",
					"SeriesId":          "s-2",
					"SeriesName":        "Show B",
					"ParentIndexNumber": 0,
					"IndexNumber":       1,
					"Path":              "/Show B/S00E01.strm",
				},
				{
					// 翻页重复项应去重
					"Id":                "ep-multi",
					"SeriesId":          "s-1",
					"SeriesName":        "Show A",
					"ParentIndexNumber": 1,
					"IndexNumber":       1,
					"IndexNumberEnd":    3,
					"Path":              "/Show A/S01E01-E03.strm",
				},
			},
			"TotalRecordCount": 4,
		})
	}))
	defer server.Close()

	items, err := NewClient(server.URL, "token").TVEpisodesForShadow(context.Background(), nil)
	if err != nil {
		t.Fatalf("TVEpisodesForShadow() error = %v", err)
	}
	if sortBy != "SeriesName,ParentIndexNumber,IndexNumber,DateCreated" {
		t.Fatalf("SortBy = %q", sortBy)
	}
	if sortOrder != "Ascending,Ascending,Ascending,Ascending" {
		t.Fatalf("SortOrder = %q", sortOrder)
	}
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2: %#v", len(items), items)
	}
	if items[0].ID != "ep-multi" || items[0].IndexNumber != 1 || items[0].IndexNumberEnd != 3 {
		t.Fatalf("items[0] = %#v, want ep-multi E01-E03", items[0])
	}
	if items[1].ID != "ep-no-season" || items[1].ParentIndexNumber != 1 || items[1].IndexNumber != 5 {
		t.Fatalf("items[1] = %#v, want ep-no-season defaulted to S01E05", items[1])
	}
}

func TestItemsProviderIDsBatchesAndReturnsError(t *testing.T) {
	var gotIDs string
	fail := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		gotIDs = r.URL.Query().Get("Ids")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Items": []map[string]any{
				{"Id": "s-1", "Name": "A", "Type": "Series", "ProviderIds": map[string]string{"Tmdb": "101"}},
				{"Id": "s-2", "Name": "B", "Type": "Series", "ProviderIds": map[string]string{"Tmdb": "202"}},
			},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "token")
	got, err := client.ItemsProviderIDs(context.Background(), []string{"s-1", "s-2", "s-1"})
	if err != nil {
		t.Fatalf("ItemsProviderIDs() error = %v", err)
	}
	if gotIDs != "s-1,s-2" {
		t.Fatalf("Ids query = %q, want s-1,s-2", gotIDs)
	}
	if got["s-1"].ProviderIDs["Tmdb"] != "101" || got["s-2"].ProviderIDs["Tmdb"] != "202" {
		t.Fatalf("got = %#v", got)
	}

	fail = true
	if _, err := client.ItemsProviderIDs(context.Background(), []string{"s-1"}); err == nil {
		t.Fatal("ItemsProviderIDs() error = nil on HTTP 500, want error")
	}
}

func TestSeriesUpdatedAfterSendsMinDateLastSaved(t *testing.T) {
	var minDate string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("IncludeItemTypes") != "Series" {
			t.Fatalf("IncludeItemTypes = %q, want Series", r.URL.Query().Get("IncludeItemTypes"))
		}
		minDate = r.URL.Query().Get("MinDateLastSaved")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Items":            []map[string]any{{"Id": "s-1", "Name": "A", "ProviderIds": map[string]string{"Tmdb": "123"}}},
			"TotalRecordCount": 1,
		})
	}))
	defer server.Close()

	since := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	items, err := NewClient(server.URL, "token").SeriesUpdatedAfter(context.Background(), &since)
	if err != nil {
		t.Fatalf("SeriesUpdatedAfter() error = %v", err)
	}
	if minDate != since.Format(time.RFC3339) {
		t.Fatalf("MinDateLastSaved = %q, want %q", minDate, since.Format(time.RFC3339))
	}
	if len(items) != 1 || items[0].ID != "s-1" {
		t.Fatalf("items = %#v", items)
	}
}

func TestMediaFoldersPrefersVirtualFoldersAndCollectsPathInfos(t *testing.T) {
	legacyCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			if r.Header.Get("X-Emby-Token") != "token" {
				t.Fatalf("X-Emby-Token = %q, want token", r.Header.Get("X-Emby-Token"))
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"ItemId":    "lib-anime",
					"Name":      "动漫节目",
					"Locations": []string{"/strm/media/动漫", "/strm/media/电视剧/国漫"},
					"LibraryOptions": map[string]any{
						"PathInfos": []map[string]any{
							{"Path": "/strm/media/电视剧/国漫"},
							{"Path": "/strm/media/电视剧/日番"},
						},
					},
				},
				{
					"Id":        "lib-movies",
					"Name":      "华语电影",
					"Locations": []string{"/strm/media/电影/华语电影"},
				},
			})
		case "/Library/MediaFolders":
			legacyCalled = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2016,
				"Items": []map[string]any{
					{"Id": "sub-1", "Name": "00 -01 -00 (2023)", "Path": "/strm/media/电影/动画电影/00 -01 -00 (2023)"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	folders, err := NewClient(server.URL, "token").MediaFolders(context.Background())
	if err != nil {
		t.Fatalf("MediaFolders() error = %v", err)
	}
	if legacyCalled {
		t.Fatal("expected /Library/MediaFolders not to be called when /Library/VirtualFolders succeeds with paths")
	}
	if len(folders) != 2 {
		t.Fatalf("len(folders) = %d, want 2: %#v", len(folders), folders)
	}
	if folders[0].ID != "lib-anime" || folders[0].Name != "动漫节目" || folders[0].Path != "/strm/media/动漫" {
		t.Fatalf("folders[0] = %#v", folders[0])
	}
	wantPaths := []string{"/strm/media/动漫", "/strm/media/电视剧/国漫", "/strm/media/电视剧/日番"}
	if len(folders[0].Paths) != len(wantPaths) {
		t.Fatalf("folders[0].Paths = %#v, want %#v", folders[0].Paths, wantPaths)
	}
	for i := range wantPaths {
		if folders[0].Paths[i] != wantPaths[i] {
			t.Fatalf("folders[0].Paths[%d] = %q, want %q", i, folders[0].Paths[i], wantPaths[i])
		}
	}
	if folders[1].ID != "lib-movies" || folders[1].Path != "/strm/media/电影/华语电影" {
		t.Fatalf("folders[1] = %#v", folders[1])
	}
}

func TestMediaFoldersFallsBackToLegacyWhenVirtualFoldersUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			http.NotFound(w, r)
		case "/Library/MediaFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{
						"Id":                "lib-1",
						"Name":              "电影",
						"Locations":         []string{"/media/movies"},
						"PhysicalLocations": []string{"/media/movies", "/media/movies-4k"},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	folders, err := NewClient(server.URL, "token").MediaFolders(context.Background())
	if err != nil {
		t.Fatalf("MediaFolders() error = %v", err)
	}
	if len(folders) != 1 || folders[0].ID != "lib-1" {
		t.Fatalf("folders = %#v", folders)
	}
	if len(folders[0].Paths) != 2 || folders[0].Paths[0] != "/media/movies" || folders[0].Paths[1] != "/media/movies-4k" {
		t.Fatalf("folders[0].Paths = %#v", folders[0].Paths)
	}
}

func TestMediaFoldersFallsBackToLegacyWhenVirtualFoldersLackPaths(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"ItemId": "lib-1", "Name": "电影"},
			})
		case "/Library/MediaFolders":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-1", "Name": "电影", "Path": "/media/movies"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	folders, err := NewClient(server.URL, "token").MediaFolders(context.Background())
	if err != nil {
		t.Fatalf("MediaFolders() error = %v", err)
	}
	if len(folders) != 1 || folders[0].Path != "/media/movies" {
		t.Fatalf("folders = %#v", folders)
	}
}

func TestMediaFoldersRespectsCanceledContextWithoutFallback(t *testing.T) {
	legacyCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Library/MediaFolders" {
			legacyCalled = true
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewClient(server.URL, "token").MediaFolders(ctx); err == nil {
		t.Fatal("expected error for canceled context")
	}
	if legacyCalled {
		t.Fatal("expected /Library/MediaFolders not to be called when context is canceled")
	}
}
