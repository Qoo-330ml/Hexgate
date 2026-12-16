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
