package matcher

import (
	"testing"
	"time"
)

func TestIdentityCoverageBlocksSubstringFalsePositive(t *testing.T) {
	// Real MovieClaw bug: "Mr Kim" must NOT match "The Dream Life of Mr Kim" (coverage ~26%).
	media := MediaIdentity{
		Kind:    "tv",
		TMDBID:  999001,
		Title:   "金特务：本色回归",
		Aliases: []string{"Mr Kim", "金部长"},
	}
	cand := CandidateInput{
		Title: "The.Dream.Life.of.Mr.Kim.S01E01.1080p.NF.WEB-DL.H264-GROUP",
	}
	parsed := ParseCandidate(cand)
	m := MatchIdentity(media, cand, parsed)
	if m.Matched {
		t.Fatalf("expected reject for low coverage substring match, got matched=%v coverage=%.2f alias=%q", m.Matched, m.Coverage, m.MatchedAlias)
	}
	if m.RejectReason != "alias_coverage_below_threshold" {
		t.Fatalf("unexpected reject reason: %s", m.RejectReason)
	}
}

func TestIdentitySeasonNameComboMatchesVarietyShow(t *testing.T) {
	// Real MovieClaw bug: variety show season subtitle embedded in title.
	media := MediaIdentity{
		Kind:        "tv",
		TMDBID:      888001,
		Title:       "中餐厅",
		Aliases:     []string{"The Chinese Restaurant"},
		SeasonNames: map[int]string{10: "南洋拾光季"},
	}
	cand := CandidateInput{
		Title: "中餐厅·南洋拾光季.S10E01.2160p.WEB-DL.H265-Group",
	}
	parsed := ParseCandidate(cand)
	m := MatchIdentity(media, cand, parsed)
	if !m.Matched || m.MatchedBy != "alias_season_name" {
		t.Fatalf("expected alias_season_name match, got %+v", m)
	}
	if m.Season != 10 || len(m.Episodes) != 1 || m.Episodes[0] != 1 {
		t.Fatalf("expected S10E01, got S%d E%v", m.Season, m.Episodes)
	}
}

func TestIdentityShortAliasRequiresExactYear(t *testing.T) {
	media := MediaIdentity{
		Kind:  "movie",
		Title: "飞屋环游记",
		Year:  2009,
		Aliases: []string{
			"Up",
		},
	}
	// Missing/wrong year must be rejected for <=3 char alias.
	bad := CandidateInput{Title: "Up.2010.1080p.BluRay.x264-GRP"}
	if m := MatchIdentity(media, bad, ParseCandidate(bad)); m.Matched {
		t.Fatalf("expected short alias with wrong year to be rejected, got %+v", m)
	}
	good := CandidateInput{Title: "Up.2009.1080p.BluRay.x264-GRP"}
	if m := MatchIdentity(media, good, ParseCandidate(good)); !m.Matched {
		t.Fatalf("expected short alias with exact year to match, got %+v", m)
	}
}

func TestIdentityMovieYearRangeRejectsCollection(t *testing.T) {
	media := MediaIdentity{
		Kind:    "movie",
		Title:   "速度与激情",
		Year:    2001,
		Aliases: []string{"The Fast And The Furious"},
	}
	cand := CandidateInput{
		Title: "The.Fast.And.The.Furious.2001-2023.2160p.BluRay.REMUX.HEVC-GRP",
	}
	m := MatchIdentity(media, cand, ParseCandidate(cand))
	if m.Matched || m.RejectReason != "movie_year_range_collection" {
		t.Fatalf("expected movie_year_range_collection reject, got %+v", m)
	}
}

