package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	neturl "net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

func (r *Redir302) rewriteEmbyPlaybackInfo(w http.ResponseWriter, req *http.Request, itemID string, selected *driverEntry, clientIP string) (bool, error) {
	userAgent := normalizeUserAgent(req.UserAgent())
	playbackRequest := isEmbyPlaybackRequest(req)
	userID := embyUserIDFromRequest(req)
	if userID == "" {
		if cachedUserID, ok := loadTimedString(&r.embyItemUserCache, itemID); ok {
			userID = cachedUserID
		}
	}
	personalGuest := r.pickGuestForEmbyUser(userID)

	// 已有媒体源提示时，让 115 取链与 Emby 生成 PlaybackInfo 并行。
	// 响应回来后必须再次比对 source，避免用户切换版本时误发旧链接。
	var pipeline *playbackInfoDirectURLPipeline
	if playbackRequest && r.PlaybackPreheat && requestedEmbyMediaSourceID(req) == "" {
		if sourceHint := r.cachedPlaybackInfoSource(itemID); sourceHint != "" {
			pipeline = r.startPlaybackInfoDirectURLPipeline(req.Context(), sourceHint, selected, clientIP, userAgent, personalGuest)
			defer pipeline.cancel()
		}
	}

	if r.EmbyURL == "" {
		return false, nil
	}
	upstreamURL, err := neturl.Parse(strings.TrimRight(r.EmbyURL, "/") + req.URL.RequestURI())
	if err != nil {
		return true, err
	}
	proxyReq, err := http.NewRequestWithContext(req.Context(), req.Method, upstreamURL.String(), req.Body)
	if err != nil {
		return true, err
	}
	proxyReq.Header = req.Header.Clone()
	proxyReq.Header.Del("Accept-Encoding")
	proxyReq.Host = upstreamURL.Host

	resp, err := embyAPIHTTPClient.Do(proxyReq)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		return true, err
	}
	if resp.StatusCode == http.StatusOK && strings.Contains(resp.Header.Get("Content-Type"), "json") {
		foundStandardSource := false
		if source115 := extractPlaybackInfo115Source(body, r.StandardSTRMHost); source115 != "" {
			foundStandardSource = true
			r.embyPathCache.Store("emby:"+itemID, source115)
			r.rememberEmbySource(itemID, source115)
			if userID != "" {
				storeTimedString(&r.sourceUserCache, source115, userID, timedUserCacheTTL)
				personalGuest = r.pickGuestForEmbyUser(userID)
			}
			if r.store != nil {
				go r.store.SetEmbyPath(itemID, source115)
			}
			expiredPlayback := playbackRequest && r.isEmbyUserExpired(userID)
			expiredNoticeRewritten := false
			if expiredPlayback {
				if directURL, fileName, trace := r.resolveExpiredNoticeURL(req, selected); directURL != "" {
					if rewritten, changed := rewritePlaybackInfoSTRMURLsToDirectURL(body, r.StandardSTRMHost, directURL); changed {
						body = rewritten
						expiredNoticeRewritten = true
						resp.Header.Del("Content-Encoding")
						resp.Header.Del("Content-Length")
						resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
						if fileName != "" {
							resp.Header.Set("Content-Disposition", buildContentDisposition(fileName))
						}
						r.logger.Info("rewrite expired PlaybackInfo to notice video",
							zap.String("item", itemID),
							zap.String("user_id", userID),
							zap.String("trace", trace))
					}
				} else {
					r.logger.Warn("expired user notice redirect unavailable, continuing original PlaybackInfo flow",
						zap.String("user_id", userID),
						zap.String("item", itemID))
				}
			}
			if !expiredNoticeRewritten {
				if !playbackRequest {
					// 元数据请求不需要 CDN 地址：立即返回，115 取链放到后台。
					// 用户若马上点击，后续请求会复用同一 singleflight，不会重复取链。
					if r.PlaybackPreheat {
						r.prewarmEmbyRedirectURL(itemID, source115, selected, clientIP, userAgent, personalGuest)
					}
				} else {
					forceRefresh := r.shouldRefreshPlaybackInfoCDN(clientIP, source115, userAgent)
					usedPipeline := pipeline != nil && pipeline.source == source115 && !forceRefresh
					if pipeline != nil && !usedPipeline {
						pipeline.cancel()
					}

					var directURL, fileName, trace string
					if usedPipeline {
						result := pipeline.wait(req.Context())
						directURL, fileName, trace = result.url, result.fileName, result.trace
					} else {
						directURL, fileName, trace = r.resolvePlaybackInfoDirectURL(req.Context(), source115, selected, clientIP, userAgent, personalGuest, forceRefresh)
					}
					if directURL != "" {
						if rewritten, changed := rewritePlaybackInfoSTRMURLsToDirectURL(body, r.StandardSTRMHost, directURL); changed {
							body = rewritten
							resp.Header.Del("Content-Encoding")
							resp.Header.Del("Content-Length")
							resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
							if fileName != "" {
								resp.Header.Set("Content-Disposition", buildContentDisposition(fileName))
							}
							debugLogf("[redir302] %s rewrite PlaybackInfo STRM to CDN | item=%s source=%s trace=%s pipeline=%t -> %s\n",
								time.Now().Format("15:04:05"), itemID, source115, trace, usedPipeline, safeCDNURLForLog(directURL))
							r.logger.Info("rewrite PlaybackInfo STRM to CDN",
								zap.String("item", itemID),
								zap.String("source", source115),
								zap.String("trace", trace),
								zap.Bool("pipelined", usedPipeline))
						}
					} else if r.PlaybackPreheat && !usedPipeline && trace != "storage_proxy" {
						r.prewarmEmbyRedirectURL(itemID, source115, selected, clientIP, userAgent, personalGuest)
					}
				}
			}
		}
		if !foundStandardSource {
			if rewritten, changed := rewriteNonStandardPlaybackInfoSTRMToEmby(body, r.StandardSTRMHost); changed {
				body = rewritten
				resp.Header.Del("Content-Encoding")
				resp.Header.Del("Content-Length")
				resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
				debugLogf("[redir302] %s rewrite non-standard PlaybackInfo STRM to Emby | item=%s\n", time.Now().Format("15:04:05"), itemID)
				r.logger.Info("rewrite non-standard PlaybackInfo STRM to Emby", zap.String("item", itemID))
			}
		}
		if rewritten, changed := rewritePlaybackInfoSTRMURLs(body, req, r.StandardSTRMHost); changed {
			body = rewritten
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("Content-Length")
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			debugLogf("[redir302] %s rewrite PlaybackInfo STRM host | item=%s host=%s\n", time.Now().Format("15:04:05"), itemID, req.Host)
			r.logger.Info("rewrite PlaybackInfo STRM host", zap.String("item", itemID), zap.String("host", req.Host))
		}
	}

	destHeader := w.Header()
	for k, vv := range resp.Header {
		if hopByHopHeaders[k] {
			continue
		}
		for _, v := range vv {
			destHeader.Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return true, nil
}

func (r *Redir302) storeEmbySource(itemID, source115 string) {
	if itemID == "" || source115 == "" {
		return
	}
	r.embyPathCache.Store("emby:"+itemID, source115)
	r.rememberEmbySource(itemID, source115)
	if r.store != nil {
		go r.store.SetEmbyPath(itemID, source115)
	}
}

func (r *Redir302) prewarmEmbyRedirectURL(itemID string, source115 string, selected *driverEntry, clientIP string, userAgent string, personalGuest *guestEntry) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		r.runPrewarmEmbyRedirectURL(ctx, itemID, source115, selected, clientIP, userAgent, personalGuest)
	}()
}

