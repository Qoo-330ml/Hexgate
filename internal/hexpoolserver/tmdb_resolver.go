package hexpoolserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	neturl "net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultTMDBResolverDelay = 220 * time.Millisecond
	tmdbSearchMatchedTTL     = 30 * 24 * time.Hour
	tmdbSearchNotFoundTTL    = 7 * 24 * time.Hour
	tmdbSearchErrorTTL       = 15 * time.Minute
)

type tmdbSearchKey struct {
	MediaType string
	NormTitle string
	TMDBYear  int
}

type tmdbSearchNoYearKey struct {
	MediaType string
	NormTitle string
}

type unmatchedTitleGroup struct {
	MediaType string `gorm:"column:norm_type"`
	RawTitle  string `gorm:"column:tmdb_title"`
	TMDBYear  int    `gorm:"column:tmdb_year"`
	FileCount int64  `gorm:"column:cnt"`
}

type tmdbSearchResultItem struct {
	ID            int     `json:"id"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title"`
	ReleaseDate   string  `json:"release_date"`
	Name          string  `json:"name"`
	OriginalName  string  `json:"original_name"`
	FirstAirDate  string  `json:"first_air_date"`
	PosterPath    string  `json:"poster_path"`
	BackdropPath  string  `json:"backdrop_path"`
	Overview      string  `json:"overview"`
	VoteAverage   float64 `json:"vote_average"`
	VoteCount     int     `json:"vote_count"`
	Popularity    float64 `json:"popularity"`
}

func normalizeSearchTitle(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	return strings.ToLower(strings.Join(fields, " "))
}

var videoFileExts = map[string]struct{}{
	".mkv": {}, ".mp4": {}, ".avi": {}, ".ts": {}, ".m2ts": {},
	".mov": {}, ".rmvb": {}, ".flv": {}, ".wmv": {}, ".webm": {}, ".iso": {},
}

