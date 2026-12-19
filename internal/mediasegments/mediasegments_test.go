package mediasegments

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func newTestStore(t *testing.T) *database.Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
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

func TestCircuitBreakerCategoriesAndWindows(t *testing.T) {
	st := newTestStore(t)
	cb := NewCircuitBreaker(st)
	now := time.Now()

	// Transient failures open only at 3rd consecutive failure
	cb.RecordFailure(SourceIntroDB, 502, "bad gateway", 0, now)
	if ok, _ := cb.Allow(SourceIntroDB, now.Add(time.Second)); !ok {
		t.Fatalf("expected circuit closed after 1 transient failure")
	}
	cb.RecordFailure(SourceIntroDB, 503, "unavailable", 0, now)
	if ok, _ := cb.Allow(SourceIntroDB, now.Add(time.Second)); !ok {
		t.Fatalf("expected circuit closed after 2 transient failures")
	}
	state := cb.RecordFailure(SourceIntroDB, 500, "boom", 0, now)
	if state == nil || state.Category != CircuitCategoryTransient || state.OpenUntil == nil {
		t.Fatalf("expected transient circuit open on 3rd failure, got %+v", state)
	}
	if ok, _ := cb.Allow(SourceIntroDB, now.Add(30*time.Second)); ok {
		t.Fatalf("expected introdb circuit open")
	}

	// TODB circuit is independent
	if ok, _ := cb.Allow(SourceTODB, now.Add(30*time.Second)); !ok {
		t.Fatalf("expected todb circuit still closed")
	}

	// Auth failure opens immediately for 30m
	authState := cb.RecordFailure(SourceTODB, 401, "unauthorized", 0, now)
	if authState.Category != CircuitCategoryAuth || authState.OpenUntil == nil || authState.OpenUntil.Sub(now) < 29*time.Minute {
		t.Fatalf("expected immediate 30m auth circuit open, got %+v", authState)
	}

	// Rate limit respects Retry-After
	cb.RecordSuccess(SourceTODB, now)
	rlState := cb.RecordFailure(SourceTODB, 429, "too many", 20*time.Minute, now)
	if rlState.Category != CircuitCategoryRateLimit || rlState.OpenUntil == nil || rlState.OpenUntil.Sub(now) < 19*time.Minute {
		t.Fatalf("expected 20m rate limit open, got %+v", rlState)
	}
}

func TestDualSourceFetcherFallbackAndValidation(t *testing.T) {
	st := newTestStore(t)
	var introCalls atomic.Int32
	introSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		introCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"intro":{"start_ms":10000,"end_ms":95000,"confidence":0.95}}`))
	}))
	defer introSrv.Close()

	todbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"intro":{"start_ms":12000,"end_ms":90000},"credits":{"start_sec":2400,"end_sec":2520}}`))
	}))
	defer todbSrv.Close()

	enabled := true
	cfg := gcfg.EmbyMediaSegmentsConfig{
		Enabled:        &enabled,
		IntroDBEnabled: &enabled,
		IntroDBBaseURL: introSrv.URL,
		TODBEnabled:    true,
		TODBBaseURL:    todbSrv.URL,
		TODBAPIKey:     "secret-key",
	}

	fetcher := NewFetcher(cfg, st, introSrv.Client())
	res := fetcher.FetchEpisodeSegments(context.Background(), ItemMeta{
		ItemID:        "ep-1",
		IMDBID:        "tt0944947",
		TMDBID:        1399,
		SeasonNumber:  1,
		EpisodeNumber: 1,
	})
	if res.TransientError != nil {
		t.Fatalf("unexpected error: %v", res.TransientError)
	}
	if len(res.Segments) != 2 {
		t.Fatalf("expected 2 merged segments (intro from introdb + credits from todb), got %+v", res.Segments)
	}
	if res.Segments[0].SegmentType != TypeIntro || res.Segments[0].Source != SourceIntroDB || res.Segments[0].EndMs != 95000 {
		t.Fatalf("expected introdb intro preserved, got %+v", res.Segments[0])
	}
	if res.Segments[1].SegmentType != TypeCredits || res.Segments[1].Source != SourceTODB || res.Segments[1].StartMs != 2400000 {
		t.Fatalf("expected todb credits supplemented, got %+v", res.Segments[1])
	}
}