func (r *Redir302) runPrewarmEmbyRedirectURL(ctx context.Context, itemID string, source115 string, selected *driverEntry, clientIP string, userAgent string, personalGuest *guestEntry) {
	if storageName, storagePath, ok := embyStorageFromCacheValue(source115); ok {
		directURL, _, trace, storageType, resolvedName := r.resolveStoragePlaybackStream(ctx, storageName, storagePath, clientIP, userAgent)
		if trace == "storage_missing" || trace == "storage_resolve_failed" {
			if r.logger != nil {
				r.logger.Warn("prewarm Emby storage failed",
					zap.String("item_id", itemID),
					zap.String("storage", storageName),
					zap.String("path", storagePath),
					zap.String("trace", trace))
			}
			return
		}
		if resolvedName == "" {
			resolvedName = storageName
		}
		r.logPlaybackEvent("Emby prepare", source115, clientIP, resolvedName, storageType, resolvedName)
		if r.logger != nil {
			r.logger.Info("prewarm Emby storage",
				zap.String("item_id", itemID),
				zap.String("storage", storageName),
				zap.String("path", storagePath),
				zap.String("trace", trace),
				zap.Bool("direct_url", directURL != ""),
				zap.String("driver_type", storageType))
		}
		return
	}

	driverName := entryName(selected)
	if r.shouldUseInstantTransfer() && selected != nil {
		targetGuests := r.instantTransferTargetGuests(personalGuest)
		if len(targetGuests) > 0 {
			logCtx := dedupeInstantTransferLog(summaryInstantTransferLog(ctx))
			r.logInstantTransferStepContext(logCtx, "开始预先准备播放链接", source115, driverName, "", fmt.Sprintf("item=%s", itemID))
			if result, err := r.getRedirectUrlByInstantTransfer(
				logCtx,
				driverName,
				targetGuests,
				source115,
				instantTransferFilename(source115),
				userAgent,
			); err == nil && result != nil && result.targetURL != "" {
				r.logInstantTransferStepContext(logCtx, "预先准备完成", source115, driverName, result.accountName, fmt.Sprintf("item=%s", itemID))
				r.logPlaybackEvent("Emby prepare", source115, clientIP, driverName, "instant_transfer", result.accountName)
				r.logger.Info("prewarm Emby CDN",
					zap.String("item_id", itemID),
					zap.String("source", source115),
					zap.String("trace", result.trace),
					zap.String("driver_type", "instant_transfer"),
					zap.String("target_account", result.accountName))
				return
			} else if err != nil {
				r.logInstantTransferStepContext(logCtx, "预先准备失败，播放时再重试", source115, driverName, "", err.Error())
				r.logger.Warn("prewarm Emby instant transfer failed, falling back",
					zap.String("item_id", itemID),
					zap.String("source", source115),
					zap.Error(err))
			}
		}
	}

	var usedEntry *driverEntry
	var targetURL, trace, driverType, accountName string
	if pickCode, ok := embyPickCodeFromCacheValue(source115); ok {
		usedEntry, targetURL, _, trace, _, driverType, accountName = r.redirectBy115PickCode(ctx, pickCode, selected, userAgent)
	} else {
		usedEntry, targetURL, _, trace, _, driverType, accountName = r.redirectBy115Path(ctx, source115, selected, clientIP, userAgent)
	}
	if targetURL == "" {
		r.logger.Warn("prewarm Emby CDN failed", zap.String("item_id", itemID), zap.String("source", source115), zap.String("trace", trace))
		return
	}
	driverName = entryName(usedEntry)
	if driverName == "" {
		driverName = entryName(selected)
	}
	r.logPlaybackEvent("Emby prepare", source115, clientIP, driverName, driverType, accountName)
	r.logger.Info("prewarm Emby CDN", zap.String("item_id", itemID), zap.String("source", source115), zap.String("trace", trace), zap.String("driver_type", driverType))
}

