package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

const redir302AdminTimeout = 3 * time.Second

// Shared pooled HTTP client for local redir302 admin endpoints.
var redir302AdminHTTPClient = &http.Client{
	Timeout: redir302AdminTimeout,
	Transport: &http.Transport{
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
	},
}

// redir302AdminEndpointsOverride allows unit tests to inject mock redir302 endpoints.
var (
	redir302AdminOverrideMu sync.RWMutex
	redir302AdminOverride   []string
)

func setRedir302AdminEndpointsForTest(urls []string) func() {
	redir302AdminOverrideMu.Lock()
	prev := redir302AdminOverride
	redir302AdminOverride = append([]string(nil), urls...)
	redir302AdminOverrideMu.Unlock()
	return func() {
		redir302AdminOverrideMu.Lock()
		redir302AdminOverride = prev
		redir302AdminOverrideMu.Unlock()
	}
}

func redir302AdminEndpoints(cfg *gcfg.Config) []string {
	redir302AdminOverrideMu.RLock()
	override := append([]string(nil), redir302AdminOverride...)
	redir302AdminOverrideMu.RUnlock()
	if len(override) > 0 {
		return override
	}

	mainPort := gcfg.DefaultPlaybackPort
	if cfg != nil {
		mainPort = cfg.EffectivePlaybackPort()
	}
	seen := map[int]bool{mainPort: true}
	endpoints := []string{fmt.Sprintf("http://127.0.0.1:%d", mainPort)}
	if cfg != nil {
		for _, srv := range cfg.Emby.AdditionalServers {
			if !srv.Enabled || srv.Port <= 0 || seen[srv.Port] {
				continue
			}
			seen[srv.Port] = true
			endpoints = append(endpoints, fmt.Sprintf("http://127.0.0.1:%d", srv.Port))
		}
	}
	return endpoints
}

