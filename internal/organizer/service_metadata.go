package organizer

import (
	"context"
	"fmt"
	"strings"
)

type downloadHistoryHint struct {
	TMDBID    int
	MediaType string
}

func normalizeForMatch(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, ".", " ")
	s = strings.ReplaceAll(s, "_", " ")
	return s
}

func (s *Service) lookupDownloadHistoryHint(fileName string) *downloadHistoryHint {
	type downloadHistoryRow struct {
		TMDBID       int    `gorm:"column:tmdb_id"`
		MediaType    string `gorm:"column:media_type"`
		TorrentTitle string `gorm:"column:torrent_title"`
	}
	var rows []downloadHistoryRow
	if err := s.store.DB.Table("download_history").
		Where("tmdb_id > 0 AND torrent_title != ''").
		Order("created_at DESC").
		Limit(200).
		Find(&rows).Error; err != nil {
		return nil
	}
	normalizedFile := normalizeForMatch(fileName)
	if normalizedFile == "" {
		return nil
	}
	for _, row := range rows {
		normalizedTitle := normalizeForMatch(row.TorrentTitle)
		if normalizedTitle == "" {
			continue
		}
		if strings.Contains(normalizedFile, normalizedTitle) || strings.Contains(normalizedTitle, normalizedFile) {
			return &downloadHistoryHint{TMDBID: row.TMDBID, MediaType: row.MediaType}
		}
	}
	return nil
}

// resolveMediaMatch 优先使用订阅传递的 TMDB ID hint 识别媒体，其次从 download_history 表按文件名匹配，最后回退到 TMDB 搜索
func (s *Service) resolveMediaMatch(ctx context.Context, tmdb *TMDBClient, mediaType, title string, year int, fileName string, hint *MediaHint, alternateTitles ...string) (*TMDBMatch, error) {
	mediaContext := hint.effectiveContext()
	if mediaContext.IsLocked() {
		if err := mediaContext.Validate(); err != nil {
			return nil, err
		}
		if normalizedMediaType(mediaType) != mediaContext.MediaType {
			return nil, newMediaContextError(MediaErrorTypeConflict, "整理分支 %s 与锁定媒体类型 %s 冲突", mediaType, mediaContext.MediaType)
		}
		match, err := tmdb.GetByID(ctx, mediaContext.MediaType, mediaContext.TMDBID)
		if err != nil {
			if strings.TrimSpace(mediaContext.CanonicalTitle) == "" {
				return nil, fmt.Errorf("按订阅 TMDB ID 获取媒体信息失败: %w", err)
			}
			s.log("warn", "按订阅 TMDB ID 获取媒体信息失败，使用已保存身份继续: %v", err)
			match = &TMDBMatch{ID: mediaContext.TMDBID, Type: mediaContext.MediaType}
		}
		if match.Type != mediaContext.MediaType {
			return nil, newMediaContextError(MediaErrorTMDBConflict, "TMDB 类型 %s 与锁定媒体类型 %s 冲突", match.Type, mediaContext.MediaType)
		}
		if strings.TrimSpace(mediaContext.CanonicalTitle) != "" {
			match.Title = strings.TrimSpace(mediaContext.CanonicalTitle)
		}
		if mediaContext.Year > 0 {
			match.Year = mediaContext.Year
		}
		return match, nil
	}
	if hint == nil && s.store != nil && s.store.DB != nil {
		if dbHint := s.lookupDownloadHistoryHint(fileName); dbHint != nil {
			match, err := tmdb.GetByID(ctx, dbHint.MediaType, dbHint.TMDBID)
			if err == nil {
				s.log("info", "从下载历史匹配到 TMDB ID hint (tmdb_id=%d, type=%s)，文件: %s", dbHint.TMDBID, dbHint.MediaType, fileName)
				return match, nil
			}
		}
	}
	if mediaType == "tv" {
		return tmdb.SearchTV(ctx, title, year)
	}
	alternateTitle := ""
	if len(alternateTitles) > 0 {
		alternateTitle = alternateTitles[0]
	}
	return tmdb.SearchParsedMovie(ctx, ParsedName{Title: title, AlternateTitle: alternateTitle, Year: year})
}