func (r *Redir302) resolvePlaybackInfoDirectURL(ctx context.Context, source115 string, selected *driverEntry, clientIP string, userAgent string, preferredGuest *guestEntry, forceRefresh bool) (string, string, string) {
	if storageName, storagePath, ok := embyStorageFromCacheValue(source115); ok {
		directURL, fileName, trace, _, _ := r.resolveStoragePlaybackStream(ctx, storageName, storagePath, clientIP, userAgent)
		return directURL, fileName, trace
	}
	sourceKey := playbackSourceKey(source115)
	if r.shouldUseInstantTransfer() && selected != nil {
		targetGuests := r.instantTransferTargetGuests(preferredGuest)
		if len(targetGuests) > 0 {
			if result, err := r.getRedirectUrlByInstantTransfer(ctx, selected.name, targetGuests, source115, instantTransferFilename(source115), userAgent, forceRefresh); err == nil && result != nil && result.targetURL != "" {
				if result.accountName != "" {
					r.markPlaybackLease(result.accountName, sourceKey, clientIP, userAgent)
				}
				return result.targetURL, result.fileName, "instant_transfer"
			}
		}
	}
	var usedEntry *driverEntry
	var targetURL, trace, fileName string
	if pickCode, ok := embyPickCodeFromCacheValue(source115); ok {
		usedEntry, targetURL, _, trace, fileName, _, _ = r.redirectBy115PickCode(ctx, pickCode, selected, userAgent, forceRefresh)
	} else {
		usedEntry, targetURL, _, trace, fileName, _, _ = r.redirectBy115Path(ctx, source115, selected, clientIP, userAgent, forceRefresh)
	}
	if targetURL == "" {
		return "", "", trace
	}
	dlEntry := usedEntry
	if dlEntry == nil {
		dlEntry = selected
	}
	if dlEntry != nil && shouldThrottlePlaybackRedirect(r, dlEntry, trace, sourceKey, clientIP, userAgent) {
		if err := dlEntry.downloadLimiter.Wait(ctx); err != nil {
			return "", "", err.Error()
		}
		r.markPlaybackLease(dlEntry.name, sourceKey, clientIP, userAgent)
	} else if dlEntry != nil {
		r.markPlaybackLease(dlEntry.name, sourceKey, clientIP, userAgent)
	}
	return targetURL, fileName, trace
}

