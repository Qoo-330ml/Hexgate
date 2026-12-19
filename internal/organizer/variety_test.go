package organizer

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestVarietyParserAllPTConventions(t *testing.T) {
	tests := []struct {
		name         string
		file         string
		wantSeason   int
		wantEp       int
		wantPart     string
		wantPartNum  int
		wantKind     string
		wantVariant  string
		wantAirDate  string
		wantTitleSub string
	}{
		{
			name:        "alpha suffix a",
			file:        "Ride.the.Wind.2024.S05E01a.2160p.WEB-DL.H265.AAC-ADWeb.mp4",
			wantSeason:  5,
			wantEp:      1,
			wantPart:    "part",
			wantPartNum: 1,
			wantKind:    ContentKindMain,
		},
		{
			name:        "alpha suffix B uppercase",
			file:        "Call.Me.by.Fire.S04E02B.2024.2160p.WEB-DL.H.265.AAC-QHstudIo.mp4",
			wantSeason:  4,
			wantEp:      2,
			wantPart:    "part",
			wantPartNum: 2,
			wantKind:    ContentKindMain,
		},
		{
			name:        "hyphen sub-part -1",
			file:        "Whos.the.Murderer.S09E01-1.2024.2160p.WEB-DL.H265.AAC-HHWEB.mkv",
			wantSeason:  9,
			wantEp:      1,
			wantPart:    "part",
			wantPartNum: 1,
			wantKind:    ContentKindMain,
		},
		{
			name:        "dot sub-part EP03.2",
			file:        "50km.Taohuawu.S04.EP03.2.2024.1080p.WEB-DL.H265.AAC-HaresWEB.mp4",
			wantSeason:  4,
			wantEp:      3,
			wantPart:    "part",
			wantPartNum: 2,
			wantKind:    ContentKindMain,
		},
		{
			name:        "Pt2 shorthand",
			file:        "Great.Escape.S06E01.Pt2.2024.2160p.WEB-DL.H265.AAC-ADWeb.mp4",
			wantSeason:  6,
			wantEp:      1,
			wantPart:    "part",
			wantPartNum: 2,
			wantKind:    ContentKindMain,
		},
		{
			name:        "P3 shorthand",
			file:        "Sisters.Who.Make.Waves.S04E02.P3.1080p.WEB-DL.H264.AAC-OurTV.mp4",
			wantSeason:  4,
			wantEp:      2,
			wantPart:    "part",
			wantPartNum: 3,
			wantKind:    ContentKindMain,
		},
		{
			name:         "CJK isolated 中",
			file:         "大侦探.S09E02.中.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
			wantSeason:   9,
			wantEp:       2,
			wantPart:     "part",
			wantPartNum:  2,
			wantKind:     ContentKindMain,
			wantTitleSub: "大侦探",
		},
		{
			name:         "CJK season + period + 上 + airDate",
			file:         "再见爱人.第4季.第03期上.20241031.2160p.WEB-DL.H265.AAC-ADWeb.mp4",
			wantSeason:   4,
			wantEp:       3,
			wantPart:     "part",
			wantPartNum:  1,
			wantKind:     ContentKindMain,
			wantAirDate:  "2024-10-31",
			wantTitleSub: "再见爱人",
		},
		{
			name:         "CJK bracketed （下） + period only",
			file:         "现在就出发2.第2期（下）.20241102.1080p.WEB-DL.H264.AAC-BlackTV.mp4",
			wantSeason:   1,
			wantEp:       2,
			wantPart:     "part",
			wantPartNum:  3,
			wantKind:     ContentKindMain,
			wantAirDate:  "2024-11-02",
			wantTitleSub: "现在就出发2",
		},
		{
			name:         "pure date variety + Part2",
			file:         "Hello.Saturday.20240518.Part2.1080p.WEB-DL.H265.AAC-QHstudIo.mp4",
			wantSeason:   0,
			wantEp:       0,
			wantPart:     "part",
			wantPartNum:  2,
			wantKind:     ContentKindMain,
			wantAirDate:  "2024-05-18",
			wantTitleSub: "Hello Saturday",
		},
		{
			name:        "Korean variety absolute ep + YYMMDD",
			file:        "Running.Man.E700.240414.1080p.WEB-DL.H264.AAC-F1RST.mp4",
			wantSeason:  1,
			wantEp:      700,
			wantKind:    ContentKindMain,
			wantAirDate: "2024-04-14",
		},
		{
			name:        "pilot with 上",
			file:        "Great.Escape.S06E00.先导片上.2024.2160p.WEB-DL.H265.AAC-ADWeb.mp4",
			wantSeason:  6,
			wantEp:      0,
			wantPart:    "part",
			wantPartNum: 1,
			wantKind:    ContentKindPilot,
			wantVariant: "先导片",
		},
		{
			name:        "CJK 加更版 extra",
			file:        "Great.Escape.S06E01.加更版.2024.2160p.WEB-DL.H265.AAC-ADWeb.mp4",
			wantSeason:  6,
			wantEp:      1,
			wantPart:    "extra",
			wantKind:    ContentKindExtra,
			wantVariant: "加更",
		},
		{
			name:        "Latin Plus extra",
			file:        "Great.Escape.S06E01.Plus.2024.2160p.WEB-DL.H265.AAC-ADWeb.mp4",
			wantSeason:  6,
			wantEp:      1,
			wantPart:    "extra",
			wantKind:    ContentKindExtra,
			wantVariant: "Plus",
		},
		{
			name:        "Latin Pure extra",
			file:        "Singer.2024.S09E01.Pure.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
			wantSeason:  9,
			wantEp:      1,
			wantPart:    "extra",
			wantKind:    ContentKindExtra,
			wantVariant: "纯享",
		},
		{
			name:       "anime 第三期 + [08] keeps season=3 ep=8",
			file:       "[字幕组][某某番 第三期][08][简日内嵌].mp4",
			wantSeason: 3,
			wantEp:     8,
			wantKind:   ContentKindMain,
		},
		{
			name:         "movie title containing 上/中/下 must not trigger part",
			file:         "海上钢琴师.The.Legend.of.1900.1998.1080p.BluRay.x264.mkv",
			wantSeason:   0,
			wantEp:       0,
			wantPart:     "",
			wantPartNum:  0,
			wantKind:     "",
			wantTitleSub: "海上钢琴师",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseMediaName(tc.file)
			if got.Season != tc.wantSeason || got.Episode != tc.wantEp {
				t.Fatalf("S/E = S%02dE%02d, want S%02dE%02d (full: %+v)", got.Season, got.Episode, tc.wantSeason, tc.wantEp, got)
			}
			if got.EpisodePart != tc.wantPart || got.EpisodePartNum != tc.wantPartNum {
				t.Fatalf("Part = (%q, %d), want (%q, %d)", got.EpisodePart, got.EpisodePartNum, tc.wantPart, tc.wantPartNum)
			}
			if got.ContentKind != tc.wantKind {
				t.Fatalf("ContentKind = %q, want %q", got.ContentKind, tc.wantKind)
			}
			if tc.wantVariant != "" && got.VariantLabel != tc.wantVariant {
				t.Fatalf("VariantLabel = %q, want %q", got.VariantLabel, tc.wantVariant)
			}
			if got.AirDate != tc.wantAirDate {
				t.Fatalf("AirDate = %q, want %q", got.AirDate, tc.wantAirDate)
			}
			if tc.wantTitleSub != "" && !strings.Contains(got.Title, tc.wantTitleSub) {
				t.Fatalf("Title = %q, want to contain %q", got.Title, tc.wantTitleSub)
			}
		})
	}
}