func cleanTMDBSearchQuery(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(s))
	if _, isVideo := videoFileExts[ext]; isVideo {
		s = strings.TrimSpace(s[:len(s)-len(ext)])
	}
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func comparableTitleKey(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isTMDBSearchCacheFresh(entry *GatewayTMDBSearchCache, now time.Time) bool {
	if entry == nil || entry.FetchedAt.IsZero() {
		return false
	}
	age := now.Sub(entry.FetchedAt)
	switch entry.Status {
	case "matched":
		return age < tmdbSearchMatchedTTL
	case "not_found":
		return age < tmdbSearchNotFoundTTL
	case "error":
		return age < tmdbSearchErrorTTL
	default:
		return false
	}
}

func (s *Server) isTMDBResolverRunning() bool {
	s.tmdbResolverMu.Lock()
	running := s.tmdbResolverRunning
	s.tmdbResolverMu.Unlock()
	return running
}

func (s *Server) setTMDBResolverRunning(v bool) {
	s.tmdbResolverMu.Lock()
	s.tmdbResolverRunning = v
	s.tmdbResolverMu.Unlock()
}

func (s *Server) triggerTMDBResolver(resetErrors bool) {
	if resetErrors && s.db != nil {
		_ = s.db.Where("status = ?", "error").Delete(&GatewayTMDBSearchCache{}).Error
	}
	if s.tmdbResolverWakeCh == nil {
		return
	}
	select {
	case s.tmdbResolverWakeCh <- struct{}{}:
	default:
	}
}

func (s *Server) queryTMDBResolverStats() (unmatchedFiles, unmatchedTitles, matched, notFound, errCnt int64) {
	if s.db == nil {
		return 0, 0, 0, 0, 0
	}
	s.db.Model(&GatewayResource{}).Where("tmdb_id <= 0").Count(&unmatchedFiles)
	s.db.Raw(`
		SELECT COUNT(*) FROM (
			SELECT ` + normalizedMediaTypeSQL("r") + ` AS norm_type, r.tmdb_title, r.tmdb_year
			FROM hexpool_resources AS r
			WHERE r.tmdb_id <= 0 AND TRIM(r.tmdb_title) != ''
			GROUP BY norm_type, r.tmdb_title, r.tmdb_year
		)
	`).Scan(&unmatchedTitles)

	type statusCnt struct {
		Status string `gorm:"column:status"`
		Cnt    int64  `gorm:"column:cnt"`
	}
	var rows []statusCnt
	_ = s.db.Model(&GatewayTMDBSearchCache{}).
		Select("status, COUNT(*) AS cnt").
		Group("status").
		Scan(&rows).Error
	for _, r := range rows {
		switch r.Status {
		case "matched":
			matched = r.Cnt
		case "not_found":
			notFound = r.Cnt
		case "error":
			errCnt = r.Cnt
		}
	}
	return unmatchedFiles, unmatchedTitles, matched, notFound, errCnt
}

// lookupInheritedTMDBIDForUpsert performs a fast O(log N) lookup for a single incoming
// unmatched resource during handleBatchUpsert, checking cached search matches first
// and then exact (tmdb_title, tmdb_year) matches in hexpool_resources.
func (s *Server) lookupInheritedTMDBIDForUpsert(mediaType, rawTitle string, tmdbYear int) int {
	if s.db == nil {
		return 0
	}
	normTitle := normalizeSearchTitle(rawTitle)
	if normTitle == "" {
		return 0
	}
	mediaType = normalizeMediaType(mediaType, 0, 0)

	// 1. Check search cache (exact unique index hit).
	var cached GatewayTMDBSearchCache
	if err := s.db.Where("media_type = ? AND norm_title = ? AND tmdb_year = ? AND status = ? AND tmdb_id > 0",
		mediaType, normTitle, tmdbYear, "matched").First(&cached).Error; err == nil && cached.TMDBID > 0 {
		return cached.TMDBID
	}

	// 2. Check existing matched resources via (tmdb_title, tmdb_year, tmdb_id) composite index.
	type idRow struct {
		TMDBID int `gorm:"column:tmdb_id"`
	}
	var ids []idRow
	if tmdbYear > 0 {
		_ = s.db.Raw(`
			SELECT DISTINCT tmdb_id
			FROM hexpool_resources
			WHERE tmdb_title = ? AND tmdb_year = ? AND tmdb_id > 0 AND `+normalizedMediaTypeSQL("")+` = ?
			LIMIT 2
		`, strings.TrimSpace(rawTitle), tmdbYear, mediaType).Scan(&ids).Error
		if len(ids) == 1 && ids[0].TMDBID > 0 {
			return ids[0].TMDBID
		}
	}
	return 0
}

// inheritMatchedTMDBIDs backfills tmdb_id for unmatched resources that share the exact
// (media_type, normalized title, year) with either an already-matched resource in
// hexpool_resources or a previously matched entry in hexpool_tmdb_search_cache.
// For year == 0 unmatched rows, it only inherits when the title uniquely maps to a single
// TMDB ID across the pool, preventing remakes with different years from being merged.
func (s *Server) inheritMatchedTMDBIDs(ctx context.Context) (updatedFiles int64, updatedGroups int64) {
	if s.db == nil {
		return 0, 0
	}
	type knownRow struct {
		NormType  string `gorm:"column:norm_type"`
		TMDBTitle string `gorm:"column:tmdb_title"`
		TMDBYear  int    `gorm:"column:tmdb_year"`
		TMDBID    int    `gorm:"column:tmdb_id"`
	}
	var knownRows []knownRow
	if err := s.db.Raw(`
		SELECT ` + normalizedMediaTypeSQL("r") + ` AS norm_type, r.tmdb_title, r.tmdb_year, r.tmdb_id
		FROM hexpool_resources AS r
		WHERE r.tmdb_id > 0 AND TRIM(r.tmdb_title) != ''
		GROUP BY norm_type, r.tmdb_title, r.tmdb_year, r.tmdb_id
	`).Scan(&knownRows).Error; err != nil {
		return 0, 0
	}

	// exactMap: (type, normTitle, year) -> set of candidate tmdb_ids.
	// Only unambiguous (single tmdb_id) mappings are inherited automatically.
	exactCandidates := make(map[tmdbSearchKey]map[int]struct{}, len(knownRows))
	noYearCandidates := make(map[tmdbSearchNoYearKey]map[int]struct{}, len(knownRows))

	addCandidate := func(mediaType, rawTitle string, year, tmdbID int) {
		norm := normalizeSearchTitle(rawTitle)
		if norm == "" || tmdbID <= 0 {
			return
		}
		ek := tmdbSearchKey{MediaType: mediaType, NormTitle: norm, TMDBYear: year}
		if exactCandidates[ek] == nil {
			exactCandidates[ek] = make(map[int]struct{}, 1)
		}
		exactCandidates[ek][tmdbID] = struct{}{}

		nk := tmdbSearchNoYearKey{MediaType: mediaType, NormTitle: norm}
		if noYearCandidates[nk] == nil {
			noYearCandidates[nk] = make(map[int]struct{}, 1)
		}
		noYearCandidates[nk][tmdbID] = struct{}{}
	}

	for _, kr := range knownRows {
		addCandidate(kr.NormType, kr.TMDBTitle, kr.TMDBYear, kr.TMDBID)
	}

	// Also incorporate previously matched search cache entries.
	var cachedMatches []GatewayTMDBSearchCache
	_ = s.db.Where("status = ? AND tmdb_id > 0", "matched").Find(&cachedMatches).Error
	for _, cm := range cachedMatches {
		mt := normalizeMediaType(cm.MediaType, 0, 0)
		ek := tmdbSearchKey{MediaType: mt, NormTitle: cm.NormTitle, TMDBYear: cm.TMDBYear}
		if exactCandidates[ek] == nil {
			exactCandidates[ek] = make(map[int]struct{}, 1)
		}
		exactCandidates[ek][cm.TMDBID] = struct{}{}
	}

	exactMap := make(map[tmdbSearchKey]int, len(exactCandidates))
	for k, idSet := range exactCandidates {
		if len(idSet) == 1 {
			for id := range idSet {
				exactMap[k] = id
			}
		}
	}
	noYearMap := make(map[tmdbSearchNoYearKey]int, len(noYearCandidates))
	for k, idSet := range noYearCandidates {
		if len(idSet) == 1 {
			for id := range idSet {
				noYearMap[k] = id
			}
		}
	}
	if len(exactMap) == 0 && len(noYearMap) == 0 {
		return 0, 0
	}

	var unmatched []unmatchedTitleGroup
	if err := s.db.Raw(`
		SELECT ` + normalizedMediaTypeSQL("r") + ` AS norm_type, r.tmdb_title, r.tmdb_year, COUNT(*) AS cnt
		FROM hexpool_resources AS r
		WHERE r.tmdb_id <= 0 AND TRIM(r.tmdb_title) != ''
		GROUP BY norm_type, r.tmdb_title, r.tmdb_year
	`).Scan(&unmatched).Error; err != nil {
		return 0, 0
	}

	type pendingUpdate struct {
		group  unmatchedTitleGroup
		tmdbID int
	}
	var updates []pendingUpdate
	for _, u := range unmatched {
		norm := normalizeSearchTitle(u.RawTitle)
		if norm == "" {
			continue
		}
		ek := tmdbSearchKey{MediaType: u.MediaType, NormTitle: norm, TMDBYear: u.TMDBYear}
		if id, ok := exactMap[ek]; ok && id > 0 {
			updates = append(updates, pendingUpdate{group: u, tmdbID: id})
			continue
		}
		if u.TMDBYear == 0 {
			nk := tmdbSearchNoYearKey{MediaType: u.MediaType, NormTitle: norm}
			if id, ok := noYearMap[nk]; ok && id > 0 {
				updates = append(updates, pendingUpdate{group: u, tmdbID: id})
			}
		}
	}
	if len(updates) == 0 {
		return 0, 0
	}

	const txBatchSize = 50
	now := time.Now().UTC()
	normCond := normalizedMediaTypeSQL("")
	for start := 0; start < len(updates); start += txBatchSize {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		end := start + txBatchSize
		if end > len(updates) {
			end = len(updates)
		}
		batch := updates[start:end]
		_ = s.db.Transaction(func(tx *gorm.DB) error {
			for _, u := range batch {
				res := tx.Exec(`
					UPDATE hexpool_resources
					SET tmdb_id = ?, updated_at = ?
					WHERE tmdb_title = ?
						AND tmdb_year = ?
						AND tmdb_id <= 0
						AND `+normCond+` = ?
				`, u.tmdbID, now, u.group.RawTitle, u.group.TMDBYear, u.group.MediaType)
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected > 0 {
					updatedFiles += res.RowsAffected
					updatedGroups++
				}
			}
			return nil
		})
	}

	if updatedFiles > 0 {
		s.tmdbResolverInherited.Add(updatedFiles)
		log.Printf("[HexPool][TMDB] 本地同名继承完成: 归整 %d 部作品，共 %d 个文件", updatedGroups, updatedFiles)
	}
	return updatedFiles, updatedGroups
}

func (s *Server) runTMDBResolverWorker(ctx context.Context) {
	// Always perform one fast local same-title inheritance pass on startup (zero network).
	_, _ = s.inheritMatchedTMDBIDs(ctx)

	// If TMDB is already configured on boot, hydrate any missing/error posters and kick resolution.
	if s.isTMDBConfigured() {
		s.enqueueMissingTMDBTitles(false, tmdbSyncQueueBufferSize)
		s.triggerTMDBResolver(false)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.tmdbResolverWakeCh:
			s.runTMDBResolverSweep(ctx)
		}
	}
}

