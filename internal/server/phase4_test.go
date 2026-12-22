package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func setupPhase4TestEnv(t *testing.T, embyURL, introDBURL string) (*gin.Engine, func()) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	origStore := store
	origConfigPath := configPath
	origClient := segmentHTTPClientForTest

	tmpDir := t.TempDir()
	db, err := gorm.Open(sqlite.Open(filepath.Join(tmpDir, "phase4_server.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.SystemLog{},
		&database.EmbyUserAccount{},
		&database.EmbyUserGroup{},
		&database.EmbyUserGroupMember{},
		&database.EmbyInvite{},
		&database.MediaSegment{},
		&database.MediaSeasonIntroMark{},
		&database.SegmentSourceCircuitState{},
		&database.SegmentBackfillQueue{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	store = &database.Store{
		DB:               db,
		SystemLogs:       database.NewSystemLogStore(),
		EmbyUserAccounts: database.NewEmbyUserAccountStore(),
		EmbyUserGroups:   database.NewEmbyUserGroupStore(),
		EmbyInvites:      database.NewEmbyInviteStore(),
		MediaSegments:    database.NewMediaSegmentStore(),
	}

	cfgFile := filepath.Join(tmpDir, "config.yaml")
	enabled := true
	cfg := &gcfg.Config{}
	cfg.System.Host = "https://panel.example.com"
	cfg.Emby.URL = embyURL
	cfg.Emby.APIKey = "test-emby-key"
	cfg.Emby.MediaSegments = gcfg.EmbyMediaSegmentsConfig{
		Enabled:        &enabled,
		IntroDBEnabled: &enabled,
		IntroDBBaseURL: introDBURL,
	}
	if err := gcfg.Save(cfgFile, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	configPath = cfgFile

	r := gin.New()
	r.GET("/api/public/emby-invites/:token", inspectPublicEmbyInviteHandler)
	r.POST("/api/public/emby-invites/:token/register", registerPublicEmbyInviteHandler)

	admin := r.Group("/api")
	admin.GET("/emby/libraries", listEmbyLibrariesHandler)
	admin.GET("/emby/invites", listEmbyInvitesHandler)
	admin.POST("/emby/invites", createEmbyInviteHandler)
	admin.DELETE("/emby/invites/:code", deleteEmbyInviteHandler)
	admin.GET("/emby/segments/status", getEmbySegmentsStatusHandler)
	admin.PUT("/emby/segments/config", updateEmbySegmentsConfigHandler)
	admin.GET("/emby/segments/items", listEmbySegmentsHandler)
	admin.POST("/emby/segments/recheck", recheckEmbySegmentsHandler)
	admin.POST("/emby/segments/circuit/:source/reset", resetEmbySegmentCircuitHandler)
	admin.GET("/emby/segments/marks", listEmbySeasonIntroMarksHandler)
	admin.POST("/emby/segments/marks", upsertEmbySeasonIntroMarkHandler)
	admin.DELETE("/emby/segments/marks/:id", deleteEmbySeasonIntroMarkHandler)

	cleanup := func() {
		store = origStore
		configPath = origConfigPath
		segmentHTTPClientForTest = origClient
	}
	return r, cleanup
}

func TestPhase4EmbyInviteLibraryScopedLifecycle(t *testing.T) {
	var mu sync.Mutex
	var createdUsername string
	var appliedPolicy map[string]any
	var deletedUserID string
	failPolicyOnce := false

	fakeEmby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Library/MediaFolders"):
			_, _ = w.Write([]byte(`{"Items":[{"Id":"lib-movies","Name":"电影"},{"Id":"lib-tv","Name":"剧集"},{"Id":"lib-anime","Name":"动漫"}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Users"):
			mu.Lock()
			existing := createdUsername
			mu.Unlock()
			if existing != "" {
				_, _ = w.Write([]byte(`[{"Id":"emby-u-77","Name":"` + existing + `"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Users/New"):
			mu.Lock()
			createdUsername = r.URL.Query().Get("Name")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"Id":"emby-u-77","Name":"` + createdUsername + `"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Users/emby-u-77/Password"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Users/emby-u-77"):
			_, _ = w.Write([]byte(`{"Id":"emby-u-77","Name":"alice","Policy":{"IsAdministrator":false,"EnableAllFolders":true,"EnabledFolders":[]}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Users/emby-u-77/Policy"):
			mu.Lock()
			shouldFail := failPolicyOnce
			mu.Unlock()
			if shouldFail {
				http.Error(w, "policy error", http.StatusInternalServerError)
				return
			}
			var pol map[string]any
			_ = json.NewDecoder(r.Body).Decode(&pol)
			mu.Lock()
			appliedPolicy = pol
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/Users/emby-u-77"):
			mu.Lock()
			deletedUserID = "emby-u-77"
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeEmby.Close()

	router, cleanup := setupPhase4TestEnv(t, fakeEmby.URL, "")
	defer cleanup()

	// 1. Admin creates one-time invite scoped to 2 libraries
	createBody := `{"expires_in_hours":48,"max_uses":1,"library_scope":"selected","allowed_library_ids":["lib-movies","lib-anime"],"account_valid_days":30,"note":"VIP friend"}`
	req := httptest.NewRequest(http.MethodPost, "/api/emby/invites", bytes.NewBufferString(createBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create invite failed (%d): %s", rec.Code, rec.Body.String())
	}

	var createResp struct {
		Data struct {
			Code                string   `json:"code"`
			AllowedLibraryNames []string `json:"allowed_library_names"`
		} `json:"data"`
		InviteToken string `json:"invite_token"`
		InvitePath  string `json:"invite_path"`
		InviteURL   string `json:"invite_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create resp: %v", err)
	}
	if createResp.InviteToken == "" || !strings.HasPrefix(createResp.InviteURL, "https://panel.example.com/invite/") {
		t.Fatalf("unexpected invite url/token: %+v", createResp)
	}
	if len(createResp.Data.AllowedLibraryNames) != 2 || createResp.Data.AllowedLibraryNames[0] != "电影" {
		t.Fatalf("expected library names resolved from Emby, got %+v", createResp.Data.AllowedLibraryNames)
	}

	// Verify DB stores ONLY sha256(token), never plaintext token
	dbInv, err := store.EmbyInvites.Get(store.DB, createResp.Data.Code)
	if err != nil {
		t.Fatalf("get db invite: %v", err)
	}
	if dbInv.TokenHash == createResp.InviteToken || dbInv.TokenHash != hashInviteToken(createResp.InviteToken) {
		t.Fatalf("token must be stored as sha256 hash only")
	}

	// 2. Public inspect invite
	recInspect := httptest.NewRecorder()
	router.ServeHTTP(recInspect, httptest.NewRequest(http.MethodGet, "/api/public/emby-invites/"+createResp.InviteToken, nil))
	if recInspect.Code != http.StatusOK {
		t.Fatalf("inspect failed (%d): %s", recInspect.Code, recInspect.Body.String())
	}
	var inspectResp struct {
		Valid               bool     `json:"valid"`
		LibraryScope        string   `json:"library_scope"`
		AllowedLibraryNames []string `json:"allowed_library_names"`
	}
	_ = json.Unmarshal(recInspect.Body.Bytes(), &inspectResp)
	if !inspectResp.Valid || inspectResp.LibraryScope != "selected" || len(inspectResp.AllowedLibraryNames) != 2 {
		t.Fatalf("unexpected inspect response: %+v", inspectResp)
	}

	// 3. Public register succeeds and applies selected library policy + Hexgate expiry
	regReq := httptest.NewRequest(http.MethodPost, "/api/public/emby-invites/"+createResp.InviteToken+"/register",
		bytes.NewBufferString(`{"username":"alice","password":"password123"}`))
	regReq.Header.Set("Content-Type", "application/json")
	recReg := httptest.NewRecorder()
	router.ServeHTTP(recReg, regReq)
	if recReg.Code != http.StatusOK {
		t.Fatalf("register failed (%d): %s", recReg.Code, recReg.Body.String())
	}

	mu.Lock()
	pol := appliedPolicy
	mu.Unlock()
	if pol == nil || pol["EnableAllFolders"] != false {
		t.Fatalf("expected EnableAllFolders=false, got %+v", pol)
	}
	folders, _ := pol["EnabledFolders"].([]any)
	if len(folders) != 2 {
		t.Fatalf("expected 2 EnabledFolders, got %+v", folders)
	}

	acct, err := store.EmbyUserAccounts.GetByEmbyUserID(store.DB, "emby-u-77")
	if err != nil || acct == nil || acct.ExpiresAt == nil {
		t.Fatalf("expected Hexgate account with expiry saved, got %+v err=%v", acct, err)
	}

	// 4. Reusing one-time token must fail with 410 Gone
	regReq2 := httptest.NewRequest(http.MethodPost, "/api/public/emby-invites/"+createResp.InviteToken+"/register",
		bytes.NewBufferString(`{"username":"bob","password":"password123"}`))
	regReq2.Header.Set("Content-Type", "application/json")
	recReg2 := httptest.NewRecorder()
	router.ServeHTTP(recReg2, regReq2)
	if recReg2.Code != http.StatusGone {
		t.Fatalf("expected 410 Gone on second use, got %d: %s", recReg2.Code, recReg2.Body.String())
	}

	// 5. Duplicate username must fail with 409 Conflict without consuming the invite
	createBody2 := `{"expires_in_hours":24,"max_uses":1,"library_scope":"selected","allowed_library_ids":["lib-movies"]}`
	recCreate2 := httptest.NewRecorder()
	reqCreate2 := httptest.NewRequest(http.MethodPost, "/api/emby/invites", bytes.NewBufferString(createBody2))
	reqCreate2.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recCreate2, reqCreate2)
	var createResp2 struct {
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
		InviteToken string `json:"invite_token"`
	}
	_ = json.Unmarshal(recCreate2.Body.Bytes(), &createResp2)

	dupReq := httptest.NewRequest(http.MethodPost, "/api/public/emby-invites/"+createResp2.InviteToken+"/register",
		bytes.NewBufferString(`{"username":"Alice","password":"password123"}`))
	dupReq.Header.Set("Content-Type", "application/json")
	recDup := httptest.NewRecorder()
	router.ServeHTTP(recDup, dupReq)
	if recDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for duplicate username, got %d: %s", recDup.Code, recDup.Body.String())
	}
	unconsumedInv, _ := store.EmbyInvites.Get(store.DB, createResp2.Data.Code)
	if unconsumedInv.UsedCount != 0 || !unconsumedInv.IsActive {
		t.Fatalf("expected invite to remain unconsumed on duplicate username, got %+v", unconsumedInv)
	}

	// 6. Policy failure rolls back Emby user & releases invite
	mu.Lock()
	failPolicyOnce = true
	mu.Unlock()

	regFailReq := httptest.NewRequest(http.MethodPost, "/api/public/emby-invites/"+createResp2.InviteToken+"/register",
		bytes.NewBufferString(`{"username":"charlie","password":"password123"}`))
	regFailReq.Header.Set("Content-Type", "application/json")
	recFail := httptest.NewRecorder()
	router.ServeHTTP(recFail, regFailReq)
	if recFail.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on policy failure, got %d", recFail.Code)
	}
	mu.Lock()
	delUID := deletedUserID
	mu.Unlock()
	if delUID != "emby-u-77" {
		t.Fatalf("expected Emby user rollback deletion on policy failure")
	}
	releasedInv, _ := store.EmbyInvites.Get(store.DB, createResp2.Data.Code)
	if releasedInv.UsedCount != 0 || !releasedInv.IsActive {
		t.Fatalf("expected invite released after rollback, got %+v", releasedInv)
	}
}

func TestPhase4MediaSegmentsAdminAndBackfillWorker(t *testing.T) {
	fakeIntroDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"intro":{"start_ms":8000,"end_ms":98000,"confidence":0.92}}`))
	}))
	defer fakeIntroDB.Close()

	fakeEmby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/Items") && r.URL.Query().Get("Ids") == "ep-501" {
			_, _ = w.Write([]byte(`{"Items":[{"Id":"ep-501","Type":"Episode","Name":"Pilot","SeriesId":"s-1","SeriesName":"Dark","ParentIndexNumber":1,"IndexNumber":1,"ProviderIds":{"Imdb":"tt5753856","Tmdb":"70523"}}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer fakeEmby.Close()

	router, cleanup := setupPhase4TestEnv(t, fakeEmby.URL, fakeIntroDB.URL)
	defer cleanup()
	segmentHTTPClientForTest = fakeIntroDB.Client()

	// 1. Admin creates manual season intro mark
	markReq := httptest.NewRequest(http.MethodPost, "/api/emby/segments/marks",
		bytes.NewBufferString(`{"series_name":"Dark","tmdb_id":70523,"season_number":1,"from_episode":2,"intro_start_ms":1000,"intro_end_ms":91000,"note":"S01E02+"}`))
	markReq.Header.Set("Content-Type", "application/json")
	recMark := httptest.NewRecorder()
	router.ServeHTTP(recMark, markReq)
	if recMark.Code != http.StatusOK {
		t.Fatalf("save mark failed (%d): %s", recMark.Code, recMark.Body.String())
	}

	// 2. Recheck item enqueues backfill job and worker populates media_segments from fake IntroDB
	recheckReq := httptest.NewRequest(http.MethodPost, "/api/emby/segments/recheck",
		bytes.NewBufferString(`{"item_id":"ep-501"}`))
	recheckReq.Header.Set("Content-Type", "application/json")
	recRecheck := httptest.NewRecorder()
	router.ServeHTTP(recRecheck, recheckReq)
	if recRecheck.Code != http.StatusOK {
		t.Fatalf("recheck failed (%d): %s", recRecheck.Code, recRecheck.Body.String())
	}

	processed := drainMediaSegmentBackfillBatch(context.Background(), 5)
	if processed != 1 {
		t.Fatalf("expected 1 backfill job processed, got %d", processed)
	}

	// 3. Status endpoint reflects 1 ok segment + 1 manual mark + closed circuits
	recStatus := httptest.NewRecorder()
	router.ServeHTTP(recStatus, httptest.NewRequest(http.MethodGet, "/api/emby/segments/status", nil))
	if recStatus.Code != http.StatusOK {
		t.Fatalf("status failed (%d): %s", recStatus.Code, recStatus.Body.String())
	}
	var stResp struct {
		Stats database.MediaSegmentStats `json:"stats"`
	}
	_ = json.Unmarshal(recStatus.Body.Bytes(), &stResp)
	if stResp.Stats.OKCount != 1 || stResp.Stats.ManualMarks != 1 {
		t.Fatalf("unexpected segment status stats: %+v", stResp.Stats)
	}
}

func TestPhase4MediaSegmentsConfigUpdateMissingRecheckAndSeriesRefresh(t *testing.T) {
	var seenIntroDBIMDB string
	fakeIntroDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenIntroDBIMDB = r.URL.Query().Get("imdb_id")
		if seenIntroDBIMDB != "tt0903747" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"intro":{"start_ms":5000,"end_ms":88000,"confidence":0.95}}`))
	}))
	defer fakeIntroDB.Close()

	fakeEmby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/Items") && r.URL.Query().Get("Ids") == "ep-missing":
			// Episode has stale/episode-level IMDb tt8888888, parent series has tt0903747
			_, _ = w.Write([]byte(`{"Items":[{"Id":"ep-missing","Type":"Episode","Name":"Pilot","SeriesId":"s-bb","SeriesName":"Breaking Bad","ParentIndexNumber":1,"IndexNumber":1,"RunTimeTicks":30000000000,"ProviderIds":{"Imdb":"tt8888888","Tmdb":"999999"}}]}`))
		case strings.HasSuffix(r.URL.Path, "/Items") && r.URL.Query().Get("Ids") == "s-bb":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"s-bb","Type":"Series","Name":"Breaking Bad","ProviderIds":{"Imdb":"tt0903747","Tmdb":"1396","Tvdb":"81189"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeEmby.Close()

	router, cleanup := setupPhase4TestEnv(t, fakeEmby.URL, fakeIntroDB.URL)
	defer cleanup()
	segmentHTTPClientForTest = fakeIntroDB.Client()

	// 1. Default status has merge_chapters = true
	recStatus := httptest.NewRecorder()
	router.ServeHTTP(recStatus, httptest.NewRequest(http.MethodGet, "/api/emby/segments/status", nil))
	var st1 struct {
		Config struct {
			MergeChapters bool `json:"merge_chapters"`
			TODBEnabled   bool `json:"todb_enabled"`
		} `json:"config"`
	}
	_ = json.Unmarshal(recStatus.Body.Bytes(), &st1)
	if !st1.Config.MergeChapters || st1.Config.TODBEnabled {
		t.Fatalf("expected default merge_chapters=true, todb_enabled=false; got %+v", st1.Config)
	}

	// 2. PUT /api/emby/segments/config persists updates
	cfgReq := httptest.NewRequest(http.MethodPut, "/api/emby/segments/config",
		bytes.NewBufferString(`{"merge_chapters":false,"todb_enabled":true}`))
	cfgReq.Header.Set("Content-Type", "application/json")
	recCfg := httptest.NewRecorder()
	router.ServeHTTP(recCfg, cfgReq)
	if recCfg.Code != http.StatusOK {
		t.Fatalf("update config failed (%d): %s", recCfg.Code, recCfg.Body.String())
	}
	loadedCfg, err := gcfg.Load(configPath)
	if err != nil {
		t.Fatalf("load saved config: %v", err)
	}
	if loadedCfg.Emby.MediaSegments.IsMergeChaptersEnabled() || !loadedCfg.Emby.MediaSegments.IsTODBEnabled() {
		t.Fatalf("expected saved config merge_chapters=false, todb_enabled=true")
	}

	// Restore todb_enabled=false so only fake IntroDB is queried below
	cfgReq2 := httptest.NewRequest(http.MethodPut, "/api/emby/segments/config",
		bytes.NewBufferString(`{"merge_chapters":true,"todb_enabled":false}`))
	cfgReq2.Header.Set("Content-Type", "application/json")
	recCfg2 := httptest.NewRecorder()
	router.ServeHTTP(recCfg2, cfgReq2)

	// 3. Seed a missing row with bad episode IMDb ID and run missing_only recheck
	_ = store.MediaSegments.UpsertSegment(store.DB, &database.MediaSegment{
		ItemID: "ep-missing", SegmentType: "intro", SeriesID: "s-bb", SeriesName: "Breaking Bad",
		IMDBID: "tt8888888", SeasonNumber: 1, EpisodeNumber: 1, Source: "none", Status: "missing",
	})
	recheckReq := httptest.NewRequest(http.MethodPost, "/api/emby/segments/recheck",
		bytes.NewBufferString(`{"missing_only":true}`))
	recheckReq.Header.Set("Content-Type", "application/json")
	recRecheck := httptest.NewRecorder()
	router.ServeHTTP(recRecheck, recheckReq)
	if recRecheck.Code != http.StatusOK {
		t.Fatalf("recheck missing failed (%d): %s", recRecheck.Code, recRecheck.Body.String())
	}
	var rcResp struct {
		Enqueued int `json:"enqueued"`
	}
	_ = json.Unmarshal(recRecheck.Body.Bytes(), &rcResp)
	if rcResp.Enqueued != 1 {
		t.Fatalf("expected 1 missing item enqueued, got %d", rcResp.Enqueued)
	}

	processed := drainMediaSegmentBackfillBatch(context.Background(), 5)
	if processed != 1 {
		t.Fatalf("expected 1 job processed, got %d", processed)
	}
	if seenIntroDBIMDB != "tt0903747" {
		t.Fatalf("expected manual_recheck to refresh Series IMDb tt0903747, got %q", seenIntroDBIMDB)
	}
	rows, _ := store.MediaSegments.ListByItemID(store.DB, "ep-missing")
	if len(rows) != 1 || rows[0].Status != "ok" || rows[0].EndMs != 88000 {
		t.Fatalf("expected ep-missing upgraded to ok 5000..88000, got %+v", rows)
	}
}