func TestIdentityIMDbConflictFlagsWithoutHardVeto(t *testing.T) {
	media := MediaIdentity{
		Kind:   "movie",
		TMDBID: 12345,
		IMDbID: "tt1111111",
		Title:  "沙丘2",
		Year:   2024,
		Aliases: []string{
			"Dune Part Two",
		},
	}
	cand := CandidateInput{
		Title:  "Dune.Part.Two.2024.2160p.WEB-DL.DDP5.1.H265-GRP",
		IMDbID: "tt9999999", // uploader typo
	}
	m := MatchIdentity(media, cand, ParseCandidate(cand))
	if !m.Matched || !m.IDConflict {
		t.Fatalf("expected matched=true with id_conflict=true, got %+v", m)
	}
}

func TestHDRFilterVsRankingSemanticsAndDVP5Exclusion(t *testing.T) {
	// User accepts HDR10 and SDR, excludes DV.
	specNoDV := RuleSetSpec{
		HDRAllowed: []string{"HDR10", "SDR"},
	}
	dvAndHDR10 := CandidateInput{Title: "Movie.2025.2160p.WEB-DL.DV.HDR10.HEVC-GRP"}
	v := EvaluateRuleSet(dvAndHDR10, ParseCandidate(dvAndHDR10), specNoDV)
	if v.Accepted {
		t.Fatalf("expected DV+HDR10 to be rejected when DV is not in HDRAllowed")
	}

	// Generic "HDR" must normalize to HDR10 and pass ["HDR10", "SDR"].
	genericHDR := CandidateInput{Title: "Movie.2025.2160p.WEB-DL.HDR.HEVC-GRP"}
	v2 := EvaluateRuleSet(genericHDR, ParseCandidate(genericHDR), specNoDV)
	if !v2.Accepted {
		t.Fatalf("expected generic HDR to normalize to HDR10 and pass, reject=%s", v2.RejectReason)
	}

	// Ranking implication: user prefers HDR10 over DV, accepts both -> DV file carries HDR10 base layer,
	// so its effective HDR score equals HDR10 (avoids pointless re-download/upgrade).
	specPreferHDR10 := RuleSetSpec{
		HDRAllowed:  []string{"HDR10", "DV", "SDR"},
		ExcludeDVP5: true,
	}
	onlyDV := CandidateInput{Title: "Movie.2025.2160p.WEB-DL.DV.HEVC-GRP"}
	onlyHDR10 := CandidateInput{Title: "Movie.2025.2160p.WEB-DL.HDR10.HEVC-GRP"}
	vDV := EvaluateRuleSet(onlyDV, ParseCandidate(onlyDV), specPreferHDR10)
	vHDR := EvaluateRuleSet(onlyHDR10, ParseCandidate(onlyHDR10), specPreferHDR10)
	if !vDV.Accepted || vDV.QualityScore != vHDR.QualityScore {
		t.Fatalf("expected DV (implying HDR10) to rank equal to HDR10 when both accepted: dv=%.2f hdr10=%.2f", vDV.QualityScore, vHDR.QualityScore)
	}

	// DV P5 must be explicitly rejected when ExcludeDVP5=true.
	dvP5 := CandidateInput{Title: "Movie.2025.2160p.WEB-DL.DV.P5.HEVC-GRP"}
	vP5 := EvaluateRuleSet(dvP5, ParseCandidate(dvP5), specPreferHDR10)
	if vP5.Accepted || vP5.RejectReason != "excluded:dv_p5" {
		t.Fatalf("expected DV P5 rejection, got %+v", vP5)
	}
}

