package plugins

import (
	"context"
	"net/http"
	neturl "net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/playbackstate"
)

type pathFailureCacheEntry struct {
	err       error
	expiresAt time.Time
}

type downloadRefreshEntry struct {
	rangeHeader string
	count       int
	expiresAt   time.Time
}

type timedStringEntry struct {
	value     string
	expiresAt time.Time
}

func (r *Redir302) stickyCleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.cleanExpiredSticky()
			r.cleanMemoryCaches(time.Now())
			r.cleanExpiredCoPlayCopies(ctx)
			r.cleanGuestPoolBySpace(ctx)
		}
	}
}

func (r *Redir302) cleanExpiredSticky() {
	now := time.Now()
	count := 0
	r.stickyMap.Range(func(key, value any) bool {
		se := value.(*stickyEntry)
		if now.After(se.expiresAt) {
			r.stickyMap.Delete(key)
			count++
		}
		return true
	})
	r.coPlayMu.Lock()
	for key, session := range r.coPlaySessions {
		if now.After(session.ExpiresAt) {
			delete(r.coPlaySessions, key)
			count++
		}
	}
	r.coPlayMu.Unlock()
	if count > 0 {
		r.logger.Info("cleaned expired sticky entries", zap.Int("count", count))
	}
}

func (r *Redir302) cleanMemoryCaches(now time.Time) {
	r.cleanDownloadCache(now)
	r.cleanLastIssuedDownloadURLs(now)
	r.cleanPathFailureCache(now)
	r.cleanDownloadRefreshCache(now)
	r.cleanTimedStringCache(&r.embyItemUserCache, now)
	r.cleanTimedStringCache(&r.sourceUserCache, now)
}

// cleanDownloadCache 立即做一次完整清理：删除过期条目；超过 maxDownloadCacheEntries 时
// 按 expiresAt 从早到晚淘汰到上限以内。定时清理 cleanMemoryCaches 使用它。
func (r *Redir302) cleanDownloadCache(now time.Time) {
	r.downloadCacheLastClean.Store(now.UnixNano())
	r.downloadCacheWrites.Store(0)
	type kv struct {
		key       any
		value     any
		expiresAt time.Time
	}
	live := make([]kv, 0, 64)
	r.downloadCache.Range(func(k, v any) bool {
		entry, ok := v.(*downloadURLCacheEntry)
		if !ok || entry == nil || now.After(entry.expiresAt) {
			r.downloadCache.CompareAndDelete(k, v)
			return true
		}
		live = append(live, kv{key: k, value: v, expiresAt: entry.expiresAt})
		return true
	})
	if len(live) <= maxDownloadCacheEntries {
		return
	}
	sort.Slice(live, func(i, j int) bool { return live[i].expiresAt.Before(live[j].expiresAt) })
	for _, item := range live[:len(live)-maxDownloadCacheEntries] {
		r.downloadCache.CompareAndDelete(item.key, item.value)
	}
}

// maybeCleanDownloadCache 供写缓存路径调用：距上次清理不足 downloadCacheCleanInterval，
// 且距上次清理的写入次数未超过 downloadCacheCleanWriteBurst 时直接返回，避免每次写入都全表遍历。
// 过期条目由读取时惰性删除和定时清理兜底；写入突增时按写入次数触发，保证上限仍然生效。
func (r *Redir302) maybeCleanDownloadCache(now time.Time) {
	writes := r.downloadCacheWrites.Add(1)
	last := r.downloadCacheLastClean.Load()
	if writes < downloadCacheCleanWriteBurst && now.UnixNano()-last < int64(downloadCacheCleanInterval) {
		return
	}
	if !r.downloadCacheCleaning.CompareAndSwap(false, true) {
		return
	}
	defer r.downloadCacheCleaning.Store(false)
	r.cleanDownloadCache(now)
}

func (r *Redir302) getDownloadCacheEntry(cacheKey string) (*downloadURLCacheEntry, bool) {
	if cached, ok := r.downloadCache.Load(cacheKey); ok {
		entry, _ := cached.(*downloadURLCacheEntry)
		if entry != nil && time.Now().Before(entry.expiresAt) {
			return entry, true
		}
		r.downloadCache.Delete(cacheKey)
	}
	return nil, false
}

func (r *Redir302) storeDownloadCacheEntry(cacheKey string, entry *downloadURLCacheEntry) {
	if entry == nil || entry.url == "" {
		return
	}
	now := time.Now()
	r.downloadCache.Store(cacheKey, entry)
	r.recordLastIssuedDownloadURLForAccount(firstNonEmptyString(entry.accountName, entry.driverName), cacheKey, entry.url, now, false)
	r.maybeCleanDownloadCache(now)
}