func TestVarietyAlign_WholeEpisodeTMDBStackingAndExtras(t *testing.T) {
	// TMDB 按每周整期 1 集收录（共 3 集，无拆集标题，未收录先导片）
	match := &TMDBMatch{
		ID:       90001,
		Type:     "tv",
		Title:    "大侦探",
		Year:     2016,
		GenreIDs: []int{10764},
		Seasons: []TMDBSeasonSummary{
			{
				Number:       9,
				EpisodeCount: 3,
				Episodes: []TMDBEpisodeSummary{
					{Number: 1, Name: "沉默的三面羊", AirDate: "2024-02-14"},
					{Number: 2, Name: "夕晖往事", AirDate: "2024-02-21"},
					{Number: 3, Name: "黑蛋大劫案", AirDate: "2024-02-28"},
				},
			},
		},
	}

	files := []string{
		"大侦探.S09E00.先导片.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
		"大侦探.S09E01.上.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
		"大侦探.S09E01.中.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
		"大侦探.S09E01.下.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
		"大侦探.S09E01.加更版.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
		"大侦探.S09E02.上.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
		"大侦探.S09E02.下.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
		"大侦探.S09E03.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
	}

	parsed := make([]ParsedName, len(files))
	for i, f := range files {
		parsed[i] = ParseMediaName(f)
	}
	aligned := NormalizeEpisodeSequenceForMatch(parsed, match)

	// 0: 先导片在 TMDB 未收录 -> 归入 extras
	if !ShouldArchiveToExtras(aligned[0], files[0]) {
		t.Fatalf("expected unrecorded pilot to archive to extras: %+v", aligned[0])
	}
	if got := FormatExtraFileNameWithFields(match, aligned[0], ".mp4", nil); got != "大侦探 - S09E00 - 先导片.mp4" {
		t.Fatalf("pilot extra name = %q", got)
	}

	// 1..3: E01 上/中/下 -> part1/part2/part3
	wantMain := map[int]string{
		1: "大侦探 - S09E01 - part1.mp4",
		2: "大侦探 - S09E01 - part2.mp4",
		3: "大侦探 - S09E01 - part3.mp4",
		// 5..6: E02 上/下（无中）-> 密集压缩为 part1/part2
		5: "大侦探 - S09E02 - part1.mp4",
		6: "大侦探 - S09E02 - part2.mp4",
		// 7: E03 整集 -> S09E03（绝不偏移）
		7: "大侦探 - S09E03.mp4",
	}
	for idx, want := range wantMain {
		if ShouldArchiveToExtras(aligned[idx], files[idx]) {
			t.Fatalf("idx %d should be main episode, not extra", idx)
		}
		got := FormatEpisodeFileNameWithFields(match, aligned[idx], ".mp4", nil)
		if got != want {
			t.Fatalf("idx %d got %q, want %q (parsed=%+v)", idx, got, want, aligned[idx])
		}
	}

	// 4: 加更版 -> 归入 extras
	if !ShouldArchiveToExtras(aligned[4], files[4]) {
		t.Fatalf("expected 加更版 to archive to extras")
	}
	if got := FormatExtraFileNameWithFields(match, aligned[4], ".mp4", nil); got != "大侦探 - S09E01 - 加更.mp4" {
		t.Fatalf("extra name = %q", got)
	}
}

