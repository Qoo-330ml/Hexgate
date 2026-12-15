package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

const redir302AdminTimeout = 3 * time.Second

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

	seen := map[int]bool{2083: true}
	endpoints := []string{"http://127.0.0.1:2083"}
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
	client := &http.Client{Timeout: redir302AdminTimeout}
	removed := 0
	for _, base := range endpoints {
		ctx, cancel := context.WithTimeout(context.Background(), redir302AdminTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(base, "/")+"/admin/direct-cache", nil)
		if err != nil {
			cancel()
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		var out struct {
			Removed int `json:"removed"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out)
		resp.Body.Close()
		cancel()
		removed += out.Removed
	}
	return removed
}

func getPlaybackDirectCacheHandler(c *gin.Context) {
	cfg, _ := gcfg.Load(configPath)
	endpoints := redir302AdminEndpoints(cfg)
	q := strings.ToLower(strings.TrimSpace(c.Query("q")))

	client := &http.Client{Timeout: redir302AdminTimeout}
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

	seenKeys := make(map[string]struct{})
	for _, base := range endpoints {
		ctx, cancel := context.WithTimeout(c.Request.Context(), redir302AdminTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/admin/direct-cache", nil)
		if err != nil {
			cancel()
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		cancel()
		if readErr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		var parsed redir302DirectCacheResp
		if json.Unmarshal(body, &parsed) != nil {
			continue
		}
		reachable++
		if parsed.CacheTTL > 0 {
			cacheTTL = parsed.CacheTTL
		}
		playbackPreheat = parsed.PlaybackPreheat
		detailPreheatEnabled = parsed.DetailPreheatEnabled
		if parsed.DetailPreheatDelayMs > 0 {
			detailPreheatDelayMs = parsed.DetailPreheatDelayMs
		}
		for _, item := range parsed.Items {
			if _, dup := seenKeys[item.Key]; dup {
				continue
			}
			seenKeys[item.Key] = struct{}{}
			item.Endpoint = base
			if q != "" && !directCacheItemMatchesQuery(item, q) {
				continue
			}
			items = append(items, item)
		}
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

func directCacheItemMatchesQuery(item directCacheItemView, q string) bool {
	return strings.Contains(strings.ToLower(item.FileName), q) ||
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

	client := &http.Client{Timeout: redir302AdminTimeout}
	removed := 0
	reachable := 0
	for _, base := range endpoints {
		targetURL := strings.TrimRight(base, "/") + "/admin/direct-cache"
		if key != "" {
			targetURL += "?key=" + neturl.QueryEscape(key)
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), redir302AdminTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, targetURL, nil)
		if err != nil {
			cancel()
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		var out struct {
			Removed int `json:"removed"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out)
		resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusOK {
			reachable++
			removed += out.Removed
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
