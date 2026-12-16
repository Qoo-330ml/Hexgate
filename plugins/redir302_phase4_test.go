package plugins

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/mediasegments"
)

func newPhase4PluginStore(t *testing.T) *database.Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "phase4.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&database.MediaSegment{},
		&database.MediaSeasonIntroMark{},
		&database.SegmentSourceCircuitState{},
		&database.SegmentBackfillQueue{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return &database.Store{
		DB:            db,
		MediaSegments: database.NewMediaSegmentStore(),
	}
}

func TestRedir302MediaSegmentsInjectionAndChapterMerge(t *testing.T) {
	st := newPhase4PluginStore(t)

	// Fake upstream Emby server returning item metadata + one upstream Recap segment
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/emby/Items" && r.URL.Query().Get("Ids") == "101":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"101","Type":"Episode","Name":"Winter Is Coming","SeriesId":"s1","SeriesName":"Game of Thrones","ParentIndexNumber":1,"IndexNumber":6,"ProviderIds":{}}]}`))
		case r.URL.Path == "/emby/Items" && r.URL.Query().Get("Ids") == "s1":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"s1","Name":"Game of Thrones","ProviderIds":{"Imdb":"tt0944947","Tmdb":"1399"}}]}`))
		case r.URL.Path == "/emby/MediaSegments/101":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"up-1","ItemId":"101","Type":"Recap","StartTicks":0,"EndTicks":150000000}],"TotalRecordCount":1}`))
		case r.URL.Path == "/emby/Users/u1/Items/101":
			_, _ = w.Write([]byte(`{"Id":"101","Name":"Winter Is Coming","Chapters":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	// Seed cached credits + manual season intro mark (from ep 5 -> 2s..102s)
	_ = st.MediaSegments.UpsertSegment(st.DB, &database.MediaSegment{
		ItemID: "101", SegmentType: "credits", StartMs: 3000000, EndMs: 3120000, Source: "todb", Status: "ok", CheckedAt: time.Now(),
	})
	_ = st.MediaSegments.UpsertSeasonIntroMark(st.DB, &database.MediaSeasonIntroMark{
		SeriesKey: "tmdb:1399", TMDBID: 1399, SeasonNumber: 1, FromEpisode: 5, IntroStartMs: 2000, IntroEndMs: 102000,
	})

	enabled := true
	r := &Redir302{
		EmbyURL:                    embySrv.URL,
		EmbyAPIKey:                 "test-key",
		MediaSegmentsEnabled:       &enabled,
		MediaSegmentsMergeChapters: true,
		logger:                     zap.NewNop(),
		store:                      st,
	}

	// 1. Intercept GET /emby/MediaSegments/101
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/emby/MediaSegments/101", nil)
	if err := r.ServeHTTP(rec, req, nil); err != nil {
		t.Fatalf("ServeHTTP MediaSegments: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("X-Hexgate-Segments"); got != "merged" {
		t.Fatalf("expected X-Hexgate-Segments=merged, got %q", got)
	}
	var resp mediasegments.EmbySegmentsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.TotalRecordCount != 3 || len(resp.Items) != 3 {
		t.Fatalf("expected 3 merged segments (Recap + Manual Intro + Cached Outro), got %+v", resp)
	}

	// 2. Intercept GET /emby/Users/u1/Items/101 with MergeChapters=true
	recDetail := httptest.NewRecorder()
	reqDetail := httptest.NewRequest(http.MethodGet, "/emby/Users/u1/Items/101", nil)
	if err := r.ServeHTTP(recDetail, reqDetail, nil); err != nil {
		t.Fatalf("ServeHTTP Detail: %v", err)
	}
	if recDetail.Code != http.StatusOK || recDetail.Header().Get("X-Hexgate-Chapters-Merged") != "1" {
		t.Fatalf("expected chapter merge header, code=%d header=%q", recDetail.Code, recDetail.Header().Get("X-Hexgate-Chapters-Merged"))
	}
	var detail map[string]any
	if err := json.Unmarshal(recDetail.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	chapters, _ := detail["Chapters"].([]any)
	if len(chapters) != 3 {
		t.Fatalf("expected 3 injected chapter markers (IntroStart, IntroEnd, CreditsStart), got %d", len(chapters))
	}
}

func TestRedir302MediaSegmentsEnqueuesBackfillOnCacheMiss(t *testing.T) {
	st := newPhase4PluginStore(t)
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/emby/Items" && r.URL.Query().Get("Ids") == "202":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"202","Type":"Episode","Name":"Pilot","SeriesId":"s2","SeriesName":"Severance","ParentIndexNumber":1,"IndexNumber":1,"ProviderIds":{"Imdb":"tt11280740","Tmdb":"95396"}}]}`))
		case r.URL.Path == "/emby/MediaSegments/202":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	enabled := true
	r := &Redir302{
		EmbyURL:              embySrv.URL,
		EmbyAPIKey:           "test-key",
		MediaSegmentsEnabled: &enabled,
		logger:               zap.NewNop(),
		store:                st,
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/MediaSegments/202", nil)
	if err := r.ServeHTTP(rec, req, nil); err != nil {
		t.Fatalf("ServeHTTP: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 even on upstream 404, got %d", rec.Code)
	}

	// Wait briefly for async backfill enqueue goroutine
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		jobs, _ := st.MediaSegments.ListBackfillQueue(st.DB, 10)
		if len(jobs) == 1 && jobs[0].ItemID == "202" && jobs[0].Reason == "playback" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected item 202 to be enqueued for async playback backfill")
}
