package organizer

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

type downloadHistoryHint struct {
	TMDBID    int
	MediaType string
}

type organizerRunCacheKey struct{}

type organizerRunCache struct {
	mu            sync.Mutex
	historyByType map[string]*downloadHistoryHintIndex
	episodePlans  map[uint]*episodePlanIndex
}

func withOrganizerRunCache(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(organizerRunCacheKey{}).(*organizerRunCache); ok {
		return ctx
	}
	return context.WithValue(ctx, organizerRunCacheKey{}, &organizerRunCache{
		historyByType: make(map[string]*downloadHistoryHintIndex, 2),
		episodePlans:  make(map[uint]*episodePlanIndex, 2),
	})
}

func organizerRunCacheFromContext(ctx context.Context) *organizerRunCache {
	if ctx == nil {
		return nil
	}
	cache, _ := ctx.Value(organizerRunCacheKey{}).(*organizerRunCache)
	return cache
}

type rankedHistoryHint struct {
	rank int
	hint downloadHistoryHint
}

type normalizedHistoryTitle struct {
	normTitle string
	hint      downloadHistoryHint
}

type downloadHistoryHintIndex struct {
	snapshotExactLower map[string]rankedHistoryHint
	snapshotNormTop    map[string]rankedHistoryHint
	snapshotNormFile   map[string]rankedHistoryHint
	attemptTitles      []normalizedHistoryTitle
	legacyTitles       []normalizedHistoryTitle
}

var matchNormalizeReplacer = strings.NewReplacer(".", " ", "_", " ")

func normalizeForMatch(s string) string {
	return matchNormalizeReplacer.Replace(strings.ToLower(strings.TrimSpace(s)))
}