func TestPickRuleSetSpecificityAndPriority(t *testing.T) {
	rules := []RuleSetCandidate{
		{ID: 1, Name: "默认兜底", IsDefault: true, Priority: 10},
		{ID: 2, Name: "所有剧集", Priority: 20, Scope: RuleScope{Kinds: []string{"tv"}}},
		{ID: 3, Name: "日漫专用", Priority: 15, Scope: RuleScope{Kinds: []string{"tv"}, OriginCountries: []string{"JP"}, GenreIDs: []int{16}}},
	}
	anime := MediaIdentity{Kind: "tv", OriginCountries: []string{"JP"}, GenreIDs: []int{16, 18}}
	picked, spec := PickRuleSet(anime, rules)
	if picked == nil || picked.ID != 3 || spec != 3 {
		t.Fatalf("expected 日漫专用 (id=3, spec=3), got %+v spec=%d", picked, spec)
	}
	movie := MediaIdentity{Kind: "movie", OriginCountries: []string{"US"}}
	pickedMovie, _ := PickRuleSet(movie, rules)
	if pickedMovie == nil || pickedMovie.ID != 1 {
		t.Fatalf("expected default rule id=1, got %+v", pickedMovie)
	}
}

func TestSmartWatchableAndNoRawUpgrade(t *testing.T) {
	policy := DefaultSmartPolicy()
	foreign := MediaIdentity{Kind: "movie", OriginalLanguage: "en"}
	raw4K := ParseCandidate(CandidateInput{Title: "Movie.2025.2160p.WEB-DL.HEVC-GRP"})
	sub1080 := ParseCandidate(CandidateInput{Title: "Movie.2025.1080p.WEB-DL.HEVC-GRP", Subtitle: "官方中字"})

	if Watchable(foreign, raw4K, policy.WatchableLanguages) {
		t.Fatalf("expected foreign raw 4K without zh sub to be unwatchable")
	}
	if !Watchable(foreign, sub1080, policy.WatchableLanguages) {
		t.Fatalf("expected foreign 1080p with 中字 to be watchable")
	}
	if IsSmartUpgrade(foreign, SnapshotFromParsed(raw4K), SnapshotFromParsed(sub1080), policy) {
		t.Fatalf("must NEVER upgrade watchable 1080p to unsubtitled raw 4K")
	}
}

func TestPredictReleaseStatisticalWindow(t *testing.T) {
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	now := base.Add(30 * 24 * time.Hour)
	var history []ReleaseFact
	// Episodes 1..5: first release at T, target group consistently arrives ~1h later.
	for ep := 1; ep <= 5; ep++ {
		t0 := base.Add(time.Duration(ep*7) * 24 * time.Hour)
		history = append(history,
			ReleaseFact{Episode: ep, SeriesKey: "fast|1080p|3", Quality: [2]int{3, 3}, PublishedAt: t0, ObservedAt: t0.Add(5 * time.Minute)},
			ReleaseFact{Episode: ep, SeriesKey: "hq|2160p|3", Quality: [2]int{4, 3}, PublishedAt: t0.Add(time.Hour), ObservedAt: t0.Add(65 * time.Minute)},
		)
	}
	anchor := now.Add(-10 * time.Minute)
	pred := PredictRelease(history, DefaultSmartPolicy(), 6, anchor, now, "", [2]int{3, 3})
	if pred == nil {
		t.Fatalf("expected valid release prediction, got nil")
	}
	if pred.Purpose != "target_quality" || pred.SeriesKey != "hq|2160p|3" {
		t.Fatalf("unexpected prediction: %+v", pred)
	}
	if pred.LagSeconds < 3500 || pred.LagSeconds > 3700 {
		t.Fatalf("expected lag ~3600s, got %.1f", pred.LagSeconds)
	}
}

func TestFullKeyQualitySnapshotNeverCollidesWithEmptySentinel(t *testing.T) {
	raw, err := (QualitySnapshot{}).MarshalFullJSON()
	if err != nil {
		t.Fatalf("MarshalFullJSON error: %v", err)
	}
	if raw == "{}" {
		t.Fatalf("full-key snapshot must never serialize as empty sentinel '{}'")
	}
}

