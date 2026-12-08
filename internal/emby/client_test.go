package emby

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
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
