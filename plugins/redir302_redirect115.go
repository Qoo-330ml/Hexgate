package plugins

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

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

func (r *Redir302) activePoolResolver(ctx context.Context) (streamPoolResolver, string, error) {
	if r.poolResolver != nil {
		return r.poolResolver, "", nil
	}
	client, bootID, err := pluginhost.Default().EnsureClientWithBootID(ctx, "115")
	if err != nil {
		return nil, "", err
	}
	if err := r.ensurePoolSynced(ctx, client, bootID, false); err != nil && r.logger != nil {
		r.logger.Warn("同步 115 播放驱动池配置失败", zap.Error(err))
	}
	return client, bootID, nil
}

func (r *Redir302) ensurePoolSynced(ctx context.Context, resolver streamPoolResolver, bootID string, force bool) error {
	if resolver == nil {
		return nil
	}
	sock := ""
	if c, ok := resolver.(*vfsplugin.Client); ok {
		sock = c.SocketPath()
	}

	r.configMu.Lock()
	poolCfg := r.poolCfg
	r.configMu.Unlock()
	if poolCfg == nil {
		return nil
	}

	r.poolSyncMu.Lock()
	defer r.poolSyncMu.Unlock()
	if !force && r.poolSynced && (sock == "" || r.poolSyncedSock == sock) && (bootID == "" || r.poolSyncedBootID == bootID) {
		return nil
	}
	if err := resolver.SyncStreamPool(ctx, *poolCfg); err != nil {
		return err
	}
	r.poolSynced = true
	r.poolSyncedSock = sock
	r.poolSyncedBootID = bootID
	return nil
}

func (r *Redir302) hasTestResolveHooks() bool {
	for _, entry := range r.snapshotDriverEntries() {
		if entry != nil && entry.resolveStreamFunc != nil {
			return true
		}
	}
	return false
}

func (r *Redir302) shouldRefreshDownloadURL(key, marker string, logRefresh func()) bool {
	return r.shouldRefreshDownloadURLWithin(key, marker, playbackCDNRefreshTTL, playbackCDNRefreshRepeats, time.Now(), logRefresh)
}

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
					r.logger.Error("共享直链解析发生异常",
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

func pickCodeDownloadCacheKey(pickCode, userAgent string) string {
	key := "__pickcode:" + pickCode
	if userAgent = normalizeUserAgent(userAgent); userAgent != "" {
		key += "|ua=" + userAgent
	}
	return key
}

func pathDownloadCacheKey(path115, clientIP, userKey, userAgent string, coPlay bool) string {
	cacheKey := path115
	if coPlay && clientIP != "" {
		cacheKey += "|ip=" + clientIP
	}
	if userKey != "" {
		cacheKey += "|uk=" + userKey
	}
	if userAgent != "" {
		cacheKey += "|ua=" + userAgent
	}
	return cacheKey
}

func (r *Redir302) redirectBy115PickCode(ctx context.Context, pickCode string, preferred *driverEntry, clientIP, userKey, userAgent string, forceRefresh ...bool) (*driverEntry, string, http.Header, string, string, string, string) {
	userAgent = normalizeUserAgent(userAgent)
	cacheKey := pickCodeDownloadCacheKey(pickCode, userAgent)
	if userKey != "" {
		cacheKey += "|uk=" + userKey
	}
	force := len(forceRefresh) > 0 && forceRefresh[0]
	previousURL := ""
	var swrEntry *downloadURLCacheEntry
	if force {
		previousURL = r.previousDownloadURL(cacheKey)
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
				return r.redirectStreamUncached(fetchCtx, preferred, vfsplugin.StreamRequest{
					PickCode:     pickCode,
					Ref:          embyPickCodeCacheValue(pickCode),
					ClientIP:     clientIP,
					UserAgent:    userAgent,
					UserKey:      userKey,
					ForceRefresh: true,
				}, cacheKey, true, previousURL)
			})
		}
		return r.findDriverEntry(swrEntry.driverName), swrEntry.url, swrEntry.header, "cache hit", swrEntry.fileName, swrEntry.driverType, firstNonEmptyString(swrEntry.accountName, swrEntry.driverName)
	}

	groupKey := "pickcode:" + cacheKey
	if force {
		groupKey += "|force"
	}
	resolved := r.resolveRedirectShared(ctx, groupKey, func(fetchCtx context.Context) *redirectResolveResult {
		return r.redirectStreamUncached(fetchCtx, preferred, vfsplugin.StreamRequest{
			PickCode:     pickCode,
			Ref:          embyPickCodeCacheValue(pickCode),
			ClientIP:     clientIP,
			UserAgent:    userAgent,
			UserKey:      userKey,
			ForceRefresh: force,
		}, cacheKey, force, previousURL)
	})
	return resolved.values()
}

