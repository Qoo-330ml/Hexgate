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
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultTMDBResolverDelay   = 220 * time.Millisecond
	tmdbSearchMatchedTTL       = 30 * 24 * time.Hour
	tmdbSearchNotFoundTTL      = 7 * 24 * time.Hour
	tmdbSearchErrorTTL         = 15 * time.Minute
	settingKeyTMDBResolverVer  = "tmdb_resolver_version"
	currentTMDBResolverVersion = "2"
	maxTMDBSearchCandidates    = 5
	maxTVSeasonYearDrift       = 25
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

type tmdbSearchCandidate struct {
	Query          string
	TargetYear     int
	SkipYearFilter bool
}

func normalizeSearchTitle(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	return strings.ToLower(strings.Join(fields, " "))
}

var (
	videoFileExts = map[string]struct{}{
		".mkv": {}, ".mp4": {}, ".avi": {}, ".ts": {}, ".m2ts": {},
		".mov": {}, ".rmvb": {}, ".flv": {}, ".wmv": {}, ".webm": {}, ".iso": {},
	}
	rePureDigits          = regexp.MustCompile(`^\d{1,5}$`)
	rePureSeasonEp        = regexp.MustCompile(`^(?i)(?:第[一二三四五六七八九十百\d]+[季集期话部]|S\d{1,2}(?:E\d{1,3})?|\d{1,3}\s*第\d+季\s*第\d+集)$`)
	reSportsNoise         = regexp.MustCompile(`(?i)(斯诺克|台球|世锦赛|锦标赛|公开赛|大师赛|巡回赛|资格赛|半决赛|四分之一决赛|第\d+-\d+局|清流|英超|欧冠|NBA)`)
	reYouTubeDatedID      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\s+.+\s+[A-Za-z0-9_-]{10,12}$`)
	reDoubleYearTitle     = regexp.MustCompile(`^((?:19|20)\d{2})\s+((?:19|20)\d{2})$`)
	reBookTitle           = regexp.MustCompile(`《([^《》]+)》`)
	reBracketedNoise      = regexp.MustCompile(`\s*[\(（\[【][^\)）\]】]*[\)）\]】]\s*`)
	reTrailingEdition     = regexp.MustCompile(`(?i)[\s\-_·]*(美版|英版|日版|韩版|台版|港版|国语版|粤语版|中文版|英文版|中配版|动画版|真人版|剧场版|电影版|未删减版|加长版|导演剪辑版|修复版|重制版|高清版|蓝光版|珍藏版|精选|全集|合集|完结|视频\+音频)$`)
	reTrailingSeason      = regexp.MustCompile(`(?i)[\s\-_·]*(?:\d+-\d+季|第[一二三四五六七八九十\d]+[季部]|S\d{1,2}(?:\s*-\s*S?\d{1,2})?|Season\s*\d+)$`)
	reTrailingYear        = regexp.MustCompile(`[\s\-_·]+(?:19|20)\d{2}$`)
	reAttachedYear        = regexp.MustCompile(`([^\d])((?:19|20)\d{2})$`)
	reTrailingTVSequelNum = regexp.MustCompile(`^(.+?[^\d\s])\s*([2-9]|1[0-5])$`)
	rePrefix007           = regexp.MustCompile(`(?i)^007\s*之\s*(.+)$`)
	reBilingualCJKHead    = regexp.MustCompile(`^([^\x00-\x7F][\p{Han}\p{Hangul}\p{Hiragana}\p{Katakana}0-9：:·\-!！?？、,，\s]*?)\s+([A-Za-z][A-Za-z0-9'\-:\.&,\s]{2,})$`)
)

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

func isPredominantlyLatin(s string) bool {
	letters := 0
	latin := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			letters++
			if r <= 0x024F {
				latin++
			}
		}
	}
	return letters >= 3 && latin == letters
}