func TestParseCandidateCJKNumeralSeason(t *testing.T) {
	cases := []struct {
		title    string
		subtitle string
		wantS    int
	}{
		{
			title: "无职转生：到了异世界就拿出真本事 第三季 (2026) 1080P 全14集 内封简繁字幕",
			wantS: 3,
		},
		{
			title:    "Mushoku Tensei 2021 1080p Blu-ray Remux",
			subtitle: "无职转生 第一季 01-23Fin",
			wantS:    1,
		},
		{
			title: "某某综艺 第十二季 2026 1080p",
			wantS: 12,
		},
		{
			title:    "Mushoku Tensei 2021 1080p Blu-ray Remux AVC FLAC-7³ACG@OurBits",
			subtitle: "无职转生：到了异世界就拿出真本事 | 01-24【日语+简繁字幕】",
			wantS:    0,
		},
	}
	for _, tc := range cases {
		p := ParseCandidate(CandidateInput{Title: tc.title, Subtitle: tc.subtitle})
		if p.Season != tc.wantS {
			t.Fatalf("ParseCandidate(%q, %q) Season = %d, want %d", tc.title, tc.subtitle, p.Season, tc.wantS)
		}
	}
}

func TestParseCandidateFansubBracketedEpisodeAndIdentity(t *testing.T) {
	tsdmTitle := "【TSDM字幕组】[无职转生 第三季 ～到了异世界就拿出真本事～][14][MP4][WebRip][HEVC-10bit 1080p][AAC 128kbps][简日双语内嵌][无职転生Ⅲ ～异世界行ったら本気だす～][Mushoku Tensei III: Isekai Ittara Honki Dasu"
	p := ParseCandidate(CandidateInput{Title: tsdmTitle})
	if p.Season != 3 || len(p.Episodes) != 1 || p.Episodes[0] != 14 || p.IsSeasonPack {
		t.Fatalf("expected S03E14 single episode, got S=%d E=%v pack=%v", p.Season, p.Episodes, p.IsSeasonPack)
	}

	media := MediaIdentity{
		Kind:          "tv",
		Title:         "无职转生～到了异世界就拿出真本事～",
		OriginalTitle: "無職転生 ～異世界行ったら本気だす～",
		Year:          2021,
		Aliases:       []string{"Mushoku Tensei", "Mushoku Tensei: Isekai Ittara Honki Dasu"},
	}
	m := MatchIdentity(media, CandidateInput{Title: tsdmTitle}, p)
	if !m.Matched || m.Season != 3 || len(m.Episodes) != 1 || m.Episodes[0] != 14 {
		t.Fatalf("expected MatchIdentity S03E14 match, got %+v", m)
	}

	// Unmarked inner file with only episode number must leave Season=0 so caller fallback (seasonHint/singleSeason) works.
	unmarked := ParseCandidate(CandidateInput{Title: "[TSDM][Mushoku Tensei][14][MP4][1080p].mp4"})
	if unmarked.Season != 0 || len(unmarked.Episodes) != 1 || unmarked.Episodes[0] != 14 {
		t.Fatalf("expected Season=0 Episodes=[14] for unmarked anime file, got S=%d E=%v", unmarked.Season, unmarked.Episodes)
	}

	// Unicode Roman numeral with episode number resolves Season=3, while movie without episode stays Season=0.
	romanEp := ParseCandidate(CandidateInput{Title: "[TSDM][无职転生Ⅲ][14][MP4][1080p].mp4"})
	if romanEp.Season != 3 || len(romanEp.Episodes) != 1 || romanEp.Episodes[0] != 14 {
		t.Fatalf("expected S03E14 for Unicode Roman numeral anime episode, got S=%d E=%v", romanEp.Season, romanEp.Episodes)
	}
	romanMovie := ParseCandidate(CandidateInput{Title: "教父Ⅱ 1974 1080p BluRay"})
	if romanMovie.Season != 0 || len(romanMovie.Episodes) != 0 {
		t.Fatalf("expected Season=0 Episodes=[] for Roman numeral movie, got S=%d E=%v", romanMovie.Season, romanMovie.Episodes)
	}

	// Parent directory season should be picked up when filename itself omits season.
	dirEp := ParseCandidate(CandidateInput{Title: "Mushoku.Tensei.S03/[TSDM][14][1080p].mp4"})
	if dirEp.Season != 3 || len(dirEp.Episodes) != 1 || dirEp.Episodes[0] != 14 {
		t.Fatalf("expected S03E14 from parent dir season, got S=%d E=%v", dirEp.Season, dirEp.Episodes)
	}
}

