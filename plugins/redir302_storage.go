package plugins

import (
	"context"
	"net/http"
	neturl "net/url"
	"strings"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const embyStorageCachePrefix = "storage:"

func embyStorageCacheValue(storageName, storagePath string) string {
	name := strings.TrimSpace(storageName)
	path := strings.TrimSpace(storagePath)
	if name == "" || path == "" {
		return ""
	}
	return embyStorageCachePrefix + neturl.QueryEscape(name) + "\x00" + path
}

func embyStorageFromCacheValue(value string) (storageName, storagePath string, ok bool) {
	rest, matched := strings.CutPrefix(value, embyStorageCachePrefix)
	if !matched {
		return "", "", false
	}
	encodedName, path, found := strings.Cut(rest, "\x00")
	if !found || encodedName == "" || path == "" {
		return "", "", false
	}
	name, err := neturl.QueryUnescape(encodedName)
	if err != nil || strings.TrimSpace(name) == "" {
		return "", "", false
	}
	return name, path, true
}

func (r *Redir302) findStorageEntry(name string) *driverEntry {
	return r.findStorageEntryForUser(name, "")
}

func (r *Redir302) findStorageEntryForUser(name, embyUserID string) *driverEntry {
	if r == nil {
		return nil
	}
	entries := r.snapshotStorageEntries()
	target := strings.TrimSpace(name)
	userID := strings.TrimSpace(embyUserID)

	if target != "" {
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			if strings.EqualFold(entry.name, target) || strings.EqualFold(entry.configName, target) {
				return entry
			}
		}
		return nil
	}

	if userID != "" {
		for _, entry := range entries {
			if entry == nil {
				continue
			}
			for _, boundID := range entry.boundEmbyUsers {
				if strings.EqualFold(boundID, userID) {
					return entry
				}
			}
		}
	}

	var best *driverEntry
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if best == nil || entry.priority > best.priority {
			best = entry
		}
	}
	return best
}

func hasNonUAStreamHeaders(hdr http.Header) bool {
	for k := range hdr {
		if !strings.EqualFold(k, "User-Agent") {
			return true
		}
	}
	return false
}

func (r *Redir302) resolveStoragePlaybackStream(ctx context.Context, storageName, filePath, clientIP, embyUserID, userAgent string, forceRefresh bool) (directURL, fileName, trace, storageType, resolvedName string) {
	entry := r.findStorageEntryForUser(storageName, embyUserID)
	if entry == nil || entry.vfsDriver == nil {
		return "", "", "storage_missing", "", ""
	}
	// Rate limiting and concurrency are enforced uniformly inside entry.vfsDriver's HostPolicy;
	// do not double-limit with entry.downloadLimiter here.
	res, err := entry.vfsDriver.ResolveStreamWithContext(ctx, vfsplugin.StreamRequest{
		Ref:          filePath,
		ClientIP:     clientIP,
		UserAgent:    userAgent,
		UserKey:      r.userKeyForEmbyUser(embyUserID),
		ForceRefresh: forceRefresh,
	})
	storageType = string(entry.vfsDriver.Kind())
	if err != nil || res == nil || strings.TrimSpace(res.URL) == "" {
		return "", "", "storage_resolve_failed", storageType, entry.name
	}
	sourceKey := playbackSourceKey(storageName + ":" + filePath)
	r.markPlaybackLease(entry.name, sourceKey, clientIP, userAgent)
	if res.Mode == vfsplugin.StreamModeRedirect && !hasNonUAStreamHeaders(res.Header) {
		return res.URL, res.FileName, storageType, storageType, entry.name
	}
	return "", res.FileName, "storage_proxy", storageType, entry.name
}

func (r *Redir302) serveStorageStream(w http.ResponseWriter, req *http.Request, next caddyhttp.Handler, storageName, filePath, clientIP, embyUserID, userAgent string) error {
	if strings.TrimSpace(embyUserID) == "" {
		embyUserID = embyUserIDFromRequest(req)
	}
	if strings.TrimSpace(embyUserID) == "" {
		if cachedUserID, ok := loadTimedString(&r.sourceUserCache, clientIP+"|"+embyStorageCacheValue(storageName, filePath)); ok {
			embyUserID = cachedUserID
		}
	}
	entry := r.findStorageEntryForUser(storageName, embyUserID)
	if entry == nil || entry.vfsDriver == nil {
		if r.logger != nil {
			r.logger.Warn("storage entry not found", zap.String("storage", storageName), zap.String("path", filePath))
		}
		http.Error(w, "未找到对应的存储实例", http.StatusNotFound)
		return nil
	}

	sourceKey := playbackSourceKey(storageName + ":" + filePath)
	forceRefresh := !r.hasPlaybackLeaseForSource(sourceKey, clientIP, userAgent) && r.shouldForceRefreshPlayback(clientIP, sourceKey, userAgent, req.Method, req.Header.Get("Range"))
	res, err := entry.vfsDriver.ResolveStreamWithContext(req.Context(), vfsplugin.StreamRequest{
		Ref:          filePath,
		ClientIP:     clientIP,
		UserAgent:    userAgent,
		UserKey:      r.userKeyForEmbyUser(embyUserID),
		ForceRefresh: forceRefresh,
	})
	if err != nil || res == nil || strings.TrimSpace(res.URL) == "" {
		if r.logger != nil {
			r.logger.Warn("resolve storage stream failed",
				zap.String("storage", storageName),
				zap.String("path", filePath),
				zap.Error(err))
		}
		http.Error(w, "解析存储播放直链失败", http.StatusBadGateway)
		return nil
	}

	if !r.acquireReadSlot(entry.name, sourceKey, clientIP, userAgent) {
		http.Error(w, "网盘并发播放路数已达上限，请稍后再试", http.StatusServiceUnavailable)
		return nil
	}
	r.markPlaybackLease(entry.name, sourceKey, clientIP, userAgent)

	storageType := string(entry.vfsDriver.Kind())
	r.logPlaybackEvent("STRM", "存储="+storageName+" 路径="+filePath, clientIP, entry.name, storageType, entry.name)

	if res.Mode == vfsplugin.StreamModeProxy {
		client := r.relayHTTPClient()
		if customClient := entry.vfsDriver.CDNClient(); customClient != nil {
			cloned := *customClient
			cloned.CheckRedirect = stripCrossOriginCredentials
			client = &cloned
		}
		r.proxyCDNWithClient(w, req, res.URL, client, res.Header, res.FileName)
		return nil
	}

	r.redirectCDN(w, req, res.URL, res.FileName, res.Header)
	return nil
}
