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
	r.maybeCleanBackgroundRefresh(now)
	return true
}

// spawnBackgroundRefresh 异步刷新直链缓存：复用 singleflight 组，等待方不受影响。
// 刷新失败只会写日志，不会影响已经返回给播放器的旧链接。
func (r *Redir302) spawnBackgroundRefresh(groupKey string, fetch func(context.Context) *redirectResolveResult) {
	go func() {
		defer func() {
			if rec := recover(); rec != nil && r.logger != nil {
				r.logger.Error("后台异步刷新直链缓存发生异常", zap.Any("panic", rec))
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

func embySourceCacheKey(itemID, mediaSourceID string) string {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return ""
	}
	mediaSourceID = strings.ToLower(strings.TrimSpace(mediaSourceID))
	if mediaSourceID == "" {
		return itemID
	}
	return itemID + "|ms:" + mediaSourceID
}

// lookupFreshEmbySource 读取「Emby item → 115 源」快路径缓存。
func (r *Redir302) lookupFreshEmbySource(itemID string) string {
	return r.lookupFreshEmbySourceForMediaSource(itemID, "")
}

// lookupFreshEmbySourceForMediaSource 按 (itemID, mediaSourceID) 读取快路径缓存，
// 避免带 MediaSourceId 的 Range 请求每次绕过缓存回源 Emby。
func (r *Redir302) lookupFreshEmbySourceForMediaSource(itemID, mediaSourceID string) string {
	key := embySourceCacheKey(itemID, mediaSourceID)
	if key == "" {
		return ""
	}
	source, _ := loadTimedString(&r.embySourceCache, key)
	return source
}

// rememberEmbySource 记录快路径缓存，供同一次播放会话的后续请求直接命中。
func (r *Redir302) rememberEmbySource(itemID, source115 string) {
	r.rememberEmbySourceForMediaSource(itemID, "", source115)
}

// rememberEmbySourceForMediaSource 按 (itemID, mediaSourceID) 记录快路径缓存。
func (r *Redir302) rememberEmbySourceForMediaSource(itemID, mediaSourceID, source115 string) {
	key := embySourceCacheKey(itemID, mediaSourceID)
	if key == "" || source115 == "" {
		return
	}
	storeTimedString(&r.embySourceCache, key, source115, embySourceCacheTTL)
}

// cdnRedirectLogEntry 是一条待异步写入的 CDN 重定向或代理日志。
type cdnRedirectLogEntry struct {
	eventType string
	method    string
	cdnURL    string
	status    int
	duration  int64
	success   bool
	errMsg    string
	clientIP  string
	meta      map[string]any
}

// cdnRedirectLogQueue 把 302 与 CDN 反代日志从请求路径上摘下来：一次起播常伴随 3~8 个 Range 请求，
// 每个都同步写一次 SQLite 既慢又容易在突发时互相阻塞。
var cdnRedirectLogQueue = make(chan cdnRedirectLogEntry, 1024)

const (
	cdnLogBatchSize     = 64
	cdnLogFlushInterval = 200 * time.Millisecond
)

func init() {
	go func() {
		ticker := time.NewTicker(cdnLogFlushInterval)
		defer ticker.Stop()

		batch := make([]cdnRedirectLogEntry, 0, cdnLogBatchSize)
		flush := func() {
			if len(batch) == 0 {
				return
			}
			st := database.GetStore()
			if st == nil || st.DB == nil {
				batch = batch[:0]
				return
			}
			rows := make([]database.ApiRequestLog, 0, len(batch))
			now := time.Now()
			for _, entry := range batch {
				evType := entry.eventType
				if evType == "" {
					evType = database.EventCDNRedirect
				}
				status := entry.status
				success := entry.success
				if status == 0 && evType == database.EventCDNRedirect {
					status = http.StatusFound
					success = true
				}
				row := st.ApiRequestLogs.Build(
					evType, database.CategoryCDN,
					entry.method, truncateCDNURL(entry.cdnURL),
					"", "", status, entry.duration, success, entry.errMsg, entry.clientIP, entry.meta,
				)
				row.CreatedAt = now
				rows = append(rows, row)
			}
			batch = batch[:0]
			st.LogApiRequestBatch(rows)
		}

		for {
			select {
			case entry, ok := <-cdnRedirectLogQueue:
				if !ok {
					flush()
					return
				}
				batch = append(batch, entry)
				if len(batch) >= cdnLogBatchSize {
					flush()
				}
			case <-ticker.C:
				flush()
			}
		}
	}()
}

// logCDNRedirectAsync 入队一条 302 日志；队列满时直接丢弃，绝不阻塞重定向。
func logCDNRedirectAsync(entry cdnRedirectLogEntry) {
	if entry.eventType == "" {
		entry.eventType = database.EventCDNRedirect
	}
	if entry.status == 0 && entry.eventType == database.EventCDNRedirect {
		entry.status = http.StatusFound
		entry.success = true
	}
	select {
	case cdnRedirectLogQueue <- entry:
	default:
	}
}

// logCDNProxyAsync 入队一条 CDN 反代日志；队列满时直接丢弃，避免 SQLite 写锁拖慢首帧吐流。
func logCDNProxyAsync(method, cdnURL string, status int, duration int64, success bool, errMsg, clientIP string, meta map[string]any) {
	logCDNRedirectAsync(cdnRedirectLogEntry{
		eventType: database.EventCDNProxy,
		method:    method,
		cdnURL:    cdnURL,
		status:    status,
		duration:  duration,
		success:   success,
		errMsg:    errMsg,
		clientIP:  clientIP,
		meta:      meta,
	})
}