func (s *Server) runTMDBResolverSweep(ctx context.Context) {
	s.setTMDBResolverRunning(true)
	defer s.setTMDBResolverRunning(false)

	// Phase 1: Instant local inheritance + cached search matches.
	_, _ = s.inheritMatchedTMDBIDs(ctx)

	if !s.isTMDBConfigured() {
		return
	}

	// Phase 2: Query distinct unmatched title groups, prioritizing year > 0 and highest file count.
	var groups []unmatchedTitleGroup
	if err := s.db.Raw(`
		SELECT ` + normalizedMediaTypeSQL("r") + ` AS norm_type, r.tmdb_title, r.tmdb_year, COUNT(*) AS cnt
		FROM hexpool_resources AS r
		WHERE r.tmdb_id <= 0 AND TRIM(r.tmdb_title) != ''
		GROUP BY norm_type, r.tmdb_title, r.tmdb_year
		ORDER BY (CASE WHEN r.tmdb_year > 0 THEN 0 ELSE 1 END) ASC, cnt DESC
	`).Scan(&groups).Error; err != nil || len(groups) == 0 {
		return
	}

	// Load existing search cache once into memory to skip fresh entries in O(1).
	now := time.Now().UTC()
	var cacheRows []GatewayTMDBSearchCache
	_ = s.db.Find(&cacheRows).Error
	cacheMap := make(map[tmdbSearchKey]GatewayTMDBSearchCache, len(cacheRows))
	for _, r := range cacheRows {
		k := tmdbSearchKey{
			MediaType: normalizeMediaType(r.MediaType, 0, 0),
			NormTitle: r.NormTitle,
			TMDBYear:  r.TMDBYear,
		}
		cacheMap[k] = r
	}

	seenKeys := make(map[tmdbSearchKey]struct{}, len(groups))
	delay := s.tmdbResolverDelay
	resolvedTitlesThisSweep := 0

	for _, g := range groups {
		if ctx.Err() != nil || !s.isTMDBConfigured() {
			return
		}
		normTitle := normalizeSearchTitle(g.RawTitle)
		if normTitle == "" {
			continue
		}
		key := tmdbSearchKey{
			MediaType: g.MediaType,
			NormTitle: normTitle,
			TMDBYear:  g.TMDBYear,
		}

		// If a previous item in this same sweep resolved this normalized key (differing only in casing/spaces),
		// apply directly without calling TMDB again.
		if cached, ok := cacheMap[key]; ok {
			if cached.Status == "matched" && cached.TMDBID > 0 {
				if n := s.applyResolvedTMDBID(g.MediaType, g.RawTitle, g.TMDBYear, cached.TMDBID); n > 0 {
					s.tmdbResolverResolved.Add(n)
				}
				continue
			}
			if isTMDBSearchCacheFresh(&cached, now) {
				continue
			}
		}
		if _, dup := seenKeys[key]; dup {
			continue
		}
		seenKeys[key] = struct{}{}

		reqCtx, cancel := context.WithTimeout(ctx, defaultTMDBTimeout)
		entry, matchedItem, err := s.searchAndResolveTMDBTitle(reqCtx, g.MediaType, g.RawTitle, g.TMDBYear)
		cancel()

		if entry != nil {
			cacheMap[key] = *entry
			if entry.Status == "matched" && entry.TMDBID > 0 {
				n := s.applyResolvedTMDBID(g.MediaType, g.RawTitle, g.TMDBYear, entry.TMDBID)
				if n > 0 {
					s.tmdbResolverResolved.Add(n)
					resolvedTitlesThisSweep++
				}
				if matchedItem != nil {
					s.hydrateTMDBCacheFromSearch(g.MediaType, matchedItem)
				}
			}
		}
		_ = err

		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}

	if resolvedTitlesThisSweep > 0 {
		log.Printf("[HexPool][TMDB] 后台反查完成一轮: 新匹配 %d 部作品", resolvedTitlesThisSweep)
	}
}