func (r *Redir302) cleanLastIssuedDownloadURLs(now time.Time) {
	count := 0
	r.lastIssuedURL.Range(func(k, v any) bool {
		record, ok := v.(*downloadURLLastIssued)
		if !ok || record == nil || record.url == "" || now.After(record.expiresAt) {
			r.lastIssuedURL.Delete(k)
			return true
		}
		count++
		if count > maxDownloadCacheEntries {
			r.lastIssuedURL.Delete(k)
		}
		return true
	})
}

// lastIssuedRetention 是 lastIssuedURL 记录的保留时长：与 downloadCache 条目
// 使用同一套 TTL 计算（取 max(条目 TTL, stale 窗口)），保证“刷新未变”标记
// 在整个记录生命周期内都有效，也不会短于对应缓存条目。
func (r *Redir302) lastIssuedRetention(rawURL string, now time.Time) time.Duration {
	retention := r.downloadCacheTTL(rawURL, now)
	if retention < redirectRefreshStaleWindow {
		retention = redirectRefreshStaleWindow
	}
	return retention
}

// recordLastIssuedDownloadURL 记录某个 cacheKey 最近一次下发的 CDN 链接。
// markStale 为 true 时同时打上“刷新未变”标记，供后续取链判断是否只能写短 TTL。
func (r *Redir302) recordLastIssuedDownloadURL(cacheKey, rawURL string, now time.Time, markStale bool) {
	r.recordLastIssuedDownloadURLForAccount("", cacheKey, rawURL, now, markStale)
}

// recordLastIssuedDownloadURLForAccount 与 recordLastIssuedDownloadURL 相同，
// 额外记录链接来源账号，便于账号被移除/替换时精确清理。
func (r *Redir302) recordLastIssuedDownloadURLForAccount(accountName, cacheKey, rawURL string, now time.Time, markStale bool) {
	if cacheKey == "" || rawURL == "" {
		return
	}
	accountName = strings.TrimSpace(accountName)
	expiresAt := now.Add(r.lastIssuedRetention(rawURL, now))
	staleUntil := time.Time{}
	if markStale {
		staleUntil = now.Add(redirectRefreshStaleWindow)
	}
	for {
		next := &downloadURLLastIssued{url: rawURL, expiresAt: expiresAt, staleUntil: staleUntil, accountName: accountName}
		current, ok := r.lastIssuedURL.Load(cacheKey)
		if !ok {
			if _, loaded := r.lastIssuedURL.LoadOrStore(cacheKey, next); !loaded {
				r.cleanLastIssuedDownloadURLs(now)
				return
			}
			continue
		}
		previous, _ := current.(*downloadURLLastIssued)
		if previous != nil {
			if next.accountName == "" {
				next.accountName = previous.accountName
			}
			if !markStale && previous.url == rawURL && now.Before(previous.staleUntil) {
				// 同一 URL 的 stale 标记在保留窗口内继续生效。
				next.staleUntil = previous.staleUntil
			}
		}
		if r.lastIssuedURL.CompareAndSwap(cacheKey, current, next) {
			r.cleanLastIssuedDownloadURLs(now)
			return
		}
	}
}

func (r *Redir302) getLastIssuedDownloadURL(cacheKey string, now time.Time) (*downloadURLLastIssued, bool) {
	if cacheKey == "" {
		return nil, false
	}
	current, ok := r.lastIssuedURL.Load(cacheKey)
	if !ok {
		return nil, false
	}
	record, _ := current.(*downloadURLLastIssued)
	if record == nil || record.url == "" {
		r.lastIssuedURL.CompareAndDelete(cacheKey, current)
		return nil, false
	}
	if now.After(record.expiresAt) {
		r.lastIssuedURL.CompareAndDelete(cacheKey, current)
		return nil, false
	}
	return record, true
}

// downloadURLExpiry 解析 115 直链自带的过期时间戳（查询参数 t，unix 秒）。
// 只接受合理区间内的正整数：必须晚于 now-1 天且早于 now+30 天，
// 超出区间或解析失败一律视为无效，由调用方回落到 cache_ttl。
func downloadURLExpiry(rawURL string, now time.Time) (time.Time, bool) {
	if rawURL == "" {
		return time.Time{}, false
	}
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
	expiry := time.Unix(seconds, 0)
	if !expiry.After(now.Add(-downloadURLExpiryMaxPast)) || !expiry.Before(now.Add(downloadURLExpiryMaxFuture)) {
		return time.Time{}, false
	}
	return expiry, true
}