func TestResolvePrecedenceAndChapterMerge(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()

	// Cached IntroDB intro + credits
	_ = st.MediaSegments.UpsertSegment(st.DB, &database.MediaSegment{
		ItemID: "ep-9", SegmentType: TypeIntro, StartMs: 5000, EndMs: 85000, Source: SourceIntroDB, Status: StatusOK, CheckedAt: now,
	})
	_ = st.MediaSegments.UpsertSegment(st.DB, &database.MediaSegment{
		ItemID: "ep-9", SegmentType: TypeCredits, StartMs: 2500000, EndMs: 2600000, Source: SourceTODB, Status: StatusOK, CheckedAt: now,
	})
	// Manual season intro mark overrides intro from ep 5 onwards
	_ = st.MediaSegments.UpsertSeasonIntroMark(st.DB, &database.MediaSeasonIntroMark{
		SeriesKey: "tmdb:1399", TMDBID: 1399, SeasonNumber: 2, FromEpisode: 5, IntroStartMs: 1000, IntroEndMs: 105000,
	})

	upstream := []EmbySegmentItem{
		{ID: "up-intro", ItemID: "ep-9", Type: "Intro", StartTicks: 0, EndTicks: 60000 * TicksPerMillisecond},
		{ID: "up-recap", ItemID: "ep-9", Type: "Recap", StartTicks: 0, EndTicks: 20000 * TicksPerMillisecond},
	}
	resolved := ResolveForItem(st, ItemMeta{
		ItemID: "ep-9", TMDBID: 1399, SeasonNumber: 2, EpisodeNumber: 9,
	}, upstream, now)

	if resolved.SourceTag != "merged" {
		t.Fatalf("expected merged sourceTag, got %s", resolved.SourceTag)
	}
	if len(resolved.EmbyItems) != 3 {
		t.Fatalf("expected 3 items (recap + manual intro + credits), got %+v", resolved.EmbyItems)
	}
	var introFound bool
	for _, seg := range resolved.Segments {
		if seg.SegmentType == TypeIntro {
			introFound = true
			if seg.Source != SourceManual || seg.EndMs != 105000 {
				t.Fatalf("manual mark must override cached & upstream intro, got %+v", seg)
			}
		}
	}
	if !introFound {
		t.Fatalf("intro missing")
	}

	// Chapter compatibility injection
	rawItem := []byte(`{"Id":"ep-9","Name":"Blackwater","Chapters":[{"StartPositionTicks":0,"Name":"Chapter 1"}]}`)
	mergedBody, changed := MergeChaptersJSON(rawItem, resolved.Segments)
	if !changed {
		t.Fatalf("expected chapters to be injected")
	}
	var decoded struct {
		Chapters []map[string]any `json:"Chapters"`
	}
	if err := json.Unmarshal(mergedBody, &decoded); err != nil {
		t.Fatalf("unmarshal merged chapters: %v", err)
	}
	if len(decoded.Chapters) != 4 {
		t.Fatalf("expected 4 chapters (1 original + IntroStart + IntroEnd + CreditsStart), got %d", len(decoded.Chapters))
	}
}