func (s *Server) applyResolvedTMDBID(mediaType, rawTitle string, tmdbYear, tmdbID int) int64 {
	if s.db == nil || tmdbID <= 0 {
		return 0
	}
	res := s.db.Exec(`
		UPDATE hexpool_resources
		SET tmdb_id = ?, updated_at = ?
		WHERE tmdb_title = ?
			AND tmdb_year = ?
			AND tmdb_id <= 0
			AND `+normalizedMediaTypeSQL("")+` = ?
	`, tmdbID, time.Now().UTC(), rawTitle, tmdbYear, normalizeMediaType(mediaType, 0, 0))
	if res.Error != nil {
		return 0
	}
	return res.RowsAffected
}

func (s *Server) hydrateTMDBCacheFromSearch(mediaType string, item *tmdbSearchResultItem) {
	if s.db == nil || item == nil || item.ID <= 0 {
		return
	}
	mediaType = normalizeMediaType(mediaType, 0, 0)
	var existing GatewayTMDBCache
	if err := s.db.Where("media_type = ? AND tmdb_id = ?", mediaType, item.ID).First(&existing).Error; err == nil {
		if existing.Status == "ok" && isTMDBCacheFresh(&existing, time.Now().UTC()) && existing.PosterPath != "" {
			return
		}
	}
	now := time.Now().UTC()
	entry := GatewayTMDBCache{
		MediaType:    mediaType,
		TMDBID:       item.ID,
		PosterPath:   strings.TrimSpace(item.PosterPath),
		BackdropPath: strings.TrimSpace(item.BackdropPath),
		Overview:     strings.TrimSpace(item.Overview),
		VoteAverage:  item.VoteAverage,
		Status:       "ok",
		LastError:    "",
		FetchedAt:    now,
		UpdatedAt:    now,
	}
	if mediaType == "tv" {
		entry.Title = strings.TrimSpace(item.Name)
		entry.OriginalTitle = strings.TrimSpace(item.OriginalName)
		entry.Year = parseYearFromDate(item.FirstAirDate)
	} else {
		entry.Title = strings.TrimSpace(item.Title)
		entry.OriginalTitle = strings.TrimSpace(item.OriginalTitle)
		entry.Year = parseYearFromDate(item.ReleaseDate)
	}
	s.saveTMDBCacheEntry(&entry)
}

