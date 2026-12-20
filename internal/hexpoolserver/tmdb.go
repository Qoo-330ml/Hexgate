package hexpoolserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	settingKeyTMDBAPIKey    = "tmdb_api_key"
	settingKeyTMDBAPIBase   = "tmdb_api_base"
	settingKeyTMDBImageBase = "tmdb_image_base"
	settingKeyTMDBProxy     = "tmdb_proxy"

	defaultTMDBAPIBase      = "https://api.themoviedb.org/3"
	defaultTMDBImageBase    = "https://image.tmdb.org/t/p/w342"
	defaultTMDBFetchDelay   = 150 * time.Millisecond
	defaultTMDBTimeout      = 12 * time.Second
	tmdbOKCacheTTL          = 30 * 24 * time.Hour
	tmdbNotFoundCacheTTL    = 7 * 24 * time.Hour
	tmdbErrorCacheTTL       = 15 * time.Minute
	tmdbSyncQueueBufferSize = 512
)

type tmdbKey struct {
	MediaType string
	TMDBID    int
}

type tmdbConfig struct {
	APIKey    string
	APIBase   string
	ImageBase string
	Proxy     string
}

type tmdbSettingsView struct {
	APIKeySet             bool   `json:"api_key_set"`
	APIKeyMasked          string `json:"api_key_masked"`
	APIBase               string `json:"api_base"`
	ImageBase             string `json:"image_base"`
	PosterBaseURL         string `json:"poster_base_url"`
	Proxy                 string `json:"proxy"`
	TotalTitles           int64  `json:"total_titles"`
	CachedOK              int64  `json:"cached_ok"`
	CachedNotFound        int64  `json:"cached_not_found"`
	CachedError           int64  `json:"cached_error"`
	PendingCount          int64  `json:"pending_count"`
	QueueLen              int    `json:"queue_len"`
	UnmatchedFiles        int64  `json:"unmatched_files"`
	UnmatchedTitles       int64  `json:"unmatched_titles"`
	ResolverRunning       bool   `json:"resolver_running"`
	ResolverMatched       int64  `json:"resolver_matched"`
	ResolverNotFound      int64  `json:"resolver_not_found"`
	ResolverError         int64  `json:"resolver_error"`
	ResolverInherited     int64  `json:"resolver_inherited"`
	ResolverResolvedFiles int64  `json:"resolver_resolved_files"`
}

var tmdbAPIKeyParamRe = regexp.MustCompile(`(?i)(api_key=)[^&\s"']+`)

func sanitizeTMDBError(raw, apiKey string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = tmdbAPIKeyParamRe.ReplaceAllString(s, "${1}***")
	key := strings.TrimSpace(apiKey)
	if key != "" {
		s = strings.ReplaceAll(s, key, "***")
		if escaped := neturl.QueryEscape(key); escaped != "" && escaped != key {
			s = strings.ReplaceAll(s, escaped, "***")
		}
	}
	return s
}

func normalizeMediaType(raw string, season, episode int) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movie":
		return "movie"
	case "tv":
		return "tv"
	default:
		if season > 0 || episode > 0 {
			return "tv"
		}
		return "movie"
	}
}

func normalizeTMDBAPIBase(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return defaultTMDBAPIBase
	}
	return s
}

func normalizeTMDBImageBase(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		return defaultTMDBImageBase
	}
	return s
}

func resolvePosterBaseURL(rawImageBase string) string {
	s := normalizeTMDBImageBase(rawImageBase)
	lower := strings.ToLower(s)
	if strings.Contains(lower, "/t/p/") {
		return s
	}
	if strings.HasSuffix(lower, "/t/p") {
		return s + "/w342"
	}
	return s + "/t/p/w342"
}

func maskSecret(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return strings.Repeat("*", len(s))
	}
	return s[:4] + "…" + s[len(s)-4:]
}

func validateHTTPOrProxyURL(raw string, allowSocks bool) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	u, err := neturl.Parse(s)
	if err != nil || u == nil || strings.TrimSpace(u.Host) == "" {
		return fmt.Errorf("URL 格式无效: %s", s)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	case "socks5", "socks5h":
		if allowSocks {
			return nil
		}
	}
	return fmt.Errorf("不支持的协议: %s", u.Scheme)
}