func TestVarietyAlign_SplitEpisodeTMDBFlattenAndSingleEpisodeTracking(t *testing.T) {
	// TMDB 按半期顺延收录（第1期上/下、第2期整集、第3期上/下）
	match := &TMDBMatch{
		ID:       90002,
		Type:     "tv",
		Title:    "乘风",
		Year:     2020,
		GenreIDs: []int{10764},
		Seasons: []TMDBSeasonSummary{
			{
				Number:       5,
				EpisodeCount: 5,
				Episodes: []TMDBEpisodeSummary{
					{Number: 1, Name: "第1期上：初舞台开启", AirDate: "2024-04-19"},
					{Number: 2, Name: "第1期下：初舞台收官", AirDate: "2024-04-20"},
					{Number: 3, Name: "第2期：一公选曲", AirDate: "2024-04-26"},
					{Number: 4, Name: "第3期上：一公竞演", AirDate: "2024-05-03"},
					{Number: 5, Name: "第3期下：一公淘汰", AirDate: "2024-05-04"},
				},
			},
		},
	}

	// 单集追更场景：目录里只有第 3 期上/下，没有 E01/E02，仍应靠 P2 标题锚定精准映射到 S05E04 / S05E05
	files := []string{
		"Ride.the.Wind.2024.S05E03.上.2160p.WEB-DL.H265.AAC-ADWeb.mp4",
		"Ride.the.Wind.2024.S05E03.下.2160p.WEB-DL.H265.AAC-ADWeb.mp4",
	}
	parsed := []ParsedName{ParseMediaName(files[0]), ParseMediaName(files[1])}
	aligned := NormalizeEpisodeSequenceForMatch(parsed, match)

	if got := FormatEpisodeFileNameWithFields(match, aligned[0], ".mp4", nil); got != "乘风 - S05E04.mp4" {
		t.Fatalf("single-ep tracking part1 = %q, want 乘风 - S05E04.mp4", got)
	}
	if got := FormatEpisodeFileNameWithFields(match, aligned[1], ".mp4", nil); got != "乘风 - S05E05.mp4" {
		t.Fatalf("single-ep tracking part2 = %q, want 乘风 - S05E05.mp4", got)
	}
}

func TestVarietyAlign_BroadcastDateDirectMatch(t *testing.T) {
	// 场景 A：TMDB 当天 1 集 -> 同集堆叠 part1/part2
	wholeMatch := &TMDBMatch{
		ID:       90003,
		Type:     "tv",
		Title:    "你好，星期六",
		Year:     2022,
		GenreIDs: []int{10767},
		Seasons: []TMDBSeasonSummary{
			{
				Number:       3,
				Name:         "2024",
				AirDateYear:  2024,
				EpisodeCount: 25,
				Episodes: []TMDBEpisodeSummary{
					{Number: 20, Name: "夏日限定派对", AirDate: "2024-05-18"},
				},
			},
		},
	}
	files := []string{
		"Hello.Saturday.20240518.Part1.1080p.WEB-DL.H265.AAC-QHstudIo.mp4",
		"Hello.Saturday.20240518.Part2.1080p.WEB-DL.H265.AAC-QHstudIo.mp4",
	}
	aligned := NormalizeEpisodeSequenceForMatch([]ParsedName{ParseMediaName(files[0]), ParseMediaName(files[1])}, wholeMatch)
	if got := FormatEpisodeFileNameWithFields(wholeMatch, aligned[0], ".mp4", nil); got != "你好，星期六 - S03E20 - part1.mp4" {
		t.Fatalf("whole date match part1 = %q", got)
	}
	if got := FormatEpisodeFileNameWithFields(wholeMatch, aligned[1], ".mp4", nil); got != "你好，星期六 - S03E20 - part2.mp4" {
		t.Fatalf("whole date match part2 = %q", got)
	}

	// 场景 B：TMDB 当天 2 集 -> 直接一对一展平到 E20 / E21
	splitMatch := cloneTMDBMatch(wholeMatch)
	splitMatch.Seasons[0].Episodes = []TMDBEpisodeSummary{
		{Number: 20, Name: "20240518 上", AirDate: "2024-05-18"},
		{Number: 21, Name: "20240518 下", AirDate: "2024-05-18"},
	}
	alignedSplit := NormalizeEpisodeSequenceForMatch([]ParsedName{ParseMediaName(files[0]), ParseMediaName(files[1])}, splitMatch)
	if got := FormatEpisodeFileNameWithFields(splitMatch, alignedSplit[0], ".mp4", nil); got != "你好，星期六 - S03E20.mp4" {
		t.Fatalf("split date match part1 = %q", got)
	}
	if got := FormatEpisodeFileNameWithFields(splitMatch, alignedSplit[1], ".mp4", nil); got != "你好，星期六 - S03E21.mp4" {
		t.Fatalf("split date match part2 = %q", got)
	}
}

