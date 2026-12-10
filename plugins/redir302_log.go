package plugins

import (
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
	action := playbackStageAction(stage)
	if strings.EqualFold(strings.TrimSpace(stage), "Emby prepare") {
		category = "playback"
		action = "播放预热"
	}
	parts := []string{
		action,
		playbackSourceLabel(source),
		fmt.Sprintf("客户端=%s", clientIP),
		fmt.Sprintf("存储账号=%s", playback115AccountName(driverName, accountName)),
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
	if err != nil {
		r.store.LogSystem("warn", "115", fmt.Sprintf("%s 115 Cookie 异常 | 账号=%s | 问题=%s | 错误=%v", role, accountName, message, err))
		return
	}
	r.store.LogSystem("warn", "115", fmt.Sprintf("%s 115 Cookie 异常 | 账号=%s | 问题=%s", role, accountName, message))
}

func playbackStageAction(stage string) string {
	switch strings.TrimSpace(stage) {
	case "Emby direct":
		return "直链播放 (Emby)"
	case "Emby expired":
		return "到期拦截 (Emby)"
	case "STRM expired":
		return "到期拦截 (STRM)"
	default:
		return fmt.Sprintf("播放 (%s)", stage)
	}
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

func playbackSourceLabel(source string) string {
	source = strings.TrimSpace(source)
	if strings.HasPrefix(source, "PickCode=") || strings.HasPrefix(source, "路径=") {
		return source
	}
	return "来源=" + source
}