func (s *Server) currentTMDBConfig() tmdbConfig {
	s.tmdbCfgMu.RLock()
	cfg := s.tmdbCfg
	s.tmdbCfgMu.RUnlock()
	cfg.APIBase = normalizeTMDBAPIBase(cfg.APIBase)
	cfg.ImageBase = normalizeTMDBImageBase(cfg.ImageBase)
	return cfg
}

func (s *Server) loadTMDBConfigFromDB() error {
	cfg := tmdbConfig{
		APIKey:    strings.TrimSpace(s.tmdbDefaultCfg.APIKey),
		APIBase:   normalizeTMDBAPIBase(s.tmdbDefaultCfg.APIBase),
		ImageBase: normalizeTMDBImageBase(s.tmdbDefaultCfg.ImageBase),
		Proxy:     strings.TrimSpace(s.tmdbDefaultCfg.Proxy),
	}
	var rows []GatewaySetting
	if err := s.db.Where("key IN ?", []string{
		settingKeyTMDBAPIKey,
		settingKeyTMDBAPIBase,
		settingKeyTMDBImageBase,
		settingKeyTMDBProxy,
	}).Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		val := strings.TrimSpace(row.Value)
		switch row.Key {
		case settingKeyTMDBAPIKey:
			cfg.APIKey = val
		case settingKeyTMDBAPIBase:
			cfg.APIBase = normalizeTMDBAPIBase(val)
		case settingKeyTMDBImageBase:
			cfg.ImageBase = normalizeTMDBImageBase(val)
		case settingKeyTMDBProxy:
			cfg.Proxy = val
		}
	}
	s.tmdbCfgMu.Lock()
	s.tmdbCfg = cfg
	s.tmdbCfgMu.Unlock()
	return nil
}

func (s *Server) upsertSetting(key, value string) error {
	row := GatewaySetting{
		Key:       key,
		Value:     strings.TrimSpace(value),
		UpdatedAt: time.Now().UTC(),
	}
	return s.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"}),
	}).Create(&row).Error
}