func (r *Redir302) redirectBy115Path(ctx context.Context, path115 string, preferred *driverEntry, clientIP, userKey, userAgent string, forceRefresh ...bool) (*driverEntry, string, http.Header, string, string, string, string) {
	debugLogf("[hexgate·302] %s 查询 115 路径 %s\n", time.Now().Format("15:04:05"), path115)
	userAgent = normalizeUserAgent(userAgent)
	cacheKey := pathDownloadCacheKey(path115, clientIP, userKey, userAgent, r.CoPlayCopy)
	force := len(forceRefresh) > 0 && forceRefresh[0]
	previousURL := ""
	var swrEntry *downloadURLCacheEntry
	if force {
		previousURL = r.previousDownloadURL(cacheKey)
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
				return r.redirectStreamUncached(fetchCtx, preferred, vfsplugin.StreamRequest{
					Ref:          path115,
					ClientIP:     clientIP,
					UserAgent:    userAgent,
					UserKey:      userKey,
					ForceRefresh: true,
				}, cacheKey, true, previousURL)
			})
		}
		return r.findDriverEntry(swrEntry.driverName), swrEntry.url, swrEntry.header, "cache hit", swrEntry.fileName, swrEntry.driverType, firstNonEmptyString(swrEntry.accountName, swrEntry.driverName)
	}

	groupKey := "path:" + cacheKey
	if force {
		groupKey += "|force"
	}
	resolved := r.resolveRedirectShared(ctx, groupKey, func(fetchCtx context.Context) *redirectResolveResult {
		return r.redirectStreamUncached(fetchCtx, preferred, vfsplugin.StreamRequest{
			Ref:          path115,
			ClientIP:     clientIP,
			UserAgent:    userAgent,
			UserKey:      userKey,
			ForceRefresh: force,
		}, cacheKey, force, previousURL)
	})
	return resolved.values()
}

func (r *Redir302) redirectStreamUncached(ctx context.Context, preferred *driverEntry, req vfsplugin.StreamRequest, cacheKey string, forceRefresh bool, previousURL ...string) *redirectResolveResult {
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

	if ctx.Err() != nil {
		return &redirectResolveResult{trace: ctx.Err().Error()}
	}
	oldURL := firstNonEmptyString(previousURL...)
	if r.hasTestResolveHooks() {
		return r.redirectWithTestHooks(ctx, preferred, req, cacheKey, forceRefresh, oldURL)
	}

	resolver, bootID, err := r.activePoolResolver(ctx)
	if err != nil {
		return &redirectResolveResult{trace: err.Error()}
	}
	if preferred != nil && req.InstanceID == "" {
		req.InstanceID = firstNonEmptyString(preferred.instanceID, preferred.name)
	}
	res, err := resolver.ResolvePoolStream(ctx, req)
	if err != nil && r.poolResolver == nil {
		// If the 115 plugin restarted with the same UDS socket path or dropped connection,
		// re-establish client, re-sync stream pool, and retry once.
		var pe *vfsplugin.PluginError
		isEmptyPoolOrTransport := !errors.As(err, &pe) || (pe != nil && pe.Code == vfsplugin.ErrCodeNotFound)
		if isEmptyPoolOrTransport && ctx.Err() == nil {
			if c, ok := resolver.(*vfsplugin.Client); ok && !errors.As(err, &pe) {
				pluginhost.Default().InvalidateClient("115", c)
			}
			if retryClient, retryBootID, retryErr := pluginhost.Default().EnsureClientWithBootID(ctx, "115"); retryErr == nil {
				if retryBootID != bootID || !errors.As(err, &pe) {
					if syncErr := r.ensurePoolSynced(ctx, retryClient, retryBootID, true); syncErr == nil {
						res, err = retryClient.ResolvePoolStream(ctx, req)
					}
				}
			}
		}
	}
	if err != nil {
		var pe *vfsplugin.PluginError
		if errors.As(err, &pe) && pe != nil && pe.Details != nil {
			if disabled := extractDisabledIDs(pe.Details["disabled_instances"]); len(disabled) > 0 {
				r.disablePluginInstances(disabled, err)
			}
		}
		return &redirectResolveResult{trace: err.Error()}
	}
	if res == nil {
		return &redirectResolveResult{trace: "not found in 115"}
	}
	if len(res.DisabledInstances) > 0 {
		r.disablePluginInstances(res.DisabledInstances, errors.New(res.Trace))
	}
	if strings.TrimSpace(res.URL) == "" {
		return &redirectResolveResult{trace: "not found in 115"}
	}

	accountName := firstNonEmptyString(res.Account, entryName(preferred))
	used := r.findDriverEntry(accountName)
	driverType := firstNonEmptyString(res.DriverType, entryDriverType(used), "cookie")
	unchanged := forceRefresh && oldURL != "" && res.URL == oldURL
	now := time.Now()
	cacheTTL := r.downloadURLCacheTTL(cacheKey, res.URL, now)
	if res.CacheTTLSec > 0 && time.Duration(res.CacheTTLSec)*time.Second < cacheTTL {
		cacheTTL = time.Duration(res.CacheTTLSec) * time.Second
	}
	if unchanged {
		cacheTTL = redirectRefreshUnchangedTTL
	}
	resolvedFileName := firstNonEmptyString(res.FileName, extractFileNameFromDirectURL(res.URL))
	if resolvedFileName == "" && req.Ref != "" && !strings.HasPrefix(req.Ref, embyPickCodeCachePrefix) {
		resolvedFileName = extractFileNameFromPath(req.Ref)
	}
	r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
		url:         res.URL,
		createdAt:   now,
		expiresAt:   now.Add(cacheTTL),
		header:      res.Header,
		fileName:    resolvedFileName,
		driverName:  accountName,
		driverType:  driverType,
		accountName: accountName,
	})
	r.recordLastIssuedDownloadURLForAccount(accountName, cacheKey, res.URL, now, unchanged)
	r.maybeCleanDownloadCache(now)

	trace := firstNonEmptyString(res.Trace, "ok")
	if forceRefresh && trace == "ok" {
		trace = "refresh ok"
	}
	if unchanged {
		trace = "refresh unchanged"
	}
	return &redirectResolveResult{
		entry:       used,
		url:         res.URL,
		header:      res.Header,
		trace:       trace,
		fileName:    resolvedFileName,
		driverType:  driverType,
		accountName: accountName,
	}
}

