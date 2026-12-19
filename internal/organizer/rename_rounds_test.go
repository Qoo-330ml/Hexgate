package organizer

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

type advCase struct {
	ID             string
	Category       string
	InputPath      string
	Match          *TMDBMatch
	NamingFields   []string
	WantTitle      string // case-insensitive substring; empty to skip
	WantExactTitle string // exact case-insensitive title match (detects residual ad/noise leakage)
	WantAction     string // "main" | "extras" | "skip"
	WantSeason     int
	WantEpisode    int
	WantFile       string
}

func evalAdvCase(tc advCase) (score int, reasons []string, gotAction, gotFile string, parsed ParsedName) {
	cleanInput := strings.ReplaceAll(tc.InputPath, " / ", " ")
	base := filepath.Base(cleanInput)
	ext := filepath.Ext(base)
	p := ParseMediaName(tc.InputPath)
	if tc.Match.Type == "tv" {
		p = ApplyTVPathContext(p, tc.InputPath)
		p = NormalizeEpisodeSequenceForMatch([]ParsedName{p}, tc.Match)[0]
	}
	parsed = p

	if isHardSampleOrTrailer(base) {
		gotAction = "skip"
	} else if tc.Match.Type == "movie" {
		if ShouldSkipEpisode(p) {
			gotAction = "skip"
		} else {
			gotAction = "main"
			gotFile = FormatMovieFileNameWithFields(tc.Match, p, ext, tc.NamingFields)
		}
	} else {
		if ShouldArchiveToExtras(p, base) {
			gotAction = "extras"
			gotFile = FormatExtraFileNameWithFields(tc.Match, p, ext, tc.NamingFields)
		} else if ShouldSkipEpisode(p) || (p.Episode <= 0 && p.ContentKind != ContentKindPilot) {
			gotAction = "skip"
		} else {
			gotAction = "main"
			gotFile = FormatEpisodeFileNameWithFields(tc.Match, p, ext, tc.NamingFields)
		}
	}

	score = 10
	if tc.WantExactTitle != "" {
		if !strings.EqualFold(strings.TrimSpace(p.Title), strings.TrimSpace(tc.WantExactTitle)) {
			score -= 4
			reasons = append(reasons, fmt.Sprintf("exact_title got=%q want=%q", p.Title, tc.WantExactTitle))
		}
	} else if tc.WantTitle != "" {
		if !strings.Contains(strings.ToLower(strings.TrimSpace(p.Title)), strings.ToLower(strings.TrimSpace(tc.WantTitle))) {
			score -= 2
			reasons = append(reasons, fmt.Sprintf("title got=%q want~=%q", p.Title, tc.WantTitle))
		}
	}
	if gotAction != tc.WantAction {
		score -= 2
		reasons = append(reasons, fmt.Sprintf("action got=%s want=%s (kind=%s var=%q)", gotAction, tc.WantAction, p.ContentKind, p.VariantLabel))
	}
	if tc.Match.Type == "tv" && tc.WantAction != "skip" {
		if p.Season != tc.WantSeason || p.Episode != tc.WantEpisode {
			score -= 2
			reasons = append(reasons, fmt.Sprintf("coord got=S%02dE%02d want=S%02dE%02d", p.Season, p.Episode, tc.WantSeason, tc.WantEpisode))
		}
	}
	if tc.WantAction != "skip" {
		if gotFile != tc.WantFile {
			score -= 4
			reasons = append(reasons, fmt.Sprintf("file got=%q want=%q", gotFile, tc.WantFile))
		}
	} else if gotFile != "" {
		score -= 4
		reasons = append(reasons, fmt.Sprintf("skip got file=%q", gotFile))
	}
	if score < 0 {
		score = 0
	}
	return score, reasons, gotAction, gotFile, parsed
}

func runAdvRound(t *testing.T, roundName string, cases []advCase, strict bool) {
	t.Helper()
	total, maxTotal, perfect := 0, len(cases)*10, 0
	for _, tc := range cases {
		sc, reasons, gotAction, gotFile, p := evalAdvCase(tc)
		total += sc
		if sc == 10 {
			perfect++
		} else {
			msg := fmt.Sprintf("[%s][%s] %d/10 | in=%s | parsed={Title:%q Year:%d S%02dE%02d-%d Part:%d Kind:%s Var:%q AirDate:%s MoviePart:%q} | got=(%s,%q) | %s",
				tc.ID, tc.Category, sc, tc.InputPath, p.Title, p.Year, p.Season, p.Episode, p.EpisodeEnd, p.EpisodePartNum, p.ContentKind, p.VariantLabel, p.AirDate, p.MoviePart, gotAction, gotFile, strings.Join(reasons, "; "))
			if strict {
				t.Errorf("%s", msg)
			} else {
				t.Logf("%s", msg)
			}
		}
	}
	t.Logf("=== %s SUMMARY: %d/%d (%.1f/100) | perfect %d/%d ===", roundName, total, maxTotal, float64(total)*100/float64(maxTotal), perfect, len(cases))
}

// Round 1: 综艺极端分段、全角括号、罗马数字 Part、中文期号与日期混战 (16 cases)
func TestAdversarialRound01_VarietyExtreme(t *testing.T) {
	cases := []advCase{
		{
			ID: "R1-01", Category: "国产综艺",
			InputPath: "大侦探.第九季.第十一期（上）.2160p.MGTV.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1101, Type: "tv", Title: "大侦探", Seasons: []TMDBSeasonSummary{{Number: 9, EpisodeCount: 12}}},
			WantTitle: "大侦探", WantAction: "main", WantSeason: 9, WantEpisode: 11,
			WantFile: "大侦探 - S09E11 - part1.mkv",
		},
		{
			ID: "R1-02", Category: "国产综艺",
			InputPath: "大侦探.第九季.第十一期【下】.2160p.MGTV.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1101, Type: "tv", Title: "大侦探", Seasons: []TMDBSeasonSummary{{Number: 9, EpisodeCount: 12}}},
			WantTitle: "大侦探", WantAction: "main", WantSeason: 9, WantEpisode: 11,
			WantFile: "大侦探 - S09E11 - part3.mkv",
		},
		{
			ID: "R1-03", Category: "国产综艺",
			InputPath: "Who.is.the.Murderer.S09E04.Part.II.2160p.WEB-DL.H265.mkv",
			Match:     &TMDBMatch{ID: 1101, Type: "tv", Title: "大侦探", Seasons: []TMDBSeasonSummary{{Number: 9, EpisodeCount: 12}}},
			WantTitle: "Who is the Murderer", WantAction: "main", WantSeason: 9, WantEpisode: 4,
			WantFile: "大侦探 - S09E04 - part2.mkv",
		},
		{
			ID: "R1-04", Category: "国产综艺",
			InputPath: "The.Rap.of.China.S07E02.Pt3.2160p.iQIYI.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1102, Type: "tv", Title: "新说唱2024", Seasons: []TMDBSeasonSummary{{Number: 7, EpisodeCount: 12}}},
			WantTitle: "The Rap of China", WantAction: "main", WantSeason: 7, WantEpisode: 2,
			WantFile: "新说唱2024 - S07E02 - part3.mkv",
		},
		{
			ID: "R1-05", Category: "国产综艺",
			InputPath: "Keep.Running.S08E06b.1080p.WEB-DL.H264.mp4",
			Match:     &TMDBMatch{ID: 1103, Type: "tv", Title: "奔跑吧", Seasons: []TMDBSeasonSummary{{Number: 8, EpisodeCount: 12}}},
			WantTitle: "Keep Running", WantAction: "main", WantSeason: 8, WantEpisode: 6,
			WantFile: "奔跑吧 - S08E06 - part2.mp4",
		},
		{
			ID: "R1-06", Category: "国产综艺",
			InputPath: "Keep.Running.S08E06-2.1080p.WEB-DL.H264.mp4",
			Match:     &TMDBMatch{ID: 1103, Type: "tv", Title: "奔跑吧", Seasons: []TMDBSeasonSummary{{Number: 8, EpisodeCount: 12}}},
			WantTitle: "Keep Running", WantAction: "main", WantSeason: 8, WantEpisode: 6,
			WantFile: "奔跑吧 - S08E06 - part2.mp4",
		},
		{
			ID: "R1-07", Category: "国产综艺",
			InputPath: "你好星期六.2024年08月10日.1080p.MGTV.WEB-DL.mkv",
			Match: &TMDBMatch{ID: 1104, Type: "tv", Title: "你好，星期六", Seasons: []TMDBSeasonSummary{{
				Number: 3, AirDateYear: 2024, EpisodeCount: 52,
				Episodes: []TMDBEpisodeSummary{{Number: 32, Name: "20240810期", AirDate: "2024-08-10"}},
			}}},
			WantTitle: "你好星期六", WantAction: "main", WantSeason: 3, WantEpisode: 32,
			WantFile: "你好，星期六 - S03E32.mkv",
		},
		{
			ID: "R1-08", Category: "国产综艺",
			InputPath: "你好星期六.20240810期上.1080p.MGTV.WEB-DL.mkv",
			Match: &TMDBMatch{ID: 1104, Type: "tv", Title: "你好，星期六", Seasons: []TMDBSeasonSummary{{
				Number: 3, AirDateYear: 2024, EpisodeCount: 52,
				Episodes: []TMDBEpisodeSummary{{Number: 32, Name: "20240810期", AirDate: "2024-08-10"}},
			}}},
			WantTitle: "你好星期六", WantAction: "main", WantSeason: 3, WantEpisode: 32,
			WantFile: "你好，星期六 - S03E32 - part1.mkv",
		},
		{
			ID: "R1-09", Category: "国产综艺",
			InputPath: "再见爱人.第四季.先导片(下).1080p.MGTV.WEB-DL.mp4",
			Match: &TMDBMatch{ID: 1105, Type: "tv", Title: "再见爱人", Seasons: []TMDBSeasonSummary{
				{Number: 0, EpisodeCount: 4, Episodes: []TMDBEpisodeSummary{{Number: 4, Name: "第四季先导片", AirDate: "2024-10-10"}}},
				{Number: 4, AirDateYear: 2024, EpisodeCount: 12},
			}},
			WantTitle: "再见爱人", WantAction: "main", WantSeason: 0, WantEpisode: 4,
			WantFile: "再见爱人 - S00E04 - part3.mp4",
		},
		{
			ID: "R1-10", Category: "国产综艺",
			InputPath: "花儿与少年.第五季.EP07.P2.1080p.MGTV.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1106, Type: "tv", Title: "花儿与少年", Seasons: []TMDBSeasonSummary{{Number: 5, EpisodeCount: 14}}},
			WantTitle: "花儿与少年", WantAction: "main", WantSeason: 5, WantEpisode: 7,
			WantFile: "花儿与少年 - S05E07 - part2.mkv",
		},
		{
			ID: "R1-11", Category: "国产综艺",
			InputPath: "乘风2024.第4期.SVIP尊享加长版.2160p.MGTV.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1107, Type: "tv", Title: "乘风", Seasons: []TMDBSeasonSummary{{Number: 5, AirDateYear: 2024, EpisodeCount: 12}}},
			WantTitle: "乘风", WantAction: "extras", WantSeason: 5, WantEpisode: 4,
			WantFile: "乘风 - S05E04 - 会员版.mkv",
		},
		{
			ID: "R1-12", Category: "国产综艺",
			InputPath: "心动的信号.第七季.第08期.观察室纯享.1080p.TX.WEB-DL.mp4",
			Match:     &TMDBMatch{ID: 1108, Type: "tv", Title: "心动的信号", Seasons: []TMDBSeasonSummary{{Number: 7, EpisodeCount: 10}}},
			WantTitle: "心动的信号", WantAction: "extras", WantSeason: 7, WantEpisode: 8,
			WantFile: "心动的信号 - S07E08 - 纯享.mp4",
		},
		{
			ID: "R1-13", Category: "韩综",
			InputPath: "[凤凰天使TSKS][单身即地狱3][E05(231226)][KO_CN].mkv",
			Match:     &TMDBMatch{ID: 1109, Type: "tv", Title: "单身即地狱", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 8}, {Number: 2, EpisodeCount: 10}, {Number: 3, EpisodeCount: 11}}},
			WantTitle: "单身即地狱", WantAction: "main", WantSeason: 3, WantEpisode: 5,
			WantFile: "单身即地狱 - S03E05.mkv",
		},
		{
			ID: "R1-14", Category: "日综",
			InputPath: "London.Hearts.2024年10月15日.1080p.HDTV.mkv",
			Match: &TMDBMatch{ID: 1110, Type: "tv", Title: "男女纠察队", Seasons: []TMDBSeasonSummary{{
				Number: 1, EpisodeCount: 900,
				Episodes: []TMDBEpisodeSummary{{Number: 815, Name: "格付け", AirDate: "2024-10-15"}},
			}}},
			WantTitle: "London Hearts", WantAction: "main", WantSeason: 1, WantEpisode: 815,
			WantFile: "男女纠察队 - S01E815.mkv",
		},
		{
			ID: "R1-15", Category: "国产综艺",
			InputPath: "喜剧之王单口季.2024.第03期.下.1080p.iQIYI.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1111, Type: "tv", Title: "喜剧之王单口季", Seasons: []TMDBSeasonSummary{{Number: 1, AirDateYear: 2024, EpisodeCount: 10}}},
			WantTitle: "喜剧之王单口季", WantAction: "main", WantSeason: 1, WantEpisode: 3,
			WantFile: "喜剧之王单口季 - S01E03 - part3.mkv",
		},
		{
			ID: "R1-16", Category: "国产综艺",
			InputPath: "脱口秀和Ta的朋友们.第1期.抢先看预告片.1080p.TX.mp4",
			Match:     &TMDBMatch{ID: 1112, Type: "tv", Title: "脱口秀和Ta的朋友们", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 10}}},
			WantTitle: "脱口秀和Ta的朋友们", WantAction: "skip",
		},
	}
	runAdvRound(t, "Round 1 (Variety Extreme)", cases, true)
}

