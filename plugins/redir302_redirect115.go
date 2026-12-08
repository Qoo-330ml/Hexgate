package plugins

import (
	"context"
	"errors"
	"net/http"
	neturl "net/url"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

// downloadInfoWithUA 统一取链入口：生产环境走 115 cookie 驱动，
// 测试可通过 downloadInfoWithUAFunc 注入假实现。
func (e *driverEntry) downloadInfoWithUA(ctx context.Context, pickCode, userAgent string) (*models.DownloadInfo, error) {
	if e == nil {
		return nil, errors.New("driver entry is nil")
	}
	// 115 直链签名只认 UA 字节：这里统一 trim，保证缓存 key 与实际发给 115 的 UA 完全一致。
	userAgent = normalizeUserAgent(userAgent)
	if e.downloadInfoWithUAFunc != nil {
		return e.downloadInfoWithUAFunc(ctx, pickCode, userAgent)
	}
	if e.dualDriver == nil {
		return nil, errors.New("driver entry has no 115 driver")
	}
	return e.dualDriver.DownloadInfoWithUA(ctx, pickCode, userAgent)
}

func (r *Redir302) shouldRefreshDownloadURL(key, marker string, logRefresh func()) bool {
	return r.shouldRefreshDownloadURLWithin(key, marker, playbackCDNRefreshTTL, playbackCDNRefreshRepeats, time.Now(), logRefresh)
}

// shouldRefreshDownloadURLWithin 是 shouldRefreshDownloadURL 的通用版本：
// 同一 key 在 window 内以相同 marker 出现 threshold 次即触发一次刷新。
func (r *Redir302) shouldRefreshDownloadURLWithin(key, marker string, window time.Duration, threshold int, now time.Time, logRefresh func()) bool {
	r.downloadRefreshMu.Lock()
	defer r.downloadRefreshMu.Unlock()

	if !r.bumpDownloadRefreshLocked(key, marker, now, window, threshold) {
		return false
	}
	if logRefresh != nil {
		logRefresh()
	}
	return true
}

// bumpDownloadRefreshLocked 必须在 downloadRefreshMu 持锁时调用。
func (r *Redir302) bumpDownloadRefreshLocked(key, marker string, now time.Time, window time.Duration, threshold int) bool {
	if threshold <= 0 {
		return false
	}
	if raw, ok := r.downloadRefreshCache.Load(key); ok {
		entry, _ := raw.(*downloadRefreshEntry)
		if entry != nil && now.Before(entry.expiresAt) && entry.rangeHeader == marker {
			entry.count++
			if entry.count >= threshold {
				r.downloadRefreshCache.Delete(key)
				return true
			}
			return false
		}
	}
	r.downloadRefreshCache.Store(key, &downloadRefreshEntry{
		rangeHeader: marker,
		count:       1,
		expiresAt:   now.Add(window),
	})
	return false
}

// resolveRedirectShared 用 singleflight 合并同一 key 的并发取链。
//
// 共享取链本身与调用者的取消解耦：执行 ctx 由 context.WithoutCancel + redirectResolveTimeout
// 派生，因此首个调用者断开（例如播放器 seek 取消请求）不会再让其他等待者一起失败，
// 取链仍会完整执行并写入缓存。每个调用者只在自己的 ctx 结束时提前返回空结果，
// 不影响其他等待者；ctx 在进入时已取消则直接返回，不额外触发对 115 的请求。
//
// singleflight 对 panic 的处理是“在独立 goroutine 中重新 panic”，DoChan 的调用方
// 无法 recover，会直接让进程崩溃；因此在执行闭包内就地 recover 并转成空结果。
func (r *Redir302) resolveRedirectShared(ctx context.Context, groupKey string, fetch func(context.Context) *redirectResolveResult) *redirectResolveResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return &redirectResolveResult{trace: "canceled"}
	}
	ch := r.downloadGroup.DoChan(groupKey, func() (result any, err error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redirectResolveTimeout)
		defer cancel()
		defer func() {
			if recovered := recover(); recovered != nil {
				if r.logger != nil {
					r.logger.Error("115 shared redirect resolve panicked",
						zap.Any("panic", recovered),
						zap.ByteString("stack", debug.Stack()))
				}
				result, err = &redirectResolveResult{trace: "panic"}, nil
			}
		}()
		return fetch(fetchCtx), nil
	})
	select {
	case res := <-ch:
		resolved, _ := res.Val.(*redirectResolveResult)
		return resolved
	case <-ctx.Done():
		return &redirectResolveResult{trace: "canceled"}
	}
}