func (s *Server) buildTMDBHTTPClient(proxyRaw string) (*http.Client, error) {
	if s.tmdbCustomClient != nil {
		return s.tmdbCustomClient, nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	proxyRaw = strings.TrimSpace(proxyRaw)
	if proxyRaw != "" {
		pu, err := neturl.Parse(proxyRaw)
		if err != nil {
			return nil, fmt.Errorf("代理地址无效: %w", err)
		}
		tr.Proxy = http.ProxyURL(pu)
	} else {
		tr.Proxy = http.ProxyFromEnvironment
	}
	return &http.Client{
		Timeout:   defaultTMDBTimeout,
		Transport: tr,
	}, nil
}

func isTMDBCacheFresh(entry *GatewayTMDBCache, now time.Time) bool {
	if entry == nil || entry.FetchedAt.IsZero() {
		return false
	}
	age := now.Sub(entry.FetchedAt)
	switch entry.Status {
	case "ok":
		return age < tmdbOKCacheTTL
	case "not_found":
		return age < tmdbNotFoundCacheTTL
	case "error":
		return age < tmdbErrorCacheTTL
	default:
		return false
	}
}

func (s *Server) isTMDBConfigured() bool {
	return strings.TrimSpace(s.currentTMDBConfig().APIKey) != ""
}

func (s *Server) enqueueTMDBFetch(keys []tmdbKey, force bool) int {
	if len(keys) == 0 || !s.isTMDBConfigured() || s.tmdbQueue == nil {
		return 0
	}
	now := time.Now().UTC()

	var existing map[tmdbKey]GatewayTMDBCache
	if !force {
		existing = s.loadTMDBCacheMap(keys)
	}

	queued := 0
	for _, k := range keys {
		k.MediaType = normalizeMediaType(k.MediaType, 0, 0)
		if k.TMDBID <= 0 {
			continue
		}
		if !force {
			if c, ok := existing[k]; ok && isTMDBCacheFresh(&c, now) {
				continue
			}
		}
		s.tmdbInFlightMu.Lock()
		if _, busy := s.tmdbInFlight[k]; busy {
			s.tmdbInFlightMu.Unlock()
			continue
		}
		s.tmdbInFlight[k] = struct{}{}
		s.tmdbInFlightMu.Unlock()

		select {
		case s.tmdbQueue <- k:
			queued++
		default:
			s.tmdbInFlightMu.Lock()
			delete(s.tmdbInFlight, k)
			s.tmdbInFlightMu.Unlock()
			return queued
		}
	}
	return queued
}

func (s *Server) runTMDBWorker(ctx context.Context) {
	delay := s.tmdbFetchDelay
	for {
		select {
		case <-ctx.Done():
			return
		case key := <-s.tmdbQueue:
			func() {
				defer func() {
					s.tmdbInFlightMu.Lock()
					delete(s.tmdbInFlight, key)
					s.tmdbInFlightMu.Unlock()
				}()
				reqCtx, cancel := context.WithTimeout(ctx, defaultTMDBTimeout)
				defer cancel()
				_, _ = s.fetchAndCacheTMDB(reqCtx, key.MediaType, key.TMDBID)
			}()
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
	}
}

func (s *Server) loadTMDBCacheMap(keys []tmdbKey) map[tmdbKey]GatewayTMDBCache {
	out := make(map[tmdbKey]GatewayTMDBCache, len(keys))
	if len(keys) == 0 {
		return out
	}
	idSet := make(map[int]struct{}, len(keys))
	ids := make([]int, 0, len(keys))
	for _, k := range keys {
		if k.TMDBID <= 0 {
			continue
		}
		if _, exists := idSet[k.TMDBID]; !exists {
			idSet[k.TMDBID] = struct{}{}
			ids = append(ids, k.TMDBID)
		}
	}
	if len(ids) == 0 {
		return out
	}
	const chunkSize = 400
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		var rows []GatewayTMDBCache
		_ = s.db.Where("tmdb_id IN ?", ids[start:end]).Find(&rows).Error
		for _, r := range rows {
			out[tmdbKey{MediaType: normalizeMediaType(r.MediaType, 0, 0), TMDBID: r.TMDBID}] = r
		}
	}
	return out
}

func parseYearFromDate(raw string) int {
	s := strings.TrimSpace(raw)
	if len(s) < 4 {
		return 0
	}
	y, err := strconv.Atoi(s[:4])
	if err != nil || y < 1800 || y > 2100 {
		return 0
	}
	return y
}

func truncateStr(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func applyTMDBAuth(req *http.Request, q neturl.Values, apiKey string) {
	key := strings.TrimSpace(apiKey)
	if strings.HasPrefix(key, "eyJ") && len(key) > 60 {
		req.Header.Set("Authorization", "Bearer "+key)
		return
	}
	q.Set("api_key", key)
}

func (s *Server) fetchAndCacheTMDB(ctx context.Context, mediaType string, tmdbID int) (*GatewayTMDBCache, error) {
	mediaType = normalizeMediaType(mediaType, 0, 0)
	if tmdbID <= 0 {
		return nil, fmt.Errorf("invalid tmdb_id")
	}
	cfg := s.currentTMDBConfig()
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("TMDB API Key 未配置")
	}
	cli, err := s.buildTMDBHTTPClient(cfg.Proxy)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/%s/%d", normalizeTMDBAPIBase(cfg.APIBase), mediaType, tmdbID)
	u, err := neturl.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("language", "zh-CN")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	applyTMDBAuth(req, q, cfg.APIKey)
	u.RawQuery = q.Encode()
	req.URL = u
	req.Header.Set("Accept", "application/json")

	now := time.Now().UTC()
	entry := GatewayTMDBCache{
		MediaType: mediaType,
		TMDBID:    tmdbID,
		FetchedAt: now,
		UpdatedAt: now,
	}

	resp, err := cli.Do(req)
	if err != nil {
		cleanErr := sanitizeTMDBError(err.Error(), cfg.APIKey)
		entry.Status = "error"
		entry.LastError = truncateStr(cleanErr, 240)
		s.saveTMDBCacheEntry(&entry)
		return &entry, errors.New(cleanErr)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))

	if resp.StatusCode == http.StatusNotFound {
		entry.Status = "not_found"
		entry.LastError = "TMDB 未找到该条目"
		s.saveTMDBCacheEntry(&entry)
		return &entry, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		entry.Status = "error"
		entry.LastError = truncateStr(sanitizeTMDBError(fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))), cfg.APIKey), 240)
		s.saveTMDBCacheEntry(&entry)
		return &entry, fmt.Errorf("TMDB HTTP %d", resp.StatusCode)
	}

	var payload struct {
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
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		entry.Status = "error"
		entry.LastError = truncateStr("decode json: "+err.Error(), 240)
		s.saveTMDBCacheEntry(&entry)
		return &entry, err
	}

	if mediaType == "tv" {
		entry.Title = strings.TrimSpace(payload.Name)
		entry.OriginalTitle = strings.TrimSpace(payload.OriginalName)
		entry.Year = parseYearFromDate(payload.FirstAirDate)
	} else {
		entry.Title = strings.TrimSpace(payload.Title)
		entry.OriginalTitle = strings.TrimSpace(payload.OriginalTitle)
		entry.Year = parseYearFromDate(payload.ReleaseDate)
	}
	entry.PosterPath = strings.TrimSpace(payload.PosterPath)
	entry.BackdropPath = strings.TrimSpace(payload.BackdropPath)
	entry.Overview = strings.TrimSpace(payload.Overview)
	entry.VoteAverage = payload.VoteAverage
	entry.Status = "ok"
	entry.LastError = ""
	s.saveTMDBCacheEntry(&entry)
	return &entry, nil
}