// Round 2: 动漫番剧极端字幕组格式 (16 cases)
func TestAdversarialRound02_AnimeFansub(t *testing.T) {
	cases := []advCase{
		{
			ID: "R2-01", Category: "动漫番剧",
			InputPath: "[澄空学园] 命运石之门 第０５话 [1080p][CHS].mp4",
			Match:     &TMDBMatch{ID: 1201, Type: "tv", Title: "命运石之门", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 24}}},
			WantTitle: "命运石之门", WantAction: "main", WantSeason: 1, WantEpisode: 5,
			WantFile: "命运石之门 - S01E05.mp4",
		},
		{
			ID: "R2-02", Category: "动漫番剧",
			InputPath: "【幻樱字幕组】【鬼灭之刃】【05】【GB_MP4】【1920X1080】.mp4",
			Match:     &TMDBMatch{ID: 1202, Type: "tv", Title: "鬼灭之刃", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 26}}},
			WantTitle: "鬼灭之刃", WantAction: "main", WantSeason: 1, WantEpisode: 5,
			WantFile: "鬼灭之刃 - S01E05.mp4",
		},
		{
			ID: "R2-03", Category: "动漫番剧",
			InputPath: "[ANi] 86 -不存在的战区- - 11.5 [1080P][Baha][WEB-DL].mp4",
			Match:     &TMDBMatch{ID: 1203, Type: "tv", Title: "86 -不存在的战区-", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 23}}},
			WantTitle: "不存在的战区", WantAction: "extras", WantSeason: 1, WantEpisode: 11,
			WantFile: "86 -不存在的战区- - S01E11 - SP11.5.mp4",
		},
		{
			ID: "R2-04", Category: "动漫番剧",
			InputPath: "[VCB-Studio] Shingeki no Kyojin [OAD01][Ma10p_1080p][x265_flac].mkv",
			Match:     &TMDBMatch{ID: 1204, Type: "tv", Title: "进击的巨人", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 25}}},
			WantTitle: "Shingeki no Kyojin", WantAction: "extras", WantSeason: 0, WantEpisode: 0,
			WantFile: "进击的巨人 - OAD01.mkv",
		},
		{
			ID: "R2-05", Category: "动漫番剧",
			InputPath: "[VCB-Studio] K-ON! [SP02][Ma10p_1080p][x265_flac].mkv",
			Match:     &TMDBMatch{ID: 1205, Type: "tv", Title: "轻音少女", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "K ON", WantAction: "extras", WantSeason: 0, WantEpisode: 0,
			WantFile: "轻音少女 - SP02.mkv",
		},
		{
			ID: "R2-06", Category: "动漫番剧",
			InputPath: "[VCB-Studio] Violet Evergarden [NCED1][Ma10p_1080p][x265_flac].mkv",
			Match:     &TMDBMatch{ID: 1206, Type: "tv", Title: "紫罗兰永恒花园", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "Violet Evergarden", WantAction: "skip",
		},
		{
			ID: "R2-07", Category: "动漫番剧",
			InputPath: "[VCB-Studio] Violet Evergarden [PV02][Ma10p_1080p].mkv",
			Match:     &TMDBMatch{ID: 1206, Type: "tv", Title: "紫罗兰永恒花园", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "Violet Evergarden", WantAction: "skip",
		},
		{
			ID: "R2-08", Category: "动漫番剧",
			InputPath: "[VCB-Studio] Violet Evergarden [BDMenu02][Ma10p_1080p].mkv",
			Match:     &TMDBMatch{ID: 1206, Type: "tv", Title: "紫罗兰永恒花园", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "Violet Evergarden", WantAction: "skip",
		},
		{
			ID: "R2-09", Category: "动漫番剧",
			InputPath: "[Nekomoe kissaten] Bocchi the Rock! S2 - 03v2 [1080p][JPSC].mp4",
			Match:     &TMDBMatch{ID: 1209, Type: "tv", Title: "孤独摇滚！", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 12}, {Number: 2, EpisodeCount: 12}}},
			WantTitle: "Bocchi the Rock", WantAction: "main", WantSeason: 2, WantEpisode: 3,
			WantFile: "孤独摇滚！ - S02E03.mp4",
		},
		{
			ID: "R2-10", Category: "动漫番剧",
			InputPath: "[SubsPlease] Mushoku Tensei S2 - 16 (1080p) [ABCDEF12].mkv",
			Match:     &TMDBMatch{ID: 1210, Type: "tv", Title: "无职转生", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 23}, {Number: 2, EpisodeCount: 24}}},
			WantTitle: "Mushoku Tensei", WantAction: "main", WantSeason: 2, WantEpisode: 16,
			WantFile: "无职转生 - S02E16.mkv",
		},
		{
			ID: "R2-11", Category: "动漫番剧",
			InputPath: "[KitaujiSub] 響け！ユーフォニアム / 吹响吧！上低音号 - 09 [WebRip 1080p].mkv",
			Match:     &TMDBMatch{ID: 1211, Type: "tv", Title: "吹响！上低音号", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "吹响吧", WantAction: "main", WantSeason: 1, WantEpisode: 9,
			WantFile: "吹响！上低音号 - S01E09.mkv",
		},
		{
			ID: "R2-12", Category: "动漫番剧",
			InputPath: "[桜都字幕组] 约会大作战 第五季 - 06 [1080p][简体内嵌].mp4",
			Match:     &TMDBMatch{ID: 1212, Type: "tv", Title: "约会大作战", Seasons: []TMDBSeasonSummary{{Number: 5, EpisodeCount: 12}}},
			WantTitle: "约会大作战", WantAction: "main", WantSeason: 5, WantEpisode: 6,
			WantFile: "约会大作战 - S05E06.mp4",
		},
		{
			ID: "R2-13", Category: "动漫番剧",
			InputPath: "[Lilith-Raws] 推しの子 / Oshi no Ko - 11 END [Baha][WEB-DL][1080p].mp4",
			Match:     &TMDBMatch{ID: 1213, Type: "tv", Title: "我推的孩子", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 11}}},
			WantTitle: "推しの子", WantAction: "main", WantSeason: 1, WantEpisode: 11,
			WantFile: "我推的孩子 - S01E11.mp4",
		},
		{
			ID: "R2-14", Category: "动漫番剧",
			InputPath: "[VCB-Studio] Clannad After Story [18][Ma10p_1080p][x265_flac].mkv",
			Match:     &TMDBMatch{ID: 1214, Type: "tv", Title: "CLANNAD", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 24}}},
			WantTitle: "Clannad After Story", WantAction: "main", WantSeason: 1, WantEpisode: 18,
			WantFile: "CLANNAD - S01E18.mkv",
		},
		{
			ID: "R2-15", Category: "动漫番剧",
			InputPath: "[诸神字幕组][进击的巨人][Shingeki no Kyojin][S04][04][CHS_JP][1080P].mkv",
			Match:     &TMDBMatch{ID: 1204, Type: "tv", Title: "进击的巨人", Seasons: []TMDBSeasonSummary{{Number: 4, EpisodeCount: 28}}},
			WantTitle: "进击的巨人", WantAction: "main", WantSeason: 4, WantEpisode: 4,
			WantFile: "进击的巨人 - S04E04.mkv",
		},
		{
			ID: "R2-16", Category: "动漫番剧",
			InputPath: "[LoliHouse] 葬送的芙莉莲 - 01-28 [WebRip 1080p HEVC-10bit].mkv",
			Match:     &TMDBMatch{ID: 1216, Type: "tv", Title: "葬送的芙莉莲", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 28}}},
			WantTitle: "葬送的芙莉莲", WantAction: "skip",
		},
	}
	runAdvRound(t, "Round 2 (Anime Fansub)", cases, true)
}

