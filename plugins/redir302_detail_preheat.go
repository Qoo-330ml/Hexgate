package plugins

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"
)

const (
	detailPreheatMissTTL    = 60 * time.Second
	detailPreheatRunTimeout = 25 * time.Second
)

// scheduleDetailPagePreheat schedules a debounced (100ms–30s) background prewarm when a user opens an
// Emby item detail page (`Items/{id}`). Rapid consecutive requests for the same (clientIP, itemID)
// reset the timer, and execution is coalesced via SingleFlight to avoid redundant Emby/115 QPS.
func (r *Redir302) scheduleDetailPagePreheat(itemID, embyUserID string, selected *driverEntry, clientIP, userAgent string) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" || !r.getPlaybackPreheat() || !r.getDetailPreheat() {
		return
	}
	if _, missed := loadTimedString(&r.detailPreheatMissCache, itemID); missed {
		return
	}
	if r.isEmbyUserExpired(embyUserID) {
		return
	}

	delay := r.getDetailPreheatDelay()
	debounceKey := clientIP + "|" + itemID

	r.detailPreheatMu.Lock()
	if r.detailPreheatTimers == nil {
		r.detailPreheatTimers = make(map[string]*time.Timer)
	}
	if prev, ok := r.detailPreheatTimers[debounceKey]; ok && prev != nil {
		prev.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		r.detailPreheatMu.Lock()
		if cur, ok := r.detailPreheatTimers[debounceKey]; ok && cur == timer {
			delete(r.detailPreheatTimers, debounceKey)
		}
		r.detailPreheatMu.Unlock()
		r.executeDetailPagePreheat(itemID, embyUserID, selected, clientIP, userAgent)
	})
	r.detailPreheatTimers[debounceKey] = timer
	r.detailPreheatMu.Unlock()
}

func (r *Redir302) stopAllDetailPreheatTimers() {
	r.detailPreheatMu.Lock()
	for k, t := range r.detailPreheatTimers {
		if t != nil {
			t.Stop()
		}
		delete(r.detailPreheatTimers, k)
	}
	r.detailPreheatMu.Unlock()
}

func (r *Redir302) executeDetailPagePreheat(itemID, embyUserID string, selected *driverEntry, clientIP, userAgent string) {
	if !r.getPlaybackPreheat() || !r.getDetailPreheat() {
		return
	}
	if _, missed := loadTimedString(&r.detailPreheatMissCache, itemID); missed {
		return
	}
	sfKey := itemID + "|" + userAgent + "|" + r.userKeyForEmbyUser(embyUserID)
	_, _, _ = r.detailPreheatGroup.Do(sfKey, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), detailPreheatRunTimeout)
		defer cancel()

		source115 := r.resolveItemSourceForDetailPreheat(ctx, itemID)
		if source115 == "" {
			storeTimedString(&r.detailPreheatMissCache, itemID, "1", detailPreheatMissTTL)
			return nil, nil
		}

		// 若该条目在当前 UA 下的直链缓存已存在且未过期，直接跳过取链，零 QPS 消耗。
		if r.hasWarmDirectCacheForSource(source115, clientIP, r.userKeyForEmbyUser(embyUserID), userAgent) {
			return nil, nil
		}

		if r.logger != nil {
			r.logger.Debug("触发 Emby 详情页防抖预热",
				zap.String("item_id", itemID),
				zap.String("source", source115),
				zap.String("client_ip", clientIP))
		}
		r.runPrewarmEmbyRedirectURL(ctx, itemID, source115, selected, clientIP, embyUserID, userAgent)
		return nil, nil
	})
}

func (r *Redir302) resolveItemSourceForDetailPreheat(ctx context.Context, itemID string) string {
	if src := r.cachedPlaybackInfoSource(itemID); src != "" {
		return src
	}
	if cached, ok := r.embyPathCache.Load("emby:" + itemID); ok {
		if src, _ := cached.(string); strings.TrimSpace(src) != "" {
			return strings.TrimSpace(src)
		}
	}
	if r.getEmbyURL() == "" || r.getEmbyAPIKey() == "" {
		return ""
	}
	src := r.fetchEmbyItem115Source(ctx, itemID, "", false)
	if src != "" {
		r.storeEmbySource(itemID, src)
	}
	return src
}

func (r *Redir302) hasWarmDirectCacheForSource(source115, clientIP, userKey, userAgent string) bool {
	if storageName, storagePath, ok := embyStorageFromCacheValue(source115); ok {
		normPath := normalizeStorageStreamPath(storagePath)
		if normPath == "" {
			return false
		}
		_, hit := r.getDownloadCacheEntry(storageStreamCacheKey(storageName, normPath, userAgent))
		return hit
	}
	normUA := normalizeUserAgent(userAgent)
	if pickCode, ok := embyPickCodeFromCacheValue(source115); ok {
		cacheKey := pickCodeDownloadCacheKey(pickCode, normUA)
		if userKey != "" {
			cacheKey += "|uk=" + userKey
		}
		_, hit := r.getDownloadCacheEntry(cacheKey)
		return hit
	}
	_, hit := r.getDownloadCacheEntry(pathDownloadCacheKey(source115, clientIP, userKey, normUA, r.CoPlayCopy))
	return hit
}