func (s *Server) saveTMDBCacheEntry(entry *GatewayTMDBCache) {
	if s.db == nil || entry == nil {
		return
	}
	_ = s.db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "media_type"}, {Name: "tmdb_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"title", "original_title", "year", "poster_path", "backdrop_path",
			"overview", "vote_average", "status", "last_error", "fetched_at", "updated_at",
		}),
	}).Create(entry).Error
}

func (s *Server) queryTMDBCacheStats() (totalTitles, cachedOK, cachedNotFound, cachedError int64) {
	s.db.Raw(`
		SELECT COUNT(*) FROM (
			SELECT ` + normalizedMediaTypeSQL("r") + ` AS norm_type, r.tmdb_id
			FROM hexpool_resources AS r
			WHERE r.tmdb_id > 0
			GROUP BY norm_type, r.tmdb_id
		)
	`).Scan(&totalTitles)

	type statusCnt struct {
		Status string `gorm:"column:status"`
		Cnt    int64  `gorm:"column:cnt"`
	}
	var rows []statusCnt
	_ = s.db.Model(&GatewayTMDBCache{}).
		Select("status, COUNT(*) AS cnt").
		Group("status").
		Scan(&rows).Error
	for _, r := range rows {
		switch r.Status {
		case "ok":
			cachedOK = r.Cnt
		case "not_found":
			cachedNotFound = r.Cnt
		case "error":
			cachedError = r.Cnt
		}
	}
	return totalTitles, cachedOK, cachedNotFound, cachedError
}

func (s *Server) buildTMDBSettingsView() tmdbSettingsView {
	cfg := s.currentTMDBConfig()
	totalTitles, cachedOK, cachedNotFound, cachedError := s.queryTMDBCacheStats()
	pending := totalTitles - cachedOK - cachedNotFound
	if pending < 0 {
		pending = 0
	}
	queueLen := 0
	if s.tmdbQueue != nil {
		queueLen = len(s.tmdbQueue)
	}
	unmatchedFiles, unmatchedTitles, resMatched, resNotFound, resError := s.queryTMDBResolverStats()
	return tmdbSettingsView{
		APIKeySet:             strings.TrimSpace(cfg.APIKey) != "",
		APIKeyMasked:          maskSecret(cfg.APIKey),
		APIBase:               cfg.APIBase,
		ImageBase:             cfg.ImageBase,
		PosterBaseURL:         resolvePosterBaseURL(cfg.ImageBase),
		Proxy:                 cfg.Proxy,
		TotalTitles:           totalTitles,
		CachedOK:              cachedOK,
		CachedNotFound:        cachedNotFound,
		CachedError:           cachedError,
		PendingCount:          pending,
		QueueLen:              queueLen,
		UnmatchedFiles:        unmatchedFiles,
		UnmatchedTitles:       unmatchedTitles,
		ResolverRunning:       s.isTMDBResolverRunning(),
		ResolverMatched:       resMatched,
		ResolverNotFound:      resNotFound,
		ResolverError:         resError,
		ResolverInherited:     s.tmdbResolverInherited.Load(),
		ResolverResolvedFiles: s.tmdbResolverResolved.Load(),
	}
}