func TestVarietyAlign_PilotAsE01AndSpecialSeason(t *testing.T) {
	// 场景 1：TMDB Season 1 E01 本身就是先导片 -> E00 落 S01E01，原正片 E01 顺延为 S01E02
	matchPilotE01 := &TMDBMatch{
		ID:       90004,
		Type:     "tv",
		Title:    "测试综艺",
		GenreIDs: []int{10764},
		Seasons: []TMDBSeasonSummary{
			{
				Number:       1,
				EpisodeCount: 2,
				Episodes: []TMDBEpisodeSummary{
					{Number: 1, Name: "先导片：集结出发", AirDate: "2024-06-01"},
					{Number: 2, Name: "第一期：正式开录", AirDate: "2024-06-08"},
				},
			},
		},
	}
	parsed := []ParsedName{
		ParseMediaName("测试综艺.S01E00.先导片.1080p.WEB-DL.mp4"),
		ParseMediaName("测试综艺.S01E01.1080p.WEB-DL.mp4"),
	}
	aligned := NormalizeEpisodeSequenceForMatch(parsed, matchPilotE01)
	if aligned[0].Season != 1 || aligned[0].Episode != 1 {
		t.Fatalf("pilot as E01 got S%02dE%02d", aligned[0].Season, aligned[0].Episode)
	}
	if aligned[1].Season != 1 || aligned[1].Episode != 2 {
		t.Fatalf("main ep after pilot shift got S%02dE%02d", aligned[1].Season, aligned[1].Episode)
	}

	// 场景 2：TMDB Season 0 收录先导片 -> E00 归入 S00E01，正片保持 S01E01
	matchSpecial := &TMDBMatch{
		ID:       90005,
		Type:     "tv",
		Title:    "测试综艺2",
		GenreIDs: []int{10764},
		Seasons: []TMDBSeasonSummary{
			{
				Number: 0,
				Episodes: []TMDBEpisodeSummary{
					{Number: 1, Name: "第一季先导片", AirDate: "2024-05-25"},
				},
			},
			{
				Number:       1,
				AirDateYear:  2024,
				EpisodeCount: 1,
				Episodes: []TMDBEpisodeSummary{
					{Number: 1, Name: "初遇", AirDate: "2024-06-01"},
				},
			},
		},
	}
	alignedSp := NormalizeEpisodeSequenceForMatch(parsed, matchSpecial)
	if alignedSp[0].Season != 0 || alignedSp[0].Episode != 1 {
		t.Fatalf("pilot in S00 got S%02dE%02d", alignedSp[0].Season, alignedSp[0].Episode)
	}
	if alignedSp[1].Season != 1 || alignedSp[1].Episode != 1 {
		t.Fatalf("main ep with S00 pilot got S%02dE%02d", alignedSp[1].Season, alignedSp[1].Episode)
	}
}

func TestPlanDirectTargets_VarietyStackingAndExtrasArchive(t *testing.T) {
	plan, err := PlanDirectTargets(context.Background(), DirectTargetInput{
		Task: gcfg.OrganizerTask{
			Name:           "综艺整理",
			TaskType:       "cloud",
			TVDestPath:     "video/tv",
			TVNamingFields: []string{"quality", "source"},
		},
		TVPolicy: gcfg.CategoryPolicy{
			{Name: "国产综艺", GenreIDs: "10764", OriginCountry: "CN"},
		},
		MediaType: "tv",
		TMDBID:    90001,
		Title:     "大侦探",
		Year:      2016,
		Match: &TMDBMatch{
			ID:            90001,
			Type:          "tv",
			Title:         "大侦探",
			Year:          2016,
			GenreIDs:      []int{10764},
			OriginCountry: []string{"CN"},
			Seasons: []TMDBSeasonSummary{
				{
					Number:       9,
					EpisodeCount: 2,
					Episodes: []TMDBEpisodeSummary{
						{Number: 1, Name: "案一", AirDate: "2024-02-14"},
						{Number: 2, Name: "案二", AirDate: "2024-02-21"},
					},
				},
			},
		},
		Files: []string{
			"/dl/大侦探.S09E01.上.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
			"/dl/大侦探.S09E01.下.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
			"/dl/大侦探.S09E01.加更版.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
			"/dl/大侦探.S09E01.Pure.2024.2160p.WEB-DL.H265.AAC-HHWEB.mp4",
			"/dl/大侦探.S09E01.sample.2160p.mp4",
		},
	})
	if err != nil {
		t.Fatalf("PlanDirectTargets failed: %v", err)
	}
	if len(plan.Files) != 5 {
		t.Fatalf("len(Files)=%d, want 5", len(plan.Files))
	}

	if plan.Files[0].RemoteTargetPath != "video/tv/国产综艺/大侦探 (2016)/Season 9/大侦探 - S09E01 - part1 - 2160p - WEB-DL.mp4" {
		t.Fatalf("part1 target = %q", plan.Files[0].RemoteTargetPath)
	}
	if plan.Files[1].RemoteTargetPath != "video/tv/国产综艺/大侦探 (2016)/Season 9/大侦探 - S09E01 - part2 - 2160p - WEB-DL.mp4" {
		t.Fatalf("part2 target = %q", plan.Files[1].RemoteTargetPath)
	}
	if plan.Files[2].Skip || plan.Files[2].RemoteTargetPath != "video/tv/国产综艺/大侦探 (2016)/extras/大侦探 - S09E01 - 加更 - 2160p - WEB-DL.mp4" {
		t.Fatalf("extra 加更 target = %+v", plan.Files[2])
	}
	if plan.Files[3].Skip || plan.Files[3].RemoteTargetPath != "video/tv/国产综艺/大侦探 (2016)/extras/大侦探 - S09E01 - 纯享 - 2160p - WEB-DL.mp4" {
		t.Fatalf("extra Pure target = %+v", plan.Files[3])
	}
	if !plan.Files[4].Skip {
		t.Fatalf("sample file must still be skipped")
	}
}

