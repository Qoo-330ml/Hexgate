package plugins

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

type queuedPlaybackLog struct {
	store *database.Store
	event *hexlog.Event
}

type queuedPlaybackStat struct {
	store *database.Store
	event database.PlaybackStatEvent
}

// playbackEventLogQueue 将 302 播放事件日志从 HTTP 热路径摘除，避免首帧重定向被 SQLite 写锁阻塞。
var playbackEventLogQueue = make(chan queuedPlaybackLog, 512)

// playbackStatQueue 将 302 播放计数写入从 HTTP 热路径摘除，避免首帧重定向被 SQLite 写锁阻塞。
var playbackStatQueue = make(chan queuedPlaybackStat, 512)

func init() {
	go func() {
		for item := range playbackEventLogQueue {
			if item.store != nil && item.event != nil {
				item.event.Emit(item.store)
			}
		}
	}()
	go func() {
		for item := range playbackStatQueue {
			if item.store != nil {
				_, _ = item.store.RecordPlaybackStat(item.event)
			}
		}
	}()
}

// shouldRecordDirectPlaybackStat 过滤掉 HEAD、预热、bytes=0-0 探测及内部 Go HTTP 探测请求，
// 仅对真实客户端播放请求计数。
func shouldRecordDirectPlaybackStat(req *http.Request) bool {
	if req == nil || req.Method != http.MethodGet {
		return false
	}
	if strings.TrimSpace(req.Header.Get("X-Hexgate-Preheat")) == "1" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(req.Header.Get("Range")), "bytes=0-0") {
		return false
	}
	ua := strings.ToLower(strings.TrimSpace(req.UserAgent()))
	if strings.HasPrefix(ua, "go-http-client") {
		return false
	}
	return true
}

func (r *Redir302) recordPlaybackStatAsync(req *http.Request, userID, itemID, mediaKey, clientIP string) {
	if r == nil || r.store == nil || !shouldRecordDirectPlaybackStat(req) {
		return
	}
	ev := database.PlaybackStatEvent{
		At:       time.Now(),
		Source:   "redir302",
		UserID:   strings.TrimSpace(userID),
		ItemID:   strings.TrimSpace(itemID),
		MediaKey: strings.TrimSpace(mediaKey),
		ClientIP: strings.TrimSpace(clientIP),
	}
	select {
	case playbackStatQueue <- queuedPlaybackStat{store: r.store, event: ev}:
	default:
	}
}

func (r *Redir302) buildPlaybackLogEvent(stage, source, clientIP, driverName, accountName string) *hexlog.Event {
	if r.store == nil {
		return nil
	}
	if strings.TrimSpace(stage) == "STRM" {
		return nil
	}
	now := time.Now()
	if !r.shouldLogPlaybackEvent(stage, source, clientIP, now) {
		return nil
	}
	category := "playback_route"
	action := playbackStageAction(stage)
	account := playback115AccountName(driverName, accountName)
	leaf := hexlog.PathLeaf(source)
	if leaf == "" {
		leaf = strings.TrimSpace(source)
	}
	if strings.EqualFold(strings.TrimSpace(stage), "Emby prepare") {
		category = "playback"
		return hexlog.New("info", category, "playback.preheat").
			Narrative("已预热播放直链「%s」（存储账号：%s）", leaf, firstNonEmptyString(account, "默认")).
			Group("预热",
				hexlog.Mono("路径", source),
				hexlog.F("存储账号", firstNonEmptyString(account, "默认")),
				hexlog.Mono("客户端 IP", clientIP),
			)
	}
	return hexlog.New("info", category, "playback.route").
		Narrative("%s「%s」（经 %s）", action, leaf, firstNonEmptyString(account, "默认")).
		Group("路由",
			hexlog.F("阶段", action),
			hexlog.Mono("来源", playbackSourceLabel(source)),
			hexlog.F("存储账号", firstNonEmptyString(account, "默认")),
			hexlog.Mono("客户端 IP", clientIP),
		)
}

func (r *Redir302) logPlaybackEvent(stage, source, clientIP, driverName, channel, accountName string) {
	ev := r.buildPlaybackLogEvent(stage, source, clientIP, driverName, accountName)
	if ev != nil {
		ev.Emit(r.store)
	}
}

func (r *Redir302) logPlaybackEventAsync(stage, source, clientIP, driverName, channel, accountName string) {
	ev := r.buildPlaybackLogEvent(stage, source, clientIP, driverName, accountName)
	if ev == nil {
		return
	}
	select {
	case playbackEventLogQueue <- queuedPlaybackLog{store: r.store, event: ev}:
	default:
	}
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
	ev := hexlog.New("warn", "115", "115.cookie_issue").
		Narrative("%s 115 账号「%s」出现 Cookie 异常：%s", role, accountName, message).
		Group("账号", hexlog.F("角色", role), hexlog.F("名称", accountName), hexlog.F("异常说明", message))
	if err != nil {
		ev.Error(err)
	}
	ev.Emit(r.store)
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
	r.maybeCleanPlaybackLogCache(now)
	return true
}

func playbackSourceLabel(source string) string {
	source = strings.TrimSpace(source)
	if strings.HasPrefix(source, "PickCode=") || strings.HasPrefix(source, "路径=") {
		return source
	}
	return "来源=" + source
}