func (r *Redir302) redirectBy115PickCode(ctx context.Context, pickCode string, preferred *driverEntry, userAgent string, forceRefresh ...bool) (*driverEntry, string, http.Header, string, string, string, string) {
	cacheKey := pickCodeDownloadCacheKey(pickCode, userAgent)
	force := len(forceRefresh) > 0 && forceRefresh[0]
	previousURL := ""
	var swrEntry *downloadURLCacheEntry
	if force {
		previousURL = r.previousDownloadURL(cacheKey)
		// 同 redirectBy115Path：缓存仍有效就先发旧链，后台刷新。
		if entry, ok := r.getDownloadCacheEntry(cacheKey); ok && staleWhileRevalidate(entry, time.Now()) {
			swrEntry = entry
		}
		if swrEntry == nil {
			r.downloadCache.Delete(cacheKey)
		}
	} else if entry, ok := r.getDownloadCacheEntry(cacheKey); ok {
		return r.findDriverEntry(entry.driverName), entry.url, entry.header, "cache hit", entry.fileName, entry.driverType, firstNonEmptyString(entry.accountName, entry.driverName)
	}
	if swrEntry != nil {
		if r.claimBackgroundRefresh(cacheKey, time.Now()) {
			swrGroupKey := "pickcode:" + cacheKey + "|swr"
			r.spawnBackgroundRefresh(swrGroupKey, func(fetchCtx context.Context) *redirectResolveResult {
				return r.redirectBy115PickCodeUncached(fetchCtx, pickCode, preferred, userAgent, cacheKey, true, previousURL)
			})
		}
		return r.findDriverEntry(swrEntry.driverName), swrEntry.url, swrEntry.header, "cache hit", swrEntry.fileName, swrEntry.driverType, firstNonEmptyString(swrEntry.accountName, swrEntry.driverName)
	}

	// force 刷新与非强制取链的语义不同（previousURL/unchanged 判断），
	// 用不同 groupKey 隔离，避免强制刷新加入非强制 flight 后拿到未标 unchanged 的结果。
	groupKey := "pickcode:" + cacheKey
	if force {
		groupKey += "|force"
	}
	resolved := r.resolveRedirectShared(ctx, groupKey, func(fetchCtx context.Context) *redirectResolveResult {
		return r.redirectBy115PickCodeUncached(fetchCtx, pickCode, preferred, userAgent, cacheKey, force, previousURL)
	})
	return resolved.values()
}

type redirectResolveResult struct {
	entry       *driverEntry
	url         string
	header      http.Header
	trace       string
	fileName    string
	driverType  string
	accountName string
}

func (r *redirectResolveResult) values() (*driverEntry, string, http.Header, string, string, string, string) {
	if r == nil {
		return nil, "", nil, "not found", "", "", ""
	}
	return r.entry, r.url, r.header, r.trace, r.fileName, r.driverType, r.accountName
}