// downloadURLSafetyMarginFor 按剩余有效期计算安全余量：取 1/downloadURLSafetyMarginDivisor，
// 并夹在 [minDownloadURLSafetyMargin, downloadURLSafetyMargin] 之间。
//
// 固定 1 小时余量在 15 分钟档的短链上等于「余量大于有效期」，会让缓存退化到 60s；
// 改成相对值后，短链能吃到 80% 的有效期，长链仍然扣足 1 小时。
func downloadURLSafetyMarginFor(remaining time.Duration) time.Duration {
	if remaining <= 0 {
		return minDownloadURLSafetyMargin
	}
	margin := remaining / downloadURLSafetyMarginDivisor
	if margin < minDownloadURLSafetyMargin {
		margin = minDownloadURLSafetyMargin
	}
	if margin > downloadURLSafetyMargin {
		margin = downloadURLSafetyMargin
	}
	return margin
}

// downloadCacheTTL 按直链自带的过期时间戳 t= 计算缓存时长：
//   - 剩余有效期大于安全余量：取「剩余有效期 - 安全余量」（余量见 downloadURLSafetyMarginFor），
//     并以 maxDownloadCacheTTL 封顶；
//   - 剩余有效期小于等于安全余量（已经很短）：只缓存剩余时间的一半，
//     既不完全放弃复用，也保证下发的链接还留着可观的有效期；
//   - 已过期：只做不超过 shortDownloadCacheTTL 的短缓存，尽快重新取链；
//   - 无法解析 t=：回落到 cache_ttl（保持旧行为）。
//
// 结果永不为负；有 t= 时不会超过剩余有效期，无 t= 时不低于 minDownloadCacheTTL。
func (r *Redir302) downloadCacheTTL(rawURL string, now time.Time) time.Duration {
	fallback := time.Duration(r.CacheTTL) * time.Second
	ttl := fallback
	cappedByExpiry := false
	var remaining time.Duration
	if expiry, ok := downloadURLExpiry(rawURL, now); ok {
		remaining = expiry.Sub(now)
		if remaining <= 0 {
			// 已经过期：短缓存即可，指望下一次请求重新取链。
			ttl = fallback
			if ttl > shortDownloadCacheTTL {
				ttl = shortDownloadCacheTTL
			}
		} else {
			cappedByExpiry = true
			if margin := downloadURLSafetyMarginFor(remaining); remaining > margin {
				ttl = remaining - margin
			} else {
				ttl = remaining / 2
			}
			if ttl > maxDownloadCacheTTL {
				ttl = maxDownloadCacheTTL
			}
		}
	}
	if ttl < minDownloadCacheTTL {
		ttl = minDownloadCacheTTL
	}
	// 有 t= 时不允许缓存超过链接本身的剩余寿命，避免把必然 403 的链接继续下发。
	if cappedByExpiry && ttl > remaining {
		ttl = remaining
	}
	return ttl
}

// downloadURLCacheTTL 计算写缓存使用的 TTL：已被确认“刷新未变”的链接仍只写短 TTL，
// 避免短缓存过期后，非强制取链又把可能失效的链接写回完整 TTL；
// 其余情况按直链自带的过期时间 t= 计算（见 downloadCacheTTL）。
func (r *Redir302) downloadURLCacheTTL(cacheKey, rawURL string, now time.Time) time.Duration {
	if record, ok := r.getLastIssuedDownloadURL(cacheKey, now); ok && record.url == rawURL && now.Before(record.staleUntil) {
		return redirectRefreshUnchangedTTL
	}
	return r.downloadCacheTTL(rawURL, now)
}

// previousDownloadURL 返回强制刷新前应记住的旧链接：优先取缓存条目；
// 缓存已被上层预删除（例如 handleSTRM 的 forceRefresh 分支）时回退到 lastIssuedURL。
func (r *Redir302) previousDownloadURL(cacheKey string) string {
	if entry, ok := r.getDownloadCacheEntry(cacheKey); ok {
		return entry.url
	}
	if record, ok := r.getLastIssuedDownloadURL(cacheKey, time.Now()); ok {
		return record.url
	}
	return ""
}

func (r *Redir302) markPlaybackLease(accountName, sourceKey, clientIP, userAgent string) {
	playbackstate.Mark(accountName, sourceKey, clientIP, userAgent, playbackLeaseTTL)
}

