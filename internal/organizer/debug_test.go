package organizer

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestDebugXiaoZhangFu(t *testing.T) {
	f := "[小丈夫].HNTV.May.December.Love.2.Complete.2016.HDTV.1080i.H264-NGB[138.97G]"
	got := ParseMediaName(f)
	fmt.Printf("Title:        %q\n", got.Title)
	fmt.Printf("Year:         %d\n", got.Year)
	fmt.Printf("Season:       %d\n", got.Season)
	fmt.Printf("Episode:      %d\n", got.Episode)
	fmt.Printf("Quality:      %q\n", got.Quality)
	fmt.Printf("Source:       %q\n", got.Source)
	fmt.Printf("VideoCodec:   %q\n", got.VideoCodec)

	// Debug intermediate values
	base := f[:len(f)-4] // remove .mkv extension
	clean := normalizeSeparators(base)
	fmt.Printf("base:  %q\n", base)
	fmt.Printf("clean: %q\n", clean)

	cjkParts := extractCJKParts(base)
	fmt.Printf("cjkParts: %v (len=%d)\n", cjkParts, len(cjkParts))

	// Check if [138 97G] is in clean and if bracketRe matches
	matches := bracketRe.FindAllString(clean, -1)
	fmt.Printf("bracketRe matches in clean: %v\n", matches)

	// Check what extractCJKParts sees
	for _, token := range strings.Fields(base) {
		trimmed := strings.TrimSpace(token)
		trimmed2 := strings.Trim(trimmed, "_.-[]()（）【】《》=+@")
		fmt.Printf("  base token: %q -> trimmed: %q, containsCJK=%v, isNoiseWord=%v\n",
			token, trimmed2, containsCJK(trimmed2), isNoiseWord(trimmed2))
	}

	// Show TMDB title candidates
	fmt.Println("\n=== TMDB Title Candidates ===")
	candidates := tmdbTitleCandidates(got.Title)
	for i, c := range candidates {
		fmt.Printf("  Candidate %d: %q\n", i+1, c)
	}
	fmt.Printf("extractCJKTitle(%q) => %q\n", got.Title, extractCJKTitle(got.Title))
	fmt.Printf("extractLatinTitle(%q) => %q\n", got.Title, extractLatinTitle(got.Title))
}

func TestDebugRealTMDBXiaoZhangFu(t *testing.T) {
	apiKey := "d92959877c8a8d9f2b8eb738dd87bb0d"
	client := NewTMDBClient(apiKey, "zh-CN", "CN")

	title := "[小丈夫].HNTV.May.December.Love.2.Complete.2016.HDTV.1080i.H264-NGB[138.97G]"
	parsed := ParseMediaName(title)
	fmt.Printf("Parsed Title: %q\n", parsed.Title)
	fmt.Printf("Parsed Year:  %d\n", parsed.Year)

	fmt.Println("\n=== Testing each TMDB candidate ===")
	candidates := tmdbTitleCandidates(parsed.Title)
	for i, c := range candidates {
		fmt.Printf("\n--- Candidate %d: %q ---\n", i+1, c)
		match, err := client.SearchTV(context.Background(), c, 0)
		if err != nil {
			fmt.Printf("  FAIL: %v\n", err)
		} else {
			fmt.Printf("  OK: ID=%d Title=%q Year=%d Score=%.2f\n",
				match.ID, match.Title, match.Year, match.Score)
		}
	}

	// Also try with year=2016
	fmt.Println("\n=== Testing with year=2016 ===")
	for i, c := range candidates {
		fmt.Printf("\n--- Candidate %d: %q (year=2016) ---\n", i+1, c)
		match, err := client.SearchTV(context.Background(), c, 2016)
		if err != nil {
			fmt.Printf("  FAIL: %v\n", err)
		} else {
			fmt.Printf("  OK: ID=%d Title=%q Year=%d Score=%.2f\n",
				match.ID, match.Title, match.Year, match.Score)
		}
	}
}
