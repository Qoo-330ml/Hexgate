package organizer

import (
	"path/filepath"
	"strings"
	"testing"
)

type renameRegressionCase struct {
	ID          string
	Category    string
	InputPath   string
	Match       *TMDBMatch
	WantTitle   string // expected case-insensitive substring of parsed.Title (empty to skip check)
	WantAction  string // "main" | "extras" | "skip"
	WantSeason  int
	WantEpisode int
	WantFile    string
}

// TestRenameAdversarialRegression locks in 50 adversarial recognition & renaming cases
// across 6 categories: Chinese variety, JP/KR variety, Chinese drama, anime, US/UK TV, and movies.
func TestRenameAdversarialRegression(t *testing.T) {
	cases := []renameRegressionCase{
		// ===== 1. 国产综艺 (10) =====
		{
			ID: "V01", Category: "国产综艺",
			InputPath: "大侦探 第九季 第1期下 2160p 芒果TV高码率.mkv",
			Match:     &TMDBMatch{ID: 101, Type: "tv", Title: "大侦探", Seasons: []TMDBSeasonSummary{{Number: 9, EpisodeCount: 12}}},
			WantTitle: "大侦探", WantAction: "main", WantSeason: 9, WantEpisode: 1,
			WantFile: "大侦探 - S09E01 - part3.mkv",
		},
		{
			ID: "V02", Category: "国产综艺",
			InputPath: "奔跑吧.第八季.第05期中.1080p.WEB-DL.H264.AAC.mp4",
			Match:     &TMDBMatch{ID: 102, Type: "tv", Title: "奔跑吧", Seasons: []TMDBSeasonSummary{{Number: 8, EpisodeCount: 12}}},
			WantTitle: "奔跑吧", WantAction: "main", WantSeason: 8, WantEpisode: 5,
			WantFile: "奔跑吧 - S08E05 - part2.mp4",
		},
		{
			ID: "V03", Category: "国产综艺",
			InputPath: "花儿与少年·丝路季 第3期 会员加更版 1080p.mkv",
			Match:     &TMDBMatch{ID: 103, Type: "tv", Title: "花儿与少年", Seasons: []TMDBSeasonSummary{{Number: 5, EpisodeCount: 12}}},
			WantTitle: "花儿与少年", WantAction: "extras", WantSeason: 1, WantEpisode: 3,
			WantFile: "花儿与少年 - S01E03 - 会员Plus.mkv",
		},
		{
			ID: "V04", Category: "国产综艺",
			InputPath: "乘风2024 第0期 超前企划 1080p.MGTV.WEB-DL.mkv",
			Match: &TMDBMatch{ID: 104, Type: "tv", Title: "乘风", Seasons: []TMDBSeasonSummary{
				{Number: 0, EpisodeCount: 1, Episodes: []TMDBEpisodeSummary{{Number: 1, Name: "超前企划"}}},
				{Number: 5, AirDateYear: 2024, EpisodeCount: 12},
			}},
			WantTitle: "乘风", WantAction: "main", WantSeason: 0, WantEpisode: 1,
			WantFile: "乘风 - S00E01.mkv",
		},
		{
			ID: "V05", Category: "国产综艺",
			InputPath: "披荆斩棘4.S04E05.二公舞台纯享版.2160p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 105, Type: "tv", Title: "披荆斩棘", Seasons: []TMDBSeasonSummary{{Number: 4, EpisodeCount: 12}}},
			WantTitle: "披荆斩棘", WantAction: "extras", WantSeason: 4, WantEpisode: 5,
			WantFile: "披荆斩棘 - S04E05 - 舞台纯享.mkv",
		},
		{
			ID: "V06", Category: "国产综艺",
			InputPath: "你好，星期六.20240810期.1080p.MGTV.WEB-DL.H264.mkv",
			Match: &TMDBMatch{ID: 106, Type: "tv", Title: "你好，星期六", Seasons: []TMDBSeasonSummary{{
				Number: 3, AirDateYear: 2024, EpisodeCount: 52,
				Episodes: []TMDBEpisodeSummary{{Number: 32, Name: "20240810期", AirDate: "2024-08-10"}},
			}}},
			WantTitle: "你好，星期六", WantAction: "main", WantSeason: 3, WantEpisode: 32,
			WantFile: "你好，星期六 - S03E32.mkv",
		},
		{
			ID: "V07", Category: "国产综艺",
			InputPath: "歌手2024.第2期.个人竖屏直拍.1080p.mp4",
			Match:     &TMDBMatch{ID: 107, Type: "tv", Title: "歌手2024", Seasons: []TMDBSeasonSummary{{Number: 1, AirDateYear: 2024, EpisodeCount: 12}}},
			WantTitle: "歌手", WantAction: "extras", WantSeason: 1, WantEpisode: 2,
			WantFile: "歌手2024 - S01E02 - 直拍.mp4",
		},
		{
			ID: "V08", Category: "国产综艺",
			InputPath: "全员加速中.2024.E09.2160p.MGTV.WEB-DL.H265.mkv",
			Match: &TMDBMatch{ID: 108, Type: "tv", Title: "全员加速中", Seasons: []TMDBSeasonSummary{
				{Number: 3, AirDateYear: 2023, EpisodeCount: 12},
				{Number: 4, AirDateYear: 2024, EpisodeCount: 12},
			}},
			WantTitle: "全员加速中", WantAction: "main", WantSeason: 4, WantEpisode: 9,
			WantFile: "全员加速中 - S04E09.mkv",
		},
		{
			ID: "V09", Category: "国产综艺",
			InputPath: "密室大逃脱 第六季 第3期下+加更+大神版复盘 4K.mkv",
			Match:     &TMDBMatch{ID: 109, Type: "tv", Title: "密室大逃脱", Seasons: []TMDBSeasonSummary{{Number: 6, EpisodeCount: 12}}},
			WantTitle: "密室大逃脱", WantAction: "extras", WantSeason: 6, WantEpisode: 3,
			WantFile: "密室大逃脱 - S06E03 - 加更 - part3.mkv",
		},
		{
			ID: "V10", Category: "国产综艺",
			InputPath: "种地吧.第二季.第12期.下期预告片.1080p.mp4",
			Match:     &TMDBMatch{ID: 110, Type: "tv", Title: "种地吧", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 50}}},
			WantTitle: "种地吧", WantAction: "skip",
		},

		// ===== 2. 日韩综艺 (8) =====
		{
			ID: "JK01", Category: "日韩综艺",
			InputPath: "[幻想乐园字幕组] 我独自生活 E562 240913 1080p.mkv",
			Match:     &TMDBMatch{ID: 201, Type: "tv", Title: "我独自生活", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 600}}},
			WantTitle: "我独自生活", WantAction: "main", WantSeason: 1, WantEpisode: 562,
			WantFile: "我独自生活 - S01E562.mkv",
		},
		{
			ID: "JK02", Category: "日韩综艺",
			InputPath: "Running.Man.E720.240908.1080p.WEB-DL.H264.AAC-FRDS.mkv",
			Match:     &TMDBMatch{ID: 202, Type: "tv", Title: "Running Man", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 750}}},
			WantTitle: "Running Man", WantAction: "main", WantSeason: 1, WantEpisode: 720,
			WantFile: "Running Man - S01E720.mkv",
		},
		{
			ID: "JK03", Category: "日韩综艺",
			InputPath: "Wednesday.Downtown.2024.10.23.SP.1080p.TVer.WEB-DL.mkv",
			Match: &TMDBMatch{ID: 203, Type: "tv", Title: "水曜日的Downtown", Seasons: []TMDBSeasonSummary{{
				Number: 1, EpisodeCount: 400,
				Episodes: []TMDBEpisodeSummary{{Number: 396, Name: "2時間SP", AirDate: "2024-10-23"}},
			}}},
			WantTitle: "Wednesday Downtown", WantAction: "main", WantSeason: 1, WantEpisode: 396,
			WantFile: "水曜日的Downtown - S01E396.mkv",
		},
		{
			ID: "JK04", Category: "日韩综艺",
			InputPath: "Ame-talk.2024.11.07.1080p.HDTV.x264.AAC-JP.mkv",
			Match: &TMDBMatch{ID: 204, Type: "tv", Title: "雨后脱口秀", Seasons: []TMDBSeasonSummary{{
				Number: 1, EpisodeCount: 800,
				Episodes: []TMDBEpisodeSummary{{Number: 712, Name: "漫才大好き芸人", AirDate: "2024-11-07"}},
			}}},
			WantTitle: "Ame talk", WantAction: "main", WantSeason: 1, WantEpisode: 712,
			WantFile: "雨后脱口秀 - S01E712.mkv",
		},
		{
			ID: "JK05", Category: "日韩综艺",
			InputPath: "[TSKS][换乘恋爱3][E15(240315)][KO_CN].mkv",
			Match:     &TMDBMatch{ID: 205, Type: "tv", Title: "换乘恋爱", Seasons: []TMDBSeasonSummary{{Number: 3, EpisodeCount: 20}}},
			WantTitle: "换乘恋爱", WantAction: "main", WantSeason: 3, WantEpisode: 15,
			WantFile: "换乘恋爱 - S03E15.mkv",
		},
		{
			ID: "JK06", Category: "日韩综艺",
			InputPath: "地球娱乐室.S02E05.未播片段.1080p.TVING.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 206, Type: "tv", Title: "Biong Biong 地球娱乐室", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 12}}},
			WantTitle: "地球娱乐室", WantAction: "extras", WantSeason: 2, WantEpisode: 5,
			WantFile: "Biong Biong 地球娱乐室 - S02E05 - 未播.mkv",
		},
		{
			ID: "JK07", Category: "日韩综艺",
			InputPath: "Knowing.Bros.240831.E448.1080p-NEXT.mp4",
			Match:     &TMDBMatch{ID: 207, Type: "tv", Title: "认识的哥哥", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 500}}},
			WantTitle: "Knowing Bros", WantAction: "main", WantSeason: 1, WantEpisode: 448,
			WantFile: "认识的哥哥 - S01E448.mp4",
		},
		{
			ID: "JK08", Category: "日韩综艺",
			InputPath: "月曜夜未央.2024-09-02.1080p.HDTV.mkv",
			Match: &TMDBMatch{ID: 208, Type: "tv", Title: "月曜夜未央", Seasons: []TMDBSeasonSummary{{
				Number: 1, EpisodeCount: 600,
				Episodes: []TMDBEpisodeSummary{{Number: 541, Name: "20240902", AirDate: "2024-09-02"}},
			}}},
			WantTitle: "月曜夜未央", WantAction: "main", WantSeason: 1, WantEpisode: 541,
			WantFile: "月曜夜未央 - S01E541.mkv",
		},

		// ===== 3. 国产剧 (8) =====
		{
			ID: "CD01", Category: "国产剧",
			InputPath: "庆余年.Joy.of.Life.S02E01.2024.2160p.WEB-DL.H265.DDP5.1-HHWEB.mkv",
			Match:     &TMDBMatch{ID: 301, Type: "tv", Title: "庆余年", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 36}}},
			WantTitle: "庆余年", WantAction: "main", WantSeason: 2, WantEpisode: 1,
			WantFile: "庆余年 - S02E01.mkv",
		},
		{
			ID: "CD02", Category: "国产剧",
			InputPath: "庆余年2.EP18.4K臻彩MAX.H265.mp4",
			Match: &TMDBMatch{ID: 301, Type: "tv", Title: "庆余年", Seasons: []TMDBSeasonSummary{
				{Number: 1, EpisodeCount: 46},
				{Number: 2, EpisodeCount: 36},
			}},
			WantTitle: "庆余年", WantAction: "main", WantSeason: 2, WantEpisode: 18,
			WantFile: "庆余年 - S02E18.mp4",
		},
		{
			ID: "CD03", Category: "国产剧",
			InputPath:  "漫长的季节/Season 1/01.mp4",
			Match:      &TMDBMatch{ID: 303, Type: "tv", Title: "漫长的季节", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 12}}},
			WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "漫长的季节 - S01E01.mp4",
		},
		{
			ID: "CD04", Category: "国产剧",
			InputPath: "三体.[第07集].4K.HDR.H265.mkv",
			Match:     &TMDBMatch{ID: 304, Type: "tv", Title: "三体", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 30}}},
			WantTitle: "三体", WantAction: "main", WantSeason: 1, WantEpisode: 7,
			WantFile: "三体 - S01E07.mkv",
		},
		{
			ID: "CD05", Category: "国产剧",
			InputPath: "狂飙.The.Knockout.2023.E26.2160p.60fps.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 305, Type: "tv", Title: "狂飙", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 39}}},
			WantTitle: "狂飙", WantAction: "main", WantSeason: 1, WantEpisode: 26,
			WantFile: "狂飙 - S01E26.mkv",
		},
		{
			ID: "CD06", Category: "国产剧",
			InputPath: "繁花.Blossoms.Shanghai.2023.S01E12.沪语版.2160p.WEB-DL.mkv",
			Match:     &TMDBMatch{ID: 306, Type: "tv", Title: "繁花", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 30}}},
			WantTitle: "繁花", WantAction: "main", WantSeason: 1, WantEpisode: 12,
			WantFile: "繁花 - S01E12.mkv",
		},
		{
			ID: "CD07", Category: "国产剧",
			InputPath: "唐朝诡事录之西行.第2季.第08集.4K.HDR.mkv",
			Match:     &TMDBMatch{ID: 307, Type: "tv", Title: "唐朝诡事录", Seasons: []TMDBSeasonSummary{{Number: 2, EpisodeCount: 40}}},
			WantTitle: "唐朝诡事录", WantAction: "main", WantSeason: 2, WantEpisode: 8,
			WantFile: "唐朝诡事录 - S02E08.mkv",
		},
		{
			ID: "CD08", Category: "国产剧",
			InputPath: "白夜追凶/Season 2/白夜破晓.E09.1080p.mp4",
			Match:     &TMDBMatch{ID: 308, Type: "tv", Title: "白夜追凶", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 32}, {Number: 2, EpisodeCount: 29}}},
			WantTitle: "白夜破晓", WantAction: "main", WantSeason: 2, WantEpisode: 9,
			WantFile: "白夜追凶 - S02E09.mp4",
		},

		// ===== 4. 动漫番剧 (10) =====
		{
			ID: "AN01", Category: "动漫番剧",
			InputPath: "[ANi] 葬送的芙莉莲 - 01 [1080P][Baha][WEB-DL][AAC AVC][CHT].mp4",
			Match:     &TMDBMatch{ID: 401, Type: "tv", Title: "葬送的芙莉莲", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 28}}},
			WantTitle: "葬送的芙莉莲", WantAction: "main", WantSeason: 1, WantEpisode: 1,
			WantFile: "葬送的芙莉莲 - S01E01.mp4",
		},
		{
			ID: "AN02", Category: "动漫番剧",
			InputPath: "[LoliHouse] 迷宫饭 / Dungeon Meshi - 14v2 [WebRip 1080p HEVC-10bit AAC].mkv",
			Match:     &TMDBMatch{ID: 402, Type: "tv", Title: "迷宫饭", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 24}}},
			WantTitle: "迷宫饭", WantAction: "main", WantSeason: 1, WantEpisode: 14,
			WantFile: "迷宫饭 - S01E14.mkv",
		},
		{
			ID: "AN03", Category: "动漫番剧",
			InputPath: "[SweetSub][孤独摇滚！][Bocchi the Rock!][08][WebRip][1080P][AVC 8bit].mkv",
			Match:     &TMDBMatch{ID: 403, Type: "tv", Title: "孤独摇滚！", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 12}}},
			WantTitle: "孤独摇滚", WantAction: "main", WantSeason: 1, WantEpisode: 8,
			WantFile: "孤独摇滚！ - S01E08.mkv",
		},
		{
			ID: "AN04", Category: "动漫番剧",
			InputPath: "[桜都字幕组] 咒术回战 / Jujutsu Kaisen - 25 [1080p][简体内嵌].mp4",
			Match: &TMDBMatch{ID: 404, Type: "tv", Title: "咒术回战", Seasons: []TMDBSeasonSummary{
				{Number: 1, EpisodeCount: 24},
				{Number: 2, EpisodeCount: 23},
			}},
			WantTitle: "咒术回战", WantAction: "main", WantSeason: 2, WantEpisode: 1,
			WantFile: "咒术回战 - S02E01.mp4",
		},
		{
			ID: "AN05", Category: "动漫番剧",
			InputPath: "[VCB-Studio] Violet Evergarden [NCOP][Ma10p_1080p][x265_flac].mkv",
			Match:     &TMDBMatch{ID: 405, Type: "tv", Title: "紫罗兰永恒花园", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "Violet Evergarden", WantAction: "skip",
		},
		{
			ID: "AN06", Category: "动漫番剧",
			InputPath: "[VCB-Studio] Violet Evergarden [Menu01][Ma10p_1080p][x265_flac].mkv",
			Match:     &TMDBMatch{ID: 405, Type: "tv", Title: "紫罗兰永恒花园", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 13}}},
			WantTitle: "Violet Evergarden", WantAction: "skip",
		},
		{
			ID: "AN07", Category: "动漫番剧",
			InputPath: "[Nekomoe kissaten] Spy x Family S02 - 07 [1080p][JPSC].mp4",
			Match:     &TMDBMatch{ID: 407, Type: "tv", Title: "间谍过家家", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 25}, {Number: 2, EpisodeCount: 12}}},
			WantTitle: "Spy x Family", WantAction: "main", WantSeason: 2, WantEpisode: 7,
			WantFile: "间谍过家家 - S02E07.mp4",
		},
		{
			ID: "AN08", Category: "动漫番剧",
			InputPath: "[DMG&LoliHouse] 86 - Eighty Six - 12 [WebRip 1080p HEVC-10bit AAC].mkv",
			Match:     &TMDBMatch{ID: 408, Type: "tv", Title: "86 -不存在的战区-", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 23}}},
			WantTitle: "86", WantAction: "main", WantSeason: 1, WantEpisode: 12,
			WantFile: "86 -不存在的战区- - S01E12.mkv",
		},
		{
			ID: "AN09", Category: "动漫番剧",
			InputPath: "[Moozzi2] Shingeki no Kyojin 2nd Season - 05 (BD 1920x1080 x264 FLAC).mkv",
			Match:     &TMDBMatch{ID: 409, Type: "tv", Title: "进击的巨人", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 25}, {Number: 2, EpisodeCount: 12}}},
			WantTitle: "Shingeki no Kyojin", WantAction: "main", WantSeason: 2, WantEpisode: 5,
			WantFile: "进击的巨人 - S02E05.mkv",
		},
		{
			ID: "AN10", Category: "动漫番剧",
			InputPath: "[VCB-Studio] Steins;Gate [OVA][Ma10p_1080p][x265_flac].mkv",
			Match:     &TMDBMatch{ID: 410, Type: "tv", Title: "命运石之门", Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 24}}},
			WantTitle: "Steins", WantAction: "extras", WantSeason: 0, WantEpisode: 0,
			WantFile: "命运石之门 - OVA.mkv",
		},

		// ===== 5. 欧美剧 (8) =====
		{
			ID: "US01", Category: "欧美剧",
			InputPath: "Breaking.Bad.S05E14.Ozymandias.2160p.NF.WEB-DL.DDP5.1.H.265-NTb.mkv",
			Match:     &TMDBMatch{ID: 501, Type: "tv", Title: "绝命毒师", Seasons: []TMDBSeasonSummary{{Number: 5, EpisodeCount: 16}}},
			WantTitle: "Breaking Bad", WantAction: "main", WantSeason: 5, WantEpisode: 14,
			WantFile: "绝命毒师 - S05E14.mkv",
		},
		{
			ID: "US02", Category: "欧美剧",
			InputPath: "Doctor.Who.2005.S04E10.Midnight.1080p.BluRay.x264-SHORTBREHD.mkv",
			Match:     &TMDBMatch{ID: 502, Type: "tv", Title: "神秘博士", Year: 2005, Seasons: []TMDBSeasonSummary{{Number: 4, EpisodeCount: 13}}},
			WantTitle: "Doctor Who", WantAction: "main", WantSeason: 4, WantEpisode: 10,
			WantFile: "神秘博士 - S04E10.mkv",
		},
		{
			ID: "US03", Category: "欧美剧",
			InputPath: "The.100.S07E16.1080p.WEB.H264-CAKES.mkv",
			Match:     &TMDBMatch{ID: 503, Type: "tv", Title: "地球百子", Seasons: []TMDBSeasonSummary{{Number: 7, EpisodeCount: 16}}},
			WantTitle: "The 100", WantAction: "main", WantSeason: 7, WantEpisode: 16,
			WantFile: "地球百子 - S07E16.mkv",
		},
		{
			ID: "US04", Category: "欧美剧",
			InputPath: "9-1-1.S07E01.Abandon.Ships.1080p.HULU.WEB-DL.DDP5.1.H.264-NTb.mkv",
			Match:     &TMDBMatch{ID: 504, Type: "tv", Title: "紧急呼救", Seasons: []TMDBSeasonSummary{{Number: 7, EpisodeCount: 10}}},
			WantTitle: "9-1-1", WantAction: "main", WantSeason: 7, WantEpisode: 1,
			WantFile: "紧急呼救 - S07E01.mkv",
		},
		{
			ID: "US05", Category: "欧美剧",
			InputPath: "Sherlock.3x02.The.Sign.of.Three.1080p.BluRay.x264.mkv",
			Match:     &TMDBMatch{ID: 505, Type: "tv", Title: "神探夏洛克", Seasons: []TMDBSeasonSummary{{Number: 3, EpisodeCount: 3}}},
			WantTitle: "Sherlock", WantAction: "main", WantSeason: 3, WantEpisode: 2,
			WantFile: "神探夏洛克 - S03E02.mkv",
		},
		{
			ID: "US06", Category: "欧美剧",
			InputPath: "The.Office.US.S04E01E02.Fun.Run.1080p.BluRay.REMUX.mkv",
			Match:     &TMDBMatch{ID: 506, Type: "tv", Title: "办公室", Seasons: []TMDBSeasonSummary{{Number: 4, EpisodeCount: 19}}},
			WantTitle: "The Office", WantAction: "main", WantSeason: 4, WantEpisode: 1,
			WantFile: "办公室 - S04E01-E02.mkv",
		},
		{
			ID: "US07", Category: "欧美剧",
			InputPath: "Game.of.Thrones.S00E01.Inside.Game.of.Thrones.1080p.BluRay.mkv",
			Match:     &TMDBMatch{ID: 507, Type: "tv", Title: "权力的游戏", Seasons: []TMDBSeasonSummary{{Number: 0, EpisodeCount: 10, Episodes: []TMDBEpisodeSummary{{Number: 1, Name: "Inside"}}}}},
			WantTitle: "Game of Thrones", WantAction: "main", WantSeason: 0, WantEpisode: 1,
			WantFile: "权力的游戏 - S00E01.mkv",
		},
		{
			ID: "US08", Category: "欧美剧",
			InputPath: "1899.S01E08.The.Key.2160p.NF.WEB-DL.DV.HDR.H.265.mkv",
			Match:     &TMDBMatch{ID: 508, Type: "tv", Title: "1899", Year: 2022, Seasons: []TMDBSeasonSummary{{Number: 1, EpisodeCount: 8}}},
			WantTitle: "1899", WantAction: "main", WantSeason: 1, WantEpisode: 8,
			WantFile: "1899 - S01E08.mkv",
		},

		// ===== 6. 电影 (6) =====
		{
			ID: "MV01", Category: "电影",
			InputPath: "2001.A.Space.Odyssey.1968.2160p.UHD.BluRay.REMUX.HEVC.DTS-HD.MA.5.1-FGT.mkv",
			Match:     &TMDBMatch{ID: 601, Type: "movie", Title: "2001太空漫游", Year: 1968},
			WantTitle: "2001 A Space Odyssey", WantAction: "main",
			WantFile: "2001太空漫游 (1968).mkv",
		},
		{
			ID: "MV02", Category: "电影",
			InputPath: "Blade.Runner.2049.2017.2160p.UHD.BluRay.x265.10bit.HDR.TrueHD.7.1.Atmos.mkv",
			Match:     &TMDBMatch{ID: 602, Type: "movie", Title: "银翼杀手2049", Year: 2017},
			WantTitle: "Blade Runner 2049", WantAction: "main",
			WantFile: "银翼杀手2049 (2017).mkv",
		},
		{
			ID: "MV03", Category: "电影",
			InputPath: "1917.2019.2160p.BluRay.REMUX.HEVC.TrueHD.7.1.Atmos.mkv",
			Match:     &TMDBMatch{ID: 603, Type: "movie", Title: "1917", Year: 2019},
			WantTitle: "1917", WantAction: "main",
			WantFile: "1917 (2019).mkv",
		},
		{
			ID: "MV04", Category: "电影",
			InputPath: "Dune.Part.Two.2024.2160p.MA.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265.mkv",
			Match:     &TMDBMatch{ID: 604, Type: "movie", Title: "沙丘2", Year: 2024},
			WantTitle: "Dune", WantAction: "main",
			WantFile: "沙丘2 (2024).mkv",
		},
		{
			ID: "MV05", Category: "电影",
			InputPath: "The.Lord.of.the.Rings.The.Return.of.the.King.2003.Extended.Part1.2160p.BluRay.mkv",
			Match:     &TMDBMatch{ID: 605, Type: "movie", Title: "指环王3：王者无敌", Year: 2003},
			WantTitle: "The Lord of the Rings", WantAction: "main",
			WantFile: "指环王3：王者无敌 (2003) - Part1.mkv",
		},
		{
			ID: "MV06", Category: "电影",
			InputPath: "Oppenheimer.2023.2160p.UHD.BluRay.Sample.mkv",
			Match:     &TMDBMatch{ID: 606, Type: "movie", Title: "奥本海默", Year: 2023},
			WantTitle: "Oppenheimer", WantAction: "skip",
		},
	}

	for _, tc := range cases {
		t.Run(tc.ID, func(t *testing.T) {
			cleanInput := strings.ReplaceAll(tc.InputPath, " / ", " ")
			base := filepath.Base(cleanInput)
			ext := filepath.Ext(base)
			p := ParseMediaName(tc.InputPath)
			if tc.Match.Type == "tv" {
				p = ApplyTVPathContext(p, tc.InputPath)
				p = NormalizeEpisodeSequenceForMatch([]ParsedName{p}, tc.Match)[0]
			}

			var gotAction, gotFile string
			if isHardSampleOrTrailer(base) {
				gotAction = "skip"
			} else if tc.Match.Type == "movie" {
				if ShouldSkipEpisode(p) {
					gotAction = "skip"
				} else {
					gotAction = "main"
					gotFile = FormatMovieFileNameWithFields(tc.Match, p, ext, nil)
				}
			} else {
				if ShouldArchiveToExtras(p, base) {
					gotAction = "extras"
					gotFile = FormatExtraFileNameWithFields(tc.Match, p, ext, nil)
				} else if ShouldSkipEpisode(p) || p.Episode <= 0 {
					gotAction = "skip"
				} else {
					gotAction = "main"
					gotFile = FormatEpisodeFileNameWithFields(tc.Match, p, ext, nil)
				}
			}

			if tc.WantTitle != "" && !strings.Contains(strings.ToLower(p.Title), strings.ToLower(tc.WantTitle)) {
				t.Errorf("title = %q, want substring %q", p.Title, tc.WantTitle)
			}
			if gotAction != tc.WantAction {
				t.Errorf("action = %q, want %q (parsed=%+v)", gotAction, tc.WantAction, p)
			}
			if tc.Match.Type == "tv" && tc.WantAction != "skip" {
				if p.Season != tc.WantSeason || p.Episode != tc.WantEpisode {
					t.Errorf("coord = S%02dE%02d, want S%02dE%02d", p.Season, p.Episode, tc.WantSeason, tc.WantEpisode)
				}
			}
			if gotFile != tc.WantFile {
				t.Errorf("file = %q, want %q", gotFile, tc.WantFile)
			}
		})
	}
}