// Round 3: 电影片名陷阱与多版本分盘 (16 cases)
func TestAdversarialRound03_MoviesAndDiscs(t *testing.T) {
	cases := []advCase{
		{
			ID: "R3-01", Category: "电影",
			InputPath: "Se7en.1995.REMASTERED.2160p.UHD.BluRay.x265-GROUP.mkv",
			Match:     &TMDBMatch{ID: 1301, Type: "movie", Title: "七宗罪", Year: 1995},
			WantTitle: "Se7en", WantAction: "main", WantFile: "七宗罪 (1995).mkv",
		},
		{
			ID: "R3-02", Category: "电影",
			InputPath: "300.2006.2160p.UHD.BluRay.REMUX.HEVC.Atmos.mkv",
			Match:     &TMDBMatch{ID: 1302, Type: "movie", Title: "斯巴达300勇士", Year: 2006},
			WantTitle: "300", WantAction: "main", WantFile: "斯巴达300勇士 (2006).mkv",
		},
		{
			ID: "R3-03", Category: "电影",
			InputPath: "2012.2009.2160p.UHD.BluRay.HEVC.TrueHD.7.1.mkv",
			Match:     &TMDBMatch{ID: 1303, Type: "movie", Title: "2012", Year: 2009},
			WantTitle: "2012", WantAction: "main", WantFile: "2012 (2009).mkv",
		},
		{
			ID: "R3-04", Category: "电影",
			InputPath: "District.9.2009.2160p.UHD.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1304, Type: "movie", Title: "第九区", Year: 2009},
			WantTitle: "District 9", WantAction: "main", WantFile: "第九区 (2009).mkv",
		},
		{
			ID: "R3-05", Category: "电影",
			InputPath: "Ocean's.Eleven.2001.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1305, Type: "movie", Title: "十一罗汉", Year: 2001},
			WantTitle: "Ocean's Eleven", WantAction: "main", WantFile: "十一罗汉 (2001).mkv",
		},
		{
			ID: "R3-06", Category: "电影",
			InputPath: "The.Matrix.1999.CD1.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1306, Type: "movie", Title: "黑客帝国", Year: 1999},
			WantTitle: "The Matrix", WantAction: "main", WantFile: "黑客帝国 (1999) - CD1.mkv",
		},
		{
			ID: "R3-07", Category: "电影",
			InputPath: "Titanic.1997.Disc2.2160p.UHD.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1307, Type: "movie", Title: "泰坦尼克号", Year: 1997},
			WantTitle: "Titanic", WantAction: "main", WantFile: "泰坦尼克号 (1997) - Disc2.mkv",
		},
		{
			ID: "R3-08", Category: "电影",
			InputPath: "Avatar.2009.Extended.Collector's.Edition.2160p.UHD.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1308, Type: "movie", Title: "阿凡达", Year: 2009},
			WantTitle: "Avatar", WantAction: "main", WantFile: "阿凡达 (2009).mkv",
		},
		{
			ID: "R3-09", Category: "电影",
			InputPath: "《流浪地球2》2023.4K.HDR.60fps.国语中字.mp4",
			Match:     &TMDBMatch{ID: 1309, Type: "movie", Title: "流浪地球2", Year: 2023},
			WantTitle: "流浪地球2", WantAction: "main", WantFile: "流浪地球2 (2023).mp4",
		},
		{
			ID: "R3-10", Category: "电影",
			InputPath: "让子弹飞.2010.国粤双语.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1310, Type: "movie", Title: "让子弹飞", Year: 2010},
			WantTitle: "让子弹飞", WantAction: "main", WantFile: "让子弹飞 (2010).mkv",
		},
		{
			ID: "R3-11", Category: "电影",
			InputPath: "X-Men.Days.of.Future.Past.2014.The.Rogue.Cut.2160p.UHD.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1311, Type: "movie", Title: "X战警：逆转未来", Year: 2014},
			WantTitle: "X Men Days of Future Past", WantAction: "main", WantFile: "X战警：逆转未来 (2014).mkv",
		},
		{
			ID: "R3-12", Category: "电影",
			InputPath: "12.Angry.Men.1957.Criterion.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1312, Type: "movie", Title: "十二怒汉", Year: 1957},
			WantTitle: "12 Angry Men", WantAction: "main", WantFile: "十二怒汉 (1957).mkv",
		},
		{
			ID: "R3-13", Category: "电影",
			InputPath: "WALL-E.2008.2160p.UHD.BluRay.REMUX.mkv",
			Match:     &TMDBMatch{ID: 1313, Type: "movie", Title: "机器人总动员", Year: 2008},
			WantTitle: "WALL E", WantAction: "main", WantFile: "机器人总动员 (2008).mkv",
		},
		{
			ID: "R3-14", Category: "电影",
			InputPath: "The.Menu.2022.2160p.MA.WEB-DL.DDP5.1.Atmos.mkv",
			Match:     &TMDBMatch{ID: 1314, Type: "movie", Title: "菜单", Year: 2022},
			WantTitle: "The Menu", WantAction: "main", WantFile: "菜单 (2022).mkv",
		},
		{
			ID: "R3-15", Category: "电影",
			InputPath: "Dune.2021.Trailer.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1315, Type: "movie", Title: "沙丘", Year: 2021},
			WantTitle: "Dune", WantAction: "skip",
		},
		{
			ID: "R3-16", Category: "电影",
			InputPath: "Spider-Man.No.Way.Home.2021.2160p.UHD.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1316, Type: "movie", Title: "蜘蛛侠：英雄无归", Year: 2021},
			WantTitle: "Spider Man No Way Home", WantAction: "main", WantFile: "蜘蛛侠：英雄无归 (2021).mkv",
		},
	}
	runAdvRound(t, "Round 3 (Movies & Discs)", cases, true)
}

// Round 4: 欧美剧多集连播、迷你剧 Part 集号与特殊标点剧名 (16 cases)
func TestAdversarialRound04_WesternTVAndMiniseries(t *testing.T) {
	cases := []advCase{
		{
			ID: "R4-01", Category: "欧美剧",
			InputPath: "Stranger.Things.S01E01-E03.2160p.NF.WEB-DL.DDP5.1.Atmos.mkv",
			Match:     &TMDBMatch{ID: 1401, Type: "tv", Title: "怪奇物语", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 8}}},
			WantTitle: "Stranger Things", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "怪奇物语 - S01E01-E03.mkv",
		},
		{
			ID: "R4-02", Category: "欧美剧",
			InputPath: "Game.of.Thrones.S02E05-06.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1402, Type: "tv", Title: "权力的游戏", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 10}}},
			WantTitle: "Game of Thrones", WantAction: "main", WantSeason: 2, WantEpisode: 5,
			WantFile: "权力的游戏 - S02E05-E06.mkv",
		},
		{
			ID: "R4-03", Category: "欧美剧",
			InputPath: "Friends.1x01.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1403, Type: "tv", Title: "老友记", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 24}}},
			WantTitle: "Friends", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "老友记 - S01E01.mkv",
		},
		{
			ID: "R4-04", Category: "欧美剧",
			InputPath: "Friends.01x02x03.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1403, Type: "tv", Title: "老友记", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 24}}},
			WantTitle: "Friends", WantAction: "main", WantSeason: 1, WantEpisode: 2,
			WantFile: "老友记 - S01E02-E03.mkv",
		},
		{
			ID: "R4-05", Category: "欧美剧",
			InputPath: "Breaking.Bad.Season.01.Episode.05.1080p.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1405, Type: "tv", Title: "绝命毒师", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 7}}},
			WantTitle: "Breaking Bad", WantAction: "main", WantSeason: 1, WantEpisode: 5,
			WantFile: "绝命毒师 - S01E05.mkv",
		},
		{
			ID: "R4-06", Category: "欧美剧",
			InputPath: "The.Office.2005.S04E01&E02.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1406, Type: "tv", Title: "办公室", Year: 2005, Seasons: []TMDBSeasonSummary{{Number: 4, EpisodeCount: 19}}},
			WantTitle: "The Office", WantAction: "main", WantSeason: 4, WantEpisode: 1,
			WantFile: "办公室 - S04E01-E02.mkv",
		},
		{
			ID: "R4-07", Category: "欧美剧",
			InputPath: "The.Office.2005.S04E03+E04.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1406, Type: "tv", Title: "办公室", Year: 2005, Seasons: []TMDBSeasonSummary{{Number: 4, EpisodeCount: 19}}},
			WantTitle: "The Office", WantAction: "main", WantSeason: 4, WantEpisode: 3,
			WantFile: "办公室 - S04E03-E04.mkv",
		},
		{
			ID: "R4-08", Category: "欧美迷你剧",
			InputPath: "Band.of.Brothers.Part.03.Carentan.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1408, Type: "tv", Title: "兄弟连", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 10}}},
			WantTitle: "Band of Brothers", WantAction: "main", WantSeason: 1, WantEpisode: 3,
			WantFile: "兄弟连 - S01E03.mkv",
		},
		{
			ID: "R4-09", Category: "欧美迷你剧",
			InputPath: "The.Pacific.Pt.IV.Gloucester.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1409, Type: "tv", Title: "太平洋战争", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 10}}},
			WantTitle: "The Pacific", WantAction: "main", WantSeason: 1, WantEpisode: 4,
			WantFile: "太平洋战争 - S01E04.mkv",
		},
		{
			ID: "R4-10", Category: "欧美剧",
			InputPath: "Battlestar.Galactica.2004.S01E01.33.1080p.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1410, Type: "tv", Title: "太空堡垒卡拉狄加", Year: 2004, Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "Battlestar Galactica", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "太空堡垒卡拉狄加 - S01E01.mkv",
		},
		{
			ID: "R4-11", Category: "欧美剧特辑",
			InputPath: "Sherlock.2010/Specials/Sherlock.S00E04.The.Abominable.Bride.1080p.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1411, Type: "tv", Title: "神探夏洛克", Year: 2010, Seasons: []TMDBSeasonSummary{{Number: 0, EpisodeCount: 6}, {Number: 3, EpisodeCount: 3}}},
			WantTitle: "Sherlock", WantAction: "main", WantSeason: 0, WantEpisode: 4,
			WantFile: "神探夏洛克 - S00E04.mkv",
		},
		{
			ID: "R4-12", Category: "欧美剧",
			InputPath: "Mr.Robot.S03E08.1080p.AMZN.WEB-DL.DDP5.1.mkv",
			Match:     &TMDBMatch{ID: 1412, Type: "tv", Title: "黑客军团", Seasons: []TMDBSeasonSummary{{Number: 3, EpisodeCount: 10}}},
			WantTitle: "Mr Robot", WantAction: "main", WantSeason: 3, WantEpisode: 8,
			WantFile: "黑客军团 - S03E08.mkv",
		},
		{
			ID: "R4-13", Category: "欧美剧",
			InputPath: "Agents.of.S.H.I.E.L.D.S07E12E13.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1413, Type: "tv", Title: "神盾局特工", Seasons: []TMDBSeasonSummary{{Number: 7, EpisodeCount: 13}}},
			WantTitle: "Agents of S H I E L D", WantAction: "main", WantSeason: 7, WantEpisode: 12,
			WantFile: "神盾局特工 - S07E12-E13.mkv",
		},
		{
			ID: "R4-14", Category: "欧美剧",
			InputPath: "Brooklyn.Nine-Nine.S08E09-E10.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1414, Type: "tv", Title: "神烦警探", Seasons: []TMDBSeasonSummary{{Number: 8, EpisodeCount: 10}}},
			WantTitle: "Brooklyn Nine Nine", WantAction: "main", WantSeason: 8, WantEpisode: 9,
			WantFile: "神烦警探 - S08E09-E10.mkv",
		},
		{
			ID: "R4-15", Category: "欧美剧",
			InputPath: "NCIS.Los.Angeles.S14E21.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1415, Type: "tv", Title: "海军罪案调查处：洛杉矶", Seasons: []TMDBSeasonSummary{{Number: 14, EpisodeCount: 21}}},
			WantTitle: "NCIS Los Angeles", WantAction: "main", WantSeason: 14, WantEpisode: 21,
			WantFile: "海军罪案调查处：洛杉矶 - S14E21.mkv",
		},
		{
			ID: "R4-16", Category: "欧美迷你剧",
			InputPath: "Chernobyl.2019.E05.Vichnaya.Pamyat.2160p.UHD.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1416, Type: "tv", Title: "切尔诺贝利", Year: 2019, Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 5}}},
			WantTitle: "Chernobyl", WantAction: "main", WantSeason: 1, WantEpisode: 5,
			WantFile: "切尔诺贝利 - S01E05.mkv",
		},
	}
	runAdvRound(t, "Round 4 (Western TV & Miniseries)", cases, true)
}

