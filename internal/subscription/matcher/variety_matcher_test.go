package matcher

import (
	"strings"
	"testing"
)

func TestVarietyMatcherRejectsStandaloneExtrasAndKeepsSeasonPack(t *testing.T) {
	media := MediaIdentity{
		Kind:   "tv",
		TMDBID: 90001,
		Title:  "大侦探",
		Aliases: []string{
			"Who's the Murderer",
			"Whos the Murderer",
		},
	}

	extraCases := []CandidateInput{
		{
			Title:    "Whos.the.Murderer.S09E03.Plus.2024.2160p.WEB-DL.H265.AAC-HHWEB",
			Subtitle: "大侦探 第九季 第3期加更版",
			Category: "tv",
		},
		{
			Title:    "大侦探.S09E03.纯享版.2024.2160p.WEB-DL.H265.AAC-ADWeb",
			Subtitle: "大侦探9 舞台纯享",
			Category: "tv",
		},
		{
			Title:    "Whos.the.Murderer.S09E03.2024.2160p.WEB-DL.H265.AAC-HHWEB",
			Subtitle: "大侦探 第9季 第3期 会员Plus版",
			Category: "tv",
		},
	}
	for _, cand := range extraCases {
		parsed := ParseCandidate(cand)
		if !parsed.IsVarietyExtra {
			t.Fatalf("expected IsVarietyExtra=true for %q / %q", cand.Title, cand.Subtitle)
		}
		res := MatchIdentity(media, cand, parsed)
		if res.Matched || !strings.HasPrefix(res.RejectReason, "variety_extra_variant:") {
			t.Fatalf("expected standalone extra rejected, got %+v for %q", res, cand.Title)
		}
	}

	// 整季合集包（即使副标题带“含加更”）不应被拦截
	packCand := CandidateInput{
		Title:    "Whos.the.Murderer.S09.Complete.2024.2160p.WEB-DL.H265.AAC-HHWEB",
		Subtitle: "大侦探 第9季 全12期 含加更版",
		Category: "tv",
	}
	packParsed := ParseCandidate(packCand)
	if !packParsed.IsSeasonPack || packParsed.IsVarietyExtra {
		t.Fatalf("season pack with bonus must not be flagged as standalone extra: %+v", packParsed)
	}
	packMatch := MatchIdentity(media, packCand, packParsed)
	if !packMatch.Matched {
		t.Fatalf("expected season pack to match, got %+v", packMatch)
	}
}

func TestVarietyMatcherSingleEpisodeSubPartNotRange(t *testing.T) {
	cand := CandidateInput{
		Title:    "Whos.the.Murderer.S09E01-2.2024.2160p.WEB-DL.H265.AAC-HHWEB",
		Subtitle: "大侦探 第9季 第1期下",
		Category: "tv",
	}
	parsed := ParseCandidate(cand)
	if parsed.Season != 9 {
		t.Fatalf("Season = %d, want 9", parsed.Season)
	}
	if parsed.IsSeasonPack || len(parsed.Episodes) != 1 || parsed.Episodes[0] != 1 {
		t.Fatalf("S09E01-2 must be single episode E01 (part 2), not E01-E02 range: %+v", parsed)
	}
	if parsed.EpisodePartNum != 2 {
		t.Fatalf("EpisodePartNum = %d, want 2", parsed.EpisodePartNum)
	}

	cand2 := CandidateInput{
		Title:    "再见爱人.第4季.第03期上.20241031.2160p.WEB-DL.H265.AAC-ADWeb",
		Category: "tv",
	}
	parsed2 := ParseCandidate(cand2)
	if parsed2.Season != 4 || len(parsed2.Episodes) != 1 || parsed2.Episodes[0] != 3 {
		t.Fatalf("再见爱人.第4季.第03期上 got season=%d episodes=%v", parsed2.Season, parsed2.Episodes)
	}
}

