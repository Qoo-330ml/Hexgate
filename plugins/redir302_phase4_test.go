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
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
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

func TestRedir302SeriesProviderIDPrecedenceColdCacheSyncAndListInjection(t *testing.T) {
	st := newPhase4PluginStore(t)

	var seenIntroDBIMDB string
	introSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenIntroDBIMDB = r.URL.Query().Get("imdb_id")
		if seenIntroDBIMDB != "tt0903747" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"intro":{"start_ms":12000,"end_ms":30000,"confidence":0.98},"outro":{"start_ms":2800000,"end_ms":2900000,"confidence":0.9}}`))
	}))
	defer introSrv.Close()

	var upstreamSawIfNoneMatch string
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/emby/Users/u1/Items/301":
			upstreamSawIfNoneMatch = r.Header.Get("If-None-Match")
			w.Header().Set("ETag", `"etag-from-emby"`)
			// Episode has its OWN episode-level IMDb/TMDB IDs (tt9999999 / 999999) which must NOT be used instead of parent Series s3!
			_, _ = w.Write([]byte(`{"Id":"301","Type":"Episode","Name":"Pilot","SeriesId":"s3","SeriesName":"Breaking Bad","ParentIndexNumber":1,"IndexNumber":1,"RunTimeTicks":30000000000,"ProviderIds":{"Imdb":"tt9999999","Tmdb":"999999"},"Chapters":[]}`))
		case r.URL.Path == "/emby/Items" && r.URL.Query().Get("Ids") == "s3":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"s3","Type":"Series","Name":"Breaking Bad","ProviderIds":{"Imdb":"tt0903747","Tmdb":"1396","Tvdb":"81189"}}]}`))
		case r.URL.Path == "/emby/Items" && r.URL.Query().Get("Ids") == "303":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"303","Type":"Episode","Name":"And the Bag's in the River","SeriesId":"s3","SeriesName":"Breaking Bad","ParentIndexNumber":1,"IndexNumber":3,"RunTimeTicks":30000000000,"ProviderIds":{}}]}`))
		case r.URL.Path == "/emby/Shows/s3/Episodes":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"301","Type":"Episode","Name":"Pilot","SeriesId":"s3","SeriesName":"Breaking Bad","ParentIndexNumber":1,"IndexNumber":1,"Chapters":[]},{"Id":"302","Type":"Episode","Name":"Cat's in the Bag","SeriesId":"s3","SeriesName":"Breaking Bad","ParentIndexNumber":1,"IndexNumber":2,"Chapters":[]}]}`))
		case r.URL.Path == "/emby/Items/303/PlaybackInfo":
			_, _ = w.Write([]byte(`{"MediaSources":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	enabled := true
	segCfg := &gcfg.EmbyMediaSegmentsConfig{
		Enabled:        &enabled,
		IntroDBEnabled: &enabled,
		IntroDBBaseURL: introSrv.URL,
		MergeChapters:  &enabled,
	}
	r := &Redir302{
		EmbyURL:                    embySrv.URL,
		EmbyAPIKey:                 "test-key",
		MediaSegmentsEnabled:       &enabled,
		MediaSegmentsMergeChapters: true,
		mediaSegmentsCfg:           segCfg,
		segmentHTTPClient:          introSrv.Client(),
		logger:                     zap.NewNop(),
		store:                      st,
	}

	// 1. Cold-cache first visit to episode detail must strip If-None-Match, resolve Series IMDb (tt0903747),
	// fetch from IntroDB inline, clear ETag, and inject Chapters on the FIRST response!
	recDetail := httptest.NewRecorder()
	reqDetail := httptest.NewRequest(http.MethodGet, "/emby/Users/u1/Items/301", nil)
	reqDetail.Header.Set("If-None-Match", `"client-old-etag"`)
	if err := r.ServeHTTP(recDetail, reqDetail, nil); err != nil {
		t.Fatalf("ServeHTTP detail: %v", err)
	}
	if upstreamSawIfNoneMatch != "" {
		t.Fatalf("expected If-None-Match to be stripped before forwarding, got %q", upstreamSawIfNoneMatch)
	}
	if seenIntroDBIMDB != "tt0903747" {
		t.Fatalf("expected Series IMDb tt0903747 sent to IntroDB (not episode tt9999999), got %q", seenIntroDBIMDB)
	}
	if recDetail.Header().Get("X-Hexgate-Chapters-Merged") != "1" {
		t.Fatalf("expected chapters merged on first cold-cache request, header=%q", recDetail.Header().Get("X-Hexgate-Chapters-Merged"))
	}
	if recDetail.Header().Get("ETag") != "" {
		t.Fatalf("expected ETag cleared after chapter injection, got %q", recDetail.Header().Get("ETag"))
	}
	var detail map[string]any
	if err := json.Unmarshal(recDetail.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	chapters, _ := detail["Chapters"].([]any)
	if len(chapters) != 3 {
		t.Fatalf("expected 3 chapter markers (IntroStart, IntroEnd, CreditsStart) on first visit, got %d: %+v", len(chapters), chapters)
	}

	// 2. Episode list endpoint injects cached 301 Chapters and queues uncached 302 for backfill
	recList := httptest.NewRecorder()
	reqList := httptest.NewRequest(http.MethodGet, "/emby/Shows/s3/Episodes?SeasonId=1", nil)
	if err := r.ServeHTTP(recList, reqList, nil); err != nil {
		t.Fatalf("ServeHTTP episodes list: %v", err)
	}
	if recList.Header().Get("X-Hexgate-Chapters-Merged") != "1" {
		t.Fatalf("expected episode list chapters merged")
	}
	var listResp struct {
		Items []struct {
			ID       string `json:"Id"`
			Chapters []any  `json:"Chapters"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Items) != 2 || len(listResp.Items[0].Chapters) != 3 {
		t.Fatalf("expected episode 301 chapters injected in list, got %+v", listResp.Items)
	}

	// 3. PlaybackInfo triggers background segment fetch for uncached episode 303
	recPB := httptest.NewRecorder()
	reqPB := httptest.NewRequest(http.MethodPost, "/emby/Items/303/PlaybackInfo", nil)
	if err := r.ServeHTTP(recPB, reqPB, nil); err != nil {
		t.Fatalf("ServeHTTP PlaybackInfo: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	var found302Queued, found303Saved bool
	for time.Now().Before(deadline) {
		jobs, _ := st.MediaSegments.ListBackfillQueue(st.DB, 20)
		found302Queued = false
		for _, j := range jobs {
			if j.ItemID == "302" {
				found302Queued = true
			}
		}
		segs303, _ := st.MediaSegments.ListByItemID(st.DB, "303")
		found303Saved = len(segs303) == 2
		if found302Queued && found303Saved {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found302Queued || !found303Saved {
		t.Fatalf("expected 302 enqueued from list miss and 303 fetched from PlaybackInfo, got found302Queued=%v found303Saved=%v", found302Queued, found303Saved)
	}
}