// Round 5: 国产港台剧、中文数字集号、版本修饰词与脏目录兜底 (16 cases)
func TestAdversarialRound05_ChineseDramaAndDirtyDirs(t *testing.T) {
	cases := []advCase{
		{
			ID: "R5-01", Category: "国产剧",
			InputPath: "甄嬛传.第十二集.1080p.WEB-DL.H264.AAC.mp4",
			Match:     &TMDBMatch{ID: 1501, Type: "tv", Title: "甄嬛传", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 76}}},
			WantTitle: "甄嬛传", WantAction: "main", WantSeason: 1, WantEpisode: 12,
			WantFile: "甄嬛传 - S01E12.mp4",
		},
		{
			ID: "R5-02", Category: "国产剧",
			InputPath: "狂飙.第二十三集.2160p.iQIYI.WEB-DL.H265.mkv",
			Match:     &TMDBMatch{ID: 1502, Type: "tv", Title: "狂飙", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 39}}},
			WantTitle: "狂飙", WantAction: "main", WantSeason: 1, WantEpisode: 23,
			WantFile: "狂飙 - S01E23.mkv",
		},
		{
			ID: "R5-03", Category: "国产剧整包",
			InputPath: "庆余年.全46集.2160p.WEB-DL.H265.mkv",
			Match:     &TMDBMatch{ID: 1503, Type: "tv", Title: "庆余年", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 46}}},
			WantTitle: "庆余年", WantAction: "skip",
		},
		{
			ID: "R5-04", Category: "国产剧整包",
			InputPath: "长相思.更至18集.1080p.TX.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1504, Type: "tv", Title: "长相思", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 39}}},
			WantTitle: "长相思", WantAction: "skip",
		},
		{
			ID: "R5-05", Category: "国产剧",
			InputPath: "【4K高码】三体 01.mp4",
			Match:     &TMDBMatch{ID: 1505, Type: "tv", Title: "三体", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 30}}},
			WantTitle: "三体", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "三体 - S01E01.mp4",
		},
		{
			ID: "R5-06", Category: "脏目录兜底",
			InputPath:  "庆余年/Season 2/01.mkv",
			Match:      &TMDBMatch{ID: 1503, Type: "tv", Title: "庆余年", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 46}, {Number: 2, EpisodeCount: 36}}},
			WantAction: "main", WantSeason: 2, WantEpisode: 1,
			WantFile: "庆余年 - S02E01.mkv",
		},
		{
			ID: "R5-07", Category: "脏目录兜底",
			InputPath:  "庆余年/第二季/12.mp4",
			Match:      &TMDBMatch{ID: 1503, Type: "tv", Title: "庆余年", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 46}, {Number: 2, EpisodeCount: 36}}},
			WantAction: "main", WantSeason: 2, WantEpisode: 12,
			WantFile: "庆余年 - S02E12.mp4",
		},
		{
			ID: "R5-08", Category: "脏目录兜底",
			InputPath:  "白夜追凶/S02/EP08.ts",
			Match:      &TMDBMatch{ID: 1508, Type: "tv", Title: "白夜追凶", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 32}, {Number: 2, EpisodeCount: 29}}},
			WantAction: "main", WantSeason: 2, WantEpisode: 8,
			WantFile: "白夜追凶 - S02E08.ts",
		},
		{
			ID: "R5-09", Category: "国产剧版本",
			InputPath: "隐秘的角落.E05.未删减版.2160p.iQIYI.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1509, Type: "tv", Title: "隐秘的角落", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 12}}},
			WantTitle: "隐秘的角落", WantAction: "main", WantSeason: 1, WantEpisode: 5,
			WantFile: "隐秘的角落 - S01E05.mkv",
		},
		{
			ID: "R5-10", Category: "国产剧版本",
			InputPath: "陈情令.S01E12.国粤双语.加长版.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1510, Type: "tv", Title: "陈情令", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 50}}},
			WantTitle: "陈情令", WantAction: "main", WantSeason: 1, WantEpisode: 12,
			WantFile: "陈情令 - S01E12.mkv",
		},
		{
			ID: "R5-11", Category: "台剧版本",
			InputPath: "想见你.E07.台配.导演剪辑版.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1511, Type: "tv", Title: "想见你", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "想见你", WantAction: "main", WantSeason: 1, WantEpisode: 7,
			WantFile: "想见你 - S01E07.mkv",
		},
		{
			ID: "R5-12", Category: "港剧",
			InputPath: "使徒行者.E15.粤语中字.1080p.TVB.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1512, Type: "tv", Title: "使徒行者", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 31}}},
			WantTitle: "使徒行者", WantAction: "main", WantSeason: 1, WantEpisode: 15,
			WantFile: "使徒行者 - S01E15.mkv",
		},
		{
			ID: "R5-13", Category: "国产续集剧",
			InputPath: "法医秦明2.E04.1080p.SOHU.WEB-DL.H264.mp4",
			Match:     &TMDBMatch{ID: 1513, Type: "tv", Title: "法医秦明2：清道夫", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 20}}},
			WantTitle: "法医秦明2", WantAction: "main", WantSeason: 1, WantEpisode: 4,
			WantFile: "法医秦明2：清道夫 - S01E04.mp4",
		},
		{
			ID: "R5-14", Category: "国产剧连写季",
			InputPath: "庆余年第二季.E09.2160p.TX.WEB-DL.H265.DDP.mkv",
			Match:     &TMDBMatch{ID: 1503, Type: "tv", Title: "庆余年", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 46}, {Number: 2, EpisodeCount: 36}}},
			WantTitle: "庆余年", WantAction: "main", WantSeason: 2, WantEpisode: 9,
			WantFile: "庆余年 - S02E09.mkv",
		},
		{
			ID: "R5-15", Category: "国产剧历史年份",
			InputPath: "大明王朝1566.E03.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1515, Type: "tv", Title: "大明王朝1566", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 46}}},
			WantTitle: "大明王朝1566", WantAction: "main", WantSeason: 1, WantEpisode: 3,
			WantFile: "大明王朝1566 - S01E03.mkv",
		},
		{
			ID: "R5-16", Category: "国产剧连集",
			InputPath: "琅琊榜/第01季/琅琊榜.第01-02集.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1516, Type: "tv", Title: "琅琊榜", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 54}}},
			WantTitle: "琅琊榜", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "琅琊榜 - S01E01-E02.mkv",
		},
	}
	runAdvRound(t, "Round 5 (Chinese Drama & Dirty Dirs)", cases, true)
}

