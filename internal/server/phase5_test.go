package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
)

func buildTestMultiFileTorrent(name string, files []struct {
	path []string
	size int64
}) []byte {
	var b bytes.Buffer
	b.WriteString("d4:infod5:filesl")
	for _, f := range files {
		fmt.Fprintf(&b, "d6:lengthi%de4:pathl", f.size)
		for _, seg := range f.path {
			fmt.Fprintf(&b, "%d:%s", len(seg), seg)
		}
		b.WriteString("ee")
	}
	fmt.Fprintf(&b, "e4:name%d:%s12:piece lengthi16384e6:pieces20:12345678901234567890ee", len(name), name)
	return b.Bytes()
}

func setupPhase5ServerTest(t *testing.T) (*gin.Engine, *stubSearchDownloaderCatalog, *stubSearchDelivery, func()) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	origStore := store
	origConfigPath := configPath
	origDepsFactory := sourceSearchDepsFactory
	origTorrentFn := linkTorrentHTTPFn
	origTMDBFn := linkTMDBDiscoverFn

	tmpDir := t.TempDir()
	db, err := gorm.Open(sqlite.Open(filepath.Join(tmpDir, "phase5_server.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := database.RepairCurrentSchema(db); err != nil {
		t.Fatalf("RepairCurrentSchema: %v", err)
	}

	store = &database.Store{
		DB:                  db,
		SystemLogs:          database.NewSystemLogStore(),
		Subscriptions:       database.NewSubscriptionStore(),
		ScheduleObligations: database.NewScheduleObligationStore(),
		EpisodeClaims:       database.NewDownloadEpisodeClaimStore(),
		EpisodePlans:        database.NewDownloadEpisodePlanStore(),
	}

	cfgFile := filepath.Join(tmpDir, "config.yaml")
	cfg := &gcfg.Config{}
	cfg.Organizer.ShareTransfer.SavePath = "/inbox"
	cfg.Subscription.DefaultDownloaderID = "qb-main"
	if err := gcfg.Save(cfgFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	configPath = cfgFile

	dlStub := &stubSearchDownloaderCatalog{
		list: []subscription.DownloaderInstanceDescriptor{
			{ID: "qb-main", Name: "qBittorrent Main"},
		},
	}
	delivStub := &stubSearchDelivery{
		shareSupport:   map[string]bool{"115-main": true},
		offlineSupport: map[string]bool{"115-main": true},
		shareFiles: []subscription.ShareFileEntry{
			{ID: "f1", Name: "Show.S01E01.1080p.mkv", Path: "Show/Show.S01E01.1080p.mkv", Size: 2000},
			{ID: "f2", Name: "Show.S01E02.1080p.mkv", Path: "Show/Show.S01E02.1080p.mkv", Size: 2100},
		},
		shareTitle: "热门剧第一季合集",
	}
	cfg.Plugins.Instances = []gcfg.PluginInstance{
		{ID: "115-main", Name: "115-main", Type: "115", Enabled: true},
	}
	_ = gcfg.Save(cfgFile, cfg)

	sourceSearchDepsFactory = func() (*sourceSearchDeps, error) {
		return &sourceSearchDeps{
			cfg:         cfg,
			downloaders: dlStub,
			delivery:    delivStub,
		}, nil
	}
	linkTMDBDiscoverFn = func(_ context.Context, _ *sourceSearchDeps, mediaType, query string, year int) ([]linkTMDBCandidate, error) {
		return []linkTMDBCandidate{
			{Kind: firstNonEmpty(mediaType, "tv"), TMDBID: 66001, Title: query, Year: year},
		}, nil
	}

	r := gin.New()
	r.POST("/api/link/inspect", inspectLinkHandler)
	r.POST("/api/link/submit", submitLinkHandler)
	r.GET("/api/organizer/plans", listOrganizerEpisodePlansHandler)
	r.POST("/api/organizer/plans/preview", previewOrganizerEpisodePlanHandler)
	r.PATCH("/api/organizer/plans/:plan_key", patchOrganizerEpisodePlanHandler)
	r.DELETE("/api/organizer/plans/:plan_key", deleteOrganizerEpisodePlanHandler)
	r.GET("/api/subscriptions/claims", listSubscriptionClaimsHandler)
	r.DELETE("/api/subscriptions/claims/:id", releaseSubscriptionClaimHandler)
	r.GET("/api/subscriptions/schedule/reschedules", getSubscriptionScheduleReschedulesHandler)

	cleanup := func() {
		store = origStore
		configPath = origConfigPath
		sourceSearchDepsFactory = origDepsFactory
		linkTorrentHTTPFn = origTorrentFn
		linkTMDBDiscoverFn = origTMDBFn
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
	return r, dlStub, delivStub, cleanup
}

func TestPhase5LinkInspectAndSubmitFlow(t *testing.T) {
	r, dlStub, delivStub, cleanup := setupPhase5ServerTest(t)
	defer cleanup()

	// 1. Inspect magnet
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/link/inspect", bytes.NewBufferString(`{
		"input": "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=The.Show.S01E05.2026.1080p.mkv&xl=123456789"
	}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("magnet inspect failed: %d %s", w.Code, w.Body.String())
	}
	var magResp linkInspectResponse
	if err := json.Unmarshal(w.Body.Bytes(), &magResp); err != nil {
		t.Fatalf("unmarshal magnet inspect: %v", err)
	}
	if magResp.Kind != "magnet" || magResp.InfoHash != "0123456789abcdef0123456789abcdef01234567" || magResp.ParsedSeason != 1 || magResp.ParsedEpisode != 5 {
		t.Fatalf("unexpected magnet inspect response: %+v", magResp)
	}
	if len(magResp.TMDBCandidates) != 1 || magResp.TMDBCandidates[0].TMDBID != 66001 {
		t.Fatalf("expected TMDB candidate, got %+v", magResp.TMDBCandidates)
	}

	// 2. Inspect ed2k
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/link/inspect", bytes.NewBufferString(`{
		"input": "ed2k://|file|Movie.2026.2160p.mkv|4294967296|0123456789abcdef0123456789abcdef|/"
	}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("ed2k inspect failed: %d %s", w.Code, w.Body.String())
	}
	var edResp linkInspectResponse
	_ = json.Unmarshal(w.Body.Bytes(), &edResp)
	if edResp.Kind != "ed2k" || edResp.TotalSize != 4294967296 || edResp.RecommendedTarget != "cloud_offline" {
		t.Fatalf("unexpected ed2k inspect: %+v", edResp)
	}

	// 3. Inspect 115 share link with access code inside pasted text
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/link/inspect", bytes.NewBufferString(`{
		"input": "推荐好剧 https://115cdn.com/s/sw3abcd1234 访问码：xy89 速存"
	}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("share inspect failed: %d %s", w.Code, w.Body.String())
	}
	var shareResp linkInspectResponse
	_ = json.Unmarshal(w.Body.Bytes(), &shareResp)
	if shareResp.Kind != "cloud_share" || shareResp.ReceiveCode != "xy89" || len(shareResp.Files) != 2 || shareResp.EpisodePlan == nil {
		t.Fatalf("unexpected share inspect: %+v", shareResp)
	}

	// 4. Inspect torrent URL with split Part 2 package
	rawTorrent := buildTestMultiFileTorrent("Anime Part 2", []struct {
		path []string
		size int64
	}{
		{path: []string{"Part 2", "Anime.S01E01.1080p.mkv"}, size: 1000},
		{path: []string{"Part 2", "Anime.S01E02.1080p.mkv"}, size: 1100},
	})
	linkTorrentHTTPFn = func(_ context.Context, _ string) ([]byte, error) { return rawTorrent, nil }

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/link/inspect", bytes.NewBufferString(`{
		"input": "https://example.org/files/anime-part2.torrent"
	}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("torrent inspect failed: %d %s", w.Code, w.Body.String())
	}
	var torResp linkInspectResponse
	_ = json.Unmarshal(w.Body.Bytes(), &torResp)
	if torResp.Kind != "torrent_url" || torResp.EpisodePlan == nil || !torResp.EpisodePlan.SplitPackageDetected {
		t.Fatalf("expected split package detected on torrent inspect: %+v", torResp)
	}

	// 5. Submit torrent to downloader with persisted 3-coordinate episode plan
	submitPayload := map[string]any{
		"url":                   "https://example.org/files/anime-part2.torrent",
		"target":                "downloader",
		"downloader_id":         "qb-main",
		"selected_file_indices": []int{0},
		"media_hint": map[string]any{
			"tmdb_id":    66001,
			"media_type": "tv",
			"title":      "Anime",
		},
		"episode_plans": torResp.EpisodePlan.Items,
	}
	bodyBytes, _ := json.Marshal(submitPayload)
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/link/submit", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("torrent submit failed: %d %s", w.Code, w.Body.String())
	}
	var subResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &subResp)
	if dlStub.lastSubmit == nil || dlStub.lastSubmit.Kind != "torrent" {
		t.Fatalf("expected downloader submit of kind torrent, got %+v", dlStub.lastSubmit)
	}
	planKey, _ := subResp["plan_key"].(string)
	if strings.TrimSpace(planKey) == "" {
		t.Fatalf("expected persisted plan_key in submit response: %+v", subResp)
	}

	// 6. Submit 115 share transfer
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/link/submit", bytes.NewBufferString(`{
		"url": "https://115cdn.com/s/sw3abcd1234",
		"receive_code": "xy89",
		"target": "share_transfer",
		"selected_file_ids": ["f1"]
	}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("share submit failed: %d %s", w.Code, w.Body.String())
	}
	if delivStub.lastTransfer == nil || len(delivStub.lastTransfer.FileIDs) != 1 || delivStub.lastTransfer.FileIDs[0] != "f1" {
		t.Fatalf("unexpected share transfer call: %+v", delivStub.lastTransfer)
	}
}