func (r *Redir302) redirectBy115PickCodeUncached(ctx context.Context, pickCode string, preferred *driverEntry, userAgent string, cacheKey string, forceRefresh bool, previousURL ...string) *redirectResolveResult {
	if cached, ok := r.downloadCache.Load(cacheKey); ok && !forceRefresh {
		entry := cached.(*downloadURLCacheEntry)
		if time.Now().Before(entry.expiresAt) {
			return &redirectResolveResult{
				entry:       r.findDriverEntry(entry.driverName),
				url:         entry.url,
				header:      entry.header,
				trace:       "cache hit",
				fileName:    entry.fileName,
				driverType:  entry.driverType,
				accountName: firstNonEmptyString(entry.accountName, entry.driverName),
			}
		}
		r.downloadCache.Delete(cacheKey)
	}

	ordered := orderedDriverEntries(r.driverEntries, preferred, forceRefresh)

	oldURL := firstNonEmptyString(previousURL...)
	for i, e := range ordered {
		if ctx.Err() != nil {
			break
		}
		dlInfo, err := e.downloadInfoWithUA(ctx, pickCode, userAgent)
		if err != nil {
			r.logger.Warn("DownloadInfo failed", zap.String("pick_code", pickCode), zap.String("driver", e.name), zap.Error(err))
			message := cookieIssueMessage("获取下载链接", err)
			r.log115CookieIssue("管理员", e.name, message, err)
			r.disableRuntimeCookie(e, message, err)
			continue
		}
		driverType := entryDriverType(e)
		unchanged := forceRefresh && oldURL != "" && dlInfo.URL == oldURL
		if unchanged && i < len(ordered)-1 {
			// 还有后续账号：继续换账号重取，保留多账号恢复能力。
			r.logger.Warn("115 CDN refresh returned unchanged URL, trying next cookie", zap.String("driver", e.name))
			continue
		}
		now := time.Now()
		cacheTTL := r.downloadURLCacheTTL(cacheKey, dlInfo.URL, now)
		if unchanged {
			// 所有账号都返回同一 URL：沿用结果，但只写短 TTL 并标记 stale，
			// 避免后续请求长时间命中可能已失效的链接。
			r.logger.Warn("115 CDN refresh returned unchanged URL from all cookies, keeping short TTL", zap.String("driver", e.name))
			cacheTTL = redirectRefreshUnchangedTTL
		}
		r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
			url:         dlInfo.URL,
			expiresAt:   now.Add(cacheTTL),
			header:      dlInfo.Header,
			fileName:    dlInfo.FileName,
			driverName:  e.name,
			driverType:  driverType,
			accountName: e.name,
		})
		r.recordLastIssuedDownloadURLForAccount(e.name, cacheKey, dlInfo.URL, now, unchanged)
		r.maybeCleanDownloadCache(now)
		trace := "ok"
		if forceRefresh {
			trace = "refresh ok"
			if unchanged {
				trace = "refresh unchanged"
			}
		}
		return &redirectResolveResult{
			entry:       e,
			url:         dlInfo.URL,
			header:      dlInfo.Header,
			trace:       trace,
			fileName:    dlInfo.FileName,
			driverType:  driverType,
			accountName: e.name,
		}
	}
	trace := "not found by pickCode"
	if forceRefresh {
		trace = "refresh failed by pickCode"
	}
	return &redirectResolveResult{trace: trace}
}

func pickCodeDownloadCacheKey(pickCode, userAgent string) string {
	key := "__pickcode:" + pickCode
	if userAgent = normalizeUserAgent(userAgent); userAgent != "" {
		key += "|ua=" + userAgent
	}
	return key
}

func truncateCDNURL(url string) string {
	return safeCDNURLForLog(url)
}

