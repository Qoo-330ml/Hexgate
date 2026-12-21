package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestEmbyPathMatchesLibraryWhenOutputIsParentOfLibraryPath(t *testing.T) {
	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{
			HexgateStrmPath: "/strm",
			EmbyStrmPath:    "/mnt/strm",
		},
	}
	embyPath := hexgatePathToEmby(cfg, "/strm/video/电影")
	folders := []emby.MediaFolder{{
		Name:  "国产电影",
		Paths: []string{"/mnt/strm/video/电影/国产电影"},
	}}

	if !embyPathMatchesLibrary(embyPath, folders) {
		t.Fatalf("expected %s to match nested Emby library path", embyPath)
	}
}

func TestEmbyPathMappingUsesConfiguredDockerRoots(t *testing.T) {
	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{
			HexgateStrmPath: "/strm",
			EmbyStrmPath:    "/mnt/strm",
		},
	}

	if got := hexgatePathToEmby(cfg, "/strm/video/电影/国产电影/a.strm"); got != "/mnt/strm/video/电影/国产电影/a.strm" {
		t.Fatalf("hexgatePathToEmby = %q", got)
	}
	if got := embyPathToHexgate(cfg, "/mnt/strm/video/电影/国产电影/a.strm"); got != "/strm/video/电影/国产电影/a.strm" {
		t.Fatalf("embyPathToHexgate = %q", got)
	}
}

func TestEmbyPathDoesNotMatchSiblingLibraryPath(t *testing.T) {
	folders := []emby.MediaFolder{{
		Name:  "国产电影",
		Paths: []string{"/mnt/strm/video/电影/国产电影"},
	}}

	if embyPathMatchesLibrary("/mnt/strm/video/电视剧", folders) {
		t.Fatal("expected sibling path not to match Emby library path")
	}
}

func TestNormalizeEmbyEventName(t *testing.T) {
	cases := map[string]string{
		"PlaybackStart":                        "playback.start",
		"playback.pause":                       "playback.pause",
		"PlaybackProgress":                     "playback.progress",
		"System.Notification.MediaItemAdded":   "library.new",
		"System.Notification.MediaItemRemoved": "library.deleted",
		"LibraryScanCompleted":                 "library.scan",
	}
	for input, want := range cases {
		if got := normalizeEmbyEventName(input); got != want {
			t.Fatalf("normalizeEmbyEventName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestBuildEmbyEventNotificationUsesNestedFields(t *testing.T) {
	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{
			HexgateStrmPath: "/strm",
			EmbyStrmPath:    "/mnt/strm",
		},
	}
	payload := map[string]any{
		"Event": "PlaybackPause",
		"User":  map[string]any{"Name": "alice"},
		"Item": map[string]any{
			"Name": "示例电影",
			"Path": "/mnt/strm/movie/a.strm",
		},
		"Session": map[string]any{
			"DeviceName": "Apple TV",
		},
	}

	msg, ok := buildEmbyEventNotification(context.Background(), cfg, normalizeEmbyEventName("PlaybackPause"), payload)
	if !ok {
		t.Fatal("expected notification message")
	}
	if msg.Title != "alice暂停播放 示例电影" {
		t.Fatalf("Title = %q", msg.Title)
	}
	for _, want := range []string{"STRM ·", "设备：Apple TV"} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("Content = %q, missing %q", msg.Content, want)
		}
	}
}

func TestBuildEmbyEventNotificationAddsBackdropImage(t *testing.T) {
	cfg := &gcfg.Config{
		System: gcfg.SystemConfig{PublicHost: "https://hexgate.example.com"},
		Emby: gcfg.EmbyConfig{
			URL:    "http://emby.local",
			APIKey: "secret",
		},
	}
	payload := map[string]any{
		"Event": "System.Notification.MediaItemAdded",
		"Item": map[string]any{
			"Id":                "episode-1",
			"Type":              "Episode",
			"Name":              "第 1 集",
			"SeriesId":          "series-1",
			"ParentThumbItemId": "season-1",
		},
	}

	msg, ok := buildEmbyEventNotification(context.Background(), cfg, normalizeEmbyEventName("System.Notification.MediaItemAdded"), payload)
	if !ok {
		t.Fatal("expected notification message")
	}
	if msg.Image != "https://hexgate.example.com/api/emby/monitor/poster/series-1" {
		t.Fatalf("Image = %q", msg.Image)
	}
}

