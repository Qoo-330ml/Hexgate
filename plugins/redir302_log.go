package plugins

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func (r *Redir302) logPlaybackEvent(stage, source, clientIP, driverName, channel, accountName string) {
	if r.store == nil {
		return
	}
	if strings.TrimSpace(stage) == "STRM" {
		return
	}
	now := time.Now()
	if !r.shouldLogPlaybackEvent(stage, source, clientIP, now) {
		return
	}
	category := "playback_route"
	action := fmt.Sprintf("播放 (%s)", stage)
	if strings.EqualFold(strings.TrimSpace(stage), "Emby prepare") {
		category = "playback"
		action = "播放预热"
	}
	parts := []string{
		action,
		playbackSourceLabel(source),
		fmt.Sprintf("客户端=%s", clientIP),
		fmt.Sprintf("115账号=%s", playback115AccountName(driverName, accountName)),
	}
	r.store.LogSystem("info", category, strings.Join(parts, " | "))
}

func playback115AccountName(driverName, accountName string) string {
	return firstNonEmptyString(strings.TrimSpace(accountName), strings.TrimSpace(driverName))
}

func (r *Redir302) log115CookieIssue(role, accountName, message string, err error) {
	if r.store == nil {
		return
	}
	accountName = firstNonEmptyString(accountName, "未命名")
	key := strings.Join([]string{"115", role, accountName, message}, "\x00")
	if !r.shouldLogPlaybackEvent(key, accountName, "", time.Now()) {
		return
	}
	detail := message
	if err != nil {
		detail += ": " + err.Error()
	}
	r.store.LogSystem("warn", "115", fmt.Sprintf("%s Cookie [%s] %s", role, accountName, detail))
}

func maskLogValue(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= 8 {
		return value
	}
	return value[:4] + "..." + value[len(value)-4:]
}

func (r *Redir302) shouldLogPlaybackEvent(stage, source, clientIP string, now time.Time) bool {
	key := strings.Join([]string{
		strings.TrimSpace(stage),
		strings.TrimSpace(source),
		strings.TrimSpace(clientIP),
	}, "\x00")
	if key == "\x00\x00" {
		return true
	}
	if lastRaw, ok := r.playbackLogCache.Load(key); ok {
		if last, ok := lastRaw.(time.Time); ok && now.Sub(last) < playbackLogDedupeTTL {
			return false
		}
	}
	r.playbackLogCache.Store(key, now)
	r.playbackLogCache.Range(func(k, v any) bool {
		if last, ok := v.(time.Time); ok && now.Sub(last) > playbackLogDedupeTTL*2 {
			r.playbackLogCache.Delete(k)
		}
		return true
	})
	return true
}

func (r *Redir302) shouldLogInstantTransferStep(ctx context.Context, step, source, sourceAccount string) bool {
	if !instantTransferLogDedupeEnabled(ctx) {
		return true
	}
	now := time.Now()
	key := strings.Join([]string{
		strings.TrimSpace(step),
		strings.TrimSpace(source),
		strings.TrimSpace(sourceAccount),
	}, "\x00")
	if key == "\x00\x00" {
		return true
	}
	if lastRaw, ok := r.instantLogCache.Load(key); ok {
		if last, ok := lastRaw.(time.Time); ok && now.Sub(last) < playbackLogDedupeTTL {
			return false
		}
	}
	r.instantLogCache.Store(key, now)
	r.instantLogCache.Range(func(k, v any) bool {
		if last, ok := v.(time.Time); ok && now.Sub(last) > playbackLogDedupeTTL*2 {
			r.instantLogCache.Delete(k)
		}
		return true
	})
	return true
}

func playbackSourceLabel(source string) string {
	source = strings.TrimSpace(source)
	if strings.HasPrefix(source, "PickCode=") || strings.HasPrefix(source, "路径=") {
		return source
	}
	return "来源=" + source
}