func (s *Server) handleAdminGetTMDBSettings(c *gin.Context) {
	c.JSON(http.StatusOK, s.buildTMDBSettingsView())
}

func (s *Server) handleAdminUpdateTMDBSettings(c *gin.Context) {
	var req struct {
		APIKey      *string `json:"api_key"`
		ClearAPIKey bool    `json:"clear_api_key"`
		APIBase     *string `json:"api_base"`
		ImageBase   *string `json:"image_base"`
		Proxy       *string `json:"proxy"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	cur := s.currentTMDBConfig()
	next := cur

	if req.ClearAPIKey {
		next.APIKey = ""
	} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		next.APIKey = strings.TrimSpace(*req.APIKey)
	}
	if req.APIBase != nil {
		v := strings.TrimSpace(*req.APIBase)
		if v != "" {
			if err := validateHTTPOrProxyURL(v, false); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "TMDB API 地址无效: " + err.Error()})
				return
			}
		}
		next.APIBase = normalizeTMDBAPIBase(v)
	}
	if req.ImageBase != nil {
		v := strings.TrimSpace(*req.ImageBase)
		if v != "" {
			if err := validateHTTPOrProxyURL(v, false); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "海报图片地址无效: " + err.Error()})
				return
			}
		}
		next.ImageBase = normalizeTMDBImageBase(v)
	}
	if req.Proxy != nil {
		v := strings.TrimSpace(*req.Proxy)
		if v != "" {
			if err := validateHTTPOrProxyURL(v, true); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "代理地址无效: " + err.Error()})
				return
			}
		}
		next.Proxy = v
	}

	err := s.db.Transaction(func(tx *gorm.DB) error {
		pairs := map[string]string{
			settingKeyTMDBAPIKey:    next.APIKey,
			settingKeyTMDBAPIBase:   next.APIBase,
			settingKeyTMDBImageBase: next.ImageBase,
			settingKeyTMDBProxy:     next.Proxy,
		}
		now := time.Now().UTC()
		for k, v := range pairs {
			row := GatewaySetting{Key: k, Value: v, UpdatedAt: now}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "key"}},
				DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"}),
			}).Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存配置失败: " + err.Error()})
		return
	}

	s.tmdbCfgMu.Lock()
	s.tmdbCfg = next
	s.tmdbCfgMu.Unlock()

	connChanged := next.APIKey != cur.APIKey || next.APIBase != cur.APIBase || next.Proxy != cur.Proxy
	queued := 0
	if strings.TrimSpace(next.APIKey) != "" {
		if connChanged {
			_ = s.db.Where("status = ?", "error").Delete(&GatewayTMDBCache{}).Error
			_ = s.db.Where("status = ?", "error").Delete(&GatewayTMDBSearchCache{}).Error
		}
		queued = s.enqueueMissingTMDBTitles(false, tmdbSyncQueueBufferSize)
		s.triggerTMDBResolver(false)
	}

	view := s.buildTMDBSettingsView()
	c.JSON(http.StatusOK, gin.H{
		"settings": view,
		"queued":   queued,
		"message":  "TMDB 设置已保存",
	})
}

func (s *Server) handleAdminTestTMDBSettings(c *gin.Context) {
	var req struct {
		APIKey  string `json:"api_key"`
		APIBase string `json:"api_base"`
		Proxy   string `json:"proxy"`
	}
	_ = c.ShouldBindJSON(&req)

	cur := s.currentTMDBConfig()
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		apiKey = cur.APIKey
	}
	if apiKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先填写 TMDB API Key 或 Read Access Token"})
		return
	}
	apiBase := normalizeTMDBAPIBase(req.APIBase)
	if strings.TrimSpace(req.APIBase) == "" {
		apiBase = cur.APIBase
	}
	if err := validateHTTPOrProxyURL(apiBase, false); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "TMDB API 地址无效: " + err.Error()})
		return
	}
	proxyRaw := strings.TrimSpace(req.Proxy)
	if proxyRaw == "" && req.APIKey == "" && req.APIBase == "" {
		proxyRaw = cur.Proxy
	}
	if proxyRaw != "" {
		if err := validateHTTPOrProxyURL(proxyRaw, true); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "代理地址无效: " + err.Error()})
			return
		}
	}

	cli, err := s.buildTMDBHTTPClient(proxyRaw)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	u, err := neturl.Parse(apiBase + "/configuration")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	q := u.Query()
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	applyTMDBAuth(httpReq, q, apiKey)
	u.RawQuery = q.Encode()
	httpReq.URL = u
	httpReq.Header.Set("Accept", "application/json")

	start := time.Now()
	resp, err := cli.Do(httpReq)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "连接 TMDB 失败: " + sanitizeTMDBError(err.Error(), apiKey), "latency_ms": latencyMs})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("TMDB 返回 HTTP %d", resp.StatusCode)
		if resp.StatusCode == http.StatusUnauthorized {
			msg = "TMDB API Key / Token 无效（HTTP 401）"
		}
		c.JSON(http.StatusBadGateway, gin.H{
			"error":      msg,
			"detail":     truncateStr(string(body), 200),
			"latency_ms": latencyMs,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"latency_ms": latencyMs,
		"message":    fmt.Sprintf("TMDB 连接正常（%d ms）", latencyMs),
	})
}

func (s *Server) enqueueMissingTMDBTitles(force bool, limit int) int {
	if !s.isTMDBConfigured() {
		return 0
	}
	if limit <= 0 || limit > tmdbSyncQueueBufferSize {
		limit = tmdbSyncQueueBufferSize
	}
	type titleRow struct {
		NormType string `gorm:"column:norm_type"`
		TMDBID   int    `gorm:"column:tmdb_id"`
	}
	var rows []titleRow
	normExpr := normalizedMediaTypeSQL("r")
	if force {
		_ = s.db.Raw(`
			SELECT `+normExpr+` AS norm_type, r.tmdb_id AS tmdb_id
			FROM hexpool_resources AS r
			WHERE r.tmdb_id > 0
			GROUP BY norm_type, r.tmdb_id
			ORDER BY MAX(r.updated_at) DESC
			LIMIT ?
		`, limit).Scan(&rows).Error
	} else {
		now := time.Now().UTC()
		okCutoff := now.Add(-tmdbOKCacheTTL)
		nfCutoff := now.Add(-tmdbNotFoundCacheTTL)
		errCutoff := now.Add(-tmdbErrorCacheTTL)
		_ = s.db.Raw(`
			SELECT t.norm_type, t.tmdb_id
			FROM (
				SELECT `+normExpr+` AS norm_type, r.tmdb_id AS tmdb_id, MAX(r.updated_at) AS latest_at
				FROM hexpool_resources AS r
				WHERE r.tmdb_id > 0
				GROUP BY norm_type, r.tmdb_id
			) AS t
			LEFT JOIN hexpool_tmdb_cache AS c
				ON c.media_type = t.norm_type AND c.tmdb_id = t.tmdb_id
			WHERE c.id IS NULL
				OR (c.status = 'ok' AND c.fetched_at < ?)
				OR (c.status = 'not_found' AND c.fetched_at < ?)
				OR (c.status = 'error' AND c.fetched_at < ?)
				OR c.status NOT IN ('ok', 'not_found', 'error')
			ORDER BY t.latest_at DESC
			LIMIT ?
		`, okCutoff, nfCutoff, errCutoff, limit).Scan(&rows).Error
	}
	keys := make([]tmdbKey, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, tmdbKey{MediaType: r.NormType, TMDBID: r.TMDBID})
	}
	return s.enqueueTMDBFetch(keys, force)
}

func (s *Server) handleAdminSyncTMDB(c *gin.Context) {
	if !s.isTMDBConfigured() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先配置 TMDB API Key"})
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	_ = c.ShouldBindJSON(&req)
	// Explicit sync always clears previous transient error cache so failed posters retry immediately.
	_ = s.db.Where("status = ?", "error").Delete(&GatewayTMDBCache{}).Error
	queued := s.enqueueMissingTMDBTitles(req.Force, tmdbSyncQueueBufferSize)
	view := s.buildTMDBSettingsView()
	c.JSON(http.StatusOK, gin.H{
		"queued":   queued,
		"settings": view,
		"message":  fmt.Sprintf("已加入后台补全队列 %d 部作品", queued),
	})
}