func TestBuildDownloadEpisodePlan_VarietyPartsNotDedupedAndExtrasKept(t *testing.T) {
	res, err := BuildDownloadEpisodePlan(EpisodePlanBuildInput{
		PlanKey:    "task:variety-pack",
		TMDBID:     90001,
		MediaType:  "tv",
		MediaTitle: "大侦探",
		SeasonHint: 9,
		Files: []EpisodePlanFileInput{
			{Index: 0, Path: "大侦探/大侦探.S09E01.上.2160p.WEB-DL.mp4", Size: 4000},
			{Index: 1, Path: "大侦探/大侦探.S09E01.上.1080p.WEB-DL.mp4", Size: 2000},
			{Index: 2, Path: "大侦探/大侦探.S09E01.中.2160p.WEB-DL.mp4", Size: 3000},
			{Index: 3, Path: "大侦探/大侦探.S09E01.下.2160p.WEB-DL.mp4", Size: 3500},
			{Index: 4, Path: "大侦探/大侦探.S09E01.加更版.2160p.WEB-DL.mp4", Size: 1500},
			{Index: 5, Path: "大侦探/大侦探.S09E01.sample.mp4", Size: 100},
		},
	})
	if err != nil {
		t.Fatalf("BuildDownloadEpisodePlan failed: %v", err)
	}
	// 上(2160p)、中、下、加更版 共 4 个选中；上(1080p) 被同 Part 洗版去重；sample 被跳过
	if !res.Items[0].Selected || res.Items[1].Selected {
		t.Fatalf("same-part duplicate should keep 2160p and skip 1080p: item0=%v item1=%v", res.Items[0].Selected, res.Items[1].Selected)
	}
	if !res.Items[2].Selected || !res.Items[3].Selected {
		t.Fatalf("different parts (中/下) must NOT be deduped against 上: item2=%v item3=%v", res.Items[2].Selected, res.Items[3].Selected)
	}
	if !res.Items[4].Selected || !strings.Contains(res.Items[4].Note, "extras") {
		t.Fatalf("加更版 should be selected for extras: %+v", res.Items[4])
	}
	if res.Items[5].Selected {
		t.Fatalf("sample should be skipped")
	}
	if res.SelectedCount != 4 {
		t.Fatalf("SelectedCount=%d, want 4", res.SelectedCount)
	}
}

