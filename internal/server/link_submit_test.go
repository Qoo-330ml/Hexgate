package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
)

func TestSearchLinkTMDBWithDiscoverPrefersMediaTypeAndYear(t *testing.T) {
	type call struct {
		kind  string
		query string
		year  int
	}
	var calls []call
	discover := func(_ context.Context, kind, query string, year int) ([]organizer.TMDBDiscoverItem, error) {
		calls = append(calls, call{kind: kind, query: query, year: year})
		if kind == "tv" && year == 2026 {
			return []organizer.TMDBDiscoverItem{
				{Kind: "tv", TMDBID: 110812, Title: "黑暗时代：光明时代", OriginalTitle: "Light the Dark", Year: 2012, Popularity: 20, VoteAverage: 8.0},
				{Kind: "tv", TMDBID: 3002026, Title: "把黑夜点燃", OriginalTitle: "Light the Dark", Year: 2026, Popularity: 12, VoteAverage: 7.5},
			}, nil
		}
		return []organizer.TMDBDiscoverItem{
			{Kind: "movie", TMDBID: 706753, Title: "Light in the Dark", Year: 2020, Popularity: 50, VoteAverage: 6.0},
		}, nil
	}

	cands, err := searchLinkTMDBWithDiscover(context.Background(), "tv", "Light the Dark", 2026, discover, nil)
	if err != nil {
		t.Fatalf("searchLinkTMDBWithDiscover returned error: %v", err)
	}
	if len(calls) != 1 || calls[0].kind != "tv" || calls[0].year != 2026 {
		t.Fatalf("expected single targeted tv+2026 search, got calls=%+v", calls)
	}
	if len(cands) != 2 || cands[0].TMDBID != 3002026 || cands[0].Kind != "tv" {
		t.Fatalf("expected 2026 TV show #3002026 ranked first, got %+v", cands)
	}
}

func TestSearchLinkTMDBWithDiscoverFallbacksAndDouban(t *testing.T) {
	type call struct {
		kind  string
		query string
		year  int
	}
	var calls []call
	discover := func(_ context.Context, kind, query string, year int) ([]organizer.TMDBDiscoverItem, error) {
		calls = append(calls, call{kind: kind, query: query, year: year})
		if kind == "tv" && query == "Light the Dark" && year == 2026 {
			return []organizer.TMDBDiscoverItem{
				{Kind: "tv", TMDBID: 3002026, Title: "把黑夜点燃", OriginalTitle: "Light the Dark", Year: 2026},
			}, nil
		}
		return nil, nil
	}
	douban := func(_ context.Context, query, mediaType string) (*organizer.DoubanSubject, error) {
		if query != "把黑夜点燃" || mediaType != "tv" {
			t.Fatalf("unexpected douban args: %q %q", query, mediaType)
		}
		return &organizer.DoubanSubject{Title: "把黑夜点燃", OriginalTitle: "Light the Dark", Year: 2026}, nil
	}

	cands, err := searchLinkTMDBWithDiscover(context.Background(), "tv", "把黑夜点燃", 2026, discover, douban)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cands) != 1 || cands[0].TMDBID != 3002026 {
		t.Fatalf("expected douban-assisted TV match #3002026, got %+v (calls=%+v)", cands, calls)
	}
}

func TestInspectLinkPreservesStrongTVAndEpisodeSelection(t *testing.T) {
	r, _, delivStub, cleanup := setupPhase5ServerTest(t)
	defer cleanup()

	delivStub.shareTitle = "Light.the.Dark.2026.S01.2160p.iQ.WEB-DL.DDP5.1.H.265-Pure@LGS"
	delivStub.shareFiles = make([]subscription.ShareFileEntry, 0, 12)
	for ep := 1; ep <= 12; ep++ {
		name := fmt.Sprintf("Light.the.Dark.2026.S01E%02d.2160p.iQ.WEB-DL.DDP5.1.H.265-Pure@LGS.mkv", ep)
		delivStub.shareFiles = append(delivStub.shareFiles, subscription.ShareFileEntry{
			ID:   fmt.Sprintf("ep-%d", ep),
			Name: name,
			Path: "/" + name,
			Size: int64(900+ep*15) * 1024 * 1024,
		})
	}

	var observedMediaType, observedQuery string
	var observedYear int
	linkTMDBDiscoverFn = func(_ context.Context, _ *sourceSearchDeps, mediaType, query string, year int) ([]linkTMDBCandidate, error) {
		observedMediaType = mediaType
		observedQuery = query
		observedYear = year
		// Simulate worst-case fallback where TMDB only returns a movie candidate.
		return []linkTMDBCandidate{
			{Kind: "movie", TMDBID: 706753, Title: "Light in the Dark", Year: 2020},
		}, nil
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/link/inspect", bytes.NewBufferString(`{
		"input": "https://115cdn.com/s/swln5ws33mt?password=mc74"
	}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("inspect failed: %d %s", w.Code, w.Body.String())
	}

	var resp linkInspectResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal inspect response: %v", err)
	}
	if observedMediaType != "tv" || observedYear != 2026 || observedQuery == "" {
		t.Fatalf("expected TMDB lookup with mediaType=tv year=2026, got type=%q query=%q year=%d", observedMediaType, observedQuery, observedYear)
	}
	if resp.ParsedMediaType != "tv" {
		t.Fatalf("expected strong TV media type preserved as tv, got %q", resp.ParsedMediaType)
	}
	if resp.EpisodePlan == nil {
		t.Fatalf("expected episode_plan to be populated")
	}
	if resp.EpisodePlan.SelectedCount != 12 {
		t.Fatalf("expected all 12 episodes selected, got %d / %d (items=%+v)", resp.EpisodePlan.SelectedCount, resp.EpisodePlan.TotalCount, resp.EpisodePlan.Items)
	}
}

func TestSubmitLinkDirect115ShareTransferWithoutProbe(t *testing.T) {
	r, _, delivStub, cleanup := setupPhase5ServerTest(t)
	defer cleanup()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/link/submit", bytes.NewBufferString(`{
		"url": "https://115cdn.com/s/swln5ws33mt?password=mc74",
		"target": "share_transfer"
	}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("direct share transfer failed: %d %s", w.Code, w.Body.String())
	}
	if delivStub.lastTransfer == nil {
		t.Fatalf("expected TransferShare to be called")
	}
	if delivStub.lastTransfer.ReceiveCode != "mc74" {
		t.Fatalf("expected auto-extracted receive code mc74, got %q", delivStub.lastTransfer.ReceiveCode)
	}
	if len(delivStub.lastTransfer.FileIDs) != 0 {
		t.Fatalf("expected whole-package transfer with empty FileIDs, got %+v", delivStub.lastTransfer.FileIDs)
	}
	if delivStub.lastTransfer.PipelineHint.TMDBID != 0 {
		t.Fatalf("expected unlocked TMDBID=0 for direct transfer, got %d", delivStub.lastTransfer.PipelineHint.TMDBID)
	}
}
