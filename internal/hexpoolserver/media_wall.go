package hexpoolserver

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

func normalizedMediaTypeSQL(alias string) string {
	p := ""
	if alias != "" {
		p = alias + "."
	}
	return "(CASE WHEN LOWER(TRIM(" + p + "media_type)) IN ('movie','tv') THEN LOWER(TRIM(" + p + "media_type)) WHEN " + p + "season > 0 OR " + p + "episode > 0 THEN 'tv' ELSE 'movie' END)"
}

type mediaWallCardView struct {
	MediaType            string     `json:"media_type"`
	TMDBID               int        `json:"tmdb_id"`
	Title                string     `json:"title"`
	OriginalTitle        string     `json:"original_title,omitempty"`
	Year                 int        `json:"year,omitempty"`
	PosterPath           string     `json:"poster_path,omitempty"`
	BackdropPath         string     `json:"backdrop_path,omitempty"`
	Overview             string     `json:"overview,omitempty"`
	VoteAverage          float64    `json:"vote_average,omitempty"`
	TMDBStatus           string     `json:"tmdb_status,omitempty"`
	FileCount            int        `json:"file_count"`
	TotalSize            int64      `json:"total_size"`
	SeasonCount          int        `json:"season_count,omitempty"`
	EpisodeCount         int        `json:"episode_count,omitempty"`
	OnlineFiles          int        `json:"online_files"`
	OnlineHolders        int        `json:"online_holders"`
	TotalHolders         int        `json:"total_holders"`
	MaxFileOnlineHolders int        `json:"max_file_online_holders"`
	Qualities            []string   `json:"qualities,omitempty"`
	LatestUpdatedAt      *time.Time `json:"latest_updated_at,omitempty"`
}

type mediaWallHolderView struct {
	NodeID       string     `json:"node_id"`
	NodeName     string     `json:"node_name"`
	Online       bool       `json:"online"`
	UploadedAt   *time.Time `json:"uploaded_at,omitempty"`
	LastAssistAt *time.Time `json:"last_assist_at,omitempty"`
}

type mediaWallFileView struct {
	SHA1               string                `json:"sha1"`
	FileName           string                `json:"file_name"`
	FileSize           int64                 `json:"file_size"`
	Season             int                   `json:"season,omitempty"`
	Episode            int                   `json:"episode,omitempty"`
	Quality            string                `json:"quality,omitempty"`
	Source             string                `json:"source,omitempty"`
	VideoCodec         string                `json:"video_codec,omitempty"`
	OnlineHoldersCount int                   `json:"online_holders_count"`
	TotalHoldersCount  int                   `json:"total_holders_count"`
	UpdatedAt          time.Time             `json:"updated_at"`
	Holders            []mediaWallHolderView `json:"holders"`
}

type mediaWallEpisodeGroup struct {
	Episode          int                 `json:"episode"`
	FileCount        int                 `json:"file_count"`
	OnlineFiles      int                 `json:"online_files"`
	MaxOnlineHolders int                 `json:"max_online_holders"`
	TotalHolders     int                 `json:"total_holders"`
	Files            []mediaWallFileView `json:"files"`
}

type mediaWallSeasonGroup struct {
	Season       int                     `json:"season"`
	EpisodeCount int                     `json:"episode_count"`
	FileCount    int                     `json:"file_count"`
	OnlineFiles  int                     `json:"online_files"`
	Episodes     []mediaWallEpisodeGroup `json:"episodes"`
}

func normalizeQualityTag(raw string) string {
	q := strings.ToUpper(strings.TrimSpace(raw))
	switch q {
	case "UHD", "2160P":
		return "4K"
	case "4K":
		return "4K"
	default:
		return q
	}
}

func qualityRank(raw string) int {
	switch normalizeQualityTag(raw) {
	case "4K":
		return 50
	case "1080P":
		return 40
	case "1080I":
		return 35
	case "720P":
		return 30
	case "480P":
		return 20
	default:
		if strings.TrimSpace(raw) != "" {
			return 10
		}
		return 0
	}
}

func sortQualitiesDesc(qSet map[string]struct{}) []string {
	if len(qSet) == 0 {
		return nil
	}
	out := make([]string, 0, len(qSet))
	for q := range qSet {
		out = append(out, q)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := qualityRank(out[i]), qualityRank(out[j])
		if ri != rj {
			return ri > rj
		}
		return out[i] < out[j]
	})
	return out
}