func TestBuildEmbyEventNotificationRewritesPayloadEmbyImage(t *testing.T) {
	cfg := &gcfg.Config{
		System: gcfg.SystemConfig{PublicHost: "https://hexgate.example.com"},
		Emby: gcfg.EmbyConfig{
			URL:    "http://emby.local",
			APIKey: "secret",
		},
	}
	payload := map[string]any{
		"Event":            "System.Notification.MediaItemAdded",
		"BackdropImageUrl": "http://emby.local/Items/movie-1/Images/Backdrop/0?api_key=secret",
		"Item": map[string]any{
			"Id":   "movie-1",
			"Type": "Movie",
			"Name": "示例电影",
		},
	}

	msg, ok := buildEmbyEventNotification(context.Background(), cfg, normalizeEmbyEventName("System.Notification.MediaItemAdded"), payload)
	if !ok {
		t.Fatal("expected notification message")
	}
	if msg.Image != "https://hexgate.example.com/api/emby/monitor/poster/movie-1" {
		t.Fatalf("Image = %q", msg.Image)
	}
}

func TestBuildEmbyEventNotificationPrefersLocalFanart(t *testing.T) {
	root := t.TempDir()
	showDir := filepath.Join(root, "tv", "示例剧")
	seasonDir := filepath.Join(showDir, "Season 1")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showDir, "fanart.jpg"), []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &gcfg.Config{
		System: gcfg.SystemConfig{PublicHost: "https://hexgate.example.com"},
		Emby: gcfg.EmbyConfig{
			URL:             "http://emby.local",
			APIKey:          "secret",
			HexgateStrmPath: root,
			EmbyStrmPath:    "/mnt/strm",
		},
		Strm: gcfg.StrmConfig{OutputDir: root},
	}
	payload := map[string]any{
		"Event": "System.Notification.MediaItemAdded",
		"Item": map[string]any{
			"Id":   "episode-1",
			"Type": "Episode",
			"Name": "第 1 集",
			"Path": filepath.Join("/mnt/strm", "tv", "示例剧", "Season 1", "episode.strm"),
		},
	}

	msg, ok := buildEmbyEventNotification(context.Background(), cfg, normalizeEmbyEventName("System.Notification.MediaItemAdded"), payload)
	if !ok {
		t.Fatal("expected notification message")
	}
	parsed, err := url.Parse(msg.Image)
	if err != nil {
		t.Fatalf("parse image url: %v", err)
	}
	if parsed.Scheme != "https" || parsed.Host != "hexgate.example.com" || parsed.Path != "/api/emby/fanart" {
		t.Fatalf("Image = %q", msg.Image)
	}
	if parsed.Query().Get("path") != filepath.Join(showDir, "fanart.jpg") {
		t.Fatalf("fanart path = %q", parsed.Query().Get("path"))
	}
}

func TestBuildEmbyPlaybackNotificationFormatsProgress(t *testing.T) {
	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{
			HexgateStrmPath: "/strm",
			EmbyStrmPath:    "/mnt/strm",
		},
	}
	payload := map[string]any{
		"Event":    "PlaybackStop",
		"Title":    "pdz 在 iPhone 上已停止播放 真爱龄距离 - S1, Ep2 - 第 2 集",
		"UserName": "pdz",
		"Item": map[string]any{
			"Name":              "第 2 集",
			"SeriesName":        "真爱龄距离",
			"ParentIndexNumber": float64(1),
			"IndexNumber":       float64(2),
			"ProductionYear":    float64(2026),
			"Path":              "/mnt/strm/show/a.strm",
			"RunTimeTicks":      int64(45 * 60 * 10000000),
			"Container":         "mkv",
			"Size":              float64(8260000000),
			"Bitrate":           float64(4980000),
			"Overview":          "Amid nerves, crushes and big reveals.",
		},
		"PlayState": map[string]any{"PlayMethod": "DirectStream"},
		"Session": map[string]any{
			"Client":         "SenPlayer",
			"DeviceName":     "iPhone",
			"RemoteEndPoint": "122.96.10.20",
			"PlayState": map[string]any{
				"PositionTicks": int64(18 * 60 * 10000000),
			},
		},
	}

	msg, ok := buildEmbyEventNotification(context.Background(), cfg, normalizeEmbyEventName("PlaybackStop"), payload)
	if !ok {
		t.Fatal("expected notification message")
	}
	if msg.Title != "pdz停止播放 真爱龄距离 S01E02 (2026)" {
		t.Fatalf("Title = %q", msg.Title)
	}
	if !strings.HasPrefix(msg.Content, "●●●●●●●●○○○○○○○○○○○○40.00%") {
		t.Fatalf("Content = %q, expected progress on first line", msg.Content)
	}
	for _, want := range []string{
		"MKV · 直接串流",
		"大小：7.69GB · 4.98Mbps",
		"设备：SenPlayer · iPhone",
		"IP：122.96.10.20",
		"简介：Amid nerves, crushes and big reveals.",
	} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("Content = %q, missing %q", msg.Content, want)
		}
	}
	if strings.Contains(msg.Content, "pdz 在 iPhone 上已停止播放") {
		t.Fatalf("Content = %q, should prefer nested item name over notification title", msg.Content)
	}
}

