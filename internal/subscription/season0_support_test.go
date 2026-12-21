package subscription

import (
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestComputeExpectedUnits_Season0OptInOnly(t *testing.T) {
	today := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	media := &database.MediaItem{
		ID:     1,
		Kind:   "tv",
		TMDBID: 86031,
		Title:  "石纪元",
	}
	seasons := []database.MediaSeason{
		{
			MediaItemID:  1,
			SeasonNumber: 0,
			Name:         "特别篇",
			AirDate:      "2022-07-10",
			EpisodeCount: 3,
			EpisodesJSON: mustMarshalJSON([]EpisodeSchedule{
				{Number: 1, Name: "SP1", AirDate: "2022-07-10"},
				{Number: 2, Name: "SP2", AirDate: "2023-01-01"},
				{Number: 3, Name: "龙水", AirDate: "2027-01-10"}, // 未来未播特别篇
			}, "[]"),
		},
		{
			MediaItemID:  1,
			SeasonNumber: 1,
			Name:         "新石纪",
			AirDate:      "2019-07-05",
			EpisodeCount: 2,
			EpisodesJSON: mustMarshalJSON([]EpisodeSchedule{
				{Number: 1, Name: "E1", AirDate: "2019-07-05"},
				{Number: 2, Name: "E2", AirDate: "2019-07-12"},
			}, "[]"),
		},
		{
			MediaItemID:  1,
			SeasonNumber: 2,
			Name:         "未来季",
			AirDate:      "2027-02-01",
			EpisodeCount: 2,
			EpisodesJSON: mustMarshalJSON([]EpisodeSchedule{
				{Number: 1, Name: "E1", AirDate: "2027-02-01"},
				{Number: 2, Name: "E2", AirDate: "2027-02-08"},
			}, "[]"),
		},
	}

	hasSeason := func(units []ExpectedUnit, sn int) int {
		cnt := 0
		for _, u := range units {
			if u.SeasonNumber == sn {
				cnt++
			}
		}
		return cnt
	}

	// 1. 默认空季且不追新季 -> 仅纳入正片季（S01+S02），绝不自动纳入 S00
	defaultUnits := ComputeExpectedUnits(media, seasons, nil, false, nil, nil, today)
	if got := hasSeason(defaultUnits, 0); got != 0 {
		t.Fatalf("default expected units must not auto-include Season 0, got %d S00 units", got)
	}
	if hasSeason(defaultUnits, 1) != 2 || hasSeason(defaultUnits, 2) != 2 {
		t.Fatalf("expected S01=2 and S02=2, got %+v", defaultUnits)
	}

	// 2. 勾选 S01 + 持续追新季 -> 自动追正片未来季 S02，但绝不因 S00 有未播集而自动拉入 S00
	followUnits := ComputeExpectedUnits(media, seasons, []int{1}, true, nil, nil, today)
	if got := hasSeason(followUnits, 0); got != 0 {
		t.Fatalf("followFuture must not auto-pull Season 0 even with unaired special, got %d S00 units", got)
	}
	if hasSeason(followUnits, 1) != 2 || hasSeason(followUnits, 2) != 2 {
		t.Fatalf("expected S01=2 and S02=2 with followFuture, got %+v", followUnits)
	}

	// 3. 显式手动勾选 S00 + S01 -> 正常展开 S00 的 3 集
	optInUnits := ComputeExpectedUnits(media, seasons, []int{0, 1}, false, nil, nil, today)
	if got := hasSeason(optInUnits, 0); got != 3 {
		t.Fatalf("explicitly selected Season 0 should produce 3 units, got %d", got)
	}
	if got := hasSeason(optInUnits, 1); got != 2 {
		t.Fatalf("expected 2 S01 units, got %d", got)
	}

	// 4. 仅勾选 S00 -> 仅展开 S00
	onlyS00Units := ComputeExpectedUnits(media, seasons, []int{0}, false, nil, nil, today)
	if len(onlyS00Units) != 3 || hasSeason(onlyS00Units, 0) != 3 {
		t.Fatalf("expected only 3 S00 units, got %+v", onlyS00Units)
	}
}

func TestSeason0_MatchingSearchHintAndTorrentSelection(t *testing.T) {
	media := &database.MediaItem{
		ID:     1,
		Kind:   "tv",
		TMDBID: 86031,
		Title:  "石纪元",
	}
	seasons := []database.MediaSeason{
		{
			MediaItemID:  1,
			SeasonNumber: 0,
			Name:         "特别篇",
			AirDate:      "2022-07-10",
			EpisodeCount: 3,
			EpisodesJSON: mustMarshalJSON([]EpisodeSchedule{
				{Number: 3, Name: "石纪元 龙水", AirDate: "2022-07-10"},
			}, "[]"),
		},
		{
			MediaItemID:  1,
			SeasonNumber: 1,
			Name:         "新石纪",
			AirDate:      "2019-07-05",
			EpisodeCount: 24,
		},
	}

	// 1. Episode name map preserves Season 0 names.
	epNames := buildEpisodeNameMap(seasons)
	if got := epNames[unitKey{Season: 0, Episode: 3}]; got != "石纪元 龙水" {
		t.Fatalf("expected S00E03 episode name, got %q", got)
	}

	pendingS00 := []database.SubscriptionWantedItem{
		{ID: 100, Kind: "tv", SeasonNumber: 0, EpisodeNumber: 3, AirDate: "2022-07-10"},
	}
	pendingMixed := []database.SubscriptionWantedItem{
		{ID: 100, Kind: "tv", SeasonNumber: 0, EpisodeNumber: 3, AirDate: "2022-07-10"},
		{ID: 101, Kind: "tv", SeasonNumber: 1, EpisodeNumber: 3, AirDate: "2019-07-19"},
	}

	// 2. Single-episode search query includes S00E03.
	queries := buildSearchQueries(media, pendingS00)
	foundS00Query := false
	for _, q := range queries {
		if q == "石纪元 S00E03" {
			foundS00Query = true
			break
		}
	}
	if !foundS00Query {
		t.Fatalf("expected search query '石纪元 S00E03', got %v", queries)
	}

	// 3. Pipeline hint locks SeasonNumber=0 when all units are in Season 0.
	svc := &Service{}
	hint := svc.buildPipelineHint(&database.Subscription{ID: 24}, media, pendingS00)
	if hint.SeasonNumber == nil || *hint.SeasonNumber != 0 {
		t.Fatalf("expected pipeline hint SeasonNumber=0, got %v", hint.SeasonNumber)
	}

	// 4. Explicit S00E03 matches ONLY S00E03, not S01E03.
	s00Title := "石纪元 - S00E03 - 2160p - BDRip.mkv"
	s00Parsed := matcher.ParseCandidate(matcher.CandidateInput{Title: s00Title})
	s00Matched := matchCandidateToPendingUnits("tv", database.ResourceCandidate{Title: s00Title, SourceKind: "pt"}, s00Parsed, matcher.IdentityMatch{Matched: true}, seasons, pendingMixed)
	if len(s00Matched) != 1 || s00Matched[0].SeasonNumber != 0 || s00Matched[0].EpisodeNumber != 3 {
		t.Fatalf("expected explicit S00E03 to match only S00E03, got %+v", s00Matched)
	}

	// 5. Unmarked episode release ("石纪元 - 03") defaults to Season 1 and MUST NOT match S00E03.
	unmarkedTitle := "石纪元 - 03 [1080p][WEB-DL].mkv"
	unmarkedParsed := matcher.ParseCandidate(matcher.CandidateInput{Title: unmarkedTitle})
	unmarkedMatched := matchCandidateToPendingUnits("tv", database.ResourceCandidate{Title: unmarkedTitle, SourceKind: "pt"}, unmarkedParsed, matcher.IdentityMatch{Matched: true}, seasons, pendingS00)
	if len(unmarkedMatched) != 0 {
		t.Fatalf("unmarked episode release must not match Season 0 wanted unit, got %+v", unmarkedMatched)
	}

	// 6. Torrent file selection preserves explicit S00E03 and matches S00E03 wanted unit.
	torrentFiles := []vfsplugin.DownloaderFile{
		{Index: 0, Name: "Dr.STONE/Season 0/石纪元 - S00E03.mkv"},
		{Index: 1, Name: "Dr.STONE/Season 1/石纪元 - S01E03.mkv"},
	}
	idxs, units := matchDownloaderFilesToWantedWithHint(media, torrentFiles, pendingS00, 0)
	if len(idxs) != 1 || idxs[0] != 0 || len(units) != 1 || units[0].SeasonNumber != 0 || units[0].EpisodeNumber != 3 {
		t.Fatalf("expected torrent file index 0 for S00E03, got idxs=%v units=%+v", idxs, units)
	}
}
