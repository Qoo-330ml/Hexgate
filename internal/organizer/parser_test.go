package organizer

import "testing"

func TestParseMediaNameMovie(t *testing.T) {
	got := ParseMediaName("The.Matrix.1999.1080p.BluRay.x265.mkv")
	if got.Title != "The Matrix" || got.Year != 1999 {
		t.Fatalf("unexpected parse: %+v", got)
	}
}

func TestParseMediaNameEpisode(t *testing.T) {
	got := ParseMediaName("Some.Show.S02E08.2160p.WEB-DL.mkv")
	if got.Title != "Some Show" || got.Season != 2 || got.Episode != 8 {
		t.Fatalf("unexpected parse: %+v", got)
	}
}

func TestParseMediaNameRecognizesAnimeDiscEpisodeFormats(t *testing.T) {
	tests := []struct {
		name        string
		wantTitle   string
		wantSeason  int
		wantEpisode int
	}{
		{
			name:        "Mobile Suit Gundam Iron 01 [BD 1920x1080 HEVC-10bit AAC (chs&cht,Jpn)].mkv",
			wantTitle:   "Mobile Suit Gundam Iron",
			wantSeason:  1,
			wantEpisode: 1,
		},
		{
			name:        "Mobile Suit Gundam Iron 25 END [BD 1920x1080 HEVC-10bit AAC (chs&cht,Jpn)].mkv",
			wantTitle:   "Mobile Suit Gundam Iron",
			wantSeason:  1,
			wantEpisode: 25,
		},
		{
			name:        "Mobile Suit Gundam Iron S2 01 [BD 1920x1080 HEVC-10bit AAC (chs&cht,Jpn)].mkv",
			wantTitle:   "Mobile Suit Gundam Iron",
			wantSeason:  2,
			wantEpisode: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseMediaName(tt.name)
			if got.Title != tt.wantTitle || got.Season != tt.wantSeason || got.Episode != tt.wantEpisode {
				t.Fatalf("got title=%q season=%d episode=%d, want title=%q season=%d episode=%d", got.Title, got.Season, got.Episode, tt.wantTitle, tt.wantSeason, tt.wantEpisode)
			}
		})
	}
}

func TestParseMediaNameRecognizesYearSeason(t *testing.T) {
	got := ParseMediaName("你好，星期六.H!6.S2026E31.2026.2160p.WEB-DL.H265.AAC-ADWeb.mkv")
	if got.Title != "你好，星期六" || got.Year != 2026 || got.Season != 2026 || got.Episode != 31 {
		t.Fatalf("unexpected parse: %+v", got)
	}
}

func TestParseMediaNameDoesNotIncludeAudioTagsInChineseSeriesTitle(t *testing.T) {
	got := ParseMediaName("蝉.S01E10.第10集.2160p.WEB-DL HDR.H265.DDP 5.1 2Audios.mkv")
	if got.Title != "蝉" || got.Season != 1 || got.Episode != 10 {
		t.Fatalf("unexpected parse: %+v", got)
	}
}

func TestParseMediaNameSeasonOnly(t *testing.T) {
	got := ParseMediaName("The.Ramparts.of.Ice.S01.2026.1080p.NF.WEB-DL.H.264.AAC2.0-HHWEB")
	if got.Title != "The Ramparts of Ice" || got.Year != 2026 || got.Season != 1 || got.Episode != 0 {
		t.Fatalf("unexpected parse: %+v", got)
	}
}

func TestParseMediaNameExcludesChineseSeasonFromTitle(t *testing.T) {
	tests := []struct {
		name       string
		wantYear   int
		wantSeason int
	}{
		{
			name:       "武动乾坤.第1季.Martial.Universe.S01.2019.2160p.WEB-DL.H265.AAC-ADWeb",
			wantYear:   2019,
			wantSeason: 1,
		},
		{
			name:       "武动乾坤.第3季.Martial.Universe.S03.2022.2160p.WEB-DL.H265.AAC-ADWeb",
			wantYear:   2022,
			wantSeason: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseMediaName(tt.name)
			if got.Title != "武动乾坤" || got.Year != tt.wantYear || got.Season != tt.wantSeason {
				t.Fatalf("got title=%q year=%d season=%d, want title=%q year=%d season=%d", got.Title, got.Year, got.Season, "武动乾坤", tt.wantYear, tt.wantSeason)
			}
		})
	}
}

func TestParseMediaNameStripsTMDBTagsBeforeYear(t *testing.T) {
	tests := []struct {
		name      string
		wantTitle string
		wantYear  int
	}{
		{"A-爱国者-2000-[tmdb=2024]", "爱国者", 2000},
		{"暗影蜘蛛侠.2026 - S01E01 - 第 1 集.{tmdb-220102}.mkv", "暗影蜘蛛侠", 2026},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseMediaName(tt.name)
			if got.Title != tt.wantTitle || got.Year != tt.wantYear {
				t.Fatalf("got title=%q year=%d, want title=%q year=%d", got.Title, got.Year, tt.wantTitle, tt.wantYear)
			}
		})
	}
}

func TestParseMediaNameLooseChineseEpisodeBeforeQuality(t *testing.T) {
	got := ParseMediaName("三生三世枕上书.50.4k.mp4")
	if got.Title != "三生三世枕上书" || got.Season != 1 || got.Episode != 50 || got.Quality != "2160p" {
		t.Fatalf("unexpected parse: %+v", got)
	}
}

func TestParseMediaNameDoesNotTreatAudioChannelAsEpisode(t *testing.T) {
	got := ParseMediaName("午夜处刑人 (1983) - 2160p.Ultra HD BluRay.Remux.DoVi.HDR10.HEVC.DTS-HD MA 5.1-Gimy.mkv")
	if got.Title != "午夜处刑人" || got.Year != 1983 || got.Season != 0 || got.Episode != 0 {
		t.Fatalf("unexpected parse: %+v", got)
	}
	if got.Quality != "2160p" || got.Source != "UHD BluRay" || got.ReleaseType != "Remux" || got.VideoCodec != "HEVC" {
		t.Fatalf("unexpected video tags: %+v", got)
	}
	if got.AudioChannels != "5.1" || got.ReleaseGroup != "Gimy" {
		t.Fatalf("unexpected audio/release tags: %+v", got)
	}
	if len(got.HDRFormats) != 2 || got.HDRFormats[0] != "Dolby Vision" || got.HDRFormats[1] != "HDR10" {
		t.Fatalf("unexpected hdr tags: %+v", got.HDRFormats)
	}
}