func TestEmbyPlaybackProgressFromMediaSources(t *testing.T) {
	payload := map[string]any{
		"PlaybackPositionTicks": "9000000000",
		"Item": map[string]any{
			"MediaSources": []any{
				map[string]any{"RunTimeTicks": float64(3600 * 10000000)},
			},
		},
	}

	progress, ok := embyPlaybackProgressFromPayload(payload)
	if !ok {
		t.Fatal("expected progress")
	}
	if got := progress.label(); got != "●●●●●○○○○○○○○○○○○○○○15:00 / 1:00:00 (25%)" {
		t.Fatalf("progress label = %q", got)
	}
	if got := progress.percentLabel(); got != "●●●●●○○○○○○○○○○○○○○○25.00%" {
		t.Fatalf("progress percent label = %q", got)
	}
}

func TestBestMatchingEmbySessionUsesUserName(t *testing.T) {
	payload := map[string]any{
		"UserName": "pdz",
	}
	sessions := []emby.Session{
		{
			ID:       "idle",
			UserName: "pdz",
		},
		{
			ID:       "playing",
			UserName: "pdz",
			NowPlayingItem: &emby.SessionItem{
				ID:           "333662",
				Name:         "第 2 集",
				RunTimeTicks: 45 * 60 * 10000000,
			},
			PlayState: emby.PlayState{PositionTicks: 18 * 60 * 10000000},
		},
	}

	got := bestMatchingEmbySession(payload, sessions)
	if got == nil || got.ID != "playing" {
		t.Fatalf("bestMatchingEmbySession() = %#v, want playing session", got)
	}
}

func TestEmbyEventAllowed(t *testing.T) {
	if !embyEventAllowed([]string{"PlaybackStart"}, "playback.start") {
		t.Fatal("expected normalized configured event to match")
	}
	if embyEventAllowed([]string{"playback.pause"}, "playback.start") {
		t.Fatal("expected unrelated event not to match")
	}
	if !embyEventAllowed([]string{"*"}, "playback.stop") {
		t.Fatal("expected wildcard to match")
	}
	if !embyEventAllowed([]string{"PlaybackProgress"}, "playback.resume") {
		t.Fatal("expected playback progress config to match normalized resume")
	}
}

func TestEmbyPlaybackEventDedupeSuppressesRepeatedSameBehavior(t *testing.T) {
	resetEmbyPlaybackEventDedupe(t)
	now := time.Unix(100, 0)
	payload := map[string]any{
		"User": map[string]any{"Id": "user-1"},
		"Item": map[string]any{"Id": "item-1"},
		"Session": map[string]any{
			"PlaySessionId": "play-session-1",
			"DeviceName":    "Hills Windows",
		},
	}

	if !shouldNotifyEmbyPlaybackEvent("playback.resume", payload, now) {
		t.Fatal("expected first resume to notify")
	}
	if shouldNotifyEmbyPlaybackEvent("playback.resume", payload, now.Add(time.Second)) {
		t.Fatal("expected duplicate resume to be suppressed")
	}
	if shouldNotifyEmbyPlaybackEvent("playback.start", payload, now.Add(2*time.Second)) {
		t.Fatal("expected start after resume to be suppressed as the same play behavior")
	}
	if !shouldNotifyEmbyPlaybackEvent("playback.stop", payload, now.Add(2*time.Second)) {
		t.Fatal("expected stop after resume to notify")
	}
	if !shouldNotifyEmbyPlaybackEvent("playback.start", payload, now.Add(3*time.Second)) {
		t.Fatal("expected start after stop to notify")
	}
}