func TestVarietyMatcherRealPTDualTitleSamples(t *testing.T) {
	// 1. 主标题 Part2 + 副标题 第1期下 -> 正片匹配成功，且记录 PartNum=2
	c1 := CandidateInput{
		Title:    "Who.is.the.Murderer.S09E01.Part2.2160p.WEB-DL.H265.DDP-UBWEB",
		Subtitle: "大侦探 第九季 第1期下 | 芒果TV 4K 高码率",
		Category: "tv",
	}
	p1 := ParseCandidate(c1)
	if p1.IsVarietyExtra || p1.Season != 9 || len(p1.Episodes) != 1 || p1.Episodes[0] != 1 || p1.EpisodePartNum != 2 {
		t.Fatalf("sample 1 parse unexpected: %+v", p1)
	}
	m1 := MatchIdentity(MediaIdentity{Kind: "tv", Title: "大侦探", Aliases: []string{"Who is the Murderer"}, Year: 2016}, c1, p1)
	if !m1.Matched || m1.Season != 9 || len(m1.Episodes) != 1 || m1.Episodes[0] != 1 {
		t.Fatalf("sample 1 match unexpected: %+v", m1)
	}

	// 2. 主标题 S05E00.Pilot + 副标题含斜杠 "超前企划/先导片" -> 正确保留 "乘风2024" 标题段且不因 "/" 污染
	c2 := CandidateInput{
		Title:    "Sisters.Who.Make.Waves.S05E00.Pilot.1080p.MGTV.WEB-DL.H264.AAC-ADWeb",
		Subtitle: "乘风2024 第0期 超前企划/先导片 | 芒果TV 1080p",
		Category: "tv",
	}
	p2 := ParseCandidate(c2)
	if p2.Season != 5 || len(p2.Episodes) != 1 || p2.Episodes[0] != 0 {
		t.Fatalf("sample 2 parse unexpected: %+v", p2)
	}
	m2ChineseOnly := MatchIdentity(MediaIdentity{Kind: "tv", Title: "乘风2024", Year: 2024}, c2, p2)
	if !m2ChineseOnly.Matched {
		t.Fatalf("sample 2 should match Chinese title 乘风2024 via subtitle boundary: segs=%q res=%+v", p2.TitleSegments, m2ChineseOnly)
	}

	// 3. 主标题 Plus + 副标题 "会员加更版 | 含未播花絮" / "含花絮" -> 绝不可被 "含花絮" 洗白
	for _, sub := range []string{
		"花儿与少年·丝路季 第3期 会员加更版 | 含未播花絮",
		"花儿与少年·丝路季 第3期 会员加更版 | 含花絮",
	} {
		c3 := CandidateInput{
			Title:    "Divas.Hit.the.Road.S05E03.Plus.1080p.MGTV.WEB-DL.H264.AAC-HHWEB",
			Subtitle: sub,
			Category: "tv",
		}
		p3 := ParseCandidate(c3)
		if !p3.IsVarietyExtra {
			t.Fatalf("sample 3 (%q) must remain IsVarietyExtra=true, got %+v", sub, p3)
		}
		m3 := MatchIdentity(MediaIdentity{Kind: "tv", Title: "花儿与少年", Aliases: []string{"Divas Hit the Road"}}, c3, p3)
		if m3.Matched || !strings.HasPrefix(m3.RejectReason, "variety_extra_variant:") {
			t.Fatalf("sample 3 (%q) should be rejected as extra, got %+v", sub, m3)
		}
	}

	// 3b. 对照：若主标题不含 Plus，且副标题是正片 + "含未播花絮"，则应允许放行
	c3Main := CandidateInput{
		Title:    "Divas.Hit.the.Road.S05E03.1080p.MGTV.WEB-DL.H264.AAC-HHWEB",
		Subtitle: "花儿与少年·丝路季 第3期正片 | 含未播花絮",
		Category: "tv",
	}
	p3Main := ParseCandidate(c3Main)
	if p3Main.IsVarietyExtra {
		t.Fatalf("main episode with bonus note should NOT be rejected as standalone extra: %+v", p3Main)
	}

	// 4. Extra.Cut + "幕后花絮/纯享版" -> 拦截
	c4 := CandidateInput{
		Title:    "Keep.Running.S08E04.Extra.Cut.2160p.WEB-DL.H265.AAC-UBWEB",
		Subtitle: "奔跑吧 第八季 第4期 幕后花絮/纯享版 | 4K无台标",
		Category: "tv",
	}
	p4 := ParseCandidate(c4)
	if !p4.IsVarietyExtra {
		t.Fatalf("sample 4 expected IsVarietyExtra=true, got %+v", p4)
	}

	// 5. Uncut.Pure + "舞台纯享合集/未删减版" -> 拦截；且即使主标题去掉 .Pure.，单凭副标题带 "/" 也能拦截
	for _, title := range []string{
		"The.Singer.2024.S01E02.Uncut.Pure.2160p.WEB-DL.H265.AAC-ADWeb",
		"The.Singer.2024.S01E02.Uncut.2160p.WEB-DL.H265.AAC-ADWeb",
	} {
		c5 := CandidateInput{
			Title:    title,
			Subtitle: "歌手2024 第2期 舞台纯享合集/未删减版 | 杜比音效",
			Category: "tv",
		}
		p5 := ParseCandidate(c5)
		if !p5.IsVarietyExtra {
			t.Fatalf("sample 5 (%q) expected IsVarietyExtra=true even with '/' in subtitle, got %+v", title, p5)
		}
		m5 := MatchIdentity(MediaIdentity{Kind: "tv", Title: "歌手2024", Year: 2024}, c5, p5)
		if m5.Matched || !strings.HasPrefix(m5.RejectReason, "variety_extra_variant:") {
			t.Fatalf("sample 5 (%q) should be rejected, got %+v", title, m5)
		}
	}
}

