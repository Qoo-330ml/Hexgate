package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

func (r *Redir302) rewriteEmbyPlaybackInfo(w http.ResponseWriter, req *http.Request, itemID string, selected *driverEntry, clientIP string) (bool, error) {
	userAgent := normalizeUserAgent(req.UserAgent())
	playbackRequest := isEmbyPlaybackRequest(req)
	userID := embyUserIDFromRequest(req)
	if userID == "" {
		if cachedUserID, ok := loadTimedString(&r.embyItemUserCache, clientIP+"|"+itemID); ok {
			userID = cachedUserID
		}
	}

	embyURL := r.getEmbyURL()
	stdHost := r.getStandardSTRMHost()
	preheat := r.getPlaybackPreheat()
	requestedMSID := requestedEmbyMediaSourceID(req)

	// 已有媒体源提示时，让取链与 Emby 生成 PlaybackInfo 并行。
	// 响应回来后必须再次比对 source，避免用户切换版本时误发旧链接。
	var pipeline *playbackInfoDirectURLPipeline
	if playbackRequest && preheat && requestedMSID == "" {
		if sourceHint := r.cachedPlaybackInfoSource(itemID); sourceHint != "" {
			pipeline = r.startPlaybackInfoDirectURLPipeline(req.Context(), sourceHint, selected, clientIP, userID, userAgent)
			defer pipeline.cancel()
		}
	}

	if embyURL == "" {
		return false, nil
	}
	upstreamURL, err := neturl.Parse(strings.TrimRight(embyURL, "/") + req.URL.RequestURI())
	if err != nil {
		return true, err
	}
	proxyReq, err := http.NewRequestWithContext(req.Context(), req.Method, upstreamURL.String(), req.Body)
	if err != nil {
		return true, err
	}
	proxyReq.Header = req.Header.Clone()
	proxyReq.Header.Del("Accept-Encoding")
	r.applyForwardedClientHeaders(proxyReq.Header, req)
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
		if r.getMediaSegmentsEnabled() {
			r.enqueuePlaybackSegmentBackfill(itemID)
		}
		if token := embyTokenFromRequest(req); token != "" && embyURL != "" {
			if ok, verifiedUID := r.verifyEmbyRequestAuthWithHint(req.Context(), req, userID); ok && verifiedUID != "" {
				userID = verifiedUID
			}
		}
		if doc, ok := parsePlaybackInfoDoc(body); ok {
			foundStandardSource := false
			if source115 := doc.extract115Source(stdHost, requestedMSID); source115 != "" {
				foundStandardSource = true
				doc.recordSourceTitlesAndMediaSources(r, itemID, stdHost)
				if requestedMSID == "" {
					r.storeEmbySource(itemID, source115)
				} else {
					r.rememberEmbySourceForMediaSource(itemID, requestedMSID, source115)
				}
				if userID != "" {
					storeTimedString(&r.sourceUserCache, clientIP+"|"+source115, userID, timedUserCacheTTL)
				}
				expiredPlayback := playbackRequest && r.isEmbyUserExpired(userID)
				expiredNoticeRewritten := false
				if expiredPlayback {
					if directURL, fileName, trace := r.resolveExpiredNoticeURL(req, selected); directURL != "" {
						if doc.rewriteSTRMURLsToDirectURL(stdHost, "", directURL) {
							expiredNoticeRewritten = true
							if fileName != "" {
								resp.Header.Set("Content-Disposition", buildContentDisposition(fileName))
							}
							r.logger.Info("已将到期用户的 PlaybackInfo 改写为提示视频",
								zap.String("item", itemID),
								zap.String("user_id", userID),
								zap.String("trace", trace))
						}
					}
					if !expiredNoticeRewritten {
						if pipeline != nil {
							pipeline.cancel()
						}
						r.logger.Warn("到期提示视频重定向不可用，已拦截 PlaybackInfo",
							zap.String("user_id", userID),
							zap.String("item", itemID))
						http.Error(w, "账号已到期，禁止播放", http.StatusForbidden)
						return true, nil
					}
				}
				if !expiredNoticeRewritten {
					if !playbackRequest {
						if preheat {
							r.prewarmEmbyRedirectURL(itemID, source115, selected, clientIP, userID, userAgent)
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
							directURL, fileName, trace = r.resolvePlaybackInfoDirectURL(req.Context(), source115, selected, clientIP, userID, userAgent, forceRefresh)
						}
						if directURL != "" {
							if doc.rewriteSTRMURLsToDirectURL(stdHost, source115, directURL) {
								if fileName != "" {
									resp.Header.Set("Content-Disposition", buildContentDisposition(fileName))
								}
								debugLogf("[hexgate·302] %s PlaybackInfo 已改写为直链 item=%s source=%s trace=%s pipeline=%t -> %s\n",
									time.Now().Format("15:04:05"), itemID, source115, trace, usedPipeline, safeCDNURLForLog(directURL))
								r.logger.Info("已将 PlaybackInfo 中的 STRM 改写为直链",
									zap.String("item", itemID),
									zap.String("source", source115),
									zap.String("trace", trace),
									zap.Bool("pipelined", usedPipeline))
							}
						} else if preheat && !usedPipeline && trace != "storage_proxy" {
							r.prewarmEmbyRedirectURL(itemID, source115, selected, clientIP, userID, userAgent)
						}
					}
				}
			}
			if !foundStandardSource {
				if doc.rewriteNonStandardSTRMToEmby(stdHost) {
					debugLogf("[hexgate·302] %s PlaybackInfo 非标准 STRM 改写回 Emby item=%s\n", time.Now().Format("15:04:05"), itemID)
					r.logger.Info("已将非标准 STRM 的 PlaybackInfo 改写回 Emby 代理", zap.String("item", itemID))
				}
			}
			var signer func(string) string
			if playbackRequest {
				signer = func(u string) string {
					return r.signSTRMURL(u, userID)
				}
			}
			if doc.rewriteSTRMURLsWithScheme(r, req, stdHost, signer) {
				debugLogf("[hexgate·302] %s PlaybackInfo 重写主机地址 item=%s host=%s\n", time.Now().Format("15:04:05"), itemID, req.Host)
				r.logger.Info("已重写 PlaybackInfo 中的 STRM 主机地址", zap.String("item", itemID), zap.String("host", req.Host))
			}
			if rewritten, changed := doc.marshal(body); changed {
				body = rewritten
				resp.Header.Del("Content-Encoding")
				resp.Header.Del("Content-Length")
				resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			}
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
	prev, loaded := r.embyPathCache.Swap("emby:"+itemID, source115)
	r.rememberEmbySource(itemID, source115)
	if r.store != nil && (!loaded || prev != source115) {
		go r.store.SetEmbyPath(itemID, source115)
	}
}

func (r *Redir302) prewarmEmbyRedirectURL(itemID string, source115 string, selected *driverEntry, clientIP, embyUserID, userAgent string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		r.runPrewarmEmbyRedirectURL(ctx, itemID, source115, selected, clientIP, embyUserID, userAgent)
	}()
}