func (r *Redir302) hasPlaybackLease(accountName, sourceKey, clientIP, userAgent string) bool {
	return playbackstate.HasLease(accountName, sourceKey, clientIP, userAgent)
}

func (r *Redir302) hasPlaybackLeaseForSource(sourceKey, clientIP, userAgent string) bool {
	return playbackstate.HasLeaseForSource(sourceKey, clientIP, userAgent)
}

func (r *Redir302) hasActivePlaybackForAccount(accountName string) bool {
	return playbackstate.HasActiveAccount(accountName)
}

func playbackSourceKey(source string) string {
	source = strings.TrimSpace(source)
	if source == "" || strings.HasPrefix(source, embyPickCodeCachePrefix) {
		return source
	}
	return "path:" + source
}

func (r *Redir302) cleanPathFailureCache(now time.Time) {
	count := 0
	r.pathFailureCache.Range(func(k, v any) bool {
		entry, ok := v.(*pathFailureCacheEntry)
		if !ok || entry == nil || now.After(entry.expiresAt) {
			r.pathFailureCache.Delete(k)
			return true
		}
		count++
		if count > maxShortCacheEntries {
			r.pathFailureCache.Delete(k)
		}
		return true
	})
}

func (r *Redir302) cleanDownloadRefreshCache(now time.Time) {
	count := 0
	r.downloadRefreshMu.Lock()
	defer r.downloadRefreshMu.Unlock()
	r.downloadRefreshCache.Range(func(k, v any) bool {
		entry, ok := v.(*downloadRefreshEntry)
		if !ok || entry == nil || now.After(entry.expiresAt) {
			r.downloadRefreshCache.Delete(k)
			return true
		}
		count++
		if count > maxShortCacheEntries {
			r.downloadRefreshCache.Delete(k)
		}
		return true
	})
}

func (r *Redir302) cleanTimedStringCache(cache *sync.Map, now time.Time) {
	count := 0
	cache.Range(func(k, v any) bool {
		entry, ok := v.(*timedStringEntry)
		if !ok || entry == nil || now.After(entry.expiresAt) {
			cache.Delete(k)
			return true
		}
		count++
		if count > maxShortCacheEntries {
			cache.Delete(k)
		}
		return true
	})
}

func storeTimedString(cache *sync.Map, key, value string, ttl time.Duration) {
	if key == "" || value == "" {
		return
	}
	cache.Store(key, &timedStringEntry{
		value:     value,
		expiresAt: time.Now().Add(ttl),
	})
}

func loadTimedString(cache *sync.Map, key string) (string, bool) {
	if key == "" {
		return "", false
	}
	raw, ok := cache.Load(key)
	if !ok {
		return "", false
	}
	entry, ok := raw.(*timedStringEntry)
	if !ok || entry == nil || time.Now().After(entry.expiresAt) {
		cache.Delete(key)
		return "", false
	}
	return entry.value, true
}

type downloadURLCacheEntry struct {
	url         string
	expiresAt   time.Time
	header      http.Header
	fileName    string
	driverName  string
	driverType  string
	accountName string
}

// downloadURLLastIssued 记录某个 cacheKey 最近一次下发的 CDN 链接。
// 它独立于 downloadCache 存在：强制刷新前缓存常已被上层删除（例如 handleSTRM 预删除），
// 仍需据此判断“刷新前后链接是否发生变化”。
type downloadURLLastIssued struct {
	url       string
	expiresAt time.Time
	// staleUntil 非零表示该 URL 已被确认“刷新未变”，窗口内即使非强制取链也只写短 TTL。
	staleUntil time.Time
	// accountName 记录该链接由哪个账号取到，便于账号被移除/替换时精确清理。
	accountName string
}