func TestEnrichVarietySeasonsLazyLoadsAndCaches(t *testing.T) {
	calls := 0
	client := NewTMDBClient("test-key", "zh-CN", "CN")
	client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		body := `{"episodes":[{"episode_number":1,"name":"第1期上","air_date":"2024-04-19"},{"episode_number":2,"name":"第1期下","air_date":"2024-04-20"}]}`
		if req.URL.Path != "/3/tv/90002/season/5" {
			t.Fatalf("unexpected tmdb path: %s", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	match := &TMDBMatch{
		ID:       90002,
		Type:     "tv",
		Title:    "乘风",
		GenreIDs: []int{10764},
		Seasons:  []TMDBSeasonSummary{{Number: 5, EpisodeCount: 2}},
	}
	eps := []ParsedName{ParseMediaName("Ride.the.Wind.2024.S05E01a.2160p.WEB-DL.mp4")}

	client.EnrichVarietySeasons(context.Background(), match, eps)
	if calls != 1 || len(match.Seasons[0].Episodes) != 2 {
		t.Fatalf("first enrich calls=%d episodes=%d", calls, len(match.Seasons[0].Episodes))
	}

	// 第二次用新的 match 克隆也应命中客户端内存缓存，不再请求网络
	match2 := &TMDBMatch{
		ID:       90002,
		Type:     "tv",
		Title:    "乘风",
		GenreIDs: []int{10764},
		Seasons:  []TMDBSeasonSummary{{Number: 5, EpisodeCount: 2}},
	}
	client.EnrichVarietySeasons(context.Background(), match2, eps)
	if calls != 1 || len(match2.Seasons[0].Episodes) != 2 {
		t.Fatalf("cached enrich calls=%d episodes=%d", calls, len(match2.Seasons[0].Episodes))
	}
}

func TestVarietyRealPTDualTitleMainFilenames(t *testing.T) {
	// 1. 单文件追更 Part2（即便离线未拉取 TMDB 剧集明细）也必须保留 - part2，不可压扁成 S09E01 撞名
	matchOffline := &TMDBMatch{
		ID:      66001,
		Type:    "tv",
		Title:   "大侦探",
		Seasons: []TMDBSeasonSummary{{Number: 9, EpisodeCount: 12}},
	}
	p1 := ParseMediaName("Who.is.the.Murderer.S09E01.Part2.2160p.WEB-DL.H265.DDP-UBWEB.mkv")
	aligned1 := NormalizeEpisodeSequenceForMatch([]ParsedName{p1}, matchOffline)
	got1 := FormatEpisodeFileNameWithFields(matchOffline, aligned1[0], ".mkv", nil)
	if !aligned1[0].KeepEpisodePart || aligned1[0].EpisodePartNum != 2 || got1 != "大侦探 - S09E01 - part2.mkv" {
		t.Fatalf("offline single-file Part2 lost part suffix: %+v => %q", aligned1[0], got1)
	}

	// 2. 先导片 S05E00.Pilot -> Season 0 命中 S00E01；若未收录则归入 extras
	p2 := ParseMediaName("Sisters.Who.Make.Waves.S05E00.Pilot.1080p.MGTV.WEB-DL.H264.AAC-ADWeb.mkv")
	if p2.ContentKind != ContentKindPilot || p2.Season != 5 || p2.Episode != 0 {
		t.Fatalf("Pilot parse mismatch: %+v", p2)
	}
	matchPilotSp := &TMDBMatch{
		ID:    104001,
		Type:  "tv",
		Title: "乘风",
		Seasons: []TMDBSeasonSummary{
			{Number: 0, EpisodeCount: 1, Episodes: []TMDBEpisodeSummary{{Number: 1, Name: "第5季 先导片", AirDate: "2024-04-12"}}},
			{Number: 5, EpisodeCount: 12, Episodes: []TMDBEpisodeSummary{{Number: 1, Name: "第1期 初舞台", AirDate: "2024-04-19"}}},
		},
	}
	aligned2 := NormalizeEpisodeSequenceForMatch([]ParsedName{p2}, matchPilotSp)
	if aligned2[0].Season != 0 || aligned2[0].Episode != 1 || ShouldArchiveToExtras(aligned2[0], "Sisters.Who.Make.Waves.S05E00.Pilot.1080p.MGTV.WEB-DL.H264.AAC-ADWeb.mkv") {
		t.Fatalf("Pilot should align to S00E01: %+v", aligned2[0])
	}

	// 3-5. Plus / Extra.Cut / Uncut.Pure 均应归入 extras 保留
	extras := []struct {
		file      string
		showTitle string
		wantName  string
	}{
		{
			file:      "Divas.Hit.the.Road.S05E03.Plus.1080p.MGTV.WEB-DL.H264.AAC-HHWEB.mkv",
			showTitle: "花儿与少年",
			wantName:  "花儿与少年 - S05E03 - Plus.mkv",
		},
		{
			file:      "Keep.Running.S08E04.Extra.Cut.2160p.WEB-DL.H265.AAC-UBWEB.mkv",
			showTitle: "奔跑吧",
			wantName:  "奔跑吧 - S08E04 - Extra.mkv",
		},
		{
			file:      "The.Singer.2024.S01E02.Uncut.Pure.2160p.WEB-DL.H265.AAC-ADWeb.mkv",
			showTitle: "歌手2024",
			wantName:  "歌手2024 - S01E02 - 纯享.mkv",
		},
	}
	for _, tc := range extras {
		p := ParseMediaName(tc.file)
		m := &TMDBMatch{ID: 1, Type: "tv", Title: tc.showTitle}
		aligned := NormalizeEpisodeSequenceForMatch([]ParsedName{p}, m)
		if !ShouldArchiveToExtras(aligned[0], tc.file) {
			t.Fatalf("%s expected ArchiveToExtras=true, got %+v", tc.file, aligned[0])
		}
		got := FormatExtraFileNameWithFields(m, aligned[0], ".mkv", nil)
		if got != tc.wantName {
			t.Fatalf("%s extra filename = %q, want %q", tc.file, got, tc.wantName)
		}
	}
}

func TestVarietyRealPT10DualTitleBatch(t *testing.T) {
	// 2. S06E00.SP 保持 pilot（对齐 Season 0）；而 S06E05.SP 识别为 extra（归入 extras）
	pPilotSP := ParseMediaName("Great.Escape.S06E00.SP.1080p.MGTV.WEB-DL.H264.AAC-ADWeb.mkv")
	if pPilotSP.ContentKind != ContentKindPilot {
		t.Fatalf("S06E00.SP expected ContentKindPilot, got %+v", pPilotSP)
	}
	pEpSP := ParseMediaName("Great.Escape.S06E05.SP.1080p.MGTV.WEB-DL.H264.AAC-ADWeb.mkv")
	if pEpSP.ContentKind != ContentKindExtra || pEpSP.VariantLabel != "SP" {
		t.Fatalf("S06E05.SP expected ContentKindExtra(SP), got %+v", pEpSP)
	}

	// 5. 纯日期 + VIP 反查 TMDB 播出日期获得 S03E32 并归入 extras
	matchHello := &TMDBMatch{
		ID: 1005, Type: "tv", Title: "你好，星期六",
		Seasons: []TMDBSeasonSummary{{
			Number: 3, AirDateYear: 2024, EpisodeCount: 52,
			Episodes: []TMDBEpisodeSummary{{Number: 32, Name: "20240810期", AirDate: "2024-08-10"}},
		}},
	}
	pHello := ParseMediaName("Hello.Saturday.20240810.VIP.1080p.MGTV.WEB-DL.H264.AAC-UBWEB.mkv")
	aHello := NormalizeEpisodeSequenceForMatch([]ParsedName{pHello}, matchHello)[0]
	if !ShouldArchiveToExtras(aHello, "Hello.Saturday.20240810.VIP.1080p.MGTV.WEB-DL.H264.AAC-UBWEB.mkv") {
		t.Fatalf("Hello Saturday VIP expected extras archive: %+v", aHello)
	}
	if got := FormatExtraFileNameWithFields(matchHello, aHello, ".mkv", nil); got != "你好，星期六 - S03E32 - VIP.mkv" {
		t.Fatalf("Hello Saturday VIP filename = %q", got)
	}

	// 9. Behind.the.Scenes -> 花絮
	pBTS := ParseMediaName("Heart.Signal.S07E04.Behind.the.Scenes.1080p.TX.WEB-DL.H264.AAC-HHWEB.mkv")
	if pBTS.ContentKind != ContentKindExtra || pBTS.VariantLabel != "花絮" {
		t.Fatalf("Behind.the.Scenes parse mismatch: %+v", pBTS)
	}

	// 10. 年份代季 Run.for.Time.2024.E09.VIP.Plus -> 映射至 2024 对应 Season 4
	matchRun := &TMDBMatch{
		ID: 1010, Type: "tv", Title: "全员加速中",
		Seasons: []TMDBSeasonSummary{
			{Number: 3, AirDateYear: 2023, EpisodeCount: 12},
			{Number: 4, AirDateYear: 2024, EpisodeCount: 12},
		},
	}
	pRun := ParseMediaName("Run.for.Time.2024.E09.VIP.Plus.2160p.MGTV.WEB-DL.H265.DDP-ADWeb.mkv")
	aRun := NormalizeEpisodeSequenceForMatch([]ParsedName{pRun}, matchRun)[0]
	if aRun.Season != 4 || aRun.Episode != 9 || !ShouldArchiveToExtras(aRun, "Run.for.Time.2024.E09.VIP.Plus.2160p.MGTV.WEB-DL.H265.DDP-ADWeb.mkv") {
		t.Fatalf("Run.for.Time.2024.E09.VIP.Plus should map to S04E09 extras: %+v", aRun)
	}
	if got := FormatExtraFileNameWithFields(matchRun, aRun, ".mkv", nil); got != "全员加速中 - S04E09 - VIP.mkv" {
		t.Fatalf("Run for Time VIP filename = %q", got)
	}
}

func TestVarietyRealPT15ExtremeSamples(t *testing.T) {
	// #01 整季大包目录名包含 Complete.Plus.Extras 不应被当成单集衍生文件
	pPack := ParseMediaName("Who.is.the.Murderer.S09.2024.Complete.Plus.Extras.2160p.MGTV.WEB-DL.H265.10bit.AAC-HHWEB")
	if pPack.ContentKind == ContentKindExtra {
		t.Fatalf("complete season pack must not be flagged ContentKindExtra: %+v", pPack)
	}

	// #04 & #14 韩综 E562.240913 / E720.240908
	pLive := ParseMediaName("I.Live.Alone.E562.240913.1080p.WEB-DL.H264.AAC-F1RST.mkv")
	if pLive.Episode != 562 || pLive.AirDate != "2024-09-13" || pLive.ContentKind != ContentKindMain {
		t.Fatalf("I Live Alone parse mismatch: %+v", pLive)
	}
	pRM := ParseMediaName("Running.Man.E720.240908.1080p.WEB-DL.H264.AAC-FRDS.mkv")
	if pRM.Episode != 720 || pRM.AirDate != "2024-09-08" || pRM.ContentKind != ContentKindMain {
		t.Fatalf("Running Man parse mismatch: %+v", pRM)
	}

	// #05 日综 Wednesday.Downtown.2024.10.23.SP：TMDB 常规季有当日 "2時間SP" 时扶正进 Season 1
	pWed := ParseMediaName("Wednesday.Downtown.2024.10.23.SP.1080p.TVer.WEB-DL.H264.AAC-JK.mkv")
	matchWed := &TMDBMatch{
		ID: 5, Type: "tv", Title: "水曜日的Downtown",
		Seasons: []TMDBSeasonSummary{{
			Number: 1, EpisodeCount: 400,
			Episodes: []TMDBEpisodeSummary{{Number: 396, Name: "2時間SP", AirDate: "2024-10-23"}},
		}},
	}
	aWed := NormalizeEpisodeSequenceForMatch([]ParsedName{pWed}, matchWed)[0]
	if aWed.Season != 1 || aWed.Episode != 396 || ShouldArchiveToExtras(aWed, "Wednesday.Downtown.2024.10.23.SP.1080p.TVer.WEB-DL.H264.AAC-JK.mkv") {
		t.Fatalf("TMDB-listed Japanese variety SP should align as main S01E396: %+v", aWed)
	}

	// #08 Stage.Cut.Vertical.Focus.Cam 仅凭英文文件名也应归入 extras 而不覆盖正片 S04E08
	pCam := ParseMediaName("Call.Me.by.Fire.S04E08.Stage.Cut.Vertical.Focus.Cam.1080p.MGTV.WEB-DL.H264.AAC-UBWEB.mkv")
	if pCam.ContentKind != ContentKindExtra || !ShouldArchiveToExtras(pCam, "Call.Me.by.Fire.S04E08.Stage.Cut.Vertical.Focus.Cam.1080p.MGTV.WEB-DL.H264.AAC-UBWEB.mkv") {
		t.Fatalf("Stage.Cut.Vertical.Focus.Cam expected extras archive: %+v", pCam)
	}

	// #11 & #15 带 Part + VIP/Plus 的衍生单集在 extras 中保留 - partN 防撞名
	pVIP := ParseMediaName("Produce.Camp.Asia.S01E02.Part1.VIP.1080p.WeTV.WEB-DL.H264.AAC-HHWEB.mkv")
	if got := FormatExtraFileNameWithFields(&TMDBMatch{Title: "创造营亚洲"}, pVIP, ".mkv", nil); got != "创造营亚洲 - S01E02 - VIP - part1.mkv" {
		t.Fatalf("Part1.VIP extra filename = %q", got)
	}
	pMix := ParseMediaName("Great.Escape.S06E03.Part2.Plus.Uncut.After.Show.2160p.MGTV.TX.WEB-DL.H265.AAC-UBWEB.mkv")
	if got := FormatExtraFileNameWithFields(&TMDBMatch{Title: "密室大逃脱"}, pMix, ".mkv", nil); got != "密室大逃脱 - S06E03 - Plus - part2.mkv" {
		t.Fatalf("Part2.Plus.After.Show extra filename = %q", got)
	}

	// #12 日综 Ame-talk.2024.11.07 不可把日期日份 07 误提取为 E07，并通过日期直连对齐至 S01E712
	pAme := ParseMediaName("Ame-talk.2024.11.07.1080p.HDTV.x264.AAC-JP.mkv")
	if pAme.Episode != 0 || pAme.AirDate != "2024-11-07" {
		t.Fatalf("Ame-talk.2024.11.07 must not misread day 07 as E07: %+v", pAme)
	}
	matchAme := &TMDBMatch{
		ID: 12, Type: "tv", Title: "雨后脱口秀",
		Seasons: []TMDBSeasonSummary{{
			Number: 1, EpisodeCount: 800,
			Episodes: []TMDBEpisodeSummary{{Number: 712, Name: "漫才大好き芸人", AirDate: "2024-11-07"}},
		}},
	}
	aAme := NormalizeEpisodeSequenceForMatch([]ParsedName{pAme}, matchAme)[0]
	if aAme.Season != 1 || aAme.Episode != 712 {
		t.Fatalf("Ame-talk should align to S01E712 by air date: %+v", aAme)
	}
}

func TestBuildDownloadEpisodePlanEnrichesPartAndExtrasMetadata(t *testing.T) {
	res, err := BuildDownloadEpisodePlan(EpisodePlanBuildInput{
		PlanKey:    "variety-pack-test",
		MediaType:  "tv",
		MediaTitle: "大侦探",
		Files: []EpisodePlanFileInput{
			{Index: 0, Path: "Who.is.the.Murderer.S09E01.Part1.2160p.WEB-DL.mkv", Size: 4 << 30},
			{Index: 1, Path: "Who.is.the.Murderer.S09E01.Part2.2160p.WEB-DL.mkv", Size: 4 << 30},
			{Index: 2, Path: "Who.is.the.Murderer.S09E01.Plus.1080p.WEB-DL.mkv", Size: 1 << 30},
			{Index: 3, Path: "Who.is.the.Murderer.S09E00.Pilot.1080p.WEB-DL.mkv", Size: 1 << 30},
			{Index: 4, Path: "Hello.Saturday.20240810.1080p.WEB-DL.mkv", Size: 2 << 30},
			{Index: 5, Path: "Who.is.the.Murderer.S09E01.Sample.mkv", Size: 50 << 20},
		},
	})
	if err != nil {
		t.Fatalf("BuildDownloadEpisodePlan error: %v", err)
	}
	if len(res.Items) != 6 {
		t.Fatalf("expected 6 items, got %d", len(res.Items))
	}

	p1 := res.Items[0]
	if p1.EpisodePartNum != 1 || p1.ContentKind != ContentKindMain || p1.ArchiveTarget != "main" {
		t.Fatalf("Part1 enrich mismatch: %+v", p1)
	}
	p2 := res.Items[1]
	if p2.EpisodePartNum != 2 || p2.ContentKind != ContentKindMain || p2.ArchiveTarget != "main" {
		t.Fatalf("Part2 enrich mismatch: %+v", p2)
	}
	extra := res.Items[2]
	if extra.ContentKind != ContentKindExtra || extra.ArchiveTarget != "extras" || extra.VariantLabel == "" || !extra.Selected {
		t.Fatalf("Plus extra enrich mismatch: %+v", extra)
	}
	pilot := res.Items[3]
	if pilot.ContentKind != ContentKindPilot || pilot.ArchiveTarget != "main" || !pilot.Selected {
		t.Fatalf("Pilot enrich mismatch: %+v", pilot)
	}
	dated := res.Items[4]
	if dated.AirDate != "2024-08-10" || dated.ContentKind != ContentKindMain || !dated.Selected {
		t.Fatalf("AirDate enrich mismatch: %+v", dated)
	}
	sample := res.Items[5]
	if sample.ContentKind != ContentKindSample || sample.ArchiveTarget != "skip" || sample.Selected {
		t.Fatalf("Sample enrich mismatch: %+v", sample)
	}
}