func (r *Redir302) runPrewarmEmbyRedirectURL(ctx context.Context, itemID string, source115 string, selected *driverEntry, clientIP, embyUserID, userAgent string) {
	if storageName, storagePath, ok := embyStorageFromCacheValue(source115); ok {
		directURL, _, trace, storageType, resolvedName := r.resolveStoragePlaybackStream(ctx, storageName, storagePath, clientIP, embyUserID, userAgent, false)
		if trace == "storage_missing" || trace == "storage_resolve_failed" {
			if r.logger != nil {
				r.logger.Warn("预热自定义网盘播放直链失败",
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
			r.logger.Info("已预热自定义网盘播放直链",
				zap.String("item_id", itemID),
				zap.String("storage", storageName),
				zap.String("path", storagePath),
				zap.String("trace", trace),
				zap.Bool("direct_url", directURL != ""),
				zap.String("driver_type", storageType))
		}
		return
	}

	userKey := r.userKeyForEmbyUser(embyUserID)
	var (
		usedEntry                                 *driverEntry
		targetURL, trace, driverType, accountName string
	)
	if pickCode, ok := embyPickCodeFromCacheValue(source115); ok {
		usedEntry, targetURL, _, trace, _, driverType, accountName = r.redirectBy115PickCode(ctx, pickCode, selected, clientIP, userKey, userAgent)
	} else {
		usedEntry, targetURL, _, trace, _, driverType, accountName = r.redirectBy115Path(ctx, source115, selected, clientIP, userKey, userAgent)
	}
	if targetURL == "" {
		r.logger.Warn("预热 Emby 115 直链失败", zap.String("item_id", itemID), zap.String("source", source115), zap.String("trace", trace))
		return
	}
	driverName := firstNonEmptyString(entryName(usedEntry), entryName(selected), accountName)
	r.logPlaybackEvent("Emby prepare", source115, clientIP, driverName, driverType, accountName)
	r.logger.Info("已预热 Emby 115 直链", zap.String("item_id", itemID), zap.String("source", source115), zap.String("trace", trace), zap.String("driver_type", driverType))
}

func (r *Redir302) resolvePlaybackInfoDirectURL(ctx context.Context, source115 string, selected *driverEntry, clientIP, embyUserID, userAgent string, forceRefresh bool) (string, string, string) {
	if storageName, storagePath, ok := embyStorageFromCacheValue(source115); ok {
		directURL, fileName, trace, _, _ := r.resolveStoragePlaybackStream(ctx, storageName, storagePath, clientIP, embyUserID, userAgent, forceRefresh)
		return directURL, fileName, trace
	}
	sourceKey := playbackSourceKey(source115)
	userKey := r.userKeyForEmbyUser(embyUserID)
	var (
		usedEntry                  *driverEntry
		targetURL, trace, fileName string
		accountName                string
	)
	if pickCode, ok := embyPickCodeFromCacheValue(source115); ok {
		usedEntry, targetURL, _, trace, fileName, _, accountName = r.redirectBy115PickCode(ctx, pickCode, selected, clientIP, userKey, userAgent, forceRefresh)
	} else {
		usedEntry, targetURL, _, trace, fileName, _, accountName = r.redirectBy115Path(ctx, source115, selected, clientIP, userKey, userAgent, forceRefresh)
	}
	if targetURL == "" {
		return "", "", trace
	}
	dlEntry := usedEntry
	if dlEntry == nil {
		dlEntry = selected
	}
	leaseAccount := firstNonEmptyString(accountName, entryName(dlEntry))
	if dlEntry != nil && shouldThrottlePlaybackRedirect(r, dlEntry, trace, sourceKey, clientIP, userAgent) {
		if dlEntry.downloadLimiter != nil {
			if err := dlEntry.downloadLimiter.Wait(ctx); err != nil {
				return "", "", err.Error()
			}
		}
	}
	if leaseAccount != "" {
		r.markPlaybackLease(leaseAccount, sourceKey, clientIP, userAgent)
	}
	return targetURL, fileName, trace
}

func (r *Redir302) expiredUserIDForSource(req *http.Request, source string) string {
	userID := embyUserIDFromRequest(req)
	if userID == "" {
		clientIP := r.requestClientIP(req)
		if cachedUserID, ok := loadTimedString(&r.sourceUserCache, clientIP+"|"+source); ok {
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
	account, err := r.store.EmbyUserAccounts.GetByEmbyUserID(r.store.DB, userID)
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			if r.logger != nil {
				r.logger.Warn("查询 Emby 用户到期时间失败，跳过写入到期缓存",
					zap.String("user_id", userID),
					zap.Error(err))
			}
			return false
		}
	} else if account != nil {
		expired = database.EmbyUserAccountExpired(*account, now)
	}
	r.userExpiryCache.Store(userID, &userExpiryCacheEntry{expired: expired, expiresAt: now.Add(embyUserExpiryCacheTTL)})
	r.maybeCleanUserExpiryCache(now)
	return expired
}

func (r *Redir302) resolveExpiredNoticeURL(req *http.Request, selected *driverEntry) (string, string, string) {
	if selected != nil || r.poolResolver != nil {
		remotePath := strings.Trim(filepath.Clean(filepath.Join(expiredNoticeDir, expiredNoticeFileName)), "/")
		_, targetURL, _, trace, fileName, _, _ := r.redirectBy115Path(req.Context(), remotePath, selected, r.requestClientIP(req), "", normalizeUserAgent(req.UserAgent()))
		if targetURL != "" {
			if fileName == "" {
				fileName = expiredNoticeFileName
			}
			return targetURL, fileName, "expired_notice:" + trace
		}
	}
	scheme := r.requestScheme(req)
	return scheme + "://" + req.Host + expiredNoticePath, expiredNoticeFileName, "expired_notice:local"
}

func extractPlaybackInfo115Path(body []byte, standardHost string) string {
	source := extractPlaybackInfo115Source(body, standardHost)
	if path, ok := embyPathFromCacheValue(source); ok {
		return path
	}
	return ""
}

func extractPlaybackInfo115Source(body []byte, standardHost string) string {
	return extractPlaybackInfo115SourceForMediaSource(body, standardHost, "")
}

var playbackInfoURLKeys = [3]string{"Path", "DirectStreamUrl", "TranscodingUrl"}

type playbackInfoDoc struct {
	rawTop     map[string]json.RawMessage
	rawSources []map[string]json.RawMessage
	fallback   any
	changed    bool
}

func parsePlaybackInfoDoc(body []byte) (*playbackInfoDoc, bool) {
	if len(body) == 0 {
		return nil, false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err == nil && top != nil {
		if rawMS, ok := top["MediaSources"]; ok && len(rawMS) > 0 {
			var sources []map[string]json.RawMessage
			if err := json.Unmarshal(rawMS, &sources); err == nil && sources != nil {
				return &playbackInfoDoc{
					rawTop:     top,
					rawSources: sources,
				}, true
			}
		}
	}
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, false
	}
	return &playbackInfoDoc{fallback: payload}, true
}

func rawJSONString(m map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := m[key]
	if !ok || len(raw) < 2 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func marshalRawJSONString(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return json.RawMessage(b)
}

func (d *playbackInfoDoc) extract115Source(standardHost, mediaSourceID string) string {
	mediaSourceID = strings.TrimSpace(mediaSourceID)
	if d.rawSources != nil {
		for _, ms := range d.rawSources {
			if mediaSourceID != "" {
				id, _ := rawJSONString(ms, "Id")
				if !strings.EqualFold(strings.TrimSpace(id), mediaSourceID) {
					continue
				}
			}
			for _, key := range playbackInfoURLKeys {
				if s, ok := rawJSONString(ms, key); ok {
					if src := extract115SourceFromString(s, standardHost); src != "" {
						return src
					}
				}
			}
			if mediaSourceID != "" {
				return ""
			}
		}
		return ""
	}
	if mediaSourceID != "" {
		if m, ok := d.fallback.(map[string]any); ok {
			if sources, ok := m["MediaSources"].([]any); ok {
				for _, item := range sources {
					if ms, ok := item.(map[string]any); ok {
						if id, _ := ms["Id"].(string); strings.EqualFold(strings.TrimSpace(id), mediaSourceID) {
							return find115SourceInPlaybackInfo(ms, standardHost)
						}
					}
				}
			}
		}
		return ""
	}
	if m, ok := d.fallback.(map[string]any); ok {
		if sources, ok := m["MediaSources"].([]any); ok {
			for _, item := range sources {
				if src := find115SourceInPlaybackInfo(item, standardHost); src != "" {
					return src
				}
			}
		}
	}
	return find115SourceInPlaybackInfo(d.fallback, standardHost)
}

func (d *playbackInfoDoc) recordSourceTitlesAndMediaSources(r *Redir302, itemID, standardHost string) {
	if r == nil || d.rawSources == nil {
		return
	}
	for _, ms := range d.rawSources {
		msID, _ := rawJSONString(ms, "Id")
		msNameRaw, _ := rawJSONString(ms, "Name")
		msName := cleanEmbyMediaSourceName(msNameRaw)
		for _, key := range playbackInfoURLKeys {
			s, ok := rawJSONString(ms, key)
			if !ok {
				continue
			}
			if src := extract115SourceFromString(s, standardHost); src != "" {
				if msName != "" {
					r.storeSourceTitle(src, msName, false)
				}
				if itemID != "" && strings.TrimSpace(msID) != "" {
					r.rememberEmbySourceForMediaSource(itemID, msID, src)
				}
				break
			}
		}
	}
}

func (d *playbackInfoDoc) rewriteSTRMURLsToDirectURL(standardHost, matchSource, directURL string) bool {
	if directURL == "" {
		return false
	}
	if d.rawSources != nil {
		var encoded json.RawMessage
		changed := false
		for _, ms := range d.rawSources {
			for _, key := range playbackInfoURLKeys {
				s, ok := rawJSONString(ms, key)
				if !ok {
					continue
				}
				if extracted := extract115SourceFromString(s, standardHost); extracted != "" && (matchSource == "" || extracted == matchSource) {
					if encoded == nil {
						encoded = marshalRawJSONString(directURL)
					}
					ms[key] = encoded
					changed = true
				}
			}
		}
		if changed {
			d.changed = true
		}
		return changed
	}
	changed := rewriteSTRMURLValuesToDirectURL(d.fallback, standardHost, matchSource, directURL)
	if changed {
		d.changed = true
	}
	return changed
}

func (d *playbackInfoDoc) rewriteNonStandardSTRMToEmby(standardHost string) bool {
	if d.rawSources != nil {
		changed := false
		for _, ms := range d.rawSources {
			pathVal, ok := rawJSONString(ms, "Path")
			if !ok || !isNonStandardSTRMPlaybackPath(pathVal, standardHost) {
				continue
			}
			fallback := ""
			for _, key := range [2]string{"DirectStreamUrl", "TranscodingUrl"} {
				if v, ok := rawJSONString(ms, key); ok && isEmbyPlaybackURL(v) {
					fallback = v
					break
				}
			}
			if fallback != "" {
				ms["Path"] = marshalRawJSONString(fallback)
				changed = true
			}
		}
		if changed {
			d.changed = true
		}
		return changed
	}
	changed := rewriteNonStandardPlaybackInfoValues(d.fallback, standardHost)
	if changed {
		d.changed = true
	}
	return changed
}

func (d *playbackInfoDoc) rewriteSTRMURLsWithScheme(r *Redir302, req *http.Request, standardHost string, sign func(string) string) bool {
	scheme := r.requestScheme(req)
	if d.rawSources != nil {
		changed := false
		for _, ms := range d.rawSources {
			for _, key := range playbackInfoURLKeys {
				s, ok := rawJSONString(ms, key)
				if !ok {
					continue
				}
				if rewritten, ok := rewriteSTRMURLHostWithScheme(s, req, scheme, standardHost); ok {
					if sign != nil {
						rewritten = sign(rewritten)
					}
					ms[key] = marshalRawJSONString(rewritten)
					changed = true
				} else if sign != nil && extract115SourceFromString(s, standardHost) != "" {
					signed := sign(s)
					if signed != s {
						ms[key] = marshalRawJSONString(signed)
						changed = true
					}
				}
			}
		}
		if changed {
			d.changed = true
		}
		return changed
	}
	changed := rewriteSTRMURLValuesWithScheme(d.fallback, req, scheme, standardHost, sign)
	if changed {
		d.changed = true
	}
	return changed
}

func (d *playbackInfoDoc) marshal(orig []byte) ([]byte, bool) {
	if !d.changed {
		return orig, false
	}
	if d.rawSources != nil {
		msRaw, err := json.Marshal(d.rawSources)
		if err != nil {
			return orig, false
		}
		d.rawTop["MediaSources"] = json.RawMessage(msRaw)
		out, err := json.Marshal(d.rawTop)
		if err != nil {
			return orig, false
		}
		return out, true
	}
	out, err := json.Marshal(d.fallback)
	if err != nil {
		return orig, false
	}
	return out, true
}

func extractPlaybackInfo115SourceForMediaSource(body []byte, standardHost, mediaSourceID string) string {
	doc, ok := parsePlaybackInfoDoc(body)
	if !ok {
		return ""
	}
	return doc.extract115Source(standardHost, mediaSourceID)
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
	if pickCode := strings.TrimSpace(u.Query().Get("pickcode")); pickCode != "" {
		return embyPickCodeCacheValue(pickCode)
	}
	if path := u.Query().Get("path"); path != "" {
		return path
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

func (r *Redir302) rewritePlaybackInfoSTRMURLsWithScheme(body []byte, req *http.Request, standardHost string) ([]byte, bool) {
	doc, ok := parsePlaybackInfoDoc(body)
	if !ok {
		return body, false
	}
	if !doc.rewriteSTRMURLsWithScheme(r, req, standardHost, nil) {
		return body, false
	}
	return doc.marshal(body)
}

func (r *Redir302) rewriteAndSignPlaybackInfoSTRMURLs(body []byte, req *http.Request, standardHost, userID string) ([]byte, bool) {
	doc, ok := parsePlaybackInfoDoc(body)
	if !ok {
		return body, false
	}
	signer := func(u string) string {
		return r.signSTRMURL(u, userID)
	}
	if !doc.rewriteSTRMURLsWithScheme(r, req, standardHost, signer) {
		return body, false
	}
	return doc.marshal(body)
}

func rewritePlaybackInfoSTRMURLsToDirectURL(body []byte, standardHost string, directURL string) ([]byte, bool) {
	return rewritePlaybackInfoMatchingSTRMURLsToDirectURL(body, standardHost, "", directURL)
}

func rewritePlaybackInfoMatchingSTRMURLsToDirectURL(body []byte, standardHost, matchSource, directURL string) ([]byte, bool) {
	if directURL == "" {
		return body, false
	}
	doc, ok := parsePlaybackInfoDoc(body)
	if !ok {
		return body, false
	}
	if !doc.rewriteSTRMURLsToDirectURL(standardHost, matchSource, directURL) {
		return body, false
	}
	return doc.marshal(body)
}

func rewriteNonStandardPlaybackInfoSTRMToEmby(body []byte, standardHost string) ([]byte, bool) {
	doc, ok := parsePlaybackInfoDoc(body)
	if !ok {
		return body, false
	}
	if !doc.rewriteNonStandardSTRMToEmby(standardHost) {
		return body, false
	}
	return doc.marshal(body)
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

func rewriteSTRMURLValuesToDirectURL(v any, standardHost, matchSource, directURL string) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		for key, val := range x {
			if s, ok := val.(string); ok && (key == "Path" || key == "DirectStreamUrl" || key == "TranscodingUrl") {
				if extracted := extract115SourceFromString(s, standardHost); extracted != "" && (matchSource == "" || extracted == matchSource) {
					x[key] = directURL
					changed = true
				}
				continue
			}
			if rewriteSTRMURLValuesToDirectURL(val, standardHost, matchSource, directURL) {
				changed = true
			}
		}
	case []any:
		for _, item := range x {
			if rewriteSTRMURLValuesToDirectURL(item, standardHost, matchSource, directURL) {
				changed = true
			}
		}
	}
	return changed
}

func rewriteSTRMURLValuesWithScheme(v any, req *http.Request, scheme, standardHost string, sign func(string) string) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		for key, val := range x {
			if s, ok := val.(string); ok && (key == "Path" || key == "DirectStreamUrl" || key == "TranscodingUrl") {
				if rewritten, ok := rewriteSTRMURLHostWithScheme(s, req, scheme, standardHost); ok {
					if sign != nil {
						rewritten = sign(rewritten)
					}
					x[key] = rewritten
					changed = true
				} else if sign != nil && extract115SourceFromString(s, standardHost) != "" {
					signed := sign(s)
					if signed != s {
						x[key] = signed
						changed = true
					}
				}
				continue
			}
			if rewriteSTRMURLValuesWithScheme(val, req, scheme, standardHost, sign) {
				changed = true
			}
		}
	case []any:
		for _, item := range x {
			if rewriteSTRMURLValuesWithScheme(item, req, scheme, standardHost, sign) {
				changed = true
			}
		}
	}
	return changed
}

func rewriteSTRMURLHostWithScheme(rawURL string, req *http.Request, scheme, standardHost string) (string, bool) {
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
	if scheme == "" {
		scheme = "http"
		if req.TLS != nil {
			scheme = "https"
		}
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
			debugLogf("[hexgate·302] %s 命中 Emby 路径数据库缓存 item=%s -> %s\n", time.Now().Format("15:04:05"), itemID, dbPath)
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
	debugLogf("[hexgate·302] %s Emby 媒体解析 item=%s -> %s\n", time.Now().Format("15:04:05"), itemID, source115)
	return source115
}

func (r *Redir302) fetchEmbyItem115Source(ctx context.Context, itemID, mediaSourceID string, requireRequestedSource bool) string {
	embyURL := r.getEmbyURL()
	embyAPIKey := r.getEmbyAPIKey()
	embyUserID := r.getEmbyUserID()
	if embyUserID == "" && embyURL != "" && embyAPIKey != "" {
		r.fetchEmbyAdminUserID()
		embyUserID = r.getEmbyUserID()
	}
	if embyUserID == "" {
		debugLogf("[hexgate·302] %s Emby 用户 ID 为空，无法查询媒体 %s\n", time.Now().Format("15:04:05"), itemID)
		return ""
	}

	queryURL := fmt.Sprintf("%s/emby/Users/%s/Items/%s?Fields=MediaSources&api_key=%s",
		embyURL, embyUserID, itemID, embyAPIKey)
	req, err := http.NewRequestWithContext(ctx, "GET", queryURL, nil)
	if err != nil {
		debugLogf("[hexgate·302] %s 构造 Emby API 请求失败：%v\n", time.Now().Format("15:04:05"), err)
		return ""
	}
	req.Header.Set("X-Emby-Token", embyAPIKey)

	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		debugLogf("[hexgate·302] %s 查询 Emby API 失败：%v\n", time.Now().Format("15:04:05"), err)
		return ""
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		debugLogf("[hexgate·302] %s 读取 Emby API 响应失败：%v\n", time.Now().Format("15:04:05"), err)
		return ""
	}
	debugLogf("[hexgate·302] %s Emby API 响应 status=%d preview=%s\n",
		time.Now().Format("15:04:05"), resp.StatusCode, string(body[:min(len(body), 100)]))

	if resp.StatusCode != 200 {
		debugLogf("[hexgate·302] %s Emby API 返回非 200 状态码：%d\n", time.Now().Format("15:04:05"), resp.StatusCode)
		return ""
	}

	var item struct {
		Name              string `json:"Name"`
		Type              string `json:"Type"`
		SeriesName        string `json:"SeriesName"`
		ParentIndexNumber int    `json:"ParentIndexNumber"`
		IndexNumber       int    `json:"IndexNumber"`
		ProductionYear    int    `json:"ProductionYear"`
		MediaSources      []struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
			Path string `json:"Path"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(body, &item); err != nil {
		debugLogf("[hexgate·302] %s 解析 Emby API 响应失败：%v\n", time.Now().Format("15:04:05"), err)
		return ""
	}

	if len(item.MediaSources) == 0 {
		debugLogf("[hexgate·302] %s Emby 媒体 %s 无可用 MediaSources\n", time.Now().Format("15:04:05"), itemID)
		return ""
	}

	itemDisplayName := formatEmbyItemDisplayName(item.Name, item.SeriesName, item.ParentIndexNumber, item.IndexNumber, item.ProductionYear)
	stdHost := r.getStandardSTRMHost()
	for _, candidate := range item.MediaSources {
		if src := extract115SourceFromString(candidate.Path, stdHost); src != "" {
			if strings.TrimSpace(candidate.ID) != "" {
				r.rememberEmbySourceForMediaSource(itemID, candidate.ID, src)
			}
			if itemDisplayName != "" {
				r.storeSourceTitle(src, itemDisplayName, true)
			} else if msName := cleanEmbyMediaSourceName(candidate.Name); msName != "" {
				r.storeSourceTitle(src, msName, false)
			}
		}
	}

	if requireRequestedSource && strings.TrimSpace(mediaSourceID) == "" && len(item.MediaSources) > 1 {
		debugLogf("[hexgate·302] %s Emby 媒体 %s 存在多个 MediaSources 且请求未指定 MediaSourceId\n", time.Now().Format("15:04:05"), itemID)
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
			debugLogf("[hexgate·302] %s Emby 媒体 %s 未找到请求的 MediaSource %s\n", time.Now().Format("15:04:05"), itemID, mediaSourceID)
			return ""
		}
	}

	msURL := mediaSource.Path
	source115 := extract115SourceFromString(msURL, stdHost)
	if source115 == "" {
		debugLogf("[hexgate·302] %s Emby 媒体 %s 的 MediaSource 不含 path 或 pickcode 参数：%s\n", time.Now().Format("15:04:05"), itemID, msURL)
		return ""
	}
	return source115
}

func formatEmbyItemDisplayName(name, seriesName string, season, episode, year int) string {
	name = strings.TrimSpace(name)
	seriesName = strings.TrimSpace(seriesName)
	if seriesName != "" {
		code := ""
		switch {
		case season > 0 && episode > 0:
			code = fmt.Sprintf("S%02dE%02d", season, episode)
		case episode > 0:
			code = fmt.Sprintf("E%02d", episode)
		case season > 0:
			code = fmt.Sprintf("S%02d", season)
		}
		if code != "" {
			if name != "" && !strings.EqualFold(name, seriesName) && !strings.Contains(strings.ToLower(name), strings.ToLower(code)) {
				return fmt.Sprintf("%s %s · %s", seriesName, code, name)
			}
			return fmt.Sprintf("%s %s", seriesName, code)
		}
		if name != "" && !strings.EqualFold(name, seriesName) {
			return fmt.Sprintf("%s · %s", seriesName, name)
		}
		return seriesName
	}
	if name == "" {
		return ""
	}
	if year > 0 && !strings.Contains(name, strconv.Itoa(year)) {
		return fmt.Sprintf("%s (%d)", name, year)
	}
	return name
}

func cleanEmbyMediaSourceName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "pickcode:") {
		return ""
	}
	return name
}

func (r *Redir302) recordPlaybackInfoSourceTitles(body []byte, standardHost string) {
	if r == nil || len(body) == 0 {
		return
	}
	var payload struct {
		MediaSources []struct {
			Name            string `json:"Name"`
			Path            string `json:"Path"`
			DirectStreamURL string `json:"DirectStreamUrl"`
			TranscodingURL  string `json:"TranscodingUrl"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return
	}
	for _, ms := range payload.MediaSources {
		msName := cleanEmbyMediaSourceName(ms.Name)
		if msName == "" {
			continue
		}
		for _, candidate := range []string{ms.Path, ms.DirectStreamURL, ms.TranscodingURL} {
			if src := extract115SourceFromString(candidate, standardHost); src != "" {
				r.storeSourceTitle(src, msName, false)
				break
			}
		}
	}
}

func (r *Redir302) getMediaSourceId(path string) string {
	return "115:" + path
}