func (s *Server) saveTMDBSearchCacheEntry(entry *GatewayTMDBSearchCache) {
	if s.db == nil || entry == nil {
		return
	}
	_ = s.db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "media_type"}, {Name: "norm_title"}, {Name: "tmdb_year"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"raw_title", "tmdb_id", "matched_title", "status", "last_error", "fetched_at", "updated_at",
		}),
	}).Create(entry).Error
}

func (s *Server) doTMDBSearchRequest(ctx context.Context, cfg tmdbConfig, cli *http.Client, mediaType, query string, year int) ([]tmdbSearchResultItem, error) {
	endpoint := fmt.Sprintf("%s/search/%s", normalizeTMDBAPIBase(cfg.APIBase), mediaType)
	u, err := neturl.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("query", query)
	q.Set("language", "zh-CN")
	q.Set("include_adult", "false")
	if year > 0 {
		if mediaType == "tv" {
			q.Set("first_air_date_year", strconv.Itoa(year))
		} else {
			q.Set("year", strconv.Itoa(year))
		}
	}

	attempt := 0
	for {
		attempt++
		reqURL := *u
		reqQ := neturl.Values{}
		for k, vs := range q {
			reqQ[k] = append([]string(nil), vs...)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
		if err != nil {
			return nil, err
		}
		applyTMDBAuth(req, reqQ, cfg.APIKey)
		reqURL.RawQuery = reqQ.Encode()
		req.URL = &reqURL
		req.Header.Set("Accept", "application/json")

		resp, err := cli.Do(req)
		if err != nil {
			return nil, errors.New(sanitizeTMDBError(err.Error(), cfg.APIKey))
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests && attempt == 1 {
			waitSec := 2
			if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
				if parsed, perr := strconv.Atoi(ra); perr == nil && parsed > 0 {
					waitSec = parsed
					if waitSec > 10 {
						waitSec = 10
					}
				}
			}
			timer := time.NewTimer(time.Duration(waitSec) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncateStr(sanitizeTMDBError(strings.TrimSpace(string(body)), cfg.APIKey), 180))
		}

		var payload struct {
			Results []tmdbSearchResultItem `json:"results"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("decode search json: %w", err)
		}
		return payload.Results, nil
	}
}

func intAbs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func pickBestTMDBSearchResult(mediaType, query string, targetYear int, results []tmdbSearchResultItem, yearFiltered bool) *tmdbSearchResultItem {
	if len(results) == 0 {
		return nil
	}
	queryKey := comparableTitleKey(query)
	if queryKey == "" {
		return nil
	}

	bestIdx := -1
	bestScore := -1

	for i := range results {
		r := &results[i]
		if r.ID <= 0 {
			continue
		}
		var title, origTitle string
		var rYear int
		if mediaType == "tv" {
			title = strings.TrimSpace(r.Name)
			origTitle = strings.TrimSpace(r.OriginalName)
			rYear = parseYearFromDate(r.FirstAirDate)
		} else {
			title = strings.TrimSpace(r.Title)
			origTitle = strings.TrimSpace(r.OriginalTitle)
			rYear = parseYearFromDate(r.ReleaseDate)
		}

		tKey := comparableTitleKey(title)
		oKey := comparableTitleKey(origTitle)

		titleScore := 0
		if (tKey != "" && tKey == queryKey) || (oKey != "" && oKey == queryKey) {
			titleScore = 100
		} else {
			checkContains := func(a, b string) bool {
				if a == "" || b == "" {
					return false
				}
				shorter, longer := a, b
				if len(shorter) > len(longer) {
					shorter, longer = longer, shorter
				}
				if len([]rune(shorter)) < 2 {
					return false
				}
				if len([]rune(shorter))*2 < len([]rune(longer)) {
					return false
				}
				return strings.Contains(longer, shorter)
			}
			if checkContains(queryKey, tKey) || checkContains(queryKey, oKey) {
				titleScore = 60
			}
		}

		if targetYear > 0 {
			if rYear <= 0 {
				continue
			}
			diff := intAbs(rYear - targetYear)
			if diff > 1 {
				continue
			}
			yearScore := 30
			if diff == 0 {
				yearScore = 50
			}
			// Accept either strong title similarity + year within ±1,
			// or top TMDB alias match (e.g. "海贼王" -> "航海王") with exact year when yearFiltered.
			accepted := (titleScore >= 60) || (i == 0 && diff == 0 && yearFiltered) || (i == 0 && diff == 1 && len(results) <= 3 && r.VoteCount >= 10)
			if !accepted {
				continue
			}
			score := titleScore*10 + yearScore*5 - i*3
			if r.PosterPath != "" {
				score += 5
			}
			if score > bestScore {
				bestScore = score
				bestIdx = i
			}
		} else {
			// Without a target year, require exact normalized title match to avoid false positives on non-TMDB clips.
			if titleScore < 100 {
				continue
			}
			score := 1000 - i*5
			if r.PosterPath != "" {
				score += 20
			}
			if r.VoteCount > 0 {
				score += 10
			}
			if score > bestScore {
				bestScore = score
				bestIdx = i
			}
		}
	}

	if bestIdx < 0 {
		return nil
	}
	chosen := results[bestIdx]
	return &chosen
}

func (s *Server) searchAndResolveTMDBTitle(ctx context.Context, mediaType, rawTitle string, tmdbYear int) (*GatewayTMDBSearchCache, *tmdbSearchResultItem, error) {
	mediaType = normalizeMediaType(mediaType, 0, 0)
	normTitle := normalizeSearchTitle(rawTitle)
	now := time.Now().UTC()
	entry := &GatewayTMDBSearchCache{
		MediaType: mediaType,
		NormTitle: normTitle,
		RawTitle:  strings.TrimSpace(rawTitle),
		TMDBYear:  tmdbYear,
		FetchedAt: now,
		UpdatedAt: now,
	}

	query := cleanTMDBSearchQuery(rawTitle)
	if query == "" {
		entry.Status = "not_found"
		entry.LastError = "标题为空"
		s.saveTMDBSearchCacheEntry(entry)
		return entry, nil, nil
	}

	cfg := s.currentTMDBConfig()
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, nil, errors.New("TMDB API Key 未配置")
	}
	cli, err := s.buildTMDBHTTPClient(cfg.Proxy)
	if err != nil {
		return nil, nil, err
	}

	results, err := s.doTMDBSearchRequest(ctx, cfg, cli, mediaType, query, tmdbYear)
	if err != nil {
		entry.Status = "error"
		entry.LastError = truncateStr(sanitizeTMDBError(err.Error(), cfg.APIKey), 240)
		s.saveTMDBSearchCacheEntry(entry)
		return entry, nil, err
	}

	chosen := pickBestTMDBSearchResult(mediaType, query, tmdbYear, results, tmdbYear > 0)

	// If year-filtered query returned no match, retry once without year filter to handle ±1 year offset.
	if chosen == nil && tmdbYear > 0 && len(results) == 0 {
		fallbackResults, ferr := s.doTMDBSearchRequest(ctx, cfg, cli, mediaType, query, 0)
		if ferr == nil {
			chosen = pickBestTMDBSearchResult(mediaType, query, tmdbYear, fallbackResults, false)
		}
	}

	if chosen == nil {
		entry.Status = "not_found"
		entry.LastError = "TMDB 未找到匹配作品"
		s.saveTMDBSearchCacheEntry(entry)
		return entry, nil, nil
	}

	entry.TMDBID = chosen.ID
	if mediaType == "tv" {
		entry.MatchedTitle = strings.TrimSpace(chosen.Name)
	} else {
		entry.MatchedTitle = strings.TrimSpace(chosen.Title)
	}
	entry.Status = "matched"
	entry.LastError = ""
	s.saveTMDBSearchCacheEntry(entry)
	return entry, chosen, nil
}

func (s *Server) handleAdminResolveUnmatchedTMDB(c *gin.Context) {
	var req struct {
		RetryErrors   bool `json:"retry_errors"`
		RetryNotFound bool `json:"retry_not_found"`
	}
	req.RetryErrors = true
	_ = c.ShouldBindJSON(&req)

	// Always run local same-title inheritance immediately (even without TMDB API key).
	inheritedFiles, inheritedGroups := s.inheritMatchedTMDBIDs(c.Request.Context())

	if !s.isTMDBConfigured() {
		view := s.buildTMDBSettingsView()
		msg := fmt.Sprintf("本地同名继承归整 %d 部（%d 个文件）；配置 TMDB API Key 后可自动联网反查其余未识别片源", inheritedGroups, inheritedFiles)
		c.JSON(http.StatusOK, gin.H{
			"inherited_files":  inheritedFiles,
			"inherited_groups": inheritedGroups,
			"started":          false,
			"settings":         view,
			"message":          msg,
		})
		return
	}

	if req.RetryErrors {
		_ = s.db.Where("status = ?", "error").Delete(&GatewayTMDBSearchCache{}).Error
	}
	if req.RetryNotFound {
		_ = s.db.Where("status = ?", "not_found").Delete(&GatewayTMDBSearchCache{}).Error
	}
	s.triggerTMDBResolver(false)

	view := s.buildTMDBSettingsView()
	msg := fmt.Sprintf("已启动后台 TMDB 识别（本地继承 %d 个文件，剩余待识别片名 %d 部）", inheritedFiles, view.UnmatchedTitles)
	c.JSON(http.StatusOK, gin.H{
		"inherited_files":  inheritedFiles,
		"inherited_groups": inheritedGroups,
		"started":          true,
		"settings":         view,
		"message":          msg,
	})
}
