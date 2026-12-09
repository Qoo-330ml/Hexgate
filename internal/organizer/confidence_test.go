package organizer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestEvaluateMatchSanityFlagsSmallFeatureAndAmbiguousTitleYear(t *testing.T) {
	smallFeature := &TMDBMatch{ID: 1, Title: "The Odyssey", Year: 2026, Runtime: 150, Confidence: ConfidenceTitleYear}
	msg := EvaluateMatchSanity(smallFeature, "movie", 80*1024*1024)
	if !strings.Contains(msg, "体积") && !strings.Contains(msg, "MB") {
		t.Fatalf("expected small feature warning, got %q", msg)
	}

	ambiguous := &TMDBMatch{ID: 2, Title: "The Odyssey", Year: 2026, Confidence: ConfidenceTitleYear, AmbiguousCount: 2}
	msg = EvaluateMatchSanity(ambiguous, "movie", 8*1024*1024*1024)
	if !strings.Contains(msg, "同名同年份") {
		t.Fatalf("expected ambiguous title_year warning, got %q", msg)
	}
}

func TestParseMediaNamePreservesBladeRunner2049(t *testing.T) {
	p := ParseMediaName("Blade.Runner.2049.2017.2160p.UHD.BluRay.x265.mkv")
	if p.Year != 2017 {
		t.Fatalf("Year = %d, want 2017", p.Year)
	}
	if !strings.Contains(strings.ToLower(p.Title), "2049") {
		t.Fatalf("Title = %q, expected to preserve 2049", p.Title)
	}

	pNoYear := ParseMediaName("Blade.Runner.2049.2160p.BluRay.mkv")
	if pNoYear.Year != 0 {
		t.Fatalf("future year 2049 should not be treated as release year, got %d", pNoYear.Year)
	}
	if !strings.Contains(strings.ToLower(pNoYear.Title), "2049") {
		t.Fatalf("Title = %q, expected to preserve 2049 when no release year present", pNoYear.Title)
	}
}

func TestCleanDoubanCharacterRole(t *testing.T) {
	if got := CleanDoubanCharacterRole("保罗·厄崔迪 Paul Atreides"); got != "保罗·厄崔迪" {
		t.Fatalf("got %q, want 保罗·厄崔迪", got)
	}
	if got := CleanDoubanCharacterRole("演员 Actor"); got != "" {
		t.Fatalf("placeholder role should become empty, got %q", got)
	}
}

func TestDoubanClientSearchSubjectAndNegativeCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		q := r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		if q == "沙丘2" {
			_, _ = w.Write([]byte(`{"subjects":{"items":[{"target_type":"movie","target":{"id":"35213072","title":"沙丘2","original_title":"Dune: Part Two","year":"2024"}}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"subjects":{"items":[]}}`))
	}))
	defer srv.Close()

	dc := NewDoubanClient()
	dc.baseURL = srv.URL

	subj, err := dc.SearchSubject(context.Background(), "沙丘2", "movie")
	if err != nil || subj == nil || subj.OriginalTitle != "Dune: Part Two" || subj.Year != 2024 {
		t.Fatalf("unexpected douban result: subj=%+v err=%v", subj, err)
	}
	// Second hit served from cache
	_, _ = dc.SearchSubject(context.Background(), "沙丘2", "movie")
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP call (cached), got %d", hits.Load())
	}

	// Negative cache
	_, _ = dc.SearchSubject(context.Background(), "不存在的片", "movie")
	_, _ = dc.SearchSubject(context.Background(), "不存在的片", "movie")
	if hits.Load() != 2 {
		t.Fatalf("expected 1 HTTP call for negative cached query, got %d", hits.Load())
	}
}

func TestCorrectionMemoryOverridesTMDBSearch(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.OrganizerCorrection{}, &database.OrganizerRecordMeta{}); err != nil {
		t.Fatal(err)
	}
	st := &database.Store{
		DB:                   db,
		OrganizerCorrections: database.NewOrganizerCorrectionStore(),
		OrganizerRecords:     database.NewOrganizerRecordStore(),
	}
	svc := NewService("", nil, st)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/3/movie/999999") {
			_, _ = w.Write([]byte(`{"id":999999,"title":"奥德赛 (诺兰版)","release_date":"2026-07-17","runtime":180}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	tmdb := NewTMDBClient("test-key", "zh-CN", "CN")
	tmdb.client = srv.Client()
	tmdb.activeHost = srv.URL

	svc.recordManualCorrection(&database.OrganizerRecord{ID: 1, TMDBID: 111111}, ParsedName{Title: "The Odyssey", Year: 2026}, &TMDBMatch{ID: 999999, Type: "movie", Title: "奥德赛 (诺兰版)"})

	match, err := svc.resolveMediaMatch(context.Background(), tmdb, "movie", "The Odyssey", 2026, "The.Odyssey.2026.mkv", nil)
	if err != nil {
		t.Fatalf("resolveMediaMatch() err = %v", err)
	}
	if match.ID != 999999 || match.Confidence != ConfidenceCorrection {
		t.Fatalf("got match=%+v, want ID=999999 Confidence=%s", match, ConfidenceCorrection)
	}
}