// Round 6: 日韩泰剧、纯假名/谚文/泰文、欧洲重音字母与多语季目录 (16 cases)
func TestAdversarialRound06_CJKAndEuropeanDramas(t *testing.T) {
	cases := []advCase{
		{
			ID: "R6-01", Category: "韩剧纯谚文",
			InputPath: "무빙.E01.230809.1080p.DSNP.WEB-DL.H264.AAC.mkv",
			Match:     &TMDBMatch{ID: 1603, Type: "tv", Title: "超异能族", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 20}}},
			WantTitle: "무빙", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "超异能族 - S01E01.mkv",
		},
		{
			ID: "R6-02", Category: "韩剧双语",
			InputPath: "泪之女王.Queen.of.Tears.E16.END.240428.1080p.NF.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1601, Type: "tv", Title: "泪之女王", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 16}}},
			WantTitle: "泪之女王", WantAction: "main", WantSeason: 1, WantEpisode: 16,
			WantFile: "泪之女王 - S01E16.mkv",
		},
		{
			ID: "R6-03", Category: "韩剧季目录",
			InputPath:  "오징어 게임/시즌 2/03.1080p.NF.WEB-DL.mkv",
			Match:      &TMDBMatch{ID: 1616, Type: "tv", Title: "鱿鱼游戏", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 7}}},
			WantAction: "main", WantSeason: 2, WantEpisode: 3,
			WantFile: "鱿鱼游戏 - S02E03.mkv",
		},
		{
			ID: "R6-04", Category: "日剧纯假名",
			InputPath: "けいおん!.S01E05.1080p.BluRay.x265.mkv",
			Match:     &TMDBMatch{ID: 1205, Type: "tv", Title: "轻音少女", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "けいおん", WantAction: "main", WantSeason: 1, WantEpisode: 5,
			WantFile: "轻音少女 - S01E05.mkv",
		},
		{
			ID: "R6-05", Category: "日剧SP",
			InputPath: "【追新番字幕组】Legal High SP2 1080p.mp4",
			Match:     &TMDBMatch{ID: 1605, Type: "tv", Title: "胜者即是正义", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 11}}},
			WantTitle: "Legal High", WantAction: "extras", WantSeason: 0, WantEpisode: 0,
			WantFile: "胜者即是正义 - SP02.mp4",
		},
		{
			ID: "R6-06", Category: "日剧无编号SP",
			InputPath: "【追新番字幕组】Legal High SP 2013 1080p.mp4",
			Match:     &TMDBMatch{ID: 1605, Type: "tv", Title: "胜者即是正义", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 11}}},
			WantTitle: "Legal High", WantAction: "extras", WantSeason: 0, WantEpisode: 0,
			WantFile: "胜者即是正义 - SP.mp4",
		},
		{
			ID: "R6-07", Category: "日剧季目录",
			InputPath:  "半沢直樹/シーズン2/09.mkv",
			Match:      &TMDBMatch{ID: 1606, Type: "tv", Title: "半泽直树", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 10}}},
			WantAction: "main", WantSeason: 2, WantEpisode: 9,
			WantFile: "半泽直树 - S02E09.mkv",
		},
		{
			ID: "R6-08", Category: "欧剧重音",
			InputPath: "Élite.S05E03.1080p.NF.WEB-DL.DDP5.1.mkv",
			Match:     &TMDBMatch{ID: 1608, Type: "tv", Title: "名校风暴", Seasons: []TMDBSeasonSummary{{Number: 5, EpisodeCount: 8}}},
			WantTitle: "Élite", WantAction: "main", WantSeason: 5, WantEpisode: 3,
			WantFile: "名校风暴 - S05E03.mkv",
		},
		{
			ID: "R6-09", Category: "西语季目录",
			InputPath:  "La.Casa.de.Papel/Temporada 4/08.mkv",
			Match:      &TMDBMatch{ID: 1609, Type: "tv", Title: "纸钞屋", Seasons: []TMDBSeasonSummary{{Number: 4, EpisodeCount: 8}}},
			WantAction: "main", WantSeason: 4, WantEpisode: 8,
			WantFile: "纸钞屋 - S04E08.mkv",
		},
		{
			ID: "R6-10", Category: "德语季目录",
			InputPath:  "Babylon.Berlin/Staffel 3/04.mkv",
			Match:      &TMDBMatch{ID: 1610, Type: "tv", Title: "巴比伦柏林", Seasons: []TMDBSeasonSummary{{Number: 3, EpisodeCount: 12}}},
			WantAction: "main", WantSeason: 3, WantEpisode: 4,
			WantFile: "巴比伦柏林 - S03E04.mkv",
		},
		{
			ID: "R6-11", Category: "法语季目录",
			InputPath:  "Lupin/Saison 2/E05.1080p.NF.WEB-DL.mkv",
			Match:      &TMDBMatch{ID: 1611, Type: "tv", Title: "亚森·罗宾", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 5}}},
			WantAction: "main", WantSeason: 2, WantEpisode: 5,
			WantFile: "亚森·罗宾 - S02E05.mkv",
		},
		{
			ID: "R6-12", Category: "法语重音电影",
			InputPath: "Amélie.2001.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 1612, Type: "movie", Title: "天使爱美丽", Year: 2001},
			WantTitle: "Amélie", WantAction: "main", WantFile: "天使爱美丽 (2001).mkv",
		},
		{
			ID: "R6-13", Category: "法语重音电影",
			InputPath: "Léon.The.Professional.1994.Director's.Cut.2160p.UHD.BluRay.mkv",
			Match:     &TMDBMatch{ID: 1613, Type: "movie", Title: "这个杀手不太冷", Year: 1994},
			WantTitle: "Léon The Professional", WantAction: "main", WantFile: "这个杀手不太冷 (1994).mkv",
		},
		{
			ID: "R6-14", Category: "泰文剧名",
			InputPath: "ฉลาดเกมส์โกง.S01E12.1080p.WeTV.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1614, Type: "tv", Title: "天才枪手", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 12}}},
			WantTitle: "ฉลาดเกมส์โกง", WantAction: "main", WantSeason: 1, WantEpisode: 12,
			WantFile: "天才枪手 - S01E12.mkv",
		},
		{
			ID: "R6-15", Category: "日剧集标",
			InputPath: "[日菁字幕组] 孤独的美食家 第十季 第05話 [1080p].mp4",
			Match:     &TMDBMatch{ID: 1604, Type: "tv", Title: "孤独的美食家", Seasons: []TMDBSeasonSummary{{Number: 10, EpisodeCount: 12}}},
			WantTitle: "孤独的美食家", WantAction: "main", WantSeason: 10, WantEpisode: 5,
			WantFile: "孤独的美食家 - S10E05.mp4",
		},
		{
			ID: "R6-16", Category: "日剧前后篇",
			InputPath: "非自然死亡.第01集.前篇.1080p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 1617, Type: "tv", Title: "非自然死亡", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 10}}},
			WantTitle: "非自然死亡", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "非自然死亡 - S01E01 - part1.mkv",
		},
	}
	runAdvRound(t, "Round 6 (CJK & European Dramas)", cases, true)
}

type advBatchFile struct {
	ID          string
	InputPath   string
	WantAction  string // "main" | "extras" | "skip"
	WantSeason  int
	WantEpisode int
	WantFile    string
}

type advBatch struct {
	Name  string
	Match *TMDBMatch
	Files []advBatchFile
}

func runAdvBatchRound(t *testing.T, roundName string, batches []advBatch, strict bool) {
	t.Helper()
	total, maxTotal, perfect, totalFiles := 0, 0, 0, 0
	for _, b := range batches {
		parsedList := make([]ParsedName, len(b.Files))
		bases := make([]string, len(b.Files))
		exts := make([]string, len(b.Files))
		for i, f := range b.Files {
			clean := strings.ReplaceAll(f.InputPath, " / ", " ")
			bases[i] = filepath.Base(clean)
			exts[i] = filepath.Ext(bases[i])
			p := ParseMediaName(f.InputPath)
			if b.Match.Type == "tv" {
				p = ApplyTVPathContext(p, f.InputPath)
			}
			parsedList[i] = p
		}
		aligned := NormalizeEpisodeSequenceForMatch(parsedList, b.Match)

		for i, f := range b.Files {
			totalFiles++
			maxTotal += 10
			p := aligned[i]
			var gotAction, gotFile string
			if isHardSampleOrTrailer(bases[i]) {
				gotAction = "skip"
			} else if ShouldArchiveToExtras(p, bases[i]) {
				gotAction = "extras"
				gotFile = FormatExtraFileNameWithFields(b.Match, p, exts[i], nil)
			} else if ShouldSkipEpisode(p) || p.Episode <= 0 {
				gotAction = "skip"
			} else {
				gotAction = "main"
				gotFile = FormatEpisodeFileNameWithFields(b.Match, p, exts[i], nil)
			}

			sc := 10
			var reasons []string
			if gotAction != f.WantAction {
				sc -= 3
				reasons = append(reasons, fmt.Sprintf("action got=%s want=%s (kind=%s var=%q)", gotAction, f.WantAction, p.ContentKind, p.VariantLabel))
			}
			if f.WantAction != "skip" {
				if p.Season != f.WantSeason || p.Episode != f.WantEpisode {
					sc -= 3
					reasons = append(reasons, fmt.Sprintf("coord got=S%02dE%02d-%d want=S%02dE%02d", p.Season, p.Episode, p.EpisodeEnd, f.WantSeason, f.WantEpisode))
				}
				if gotFile != f.WantFile {
					sc -= 4
					reasons = append(reasons, fmt.Sprintf("file got=%q want=%q", gotFile, f.WantFile))
				}
			} else if gotFile != "" {
				sc -= 4
				reasons = append(reasons, fmt.Sprintf("skip got file=%q", gotFile))
			}
			if sc < 0 {
				sc = 0
			}
			total += sc
			if sc == 10 {
				perfect++
			} else {
				msg := fmt.Sprintf("[%s][%s] %d/10 | in=%s | aligned={S%02dE%02d-%d Part:%d KeepPart:%v Kind:%s Var:%q} | got=(%s,%q) | %s",
					f.ID, b.Name, sc, f.InputPath, p.Season, p.Episode, p.EpisodeEnd, p.EpisodePartNum, p.KeepEpisodePart, p.ContentKind, p.VariantLabel, gotAction, gotFile, strings.Join(reasons, "; "))
				if strict {
					t.Errorf("%s", msg)
				} else {
					t.Logf("%s", msg)
				}
			}
		}
	}
	t.Logf("=== %s SUMMARY: %d/%d (%.1f/100) | perfect %d/%d ===", roundName, total, maxTotal, float64(total)*100/float64(maxTotal), perfect, totalFiles)
}

// Round 7: 整季多文件批量对齐压测 (5 batches, 16 files)
func TestAdversarialRound07_BatchAlignment(t *testing.T) {
	batches := []advBatch{
		{
			Name: "缺中段压缩+混杂衍生与预告",
			Match: &TMDBMatch{ID: 1701, Type: "tv", Title: "大侦探", Seasons: []TMDBSeasonSummary{
				{Number: 9, EpisodeCount: 12, Episodes: []TMDBEpisodeSummary{{Number: 1, Name: "第1期"}, {Number: 2, Name: "第2期"}}},
			}},
			Files: []advBatchFile{
				{ID: "R7-01", InputPath: "大侦探.第9季.第1期上.2160p.mkv", WantAction: "main", WantSeason: 9, WantEpisode: 1, WantFile: "大侦探 - S09E01 - part1.mkv"},
				{ID: "R7-02", InputPath: "大侦探.第9季.第1期下.2160p.mkv", WantAction: "main", WantSeason: 9, WantEpisode: 1, WantFile: "大侦探 - S09E01 - part2.mkv"},
				{ID: "R7-03", InputPath: "大侦探.第9季.第1期.加更版.2160p.mkv", WantAction: "extras", WantSeason: 9, WantEpisode: 1, WantFile: "大侦探 - S09E01 - 加更.mkv"},
				{ID: "R7-04", InputPath: "大侦探.第9季.第1期.预告片.2160p.mkv", WantAction: "skip"},
			},
		},
		{
			Name: "先导片占E01顺延+连集同步偏移",
			Match: &TMDBMatch{ID: 1702, Type: "tv", Title: "花儿与少年", Seasons: []TMDBSeasonSummary{
				{Number: 5, EpisodeCount: 13, Episodes: []TMDBEpisodeSummary{
					{Number: 1, Name: "先导片：启程"},
					{Number: 2, Name: "第1期"},
					{Number: 3, Name: "第2期"},
					{Number: 4, Name: "第3期"},
				}},
			}},
			Files: []advBatchFile{
				{ID: "R7-05", InputPath: "花儿与少年.S05E00.先导片.1080p.mkv", WantAction: "main", WantSeason: 5, WantEpisode: 1, WantFile: "花儿与少年 - S05E01.mkv"},
				{ID: "R7-06", InputPath: "花儿与少年.S05E01.1080p.mkv", WantAction: "main", WantSeason: 5, WantEpisode: 2, WantFile: "花儿与少年 - S05E02.mkv"},
				{ID: "R7-07", InputPath: "花儿与少年.S05E02-E03.1080p.mkv", WantAction: "main", WantSeason: 5, WantEpisode: 3, WantFile: "花儿与少年 - S05E03-E04.mkv"},
			},
		},
		{
			Name: "绝对集数跨季折叠",
			Match: &TMDBMatch{ID: 1703, Type: "tv", Title: "示例番剧", Seasons: []TMDBSeasonSummary{
				{Number: 1, EpisodeCount: 24},
				{Number: 2, EpisodeCount: 12},
			}},
			Files: []advBatchFile{
				{ID: "R7-08", InputPath: "[SubsPlease] Demo Anime - 25 [1080p].mkv", WantAction: "main", WantSeason: 2, WantEpisode: 1, WantFile: "示例番剧 - S02E01.mkv"},
				{ID: "R7-09", InputPath: "[SubsPlease] Demo Anime - 26 [1080p].mkv", WantAction: "main", WantSeason: 2, WantEpisode: 2, WantFile: "示例番剧 - S02E02.mkv"},
				{ID: "R7-10", InputPath: "[SubsPlease] Demo Anime - 27 [1080p].mkv", WantAction: "main", WantSeason: 2, WantEpisode: 3, WantFile: "示例番剧 - S02E03.mkv"},
			},
		},
		{
			Name: "TMDB半期拆集顺延展开",
			Match: &TMDBMatch{ID: 1704, Type: "tv", Title: "新说唱", Seasons: []TMDBSeasonSummary{
				{Number: 1, EpisodeCount: 4, Episodes: []TMDBEpisodeSummary{
					{Number: 1, Name: "第1期上"},
					{Number: 2, Name: "第1期下"},
					{Number: 3, Name: "第2期上"},
					{Number: 4, Name: "第2期下"},
				}},
			}},
			Files: []advBatchFile{
				{ID: "R7-11", InputPath: "新说唱.S01E01.Part1.2160p.mkv", WantAction: "main", WantSeason: 1, WantEpisode: 1, WantFile: "新说唱 - S01E01.mkv"},
				{ID: "R7-12", InputPath: "新说唱.S01E01.Part2.2160p.mkv", WantAction: "main", WantSeason: 1, WantEpisode: 2, WantFile: "新说唱 - S01E02.mkv"},
				{ID: "R7-13", InputPath: "新说唱.S01E02.Part1.2160p.mkv", WantAction: "main", WantSeason: 1, WantEpisode: 3, WantFile: "新说唱 - S01E03.mkv"},
			},
		},
		{
			Name: "同集多Part衍生防撞名",
			Match: &TMDBMatch{ID: 1705, Type: "tv", Title: "歌手2024", Seasons: []TMDBSeasonSummary{
				{Number: 1, EpisodeCount: 12},
			}},
			Files: []advBatchFile{
				{ID: "R7-14", InputPath: "歌手2024.S01E02.加更版.Part1.2160p.mkv", WantAction: "extras", WantSeason: 1, WantEpisode: 2, WantFile: "歌手2024 - S01E02 - 加更 - part1.mkv"},
				{ID: "R7-15", InputPath: "歌手2024.S01E02.加更版.Part2.2160p.mkv", WantAction: "extras", WantSeason: 1, WantEpisode: 2, WantFile: "歌手2024 - S01E02 - 加更 - part2.mkv"},
				{ID: "R7-16", InputPath: "歌手2024.S01E02.纯享版.2160p.mkv", WantAction: "extras", WantSeason: 1, WantEpisode: 2, WantFile: "歌手2024 - S01E02 - 纯享.mkv"},
			},
		},
	}
	runAdvBatchRound(t, "Round 7 (Batch Alignment)", batches, true)
}