func pickBestTitle(cache *GatewayTMDBCache, files []GatewayResource) string {
	if cache != nil && strings.TrimSpace(cache.Title) != "" {
		return strings.TrimSpace(cache.Title)
	}
	freq := make(map[string]int)
	best := ""
	bestCnt := 0
	for _, f := range files {
		t := strings.TrimSpace(f.TMDBTitle)
		if t == "" {
			continue
		}
		freq[t]++
		if freq[t] > bestCnt || (freq[t] == bestCnt && len(t) > len(best)) {
			best = t
			bestCnt = freq[t]
		}
	}
	if best != "" {
		return best
	}
	if len(files) > 0 {
		return strings.TrimSpace(files[0].FileName)
	}
	return ""
}

func pickBestYear(cache *GatewayTMDBCache, files []GatewayResource) int {
	if cache != nil && cache.Year > 0 {
		return cache.Year
	}
	best := 0
	for _, f := range files {
		if f.TMDBYear > best {
			best = f.TMDBYear
		}
	}
	return best
}

func buildCardSummary(
	mediaType string,
	tmdbID int,
	files []GatewayResource,
	holdersBySHA map[string][]GatewayResourceHolder,
	onlineMap map[string]bool,
	cache *GatewayTMDBCache,
) mediaWallCardView {
	type seKey struct {
		s int
		e int
	}
	seasonSet := make(map[int]struct{})
	episodeSet := make(map[seKey]struct{})
	qualitySet := make(map[string]struct{})
	allHolders := make(map[string]struct{})
	onlineHolders := make(map[string]struct{})

	var totalSize int64
	var latestUpdated time.Time
	onlineFiles := 0
	maxFileOnline := 0

	for _, f := range files {
		totalSize += f.FileSize
		if f.UpdatedAt.After(latestUpdated) {
			latestUpdated = f.UpdatedAt
		}
		if mediaType == "tv" {
			if f.Season > 0 {
				seasonSet[f.Season] = struct{}{}
			}
			if f.Episode > 0 {
				episodeSet[seKey{s: f.Season, e: f.Episode}] = struct{}{}
			}
		}
		if q := normalizeQualityTag(f.Quality); q != "" {
			qualitySet[q] = struct{}{}
		}
		fileOnline := 0
		for _, h := range holdersBySHA[f.SHA1] {
			allHolders[h.NodeID] = struct{}{}
			if onlineMap[h.NodeID] {
				onlineHolders[h.NodeID] = struct{}{}
				fileOnline++
			}
		}
		if fileOnline > 0 {
			onlineFiles++
		}
		if fileOnline > maxFileOnline {
			maxFileOnline = fileOnline
		}
	}

	var latestPtr *time.Time
	if !latestUpdated.IsZero() {
		t := latestUpdated.UTC()
		latestPtr = &t
	}

	card := mediaWallCardView{
		MediaType:            mediaType,
		TMDBID:               tmdbID,
		Title:                pickBestTitle(cache, files),
		Year:                 pickBestYear(cache, files),
		FileCount:            len(files),
		TotalSize:            totalSize,
		SeasonCount:          len(seasonSet),
		EpisodeCount:         len(episodeSet),
		OnlineFiles:          onlineFiles,
		OnlineHolders:        len(onlineHolders),
		TotalHolders:         len(allHolders),
		MaxFileOnlineHolders: maxFileOnline,
		Qualities:            sortQualitiesDesc(qualitySet),
		LatestUpdatedAt:      latestPtr,
	}
	if cache != nil {
		card.OriginalTitle = cache.OriginalTitle
		card.PosterPath = cache.PosterPath
		card.BackdropPath = cache.BackdropPath
		card.Overview = cache.Overview
		card.VoteAverage = cache.VoteAverage
		card.TMDBStatus = cache.Status
	}
	return card
}

