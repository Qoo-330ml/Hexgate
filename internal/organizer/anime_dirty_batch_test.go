package organizer

import (
	"path/filepath"
	"testing"
)

func TestAnimeDirtyBatchRecognition(t *testing.T) {
	tests := []struct {
		filename string
		title    string
		year     int
		season   int
		episode  int
	}{
		{`[动漫] 进击的巨人.Attack.on.Titan.S03E01.2018.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-动漫组.mkv`, "进击的巨人", 2018, 3, 1},
		{`[新番] 咒术回战.Jujutsu.Kaisen.S01E01.2020.1080p.WEB-DL.H264.AAC-字幕组V2.mp4`, "咒术回战", 2020, 1, 1},
		{`===热血推荐=== 海贼王.One.Piece.第1000集.2021.1080p.枫雪字幕组.中日双字.avi`, "海贼王", 2021, 1, 1000},
		{`【经典】 钢炼.Fullmetal.Alchemist.Brotherhood.S01E01.2009.1080p.BluRay.x264.FLAC-哲学组.mkv`, "钢炼", 2009, 1, 1},
		{`!!!神作!!! 命运石之门.Steins.Gate.S01E01.2011.1080p.BDRip.x264.10bit.FLAC-漫游字幕组.mkv`, "命运石之门", 2011, 1, 1},
		{`《鬼灭之刃》Demon.Slayer.S01E01.2019.JAPANESE.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos-4K动漫组.mkv`, "鬼灭之刃", 2019, 1, 1},
		{`[04v2] 紫罗兰永恒花园.Violet.Evergarden.S01E01.2018.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-京阿尼组.mkv`, "紫罗兰永恒花园", 2018, 1, 1},
		{`[下不动删] 你的名字.Kimi.no.na.wa.2016.JAPANESE.2160p.UHD.BluRay.HEVC.DTS-HD.MA.5.1-4K组.mkv`, "你的名字", 2016, 0, 0},
		{`【剧场版】千与千寻.Spirited.Away.2001.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-宫崎骏组.mkv`, "千与千寻", 2001, 0, 0},
		{`！！！催泪弹！！！ 未闻名字.Anohana.S01E01.2011.1080p.BluRay.x264.FLAC-动漫国字幕组.mkv`, "未闻名字", 2011, 1, 1},
		{`=V= 一拳超人.OnePunch.Man.S01E01.2015.1080p.BluRay.x264.DTS-HD.MA.5.1-英雄组.mp4`, "一拳超人", 2015, 1, 1},
		{`[1080p] 东京喰种.Tokyo.Ghoul.S01E01.2014.JAPANESE.1080p.BluRay.x264.FLAC-喰种组.mkv`, "东京喰种", 2014, 1, 1},
		{`【4K】 天气之子.Weathering.with.You.2019.JAPANESE.2160p.UHD.BluRay.HEVC.DTS-HD.MA.5.1-新海诚组.mkv`, "天气之子", 2019, 0, 0},
		{`!!!神作!!! 反叛的鲁路修.Code.Geass.S01E01.2006.1080p.BluRay.x264.DTS-HD.MA.5.1-鲁路修组.mkv`, "反叛的鲁路修", 2006, 1, 1},
		{`[BDMV] EVA新世纪福音战士.Neon.Genesis.Evangelist.S01E01.1995.JAPANESE.1080p.BluRay.x264.FLAC-白学组.mkv`, "EVA新世纪福音战士", 1995, 1, 1},
		{`《龙猫》My.Neighbor.Totoro.1988.JAPANESE.1080p.BluRay.x264.TrueHD.5.1-吉卜力组.mp4`, "龙猫", 1988, 0, 0},
		{`[第1集] 间谍过家家.Spy.x.Family.S01E01.2022.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "间谍过家家", 2022, 1, 1},
		{`[第2集] 间谍过家家.Spy.x.Family.S01E02.2022.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "间谍过家家", 2022, 1, 2},
		{`[第3集] 间谍过家家.Spy.x.Family.S01E03.2022.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "间谍过家家", 2022, 1, 3},
		{`[第4集] 间谍过家家.Spy.x.Family.S01E04.2022.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "间谍过家家", 2022, 1, 4},
		{`!!!燃爆!!! 我的英雄学院.My.Hero.Academia.S01E01.2016.1080p.BluRay.x264.DTS-HD.MA.5.1-英雄组.mkv`, "我的英雄学院", 2016, 1, 1},
		{`!!!燃爆!!! 我的英雄学院.My.Hero.Academia.S01E02.2016.1080p.BluRay.x264.DTS-HD.MA.5.1-英雄组.mkv`, "我的英雄学院", 2016, 1, 2},
		{`!!!燃爆!!! 我的英雄学院.My.Hero.Academia.S01E03.2016.1080p.BluRay.x264.DTS-HD.MA.5.1-英雄组.mkv`, "我的英雄学院", 2016, 1, 3},
		{`!!!燃爆!!! 我的英雄学院.My.Hero.Academia.S01E04.2016.1080p.BluRay.x264.DTS-HD.MA.5.1-英雄组.mkv`, "我的英雄学院", 2016, 1, 4},
		{`【治愈】夏目友人帐.Natsumes.Book.of.Friends.S01E01.2008.1080p.BluRay.x264.AAC-猫咪老师组.mkv`, "夏目友人帐", 2008, 1, 1},
		{`【治愈】夏目友人帐.Natsumes.Book.of.Friends.S01E02.2008.1080p.BluRay.x264.AAC-猫咪老师组.mkv`, "夏目友人帐", 2008, 1, 2},
		{`【治愈】夏目友人帐.Natsumes.Book.of.Friends.S01E03.2008.1080p.BluRay.x264.AAC-猫咪老师组.mkv`, "夏目友人帐", 2008, 1, 3},
		{`【治愈】夏目友人帐.Natsumes.Book.of.Friends.S01E04.2008.1080p.BluRay.x264.AAC-猫咪老师组.mkv`, "夏目友人帐", 2008, 1, 4},
		{`[热血] 黑色五叶草.Black.Clover.S01E01.2017.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "黑色五叶草", 2017, 1, 1},
		{`[热血] 黑色五叶草.Black.Clover.S01E02.2017.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "黑色五叶草", 2017, 1, 2},
		{`[热血] 黑色五叶草.Black.Clover.S01E03.2017.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "黑色五叶草", 2017, 1, 3},
		{`[热血] 黑色五叶草.Black.Clover.S01E04.2017.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "黑色五叶草", 2017, 1, 4},
		{`===== 刀剑神域.Sword.Art.Online.S01E01.2012.1080p.BluRay.x264.FLAC-桐人组.mkv`, "刀剑神域", 2012, 1, 1},
		{`===== 刀剑神域.Sword.Art.Online.S01E02.2012.1080p.BluRay.x264.FLAC-桐人组.mkv`, "刀剑神域", 2012, 1, 2},
		{`===== 刀剑神域.Sword.Art.Online.S01E03.2012.1080p.BluRay.x264.FLAC-桐人组.mkv`, "刀剑神域", 2012, 1, 3},
		{`===== 刀剑神域.Sword.Art.Online.S01E04.2012.1080p.BluRay.x264.FLAC-桐人组.mkv`, "刀剑神域", 2012, 1, 4},
		{`[4K] 普罗米亚.Promare.2019.JAPANESE.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos-扳机组.mkv`, "普罗米亚", 2019, 0, 0},
		{`===神作=== 星际牛仔.Cowboy.Bebop.S01E01.1998.JAPANESE.1080p.BluRay.x264.FLAC-经典组.mkv`, "星际牛仔", 1998, 1, 1},
		{`【催泪】CLANNAD.S01E01.2007.1080p.BluRay.x264.FLAC-京阿尼组.mkv`, "CLANNAD", 2007, 1, 1},
		{`【催泪】CLANNAD.S01E02.2007.1080p.BluRay.x264.FLAC-京阿尼组.mkv`, "CLANNAD", 2007, 1, 2},
		{`【催泪】CLANNAD.S01E03.2007.1080p.BluRay.x264.FLAC-京阿尼组.mkv`, "CLANNAD", 2007, 1, 3},
		{`【催泪】CLANNAD.S01E04.2007.1080p.BluRay.x264.FLAC-京阿尼组.mkv`, "CLANNAD", 2007, 1, 4},
		{`[OVA] 噬魂师.Soul.Eater.S01E01.2008.1080p.BluRay.x264.FLAC-骨头社.mkv`, "噬魂师", 2008, 1, 1},
		{`[OVA] 噬魂师.Soul.Eater.S01E02.2008.1080p.BluRay.x264.FLAC-骨头社.mkv`, "噬魂师", 2008, 1, 2},
		{`[OVA] 噬魂师.Soul.Eater.S01E03.2008.1080p.BluRay.x264.FLAC-骨头社.mkv`, "噬魂师", 2008, 1, 3},
		{`[OVA] 噬魂师.Soul.Eater.S01E04.2008.1080p.BluRay.x264.FLAC-骨头社.mkv`, "噬魂师", 2008, 1, 4},
		{`!!!搞笑!!! 辉夜大小姐想让我告白.S01E01.2019.1080p.WEB-DL.H264.AAC-动漫组.mp4`, "辉夜大小姐想让我告白", 2019, 1, 1},
		{`!!!搞笑!!! 辉夜大小姐想让我告白.S01E02.2019.1080p.WEB-DL.H264.AAC-动漫组.mp4`, "辉夜大小姐想让我告白", 2019, 1, 2},
		{`!!!搞笑!!! 辉夜大小姐想让我告白.S01E03.2019.1080p.WEB-DL.H264.AAC-动漫组.mp4`, "辉夜大小姐想让我告白", 2019, 1, 3},
		{`!!!搞笑!!! 辉夜大小姐想让我告白.S01E04.2019.1080p.WEB-DL.H264.AAC-动漫组.mp4`, "辉夜大小姐想让我告白", 2019, 1, 4},
		{`【剧场版】声之形.The.Shape.of.Voice.2016.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-京阿尼组.mkv`, "声之形", 2016, 0, 0},
		{`[2023新番] 葬送的芙莉莲.S01E01.2023.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "葬送的芙莉莲", 2023, 1, 1},
		{`[2023新番] 葬送的芙莉莲.S01E02.2023.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "葬送的芙莉莲", 2023, 1, 2},
		{`[2023新番] 葬送的芙莉莲.S01E03.2023.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "葬送的芙莉莲", 2023, 1, 3},
		{`[2023新番] 葬送的芙莉莲.S01E04.2023.1080p.WEB-DL.H264.AAC-动漫组.mkv`, "葬送的芙莉莲", 2023, 1, 4},
		{`=神作预定= 电锯人.Chainsaw.Man.S01E01.2022.2160p.CRUNCHYROLL.WEB-DL.DDP5.1.HDR10+.H265-4K动漫组.mkv`, "电锯人", 2022, 1, 1},
		{`=神作预定= 电锯人.Chainsaw.Man.S01E02.2022.2160p.CRUNCHYROLL.WEB-DL.DDP5.1.HDR10+.H265-4K动漫组.mkv`, "电锯人", 2022, 1, 2},
		{`=神作预定= 电锯人.Chainsaw.Man.S01E03.2022.2160p.CRUNCHYROLL.WEB-DL.DDP5.1.HDR10+.H265-4K动漫组.mkv`, "电锯人", 2022, 1, 3},
		{`=神作预定= 电锯人.Chainsaw.Man.S01E04.2022.2160p.CRUNCHYROLL.WEB-DL.DDP5.1.HDR10+.H265-4K动漫组.mkv`, "电锯人", 2022, 1, 4},
		{`[网飞] 赛博朋克：边缘行者.Cyberpunk.Edgerunners.S01E01.2022.2160p.NF.WEB-DL.DDP5.1.HDR10+.H265-4K组.mkv`, "赛博朋克：边缘行者", 2022, 1, 1},
		{`[网飞] 赛博朋克：边缘行者.Cyberpunk.Edgerunners.S01E02.2022.2160p.NF.WEB-DL.DDP5.1.HDR10+.H265-4K组.mkv`, "赛博朋克：边缘行者", 2022, 1, 2},
		{`[网飞] 赛博朋克：边缘行者.Cyberpunk.Edgerunners.S01E03.2022.2160p.NF.WEB-DL.DDP5.1.HDR10+.H265-4K组.mkv`, "赛博朋克：边缘行者", 2022, 1, 3},
		{`[网飞] 赛博朋克：边缘行者.Cyberpunk.Edgerunners.S01E04.2022.2160p.NF.WEB-DL.DDP5.1.HDR10+.H265-4K组.mkv`, "赛博朋克：边缘行者", 2022, 1, 4},
	}

	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			got := ParseMediaName(tt.filename)
			if got.Title != tt.title || got.Year != tt.year || got.Season != tt.season || got.Episode != tt.episode {
				t.Fatalf("parsed title=%q year=%d season=%d episode=%d, want title=%q year=%d season=%d episode=%d",
					got.Title, got.Year, got.Season, got.Episode, tt.title, tt.year, tt.season, tt.episode)
			}
			match := &TMDBMatch{Title: tt.title, Year: tt.year}
			if tt.season > 0 || tt.episode > 0 {
				_ = FormatEpisodeFileName(match, got, filepath.Ext(tt.filename))
			} else {
				_ = FormatMovieFileName(match, got, filepath.Ext(tt.filename))
			}
		})
	}
}