func (r *Redir302) expiredUserIDForSource(req *http.Request, source string) string {
	userID := embyUserIDFromRequest(req)
	if userID == "" {
		if cachedUserID, ok := loadTimedString(&r.sourceUserCache, source); ok {
			userID = cachedUserID
		}
	}
	if r.isEmbyUserExpired(userID) {
		return userID
	}
	return ""
}

func (r *Redir302) isEmbyUserExpired(userID string) bool {
	userID = strings.TrimSpace(userID)
	if userID == "" || r.store == nil || r.store.DB == nil || r.store.EmbyUserAccounts == nil {
		return false
	}
	now := time.Now()
	if cached, ok := r.userExpiryCache.Load(userID); ok {
		if entry, _ := cached.(*userExpiryCacheEntry); entry != nil && now.Before(entry.expiresAt) {
			return entry.expired
		}
	}
	expired := false
	if account, err := r.store.EmbyUserAccounts.GetByEmbyUserID(r.store.DB, userID); err == nil && account != nil {
		expired = database.EmbyUserAccountExpired(*account, now)
	}
	r.userExpiryCache.Store(userID, &userExpiryCacheEntry{expired: expired, expiresAt: now.Add(embyUserExpiryCacheTTL)})
	r.userExpiryCache.Range(func(k, v any) bool {
		if entry, _ := v.(*userExpiryCacheEntry); entry == nil || now.After(entry.expiresAt) {
			r.userExpiryCache.Delete(k)
		}
		return true
	})
	return expired
}

func (r *Redir302) resolveExpiredNoticeURL(req *http.Request, selected *driverEntry) (string, string, string) {
	if pickCode, err := r.ensureExpiredNoticePickCode(req.Context(), selected); err == nil {
		_, targetURL, _, trace, fileName, _, _ := r.redirectBy115PickCode(req.Context(), pickCode, selected, normalizeUserAgent(req.UserAgent()))
		if targetURL != "" {
			if fileName == "" {
				fileName = expiredNoticeFileName
			}
			return targetURL, fileName, "expired_notice:" + trace
		}
	}
	scheme := req.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		scheme = "http"
		if req.TLS != nil {
			scheme = "https"
		}
	}
	return scheme + "://" + req.Host + expiredNoticePath, expiredNoticeFileName, "expired_notice:local"
}

