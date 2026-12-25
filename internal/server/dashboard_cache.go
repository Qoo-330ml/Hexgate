package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/httpx"
	"golang.org/x/sync/singleflight"
)

const (
	// embyStatsCacheTTL 是 Emby 远端统计结果的成功缓存时间。前端每 30 秒拉取一次总览，
	// 45 秒的 TTL 可以命中大部分请求，同时保证库内变化能在一分钟左右反映到面板上。
	embyStatsCacheTTL = 45 * time.Second
	// embyStatsFailureCacheTTL 是远端请求失败（含只成功一半）时的缓存时间。它必须不
	// 小于前端的 30 秒轮询间隔，否则每次刷新都会重新阻塞在 Emby 超时上；同时又远小于
	// 成功 TTL，Emby 恢复后能较快回到正常数据。
	embyStatsFailureCacheTTL = 30 * time.Second
	// embyStatsHTTPTimeout 是单次 Emby 请求的超时时间。
	embyStatsHTTPTimeout = 5 * time.Second
)

// embyStatsRemote 是 Emby 远端统计结果，不含依赖本地库的 seven_days_added。
type embyStatsRemote struct {
	available bool
	movies    int
	series    int
	users     int
	// complete 表示 /Items/Counts 与 /Users 两个请求都成功。只有完整成功才使用
	// 成功 TTL，否则按失败 TTL 缓存，保证缺失的部分能尽快补上。
	complete bool
}

var (
	// dashboardEmbyStatsCache 是 Emby 远端统计的进程内缓存，按 emby URL+apiKey 做 key。
	dashboardEmbyStatsCache = newEmbyStatsCache()
	// embyStatsHTTPClient 是共享连接池的复用客户端，避免退回 http.DefaultTransport（MaxIdleConnsPerHost=2）。
	embyStatsHTTPClient = httpx.NewClient(embyStatsHTTPTimeout)
	// dashboardEmbyStatsGroup 按 cache key 合并并发的冷缓存请求，避免同一 key 在
	// 缓存未命中时被反复打到 Emby 上。
	dashboardEmbyStatsGroup singleflight.Group
)

// embyStatsCache 是带 TTL 的单条缓存。key 变化（例如用户改了 Emby 地址或 API Key）
// 时自动失效，不需要额外的通知机制。
type embyStatsCache struct {
	mu         sync.Mutex
	successTTL time.Duration
	failureTTL time.Duration
	now        func() time.Time

	key       string
	stats     embyStatsRemote
	expiresAt time.Time
}

func newEmbyStatsCache() *embyStatsCache {
	return &embyStatsCache{
		successTTL: embyStatsCacheTTL,
		failureTTL: embyStatsFailureCacheTTL,
		now:        time.Now,
	}
}

func (c *embyStatsCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// load 返回 key 对应的未过期缓存值。
func (c *embyStatsCache) load(key string) (embyStatsRemote, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key == "" || c.key != key {
		return embyStatsRemote{}, false
	}
	if !c.currentTime().Before(c.expiresAt) {
		return embyStatsRemote{}, false
	}
	return c.stats, true
}

// store 写入缓存。只有两个远端请求都成功时才用成功 TTL；部分失败或整体失败都按
// 失败 TTL 缓存。failureTTL 为 0（或负数）时失败结果完全不缓存。
func (c *embyStatsCache) store(key string, stats embyStatsRemote) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ttl := c.successTTL
	if !stats.complete {
		ttl = c.failureTTL
	}
	if ttl <= 0 {
		c.key = ""
		c.stats = embyStatsRemote{}
		c.expiresAt = time.Time{}
		return
	}
	c.key = key
	c.stats = stats
	c.expiresAt = c.currentTime().Add(ttl)
}

// invalidate 清空缓存，供配置变更等场景使用。
func (c *embyStatsCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.key = ""
	c.stats = embyStatsRemote{}
	c.expiresAt = time.Time{}
}

func embyStatsCacheKey(embyURL, apiKey string) string {
	return embyURL + "\x00" + apiKey
}

// loadEmbyStatsRemote 命中缓存时直接返回；未命中时按 cache key 用 singleflight 合并
// 并发请求，同一 key 同时只发一组远端请求。
func loadEmbyStatsRemote(embyURL, apiKey string) embyStatsRemote {
	key := embyStatsCacheKey(embyURL, apiKey)
	if cached, ok := dashboardEmbyStatsCache.load(key); ok {
		return cached
	}
	value, _, _ := dashboardEmbyStatsGroup.Do(key, func() (any, error) {
		// 双检：等待其它 goroutine 拉取期间缓存可能已经写入。
		if cached, ok := dashboardEmbyStatsCache.load(key); ok {
			return cached, nil
		}
		stats := fetchEmbyStatsRemote(embyURL, apiKey)
		dashboardEmbyStatsCache.store(key, stats)
		return stats, nil
	})
	stats, ok := value.(embyStatsRemote)
	if !ok {
		return embyStatsRemote{}
	}
	return stats
}

// fetchEmbyStatsRemote 并发请求 /Items/Counts 与 /Users，两者互不依赖，
// 总耗时约等于较慢的那个请求而不是两者之和。
func fetchEmbyStatsRemote(embyURL, apiKey string) embyStatsRemote {
	var (
		stats    embyStatsRemote
		movies   int
		series   int
		users    int
		countsOK bool
		usersOK  bool
		wg       sync.WaitGroup
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		movies, series, countsOK = fetchEmbyItemCounts(embyStatsHTTPClient, embyURL, apiKey)
	}()
	go func() {
		defer wg.Done()
		users, usersOK = fetchEmbyUsers(embyStatsHTTPClient, embyURL, apiKey)
	}()
	wg.Wait()

	if countsOK {
		stats.available = true
		stats.movies = movies
		stats.series = series
	}
	if usersOK {
		stats.available = true
		stats.users = users
	}
	// 两个请求都成功才算完整结果（走成功 TTL）；任一侧失败时已拿到的部分值照旧返回，
	// available 语义不变，但整体按失败 TTL 缓存以便尽快补齐。
	stats.complete = countsOK && usersOK
	return stats
}

func fetchEmbyItemCounts(client *http.Client, embyURL, apiKey string) (movies, series int, ok bool) {
	body, ok := fetchEmbyResponseBody(client, fmt.Sprintf("%s/Items/Counts?api_key=%s", embyURL, apiKey))
	if !ok {
		return 0, 0, false
	}
	var counts struct {
		MovieCount  int `json:"MovieCount"`
		SeriesCount int `json:"SeriesCount"`
	}
	if err := json.Unmarshal(body, &counts); err != nil {
		return 0, 0, false
	}
	return counts.MovieCount, counts.SeriesCount, true
}

func fetchEmbyUsers(client *http.Client, embyURL, apiKey string) (int, bool) {
	body, ok := fetchEmbyResponseBody(client, fmt.Sprintf("%s/Users?api_key=%s", embyURL, apiKey))
	if !ok {
		return 0, false
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return 0, false
	}
	return len(raw), true
}

// fetchEmbyResponseBody 读取完整响应体并在函数返回前关闭，避免 defer 写在循环或
// 长生命周期函数里导致连接迟迟不释放。
func fetchEmbyResponseBody(client *http.Client, targetURL string) ([]byte, bool) {
	resp, err := client.Get(targetURL)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, false
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false
	}
	return body, true
}