type directCacheItemView struct {
	Key             string    `json:"key"`
	DisplayName     string    `json:"display_name,omitempty"`
	FileName        string    `json:"file_name"`
	Source          string    `json:"source"`
	PickCode        string    `json:"pick_code,omitempty"`
	UserAgent       string    `json:"user_agent,omitempty"`
	DriverName      string    `json:"driver_name"`
	DriverType      string    `json:"driver_type"`
	AccountName     string    `json:"account_name"`
	CDNHost         string    `json:"cdn_host,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	ExpiresAt       time.Time `json:"expires_at"`
	TTLRemainingSec int64     `json:"ttl_remaining_sec"`
	Endpoint        string    `json:"endpoint,omitempty"`
}

type redir302DirectCacheResp struct {
	Count                int                   `json:"count"`
	Items                []directCacheItemView `json:"items"`
	CacheTTL             int                   `json:"cache_ttl"`
	PlaybackPreheat      bool                  `json:"playback_preheat"`
	DetailPreheatEnabled bool                  `json:"detail_preheat_enabled"`
	DetailPreheatDelayMs int                   `json:"detail_preheat_delay_ms"`
}

func invalidateAllRedir302Caches(cfg *gcfg.Config) int {
	endpoints := redir302AdminEndpoints(cfg)
	if len(endpoints) == 0 {
		return 0
	}
	results := make([]int, len(endpoints))
	var wg sync.WaitGroup
	for i, base := range endpoints {
		wg.Add(1)
		go func(idx int, ep string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), redir302AdminTimeout)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(ep, "/")+"/admin/direct-cache", nil)
			if err != nil {
				return
			}
			resp, err := redir302AdminHTTPClient.Do(req)
			if err != nil {
				return
			}
			var out struct {
				Removed int `json:"removed"`
			}
			_ = json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			results[idx] = out.Removed
		}(i, base)
	}
	wg.Wait()
	removed := 0
	for _, n := range results {
		removed += n
	}
	return removed
}

func getPlaybackDirectCacheHandler(c *gin.Context) {
	cfg, _ := gcfg.Load(configPath)
	endpoints := redir302AdminEndpoints(cfg)
	q := strings.ToLower(strings.TrimSpace(c.Query("q")))

	items := make([]directCacheItemView, 0)
	reachable := 0
	cacheTTL := 300
	playbackPreheat := true
	detailPreheatEnabled := true
	detailPreheatDelayMs := 800
	if cfg != nil {
		if cfg.Cookies.CacheTTL > 0 {
			cacheTTL = cfg.Cookies.CacheTTL
		}
		playbackPreheat = cfg.Emby.IsPlaybackPreheatEnabled()
		detailPreheatEnabled = cfg.Emby.IsDetailPreheatEnabled()
		detailPreheatDelayMs = cfg.Emby.EffectiveDetailPreheatDelayMs()
	}

	type endpointFetchResult struct {
		base   string
		ok     bool
		parsed redir302DirectCacheResp
	}
	fetched := make([]endpointFetchResult, len(endpoints))
	var wg sync.WaitGroup
	for i, base := range endpoints {
		wg.Add(1)
		go func(idx int, ep string) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(c.Request.Context(), redir302AdminTimeout)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(ep, "/")+"/admin/direct-cache", nil)
			if err != nil {
				return
			}
			resp, err := redir302AdminHTTPClient.Do(req)
			if err != nil {
				return
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			_ = resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusOK {
				return
			}
			var parsed redir302DirectCacheResp
			if json.Unmarshal(body, &parsed) != nil {
				return
			}
			fetched[idx] = endpointFetchResult{base: ep, ok: true, parsed: parsed}
		}(i, base)
	}
	wg.Wait()

	seenKeys := make(map[string]struct{})
	for _, res := range fetched {
		if !res.ok {
			continue
		}
		reachable++
		if res.parsed.CacheTTL > 0 {
			cacheTTL = res.parsed.CacheTTL
		}
		playbackPreheat = res.parsed.PlaybackPreheat
		detailPreheatEnabled = res.parsed.DetailPreheatEnabled
		if res.parsed.DetailPreheatDelayMs > 0 {
			detailPreheatDelayMs = res.parsed.DetailPreheatDelayMs
		}
		for _, item := range res.parsed.Items {
			if _, dup := seenKeys[item.Key]; dup {
				continue
			}
			seenKeys[item.Key] = struct{}{}
			item.Endpoint = res.base
			items = append(items, item)
		}
	}

	enrichDirectCacheItemsFromDB(items, store)

	if q != "" {
		filtered := items[:0]
		for _, item := range items {
			if directCacheItemMatchesQuery(item, q) {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}

	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.After(items[j].CreatedAt)
		}
		return items[i].Key < items[j].Key
	})

	c.JSON(http.StatusOK, gin.H{
		"available":               reachable > 0,
		"reachable_endpoints":     reachable,
		"total_endpoints":         len(endpoints),
		"count":                   len(items),
		"items":                   items,
		"cache_ttl":               cacheTTL,
		"playback_preheat":        playbackPreheat,
		"detail_preheat_enabled":  detailPreheatEnabled,
		"detail_preheat_delay_ms": detailPreheatDelayMs,
	})
}

func directCacheBaseName(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.HasPrefix(p, "pickcode:") || strings.HasPrefix(p, "__pickcode:") || strings.HasPrefix(p, "id:") {
		return ""
	}
	if strings.HasPrefix(p, "storage:") {
		rest := strings.TrimPrefix(p, "storage:")
		if idx := strings.Index(rest, ":/"); idx >= 0 {
			p = rest[idx+1:]
		} else if idx := strings.Index(rest, ":"); idx >= 0 {
			p = rest[idx+1:]
		}
	}
	if strings.HasPrefix(p, "id:") || strings.HasSuffix(p, "/") {
		return ""
	}
	p = strings.ReplaceAll(p, "\\", "/")
	base := strings.TrimSpace(path.Base(p))
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	return base
}

func formatOrganizerDisplayName(title string, year, season, episode int) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	switch {
	case season > 0 && episode > 0:
		return fmt.Sprintf("%s S%02dE%02d", title, season, episode)
	case episode > 0:
		return fmt.Sprintf("%s E%02d", title, episode)
	case season > 0:
		return fmt.Sprintf("%s S%02d", title, season)
	case year > 0 && !strings.Contains(title, strconv.Itoa(year)):
		return fmt.Sprintf("%s (%d)", title, year)
	default:
		return title
	}
}

func enrichDirectCacheItemsFromDB(items []directCacheItemView, st *database.Store) {
	if len(items) == 0 {
		return
	}
	pickCodeSet := make(map[string]struct{})
	pickCodes := make([]string, 0, len(items))
	for i := range items {
		if strings.TrimSpace(items[i].FileName) == "" && strings.TrimSpace(items[i].PickCode) == "" {
			items[i].FileName = directCacheBaseName(items[i].Source)
		}
		pc := strings.TrimSpace(items[i].PickCode)
		if pc == "" {
			continue
		}
		if strings.TrimSpace(items[i].DisplayName) != "" && strings.TrimSpace(items[i].FileName) != "" {
			continue
		}
		if _, exists := pickCodeSet[pc]; !exists {
			pickCodeSet[pc] = struct{}{}
			pickCodes = append(pickCodes, pc)
		}
	}
	if len(pickCodes) == 0 || st == nil || st.DB == nil {
		return
	}

	displayByPC := make(map[string]string, len(pickCodes))
	fileByPC := make(map[string]string, len(pickCodes))

	// 1. 整理记录（兼具刮削片名与目标/原始文件名）
	type orgRow struct {
		PickCode     string
		TMDBTitle    string
		TMDBYear     int
		Season       int
		Episode      int
		TargetName   string
		OriginalName string
	}
	var orgRows []orgRow
	if err := st.DB.Table("organizer_records").
		Select("pick_code, tmdb_title, tmdb_year, season, episode, target_name, original_name").
		Where("pick_code IN ?", pickCodes).
		Order("updated_at DESC").
		Find(&orgRows).Error; err == nil {
		for _, row := range orgRows {
			pc := strings.TrimSpace(row.PickCode)
			if pc == "" {
				continue
			}
			if _, ok := displayByPC[pc]; !ok {
				if dn := formatOrganizerDisplayName(row.TMDBTitle, row.TMDBYear, row.Season, row.Episode); dn != "" {
					displayByPC[pc] = dn
				}
			}
			if _, ok := fileByPC[pc]; !ok {
				if fn := strings.TrimSpace(row.TargetName); fn != "" {
					fileByPC[pc] = fn
				} else if fn := strings.TrimSpace(row.OriginalName); fn != "" {
					fileByPC[pc] = fn
				}
			}
		}
	}

	missingFilePCs := func() []string {
		out := make([]string, 0, len(pickCodes))
		for _, pc := range pickCodes {
			if fileByPC[pc] == "" {
				out = append(out, pc)
			}
		}
		return out
	}

	// 2. 本地 115 文件索引表 files
	if rem := missingFilePCs(); len(rem) > 0 {
		type fileRow struct {
			PickCode string
			Name     string
			Path     string
		}
		var rows []fileRow
		if err := st.DB.Table("files").
			Select("pick_code, name, path").
			Where("pick_code IN ?", rem).
			Order("updated_at DESC").
			Find(&rows).Error; err == nil {
			for _, row := range rows {
				pc := strings.TrimSpace(row.PickCode)
				if pc == "" || fileByPC[pc] != "" {
					continue
				}
				if fn := strings.TrimSpace(row.Name); fn != "" {
					fileByPC[pc] = fn
				} else if fn := directCacheBaseName(row.Path); fn != "" {
					fileByPC[pc] = fn
				}
			}
		}
	}

	// 3. 远端文件缓存表 remote_file_cache
	if rem := missingFilePCs(); len(rem) > 0 {
		type remoteRow struct {
			PickCode string
			Name     string
			Path     string
		}
		var rows []remoteRow
		if err := st.DB.Table("remote_file_cache").
			Select("pick_code, name, path").
			Where("pick_code IN ?", rem).
			Order("updated_at DESC").
			Find(&rows).Error; err == nil {
			for _, row := range rows {
				pc := strings.TrimSpace(row.PickCode)
				if pc == "" || fileByPC[pc] != "" {
					continue
				}
				if fn := strings.TrimSpace(row.Name); fn != "" {
					fileByPC[pc] = fn
				} else if fn := directCacheBaseName(row.Path); fn != "" {
					fileByPC[pc] = fn
				}
			}
		}
	}

	// 4. 路径-PickCode 映射表 path_pickcode
	if rem := missingFilePCs(); len(rem) > 0 {
		type ppRow struct {
			PickCode string
			Path     string
		}
		var rows []ppRow
		if err := st.DB.Table("path_pickcode").
			Select("pick_code, path").
			Where("pick_code IN ?", rem).
			Order("updated_at DESC").
			Find(&rows).Error; err == nil {
			for _, row := range rows {
				pc := strings.TrimSpace(row.PickCode)
				if pc == "" || fileByPC[pc] != "" {
					continue
				}
				if fn := directCacheBaseName(row.Path); fn != "" {
					fileByPC[pc] = fn
				}
			}
		}
	}

	for i := range items {
		pc := strings.TrimSpace(items[i].PickCode)
		if pc == "" {
			continue
		}
		if strings.TrimSpace(items[i].DisplayName) == "" {
			if dn := displayByPC[pc]; dn != "" {
				items[i].DisplayName = dn
			}
		}
		if strings.TrimSpace(items[i].FileName) == "" {
			if fn := fileByPC[pc]; fn != "" {
				items[i].FileName = fn
			}
		}
	}
}

func directCacheItemMatchesQuery(item directCacheItemView, q string) bool {
	return strings.Contains(strings.ToLower(item.DisplayName), q) ||
		strings.Contains(strings.ToLower(item.FileName), q) ||
		strings.Contains(strings.ToLower(item.PickCode), q) ||
		strings.Contains(strings.ToLower(item.Source), q) ||
		strings.Contains(strings.ToLower(item.AccountName), q) ||
		strings.Contains(strings.ToLower(item.DriverName), q) ||
		strings.Contains(strings.ToLower(item.CDNHost), q) ||
		strings.Contains(strings.ToLower(item.UserAgent), q)
}

func deletePlaybackDirectCacheHandler(c *gin.Context) {
	cfg, _ := gcfg.Load(configPath)
	endpoints := redir302AdminEndpoints(cfg)

	key := strings.TrimSpace(c.Query("key"))
	if key == "" {
		rawParam := strings.TrimPrefix(c.Param("key"), "/")
		if rawParam != "" {
			if decoded, err := neturl.PathUnescape(rawParam); err == nil {
				key = strings.TrimSpace(decoded)
			} else {
				key = strings.TrimSpace(rawParam)
			}
		}
	}

	type deleteResult struct {
		reachable bool
		removed   int
	}
	results := make([]deleteResult, len(endpoints))
	var wg sync.WaitGroup
	for i, base := range endpoints {
		wg.Add(1)
		go func(idx int, ep string) {
			defer wg.Done()
			targetURL := strings.TrimRight(ep, "/") + "/admin/direct-cache"
			if key != "" {
				targetURL += "?key=" + neturl.QueryEscape(key)
			}
			ctx, cancel := context.WithTimeout(c.Request.Context(), redir302AdminTimeout)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, targetURL, nil)
			if err != nil {
				return
			}
			resp, err := redir302AdminHTTPClient.Do(req)
			if err != nil {
				return
			}
			var out struct {
				Removed int `json:"removed"`
			}
			_ = json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				results[idx] = deleteResult{reachable: true, removed: out.Removed}
			}
		}(i, base)
	}
	wg.Wait()

	removed := 0
	reachable := 0
	for _, r := range results {
		if r.reachable {
			reachable++
			removed += r.removed
		}
	}

	if store != nil {
		if key != "" {
			hexlog.New("info", "playback", "playback.direct_cache_deleted").
				Narrative("已手动清理单条 302 直链缓存").
				Group("直链缓存", hexlog.Mono("缓存键", key), hexlog.F("移除条目", fmt.Sprintf("%d", removed))).
				Emit(store)
		} else {
			hexlog.New("info", "playback", "playback.direct_cache_cleared").
				Narrative("已手动清空全部活跃 302 直链缓存（共移除 %d 条）", removed).
				Group("直链缓存", hexlog.F("移除条目", fmt.Sprintf("%d", removed))).
				Emit(store)
		}
	}
	PublishServerEvent("playback", map[string]any{
		"action":  "direct_cache_invalidated",
		"key":     key,
		"removed": removed,
	})

	c.JSON(http.StatusOK, gin.H{
		"status":    "ok",
		"available": reachable > 0,
		"removed":   removed,
		"key":       key,
	})
}
