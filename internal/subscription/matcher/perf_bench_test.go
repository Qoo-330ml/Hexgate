package matcher

import (
	"reflect"
	"testing"
)

func TestMatchPreparedIdentityMatchesUnprepared(t *testing.T) {
	media := MediaIdentity{
		Kind:          "tv",
		TMDBID:        1396,
		IMDbID:        "tt0903747",
		Title:         "绝命毒师",
		OriginalTitle: "Breaking Bad",
		Aliases:       []string{"毒师", "Breaking.Bad", "绝命毒师 第一季"},
		Year:          2008,
		SeasonNames: map[int]string{
			1: "第一季",
			2: "第二季",
		},
	}
	prepared := PrepareMediaIdentity(media)

	cases := []CandidateInput{
		{
			Title:    "Breaking.Bad.S01E01.2160p.WEB-DL.DDP5.1.HDR.H.265-NTb",
			Subtitle: "绝命毒师 第一季 第1集 简繁英双语特效字幕",
		},
		{
			Title:    "绝命毒师.S02E05.1080p.BluRay.x265.10bit-FRDS",
			Subtitle: "Breaking Bad S02E05",
		},
		{
			Title:  "Unrelated.Show.S01E01.2160p.WEB-DL.H265-GROUP",
			IMDbID: "tt0903747",
		},
		{
			Title:  "Breaking.Bad.S01E02.1080p.WEB-DL",
			IMDbID: "tt9999999",
		},
		{
			Title:    "Completely.Different.Movie.2024.1080p.WEB-DL",
			Subtitle: "不相关影片",
		},
	}

	for _, c := range cases {
		parsed := ParseCandidate(c)
		want := MatchIdentity(media, c, parsed)
		got := MatchPreparedIdentity(prepared, c, parsed)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("MatchPreparedIdentity(%q) = %+v, want %+v", c.Title, got, want)
		}
	}
}

func BenchmarkParseCandidate(b *testing.B) {
	inputs := []CandidateInput{
		{
			SourceKind: "torrent",
			Provider:   "mteam",
			Title:      "Breaking.Bad.S01E01-E07.2008.2160p.UHD.BluRay.REMUX.HEVC.DoVi.HDR10+.TrueHD.7.1.Atmos-GROUP",
			Subtitle:   "绝命毒师 第一季 全7集 | 简繁中字 | 国英双语 | 杜比视界",
		},
		{
			SourceKind: "cloud_share",
			Provider:   "115",
			Title:      "三体.Three-Body.2023.S01E12.2160p.WEB-DL.H265.HDR.DDP5.1-HHWEB",
			Subtitle:   "三体 第12集 4K高码率内封简繁字幕",
		},
		{
			SourceKind: "torrent",
			Provider:   "nyaa",
			Title:      "[LoliHouse] 葬送的芙莉莲 / Sousou no Frieren - 28 [WebRip 1080p HEVC-10bit AAC ASSx2]",
			Subtitle:   "简日双语内挂字幕",
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ParseCandidate(inputs[i%len(inputs)])
	}
}

func BenchmarkMatchIdentity_PerCall_200(b *testing.B) {
	media, cands, parseds := buildIdentityBenchFixtures()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range cands {
			_ = MatchIdentity(media, cands[j], parseds[j])
		}
	}
}

func BenchmarkMatchIdentity_Prepared_200(b *testing.B) {
	media, cands, parseds := buildIdentityBenchFixtures()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		prep := PrepareMediaIdentity(media)
		for j := range cands {
			_ = MatchPreparedIdentity(prep, cands[j], parseds[j])
		}
	}
}

func buildIdentityBenchFixtures() (MediaIdentity, []CandidateInput, []ParsedCandidate) {
	media := MediaIdentity{
		Kind:          "tv",
		TMDBID:        209867,
		IMDbID:        "tt22248376",
		Title:         "葬送的芙莉莲",
		OriginalTitle: "Sousou no Frieren",
		Aliases: []string{
			"Frieren: Beyond Journey's End",
			"葬送的芙莉莲",
			"芙莉莲",
			"Sousou no Frieren",
			"葬送のフリーレン",
		},
		Year: 2023,
		SeasonNames: map[int]string{
			1: "第一季",
			2: "第二季",
		},
	}
	base := []CandidateInput{
		{Title: "[LoliHouse] 葬送的芙莉莲 / Sousou no Frieren - 14 [WebRip 1080p HEVC-10bit]", Subtitle: "简日双语"},
		{Title: "Frieren.Beyond.Journeys.End.S01E15.2160p.WEB-DL.H265.HDR-GROUP", Subtitle: "葬送的芙莉莲 第15集"},
		{Title: "Breaking.Bad.S03E04.1080p.BluRay.x264-GROUP", Subtitle: "绝命毒师"},
		{Title: "Dune.Part.Two.2024.2160p.WEB-DL.DDP5.1.Atmos.DV.H.265-FLUX", Subtitle: "沙丘2"},
	}
	cands := make([]CandidateInput, 200)
	parseds := make([]ParsedCandidate, 200)
	for i := range cands {
		cands[i] = base[i%len(base)]
		parseds[i] = ParseCandidate(cands[i])
	}
	return media, cands, parseds
}