func TestBuildDownloadEpisodePlanDirectorySeasonAndBareNumeric(t *testing.T) {
	res, err := BuildDownloadEpisodePlan(EpisodePlanBuildInput{
		PlanKey:    "test:dir-season-bare-numeric",
		MediaType:  "tv",
		MediaTitle: "白夜追凶",
		SeasonEpisodes: map[int]int{
			1: 32,
			2: 29,
		},
		Files: []EpisodePlanFileInput{
			{Index: 0, Path: "白夜追凶/Season 2/白夜破晓.E09.1080p.mp4", Size: 1 << 30},
			{Index: 1, Path: "漫长的季节/Season 1/01.mp4", Size: 1 << 30},
			{Index: 2, Path: "漫长的季节/Season 1/The.Menu.2022.1080p.mkv", Size: 1 << 30},
		},
	})
	if err != nil {
		t.Fatalf("BuildDownloadEpisodePlan error: %v", err)
	}
	if len(res.Items) != 3 {
		t.Fatalf("items len = %d, want 3", len(res.Items))
	}
	if res.Items[0].CanonicalSeason != 2 || res.Items[0].CanonicalEpisode != 9 || !res.Items[0].Selected {
		t.Fatalf("Season 2/E09 item mismatch: %+v", res.Items[0])
	}
	if res.Items[1].CanonicalSeason != 1 || res.Items[1].CanonicalEpisode != 1 || !res.Items[1].Selected {
		t.Fatalf("Season 1/01.mp4 item mismatch: %+v", res.Items[1])
	}
	// Ensure movie title "The Menu" is NOT misclassified as a BD Menu sample skip
	if isHardSampleOrTrailer("The.Menu.2022.2160p.BluRay.mkv") {
		t.Fatalf("The.Menu.2022 should not be skipped as BD menu sample")
	}
}