// isLikelyNonTMDBNoise filters out unambiguous non-media entries (snooker/sports matches,
// bare numbers, bare season labels, YouTube dated clip IDs) so we avoid wasting TMDB calls
// and eliminate false-positive risk.
func isLikelyNonTMDBNoise(rawTitle string) bool {
	q := cleanTMDBSearchQuery(rawTitle)
	if q == "" {
		return true
	}
	if rePureDigits.MatchString(q) || rePureSeasonEp.MatchString(q) {
		return true
	}
	if reSportsNoise.MatchString(q) {
		return true
	}
	if reYouTubeDatedID.MatchString(q) {
		return true
	}
	return false
}

func stripTitleDecorations(s string) string {
	cur := strings.TrimSpace(s)
	for i := 0; i < 4; i++ {
		prev := cur
		cur = reBracketedNoise.ReplaceAllString(cur, " ")
		cur = strings.TrimSpace(strings.Join(strings.Fields(cur), " "))
		cur = strings.TrimSpace(reTrailingEdition.ReplaceAllString(cur, ""))
		cur = strings.TrimSpace(reTrailingSeason.ReplaceAllString(cur, ""))
		cur = strings.TrimSpace(reTrailingYear.ReplaceAllString(cur, ""))
		if cur == prev {
			break
		}
	}
	return cur
}