func TestParseCandidate_PTTitleWithSlashesNotTruncatedAsPath(t *testing.T) {
	// Real HHWEB PT title where subtitle is appended inside Title and contains unspaced "/"
	// in genre/cast lists ("动作/动画/奇幻", "钱文青/李诗萌/青泯邑"). Must NOT be truncated by filepath.Base
	// and must NOT be misclassified as a season pack.
	rawTitle := "A Record of a Mortals Journey to Immortality S01 2020 2160p WEB-DL H.265 HDR AAC-HHWEB[凡人修仙传 / A Mortal's Journey: Fighting in Mulan Grassland | 第205集 | 4K HDR | 类型: 动作/动画/奇幻 | 主演: 钱文青/李诗萌/青泯邑"
	p := ParseCandidate(CandidateInput{
		SourceKind: "torrent",
		Title:      rawTitle,
	})
	if p.Season != 1 {
		t.Fatalf("expected Season=1, got %d (parsed=%+v)", p.Season, p)
	}
	if len(p.Episodes) != 1 || p.Episodes[0] != 205 {
		t.Fatalf("expected Episodes=[205], got %v (parsed=%+v)", p.Episodes, p)
	}
	if p.IsSeasonPack {
		t.Fatalf("single-episode PT title with '/' must not be classified as season pack: %+v", p)
	}
	if p.Resolution != "2160p" || p.SourceTier != "web-dl" || p.VideoCodec != "hevc" {
		t.Fatalf("expected 2160p/web-dl/hevc preserved, got res=%q src=%q codec=%q", p.Resolution, p.SourceTier, p.VideoCodec)
	}
	if p.Year != 2020 {
		t.Fatalf("expected Year=2020, got %d", p.Year)
	}

	media := MediaIdentity{
		Kind:          "tv",
		Title:         "凡人修仙传",
		OriginalTitle: "凡人修仙传",
		Year:          2020,
		Aliases:       []string{"A Record of a Mortal's Journey to Immortality", "A Record of a Mortals Journey to Immortality"},
	}
	m := MatchIdentity(media, CandidateInput{SourceKind: "torrent", Title: rawTitle}, p)
	if !m.Matched || m.Season != 1 || len(m.Episodes) != 1 || m.Episodes[0] != 205 {
		t.Fatalf("expected MatchIdentity S01E205 match, got %+v", m)
	}
}