func (r *Redir302) ensureExpiredNoticePickCode(ctx context.Context, selected *driverEntry) (string, error) {
	if selected == nil || selected.dualDriver == nil || selected.dualDriver.CookieDriver() == nil {
		return "", fmt.Errorf("管理员 115 Cookie 不可用")
	}
	if r.expiredNoticePickCode != "" {
		return r.expiredNoticePickCode, nil
	}

	r.expiredNoticeMu.Lock()
	defer r.expiredNoticeMu.Unlock()
	if r.expiredNoticePickCode != "" {
		return r.expiredNoticePickCode, nil
	}

	driver := selected.dualDriver.CookieDriver()
	remotePath := clean115Path(filepath.Join(expiredNoticeDir, expiredNoticeFileName))
	if file, err := driver.GetFileByPath(ctx, remotePath); err == nil && file != nil && strings.TrimSpace(file.PickCode) != "" {
		r.expiredNoticePickCode = strings.TrimSpace(file.PickCode)
		return r.expiredNoticePickCode, nil
	}

	return "", fmt.Errorf("115 未找到过期提示视频")
}

func extractPlaybackInfo115Path(body []byte, standardHost string) string {
	source := extractPlaybackInfo115Source(body, standardHost)
	if path, ok := embyPathFromCacheValue(source); ok {
		return path
	}
	return ""
}

func extractPlaybackInfo115Source(body []byte, standardHost string) string {
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return find115SourceInPlaybackInfo(payload, standardHost)
}

func find115SourceInPlaybackInfo(v any, standardHost string) string {
	switch x := v.(type) {
	case map[string]any:
		for _, key := range []string{"Path", "DirectStreamUrl", "TranscodingUrl"} {
			if s, ok := x[key].(string); ok {
				if source := extract115SourceFromString(s, standardHost); source != "" {
					return source
				}
			}
		}
		for _, val := range x {
			if source := find115SourceInPlaybackInfo(val, standardHost); source != "" {
				return source
			}
		}
	case []any:
		for _, item := range x {
			if source := find115SourceInPlaybackInfo(item, standardHost); source != "" {
				return source
			}
		}
	}
	return ""
}

func extract115PathFromString(raw string, standardHost string) string {
	source := extract115SourceFromString(raw, standardHost)
	path, _ := embyPathFromCacheValue(source)
	return path
}

func extract115SourceFromString(raw string, standardHost string) string {
	u, err := neturl.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Path != standardSTRMPath {
		return ""
	}
	if standardHost == "" || !strings.EqualFold(u.Host, standardHost) {
		return ""
	}
	if storage := strings.TrimSpace(u.Query().Get("storage")); storage != "" {
		if path := strings.TrimSpace(u.Query().Get("path")); path != "" {
			return embyStorageCacheValue(storage, path)
		}
	}
	if path := u.Query().Get("path"); path != "" {
		return path
	}
	if pickCode := strings.TrimSpace(u.Query().Get("pickcode")); pickCode != "" {
		return embyPickCodeCacheValue(pickCode)
	}
	return ""
}

func embyPickCodeCacheValue(pickCode string) string {
	if pickCode == "" {
		return ""
	}
	return embyPickCodeCachePrefix + pickCode
}

func embyPickCodeFromCacheValue(value string) (string, bool) {
	pickCode, ok := strings.CutPrefix(value, embyPickCodeCachePrefix)
	return pickCode, ok && pickCode != ""
}

func embyPathFromCacheValue(value string) (string, bool) {
	if value == "" || strings.HasPrefix(value, embyPickCodeCachePrefix) || strings.HasPrefix(value, embyStorageCachePrefix) {
		return "", false
	}
	return value, true
}

func rewritePlaybackInfoSTRMURLs(body []byte, req *http.Request, standardHost string) ([]byte, bool) {
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, false
	}
	changed := rewriteSTRMURLValues(payload, req, standardHost)
	if !changed {
		return body, false
	}
	rewritten, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return rewritten, true
}

func rewritePlaybackInfoSTRMURLsToDirectURL(body []byte, standardHost string, directURL string) ([]byte, bool) {
	if directURL == "" {
		return body, false
	}
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, false
	}
	changed := rewriteSTRMURLValuesToDirectURL(payload, standardHost, directURL)
	if !changed {
		return body, false
	}
	rewritten, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return rewritten, true
}

func rewriteNonStandardPlaybackInfoSTRMToEmby(body []byte, standardHost string) ([]byte, bool) {
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, false
	}
	changed := rewriteNonStandardPlaybackInfoValues(payload, standardHost)
	if !changed {
		return body, false
	}
	rewritten, err := json.Marshal(payload)
	if err != nil {
		return body, false
	}
	return rewritten, true
}