func TestParseMediaNameExplicitEpisodeWithYear(t *testing.T) {
	got := ParseMediaName("Born.with.Luck.S01E01.2026.2160p.WEB-DL.DV.H.265.DDP5.1-Pure@HiveWeb.mp4")
	if got.Title != "Born with Luck" || got.Year != 2026 || got.Season != 1 || got.Episode != 1 {
		t.Fatalf("unexpected parse: %+v", got)
	}
	if got.Quality != "2160p" || got.Source != "WEB-DL" || got.VideoCodec != "HEVC" {
		t.Fatalf("unexpected video tags: %+v", got)
	}
	if got.AudioCodec != "DDP" || got.AudioChannels != "5.1" || got.ReleaseGroup != "Pure@HiveWeb" {
		t.Fatalf("unexpected audio/release tags: %+v", got)
	}
	if len(got.HDRFormats) != 1 || got.HDRFormats[0] != "Dolby Vision" {
		t.Fatalf("unexpected hdr tags: %+v", got.HDRFormats)
	}
}

func TestFormatMovieFileNameKeepsMediaTags(t *testing.T) {
	parsed := ParseMediaName("午夜处刑人 (1983) - 2160p.Ultra HD BluRay.Remux.DoVi.HDR10.HEVC.DTS-HD MA 5.1-Gimy.mkv")
	got := FormatMovieFileNameWithFields(&TMDBMatch{Title: parsed.Title, Year: parsed.Year}, parsed, ".mkv", []string{"quality", "source", "release_type", "hdr", "video_codec", "audio_codec", "audio_channels"})
	want := "午夜处刑人 (1983) - 2160p - UHD BluRay - Remux - Dolby Vision - HDR10 - HEVC - DTS-HD MA - DTS - 5.1.mkv"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFormatMovieFileNameDefaultsToBaseName(t *testing.T) {
	parsed := ParseMediaName("午夜处刑人 (1983) - 2160p.Ultra HD BluRay.Remux.DoVi.HDR10.HEVC.DTS-HD MA 5.1-Gimy.mkv")
	got := FormatMovieFileName(&TMDBMatch{Title: parsed.Title, Year: parsed.Year}, parsed, ".mkv")
	want := "午夜处刑人 (1983).mkv"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFormatEpisodeFileNameKeepsMediaTags(t *testing.T) {
	parsed := ParseMediaName("Born.with.Luck.S01E01.2026.2160p.WEB-DL.DV.H.265.DDP5.1-Pure@HiveWeb.mp4")
	got := FormatEpisodeFileNameWithFields(&TMDBMatch{Title: parsed.Title, Year: parsed.Year}, parsed, ".mp4", []string{"quality", "source", "hdr", "video_codec", "audio_codec", "audio_channels"})
	want := "Born with Luck - S01E01 - 2160p - WEB-DL - Dolby Vision - HEVC - DDP 5.1.mp4"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFormatEpisodeFileNameKeepsReleaseGroupAfterAudioFields(t *testing.T) {
	parsed := ParseMediaName("The.Eternal.Love.S02E02.2018.2160p.WEB-DL.H265.AAC-HHWEB.mp4")
	got := FormatEpisodeFileNameWithFields(&TMDBMatch{Title: "双世宠妃", Year: 2018, Type: "tv"}, parsed, ".mp4", []string{"quality", "source", "video_codec", "audio_codec", "audio_channels", "audio_language", "subtitle", "release_group"})
	want := "双世宠妃 - S02E02 - 2160p - WEB-DL - HEVC - AAC - HHWEB.mp4"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFormatEpisodeFileNameStripsTMDBTagAndKeepsDDPChannels(t *testing.T) {
	parsed := ParseMediaName("暗影蜘蛛侠.2026 - S01E01 - 第 1 集 - 2160p.Amazon.WEB-DL.DoVi.HDR10.HEVC.DDP.5.1.Atmos.{tmdb-220102}.mkv")
	got := FormatEpisodeFileNameWithFields(&TMDBMatch{Title: parsed.Title, Year: parsed.Year, Type: "tv"}, parsed, ".mkv", []string{"quality", "source", "hdr", "video_codec", "audio_codec", "audio_channels"})
	want := "暗影蜘蛛侠 - S01E01 - 2160p - WEB-DL - Dolby Vision - HDR10 - HEVC - DDP Atmos 5.1.mkv"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNormalizeEpisodeSequenceConvertsPartAndExtraToTMDBEpisodeNumbers(t *testing.T) {
	files := []string{
		"Become.a.Farmer.2023.S01E01.Part1.1080p.WEB-DL.H265.AAC-PTerWEB.mp4",
		"Become.a.Farmer.2023.S01E01.Part2.1080p.WEB-DL.H265.AAC-PTerWEB.mp4",
		"Become.a.Farmer.2023.S01E02.1080p.WEB-DL.H265.AAC-PTerWEB.mp4",
		"Become.a.Farmer.2023.S01E03.1080p.WEB-DL.H265.AAC-PTerWEB.mp4",
		"Become.a.Farmer.2023.S01E04.1080p.WEB-DL.H265.AAC-PTerWEB.mp4",
		"Become.a.Farmer.2023.S01E04.Extra01.1080p.WEB-DL.H265.AAC-PTerWEB.mp4",
		"Become.a.Farmer.2023.S01E05.1080p.WEB-DL.H265.AAC-PTerWEB.mp4",
	}
	episodes := make([]ParsedName, 0, len(files))
	for _, file := range files {
		episodes = append(episodes, ParseMediaName(file))
	}

	episodes = NormalizeEpisodeSequence(episodes)

	want := []string{
		"种地吧 - S01E01.mp4",
		"种地吧 - S01E02.mp4",
		"种地吧 - S01E03.mp4",
		"种地吧 - S01E04.mp4",
		"种地吧 - S01E05.mp4",
		"SKIP",
		"种地吧 - S01E06.mp4",
	}
	for i, parsed := range episodes {
		if parsed.Title != "Become Farmer" || parsed.Year != 2023 || parsed.Season != 1 {
			t.Fatalf("unexpected parse: %+v", parsed)
		}
		if want[i] == "SKIP" {
			if !ShouldSkipEpisode(parsed) {
				t.Fatalf("file %d should be skipped: %+v", i, parsed)
			}
			continue
		}
		got := FormatEpisodeFileName(&TMDBMatch{Title: "种地吧", Year: 2023, Type: "tv"}, parsed, ".mp4")
		if got != want[i] {
			t.Fatalf("file %d got %q, want %q", i, got, want[i])
		}
	}
}

func TestNormalizeEpisodeSequenceForMatchMapsYearSeason(t *testing.T) {
	episodes := []ParsedName{{Title: "你好，星期六", Year: 2026, Season: 2026, Episode: 31}}
	match := &TMDBMatch{Seasons: []TMDBSeasonSummary{{Number: 5, Name: "2026", AirDateYear: 2026, EpisodeCount: 43}}}

	got := NormalizeEpisodeSequenceForMatch(episodes, match)
	if len(got) != 1 || got[0].Season != 5 || got[0].Episode != 31 {
		t.Fatalf("got %+v, want Season 5 Episode 31", got)
	}
}

func TestNormalizeEpisodeSequenceForMatchMapsSplitAnimeBatch(t *testing.T) {
	episodes := make([]ParsedName, 0, 25)
	for episode := 1; episode <= 25; episode++ {
		episodes = append(episodes, ParsedName{Title: "Mobile Suit Gundam Iron", Season: 2, Episode: episode})
	}
	match := &TMDBMatch{Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 50}}}

	got := NormalizeEpisodeSequenceForMatch(episodes, match)
	for i, parsed := range got {
		wantEpisode := i + 26
		if parsed.Season != 1 || parsed.Episode != wantEpisode {
			t.Fatalf("file %d got Season %d Episode %d, want Season 1 Episode %d", i, parsed.Season, parsed.Episode, wantEpisode)
		}
	}
}

func TestNormalizeEpisodeSequenceForMatchDoesNotShiftSingleStandardEpisode(t *testing.T) {
	episodes := []ParsedName{{Title: "Some Show", Season: 2, Episode: 1}}
	match := &TMDBMatch{Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 50}}}

	got := NormalizeEpisodeSequenceForMatch(episodes, match)
	if len(got) != 1 || got[0].Season != 2 || got[0].Episode != 1 {
		t.Fatalf("got %+v, want unchanged Season 2 Episode 1", got)
	}
}

func TestParseChineseAudioAndSubtitleTags(t *testing.T) {
	parsed := ParseMediaName("[SCG-CMCT]复仇者联盟3.2018.1080p.BluRay.x264.DTS.2Audio.AC3.国英双语.中英双字￡CMCT梦幻天堂.mkv")
	got := FormatMovieFileNameWithFields(&TMDBMatch{Title: parsed.Title, Year: parsed.Year}, parsed, ".mkv", []string{"quality", "source", "video_codec", "audio_codec"})
	want := "复仇者联盟3 (2018) - 1080p - BluRay - H.264 - DTS - AC3.mkv"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestParseEpisodeTitleIsNotSeriesTitle(t *testing.T) {
	parsed := ParseMediaName("Game.of.Thrones.S03E09.The.Rains.of.Castamere.1080p.WEB-DL.DD5.1.H.264.[人人影视].mkv")
	got := FormatEpisodeFileNameWithFields(&TMDBMatch{Title: parsed.Title, Year: parsed.Year}, parsed, ".mkv", []string{"quality", "source", "video_codec", "audio_codec", "audio_channels"})
	want := "Game of Thrones - S03E09 - 1080p - WEB-DL - H.264 - DD - 5.1.mkv"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestTMDBTitleCandidatesSplitMixedChineseEnglish(t *testing.T) {
	got := tmdbTitleCandidates("冰雪奇缘2 Frozen II")
	want := []string{"冰雪奇缘2 Frozen II", "冰雪奇缘2", "Frozen II"}
	if len(got) != len(want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %#v, want %#v", got, want)
		}
	}
}

func TestParseMediaNameDecoratedUserBatch(t *testing.T) {
	tests := []struct {
		filename    string
		wantTitle   string
		wantYear    int
		wantSeason  int
		wantEpisode int
	}{
		{`[测试] 阿甘正传.Forrest.Gump.1994.1080p.BluRay.x264.DTS-HD.MA.5.1-收藏版.mkv`, "阿甘正传", 1994, 0, 0},
		{`[新片] 1917.2019.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos-4K组.mkv`, "1917", 2019, 0, 0},
		{`==IMAX== 星际穿越 Interstellar 2014 1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-FGT.mkv`, "星际穿越", 2014, 0, 0},
		{`【港片】无间道2.Infernal.Affairs.II.2003.CHINESE.1080p.BluRay.x264.DTS-人人影视.mkv`, "无间道2", 2003, 0, 0},
		{`[第1集] 繁花.Blossoms.Shanghai.S01E01.2023.2160p.WEB-DL.H265.AAC-YYDS.ts`, "繁花", 2023, 1, 1},
		{`!!!推荐 三体.Three-Body.S01E04.2023.2160p.WEB-DL.H265.DDP5.1-组.mkv`, "三体", 2023, 1, 4},
		{`[修正] 流浪地球2.The.Wandering.Earth.II.2023.2160p.WEB-DL.H265.10bit.DDP5.1-4K组.mkv`, "流浪地球2", 2023, 0, 0},
		{`(2022) 瞬息全宇宙.Everything.Everywhere.All.at.Once.2022.2160p.WEB-DL.DDP5.1.HDR10+.H265-内封中字.mkv`, "瞬息全宇宙", 2022, 0, 0},
		{`【IMAX】 奥本海默.Oppenheimer.2023.2160p.UHD.BluRay.HEVC.DTS-HD.MA.5.1-4K发烧组.mkv`, "奥本海默", 2023, 0, 0},
		{`==典藏== 教父2.The.Godfather.Part.II.1974.REMASTERED.1080p.BluRay.x264.TrueHD.5.1-经典组.mkv`, "教父2", 1974, 0, 0},
		{`《辛德勒的名单》Schindlers.List.1993.1080p.BluRay.x264.DTS-HD.MA.5.1-黑白组.mkv`, "辛德勒的名单", 1993, 0, 0},
		{`[第4集] 最后生还者.The.Last.of.Us.S01E04.2023.2160p.HMAX.WEB-DL.DDP5.1.HDR10+.H265-4K组.mkv`, "最后生还者", 2023, 1, 4},
		{`！人人影视 风骚律师.Better.Call.Saul.S06E03.2022.1080p.AMZN.WEB-DL.DDP5.1.H264-人人.mkv`, "风骚律师", 2022, 6, 3},
		{`[SP] 觉醒年代.The.Age.of.Awakening.S01E02.2021.2160p.WEB-DL.H265.AAC-国产组.mp4`, "觉醒年代", 2021, 1, 2},
		{`===== 漫长的季节.The.Long.Season.S01E04.2023.2160p.WEB-DL.H265.10bit.DDP5.1-国产4K组.mkv`, "漫长的季节", 2023, 1, 4},
		{`(4K) 疯狂动物城.Zootopia.2016.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos-动画组.mkv`, "疯狂动物城", 2016, 0, 0},
		{`(3D) 阿凡达2：水之道.Avatar.The.Way.of.Water.2022.1080p.3D.BluRay.Half-SBS.x264.DTS-HD.MA.5.1-3D组.mkv`, "阿凡达2：水之道", 2022, 0, 0},
		{`[重制] 海上钢琴师.The.Legend.of.1900.1998.1080p.BluRay.x264.DTS-HD.MA.5.1-加长版.mkv`, "海上钢琴师", 1998, 0, 0},
		{`【导演剪辑】 银翼杀手.Blade.Runner.1982.FINAL.CUT.1080p.BluRay.x264.DTS-HD.MA.5.1-科幻组.mkv`, "银翼杀手", 1982, 0, 0},
		{`！新剧 继承之战.Succession.S04E02.2023.2160p.HMAX.WEB-DL.DDP5.1.HDR10+.H265-4K组.mkv`, "继承之战", 2023, 4, 2},
		{`[美剧] 黄石.Yellowstone.S05E04.2022.2160p.AMZN.WEB-DL.DDP5.1.HDR10+.H265-组.mkv`, "黄石", 2022, 5, 4},
		{`(REMUX) 指环王2：双塔奇兵.2002.EXTENDED.2160p.UHD.BluRay.REMUX.HEVC.TrueHD.7.1.Atmos-4K组.mkv`, "指环王2：双塔奇兵", 2002, 0, 0},
		{`[第3集] 狂飙.The.Knockout.S01E03.2023.2160p.WEB-DL.H265.AAC-YYDS.mp4`, "狂飙", 2023, 1, 3},
	}

	for _, tt := range tests {
		t.Run(tt.wantTitle, func(t *testing.T) {
			got := ParseMediaName(tt.filename)
			if got.Title != tt.wantTitle || got.Year != tt.wantYear || got.Season != tt.wantSeason || got.Episode != tt.wantEpisode {
				t.Fatalf("got title=%q year=%d season=%d episode=%d", got.Title, got.Year, got.Season, got.Episode)
			}
		})
	}
}

func TestParseMediaNameStripsReleaseCollectionNumbers(t *testing.T) {
	tests := []struct {
		filename  string
		wantTitle string
		wantYear  int
	}{
		{
			filename:  "267.教父.SGNB第267部UHD原盘中字DIY 四版本国语 国配简繁英特效导评九字幕 保留Dolby Vision.The Godfather 1972 HKG ULTRAHD Blu-Ray 2160p HEVC Atmos TrueHD 5.1-sGnb@CHDBits.iso",
			wantTitle: "教父",
			wantYear:  1972,
		},
		{
			filename:  "269.教父2.SGNB第269部UHD原盘中字DIY 四版本国语 国配简繁英特效导评十字幕 保留Dolby Vision.The Godfather Part II 1974 HKG ULTRAHD Blu-Ray 2160p HEVC Atmos TrueHD 5.1-sGnb@CHDBits.iso",
			wantTitle: "教父2",
			wantYear:  1974,
		},
		{
			filename:  "279.教父终章：迈克·柯里昂之死.SGNB第279部UHD 三版本国语 三国配简繁英特效八字幕 Dolby Vision.The Godfather Coda The Death of Michael Corleone 1990 HKG ULTRAHD Blu-Ray 2160p HEVC Atmos TrueHD 5.1-sGnb@CHDBits.iso",
			wantTitle: "教父终章：迈克·柯里昂之死",
			wantYear:  1990,
		},
	}

	for _, tt := range tests {
		t.Run(tt.wantTitle, func(t *testing.T) {
			got := ParseMediaName(tt.filename)
			if got.Title != tt.wantTitle || got.Year != tt.wantYear || got.Season != 0 || got.Episode != 0 {
				t.Fatalf("unexpected parse: %+v", got)
			}
		})
	}
}

func TestMovieBaseNameWithYear(t *testing.T) {
	match := &TMDBMatch{Title: "冰雪奇缘2", Year: 2019}
	got := movieBaseName(match)
	want := "冰雪奇缘2 (2019)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestMovieBaseNameEnglishOnly(t *testing.T) {
	match := &TMDBMatch{Title: "Frozen II", Year: 2019}
	got := movieBaseName(match)
	want := "Frozen II (2019)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestMovieBaseNameWithoutYear(t *testing.T) {
	match := &TMDBMatch{Title: "午夜处刑人"}
	got := movieBaseName(match)
	want := "午夜处刑人"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// ------ 用户提供的 10 个测试文件名 ------

func TestUserProvidedFilenames_AudioAndTitleParsing(t *testing.T) {
	tests := []struct {
		name         string
		filename     string
		wantTitle    string
		wantYear     int
		wantSeason   int
		wantEpisode  int
		wantQuality  string
		wantSource   string
		wantVideo    string
		wantAudio    string
		wantChannels string
		wantCodecs   []string
		wantHDR      []string
		wantDepth    string
		wantFPS      string
		wantCustom   []string
	}{
		{
			name:        "让子弹飞",
			filename:    "[最新高清] 让子弹飞(2010) 蓝光1080p 完美收藏版.mkv",
			wantTitle:   "让子弹飞",
			wantYear:    2010,
			wantQuality: "1080p",
			wantSource:  "",
			wantVideo:   "",
			wantAudio:   "",
		},
		{
			name:        "盗梦空间",
			filename:    "==必看== 盗梦空间 Inception 2010 1080p.BluRay.x264 双字.mp4",
			wantTitle:   "盗梦空间",
			wantYear:    2010,
			wantQuality: "1080p",
			wantSource:  "BluRay",
			wantVideo:   "H.264",
			wantAudio:   "",
		},
		{
			name:        "少年派的奇幻漂流",
			filename:    "少年派的奇幻漂流 Life.of.Pi 2012 2160p 4K HDR plus 国英双语.avi",
			wantTitle:   "少年派的奇幻漂流",
			wantYear:    2012,
			wantQuality: "2160p",
			wantSource:  "",
			wantVideo:   "",
			wantAudio:   "",
		},
		{
			name:        "这个杀手不太冷",
			filename:    "【修正版】这个杀手不太冷.1994.Director's.Cut.REMASTERED.720p.BluRay.x264-NoGroup.mkv",
			wantTitle:   "这个杀手不太冷",
			wantYear:    1994,
			wantQuality: "720p",
			wantSource:  "BluRay",
			wantVideo:   "H.264",
			wantAudio:   "",
		},
		{
			name:        "楚门的世界 AAC",
			filename:    "复制_楚门的世界.1998.1080p.WEB-DL.H264.AAC.中英字幕.mp4",
			wantTitle:   "楚门的世界",
			wantYear:    1998,
			wantQuality: "1080p",
			wantSource:  "WEB-DL",
			wantVideo:   "H.264",
			wantAudio:   "AAC",
		},
		{
			name:         "教父 DTS-HD MA 5.1",
			filename:     "!@#$% 教父.1972.The.Godfather.Part.I.BluRay.1080p.DTS-HD.MA.5.1.x264-SB$%.mkv",
			wantTitle:    "教父",
			wantYear:     1972,
			wantQuality:  "1080p",
			wantSource:   "BluRay",
			wantVideo:    "H.264",
			wantAudio:    "DTS-HD MA",
			wantChannels: "5.1",
			wantCodecs:   []string{"DTS-HD MA", "DTS"},
		},
		{
			name:         "沙丘 DDP 5.1",
			filename:     "(2021) 沙丘 Dune 1080p.AMZN.WEB-DL.DDP5.1.H264 内封字幕.mkv",
			wantTitle:    "沙丘",
			wantYear:     2021,
			wantQuality:  "1080p",
			wantSource:   "WEB-DL",
			wantVideo:    "H.264",
			wantAudio:    "DDP",
			wantChannels: "5.1",
			wantCodecs:   []string{"DDP"},
		},
		{
			name:         "星际穿越 TrueHD 7.1 Atmos",
			filename:     "星际穿越 Interstellar 2014 IMAX 4K HDR10+ TrueHD.7.1.Atmos-4K组.mkv",
			wantTitle:    "星际穿越",
			wantYear:     2014,
			wantQuality:  "2160p",
			wantSource:   "",
			wantVideo:    "",
			wantAudio:    "TrueHD Atmos",
			wantChannels: "7.1",
			wantCodecs:   []string{"TrueHD Atmos"},
			wantHDR:      []string{"HDR10+"},
		},
		{
			name:         "绿皮书 5.1声道",
			filename:     "绿皮书 2018 真正蓝光 1080p 5.1声道 完美版.mp4",
			wantTitle:    "绿皮书",
			wantYear:     2018,
			wantQuality:  "1080p",
			wantSource:   "",
			wantVideo:    "",
			wantAudio:    "",
			wantChannels: "5.1",
		},
		{
			name:         "终结者2 DTS-HD MA 5.1",
			filename:     "终结者2：审判日.Terminator.2.Judgment.Day.1991.EXTENDED.1080p.BluRay.x264.DTS-HD.MA.5.1-发烧天碟.mkv",
			wantTitle:    "终结者2：审判日",
			wantYear:     1991,
			wantQuality:  "1080p",
			wantSource:   "BluRay",
			wantVideo:    "H.264",
			wantAudio:    "DTS-HD MA",
			wantChannels: "5.1",
			wantCodecs:   []string{"DTS-HD MA", "DTS"},
		},
		// ----- 第2批：20 个新文件名 -----
		{
			name:       "老友记 S01E01",
			filename:   "老友记 [第1季第1集] Friends S01E01 高清收藏版.avi",
			wantTitle:  "老友记",
			wantYear:   0,
			wantSeason: 1, wantEpisode: 1,
			wantQuality: "",
			wantSource:  "",
			wantVideo:   "",
		},
		{
			name:       "权力的游戏 S08E03 DDP 5.1 HDR",
			filename:   "权力的游戏.S08E03.The.Long.Night.2019.2160p.HDR.WEB-DL.DDP5.1.H265-广告勿删.mkv",
			wantTitle:  "权力的游戏",
			wantYear:   2019,
			wantSeason: 8, wantEpisode: 3,
			wantQuality:  "2160p",
			wantSource:   "WEB-DL",
			wantVideo:    "HEVC",
			wantAudio:    "DDP",
			wantChannels: "5.1",
			wantCodecs:   []string{"DDP"},
			wantHDR:      []string{"HDR"},
		},
		{
			name:       "生活大爆炸 S01E02 HDTV",
			filename:   "生活大爆炸 S01E02 中英双字 1080p.HDTV.x264.[字幕修正版].mp4",
			wantTitle:  "生活大爆炸",
			wantYear:   0,
			wantSeason: 1, wantEpisode: 2,
			wantQuality: "1080p",
			wantSource:  "HDTV",
			wantVideo:   "H.264",
			wantAudio:   "",
		},
		{
			name:       "绝命毒师 S02E07 BluRay",
			filename:   "绝命毒师.Breaking.Bad.S02E07.720p.BluRay.x264-人人影视(请删除此后缀).mkv",
			wantTitle:  "绝命毒师",
			wantYear:   0,
			wantSeason: 2, wantEpisode: 7,
			wantQuality: "720p",
			wantSource:  "BluRay",
			wantVideo:   "H.264",
			wantAudio:   "",
		},
		{
			name:       "越狱 S01E03 HDTV",
			filename:   "越狱 第1季 第3集.Prison.Break.S01E03.2005.HDTV.XviD-2HD.avi",
			wantTitle:  "越狱",
			wantYear:   2005,
			wantSeason: 1, wantEpisode: 3,
			wantQuality: "",
			wantSource:  "HDTV",
			wantVideo:   "",
			wantAudio:   "",
		},
		{
			name:       "神探夏洛克 S02E01 BluRay",
			filename:   "[SP] 神探夏洛克.S02E01.2012.1080p.BluRay.x264.内封简繁.mp4",
			wantTitle:  "神探夏洛克",
			wantYear:   2012,
			wantSeason: 2, wantEpisode: 1,
			wantQuality: "1080p",
			wantSource:  "BluRay",
			wantVideo:   "H.264",
			wantAudio:   "",
		},
		{
			name:       "黑镜 S03E01 DDP 5.1 HDR HEVC",
			filename:   "黑镜 S03E01 Nosedive 2016 2160p.NF.WEB-DL.DDP5.1.HDR.H265-4K组.ts",
			wantTitle:  "黑镜",
			wantYear:   2016,
			wantSeason: 3, wantEpisode: 1,
			wantQuality:  "2160p",
			wantSource:   "WEB-DL",
			wantVideo:    "HEVC",
			wantAudio:    "DDP",
			wantChannels: "5.1",
			wantCodecs:   []string{"DDP"},
			wantHDR:      []string{"HDR"},
		},
		{
			name:       "琅琊榜 第01集 AAC HEVC",
			filename:   "《琅琊榜》第01集（2015）真正未删减 4K.WEB-DL.H265.AAC.mp4",
			wantTitle:  "琅琊榜",
			wantYear:   2015,
			wantSeason: 1, wantEpisode: 1,
			wantQuality: "2160p",
			wantSource:  "WEB-DL",
			wantVideo:   "HEVC",
			wantAudio:   "AAC",
			wantCodecs:  []string{"AAC"},
		},
		{
			name:         "请以你的名字呼唤我 DTS-HD MA 5.1",
			filename:     "请以你的名字呼唤我.Call.Me.By.Your.Name.2017.1080p.BluRay.x264.DTS-HD.MA.5.1-NoRAR.mkv",
			wantTitle:    "请以你的名字呼唤我",
			wantYear:     2017,
			wantQuality:  "1080p",
			wantSource:   "BluRay",
			wantVideo:    "H.264",
			wantAudio:    "DTS-HD MA",
			wantChannels: "5.1",
			wantCodecs:   []string{"DTS-HD MA", "DTS"},
		},
		{
			name:         "速度与激情5 REMUX DTS-HD MA 5.1",
			filename:     "速度与激情5.Fast.Five.2011.EXTENDED.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-FGT(请删括号).mkv",
			wantTitle:    "速度与激情5",
			wantYear:     2011,
			wantQuality:  "1080p",
			wantSource:   "BluRay",
			wantVideo:    "H.264",
			wantAudio:    "DTS-HD MA",
			wantChannels: "5.1",
			wantCodecs:   []string{"DTS-HD MA", "DTS"},
		},
		{
			name:         "指环王1 UHD BluRay TrueHD 7.1 Atmos",
			filename:     "[www.xxx123.com] 指环王1：护戒使者.2001.EXTENDED.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos-4K组.mkv",
			wantTitle:    "指环王1：护戒使者",
			wantYear:     2001,
			wantQuality:  "2160p",
			wantSource:   "UHD BluRay",
			wantVideo:    "HEVC",
			wantAudio:    "TrueHD Atmos",
			wantChannels: "7.1",
			wantCodecs:   []string{"TrueHD Atmos"},
		},
		{
			name:        "信条 1080p IMAX",
			filename:    "2020年电影 信条 Tenet 1080p IMAX 最终版.mp4",
			wantTitle:   "信条 最终版",
			wantYear:    2020,
			wantQuality: "1080p",
			wantSource:  "",
			wantVideo:   "",
			wantAudio:   "",
		},
		{
			name:         "007无暇赴死 HDR10+ DDP 5.1",
			filename:     "007：无暇赴死 No.Time.to.Die.2021.2160p.AMZN.WEB-DL.x265.10bit.HDR10+.DDP5.1-???组.mkv",
			wantTitle:    "007：无暇赴死",
			wantYear:     2021,
			wantQuality:  "2160p",
			wantSource:   "WEB-DL",
			wantVideo:    "HEVC",
			wantAudio:    "DDP",
			wantChannels: "5.1",
			wantCodecs:   []string{"DDP"},
			wantHDR:      []string{"HDR10+"},
			wantDepth:    "10-bit",
		},
		{
			name:         "寄生虫 DTS-HD MA 5.1",
			filename:     "==修正音轨== 寄生虫.Parasite.2019.1080p.BluRay.x264.DTS-HD.MA.5.1-韩版.mkv",
			wantTitle:    "寄生虫",
			wantYear:     2019,
			wantQuality:  "1080p",
			wantSource:   "BluRay",
			wantVideo:    "H.264",
			wantAudio:    "DTS-HD MA",
			wantChannels: "5.1",
			wantCodecs:   []string{"DTS-HD MA", "DTS"},
		},
		{
			name:         "黑客帝国 TrueHD 7.1 Atmos",
			filename:     "黑客帝国.The.Matrix.1999.REMASTERED.1080p.BluRay.x264.TrueHD.7.1.Atmos-SbR(不要改名).mkv",
			wantTitle:    "黑客帝国",
			wantYear:     1999,
			wantQuality:  "1080p",
			wantSource:   "BluRay",
			wantVideo:    "H.264",
			wantAudio:    "TrueHD Atmos",
			wantChannels: "7.1",
			wantCodecs:   []string{"TrueHD Atmos"},
		},
		{
			name:        "肖申克的救赎 4K UHD",
			filename:    "肖申克的救赎(1994) 4K UHD 蓝光原盘REMUX 未压缩版.ts",
			wantTitle:   "肖申克的救赎",
			wantYear:    1994,
			wantQuality: "2160p",
			wantSource:  "UHD",
			wantVideo:   "",
			wantAudio:   "",
		},
		{
			name:        "三块广告牌 DTS",
			filename:    "三块广告牌.Three.Billboards.Outside.Ebbing.Missouri.2017.1080p.BluRay.x264.DTS-人人影视组.mp4",
			wantTitle:   "三块广告牌",
			wantYear:    2017,
			wantQuality: "1080p",
			wantSource:  "BluRay",
			wantVideo:   "H.264",
			wantAudio:   "DTS",
			wantCodecs:  []string{"DTS"},
		},
		{
			name:         "复仇者联盟3 IMAX HDR10+ DDP 5.1",
			filename:     "复仇者联盟3：无限战争.Avengers.Infinity.War.2018.IMAX.2160p.AMZN.WEB-DL.DDP5.1.HDR10+.H265-官方中字.mkv",
			wantTitle:    "复仇者联盟3：无限战争",
			wantYear:     2018,
			wantQuality:  "2160p",
			wantSource:   "WEB-DL",
			wantVideo:    "HEVC",
			wantAudio:    "DDP",
			wantChannels: "5.1",
			wantCodecs:   []string{"DDP"},
		},
		{
			name:       "庆余年 第01集 AAC HEVC",
			filename:   "[第1集] 庆余年 2019 4K.WEB-DL.H265.AAC-YYDS.ts",
			wantTitle:  "庆余年",
			wantYear:   2019,
			wantSeason: 1, wantEpisode: 1,
			wantQuality: "2160p",
			wantSource:  "WEB-DL",
			wantVideo:   "HEVC",
			wantAudio:   "AAC",
			wantCodecs:  []string{"AAC"},
		},
		{
			name:       "切尔诺贝利 S01E01 DDP 5.1",
			filename:   "【美剧】切尔诺贝利.S01E01.2019.1080p.AMZN.WEBRip.DDP5.1.x264-中英双字.mp4",
			wantTitle:  "切尔诺贝利",
			wantYear:   2019,
			wantSeason: 1, wantEpisode: 1,
			wantQuality:  "1080p",
			wantSource:   "WEBRip",
			wantVideo:    "H.264",
			wantAudio:    "DDP",
			wantChannels: "5.1",
			wantCodecs:   []string{"DDP"},
		},
		{
			name:         "洗版规则完整标签",
			filename:     "示例电影.Sample.Movie.2026.4320p.UHD.BluRay.Remux.Dolby.Vision.P7.HDR10+.12bit.60fps.HEVC.DTS-X.7.1.PGS.中文双语.特效.3Audios-CHDBits.mkv",
			wantTitle:    "示例电影",
			wantYear:     2026,
			wantQuality:  "4320p",
			wantSource:   "UHD BluRay",
			wantVideo:    "HEVC",
			wantAudio:    "DTS:X",
			wantChannels: "7.1",
			wantCodecs:   []string{"DTS:X"},
			wantHDR:      []string{"Dolby Vision P7", "HDR10+"},
			wantDepth:    "12-bit",
			wantFPS:      "60fps",
			wantCustom:   []string{"3Audios", "特效字幕"},
		},
		{
			name:        "HLG SDR 色深帧率",
			filename:    "纪录片.Documentary.2025.1080p.WEB-DL.HLG.10-bit.24fps.AV1.AAC.SRT.简中-OB.mkv",
			wantTitle:   "纪录片",
			wantYear:    2025,
			wantQuality: "1080p",
			wantSource:  "WEB-DL",
			wantVideo:   "AV1",
			wantAudio:   "AAC",
			wantCodecs:  []string{"AAC"},
			wantHDR:     []string{"HLG"},
			wantDepth:   "10-bit",
			wantFPS:     "24fps",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseMediaName(tt.filename)

			if got.Title != tt.wantTitle {
				t.Errorf("Title: got %q, want %q", got.Title, tt.wantTitle)
			}
			if got.Year != tt.wantYear {
				t.Errorf("Year: got %d, want %d", got.Year, tt.wantYear)
			}
			if got.Season != tt.wantSeason {
				t.Errorf("Season: got %d, want %d", got.Season, tt.wantSeason)
			}
			if got.Episode != tt.wantEpisode {
				t.Errorf("Episode: got %d, want %d", got.Episode, tt.wantEpisode)
			}
			if got.Quality != tt.wantQuality {
				t.Errorf("Quality: got %q, want %q", got.Quality, tt.wantQuality)
			}
			if got.Source != tt.wantSource {
				t.Errorf("Source: got %q, want %q", got.Source, tt.wantSource)
			}
			if got.VideoCodec != tt.wantVideo {
				t.Errorf("VideoCodec: got %q, want %q", got.VideoCodec, tt.wantVideo)
			}
			if got.AudioCodec != tt.wantAudio {
				t.Errorf("AudioCodec: got %q, want %q", got.AudioCodec, tt.wantAudio)
			}
			if got.AudioChannels != tt.wantChannels {
				t.Errorf("AudioChannels: got %q, want %q", got.AudioChannels, tt.wantChannels)
			}
			if tt.wantCodecs != nil {
				if len(got.AudioCodecs) != len(tt.wantCodecs) {
					t.Errorf("AudioCodecs: got %v, want %v", got.AudioCodecs, tt.wantCodecs)
				} else {
					for i := range tt.wantCodecs {
						if got.AudioCodecs[i] != tt.wantCodecs[i] {
							t.Errorf("AudioCodecs[%d]: got %q, want %q", i, got.AudioCodecs[i], tt.wantCodecs[i])
						}
					}
				}
			}
			if tt.wantHDR != nil {
				if len(got.HDRFormats) != len(tt.wantHDR) {
					t.Errorf("HDRFormats: got %v, want %v", got.HDRFormats, tt.wantHDR)
				} else {
					for i := range tt.wantHDR {
						if got.HDRFormats[i] != tt.wantHDR[i] {
							t.Errorf("HDRFormats[%d]: got %q, want %q", i, got.HDRFormats[i], tt.wantHDR[i])
						}
					}
				}
			}
			if got.ColorDepth != tt.wantDepth {
				t.Errorf("ColorDepth: got %q, want %q", got.ColorDepth, tt.wantDepth)
			}
			if got.FrameRate != tt.wantFPS {
				t.Errorf("FrameRate: got %q, want %q", got.FrameRate, tt.wantFPS)
			}
			if tt.wantCustom != nil {
				if len(got.CustomAttrs) != len(tt.wantCustom) {
					t.Errorf("CustomAttrs: got %v, want %v", got.CustomAttrs, tt.wantCustom)
				} else {
					for i := range tt.wantCustom {
						if got.CustomAttrs[i] != tt.wantCustom[i] {
							t.Errorf("CustomAttrs[%d]: got %q, want %q", i, got.CustomAttrs[i], tt.wantCustom[i])
						}
					}
				}
			}
		})
	}
}

func TestIsEpisodeNameAcceptsSpecialsAndPrequelEpisodes(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"花儿与少年.S00E13.2014.2160P.WEB-DL.AAC2.H.265-Cxuan.mp4", true},
		{"花儿与少年.2014.S00E115.2160p.25fps.WEB-DL.SDR.H.265.8bit.AAC2.0.mp4", true},
		{"快乐再出发.S03E00.2160p.WEB-DL.H265.AAC.ADWeb.mp4", true},
		{"盗墓笔记.先导集.上.The.Lost.Tomb.S01E00.2015.2160p.WEB-DL.H265.AAC-ADWeb.mp4", true},
		{"Test.Show.S01E02.2024.1080p.WEB-DL.mkv", true},
		{"Show.E05.1080p.WEB-DL.mkv", true},
		{"Upon Entry.2023.1080p.REMUX.Bluray.AVC.TrueHD 5.1.mkv", false},
		{"花儿与少年 (2014) {tmdb-121876}", false},
		{"Season 0", false},
		{"Test.Show.S03.2160p.WEB-DL.mkv", false},
	}
	for _, tt := range cases {
		if got := isEpisodeName(tt.name); got != tt.want {
			t.Errorf("isEpisodeName(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestSeasonDirectoryNumberKeepsExplicitZeroSeason(t *testing.T) {
	cases := []struct {
		name   string
		want   int
		wantOK bool
	}{
		{"Season 0", 0, true},
		{"Season 08", 8, true},
		{"S0", 0, true},
		{"Saison 4", 4, true},
		{"Staffel 2", 2, true},
		{"第0季", 0, true},
		{"第12季", 12, true},
		{"第三季", 3, true},
		{"第十二季", 12, true},
		{"花儿与少年 (2014)", 0, false},
	}
	for _, tt := range cases {
		got, ok := seasonDirectoryNumber(tt.name)
		if ok != tt.wantOK || (ok && got != tt.want) {
			t.Errorf("seasonDirectoryNumber(%q) = (%d, %v), want (%d, %v)", tt.name, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestParseMediaNameFansubBracketedEpisodesAndSeasons(t *testing.T) {
	cases := []struct {
		name               string
		wantSeason         int
		wantSeasonExplicit bool
		wantEpisode        int
	}{
		{
			name:               "【TSDM字幕组】[无职转生 第三季 ～到了异世界就拿出真本事～][14][MP4][WebRip][HEVC-10bit 1080p][AAC 128kbps][简日双语内嵌][无职転生Ⅲ ～异世界行ったら本気だす～][Mushoku Tensei III: Isekai Ittara Honki Dasu.mp4",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        14,
		},
		{
			name:               "[ANi] 无职转生 第三季 - 14 [1080P][Baha][WEB-DL][AAC AVC][CHT].mp4",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        14,
		},
		{
			name:               "[桜都字幕组] [无职转生 3rd Season] [14v2] [1080p] [简体内嵌].mp4",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        14,
		},
		{
			name:               "[SweetSub][Mushoku Tensei S3][14END][WebRip][1080P].mkv",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        14,
		},
		{
			name:               "[TSDM][无职转生][S03][EP14][1080p].mp4",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        14,
		},
		{
			name:               "[字幕组][某某番 第三期][08][简日内嵌].mp4",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        8,
		},
		{
			name:               "[LoliHouse] Mushoku Tensei [14][WebRip 1080p HEVC-10bit AAC].mkv",
			wantSeason:         1,
			wantSeasonExplicit: false,
			wantEpisode:        14,
		},
		{
			name:               "某某剧 第三季 第14话 1080p.mp4",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        14,
		},
		{
			name:               "Show.S03.2026.EP14.1080p.WEB-DL.mkv",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        14,
		},
		// Negative / anti-false-positive cases
		{
			name:               "无职转生 第三季 全14集 1080p.mkv",
			wantSeason:         3,
			wantSeasonExplicit: true,
			wantEpisode:        0,
		},
		{
			name:               "某某剧 全14集 1080p.mkv",
			wantSeason:         0,
			wantSeasonExplicit: false,
			wantEpisode:        0,
		},
		{
			name:               "Mushoku Tensei 01-24 [1080p][HEVC].mkv",
			wantSeason:         0,
			wantSeasonExplicit: false,
			wantEpisode:        0,
		},
		{
			name:               "The Matrix (1999) [60fps] [10bit] [1080p] [MP4].mkv",
			wantSeason:         0,
			wantSeasonExplicit: false,
			wantEpisode:        0,
		},
		{
			name:               "Some Movie 2024 H.265 10 bit AAC.mkv",
			wantSeason:         0,
			wantSeasonExplicit: false,
			wantEpisode:        0,
		},
		{
			name:               "教父Ⅱ 1974 1080p BluRay.mkv",
			wantSeason:         0,
			wantSeasonExplicit: false,
			wantEpisode:        0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseMediaName(tc.name)
			if got.Season != tc.wantSeason || got.SeasonExplicit != tc.wantSeasonExplicit || got.Episode != tc.wantEpisode {
				t.Fatalf("ParseMediaName(%q) = (S=%d explicit=%v E=%d), want (S=%d explicit=%v E=%d)",
					tc.name, got.Season, got.SeasonExplicit, got.Episode, tc.wantSeason, tc.wantSeasonExplicit, tc.wantEpisode)
			}
		})
	}

	// Verify bracketed technical tags (codec/audio/color depth/fps) are also extracted cleanly.
	tsdm := ParseMediaName("【TSDM字幕组】[无职转生 第三季 ～到了异世界就拿出真本事～][14][MP4][WebRip][HEVC-10bit 1080p][AAC 128kbps][简日双语内嵌].mp4")
	if tsdm.Quality != "1080p" || tsdm.Source != "WEBRip" || tsdm.VideoCodec != "HEVC" || tsdm.AudioCodec != "AAC" || tsdm.ColorDepth != "10-bit" {
		t.Fatalf("unexpected bracketed tech tags: %+v", tsdm)
	}
	matrix := ParseMediaName("The Matrix (1999) [60fps] [10bit] [1080p] [MP4].mkv")
	if matrix.FrameRate != "60fps" || matrix.ColorDepth != "10-bit" || matrix.Quality != "1080p" {
		t.Fatalf("unexpected bracketed fps/bit tags: %+v", matrix)
	}
}