func TestParseCandidate_ExplicitSeasonZeroNotDefaultedToSeasonOne(t *testing.T) {
	media := MediaIdentity{
		Kind:          "tv",
		Title:         "石纪元",
		OriginalTitle: "Dr. STONE",
		Year:          2019,
		Aliases:       []string{"Dr. STONE", "新石纪"},
	}

	specialTitle := "/每日更新/tv/日番/石纪元 (2019)/Season 0/石纪元 - S00E03 - 2160p - BDRip - AV1 - FLAC - AAC - ASS - NoxiaAI.mkv"
	p := ParseCandidate(CandidateInput{Title: specialTitle})
	if !p.SeasonExplicit || p.Season != 0 {
		t.Fatalf("expected explicit Season=0 for S00E03, got Season=%d SeasonExplicit=%v", p.Season, p.SeasonExplicit)
	}
	if len(p.Episodes) != 1 || p.Episodes[0] != 3 {
		t.Fatalf("expected Episodes=[3], got %v", p.Episodes)
	}
	m := MatchIdentity(media, CandidateInput{Title: specialTitle}, p)
	if !m.Matched || m.Season != 0 || len(m.Episodes) != 1 || m.Episodes[0] != 3 {
		t.Fatalf("explicit S00E03 must remain Season=0 in MatchIdentity, got %+v", m)
	}

	parentDirSpecial := ParseCandidate(CandidateInput{Title: "/每日更新/tv/日番/石纪元 (2019)/Season 0/石纪元 - E03.mkv"})
	if !parentDirSpecial.SeasonExplicit || parentDirSpecial.Season != 0 {
		t.Fatalf("expected explicit Season=0 from Season 0 parent dir, got Season=%d SeasonExplicit=%v", parentDirSpecial.Season, parentDirSpecial.SeasonExplicit)
	}

	seasonless := ParseCandidate(CandidateInput{Title: "石纪元 - E03 [1080p].mkv"})
	if seasonless.SeasonExplicit || seasonless.Season != 0 {
		t.Fatalf("expected non-explicit Season=0 for seasonless E03, got Season=%d SeasonExplicit=%v", seasonless.Season, seasonless.SeasonExplicit)
	}
	mSeasonless := MatchIdentity(media, CandidateInput{Title: "石纪元 - E03 [1080p].mkv"}, seasonless)
	if !mSeasonless.Matched || mSeasonless.Season != 1 || len(mSeasonless.Episodes) != 1 || mSeasonless.Episodes[0] != 3 {
		t.Fatalf("seasonless E03 should still default to Season=1, got %+v", mSeasonless)
	}
}