func rewriteNonStandardPlaybackInfoValues(v any, standardHost string) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		if path, ok := x["Path"].(string); ok && isNonStandardSTRMPlaybackPath(path, standardHost) {
			if fallback := embyPlaybackFallbackURL(x); fallback != "" {
				x["Path"] = fallback
				changed = true
			}
		}
		for _, val := range x {
			if rewriteNonStandardPlaybackInfoValues(val, standardHost) {
				changed = true
			}
		}
	case []any:
		for _, item := range x {
			if rewriteNonStandardPlaybackInfoValues(item, standardHost) {
				changed = true
			}
		}
	}
	return changed
}

func embyPlaybackFallbackURL(source map[string]any) string {
	for _, key := range []string{"DirectStreamUrl", "TranscodingUrl"} {
		if value, ok := source[key].(string); ok && isEmbyPlaybackURL(value) {
			return value
		}
	}
	return ""
}

func isNonStandardSTRMPlaybackPath(rawURL string, standardHost string) bool {
	u, err := neturl.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	if extract115SourceFromString(rawURL, standardHost) != "" {
		return false
	}
	return !isEmbyPlaybackURL(rawURL)
}

func isEmbyPlaybackURL(rawURL string) bool {
	u, err := neturl.Parse(rawURL)
	if err != nil {
		return false
	}
	path := strings.ToLower(u.Path)
	return strings.HasPrefix(path, "/emby/videos/") ||
		strings.HasPrefix(path, "/videos/") ||
		strings.HasPrefix(path, "/emby/audio/") ||
		strings.HasPrefix(path, "/audio/")
}

func rewriteSTRMURLValuesToDirectURL(v any, standardHost string, directURL string) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		for key, val := range x {
			if s, ok := val.(string); ok && (key == "Path" || key == "DirectStreamUrl" || key == "TranscodingUrl") {
				if extract115SourceFromString(s, standardHost) != "" {
					x[key] = directURL
					changed = true
				}
				continue
			}
			if rewriteSTRMURLValuesToDirectURL(val, standardHost, directURL) {
				changed = true
			}
		}
	case []any:
		for _, item := range x {
			if rewriteSTRMURLValuesToDirectURL(item, standardHost, directURL) {
				changed = true
			}
		}
	}
	return changed
}

func rewriteSTRMURLValues(v any, req *http.Request, standardHost string) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		for key, val := range x {
			if s, ok := val.(string); ok && (key == "Path" || key == "DirectStreamUrl" || key == "TranscodingUrl") {
				if rewritten, ok := rewriteSTRMURLHost(s, req, standardHost); ok {
					x[key] = rewritten
					changed = true
				}
				continue
			}
			if rewriteSTRMURLValues(val, req, standardHost) {
				changed = true
			}
		}
	case []any:
		for _, item := range x {
			if rewriteSTRMURLValues(item, req, standardHost) {
				changed = true
			}
		}
	}
	return changed
}

func rewriteSTRMURLHost(rawURL string, req *http.Request, standardHost string) (string, bool) {
	u, err := neturl.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Path != standardSTRMPath {
		return rawURL, false
	}
	if standardHost == "" || !strings.EqualFold(u.Host, standardHost) || !strings.EqualFold(req.Host, standardHost) {
		return rawURL, false
	}
	q := u.Query()
	if q.Get("path") == "" && q.Get("pickcode") == "" {
		return rawURL, false
	}
	scheme := "http"
	if req.TLS != nil {
		scheme = "https"
	}
	if forwardedProto := req.Header.Get("X-Forwarded-Proto"); forwardedProto == "http" || forwardedProto == "https" {
		scheme = forwardedProto
	}
	if u.Scheme == scheme && u.Host == req.Host {
		return rawURL, false
	}
	u.Scheme = scheme
	u.Host = req.Host
	return u.String(), true
}