func safeCDNURLForLog(raw string) string {
	u, err := neturl.Parse(raw)
	if err != nil || u.Host == "" {
		return maskLogValue(raw)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func (r *Redir302) redirectBy115Path(ctx context.Context, path115 string, preferred *driverEntry, clientIP string, userAgent string, forceRefresh ...bool) (*driverEntry, string, http.Header, string, string, string, string) {
	debugLogf("[redir302] %s lookup 115 path=%s\n", time.Now().Format("15:04:05"), path115)
	userAgent = normalizeUserAgent(userAgent)

	cacheKey := path115
	if userAgent != "" {
		cacheKey += "|ua=" + userAgent
	}
	if r.CoPlayCopy {
		cacheKey = path115 + "|ip=" + clientIP
		if userAgent != "" {
			cacheKey += "|ua=" + userAgent
		}
	}
	force := len(forceRefresh) > 0 && forceRefresh[0]
	previousURL := ""
	var swrEntry *downloadURLCacheEntry
	if force {
		previousURL = r.previousDownloadURL(cacheKey)
		// 缓存条目仍然有效时不做同步强刷：先返回旧链、后台刷新，
		// 避免把一次 115 取链（几十到几百毫秒）压在起播帧之前。
		if entry, ok := r.getDownloadCacheEntry(cacheKey); ok && staleWhileRevalidate(entry, time.Now()) {
			swrEntry = entry
		}
		if swrEntry == nil {
			r.downloadCache.Delete(cacheKey)
		}
	} else if entry, ok := r.getDownloadCacheEntry(cacheKey); ok {
		return r.findDriverEntry(entry.driverName), entry.url, entry.header, "cache hit", entry.fileName, entry.driverType, firstNonEmptyString(entry.accountName, entry.driverName)
	}
	if swrEntry != nil {
		if r.claimBackgroundRefresh(cacheKey, time.Now()) {
			swrGroupKey := "path:" + cacheKey + "|swr"
			r.spawnBackgroundRefresh(swrGroupKey, func(fetchCtx context.Context) *redirectResolveResult {
				return r.redirectBy115PathUncached(fetchCtx, path115, preferred, clientIP, userAgent, cacheKey, true, previousURL)
			})
		}
		return r.findDriverEntry(swrEntry.driverName), swrEntry.url, swrEntry.header, "cache hit", swrEntry.fileName, swrEntry.driverType, firstNonEmptyString(swrEntry.accountName, swrEntry.driverName)
	}

	// force 刷新与非强制取链的语义不同（previousURL/unchanged 判断），
	// 用不同 groupKey 隔离，避免强制刷新加入非强制 flight 后拿到未标 unchanged 的结果。
	groupKey := "path:" + cacheKey
	if force {
		groupKey += "|force"
	}
	resolved := r.resolveRedirectShared(ctx, groupKey, func(fetchCtx context.Context) *redirectResolveResult {
		return r.redirectBy115PathUncached(fetchCtx, path115, preferred, clientIP, userAgent, cacheKey, force, previousURL)
	})
	return resolved.values()
}

func (r *Redir302) redirectBy115PathUncached(ctx context.Context, path115 string, preferred *driverEntry, clientIP string, userAgent string, cacheKey string, forceRefresh bool, previousURL ...string) *redirectResolveResult {
	if cached, ok := r.downloadCache.Load(cacheKey); ok && !forceRefresh {
		entry := cached.(*downloadURLCacheEntry)
		if time.Now().Before(entry.expiresAt) {
			return &redirectResolveResult{
				entry:       r.findDriverEntry(entry.driverName),
				url:         entry.url,
				header:      entry.header,
				trace:       "cache hit",
				fileName:    entry.fileName,
				driverType:  entry.driverType,
				accountName: firstNonEmptyString(entry.accountName, entry.driverName),
			}
		}
		r.downloadCache.Delete(cacheKey)
	}

	ordered := orderedDriverEntries(r.driverEntries, preferred, forceRefresh)

	oldURL := firstNonEmptyString(previousURL...)
	for i, e := range ordered {
		if ctx.Err() != nil {
			break
		}
		var pickCode string
		var file *models.File

		if cachedPC, ok := r.pathPickCodeCache.Load(path115); ok {
			pickCode = cachedPC.(string)
			debugLogf("[redir302] %s pickCode cache hit: %s\n", time.Now().Format("15:04:05"), pickCode)
		} else if r.store != nil {
			if dbPC, err := r.store.GetPickCodeByPath(path115); err == nil && dbPC != "" {
				pickCode = dbPC
				r.pathPickCodeCache.Store(path115, pickCode)
				debugLogf("[redir302] %s pickCode DB hit: %s\n", time.Now().Format("15:04:05"), pickCode)
			}
		}

		if pickCode == "" {
			failureKey := pathFailureCacheKey(e.name, path115)
			if cachedErr, ok := r.getCachedPathFailure(failureKey); ok {
				r.logger.Warn("GetFileByPath skipped due to recent failure", zap.String("path", path115), zap.String("driver", e.name), zap.Error(cachedErr))
				continue
			}
			resolvedFile, err := e.dualDriver.GetFileByPath(ctx, path115)
			if err != nil {
				debugLogf("[redir302] %s GetFileByPath error: %v\n", time.Now().Format("15:04:05"), err)
				r.logger.Warn("GetFileByPath failed", zap.String("path", path115), zap.String("driver", e.name), zap.Error(err))
				message := cookieIssueMessage("查询文件", err)
				r.log115CookieIssue("管理员", e.name, message, err)
				r.disableRuntimeCookie(e, message, err)
				r.cachePathFailure(failureKey, err)
				continue
			}
			file = resolvedFile
			if file.PickCode == "" {
				debugLogf("[redir302] %s file found but PickCode empty: %s\n", time.Now().Format("15:04:05"), file.Name)
				return &redirectResolveResult{trace: "PickCode empty"}
			}
			pickCode = file.PickCode
			r.pathPickCodeCache.Store(path115, pickCode)
			if r.store != nil {
				go r.store.SetPathPickCode(path115, pickCode)
				r.saveFileToDB(file)
			}
			debugLogf("[redir302] %s file found: %s (pick_code=%s, size=%d)\n",
				time.Now().Format("15:04:05"), file.Name, file.PickCode, file.Size)
		}

		effectivePickCode := pickCode
		effectiveFileName := ""
		if r.CoPlayCopy {
			if file == nil {
				copier := coPlayDriver{entry: e, logger: r.logger}
				resolvedFile, err := copier.GetFileByPath(ctx, path115)
				if err != nil {
					r.logger.Warn("GetFileByPath for coplay copy failed", zap.String("path", path115), zap.String("driver", e.name), zap.Error(err))
				} else {
					file = resolvedFile
					if file.PickCode != "" {
						pickCode = file.PickCode
						effectivePickCode = file.PickCode
					}
				}
			}
			if file != nil && file.ID != "" {
				session, err := r.assignCoPlaySession(ctx, e, path115, clientIP, file)
				if err != nil {
					r.logger.Warn("coplay copy allocation failed, falling back to source", zap.String("path", path115), zap.String("client_ip", clientIP), zap.Error(err))
				} else if session != nil && session.Slot > 0 && session.PickCode != "" {
					effectivePickCode = session.PickCode
					effectiveFileName = session.FileName
					r.logger.Info("coplay copy allocated", zap.String("source", path115), zap.String("copy", session.ClonePath), zap.String("client_ip", clientIP), zap.Int("slot", session.Slot))
				}
			}
		}

		dlInfo, err := e.downloadInfoWithUA(ctx, effectivePickCode, userAgent)
		if err != nil {
			debugLogf("[redir302] %s DownloadInfo error: %v\n", time.Now().Format("15:04:05"), err)
			r.logger.Warn("DownloadInfo failed", zap.String("pick_code", effectivePickCode), zap.String("driver", e.name), zap.Error(err))
			message := cookieIssueMessage("获取下载链接", err)
			r.log115CookieIssue("管理员", e.name, message, err)
			r.disableRuntimeCookie(e, message, err)
			continue
		}
		driverType := entryDriverType(e)
		cdURL := dlInfo.URL
		unchanged := forceRefresh && oldURL != "" && cdURL == oldURL
		if unchanged && i < len(ordered)-1 {
			// 还有后续账号：继续换账号重取，保留多账号恢复能力。
			r.logger.Warn("115 CDN refresh returned unchanged URL, trying next cookie", zap.String("driver", e.name))
			continue
		}
		now := time.Now()
		cacheTTL := r.downloadURLCacheTTL(cacheKey, cdURL, now)
		if unchanged {
			// 所有账号都返回同一 URL：沿用结果，但只写短 TTL 并标记 stale，
			// 避免后续请求长时间命中可能已失效的链接。
			r.logger.Warn("115 CDN refresh returned unchanged URL from all cookies, keeping short TTL", zap.String("driver", e.name))
			cacheTTL = redirectRefreshUnchangedTTL
		}
		if effectiveFileName != "" {
			dlInfo.FileName = effectiveFileName
		} else if dlInfo.FileName == "" && file != nil {
			dlInfo.FileName = file.Name
		}
		debugLogf("[redir302] %s DownloadInfo ok | pick_code=%s driver_type=%s\n", time.Now().Format("15:04:05"), effectivePickCode, driverType)
		r.logger.Info("DownloadInfo success", zap.String("pick_code", effectivePickCode), zap.String("driver", e.name), zap.String("driver_type", driverType))
		r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
			url:         cdURL,
			expiresAt:   now.Add(cacheTTL),
			header:      dlInfo.Header,
			fileName:    dlInfo.FileName,
			driverName:  e.name,
			driverType:  driverType,
			accountName: e.name,
		})
		r.recordLastIssuedDownloadURLForAccount(e.name, cacheKey, cdURL, now, unchanged)
		r.maybeCleanDownloadCache(now)
		trace := "ok"
		if forceRefresh {
			trace = "refresh ok"
			if unchanged {
				trace = "refresh unchanged"
			}
		}
		return &redirectResolveResult{
			entry:       e,
			url:         cdURL,
			header:      dlInfo.Header,
			trace:       trace,
			fileName:    dlInfo.FileName,
			driverType:  driverType,
			accountName: e.name,
		}
	}
	trace := "not found in 115"
	if forceRefresh {
		trace = "refresh failed in 115"
	}
	return &redirectResolveResult{trace: trace}
}

func pathFailureCacheKey(driverName, path115 string) string {
	return driverName + "|" + strings.Trim(filepath.Clean(path115), "/")
}

func (r *Redir302) getCachedPathFailure(cacheKey string) (error, bool) {
	if cached, ok := r.pathFailureCache.Load(cacheKey); ok {
		entry := cached.(*pathFailureCacheEntry)
		if time.Now().Before(entry.expiresAt) {
			return entry.err, true
		}
		r.pathFailureCache.Delete(cacheKey)
	}
	return nil, false
}

func (r *Redir302) cachePathFailure(cacheKey string, err error) {
	if err == nil {
		return
	}
	r.pathFailureCache.Store(cacheKey, &pathFailureCacheEntry{
		err:       err,
		expiresAt: time.Now().Add(30 * time.Second),
	})
	r.cleanPathFailureCache(time.Now())
}