func (r *Redir302) redirectWithTestHooks(ctx context.Context, preferred *driverEntry, req vfsplugin.StreamRequest, cacheKey string, forceRefresh bool, oldURL string) *redirectResolveResult {
	ordered := orderedDriverEntries(r.driverEntries, preferred, forceRefresh)
	for i, e := range ordered {
		if ctx.Err() != nil {
			break
		}
		if e == nil || e.resolveStreamFunc == nil {
			continue
		}
		res, err := e.resolveStreamFunc(ctx, req)
		if err != nil {
			if r.logger != nil {
				r.logger.Warn("测试解析直链回调失败", zap.String("driver", e.name), zap.Error(err))
			}
			message := cookieIssueMessage("获取下载链接", err)
			r.log115CookieIssue("管理员", e.name, message, err)
			r.disableRuntimeCookie(e, message, err)
			continue
		}
		if res == nil || strings.TrimSpace(res.URL) == "" {
			continue
		}
		unchanged := forceRefresh && oldURL != "" && res.URL == oldURL
		if unchanged && i < len(ordered)-1 {
			continue
		}
		now := time.Now()
		cacheTTL := r.downloadURLCacheTTL(cacheKey, res.URL, now)
		if unchanged {
			cacheTTL = redirectRefreshUnchangedTTL
		}
		driverType := firstNonEmptyString(res.DriverType, entryDriverType(e), "cookie")
		accountName := firstNonEmptyString(res.Account, e.name)
		resolvedFileName := firstNonEmptyString(res.FileName, extractFileNameFromDirectURL(res.URL))
		if resolvedFileName == "" && req.Ref != "" && !strings.HasPrefix(req.Ref, embyPickCodeCachePrefix) {
			resolvedFileName = extractFileNameFromPath(req.Ref)
		}
		r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
			url:         res.URL,
			createdAt:   now,
			expiresAt:   now.Add(cacheTTL),
			header:      res.Header,
			fileName:    resolvedFileName,
			driverName:  e.name,
			driverType:  driverType,
			accountName: accountName,
		})
		r.recordLastIssuedDownloadURLForAccount(accountName, cacheKey, res.URL, now, unchanged)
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
			url:         res.URL,
			header:      res.Header,
			trace:       trace,
			fileName:    resolvedFileName,
			driverType:  driverType,
			accountName: accountName,
		}
	}
	return &redirectResolveResult{trace: "not found"}
}

func extractDisabledIDs(raw any) []string {
	slice, ok := raw.([]any)
	if !ok {
		if strSlice, ok := raw.([]string); ok {
			return strSlice
		}
		return nil
	}
	out := make([]string, 0, len(slice))
	for _, item := range slice {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func pathFailureCacheKey(driverName, path115 string) string {
	return driverName + "|" + strings.Trim(filepath.Clean(path115), "/")
}