func TestMatchIdentity_TVPremiereYearAnimationAndAudiobookGuards(t *testing.T) {
	animeMedia := MediaIdentity{
		Kind:          "tv",
		TMDBID:        297921,
		Title:         "雪中悍刀行",
		OriginalTitle: "雪中悍刀行",
		Year:          2026,
		GenreIDs:      []int{16, 10759, 18},
		Aliases: []string{
			"雪中悍刀行",
			"雪中悍刀行动画",
			"Warriors Brisk in Snow",
			"Fierce Blade In The Snow",
		},
	}

	// 1. 2021 live-action drama season pack must be rejected by TV premiere year lower bound.
	liveAction2021 := CandidateInput{
		SourceKind: "torrent",
		Title:      "Sword Snow Stride 2021 S01 Complete 2160p WEB-DL H265 10bit DV DDP-LeagueWEB",
		Subtitle:   "国语 中字 完结 Dolby Vision 雪中悍刀行/雪中行 全38集 | 类型:剧情/武侠/古装 主演:张若昀/李庚希/胡军 [国语中字]",
		IMDbID:     "tt12740306",
		DoubanID:   "27034752",
	}
	if m := MatchIdentity(animeMedia, liveAction2021, ParseCandidate(liveAction2021)); m.Matched {
		t.Fatalf("2021 live-action drama must NOT match 2026 anime, got %+v", m)
	}

	// 2. Even without year in title, explicit non-animation genre metadata / live-action tags must be rejected for anime.
	undatedLiveAction := CandidateInput{
		SourceKind: "torrent",
		Title:      "Sword Snow Stride S01 Complete 2160p WEB-DL H265-LeagueWEB",
		Subtitle:   "雪中悍刀行 全38集 | 类型:剧情/武侠/古装 主演:张若昀/李庚希",
	}
	if m := MatchIdentity(animeMedia, undatedLiveAction, ParseCandidate(undatedLiveAction)); m.Matched || m.RejectReason != "live_action_signal_on_animation" {
		t.Fatalf("undated live-action drama with non-animation genre list must be rejected, got %+v", m)
	}

	// 3. Audiobook releases must be rejected.
	audiobook := CandidateInput{
		SourceKind: "torrent",
		Title:      "烽火戏诸侯 - 雪中悍刀行 MP3",
		Subtitle:   "有声小说 *全集/番外篇/喜马拉雅收费部分*",
	}
	if m := MatchIdentity(animeMedia, audiobook, ParseCandidate(audiobook)); m.Matched {
		t.Fatalf("audiobook must NOT match TV subscription, got %+v", m)
	}

	// 4. Real 2026 anime releases (PT + Anime BT + clean undated hexpool) must all match.
	goodAnimeCandidates := []CandidateInput{
		{
			SourceKind: "torrent",
			Title:      "Warriors Brisk in Snow S01E05 2026 2160p TX WEB-DL H265 DDP2.0-ADWeb",
			Subtitle:   "官方 国语 中字 动画 [国创连载] 雪中悍刀行 第05集 | 类型：剧情 动作 动画 武侠 古装 | 主演：余昌宇 贺文潇",
			DoubanID:   "35170007",
		},
		{
			SourceKind: "torrent",
			Title:      "Warriors Brisk in Snow S01E05 2026 2160p WEB-DL DDP2.0 H265-HDSWEB",
			Subtitle:   "国漫: 雪中悍刀行 / Warriors Brisk in Snow / 雪中悍刀行动画 第05集 | 主演: 余昌宇 贺文潇",
			DoubanID:   "35170007",
		},
		{
			SourceKind: "torrent",
			Title:      "[GM-Team][国漫][雪中悍刀行][Warriors Brisk in Snow][2026][05][HEVC][GB][4K]",
		},
		{
			SourceKind: "hexpool_rapid",
			Title:      "雪中悍刀行 - S01E05 - 2160p - WEB-DL - HEVC - DDP 2.0.mkv",
			Subtitle:   "雪中悍刀行",
		},
	}
	for _, c := range goodAnimeCandidates {
		if m := MatchIdentity(animeMedia, c, ParseCandidate(c)); !m.Matched {
			t.Fatalf("expected real 2026 anime candidate %q to match, got %+v", c.Title, m)
		}
	}

	// 5. Reverse direction: 2021 live-action drama must reject 2026 anime releases tagged with animation signals.
	dramaMedia := MediaIdentity{
		Kind:          "tv",
		TMDBID:        153496,
		Title:         "雪中悍刀行",
		OriginalTitle: "雪中悍刀行",
		Year:          2021,
		GenreIDs:      []int{18, 10759},
		Aliases:       []string{"雪中悍刀行", "Sword Snow Stride"},
	}
	if m := MatchIdentity(dramaMedia, goodAnimeCandidates[2], ParseCandidate(goodAnimeCandidates[2])); m.Matched || m.RejectReason != "animation_signal_on_live_action" {
		t.Fatalf("2026 anime release must NOT match 2021 live-action drama, got %+v", m)
	}
	if m := MatchIdentity(dramaMedia, goodAnimeCandidates[0], ParseCandidate(goodAnimeCandidates[0])); m.Matched {
		t.Fatalf("2026 anime PT release must NOT match 2021 live-action drama, got %+v", m)
	}
	if m := MatchIdentity(dramaMedia, liveAction2021, ParseCandidate(liveAction2021)); !m.Matched {
		t.Fatalf("2021 live-action drama should match its own 2021 release, got %+v", m)
	}

	// 6. Later seasons of a multi-season show carrying series premiere year must still match.
	arcane := MediaIdentity{
		Kind:     "tv",
		Title:    "双城之战",
		Year:     2021,
		GenreIDs: []int{16, 18},
		Aliases:  []string{"Arcane"},
	}
	arcaneS02 := CandidateInput{
		SourceKind: "torrent",
		Title:      "Arcane.2021.S02E01.2160p.NF.WEB-DL.DDP5.1.H.265-GRP",
	}
	if m := MatchIdentity(arcane, arcaneS02, ParseCandidate(arcaneS02)); !m.Matched || m.Season != 2 {
		t.Fatalf("later season carrying series premiere year should still match, got %+v", m)
	}
}