// purgeDownloadCachesForAccount 清除与指定账号相关的直链缓存：
//   - downloadCache 中 accountName 或 driverName 等于该账号的条目；
//   - 上述条目对应 cacheKey 的 lastIssuedURL 记录，以及 accountName 命中的记录；
//   - instantRedirectCache 中 targetAccount 为该账号的条目；
//   - 以该账号作为源账号的 instantSourceCache / instantSourceDLCache 条目。
//
// 返回被清除的条目总数。
func (r *Redir302) purgeDownloadCachesForAccount(accountName string) int {
	accountName = strings.TrimSpace(accountName)
	if accountName == "" {
		return 0
	}

	removed := 0
	removedKeys := make(map[string]struct{})
	r.downloadCache.Range(func(key, value any) bool {
		entry, _ := value.(*downloadURLCacheEntry)
		if entry == nil || (entry.accountName != accountName && entry.driverName != accountName) {
			return true
		}
		if r.downloadCache.CompareAndDelete(key, value) {
			removed++
		}
		if cacheKey, ok := key.(string); ok {
			removedKeys[cacheKey] = struct{}{}
		}
		return true
	})

	r.lastIssuedURL.Range(func(key, value any) bool {
		record, _ := value.(*downloadURLLastIssued)
		if record == nil {
			return true
		}
		cacheKey, _ := key.(string)
		_, linkedToRemovedEntry := removedKeys[cacheKey]
		if record.accountName != accountName && !linkedToRemovedEntry {
			return true
		}
		if r.lastIssuedURL.CompareAndDelete(key, value) {
			removed++
		}
		return true
	})

	r.instantRedirectCache.Range(func(key, value any) bool {
		entry, _ := value.(*instantRedirectCacheEntry)
		if entry == nil || entry.targetAccount != accountName {
			return true
		}
		if r.instantRedirectCache.CompareAndDelete(key, value) {
			removed++
		}
		return true
	})

	sourceDLCachePrefix := accountName + "|"
	r.instantSourceDLCache.Range(func(key, _ any) bool {
		cacheKey, ok := key.(string)
		if !ok || !strings.HasPrefix(cacheKey, sourceDLCachePrefix) {
			return true
		}
		r.instantSourceDLCache.Delete(key)
		removed++
		return true
	})

	sourceCachePrefix := "source|" + accountName + "|"
	r.instantSourceCache.Range(func(key, _ any) bool {
		cacheKey, ok := key.(string)
		if !ok || !strings.HasPrefix(cacheKey, sourceCachePrefix) {
			return true
		}
		r.instantSourceCache.Delete(key)
		removed++
		return true
	})

	return removed
}

// purgeAllDownloadCaches 清除所有直链相关缓存（downloadCache / lastIssuedURL /
// 秒传缓存），用于管理员显式失效或无法精确定位受影响账号的场景。
func (r *Redir302) purgeAllDownloadCaches() int {
	removed := 0
	for _, cache := range []*sync.Map{
		&r.downloadCache,
		&r.lastIssuedURL,
		&r.instantRedirectCache,
		&r.instantSourceCache,
		&r.instantSourceDLCache,
	} {
		cache.Range(func(key, _ any) bool {
			cache.Delete(key)
			removed++
			return true
		})
	}
	return removed
}

// purgeDownloadCachesByKeyMatch 按 cacheKey 匹配清理 downloadCache 与 lastIssuedURL。
func (r *Redir302) purgeDownloadCachesByKeyMatch(match func(cacheKey string) bool) int {
	removed := 0
	for _, cache := range []*sync.Map{&r.downloadCache, &r.lastIssuedURL} {
		cache.Range(func(key, value any) bool {
			cacheKey, ok := key.(string)
			if !ok || match == nil || !match(cacheKey) {
				return true
			}
			if cache.CompareAndDelete(key, value) {
				removed++
			}
			return true
		})
	}
	return removed
}

// purgeDownloadCachesForPickCode 按 pickcode 清除该源下所有 UA 的直链缓存。
// 键形如 "__pickcode:<pc>" 或 "__pickcode:<pc>|ua=<UA>"。
func (r *Redir302) purgeDownloadCachesForPickCode(pickCode string) int {
	pickCode = strings.TrimSpace(pickCode)
	if pickCode == "" {
		return 0
	}
	base := "__pickcode:" + pickCode
	return r.purgeDownloadCachesByKeyMatch(func(cacheKey string) bool {
		return cacheKey == base || strings.HasPrefix(cacheKey, base+"|")
	})
}

// purgeDownloadCachesForPath 按 115 路径清除该源下所有 UA / 客户端的直链缓存。
// 键形如 "<path>"、"<path>|ua=<UA>" 或 CoPlay 的 "<path>|ip=<IP>|ua=<UA>"。
func (r *Redir302) purgeDownloadCachesForPath(path string) int {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0
	}
	return r.purgeDownloadCachesByKeyMatch(func(cacheKey string) bool {
		if cacheKey == path {
			return true
		}
		if !strings.HasPrefix(cacheKey, path+"|") {
			return false
		}
		rest := cacheKey[len(path)+1:]
		return strings.HasPrefix(rest, "ua=") || strings.HasPrefix(rest, "ip=")
	})
}