func TestPhase5OrganizerPlansClaimsAndReschedulesAPIs(t *testing.T) {
	r, _, _, cleanup := setupPhase5ServerTest(t)
	defer cleanup()

	// 1. Preview & persist 3-coordinate plan
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/organizer/plans/preview", bytes.NewBufferString(`{
		"plan_key": "task-demo-1",
		"tmdb_id": 77001,
		"media_type": "tv",
		"media_title": "拆季演示",
		"season_hint": 1,
		"season_episodes": {"1": 12, "2": 12},
		"persist": true,
		"files": [
			{"index": 0, "path": "Demo - 12.mkv", "size": 500},
			{"index": 1, "path": "Demo - 13.mkv", "size": 550}
		]
	}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("preview plan failed: %d %s", w.Code, w.Body.String())
	}

	// 2. Fetch persisted plan & patch file selection + library coordinate
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/organizer/plans?plan_key=task-demo-1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("get plan failed: %d %s", w.Code, w.Body.String())
	}
	var getPlan struct {
		SplitPackageDetected bool                           `json:"split_package_detected"`
		Items                []database.DownloadEpisodePlan `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &getPlan)
	if !getPlan.SplitPackageDetected || len(getPlan.Items) != 2 {
		t.Fatalf("unexpected fetched plan: %+v", getPlan)
	}

	w = httptest.NewRecorder()
	patchBody := fmt.Sprintf(`{"patches":[{"id":%d,"selected":false},{"id":%d,"library_season":2,"library_episode":5}]}`, getPlan.Items[0].ID, getPlan.Items[1].ID)
	req = httptest.NewRequest(http.MethodPatch, "/api/organizer/plans/task-demo-1", bytes.NewBufferString(patchBody))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("patch plan failed: %d %s", w.Code, w.Body.String())
	}

	// 3. Claims list & manual release
	exp := time.Now().UTC().Add(time.Hour)
	acq, _, err := store.EpisodeClaims.AcquireBatch(store.DB, []database.DownloadEpisodeClaim{{
		ScopeKey:       "sub:5:s1",
		Episode:        3,
		SubscriptionID: 5,
		SourceType:     "pt_upload",
		Owner:          "sub-5/pt_upload",
		ExpiresAt:      &exp,
	}}, time.Now().UTC(), true)
	if err != nil || len(acq) != 1 {
		t.Fatalf("seed claim failed: %v", err)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/subscriptions/claims", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"sub:5:s1"`) {
		t.Fatalf("list claims failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/subscriptions/claims/%d", acq[0].ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("release claim failed: %d %s", w.Code, w.Body.String())
	}

	// 4. Reschedules endpoint
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/subscriptions/schedule/reschedules", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("get reschedules failed: %d %s", w.Code, w.Body.String())
	}
}
