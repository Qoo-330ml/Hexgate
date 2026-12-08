package plugins

import (
	"context"
	"fmt"
	"net/http"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/httpx"
)

const (
	// embySourceCacheTTL 是「Emby item → 115 源」快路径缓存的存活时间。
	// 目的是让一次播放会话里的多个 Range 请求不再逐个回源 Emby：
	// 10 分钟足够覆盖整段播放，又不至于在用户切换版本/刷新媒体库后长期指向旧文件。
	embySourceCacheTTL = 10 * time.Minute
	// embyUserExpiryCacheTTL 是「Emby 用户是否过期」的缓存时长。
	// 到期检查在 302 热路径上，原来每次都要查一次 SQLite 并重新解析 config.yaml。
	embyUserExpiryCacheTTL = 60 * time.Second
	// swrRefreshInterval 是同一 cacheKey 两次后台刷新之间的最小间隔：
	// 播放器反复重开时不能把刷新打成风暴（每次刷新都是一次 115 取链）。
	swrRefreshInterval = 60 * time.Second
	// swrMinRemaining 是允许「先发旧链、后台刷新」的最小剩余有效期。
	// 剩余太短的链接可能与 403 擦肩而过，这时宁可同步等一次新链。
	swrMinRemaining = 60 * time.Second
)

// redir302Debug 控制是否输出逐请求的 fmt.Printf 调试日志（默认关闭）。
// 这些日志在起播热路径上，stdout 写阻塞（例如容器日志管道拥塞）时会直接拖慢 302。
var redir302Debug = os.Getenv("HEXGATE_REDIR302_DEBUG") == "1"

// debugLogf 是逐请求调试日志的统一出口，受 HEXGATE_REDIR302_DEBUG 控制。
func debugLogf(format string, args ...any) {
	if !redir302Debug {
		return
	}
	fmt.Printf(format, args...)
}

// embyAPIHTTPClient 专门用于访问 Emby API：复用连接池并明确 5s 整体超时。
// 之前这里用的是 http.DefaultClient（无超时、每 host 只保 2 个空闲连接），
// Emby 转码/扫库忙时会把整个 302 一起拖住。
var embyAPIHTTPClient = &http.Client{
	Transport: httpx.Default().Transport,
	Timeout:   5 * time.Second,
}

type userExpiryCacheEntry struct {
	expired   bool
	expiresAt time.Time
}

// staleWhileRevalidate 判断本次强制刷新是否可以退化成「先返回旧链 + 后台刷新」。
//
// 前提是缓存条目仍然有效，且直链自身剩余有效期充足（> swrMinRemaining）：
// 这时旧链接大概率还能用，没必要把一次 115 取链（几十到几百毫秒）压在起播帧之前。
func staleWhileRevalidate(entry *downloadURLCacheEntry, now time.Time) bool {
	if entry == nil || entry.url == "" || !now.Before(entry.expiresAt) {
		return false
	}
	if expiry, ok := downloadURLExpiry(entry.url, now); ok {
		return expiry.Sub(now) > swrMinRemaining
	}
	// t= 落在合理区间外（典型是已经过期很久的链接）：不能当成可复用，走同步刷新。
	if expiry, ok := rawDownloadURLExpiry(entry.url); ok && !expiry.After(now.Add(swrMinRemaining)) {
		return false
	}
	return true
}

// rawDownloadURLExpiry 只做「t= 是否存在且能解析」，不套 downloadURLExpiry 的合理区间，
// 用于识别「链接本身已经过期」这种不该 stale-while-revalidate 的情况。
func rawDownloadURLExpiry(rawURL string) (time.Time, bool) {
	u, err := neturl.Parse(rawURL)
	if err != nil || u.Host == "" {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(u.Query().Get("t"))
	if raw == "" {
		return time.Time{}, false
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}, false
	}
	return time.Unix(seconds, 0), true
}

// claimBackgroundRefresh 对同一 cacheKey 的后台刷新做节流，返回 true 表示可以发起。
func (r *Redir302) claimBackgroundRefresh(cacheKey string, now time.Time) bool {
	if cacheKey == "" {
		return false
	}
	if cached, ok := r.backgroundRefreshAt.Load(cacheKey); ok {
		if at, _ := cached.(time.Time); !at.IsZero() && now.Sub(at) < swrRefreshInterval {
			return false
		}
	}
	r.backgroundRefreshAt.Store(cacheKey, now)
	// 顺手清理过期记录，避免 key 无限增长。
	r.backgroundRefreshAt.Range(func(k, v any) bool {
		if at, _ := v.(time.Time); !at.IsZero() && now.Sub(at) > 2*swrRefreshInterval {
			r.backgroundRefreshAt.Delete(k)
		}
		return true
	})
	return true
}

// spawnBackgroundRefresh 异步刷新直链缓存：复用 singleflight 组，等待方不受影响。
// 刷新失败只会写日志，不会影响已经返回给播放器的旧链接。
func (r *Redir302) spawnBackgroundRefresh(groupKey string, fetch func(context.Context) *redirectResolveResult) {
	go func() {
		defer func() {
			if rec := recover(); rec != nil && r.logger != nil {
				r.logger.Error("background CDN refresh panicked", zap.Any("panic", rec))
			}
		}()
		ch := r.downloadGroup.DoChan(groupKey, func() (any, error) {
			ctx, cancel := context.WithTimeout(context.Background(), redirectResolveTimeout)
			defer cancel()
			return fetch(ctx), nil
		})
		select {
		case <-ch:
		case <-time.After(redirectResolveTimeout):
		}
	}()
}

// lookupFreshEmbySource 读取「Emby item → 115 源」快路径缓存。
func (r *Redir302) lookupFreshEmbySource(itemID string) string {
	if itemID == "" {
		return ""
	}
	source, _ := loadTimedString(&r.embySourceCache, itemID)
	return source
}

// rememberEmbySource 记录快路径缓存，供同一次播放会话的后续请求直接命中。
func (r *Redir302) rememberEmbySource(itemID, source115 string) {
	if itemID == "" || source115 == "" {
		return
	}
	storeTimedString(&r.embySourceCache, itemID, source115, embySourceCacheTTL)
}

// cdnRedirectLogEntry 是一条待异步写入的 CDN 重定向日志。
type cdnRedirectLogEntry struct {
	method   string
	cdnURL   string
	duration int64
	clientIP string
	meta     map[string]any
}

// cdnRedirectLogQueue 把 302 日志从请求路径上摘下来：一次起播常伴随 3~8 个 Range 请求，
// 每个都同步写一次 SQLite 既慢又容易在突发时互相阻塞。
var cdnRedirectLogQueue = make(chan cdnRedirectLogEntry, 1024)

func init() {
	go func() {
		for entry := range cdnRedirectLogQueue {
			database.LogApiEvent(
				database.EventCDNRedirect, database.CategoryCDN,
				entry.method, truncateCDNURL(entry.cdnURL),
				"", "", http.StatusFound, entry.duration, true, "", entry.clientIP, entry.meta,
			)
		}
	}()
}

// logCDNRedirectAsync 入队一条 302 日志；队列满时直接丢弃，绝不阻塞重定向。
func logCDNRedirectAsync(entry cdnRedirectLogEntry) {
	select {
	case cdnRedirectLogQueue <- entry:
	default:
	}
}