func (s *Service) loadDownloadHistoryHintIndex(wantType string) *downloadHistoryHintIndex {
	idx := &downloadHistoryHintIndex{}
	if s == nil || s.store == nil || s.store.DB == nil {
		return idx
	}
	db := s.store.DB
	migrator := db.Migrator()

	// 1. Preload recent locked MediaPipelineJobs & ShareTransferSnapshots once and decode JSON once.
	if migrator.HasTable(&database.MediaPipelineJob{}) && migrator.HasTable(&database.ShareTransferSnapshot{}) {
		type pipelineSnapshotRow struct {
			TMDBID       int    `gorm:"column:tmdb_id"`
			MediaType    string `gorm:"column:media_type"`
			TopLevelJSON string `gorm:"column:top_level_json"`
			FilesJSON    string `gorm:"column:files_json"`
		}
		var rows []pipelineSnapshotRow
		tx := db.Table("share_transfer_snapshots AS s").
			Select("j.tmdb_id, j.media_type, s.top_level_json, s.files_json").
			Joins("JOIN media_pipeline_jobs AS j ON j.id = s.pipeline_job_id").
			Where("j.tmdb_id > 0 AND j.media_type IN ?", []string{"movie", "tv"})
		if wantType != "" {
			tx = tx.Where("j.media_type = ?", wantType)
		}
		if err := tx.Order("s.created_at DESC, s.id DESC").Limit(200).Find(&rows).Error; err == nil && len(rows) > 0 {
			idx.snapshotExactLower = make(map[string]rankedHistoryHint, len(rows)*2)
			idx.snapshotNormTop = make(map[string]rankedHistoryHint, len(rows))
			idx.snapshotNormFile = make(map[string]rankedHistoryHint, len(rows)*2)
			for rank, row := range rows {
				hint := downloadHistoryHint{TMDBID: row.TMDBID, MediaType: row.MediaType}
				if topLevel, err := decodeStringList(row.TopLevelJSON); err == nil {
					for _, top := range topLevel {
						trimmed := strings.Trim(top, "/")
						if trimmed == "" {
							continue
						}
						lower := strings.ToLower(trimmed)
						if _, exists := idx.snapshotExactLower[lower]; !exists {
							idx.snapshotExactLower[lower] = rankedHistoryHint{rank: rank, hint: hint}
						}
						norm := normalizeForMatch(trimmed)
						if norm != "" {
							if _, exists := idx.snapshotNormTop[norm]; !exists {
								idx.snapshotNormTop[norm] = rankedHistoryHint{rank: rank, hint: hint}
							}
						}
					}
				}
				if strings.TrimSpace(row.FilesJSON) != "" {
					var files []shareTransferOriginalFile
					if err := json.Unmarshal([]byte(row.FilesJSON), &files); err == nil {
						for _, f := range files {
							name := strings.TrimSpace(f.Name)
							if name == "" {
								continue
							}
							lower := strings.ToLower(name)
							if _, exists := idx.snapshotExactLower[lower]; !exists {
								idx.snapshotExactLower[lower] = rankedHistoryHint{rank: rank, hint: hint}
							}
							norm := normalizeForMatch(name)
							if norm != "" {
								if _, exists := idx.snapshotNormFile[norm]; !exists {
									idx.snapshotNormFile[norm] = rankedHistoryHint{rank: rank, hint: hint}
								}
							}
						}
					}
				}
			}
		}
	}

	// 2. Preload recent subscription delivery attempts linked to resource candidate title and TMDB media item.
	if migrator.HasTable(&database.SubscriptionAttempt{}) &&
		migrator.HasTable(&database.ResourceCandidate{}) &&
		migrator.HasTable(&database.Subscription{}) &&
		migrator.HasTable(&database.MediaItem{}) {
		type attemptHistoryRow struct {
			TMDBID         int    `gorm:"column:tmdb_id"`
			MediaType      string `gorm:"column:media_type"`
			CandidateTitle string `gorm:"column:candidate_title"`
		}
		var rows []attemptHistoryRow
		tx := db.Table("subscription_attempts AS a").
			Select("m.tmdb_id AS tmdb_id, m.kind AS media_type, c.title AS candidate_title").
			Joins("JOIN subscriptions AS sub ON sub.id = a.subscription_id").
			Joins("JOIN media_items AS m ON m.id = sub.media_item_id").
			Joins("JOIN resource_candidates AS c ON c.id = a.candidate_id").
			Where("m.tmdb_id > 0 AND c.title != '' AND a.status != ?", database.AttemptStatusFailed)
		if wantType != "" {
			tx = tx.Where("m.kind = ?", wantType)
		}
		if err := tx.Order("a.created_at DESC, a.id DESC").Limit(200).Find(&rows).Error; err == nil && len(rows) > 0 {
			idx.attemptTitles = make([]normalizedHistoryTitle, 0, len(rows))
			for _, row := range rows {
				norm := normalizeForMatch(row.CandidateTitle)
				if utf8.RuneCountInString(norm) < 4 {
					continue
				}
				idx.attemptTitles = append(idx.attemptTitles, normalizedHistoryTitle{
					normTitle: norm,
					hint:      downloadHistoryHint{TMDBID: row.TMDBID, MediaType: row.MediaType},
				})
			}
		}
	}

	// 3. Preload legacy download_history table when present.
	if migrator.HasTable("download_history") {
		type downloadHistoryRow struct {
			TMDBID       int    `gorm:"column:tmdb_id"`
			MediaType    string `gorm:"column:media_type"`
			TorrentTitle string `gorm:"column:torrent_title"`
		}
		var rows []downloadHistoryRow
		tx := db.Table("download_history").
			Where("tmdb_id > 0 AND torrent_title != ''")
		if wantType != "" {
			tx = tx.Where("media_type = ?", wantType)
		}
		if err := tx.Order("created_at DESC").Limit(200).Find(&rows).Error; err == nil && len(rows) > 0 {
			idx.legacyTitles = make([]normalizedHistoryTitle, 0, len(rows))
			for _, row := range rows {
				norm := normalizeForMatch(row.TorrentTitle)
				if utf8.RuneCountInString(norm) < 4 {
					continue
				}
				idx.legacyTitles = append(idx.legacyTitles, normalizedHistoryTitle{
					normTitle: norm,
					hint:      downloadHistoryHint{TMDBID: row.TMDBID, MediaType: row.MediaType},
				})
			}
		}
	}
	return idx
}

func (idx *downloadHistoryHintIndex) lookup(fileName string) *downloadHistoryHint {
	if idx == nil {
		return nil
	}
	normalizedFile := normalizeForMatch(fileName)
	baseFile := strings.TrimSpace(filepath.Base(fileName))
	normalizedBase := normalizeForMatch(baseFile)
	fileRunes := utf8.RuneCountInString(normalizedFile)
	baseRunes := utf8.RuneCountInString(normalizedBase)
	if fileRunes < 4 && baseRunes < 4 {
		return nil
	}

	// 1. O(1) snapshot lookup preserving most-recent row precedence.
	bestRank := -1
	var bestHint downloadHistoryHint
	consider := func(entry rankedHistoryHint, ok bool) {
		if !ok {
			return
		}
		if bestRank < 0 || entry.rank < bestRank {
			bestRank = entry.rank
			bestHint = entry.hint
		}
	}
	if len(idx.snapshotExactLower) > 0 {
		if entry, ok := idx.snapshotExactLower[strings.ToLower(baseFile)]; ok {
			consider(entry, true)
		}
		if entry, ok := idx.snapshotNormTop[normalizedBase]; ok {
			consider(entry, true)
		}
		if entry, ok := idx.snapshotNormTop[normalizedFile]; ok {
			consider(entry, true)
		}
		if entry, ok := idx.snapshotNormFile[normalizedBase]; ok {
			consider(entry, true)
		}
		if bestRank >= 0 {
			h := bestHint
			return &h
		}
	}

	// 2. Pre-normalized subscription attempt titles.
	if fileRunes >= 4 {
		for _, entry := range idx.attemptTitles {
			if strings.Contains(normalizedFile, entry.normTitle) || (fileRunes >= 8 && strings.Contains(entry.normTitle, normalizedFile)) {
				h := entry.hint
				return &h
			}
		}
		// 3. Pre-normalized legacy download_history titles.
		for _, entry := range idx.legacyTitles {
			if strings.Contains(normalizedFile, entry.normTitle) || (fileRunes >= 8 && strings.Contains(entry.normTitle, normalizedFile)) {
				h := entry.hint
				return &h
			}
		}
	}
	return nil
}

