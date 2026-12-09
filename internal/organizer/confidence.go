package organizer

import (
	"fmt"
	"strings"
)

const (
	ConfidenceLocked         = "locked"
	ConfidenceHistory        = "history"
	ConfidenceCorrection     = "correction"
	ConfidenceTMDBExact      = "tmdb_exact"
	ConfidenceTitleYear      = "title_year"
	ConfidenceDoubanFallback = "douban_fallback"
)

const minFeatureFilmSizeBytes = 250 * 1024 * 1024 // 250 MiB

// EvaluateMatchSanity 检查匹配结果是否存在明显矛盾（借鉴 MovieClaw identity-confidence.md）：
//  1. 片长 >= 90 分钟的电影文件体积却 < 250 MiB（极大概率匹配错样本/同名短片）；
//  2. 同名同年份在 TMDB 存在多个高分候选且仅靠片名+年份匹配，需人工确认。
func EvaluateMatchSanity(match *TMDBMatch, mediaType string, fileSize int64) string {
	if match == nil {
		return ""
	}
	if strings.EqualFold(mediaType, "movie") && match.Runtime >= 90 && fileSize > 0 && fileSize < minFeatureFilmSizeBytes {
		return fmt.Sprintf("电影片长 %d 分钟但文件仅 %.1f MB，怀疑错配请核实", match.Runtime, float64(fileSize)/(1024*1024))
	}
	if match.Confidence == ConfidenceTitleYear && match.AmbiguousCount > 1 {
		return fmt.Sprintf("命中 %d 个同名同年份候选，请复核是否匹配正确", match.AmbiguousCount)
	}
	return ""
}

func inferMatchConfidence(match *TMDBMatch, query string, year int) string {
	if match == nil {
		return ""
	}
	if match.Confidence != "" {
		return match.Confidence
	}
	if normalizedTMDBTitle(match.Title) == normalizedTMDBTitle(query) && year > 0 && match.Year == year {
		return ConfidenceTitleYear
	}
	return ConfidenceTMDBExact
}