// buildTMDBSearchCandidates generates an ordered, deduplicated list of fallback queries
// from most specific to progressively cleaned forms.
func buildTMDBSearchCandidates(mediaType, rawTitle string, tmdbYear int) []tmdbSearchCandidate {
	base := cleanTMDBSearchQuery(rawTitle)
	if base == "" {
		return nil
	}

	seen := make(map[string]struct{}, 8)
	out := make([]tmdbSearchCandidate, 0, maxTMDBSearchCandidates)
	add := func(q string, targetYear int, skipYearFilter bool) {
		q = strings.TrimSpace(strings.Join(strings.Fields(q), " "))
		if q == "" || len([]rune(comparableTitleKey(q))) < 1 {
			return
		}
		// Never reduce a title down to pure digits unless the raw title itself was a year movie like "1917 2019".
		if rePureDigits.MatchString(q) && !reDoubleYearTitle.MatchString(base) {
			return
		}
		k := strings.ToLower(q) + "|" + strconv.Itoa(targetYear) + "|" + strconv.FormatBool(skipYearFilter)
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		if len(out) < maxTMDBSearchCandidates {
			out = append(out, tmdbSearchCandidate{
				Query:          q,
				TargetYear:     targetYear,
				SkipYearFilter: skipYearFilter,
			})
		}
	}

	// Special case: title is itself a year followed by release year, e.g. "1917 2019" or "2012 2009".
	if m := reDoubleYearTitle.FindStringSubmatch(base); len(m) == 3 {
		if y2, err := strconv.Atoi(m[2]); err == nil && y2 >= 1900 && y2 <= 2100 {
			add(m[1], y2, false)
		}
	}

	// 1. Original cleaned query with original year.
	add(base, tmdbYear, false)

	// 2. Book-title extraction 《...》 (e.g. BBC情感教育启蒙动画《小怪兽阿蒙 Love Monster 1-3季 》).
	workBase := base
	if m := reBookTitle.FindStringSubmatch(base); len(m) == 2 {
		inner := stripTitleDecorations(m[1])
		if inner != "" {
			workBase = inner
			add(inner, tmdbYear, false)
		}
	}

	// 3. Strip brackets, edition suffixes ("美版", "中文版", "精选"), and season markers ("S01", "1-3季").
	stripped := stripTitleDecorations(workBase)
	if stripped != "" && stripped != base {
		add(stripped, tmdbYear, false)
	}
	if stripped == "" {
		stripped = workBase
	}

	// 4. Split bilingual CJK + English/Pinyin titles (e.g. "少年派2 Growing Pain", "超能威威快车 Chao Neng...").
	if m := reBilingualCJKHead.FindStringSubmatch(stripped); len(m) == 3 {
		cjkHead := stripTitleDecorations(m[1])
		latinTail := stripTitleDecorations(m[2])
		if cjkHead != "" {
			add(cjkHead, tmdbYear, false)
			if mediaType == "tv" {
				if sm := reTrailingTVSequelNum.FindStringSubmatch(cjkHead); len(sm) == 3 && len([]rune(comparableTitleKey(sm[1]))) >= 2 {
					add(sm[1], tmdbYear, true)
				}
			}
		}
		if latinTail != "" && len([]rune(comparableTitleKey(latinTail))) >= 3 {
			add(latinTail, tmdbYear, false)
		}
	}

	// 5. Prefix / subtitle / attached-year / TV sequel number fallbacks.
	if m := rePrefix007.FindStringSubmatch(stripped); len(m) == 2 {
		add(m[1], tmdbYear, false)
	}
	if m := reAttachedYear.FindStringSubmatch(stripped); len(m) == 3 {
		head := strings.TrimSpace(stripped[:len(stripped)-len(m[2])])
		if len([]rune(comparableTitleKey(head))) >= 2 {
			add(head, tmdbYear, false)
		}
	}
	for _, sep := range []string{"：", ":"} {
		if idx := strings.Index(stripped, sep); idx > 0 {
			head := strings.TrimSpace(stripped[:idx])
			if len([]rune(comparableTitleKey(head))) >= 2 {
				add(head, tmdbYear, false)
			}
			break
		}
	}
	if mediaType == "tv" {
		if sm := reTrailingTVSequelNum.FindStringSubmatch(stripped); len(sm) == 3 && len([]rune(comparableTitleKey(sm[1]))) >= 2 {
			// On TMDB, Season 2/3 of Chinese/HK dramas live under the Season 1 entry (e.g. 使徒行者2 -> 使徒行者).
			add(sm[1], tmdbYear, true)
		}
	}

	return out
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
// For year == 0 unmatched rows, or multi-season TV rows whose season year >= first-air year,
// it inherits only when the title uniquely maps to a single TMDB ID across the pool.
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
	tvMinYearByTitle := make(map[string]int, len(knownRows))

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

		if mediaType == "tv" && year > 0 {
			if cur, ok := tvMinYearByTitle[norm]; !ok || year < cur {
				tvMinYearByTitle[norm] = year
			}
		}
	}

	for _, kr := range knownRows {
		addCandidate(kr.NormType, kr.TMDBTitle, kr.TMDBYear, kr.TMDBID)
	}

	// Also incorporate previously matched search cache entries.
	var cachedMatches []GatewayTMDBSearchCache
	_ = s.db.Where("status = ? AND tmdb_id > 0", "matched").Find(&cachedMatches).Error
	for _, cm := range cachedMatches {
		mt := normalizeMediaType(cm.MediaType, 0, 0)
		addCandidate(mt, cm.NormTitle, cm.TMDBYear, cm.TMDBID)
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
		nk := tmdbSearchNoYearKey{MediaType: u.MediaType, NormTitle: norm}
		if id, ok := noYearMap[nk]; ok && id > 0 {
			if u.TMDBYear == 0 {
				updates = append(updates, pendingUpdate{group: u, tmdbID: id})
				continue
			}
			// Multi-season TV inheritance: later seasons often carry the season's air year (>= first-air year).
			if u.MediaType == "tv" {
				if firstYear, hasYear := tvMinYearByTitle[norm]; hasYear && u.TMDBYear >= firstYear-1 && u.TMDBYear-firstYear <= maxTVSeasonYearDrift {
					updates = append(updates, pendingUpdate{group: u, tmdbID: id})
					continue
				}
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

func (s *Server) maybeUpgradeTMDBResolverCache() {
	if s.db == nil {
		return
	}
	var row GatewaySetting
	err := s.db.Where("key = ?", settingKeyTMDBResolverVer).First(&row).Error
	if err == nil && strings.TrimSpace(row.Value) == currentTMDBResolverVersion {
		return
	}
	res := s.db.Where("status IN ?", []string{"not_found", "error"}).Delete(&GatewayTMDBSearchCache{})
	_ = s.upsertSetting(settingKeyTMDBResolverVer, currentTMDBResolverVersion)
	if res.Error == nil && res.RowsAffected > 0 {
		log.Printf("[HexPool][TMDB] 识别规则升级至 v%s: 已重置 %d 条历史未命中缓存以重新识别", currentTMDBResolverVersion, res.RowsAffected)
	}
}

func (s *Server) runTMDBResolverWorker(ctx context.Context) {
	// If resolver rules were upgraded since last boot, clear old not_found/error entries once.
	s.maybeUpgradeTMDBResolverCache()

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
		entry, matchedItem, didHTTP, err := s.searchAndResolveTMDBTitle(reqCtx, g.MediaType, g.RawTitle, g.TMDBYear)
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

		if didHTTP && delay > 0 {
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

func (s *Server) doTMDBSearchRequest(ctx context.Context, cfg tmdbConfig, cli *http.Client, mediaType, query string, year int, lang string) ([]tmdbSearchResultItem, error) {
	endpoint := fmt.Sprintf("%s/search/%s", normalizeTMDBAPIBase(cfg.APIBase), mediaType)
	u, err := neturl.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(lang) == "" {
		lang = "zh-CN"
	}
	q := u.Query()
	q.Set("query", query)
	q.Set("language", lang)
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

func voteCountBonus(votes int) int {
	switch {
	case votes >= 1000:
		return 80
	case votes >= 200:
		return 45
	case votes >= 20:
		return 20
	case votes >= 5:
		return 8
	default:
		return 0
	}
}

func pickBestTMDBSearchResult(mediaType, query string, targetYear int, results []tmdbSearchResultItem, yearFiltered bool, allowEarlierTV bool) *tmdbSearchResultItem {
	if len(results) == 0 {
		return nil
	}
	queryKey := comparableTitleKey(query)
	if queryKey == "" {
		return nil
	}

	bestIdx := -1
	bestScore := -1
	seenExactYear := false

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

			isFirstExactYear := false
			if diff == 0 && !seenExactYear {
				seenExactYear = true
				isFirstExactYear = true
			}

			yearScore := 0
			accepted := false

			if diff == 0 {
				yearScore = 50
				// Accept strong title match, OR when yearFiltered accept the first exact-year result
				// or any exact-year result with community votes (fixes cases like "黑寡妇 (2021)" where
				// TMDB returns a 2019 title at index 0 and "Black Widow (2021)" at index 1).
				accepted = (titleScore >= 60) || (yearFiltered && (isFirstExactYear || r.VoteCount >= 5))
			} else if diff == 1 {
				yearScore = 30
				accepted = (titleScore >= 60) || (i == 0 && len(results) <= 3 && r.VoteCount >= 10)
			} else if diff == 2 && titleScore == 100 {
				// Allow 2-year release date drift (e.g. festival vs theatrical release) when title is exact.
				yearScore = 20
				accepted = true
			} else if mediaType == "tv" && allowEarlierTV && titleScore == 100 && rYear <= targetYear && (targetYear-rYear) <= maxTVSeasonYearDrift {
				// Multi-season TV show whose folder carries a later season's air year (e.g. S02 2023 -> first air 2019).
				yearScore = 15
				accepted = true
			}

			if !accepted {
				continue
			}
			score := titleScore*10 + yearScore*5 + voteCountBonus(r.VoteCount) - i*3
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
			score := 1000 + voteCountBonus(r.VoteCount) - i*5
			if r.PosterPath != "" {
				score += 20
			}
			if rYear > 0 {
				score += 15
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

func findResultByID(results []tmdbSearchResultItem, id int) *tmdbSearchResultItem {
	for i := range results {
		if results[i].ID == id {
			c := results[i]
			return &c
		}
	}
	return nil
}

func (s *Server) searchAndResolveTMDBTitle(ctx context.Context, mediaType, rawTitle string, tmdbYear int) (*GatewayTMDBSearchCache, *tmdbSearchResultItem, bool, error) {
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

	if isLikelyNonTMDBNoise(rawTitle) {
		entry.Status = "not_found"
		entry.LastError = "非影视条目（已跳过）"
		s.saveTMDBSearchCacheEntry(entry)
		return entry, nil, false, nil
	}

	candidates := buildTMDBSearchCandidates(mediaType, rawTitle, tmdbYear)
	if len(candidates) == 0 {
		entry.Status = "not_found"
		entry.LastError = "标题为空"
		s.saveTMDBSearchCacheEntry(entry)
		return entry, nil, false, nil
	}

	cfg := s.currentTMDBConfig()
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, nil, false, errors.New("TMDB API Key 未配置")
	}
	cli, err := s.buildTMDBHTTPClient(cfg.Proxy)
	if err != nil {
		return nil, nil, false, err
	}

	didHTTP := false
	var chosen *tmdbSearchResultItem
	var lastErr error

	// Cache (query, year, lang) within this single title resolution to avoid duplicate requests.
	reqMemo := make(map[string][]tmdbSearchResultItem, 6)
	runSearch := func(q string, y int, lang string) ([]tmdbSearchResultItem, error) {
		mk := lang + "|" + strings.ToLower(q) + "|" + strconv.Itoa(y)
		if prev, ok := reqMemo[mk]; ok {
			return prev, nil
		}
		didHTTP = true
		res, serr := s.doTMDBSearchRequest(ctx, cfg, cli, mediaType, q, y, lang)
		if serr == nil {
			reqMemo[mk] = res
		}
		return res, serr
	}

	for _, cand := range candidates {
		if ctx.Err() != nil {
			return nil, nil, didHTTP, ctx.Err()
		}
		filterYear := cand.TargetYear
		if cand.SkipYearFilter {
			filterYear = 0
		}
		zhResults, serr := runSearch(cand.Query, filterYear, "zh-CN")
		if serr != nil {
			lastErr = serr
			continue
		}

		chosen = pickBestTMDBSearchResult(mediaType, cand.Query, cand.TargetYear, zhResults, filterYear > 0, cand.SkipYearFilter && mediaType == "tv")
		if chosen != nil {
			break
		}

		// If year-filtered search didn't find a match, retry once without year filter
		// to handle ±1/±2 year release drift OR multi-season TV shows carrying a later season's year.
		if filterYear > 0 {
			noYearResults, ferr := runSearch(cand.Query, 0, "zh-CN")
			if ferr == nil {
				chosen = pickBestTMDBSearchResult(mediaType, cand.Query, cand.TargetYear, noYearResults, false, mediaType == "tv")
				if chosen != nil {
					break
				}
				// For Latin titles with year, try en-US if zh-CN returned translated names that didn't match.
				if isPredominantlyLatin(cand.Query) && len(noYearResults) > 0 {
					enResults, eerr := runSearch(cand.Query, 0, "en-US")
					if eerr == nil {
						if enChosen := pickBestTMDBSearchResult(mediaType, cand.Query, cand.TargetYear, enResults, false, mediaType == "tv"); enChosen != nil {
							if zhMatch := findResultByID(noYearResults, enChosen.ID); zhMatch != nil {
								chosen = zhMatch
							} else {
								chosen = enChosen
							}
							break
						}
					}
				}
			}
		} else if isPredominantlyLatin(cand.Query) && len(zhResults) > 0 {
			// Pure English title without year filter (e.g. "Fireman Sam"): zh-CN returns "消防员山姆" / "Sam Tân",
			// so confirm exact English title via en-US, while keeping zh-CN metadata for display!
			enResults, eerr := runSearch(cand.Query, 0, "en-US")
			if eerr == nil {
				if enChosen := pickBestTMDBSearchResult(mediaType, cand.Query, cand.TargetYear, enResults, false, mediaType == "tv"); enChosen != nil {
					if zhMatch := findResultByID(zhResults, enChosen.ID); zhMatch != nil {
						chosen = zhMatch
					} else {
						chosen = enChosen
					}
					break
				}
			}
		}
	}

	if chosen == nil {
		if lastErr != nil && len(reqMemo) == 0 {
			entry.Status = "error"
			entry.LastError = truncateStr(sanitizeTMDBError(lastErr.Error(), cfg.APIKey), 240)
			s.saveTMDBSearchCacheEntry(entry)
			return entry, nil, didHTTP, lastErr
		}
		entry.Status = "not_found"
		entry.LastError = "TMDB 未找到匹配作品"
		s.saveTMDBSearchCacheEntry(entry)
		return entry, nil, didHTTP, nil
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
	return entry, chosen, didHTTP, nil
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
