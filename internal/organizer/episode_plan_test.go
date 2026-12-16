package organizer

import "testing"

func TestBuildDownloadEpisodePlanAbsoluteNumberingAndSplitDetection(t *testing.T) {
	res, err := BuildDownloadEpisodePlan(EpisodePlanBuildInput{
		PlanKey:    "task:anime-pack",
		TMDBID:     9988,
		MediaType:  "tv",
		MediaTitle: "测试长篇动画",
		SeasonHint: 1,
		SeasonEpisodes: map[int]int{
			1: 12,
			2: 12,
		},
		Files: []EpisodePlanFileInput{
			{Index: 0, Path: "Anime/Show - 12 [1080p].mkv", Size: 500},
			{Index: 1, Path: "Anime/Show - 13 [1080p].mkv", Size: 520},
			{Index: 2, Path: "Anime/Show - 14 [1080p].mkv", Size: 530},
			{Index: 3, Path: "Anime/Show - 14 [720p].mkv", Size: 200},
			{Index: 4, Path: "Anime/readme.txt", Size: 10},
		},
	})
	if err != nil {
		t.Fatalf("BuildDownloadEpisodePlan failed: %v", err)
	}
	if !res.SplitPackageDetected {
		t.Fatalf("expected SplitPackageDetected=true")
	}
	if res.TotalCount != 5 || res.SelectedCount != 3 {
		t.Fatalf("expected total=5 selected=3, got total=%d selected=%d", res.TotalCount, res.SelectedCount)
	}

	// File 0: E12 -> S01E12
	if res.Items[0].CanonicalSeason != 1 || res.Items[0].CanonicalEpisode != 12 || !res.Items[0].Selected {
		t.Fatalf("unexpected item 0: %+v", res.Items[0])
	}
	// File 1: absolute E13 -> S02E01
	if res.Items[1].SourceEpisode != 13 || res.Items[1].CanonicalSeason != 2 || res.Items[1].CanonicalEpisode != 1 || res.Items[1].LibrarySeason != 2 || res.Items[1].LibraryEpisode != 1 {
		t.Fatalf("expected absolute E13 -> S02E01, got %+v", res.Items[1])
	}
	// File 2 vs File 3: duplicate S02E02 -> keep larger (530) selected, skip smaller (200)
	if !res.Items[2].Selected || res.Items[3].Selected {
		t.Fatalf("expected larger duplicate selected and smaller skipped: item2=%v item3=%v", res.Items[2].Selected, res.Items[3].Selected)
	}
	// File 4: non-video skipped
	if res.Items[4].Selected {
		t.Fatalf("expected readme.txt skipped")
	}
}

func TestBuildDownloadEpisodePlanPart2SplitAndMultiSeason(t *testing.T) {
	res, err := BuildDownloadEpisodePlan(EpisodePlanBuildInput{
		PlanKey:              "task:part2",
		TMDBID:               5566,
		MediaType:            "tv",
		MediaTitle:           "拆季番",
		LibraryEpisodeOffset: 12,
		Files: []EpisodePlanFileInput{
			{Index: 0, Path: "Show Part 2/Show.S01E01.1080p.mkv", Size: 800},
			{Index: 1, Path: "Show Part 2/Show.S01E02.1080p.mkv", Size: 810},
		},
	})
	if err != nil {
		t.Fatalf("BuildDownloadEpisodePlan failed: %v", err)
	}
	if !res.SplitPackageDetected {
		t.Fatalf("expected Part 2 split package detected")
	}
	if res.Items[0].SourceEpisode != 1 || res.Items[0].CanonicalEpisode != 1 || res.Items[0].LibraryEpisode != 13 {
		t.Fatalf("expected source=1 canonical=1 library=13, got %+v", res.Items[0])
	}
}