// Round 8: 技术标签提取与完整重命名字段 (16 cases)
func TestAdversarialRound08_TechnicalTagsAndNamingFields(t *testing.T) {
	cases := []advCase{
		{
			ID: "R8-01", Category: "UHD REMUX",
			InputPath:    "Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.DV.HDR10+.HEVC.TrueHD.7.1.Atmos-FraMeSToR.mkv",
			Match:        &TMDBMatch{ID: 1801, Type: "movie", Title: "沙丘2", Year: 2024},
			NamingFields: []string{"quality", "source", "release_type", "hdr", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "Dune Part Two", WantAction: "main",
			WantFile: "沙丘2 (2024) - 2160p - UHD BluRay - Remux - Dolby Vision - HDR10+ - HEVC - TrueHD Atmos - 7.1 - FraMeSToR.mkv",
		},
		{
			ID: "R8-02", Category: "WEB-DL DoVi",
			InputPath:    "Oppenheimer.2023.2160p.MA.WEB-DL.DoVi.HDR10.H.265.DDP5.1.Atmos-CMRG.mkv",
			Match:        &TMDBMatch{ID: 1802, Type: "movie", Title: "奥本海默", Year: 2023},
			NamingFields: []string{"quality", "source", "hdr", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "Oppenheimer", WantAction: "main",
			WantFile: "奥本海默 (2023) - 2160p - WEB-DL - Dolby Vision - HDR10 - HEVC - DDP Atmos 5.1 - CMRG.mkv",
		},
		{
			ID: "R8-03", Category: "AV1+60fps+10bit",
			InputPath:    "Avatar.The.Way.of.Water.2022.2160p.DSNP.WEB-DL.HFR.60fps.10bit.HDR.AV1.DDP5.1-HHWEB.mkv",
			Match:        &TMDBMatch{ID: 1803, Type: "movie", Title: "阿凡达：水之道", Year: 2022},
			NamingFields: []string{"quality", "source", "hdr", "video_codec", "color_depth", "frame_rate", "release_group"},
			WantTitle:    "Avatar The Way of Water", WantAction: "main",
			WantFile: "阿凡达：水之道 (2022) - 2160p - WEB-DL - HDR - AV1 - 10-bit - 60fps - HHWEB.mkv",
		},
		{
			ID: "R8-04", Category: "DTS-HD MA",
			InputPath:    "Interstellar.2014.1080p.BluRay.x264.DTS-HD.MA.5.1-WiKi.mkv",
			Match:        &TMDBMatch{ID: 1804, Type: "movie", Title: "星际穿越", Year: 2014},
			NamingFields: []string{"quality", "source", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "Interstellar", WantAction: "main",
			WantFile: "星际穿越 (2014) - 1080p - BluRay - H.264 - DTS-HD MA - 5.1 - WiKi.mkv",
		},
		{
			ID: "R8-05", Category: "DTS-X+10bit",
			InputPath:    "Blade.Runner.2049.2017.2160p.UHD.BluRay.x265.10bit.HDR.DTS-X.7.1-BeiTai.mkv",
			Match:        &TMDBMatch{ID: 1805, Type: "movie", Title: "银翼杀手2049", Year: 2017},
			NamingFields: []string{"quality", "hdr", "video_codec", "color_depth", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "Blade Runner 2049", WantAction: "main",
			WantFile: "银翼杀手2049 (2017) - 2160p - HDR - HEVC - 10-bit - DTS:X - 7.1 - BeiTai.mkv",
		},
		{
			ID: "R8-06", Category: "美剧DV+Atmos",
			InputPath:    "The.Last.of.Us.S01E01.2160p.HMAX.WEB-DL.DDP.5.1.Atmos.DV.H.265-NTb.mkv",
			Match:        &TMDBMatch{ID: 1806, Type: "tv", Title: "最后生还者", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 9}}},
			NamingFields: []string{"quality", "source", "hdr", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "The Last of Us", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "最后生还者 - S01E01 - 2160p - WEB-DL - Dolby Vision - HEVC - DDP Atmos 5.1 - NTb.mkv",
		},
		{
			ID: "R8-07", Category: "国粤双语简繁",
			InputPath:    "让子弹飞.2010.1080p.BluRay.x264.国粤双语.简繁中字-CMCT.mkv",
			Match:        &TMDBMatch{ID: 1310, Type: "movie", Title: "让子弹飞", Year: 2010},
			NamingFields: []string{"quality", "source", "video_codec", "audio_language", "subtitle", "release_group"},
			WantTitle:    "让子弹飞", WantAction: "main",
			WantFile: "让子弹飞 (2010) - 1080p - BluRay - H.264 - 国语 - 粤语 - CHS - CHT - CMCT.mkv",
		},
		{
			ID: "R8-08", Category: "HDR Vivid",
			InputPath:    "流浪地球2.2023.4K.WEB-DL.60FPS.HDR.Vivid.H265.AAC-UBWEB.mp4",
			Match:        &TMDBMatch{ID: 1309, Type: "movie", Title: "流浪地球2", Year: 2023},
			NamingFields: []string{"quality", "source", "hdr", "video_codec", "frame_rate", "release_group"},
			WantTitle:    "流浪地球2", WantAction: "main",
			WantFile: "流浪地球2 (2023) - 2160p - WEB-DL - HDR Vivid - HEVC - 60fps - UBWEB.mp4",
		},
		{
			ID: "R8-09", Category: "动漫Ma10p+FLAC",
			InputPath:    "[VCB-Studio] Frieren [01][Ma10p_1080p][x265_flac].mkv",
			Match:        &TMDBMatch{ID: 1216, Type: "tv", Title: "葬送的芙莉莲", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 28}}},
			NamingFields: []string{"quality", "video_codec", "color_depth", "audio_codec", "release_group"},
			WantTitle:    "Frieren", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "葬送的芙莉莲 - S01E01 - 1080p - HEVC - 10-bit - FLAC - VCB-Studio.mkv",
		},
		{
			ID: "R8-10", Category: "WEBRip区分",
			InputPath:    "Stranger.Things.S04E09.1080p.NF.WEBRip.DDP5.1.Atmos.x264-FLUX.mkv",
			Match:        &TMDBMatch{ID: 1401, Type: "tv", Title: "怪奇物语", Seasons: []TMDBSeasonSummary{{Number: 4, EpisodeCount: 9}}},
			NamingFields: []string{"quality", "source", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "Stranger Things", WantAction: "main", WantSeason: 4, WantEpisode: 9,
			WantFile: "怪奇物语 - S04E09 - 1080p - WEBRip - H.264 - DDP Atmos 5.1 - FLUX.mkv",
		},
		{
			ID: "R8-11", Category: "综艺Part+完整标签",
			InputPath:    "大侦探.S09E01.Part2.2160p.MGTV.WEB-DL.H265.10bit.DDP2.0-HHWEB.mkv",
			Match:        &TMDBMatch{ID: 1101, Type: "tv", Title: "大侦探", Seasons: []TMDBSeasonSummary{{Number: 9, EpisodeCount: 12}}},
			NamingFields: []string{"quality", "source", "video_codec", "color_depth", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "大侦探", WantAction: "main", WantSeason: 9, WantEpisode: 1,
			WantFile: "大侦探 - S09E01 - part2 - 2160p - WEB-DL - HEVC - 10-bit - DDP 2.0 - HHWEB.mkv",
		},
		{
			ID: "R8-12", Category: "HDR10Plus+BDRip",
			InputPath:    "John.Wick.Chapter.4.2023.2160p.UHD.BDRip.DoVi.HDR10Plus.HEVC.TrueHD.7.1-CHD.mkv",
			Match:        &TMDBMatch{ID: 1812, Type: "movie", Title: "疾速追杀4", Year: 2023},
			NamingFields: []string{"quality", "source", "hdr", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "John Wick Chapter 4", WantAction: "main",
			WantFile: "疾速追杀4 (2023) - 2160p - BDRip - Dolby Vision - HDR10+ - HEVC - TrueHD - 7.1 - CHD.mkv",
		},
		{
			ID: "R8-13", Category: "内封中字+DTS",
			InputPath:    "Parasite.2019.1080p.BluRay.x264.DTS.5.1.内封中字-FRDS.mkv",
			Match:        &TMDBMatch{ID: 1615, Type: "movie", Title: "寄生虫", Year: 2019},
			NamingFields: []string{"quality", "source", "video_codec", "audio_codec", "audio_channels", "subtitle", "release_group"},
			WantTitle:    "Parasite", WantAction: "main",
			WantFile: "寄生虫 (2019) - 1080p - BluRay - H.264 - DTS - 5.1 - CHS - FRDS.mkv",
		},
		{
			ID: "R8-14", Category: "HLG+HULU",
			InputPath:    "Shogun.2024.S01E01.2160p.HULU.WEB-DL.DDP5.1.H.265.HLG-FLUX.mkv",
			Match:        &TMDBMatch{ID: 1814, Type: "tv", Title: "幕府将军", Year: 2024, Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 10}}},
			NamingFields: []string{"quality", "source", "hdr", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "Shogun", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "幕府将军 - S01E01 - 2160p - WEB-DL - HLG - HEVC - DDP 5.1 - FLUX.mkv",
		},
		{
			ID: "R8-15", Category: "12bit+Atmos前置",
			InputPath:    "The.Batman.2022.2160p.UHD.BluRay.12bit.DV.HEVC.Atmos.TrueHD.7.1-EPSiLON.mkv",
			Match:        &TMDBMatch{ID: 1815, Type: "movie", Title: "新蝙蝠侠", Year: 2022},
			NamingFields: []string{"quality", "source", "hdr", "video_codec", "color_depth", "audio_codec", "audio_channels", "release_group"},
			WantTitle:    "The Batman", WantAction: "main",
			WantFile: "新蝙蝠侠 (2022) - 2160p - UHD BluRay - Dolby Vision - HEVC - 12-bit - TrueHD Atmos - 7.1 - EPSiLON.mkv",
		},
		{
			ID: "R8-16", Category: "国产剧全字段",
			InputPath:    "庆余年.S02E05.2160p.TX.WEB-DL.H265.60fps.DDP.5.1.国语中字-ADWeb.mkv",
			Match:        &TMDBMatch{ID: 1503, Type: "tv", Title: "庆余年", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 36}}},
			NamingFields: []string{"quality", "source", "video_codec", "frame_rate", "audio_codec", "audio_channels", "audio_language", "subtitle", "release_group"},
			WantTitle:    "庆余年", WantAction: "main", WantSeason: 2, WantEpisode: 5,
			WantFile: "庆余年 - S02E05 - 2160p - WEB-DL - HEVC - 60fps - DDP 5.1 - 国语 - CHS - ADWeb.mkv",
		},
	}
	runAdvRound(t, "Round 8 (Technical Tags & Naming Fields)", cases, true)
}

// Round 9: 极端广告污染、全角空格、装饰符号、非法字符与伴随字幕 (16 cases, 严格精确标题防噪声泄漏)
func TestAdversarialRound09_ExtremeNoiseAndSubtitles(t *testing.T) {
	cases := []advCase{
		{
			ID: "R9-01", Category: "网站广告前缀",
			InputPath:      "【阳光电影www.ygdy8.com】肖申克的救赎.1994.BD.1080p.中英双字.mkv",
			Match:          &TMDBMatch{ID: 1901, Type: "movie", Title: "肖申克的救赎", Year: 1994},
			WantExactTitle: "肖申克的救赎", WantAction: "main", WantFile: "肖申克的救赎 (1994).mkv",
		},
		{
			ID: "R9-02", Category: "网站广告前缀",
			InputPath:      "[电影天堂www.dytt89.com]霸王别姬.1993.1080p.BluRay.x264.mkv",
			Match:          &TMDBMatch{ID: 1902, Type: "movie", Title: "霸王别姬", Year: 1993},
			WantExactTitle: "霸王别姬", WantAction: "main", WantFile: "霸王别姬 (1993).mkv",
		},
		{
			ID: "R9-03", Category: "微信引流前缀",
			InputPath:      "更多资源加VX123456_流浪地球.2019.2160p.WEB-DL.mkv",
			Match:          &TMDBMatch{ID: 1903, Type: "movie", Title: "流浪地球", Year: 2019},
			WantExactTitle: "流浪地球", WantAction: "main", WantFile: "流浪地球 (2019).mkv",
		},
		{
			ID: "R9-04", Category: "全角空格噪声",
			InputPath:      "====最新高清====\u3000沙丘\u30002021\u30002160p.UHD.BluRay.mkv",
			Match:          &TMDBMatch{ID: 1315, Type: "movie", Title: "沙丘", Year: 2021},
			WantExactTitle: "沙丘", WantAction: "main", WantFile: "沙丘 (2021).mkv",
		},
		{
			ID: "R9-05", Category: "公众号广告括号",
			InputPath:      "【关注公众号：电影库】奥本海默.2023.2160p.REMUX.mkv",
			Match:          &TMDBMatch{ID: 1802, Type: "movie", Title: "奥本海默", Year: 2023},
			WantExactTitle: "奥本海默", WantAction: "main", WantFile: "奥本海默 (2023).mkv",
		},
		{
			ID: "R9-06", Category: "非法字符清洗",
			InputPath:      "Mission.Impossible.Dead.Reckoning.2023.2160p.WEB-DL.mkv",
			Match:          &TMDBMatch{ID: 1906, Type: "movie", Title: "Mission: Impossible? <Part> *1*", Year: 2023},
			WantExactTitle: "Mission Impossible Dead Reckoning", WantAction: "main", WantFile: "Mission - Impossible Part 1 (2023).mkv",
		},
		{
			ID: "R9-07", Category: "中文站点空格域名",
			InputPath:      "【高清剧集网 www.hdtv88.com】庆余年.S02E10.2160p.WEB-DL.mkv",
			Match:          &TMDBMatch{ID: 1503, Type: "tv", Title: "庆余年", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 36}}},
			WantExactTitle: "庆余年", WantAction: "main", WantSeason: 2, WantEpisode: 10,
			WantFile: "庆余年 - S02E10.mkv",
		},
		{
			ID: "R9-08", Category: "多层方括号",
			InputPath:      "[www.btbtt12.com][大侦探][S09E05][2160p][MGTV].mkv",
			Match:          &TMDBMatch{ID: 1101, Type: "tv", Title: "大侦探", Seasons: []TMDBSeasonSummary{{Number: 9, EpisodeCount: 12}}},
			WantExactTitle: "大侦探", WantAction: "main", WantSeason: 9, WantEpisode: 5,
			WantFile: "大侦探 - S09E05.mkv",
		},
		{
			ID: "R9-09", Category: "伴随字幕",
			InputPath:      "三体.S01E01.2160p.WEB-DL.zh.srt",
			Match:          &TMDBMatch{ID: 1505, Type: "tv", Title: "三体", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 30}}},
			WantExactTitle: "三体", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "三体 - S01E01.srt",
		},
		{
			ID: "R9-10", Category: "伴随双语字幕",
			InputPath:      "The.Last.of.Us.S01E03.2160p.WEB-DL.chs&eng.ass",
			Match:          &TMDBMatch{ID: 1806, Type: "tv", Title: "最后生还者", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 9}}},
			WantExactTitle: "The Last of Us", WantAction: "main", WantSeason: 1, WantEpisode: 3,
			WantFile: "最后生还者 - S01E03.ass",
		},
		{
			ID: "R9-11", Category: "直角引号+无广告",
			InputPath:      "（无广告）『狂飙』S01E15.2160p.iQIYI.WEB-DL.mkv",
			Match:          &TMDBMatch{ID: 1502, Type: "tv", Title: "狂飙", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 39}}},
			WantExactTitle: "狂飙", WantAction: "main", WantSeason: 1, WantEpisode: 15,
			WantFile: "狂飙 - S01E15.mkv",
		},
		{
			ID: "R9-12", Category: "星标推荐前缀",
			InputPath:      "★热播推荐★ 繁花.Blossoms.Shanghai.S01E08.2023.2160p.WEB-DL.mkv",
			Match:          &TMDBMatch{ID: 1912, Type: "tv", Title: "繁花", Year: 2023, Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 30}}},
			WantExactTitle: "繁花", WantAction: "main", WantSeason: 1, WantEpisode: 8,
			WantFile: "繁花 - S01E08.mkv",
		},
		{
			ID: "R9-13", Category: "三层规格括号",
			InputPath:      "【4K蓝光】【杜比视界】【国英双语】阿凡达.2009.2160p.UHD.BluRay.mkv",
			Match:          &TMDBMatch{ID: 1308, Type: "movie", Title: "阿凡达", Year: 2009},
			WantExactTitle: "阿凡达", WantAction: "main", WantFile: "阿凡达 (2009).mkv",
		},
		{
			ID: "R9-14", Category: "站点域名+BD1080p",
			InputPath:      "[6v电影www.6vdy.org]寄生虫.2019.BD1080p.韩语中字.mkv",
			Match:          &TMDBMatch{ID: 1615, Type: "movie", Title: "寄生虫", Year: 2019},
			WantExactTitle: "寄生虫", WantAction: "main", WantFile: "寄生虫 (2019).mkv",
		},
		{
			ID: "R9-15", Category: "尾部站点括号+发布组",
			InputPath:      "The.Godfather.1972.1080p.BluRay.x264-CHD[rarbg.to].mkv",
			Match:          &TMDBMatch{ID: 1915, Type: "movie", Title: "教父", Year: 1972},
			NamingFields:   []string{"quality", "source", "video_codec", "release_group"},
			WantExactTitle: "The Godfather", WantAction: "main",
			WantFile: "教父 (1972) - 1080p - BluRay - H.264 - CHD.mkv",
		},
		{
			ID: "R9-16", Category: "三层吹嘘括号",
			InputPath:      "【首发】【未删减】【全网最快】漫长的季节.S01E12.2023.2160p.TX.WEB-DL.mkv",
			Match:          &TMDBMatch{ID: 1916, Type: "tv", Title: "漫长的季节", Year: 2023, Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 12}}},
			WantExactTitle: "漫长的季节", WantAction: "main", WantSeason: 1, WantEpisode: 12,
			WantFile: "漫长的季节 - S01E12.mkv",
		},
	}
	runAdvRound(t, "Round 9 (Extreme Noise & Subtitles)", cases, true)
}