func TestVarietyMatcherRealPT10DualTitleBatch(t *testing.T) {
	// 1 & 7: Part1 / Part2 正片放行（含标点“这！就是街舞”）
	c1 := CandidateInput{
		Title:    "The.Rap.of.China.2024.S07E01.Part1.2160p.iQIYI.WEB-DL.H265.DDP-UBWEB",
		Subtitle: "新说唱2024 第1期上 体育馆海选 | 爱奇艺 4K",
		Category: "tv",
	}
	p1 := ParseCandidate(c1)
	m1 := MatchIdentity(MediaIdentity{Kind: "tv", Title: "新说唱2024", Year: 2024}, c1, p1)
	if !m1.Matched || p1.IsVarietyExtra || p1.EpisodePartNum != 1 {
		t.Fatalf("batch sample 1 failed: parsed=%+v match=%+v", p1, m1)
	}

	c7 := CandidateInput{
		Title:    "Street.Dance.of.China.S06E03.Part2.2160p.YOUKU.WEB-DL.H265.AAC-ADWeb",
		Subtitle: "这！就是街舞 第六季 第3期下 齐舞对决 | 优酷 4K 高码",
		Category: "tv",
	}
	p7 := ParseCandidate(c7)
	m7 := MatchIdentity(MediaIdentity{Kind: "tv", Title: "这！就是街舞", Year: 2018}, c7, p7)
	if !m7.Matched || p7.IsVarietyExtra || p7.EpisodePartNum != 2 {
		t.Fatalf("batch sample 7 failed: parsed=%+v match=%+v", p7, m7)
	}

	// 2: S06E00.SP + 副标题含 "大神版联动" -> RejectReason 应标注触发词 "大神版" 而非 "先导片"
	c2 := CandidateInput{
		Title:    "Great.Escape.S06E00.SP.1080p.MGTV.WEB-DL.H264.AAC-ADWeb",
		Subtitle: "密室大逃脱 第六季 超前聚会/先导片 | 芒果TV 大神版联动",
		Category: "tv",
	}
	p2 := ParseCandidate(c2)
	m2 := MatchIdentity(MediaIdentity{Kind: "tv", Title: "密室大逃脱", Aliases: []string{"Great Escape"}}, c2, p2)
	if m2.Matched || m2.RejectReason != "variety_extra_variant:大神版" {
		t.Fatalf("batch sample 2 reject reason = %q, want variety_extra_variant:大神版", m2.RejectReason)
	}

	// 5: 纯日期周播综艺正片（去掉 .VIP. 后）应能通过 "20240810期" 边界匹配中文剧名 "你好，星期六"
	c5Main := CandidateInput{
		Title:    "Hello.Saturday.20240810.1080p.MGTV.WEB-DL.H264.AAC-UBWEB",
		Subtitle: "你好，星期六 20240810期 完整版 | 含下期预告",
		Category: "tv",
	}
	p5Main := ParseCandidate(c5Main)
	m5Main := MatchIdentity(MediaIdentity{Kind: "tv", Title: "你好，星期六", Year: 2022}, c5Main, p5Main)
	if !m5Main.Matched || p5Main.IsVarietyExtra {
		t.Fatalf("date-based Chinese show title match failed: segs=%q match=%+v", p5Main.TitleSegments, m5Main)
	}

	// 3, 4, 5(VIP), 6, 8(Uncut+游戏加更), 9(Behind.the.Scenes), 10(2024.E09.VIP.Plus) 全部作为衍生单集拦截
	rejectCases := []CandidateInput{
		{Title: "Become.a.Farmer.S02E12.Plus.1080p.iQIYI.WEB-DL.H264.AAC-HHWEB", Subtitle: "种地吧 第二季 第12期 加更版 | 含生活日常/未播花絮", Category: "tv"},
		{Title: "Call.Me.by.Fire.S04E05.Pure.Cut.2160p.MGTV.WEB-DL.H265.AAC-ADWeb", Subtitle: "披荆斩棘4 第5期 二公舞台纯享版 | 4K HDR 无解说", Category: "tv"},
		{Title: "Hello.Saturday.20240810.VIP.1080p.MGTV.WEB-DL.H264.AAC-UBWEB", Subtitle: "你好，星期六 20240810期 会员抢先看/加长版 | 含下期预告", Category: "tv"},
		{Title: "Back.to.Field.S07E08.Special.Cut.1080p.MGTV.WEB-DL.H264.AAC-HHWEB", Subtitle: "向往的生活 第七季 第8期 会员专享/彩蛋特辑 | 1080p 无台标", Category: "tv"},
		{Title: "Natural.High.S02E02.Uncut.1080p.TX.WEB-DL.H264.AAC-UBWEB", Subtitle: "现在就出发 第二季 第2期 未删减版/游戏加更 | 腾讯视频", Category: "tv"},
		{Title: "Heart.Signal.S07E04.Behind.the.Scenes.1080p.TX.WEB-DL.H264.AAC-HHWEB", Subtitle: "心动的信号 第七季 第4期 陪看/幕后花絮 | 含观察室未播片段", Category: "tv"},
		{Title: "Run.for.Time.2024.E09.VIP.Plus.2160p.MGTV.WEB-DL.H265.DDP-ADWeb", Subtitle: "全员加速中·对战季 第9期 会员加更/复盘特辑 | 4K 杜比音效", Category: "tv"},
	}
	for _, rc := range rejectCases {
		p := ParseCandidate(rc)
		if !p.IsVarietyExtra {
			t.Fatalf("expected IsVarietyExtra=true for %q / %q, got %+v", rc.Title, rc.Subtitle, p)
		}
		res := MatchIdentity(MediaIdentity{Kind: "tv", Title: "占位"}, rc, p)
		if res.Matched || !strings.HasPrefix(res.RejectReason, "variety_extra_variant:") {
			t.Fatalf("expected variety_extra_variant reject for %q, got %+v", rc.Title, res)
		}
	}
}