func (s *Service) lookupDownloadHistoryHint(fileName, mediaType string) *downloadHistoryHint {
	return s.lookupDownloadHistoryHintCtx(context.Background(), fileName, mediaType)
}

func (s *Service) lookupDownloadHistoryHintCtx(ctx context.Context, fileName, mediaType string) *downloadHistoryHint {
	if s == nil || s.store == nil || s.store.DB == nil {
		return nil
	}
	wantType := normalizedMediaType(mediaType)
	normalizedFile := normalizeForMatch(fileName)
	baseFile := strings.TrimSpace(filepath.Base(fileName))
	normalizedBase := normalizeForMatch(baseFile)
	if utf8.RuneCountInString(normalizedFile) < 4 && utf8.RuneCountInString(normalizedBase) < 4 {
		return nil
	}

	if runCache := organizerRunCacheFromContext(ctx); runCache != nil {
		runCache.mu.Lock()
		idx, ok := runCache.historyByType[wantType]
		runCache.mu.Unlock()
		if !ok {
			loaded := s.loadDownloadHistoryHintIndex(wantType)
			runCache.mu.Lock()
			if existing, exists := runCache.historyByType[wantType]; exists {
				idx = existing
			} else {
				runCache.historyByType[wantType] = loaded
				idx = loaded
			}
			runCache.mu.Unlock()
		}
		return idx.lookup(fileName)
	}
	return s.loadDownloadHistoryHintIndex(wantType).lookup(fileName)
}

func titleMatchesFileName(rawTitle, normalizedFile string) bool {
	fileRunes := utf8.RuneCountInString(normalizedFile)
	if fileRunes < 4 {
		return false
	}
	normalizedTitle := normalizeForMatch(rawTitle)
	if utf8.RuneCountInString(normalizedTitle) < 4 {
		return false
	}
	return strings.Contains(normalizedFile, normalizedTitle) || (fileRunes >= 8 && strings.Contains(normalizedTitle, normalizedFile))
}