func (s *Server) handleAdminMediaWall(c *gin.Context) {
	q := strings.TrimSpace(c.Query("q"))
	mediaType := strings.ToLower(strings.TrimSpace(c.Query("media_type")))
	if mediaType == "all" {
		mediaType = ""
	}
	onlineOnly := strings.EqualFold(strings.TrimSpace(c.Query("online_only")), "true") || strings.TrimSpace(c.Query("online_only")) == "1"
	sortBy := strings.ToLower(strings.TrimSpace(c.DefaultQuery("sort", "updated")))
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "24"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 24
	}
	if pageSize > 60 {
		pageSize = 60
	}

	var unmatchedCount int64
	s.db.Model(&GatewayResource{}).Where("tmdb_id <= 0").Count(&unmatchedCount)

	cfg := s.currentTMDBConfig()
	posterBaseURL := resolvePosterBaseURL(cfg.ImageBase)
	tmdbConfigured := strings.TrimSpace(cfg.APIKey) != ""

	onlineMap := s.hub.onlineNodeIDs()
	onlineIDs := make([]string, 0, len(onlineMap))
	for id := range onlineMap {
		onlineIDs = append(onlineIDs, id)
	}

	if onlineOnly && len(onlineIDs) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"items":                  []mediaWallCardView{},
			"total":                  0,
			"page":                   page,
			"page_size":              pageSize,
			"unmatched_count":        unmatchedCount,
			"poster_base_url":        posterBaseURL,
			"tmdb_configured":        tmdbConfigured,
			"pending_metadata_count": 0,
			"resolver_running":       s.isTMDBResolverRunning(),
		})
		return
	}

	normExpr := normalizedMediaTypeSQL("r")
	whereClauses := []string{"r.tmdb_id > 0"}
	args := make([]any, 0, 8)

	if mediaType == "movie" || mediaType == "tv" {
		whereClauses = append(whereClauses, normExpr+" = ?")
		args = append(args, mediaType)
	}
	if q != "" {
		like := "%" + q + "%"
		if qID, err := strconv.Atoi(q); err == nil && qID > 0 {
			whereClauses = append(whereClauses, "(r.tmdb_title LIKE ? OR r.file_name LIKE ? OR r.sha1 LIKE ? OR COALESCE(c.title, '') LIKE ? OR COALESCE(c.original_title, '') LIKE ? OR r.tmdb_id = ?)")
			args = append(args, like, like, like, like, like, qID)
		} else {
			whereClauses = append(whereClauses, "(r.tmdb_title LIKE ? OR r.file_name LIKE ? OR r.sha1 LIKE ? OR COALESCE(c.title, '') LIKE ? OR COALESCE(c.original_title, '') LIKE ?)")
			args = append(args, like, like, like, like, like)
		}
	}
	if onlineOnly {
		placeholders := strings.Repeat("?,", len(onlineIDs))
		placeholders = strings.TrimRight(placeholders, ",")
		whereClauses = append(whereClauses, "EXISTS (SELECT 1 FROM hexpool_resource_holders h WHERE h.sha1 = r.sha1 AND h.node_id IN ("+placeholders+"))")
		for _, id := range onlineIDs {
			args = append(args, id)
		}
	}

	whereSQL := strings.Join(whereClauses, " AND ")
	baseFrom := `
		FROM hexpool_resources AS r
		LEFT JOIN hexpool_tmdb_cache AS c ON c.media_type = ` + normExpr + ` AND c.tmdb_id = r.tmdb_id
	`

	var total int64
	countSQL := `SELECT COUNT(*) FROM (SELECT ` + normExpr + ` AS norm_type, r.tmdb_id ` + baseFrom + ` WHERE ` + whereSQL + ` GROUP BY norm_type, r.tmdb_id)`
	if err := s.db.Raw(countSQL, args...).Scan(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if total == 0 {
		c.JSON(http.StatusOK, gin.H{
			"items":                  []mediaWallCardView{},
			"total":                  0,
			"page":                   page,
			"page_size":              pageSize,
			"unmatched_count":        unmatchedCount,
			"poster_base_url":        posterBaseURL,
			"tmdb_configured":        tmdbConfigured,
			"pending_metadata_count": 0,
			"resolver_running":       s.isTMDBResolverRunning(),
		})
		return
	}

	holderJoin := ""
	orderSQL := "MAX(r.updated_at) DESC, r.tmdb_id DESC"
	switch sortBy {
	case "holders":
		holderJoin = ` LEFT JOIN hexpool_resource_holders AS h ON h.sha1 = r.sha1 `
		orderSQL = "COUNT(DISTINCT h.node_id) DESC, COUNT(DISTINCT r.sha1) DESC, MAX(r.updated_at) DESC"
	case "files":
		orderSQL = "COUNT(r.sha1) DESC, MAX(r.updated_at) DESC"
	case "size":
		orderSQL = "COALESCE(SUM(r.file_size), 0) DESC, MAX(r.updated_at) DESC"
	case "year":
		orderSQL = "MAX(CASE WHEN COALESCE(c.year, 0) > 0 THEN c.year ELSE r.tmdb_year END) DESC, MAX(r.updated_at) DESC"
	case "rating":
		orderSQL = "COALESCE(MAX(c.vote_average), 0) DESC, MAX(r.updated_at) DESC"
	}

	type groupedKeyRow struct {
		NormType string `gorm:"column:norm_type"`
		TMDBID   int    `gorm:"column:tmdb_id"`
	}
	pageArgs := make([]any, 0, len(args)+2)
	pageArgs = append(pageArgs, args...)
	pageArgs = append(pageArgs, pageSize, (page-1)*pageSize)

	groupSQL := `
		SELECT ` + normExpr + ` AS norm_type, r.tmdb_id AS tmdb_id
		` + baseFrom + holderJoin + `
		WHERE ` + whereSQL + `
		GROUP BY norm_type, r.tmdb_id
		ORDER BY ` + orderSQL + `
		LIMIT ? OFFSET ?
	`
	var pageKeys []groupedKeyRow
	if err := s.db.Raw(groupSQL, pageArgs...).Scan(&pageKeys).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if len(pageKeys) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"items":                  []mediaWallCardView{},
			"total":                  total,
			"page":                   page,
			"page_size":              pageSize,
			"unmatched_count":        unmatchedCount,
			"poster_base_url":        posterBaseURL,
			"tmdb_configured":        tmdbConfigured,
			"pending_metadata_count": 0,
			"resolver_running":       s.isTMDBResolverRunning(),
		})
		return
	}

	// Fetch all resources & holders for the page's titles.
	tmdbIDSet := make(map[int]struct{}, len(pageKeys))
	tmdbIDs := make([]int, 0, len(pageKeys))
	keys := make([]tmdbKey, 0, len(pageKeys))
	keySet := make(map[tmdbKey]struct{}, len(pageKeys))
	for _, pk := range pageKeys {
		k := tmdbKey{MediaType: pk.NormType, TMDBID: pk.TMDBID}
		keys = append(keys, k)
		keySet[k] = struct{}{}
		if _, dup := tmdbIDSet[pk.TMDBID]; !dup {
			tmdbIDSet[pk.TMDBID] = struct{}{}
			tmdbIDs = append(tmdbIDs, pk.TMDBID)
		}
	}

	var resRows []GatewayResource
	_ = s.db.Where("tmdb_id IN ?", tmdbIDs).Find(&resRows).Error

	filesByKey := make(map[tmdbKey][]GatewayResource, len(pageKeys))
	shaList := make([]string, 0, len(resRows))
	for _, r := range resRows {
		k := tmdbKey{MediaType: normalizeMediaType(r.MediaType, r.Season, r.Episode), TMDBID: r.TMDBID}
		if _, wanted := keySet[k]; !wanted {
			continue
		}
		filesByKey[k] = append(filesByKey[k], r)
		shaList = append(shaList, r.SHA1)
	}

	holdersBySHA := s.loadHoldersBySHA(shaList)
	cacheMap := s.loadTMDBCacheMap(keys)

	now := time.Now().UTC()
	missingKeys := make([]tmdbKey, 0)
	items := make([]mediaWallCardView, 0, len(keys))
	for _, k := range keys {
		var cachePtr *GatewayTMDBCache
		if entry, ok := cacheMap[k]; ok {
			e := entry
			cachePtr = &e
		}
		if tmdbConfigured && !isTMDBCacheFresh(cachePtr, now) {
			missingKeys = append(missingKeys, k)
		}
		items = append(items, buildCardSummary(k.MediaType, k.TMDBID, filesByKey[k], holdersBySHA, onlineMap, cachePtr))
	}

	if len(missingKeys) > 0 && tmdbConfigured {
		s.enqueueTMDBFetch(missingKeys, false)
	}

	c.JSON(http.StatusOK, gin.H{
		"items":                  items,
		"total":                  total,
		"page":                   page,
		"page_size":              pageSize,
		"unmatched_count":        unmatchedCount,
		"poster_base_url":        posterBaseURL,
		"tmdb_configured":        tmdbConfigured,
		"pending_metadata_count": len(missingKeys),
		"resolver_running":       s.isTMDBResolverRunning(),
	})
}