func TestVarietyMatcherRealPT15ExtremeSamples(t *testing.T) {
	// #01, #06, #13 整季大包（含 Plus.Extras / 纯享+加更+直拍 / 多分辨率 2160p&1080p）必须放行且识别为整季包
	packCases := []struct {
		cand  CandidateInput
		media MediaIdentity
		wantS int
	}{
		{
			cand: CandidateInput{
				Title:    "Who.is.the.Murderer.S09.2024.Complete.Plus.Extras.2160p.MGTV.WEB-DL.H265.10bit.AAC-HHWEB",
				Subtitle: "大侦探 第九季 全12期+先导片+超前企划+收官宴+幕后花絮 打包 [4K高码率]",
				Category: "tv",
			},
			media: MediaIdentity{Kind: "tv", Title: "大侦探", Aliases: []string{"Who is the Murderer"}},
			wantS: 9,
		},
		{
			cand: CandidateInput{
				Title:    "Sisters.Who.Make.Waves.S05.2024.1080p.MGTV.WEB-DL.H264.AAC-ADWeb",
				Subtitle: "乘风2024 第五季 全集打包 [含正片E01-E12+一公二公三公四公纯享+加更+直拍]",
				Category: "tv",
			},
			media: MediaIdentity{Kind: "tv", Title: "乘风", Aliases: []string{"Sisters Who Make Waves", "乘风2024"}},
			wantS: 5,
		},
		{
			cand: CandidateInput{
				Title:    "The.Singer.2024.Complete.2160p&1080p.MGTV.WEB-DL.H265.H264.DDP.AAC-MIX",
				Subtitle: "歌手2024 全季大合集 [正片4K杜比 + 幕后/衍生1080p] 含突围赛与歌王之战",
				Category: "tv",
			},
			media: MediaIdentity{Kind: "tv", Title: "歌手2024", Year: 2024},
			wantS: 1,
		},
	}
	for _, tc := range packCases {
		p := ParseCandidate(tc.cand)
		if !p.IsSeasonPack || p.IsVarietyExtra {
			t.Fatalf("season pack misclassified: %q => %+v", tc.cand.Title, p)
		}
		m := MatchIdentity(tc.media, tc.cand, p)
		if !m.Matched || !m.IsSeasonPack || m.Season != tc.wantS {
			t.Fatalf("season pack match failed for %q: %+v", tc.cand.Title, m)
		}
	}
	// 额外确认 #06 从 "含正片E01-E12" 提取出了 12 集范围
	p6 := ParseCandidate(packCases[1].cand)
	if len(p6.Episodes) != 12 || p6.Episodes[0] != 1 || p6.Episodes[11] != 12 {
		t.Fatalf("#06 expected Episodes 1..12 from 含正片E01-E12, got %v", p6.Episodes)
	}

	// #12 日综 Ame-talk.2024.11.07 + "(雨后脱口秀) ... 漫才爱好者芸人特辑"：
	// 1) 不得把日份 07 误当 E07；2) 不得因主题名“芸人特辑”误拦；3) 即使只有中文剧名“雨后脱口秀”也能通过括号译名命中
	c12 := CandidateInput{
		Title:    "Ame-talk.2024.11.07.1080p.HDTV.x264.AAC-JP",
		Subtitle: "アメトーーク! (雨后脱口秀) 2024-11-07 漫才爱好者芸人特辑 [朝日电视台录制]",
		Category: "tv",
	}
	p12 := ParseCandidate(c12)
	if p12.IsVarietyExtra {
		t.Fatalf("#12 theme title 漫才爱好者芸人特辑 must NOT be rejected as extra: %+v", p12)
	}
	if len(p12.Episodes) != 0 {
		t.Fatalf("#12 date 2024.11.07 must NOT yield bogus episode E07, got %v", p12.Episodes)
	}
	m12 := MatchIdentity(MediaIdentity{Kind: "tv", Title: "雨后脱口秀", Year: 2003}, c12, p12)
	if !m12.Matched {
		t.Fatalf("#12 should match Chinese title 雨后脱口秀 from parenthesized alias: segs=%q res=%+v", p12.TitleSegments, m12)
	}

	// #08, #09, #11, #15 极端衍生单集全部拦截
	extremeRejects := []CandidateInput{
		{Title: "Call.Me.by.Fire.S04E08.Stage.Cut.Vertical.Focus.Cam.1080p.MGTV.WEB-DL.H264.AAC-UBWEB", Subtitle: "披荆斩棘4 第8期 四公舞台纯享/个人竖屏直拍合集 [无解说/纯音乐版]", Category: "tv"},
		{Title: "Earth.Arcade.S02E05.Director's.Cut.1080p.TVING.WEB-DL.H264.AAC-NEXT", Subtitle: "Biong Biong 地球娱乐室 第二季 第5期 导演剪辑未播版 | tvN", Category: "tv"},
		{Title: "Produce.Camp.Asia.S01E02.Part1.VIP.1080p.WeTV.WEB-DL.H264.AAC-HHWEB", Subtitle: "创造营亚洲 第2期上 主题曲测评 | 腾讯WeTV VIP专享", Category: "tv"},
		{Title: "Great.Escape.S06E03.Part2.Plus.Uncut.After.Show.2160p.MGTV.TX.WEB-DL.H265.AAC-UBWEB", Subtitle: "密室大逃脱6 第3期下+加更+未播花絮+大神版复盘 [大杂烩合集]", Category: "tv"},
	}
	for _, rc := range extremeRejects {
		p := ParseCandidate(rc)
		if !p.IsVarietyExtra {
			t.Fatalf("extreme extra expected IsVarietyExtra=true: %q => %+v", rc.Title, p)
		}
		m := MatchIdentity(MediaIdentity{Kind: "tv", Title: "占位"}, rc, p)
		if m.Matched || !strings.HasPrefix(m.RejectReason, "variety_extra_variant:") {
			t.Fatalf("extreme extra should be rejected: %q => %+v", rc.Title, m)
		}
	}
}