func (r *Redir302) lookupEmbyItem115Path(ctx context.Context, itemID string) string {
	cacheKey := "emby:" + itemID
	if cached, ok := r.embyPathCache.Load(cacheKey); ok {
		return cached.(string)
	}

	if r.store != nil {
		if dbPath, err := r.store.GetEmbyPath(itemID); err == nil && dbPath != "" {
			r.embyPathCache.Store(cacheKey, dbPath)
			debugLogf("[redir302] %s Emby path DB hit: item=%s -> %s\n", time.Now().Format("15:04:05"), itemID, dbPath)
			return dbPath
		}
	}

	source115 := r.fetchEmbyItem115Source(ctx, itemID, "", false)
	if source115 == "" {
		return ""
	}
	r.embyPathCache.Store(cacheKey, source115)
	if r.store != nil {
		go r.store.SetEmbyPath(itemID, source115)
	}
	debugLogf("[redir302] %s Emby item %s -> 115 source=%s\n", time.Now().Format("15:04:05"), itemID, source115)
	return source115
}

func (r *Redir302) fetchEmbyItem115Source(ctx context.Context, itemID, mediaSourceID string, requireRequestedSource bool) string {
	if r.EmbyUserID == "" && r.EmbyURL != "" && r.EmbyAPIKey != "" {
		r.fetchEmbyAdminUserID()
	}
	if r.EmbyUserID == "" {
		debugLogf("[redir302] %s Emby user id is empty, cannot query item %s\n", time.Now().Format("15:04:05"), itemID)
		return ""
	}

	queryURL := fmt.Sprintf("%s/emby/Users/%s/Items/%s?Fields=MediaSources&api_key=%s",
		r.EmbyURL, r.EmbyUserID, itemID, r.EmbyAPIKey)
	req, err := http.NewRequestWithContext(ctx, "GET", queryURL, nil)
	if err != nil {
		debugLogf("[redir302] %s Emby API request error: %v\n", time.Now().Format("15:04:05"), err)
		return ""
	}
	req.Header.Set("X-Emby-Token", r.EmbyAPIKey)

	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		debugLogf("[redir302] %s Emby API query failed: %v\n", time.Now().Format("15:04:05"), err)
		return ""
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		debugLogf("[redir302] %s Emby API response read error: %v\n", time.Now().Format("15:04:05"), err)
		return ""
	}
	debugLogf("[redir302] %s Emby API response status=%d body_preview=%s\n",
		time.Now().Format("15:04:05"), resp.StatusCode, string(body[:min(len(body), 100)]))

	if resp.StatusCode != 200 {
		debugLogf("[redir302] %s Emby API returned non-200: %d\n", time.Now().Format("15:04:05"), resp.StatusCode)
		return ""
	}

	var item struct {
		MediaSources []struct {
			ID   string `json:"Id"`
			Path string `json:"Path"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(body, &item); err != nil {
		debugLogf("[redir302] %s Emby API response parse error: %v\n", time.Now().Format("15:04:05"), err)
		return ""
	}

	if len(item.MediaSources) == 0 {
		debugLogf("[redir302] %s Emby item %s has no MediaSources\n", time.Now().Format("15:04:05"), itemID)
		return ""
	}
	if requireRequestedSource && strings.TrimSpace(mediaSourceID) == "" && len(item.MediaSources) > 1 {
		debugLogf("[redir302] %s Emby item %s has multiple MediaSources but request has no MediaSourceId\n", time.Now().Format("15:04:05"), itemID)
		return ""
	}

	mediaSource := item.MediaSources[0]
	mediaSourceID = strings.TrimSpace(mediaSourceID)
	if mediaSourceID != "" {
		found := false
		for _, candidate := range item.MediaSources {
			if strings.EqualFold(candidate.ID, mediaSourceID) {
				mediaSource = candidate
				found = true
				break
			}
		}
		if !found {
			debugLogf("[redir302] %s Emby item %s requested MediaSource %s not found\n", time.Now().Format("15:04:05"), itemID, mediaSourceID)
			return ""
		}
	}

	msURL := mediaSource.Path
	source115 := extract115SourceFromString(msURL, r.StandardSTRMHost)
	if source115 == "" {
		debugLogf("[redir302] %s Emby item %s MediaSource has no path or pickcode param: %s\n", time.Now().Format("15:04:05"), itemID, msURL)
		return ""
	}
	return source115
}

func (r *Redir302) getMediaSourceId(path string) string {
	return "115:" + path
}