// Round 10: 终极交叉大考（多陷阱复合叠加：广告+全角+多语+连播+分盘+衍生+全字段+字幕+硬跳过）
func TestAdversarialRound10_UltimateCrossCategoryBoss(t *testing.T) {
	cases := []advCase{
		{
			ID: "R10-01", Category: "广告+全角日期+期上+全字段",
			InputPath: "【阳光电影www.ygdy8.com】你好星期六.２０２４年０８月１０日期上.2160p.MGTV.WEB-DL.H265.10bit.DDP2.0-HHWEB.mkv",
			Match: &TMDBMatch{
				ID: 2001, Type: "tv", Title: "你好，星期六",
				Seasons: []TMDBSeasonSummary{{
					Number: 3, AirDateYear: 2024, EpisodeCount: 52,
					Episodes: []TMDBEpisodeSummary{{Number: 32, Name: "20240810期", AirDate: "2024-08-10"}},
				}},
			},
			NamingFields:   []string{"quality", "source", "video_codec", "color_depth", "audio_codec", "audio_channels", "release_group"},
			WantExactTitle: "你好星期六", WantAction: "main", WantSeason: 3, WantEpisode: 32,
			WantFile: "你好，星期六 - S03E32 - part1 - 2160p - WEB-DL - HEVC - 10-bit - DDP 2.0 - HHWEB.mkv",
		},
		{
			ID: "R10-02", Category: "星标+直角引号+中文双集+HDRVivid",
			InputPath: "★热播推荐★ 『庆余年』第01-02集.2160p.TX.WEB-DL.H265.HDR.Vivid.60fps.DDP5.1.Atmos-ADWeb.mkv",
			Match: &TMDBMatch{
				ID: 1503, Type: "tv", Title: "庆余年",
				Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 46}},
			},
			NamingFields:   []string{"quality", "source", "hdr", "video_codec", "frame_rate", "audio_codec", "audio_channels", "release_group"},
			WantExactTitle: "庆余年", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "庆余年 - S01E01-E02 - 2160p - WEB-DL - HDR Vivid - HEVC - 60fps - DDP Atmos 5.1 - ADWeb.mkv",
		},
		{
			ID: "R10-03", Category: "字幕组+日番半集+Ma10p+FLAC",
			InputPath: "[VCB-Studio] 86 -不存在的战区- - 11.5 [Ma10p_1080p][x265_flac].mkv",
			Match: &TMDBMatch{
				ID: 2003, Type: "tv", Title: "86 -不存在的战区-",
				Seasons: []TMDBSeasonSummary{{Number: 0, EpisodeCount: 2}, {Number: 1, EpisodeCount: 23}},
			},
			NamingFields:   []string{"quality", "video_codec", "color_depth", "audio_codec", "release_group"},
			WantExactTitle: "不存在的战区", WantAction: "extras", WantSeason: 1, WantEpisode: 11,
			WantFile: "86 -不存在的战区- - S01E11 - SP11.5 - 1080p - HEVC - 10-bit - FLAC - VCB-Studio.mkv",
		},
		{
			ID: "R10-04", Category: "点缩写+连播&+双HDR+Atmos",
			InputPath: "Agents.of.S.H.I.E.L.D.S07E12&E13.2160p.DSNP.WEB-DL.DoVi.HDR10Plus.HEVC.DDP5.1.Atmos-FLUX.mkv",
			Match: &TMDBMatch{
				ID: 1412, Type: "tv", Title: "神盾局特工",
				Seasons: []TMDBSeasonSummary{{Number: 7, EpisodeCount: 13}},
			},
			NamingFields:   []string{"quality", "source", "hdr", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantExactTitle: "Agents of S H I E L D", WantAction: "main", WantSeason: 7, WantEpisode: 12,
			WantFile: "神盾局特工 - S07E12-E13 - 2160p - WEB-DL - Dolby Vision - HDR10+ - HEVC - DDP Atmos 5.1 - FLUX.mkv",
		},
		{
			ID: "R10-05", Category: "韩语季目录+前置集数+DV+Atmos",
			InputPath: "오징어 게임/시즌 2/07.2160p.NF.WEB-DL.DV.HEVC.DDP5.1.Atmos-NTb.mkv",
			Match: &TMDBMatch{
				ID: 1606, Type: "tv", Title: "鱿鱼游戏",
				Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 7}},
			},
			NamingFields:   []string{"quality", "source", "hdr", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantExactTitle: "오징어 게임", WantAction: "main", WantSeason: 2, WantEpisode: 7,
			WantFile: "鱿鱼游戏 - S02E07 - 2160p - WEB-DL - Dolby Vision - HEVC - DDP Atmos 5.1 - NTb.mkv",
		},
		{
			ID: "R10-06", Category: "微信前缀+罗马迷你剧+DTS-HD MA",
			InputPath: "更多资源加VX9988_The.Pacific.Pt.III.1080p.BluRay.x264.DTS-HD.MA.5.1-WiKi.mkv",
			Match: &TMDBMatch{
				ID: 1406, Type: "tv", Title: "太平洋战争",
				Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 10}},
			},
			NamingFields:   []string{"quality", "source", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantExactTitle: "The Pacific", WantAction: "main", WantSeason: 1, WantEpisode: 3,
			WantFile: "太平洋战争 - S01E03 - 1080p - BluRay - H.264 - DTS-HD MA - 5.1 - WiKi.mkv",
		},
		{
			ID: "R10-07", Category: "法语重音+Disc2+UHD REMUX",
			InputPath:      "Léon.The.Professional.1994.Disc2.2160p.UHD.BluRay.REMUX.DV.HDR10+.HEVC.TrueHD.7.1.Atmos-FraMeSToR.mkv",
			Match:          &TMDBMatch{ID: 1313, Type: "movie", Title: "这个杀手不太冷", Year: 1994},
			NamingFields:   []string{"quality", "source", "release_type", "hdr", "video_codec", "audio_codec", "audio_channels", "release_group"},
			WantExactTitle: "Léon The Professional", WantAction: "main",
			WantFile: "这个杀手不太冷 (1994) - Disc2 - 2160p - UHD BluRay - Remux - Dolby Vision - HDR10+ - HEVC - TrueHD Atmos - 7.1 - FraMeSToR.mkv",
		},
		{
			ID: "R10-08", Category: "字幕组+中文集数+后篇",
			InputPath: "【追新番字幕组】非自然死亡.第十二集.后篇.1080p.WEB-DL.mkv",
			Match: &TMDBMatch{
				ID: 2008, Type: "tv", Title: "非自然死亡",
				Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 12}},
			},
			WantExactTitle: "非自然死亡", WantAction: "main", WantSeason: 1, WantEpisode: 12,
			WantFile: "非自然死亡 - S01E12 - part3.mkv",
		},
		{
			ID: "R10-09", Category: "连字符片名+12bit+非法字符",
			InputPath:      "WALL-E.2008.2160p.UHD.BluRay.12bit.DV.HEVC.TrueHD.7.1.Atmos-EPSiLON.mkv",
			Match:          &TMDBMatch{ID: 1310, Type: "movie", Title: "WALL·E: 机器人总动员?", Year: 2008},
			NamingFields:   []string{"quality", "source", "hdr", "video_codec", "color_depth", "audio_codec", "audio_channels", "release_group"},
			WantExactTitle: "WALL E", WantAction: "main",
			WantFile: "WALL·E - 机器人总动员 (2008) - 2160p - UHD BluRay - Dolby Vision - HEVC - 12-bit - TrueHD Atmos - 7.1 - EPSiLON.mkv",
		},
		{
			ID: "R10-10", Category: "双语斜杠+先导片下+无S0",
			InputPath: "乘风2024 / Sisters Who Make Waves.S05E00.先导片(下).1080p.MGTV.WEB-DL.mp4",
			Match: &TMDBMatch{
				ID: 1102, Type: "tv", Title: "乘风",
				Seasons: []TMDBSeasonSummary{{
					Number: 5, AirDateYear: 2024, EpisodeCount: 12,
					Episodes: []TMDBEpisodeSummary{{Number: 1, Name: "第1期 初舞台", AirDate: "2024-04-19"}},
				}},
			},
			WantExactTitle: "乘风", WantAction: "extras", WantSeason: 5, WantEpisode: 0,
			WantFile: "乘风 - S05E00 - 先导片 - part3.mp4",
		},
		{
			ID: "R10-11", Category: "广告+伴随双语字幕+裸连集",
			InputPath: "【高清剧集网 www.hdtv88.com】Game.of.Thrones.S02E05-06.1080p.BluRay.chs&eng.ass",
			Match: &TMDBMatch{
				ID: 1403, Type: "tv", Title: "权力的游戏",
				Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 10}},
			},
			WantExactTitle: "Game of Thrones", WantAction: "main", WantSeason: 2, WantEpisode: 5,
			WantFile: "权力的游戏 - S02E05-E06.ass",
		},
		{
			ID: "R10-12", Category: "方括号广告+无数字SP+年份",
			InputPath: "【无广告】Legal High SP 2013 1080p.BluRay.x264.mkv",
			Match: &TMDBMatch{
				ID: 1612, Type: "tv", Title: "胜者即是正义",
				Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 11}},
			},
			WantExactTitle: "Legal High", WantAction: "extras", WantSeason: 0, WantEpisode: 0,
			WantFile: "胜者即是正义 - SP.mkv",
		},
		{
			ID: "R10-13", Category: "泰文片名+x格式连播",
			InputPath: "ฉลาดเกมส์โกง.01x11x12.1080p.WeTV.WEB-DL.mkv",
			Match: &TMDBMatch{
				ID: 1613, Type: "tv", Title: "天才枪手",
				Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 12}},
			},
			WantExactTitle: "ฉลาดเกมส์โกง", WantAction: "main", WantSeason: 1, WantEpisode: 11,
			WantFile: "天才枪手 - S01E11-E12.mkv",
		},
		{
			ID: "R10-14", Category: "站点广告+国粤双语+简繁中字",
			InputPath:      "[6v电影www.6vdy.org]让子弹飞.2010.1080p.BluRay.x264.国粤双语.简繁中字-CMCT.mkv",
			Match:          &TMDBMatch{ID: 2014, Type: "movie", Title: "让子弹飞", Year: 2010},
			NamingFields:   []string{"quality", "source", "video_codec", "audio_language", "subtitle", "release_group"},
			WantExactTitle: "让子弹飞", WantAction: "main",
			WantFile: "让子弹飞 (2010) - 1080p - BluRay - H.264 - 国语 - 粤语 - CHS - CHT - CMCT.mkv",
		},
		{
			ID: "R10-15", Category: "星标+字幕组BDMenu硬跳过",
			InputPath: "★首发★ [VCB-Studio] Frieren [BDMenu01][Ma10p_1080p].mkv",
			Match: &TMDBMatch{
				ID: 1201, Type: "tv", Title: "葬送的芙莉莲",
				Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 28}},
			},
			WantAction: "skip",
		},
		{
			ID: "R10-16", Category: "综艺中文季期+括号SVIP尊享",
			InputPath: "大侦探.第九季.第11期【SVIP尊享】.2160p.MGTV.WEB-DL.H265-UBWEB.mkv",
			Match: &TMDBMatch{
				ID: 1101, Type: "tv", Title: "大侦探",
				Seasons: []TMDBSeasonSummary{{Number: 9, EpisodeCount: 12}},
			},
			WantExactTitle: "大侦探", WantAction: "extras", WantSeason: 9, WantEpisode: 11,
			WantFile: "大侦探 - S09E11 - 会员版.mkv",
		},
	}
	runAdvRound(t, "Round 10 (Ultimate Cross-Category Boss)", cases, true)
}