func (s *Server) loadHoldersBySHA(shaList []string) map[string][]GatewayResourceHolder {
	out := make(map[string][]GatewayResourceHolder)
	if len(shaList) == 0 {
		return out
	}
	const chunkSize = 400
	for start := 0; start < len(shaList); start += chunkSize {
		end := start + chunkSize
		if end > len(shaList) {
			end = len(shaList)
		}
		var holders []GatewayResourceHolder
		_ = s.db.Where("sha1 IN ?", shaList[start:end]).Find(&holders).Error
		for _, h := range holders {
			out[h.SHA1] = append(out[h.SHA1], h)
		}
	}
	return out
}

func sortFileViews(files []mediaWallFileView) {
	sort.Slice(files, func(i, j int) bool {
		if files[i].OnlineHoldersCount != files[j].OnlineHoldersCount {
			return files[i].OnlineHoldersCount > files[j].OnlineHoldersCount
		}
		qi, qj := qualityRank(files[i].Quality), qualityRank(files[j].Quality)
		if qi != qj {
			return qi > qj
		}
		if files[i].TotalHoldersCount != files[j].TotalHoldersCount {
			return files[i].TotalHoldersCount > files[j].TotalHoldersCount
		}
		if files[i].FileSize != files[j].FileSize {
			return files[i].FileSize > files[j].FileSize
		}
		return files[i].FileName < files[j].FileName
	})
}