func TestEmbyPlaybackEventDedupeIgnoresProgressChanges(t *testing.T) {
	resetEmbyPlaybackEventDedupe(t)
	now := time.Unix(100, 0)
	payload := map[string]any{
		"UserName":              "nanzi",
		"ItemId":                "370705",
		"PlaySessionId":         "play-session-1",
		"DeviceName":            "Hills Windows",
		"PlaybackPositionTicks": int64(120 * 10000000),
	}

	if !shouldNotifyEmbyPlaybackEvent("playback.resume", payload, now) {
		t.Fatal("expected first resume to notify")
	}

	payload["PlaybackPositionTicks"] = int64(125 * 10000000)
	if shouldNotifyEmbyPlaybackEvent("playback.resume", payload, now.Add(time.Second)) {
		t.Fatal("expected duplicate resume with different progress to be suppressed")
	}
}

func TestNormalizeEmbyPlaybackProgressEventName(t *testing.T) {
	if got := normalizeEmbyPlaybackProgressEventName("playback.progress", map[string]any{
		"PlayState": map[string]any{"IsPaused": false},
	}); got != "playback.resume" {
		t.Fatalf("unpaused playback progress = %q", got)
	}
	if got := normalizeEmbyPlaybackProgressEventName("playback.progress", map[string]any{
		"Session": map[string]any{"PlayState": map[string]any{"IsPaused": true}},
	}); got != "playback.pause" {
		t.Fatalf("paused playback progress = %q", got)
	}
}

func TestEmbyPlaybackEventDedupeUsesUnnotifiedStateChanges(t *testing.T) {
	resetEmbyPlaybackEventDedupe(t)
	now := time.Unix(100, 0)
	payload := map[string]any{
		"UserName":      "nanzi",
		"ItemId":        "370705",
		"PlaySessionId": "play-session-1",
		"DeviceName":    "PURE-20250126GR",
	}

	if !shouldNotifyEmbyPlaybackEvent("playback.resume", payload, now) {
		t.Fatal("expected first resume to notify")
	}
	if shouldNotifyEmbyPlaybackEvent("playback.resume", payload, now.Add(time.Second)) {
		t.Fatal("expected duplicate resume to be suppressed")
	}

	rememberEmbyPlaybackEvent("playback.pause", payload, now.Add(2*time.Second))
	if !shouldNotifyEmbyPlaybackEvent("playback.resume", payload, now.Add(3*time.Second)) {
		t.Fatal("expected resume after observed pause to notify")
	}
}

func TestNotifyEmbyMediaUpdatedUsesVirtualFoldersForLuxCompat(t *testing.T) {
	var updatedPayload struct {
		Updates []struct {
			Path       string `json:"Path"`
			UpdateType string `json:"UpdateType"`
		} `json:"Updates"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"ItemId":    "lib-anime",
					"Name":      "动漫节目",
					"Locations": []string{"/strm/media/动漫", "/strm/media/电视剧/国漫"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Library/MediaFolders":
			// 模拟 Lux 返回前 100 条子目录分页，不含目标剧集路径
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2016,
				"Items": []map[string]any{
					{"Id": "child-1", "Name": "00 -01 -00 (2023)", "Path": "/strm/media/电影/动画电影/00 -01 -00 (2023)"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/Library/Media/Updated":
			if err := json.NewDecoder(r.Body).Decode(&updatedPayload); err != nil {
				t.Fatalf("decode MediaUpdated payload: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{
			URL:    server.URL,
			APIKey: "test-token",
		},
	}
	targetPath := "/strm/media/电视剧/国漫/师兄啊师兄 (2023)/Season 1"
	if err := notifyEmbyMediaUpdated(cfg, targetPath, "Created"); err != nil {
		t.Fatalf("notifyEmbyMediaUpdated() error = %v", err)
	}
	if len(updatedPayload.Updates) != 1 || updatedPayload.Updates[0].Path != targetPath || updatedPayload.Updates[0].UpdateType != "Created" {
		t.Fatalf("MediaUpdated payload = %+v", updatedPayload)
	}

	// 库外路径仍应被拦截，不触发 /Library/Media/Updated
	updatedPayload.Updates = nil
	if err := notifyEmbyMediaUpdated(cfg, "/strm/outside/unknown", "Created"); err == nil {
		t.Fatal("expected error for path outside configured libraries")
	}
	if len(updatedPayload.Updates) != 0 {
		t.Fatalf("unexpected MediaUpdated call for outside path: %+v", updatedPayload)
	}
}

func resetEmbyPlaybackEventDedupe(t *testing.T) {
	t.Helper()
	previous := embyPlaybackEventDedupe
	embyPlaybackEventDedupe = newEmbyPlaybackEventDedupe()
	t.Cleanup(func() {
		embyPlaybackEventDedupe = previous
	})
}

func TestNotifyEmbyMediaUpdatedBatchFallsBackToRefreshOnLibraryRoot404(t *testing.T) {
	refreshCalled := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Library/VirtualFolders":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"ItemId":"1","Name":"每日更新","Locations":["/media/strm/video/每日更新"]}]`))
		case "/Library/Media/Updated":
			// 模拟 Lux：对媒体库根目录返回 404
			w.WriteHeader(http.StatusNotFound)
		case "/Library/Refresh":
			refreshCalled++
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{
			URL:    server.URL,
			APIKey: "test-token",
		},
	}

	// 通知库根目录遇到 404 应自动回退至 /Library/Refresh。
	if err := notifyEmbyMediaUpdated(cfg, "/media/strm/video/每日更新", "Created"); err != nil {
		t.Fatalf("expected fallback to /Library/Refresh on library root 404, got err=%v", err)
	}
	if refreshCalled != 1 {
		t.Fatalf("refreshCalled = %d, want 1", refreshCalled)
	}

	// 通知库内具体子目录遇到 404 不应吞掉错误。
	if err := notifyEmbyMediaUpdated(cfg, "/media/strm/video/每日更新/tv/不存在的剧", "Created"); err == nil {
		t.Fatal("expected 404 error for specific child path not to be swallowed")
	}
}

