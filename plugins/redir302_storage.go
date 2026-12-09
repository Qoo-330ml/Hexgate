package plugins

import (
	"context"
	"net/http"
	neturl "net/url"
	"strings"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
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
	if r == nil {
		return nil
	}
	target := strings.TrimSpace(name)
	for _, entry := range r.storageEntries {
		if entry == nil {
			continue
		}
		if target == "" || strings.EqualFold(entry.name, target) || strings.EqualFold(entry.configName, target) {
			return entry
		}
	}
	return nil
}

func hasNonUAStreamHeaders(hdr http.Header) bool {
	for k := range hdr {
		if !strings.EqualFold(k, "User-Agent") {
			return true
		}
	}
	return false
}

func (r *Redir302) resolveStoragePlaybackStream(ctx context.Context, storageName, filePath, clientIP, userAgent string) (directURL, fileName, trace, storageType, resolvedName string) {
	entry := r.findStorageEntry(storageName)
	if entry == nil || entry.dualDriver == nil {
		return "", "", "storage_missing", "", ""
	}
	res, err := entry.dualDriver.ResolveStream(ctx, filePath, userAgent)
	storageType = string(entry.dualDriver.Kind())
	if err != nil || res == nil || strings.TrimSpace(res.URL) == "" {
		return "", "", "storage_resolve_failed", storageType, entry.name
	}
	sourceKey := playbackSourceKey(storageName + ":" + filePath)
	r.markPlaybackLease(entry.name, sourceKey, clientIP, userAgent)
	if res.Mode == vfs.StreamModeRedirect && !hasNonUAStreamHeaders(res.Header) {
		return res.URL, res.FileName, storageType, storageType, entry.name
	}
	return "", res.FileName, "storage_proxy", storageType, entry.name
}

func (r *Redir302) serveStorageStream(w http.ResponseWriter, req *http.Request, next caddyhttp.Handler, storageName, filePath, clientIP, userAgent string) error {
	entry := r.findStorageEntry(storageName)
	if entry == nil || entry.dualDriver == nil {
		if r.logger != nil {
			r.logger.Warn("storage entry not found", zap.String("storage", storageName), zap.String("path", filePath))
		}
		return r.proxyEmbyOrNext(w, req, next)
	}

	res, err := entry.dualDriver.ResolveStream(req.Context(), filePath, userAgent)
	if err != nil || res == nil || strings.TrimSpace(res.URL) == "" {
		if r.logger != nil {
			r.logger.Warn("resolve storage stream failed",
				zap.String("storage", storageName),
				zap.String("path", filePath),
				zap.Error(err))
		}
		return r.proxyEmbyOrNext(w, req, next)
	}

	sourceKey := playbackSourceKey(storageName + ":" + filePath)
	if !r.acquireReadSlot(entry.name, sourceKey, clientIP, userAgent) {
		http.Error(w, "网盘并发播放路数已达上限，请稍后再试", http.StatusServiceUnavailable)
		return nil
	}
	r.markPlaybackLease(entry.name, sourceKey, clientIP, userAgent)

	storageType := string(entry.dualDriver.Kind())
	r.logPlaybackEvent("STRM", "存储="+storageName+" 路径="+filePath, clientIP, entry.name, storageType, entry.name)

	if res.Mode == vfs.StreamModeProxy {
		client := r.relayHTTPClient()
		if customClient := entry.dualDriver.CDNClient(); customClient != nil {
			cloned := *customClient
			if cloned.CheckRedirect == nil {
				cloned.CheckRedirect = stripCrossOriginCredentials
			}
			client = &cloned
		}
		r.proxyCDNWithClient(w, req, res.URL, client, res.Header, res.FileName)
		return nil
	}

	r.redirectCDN(w, req, res.URL, res.FileName, res.Header)
	return nil
}