func snapshotRowMatchesFile(topLevelJSON, filesJSON, baseFile, normalizedBase, normalizedFile string) bool {
	if topLevel, err := decodeStringList(topLevelJSON); err == nil {
		for _, top := range topLevel {
			trimmed := strings.Trim(top, "/")
			if trimmed == "" {
				continue
			}
			if strings.EqualFold(trimmed, baseFile) || normalizeForMatch(trimmed) == normalizedBase || normalizeForMatch(trimmed) == normalizedFile {
				return true
			}
		}
	}
	if strings.TrimSpace(filesJSON) != "" {
		var files []shareTransferOriginalFile
		if err := json.Unmarshal([]byte(filesJSON), &files); err == nil {
			for _, f := range files {
				name := strings.TrimSpace(f.Name)
				if name == "" {
					continue
				}
				if strings.EqualFold(name, baseFile) || normalizeForMatch(name) == normalizedBase {
					return true
				}
			}
		}
	}
	return false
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
			return nil, fmt.Errorf("按订阅 TMDB ID 获取媒体信息失败: %w", err)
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
		match.Confidence = ConfidenceLocked
		return match, nil
	}
	if s.store != nil && s.store.DB != nil && s.store.OrganizerCorrections != nil {
		if corrs, corrErr := s.store.FindOrganizerCorrections(normalizedTMDBTitle(title), year, mediaType); corrErr == nil && len(corrs) > 0 {
			for _, corr := range corrs {
				if corr.CorrectedTMDBID > 0 {
					if match, err := tmdb.GetByID(ctx, mediaType, corr.CorrectedTMDBID); err == nil {
						match.Confidence = ConfidenceCorrection
						s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.match_correction").
							Narrative("命中人工纠错记忆：将「%s」直接关联为《%s》（TMDB #%d）", title, match.Title, match.ID).
							Group("识别",
								hexlog.F("原始标题", fmt.Sprintf("%s (%d)", title, year)),
								hexlog.F("目标作品", match.Title),
								hexlog.Mono("TMDB", fmt.Sprintf("#%d", match.ID)),
							))
						return match, nil
					}
				}
			}
		}
	}
	if hint == nil && s.store != nil && s.store.DB != nil {
		if dbHint := s.lookupDownloadHistoryHintCtx(ctx, fileName, mediaType); dbHint != nil {
			match, err := tmdb.GetByID(ctx, dbHint.MediaType, dbHint.TMDBID)
			if err == nil {
				match.Confidence = ConfidenceHistory
				mediaTypeLabel := "电影"
				if strings.EqualFold(dbHint.MediaType, "tv") {
					mediaTypeLabel = "剧集"
				}
				s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.match_history").
					Narrative("命中下载历史记录：「%s」已直接绑定为%s（TMDB #%d）", fileName, mediaTypeLabel, dbHint.TMDBID).
					Group("识别",
						hexlog.Mono("文件名", fileName),
						hexlog.F("类型", mediaTypeLabel),
						hexlog.Mono("TMDB", fmt.Sprintf("#%d", dbHint.TMDBID)),
					))
				return match, nil
			}
		}
	}
	var match *TMDBMatch
	var err error
	if mediaType == "tv" {
		match, err = tmdb.SearchTV(ctx, title, year)
	} else {
		alternateTitle := ""
		if len(alternateTitles) > 0 {
			alternateTitle = alternateTitles[0]
		}
		match, err = tmdb.SearchParsedMovie(ctx, ParsedName{Title: title, AlternateTitle: alternateTitle, Year: year})
	}
	if err == nil && match != nil {
		if match.Confidence == "" {
			match.Confidence = inferMatchConfidence(match, title, year)
		}
		return match, nil
	}
	if hasCJKChar(title) {
		if fallback := s.resolveWithDoubanFallback(ctx, tmdb, mediaType, title, year); fallback != nil {
			return fallback, nil
		}
	}
	return match, err
}

func (s *Service) resolveWithDoubanFallback(ctx context.Context, tmdb *TMDBClient, mediaType, title string, year int) *TMDBMatch {
	douban := s.getDoubanClient()
	subj, err := douban.SearchSubject(ctx, title, mediaType)
	if err != nil || subj == nil {
		return nil
	}
	searchYear := year
	if searchYear <= 0 && subj.Year > 0 {
		searchYear = subj.Year
	}
	for _, candidate := range []string{subj.OriginalTitle, subj.Title} {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || normalizedTMDBTitle(candidate) == normalizedTMDBTitle(title) {
			continue
		}
		var m *TMDBMatch
		var searchErr error
		if mediaType == "tv" {
			m, searchErr = tmdb.SearchTV(ctx, candidate, searchYear)
		} else {
			m, searchErr = tmdb.SearchMovie(ctx, candidate, searchYear)
		}
		if searchErr == nil && m != nil {
			m.Confidence = ConfidenceDoubanFallback
			s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.match_douban").
				Narrative("通过豆瓣辅助消歧成功将「%s」识别为《%s》（TMDB #%d）", title, firstNonEmptyOrg(m.Title, candidate), m.ID).
				Group("识别",
					hexlog.F("原标题", title),
					hexlog.F("豆瓣候选题名", fmt.Sprintf("%s (%d)", candidate, searchYear)),
					hexlog.Mono("TMDB", fmt.Sprintf("#%d", m.ID)),
				))
			return m
		}
	}
	return nil
}

func (s *Service) recordManualCorrection(record *database.OrganizerRecord, parsed ParsedName, match *TMDBMatch) {
	if s == nil || s.store == nil || s.store.DB == nil || record == nil || match == nil || match.ID <= 0 {
		return
	}
	if s.store.OrganizerRecords != nil {
		_ = s.store.OrganizerRecords.UpsertMeta(s.store.DB, record.ID, ConfidenceLocked, "")
	}
	if s.store.OrganizerCorrections != nil && record.TMDBID != match.ID {
		normTitle := normalizedTMDBTitle(parsed.Title)
		if normTitle == "" {
			normTitle = normalizedTMDBTitle(record.OriginalName)
		}
		_ = s.store.UpsertOrganizerCorrection(&database.OrganizerCorrection{
			NormalizedTitle: normTitle,
			MediaYear:       parsed.Year,
			MediaType:       match.Type,
			BadTMDBID:       record.TMDBID,
			CorrectedTMDBID: match.ID,
			CorrectedTitle:  match.Title,
		})
	}
}