func TestFetcherSkipsIntroDBWithoutIMDBAndUsesTODBV4NullableBounds(t *testing.T) {
	st := newTestStore(t)
	var introCalls atomic.Int32
	introSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		introCalls.Add(1)
		http.Error(w, `{"error":"Invalid query params."}`, http.StatusBadRequest)
	}))
	defer introSrv.Close()

	var gotPath, gotTVDB, gotSeason, gotEpisode string
	todbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTVDB = r.URL.Query().Get("tvdbId")
		gotSeason = r.URL.Query().Get("season")
		gotEpisode = r.URL.Query().Get("episode")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"intro":[{"start_ms":null,"end_ms":85000,"confidence":0.9}],"outro":[{"start_ms":2400000,"end_ms":null,"confidence":0.85}]}`))
	}))
	defer todbSrv.Close()

	enabled := true
	cfg := gcfg.EmbyMediaSegmentsConfig{
		Enabled:        &enabled,
		IntroDBEnabled: &enabled,
		IntroDBBaseURL: introSrv.URL,
		TODBEnabled:    true,
		TODBBaseURL:    todbSrv.URL,
	}

	fetcher := NewFetcher(cfg, st, todbSrv.Client())
	res := fetcher.FetchEpisodeSegments(context.Background(), ItemMeta{
		ItemID:        "ep-v4",
		TMDBID:        1396,
		TVDBID:        81189,
		RunTimeMs:     2580000,
		SeasonNumber:  1,
		EpisodeNumber: 2,
	})
	if res.TransientError != nil {
		t.Fatalf("unexpected error: %v", res.TransientError)
	}
	if introCalls.Load() != 0 {
		t.Fatalf("expected introdb to be skipped when imdb_id is empty, got %d calls", introCalls.Load())
	}
	if gotPath != "/v4/media" || gotTVDB != "81189" || gotSeason != "1" || gotEpisode != "2" {
		t.Fatalf("unexpected TODB v4 request: path=%q tvdbId=%q season=%q episode=%q", gotPath, gotTVDB, gotSeason, gotEpisode)
	}
	if len(res.Segments) != 2 {
		t.Fatalf("expected 2 segments from TODB v4, got %+v", res.Segments)
	}
	if res.Segments[0].SegmentType != TypeIntro || res.Segments[0].StartMs != 0 || res.Segments[0].EndMs != 85000 {
		t.Fatalf("expected nullable start_ms=null normalized to 0..85000, got %+v", res.Segments[0])
	}
	if res.Segments[1].SegmentType != TypeCredits || res.Segments[1].StartMs != 2400000 || res.Segments[1].EndMs != 2580000 {
		t.Fatalf("expected nullable end_ms=null normalized to runtime 2580000, got %+v", res.Segments[1])
	}
}

func TestManualMarkOverwritesExistingIntroChaptersAndItemsListMerge(t *testing.T) {
	rawItem := []byte(`{"Id":"ep-10","Chapters":[{"StartPositionTicks":50000000,"MarkerType":"IntroStart","Name":"Old Intro"},{"StartPositionTicks":600000000,"MarkerType":"IntroEnd","Name":"Old Intro End"},{"StartPositionTicks":1200000000,"MarkerType":"Chapter","Name":"Act 2"}]}`)
	merged, changed := MergeChaptersJSON(rawItem, []ResolvedSegment{
		{SegmentType: TypeIntro, StartMs: 10000, EndMs: 95000, Source: SourceManual, Status: StatusOK},
		{SegmentType: TypeCredits, StartMs: 2500000, EndMs: 2600000, Source: SourceIntroDB, Status: StatusOK},
	})
	if !changed {
		t.Fatalf("expected manual mark to overwrite existing intro markers")
	}
	var decoded struct {
		Chapters []map[string]any `json:"Chapters"`
	}
	if err := json.Unmarshal(merged, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded.Chapters) != 4 {
		t.Fatalf("expected 4 chapters (Act 2 + replaced IntroStart/IntroEnd + CreditsStart), got %d: %+v", len(decoded.Chapters), decoded.Chapters)
	}
	var introStartTicks int64
	for i, ch := range decoded.Chapters {
		if int(ch["ChapterIndex"].(float64)) != i {
			t.Fatalf("expected sequential ChapterIndex %d, got %v", i, ch["ChapterIndex"])
		}
		if ch["MarkerType"] == "IntroStart" {
			introStartTicks = int64(ch["StartPositionTicks"].(float64))
		}
	}
	if introStartTicks != 10000*TicksPerMillisecond {
		t.Fatalf("expected overwritten IntroStart ticks %d, got %d", 10000*TicksPerMillisecond, introStartTicks)
	}

	rawList := []byte(`{"Items":[{"Id":"ep-1","Type":"Episode","Chapters":[]},{"Id":"mv-1","Type":"Movie","Chapters":[]}]}`)
	mergedList, listChanged := MergeChaptersIntoItemsListJSON(rawList, func(item map[string]any) []ResolvedSegment {
		if item["Id"] == "ep-1" {
			return []ResolvedSegment{{SegmentType: TypeIntro, StartMs: 5000, EndMs: 90000, Source: SourceIntroDB, Status: StatusOK}}
		}
		return nil
	})
	if !listChanged {
		t.Fatalf("expected items list merge to mark changed")
	}
	var listDecoded struct {
		Items []struct {
			ID       string           `json:"Id"`
			Chapters []map[string]any `json:"Chapters"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(mergedList, &listDecoded); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listDecoded.Items) != 2 || len(listDecoded.Items[0].Chapters) != 2 || len(listDecoded.Items[1].Chapters) != 0 {
		t.Fatalf("unexpected merged list chapters: %+v", listDecoded.Items)
	}
}