func TestFilterEmbyNotifyLocalDirsSkipsEnabledUploadStaging(t *testing.T) {
	cfg := &gcfg.Config{
		Upload: gcfg.UploadConfig{
			Tasks: []gcfg.UploadTask{
				{Name: "自动上传", Enabled: true, LocalPath: "/media/video"},
				{Name: "已禁用上传", Enabled: false, LocalPath: "/media/disabled"},
			},
		},
	}
	got := filterEmbyNotifyLocalDirs(cfg, []string{
		"/media/video/tv/国产剧/剧A/Season 1/S01E01.mkv",
		"/media/disabled/movie/片B/片B.mkv",
		"/media/local_emby/movie/片C/片C.mkv",
	})
	if len(got) != 2 {
		t.Fatalf("filterEmbyNotifyLocalDirs() = %#v, want 2 dirs", got)
	}
	if got[0] != "/media/disabled/movie/片B" || got[1] != "/media/local_emby/movie/片C" {
		t.Fatalf("unexpected filtered dirs: %#v", got)
	}
}

func TestHumanizePipelineFailureNarrative(t *testing.T) {
	season6 := 6
	tvJob := &database.MediaPipelineJob{
		CanonicalTitle: "披荆斩棘",
		MediaType:      "tv",
		SeasonNumber:   &season6,
	}

	gotMismatch := humanizePipelineFailureNarrative(tvJob, 194, "organize", "SNAPSHOT_IDENTITY_MISMATCH", "raw err", true)
	wantMismatch := "《披荆斩棘 第6季》拦截了季数或剧名不匹配的文件，已暂停归档待人工确认"
	if gotMismatch != wantMismatch {
		t.Fatalf("mismatch narrative = %q, want %q", gotMismatch, wantMismatch)
	}

	gotMissing := humanizePipelineFailureNarrative(tvJob, 195, "organize", "ORGANIZE_FAILED", "文件 /待整理/foo 不在待整理目录中", false)
	wantMissing := "《披荆斩棘 第6季》整理中止：收件箱里已找不到转存文件（可能已被移走或删除）"
	if gotMissing != wantMissing {
		t.Fatalf("missing source narrative = %q, want %q", gotMissing, wantMissing)
	}

	gotStrm := humanizePipelineFailureNarrative(tvJob, 196, "strm", "STRM_TASK_MISSING", "", false)
	wantStrm := "《披荆斩棘 第6季》未匹配到对应的 STRM 任务，请检查整理目标目录配置"
	if gotStrm != wantStrm {
		t.Fatalf("strm missing narrative = %q, want %q", gotStrm, wantStrm)
	}

	gotFallback := humanizePipelineFailureNarrative(nil, 200, "transfer", "UNKNOWN", "boom", false)
	wantFallback := "转存整理 #200 网盘转存失败"
	if gotFallback != wantFallback {
		t.Fatalf("fallback narrative = %q, want %q", gotFallback, wantFallback)
	}
}