func (s *Server) handleAdminMediaWallDetail(c *gin.Context) {
	mediaType := strings.ToLower(strings.TrimSpace(c.Param("media_type")))
	if mediaType != "movie" && mediaType != "tv" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的媒体类型"})
		return
	}
	tmdbID, err := strconv.Atoi(strings.TrimSpace(c.Param("tmdb_id")))
	if err != nil || tmdbID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的 TMDB ID"})
		return
	}

	var rows []GatewayResource
	if err := s.db.Where("tmdb_id = ?", tmdbID).Find(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	matched := make([]GatewayResource, 0, len(rows))
	shaList := make([]string, 0, len(rows))
	for _, r := range rows {
		if normalizeMediaType(r.MediaType, r.Season, r.Episode) != mediaType {
			continue
		}
		matched = append(matched, r)
		shaList = append(shaList, r.SHA1)
	}
	if len(matched) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到该影视资源"})
		return
	}

	key := tmdbKey{MediaType: mediaType, TMDBID: tmdbID}
	cacheMap := s.loadTMDBCacheMap([]tmdbKey{key})
	var cachePtr *GatewayTMDBCache
	if entry, ok := cacheMap[key]; ok {
		e := entry
		cachePtr = &e
	}
	tmdbConfigured := s.isTMDBConfigured()
	if tmdbConfigured && !isTMDBCacheFresh(cachePtr, time.Now().UTC()) {
		fetchCtx, cancel := context.WithTimeout(c.Request.Context(), 4*time.Second)
		if fetched, ferr := s.fetchAndCacheTMDB(fetchCtx, mediaType, tmdbID); ferr == nil && fetched != nil {
			cachePtr = fetched
		}
		cancel()
	}

	holdersBySHA := s.loadHoldersBySHA(shaList)
	nodeIDSet := make(map[string]struct{})
	for _, hs := range holdersBySHA {
		for _, h := range hs {
			nodeIDSet[h.NodeID] = struct{}{}
		}
	}
	nodeNames := make(map[string]string, len(nodeIDSet))
	if len(nodeIDSet) > 0 {
		ids := make([]string, 0, len(nodeIDSet))
		for id := range nodeIDSet {
			ids = append(ids, id)
		}
		var nodes []GatewayNode
		_ = s.db.Select("node_id, node_name").Where("node_id IN ?", ids).Find(&nodes).Error
		for _, n := range nodes {
			nodeNames[n.NodeID] = n.NodeName
		}
	}

	onlineMap := s.hub.onlineNodeIDs()
	card := buildCardSummary(mediaType, tmdbID, matched, holdersBySHA, onlineMap, cachePtr)

	fileViews := make([]mediaWallFileView, 0, len(matched))
	for _, f := range matched {
		rawHolders := holdersBySHA[f.SHA1]
		hViews := make([]mediaWallHolderView, 0, len(rawHolders))
		onlineCnt := 0
		for _, h := range rawHolders {
			isOnline := onlineMap[h.NodeID]
			if isOnline {
				onlineCnt++
			}
			upAt := h.UploadedAt.UTC()
			name := nodeNames[h.NodeID]
			if name == "" {
				name = h.NodeID
			}
			hViews = append(hViews, mediaWallHolderView{
				NodeID:       h.NodeID,
				NodeName:     name,
				Online:       isOnline,
				UploadedAt:   &upAt,
				LastAssistAt: h.LastAssistAt,
			})
		}
		sort.Slice(hViews, func(i, j int) bool {
			if hViews[i].Online != hViews[j].Online {
				return hViews[i].Online
			}
			ti, tj := time.Time{}, time.Time{}
			if hViews[i].UploadedAt != nil {
				ti = *hViews[i].UploadedAt
			}
			if hViews[j].UploadedAt != nil {
				tj = *hViews[j].UploadedAt
			}
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
			return hViews[i].NodeName < hViews[j].NodeName
		})
		fileViews = append(fileViews, mediaWallFileView{
			SHA1:               f.SHA1,
			FileName:           f.FileName,
			FileSize:           f.FileSize,
			Season:             f.Season,
			Episode:            f.Episode,
			Quality:            normalizeQualityTag(f.Quality),
			Source:             f.Source,
			VideoCodec:         f.VideoCodec,
			OnlineHoldersCount: onlineCnt,
			TotalHoldersCount:  len(hViews),
			UpdatedAt:          f.UpdatedAt,
			Holders:            hViews,
		})
	}
	sortFileViews(fileViews)

	var seasons []mediaWallSeasonGroup
	if mediaType == "tv" {
		bySeason := make(map[int]map[int][]mediaWallFileView)
		for _, fv := range fileViews {
			if bySeason[fv.Season] == nil {
				bySeason[fv.Season] = make(map[int][]mediaWallFileView)
			}
			bySeason[fv.Season][fv.Episode] = append(bySeason[fv.Season][fv.Episode], fv)
		}
		seasonNums := make([]int, 0, len(bySeason))
		for sn := range bySeason {
			seasonNums = append(seasonNums, sn)
		}
		sort.Slice(seasonNums, func(i, j int) bool {
			// Put unknown season 0 at the end.
			if seasonNums[i] == 0 {
				return false
			}
			if seasonNums[j] == 0 {
				return true
			}
			return seasonNums[i] < seasonNums[j]
		})

		seasons = make([]mediaWallSeasonGroup, 0, len(seasonNums))
		for _, sn := range seasonNums {
			epMap := bySeason[sn]
			epNums := make([]int, 0, len(epMap))
			for en := range epMap {
				epNums = append(epNums, en)
			}
			sort.Slice(epNums, func(i, j int) bool {
				if epNums[i] == 0 {
					return false
				}
				if epNums[j] == 0 {
					return true
				}
				return epNums[i] < epNums[j]
			})

			epGroups := make([]mediaWallEpisodeGroup, 0, len(epNums))
			seasonFileCnt := 0
			seasonOnlineFiles := 0
			for _, en := range epNums {
				epFiles := epMap[en]
				sortFileViews(epFiles)
				epOnlineFiles := 0
				maxOnline := 0
				epHolderSet := make(map[string]struct{})
				for _, f := range epFiles {
					if f.OnlineHoldersCount > 0 {
						epOnlineFiles++
					}
					if f.OnlineHoldersCount > maxOnline {
						maxOnline = f.OnlineHoldersCount
					}
					for _, h := range f.Holders {
						epHolderSet[h.NodeID] = struct{}{}
					}
				}
				seasonFileCnt += len(epFiles)
				seasonOnlineFiles += epOnlineFiles
				epGroups = append(epGroups, mediaWallEpisodeGroup{
					Episode:          en,
					FileCount:        len(epFiles),
					OnlineFiles:      epOnlineFiles,
					MaxOnlineHolders: maxOnline,
					TotalHolders:     len(epHolderSet),
					Files:            epFiles,
				})
			}
			seasons = append(seasons, mediaWallSeasonGroup{
				Season:       sn,
				EpisodeCount: len(epGroups),
				FileCount:    seasonFileCnt,
				OnlineFiles:  seasonOnlineFiles,
				Episodes:     epGroups,
			})
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"media":           card,
		"poster_base_url": resolvePosterBaseURL(s.currentTMDBConfig().ImageBase),
		"tmdb_configured": tmdbConfigured,
		"files":           fileViews,
		"seasons":         seasons,
	})
}
