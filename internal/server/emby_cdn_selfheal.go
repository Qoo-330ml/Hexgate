package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

const (
	// cdnSelfHealThrottleTTL 是同一 115 源两次自动失效之间的最小间隔，
	// 避免用户预览/误触发的「早停」把缓存刷成风暴（每次失效都会重新取链）。
	cdnSelfHealThrottleTTL = 5 * time.Minute
	// cdnSelfHealStallTicks 是「基本没播起来」的判定阈值（Emby tick = 100ns，5 秒 = 5e7）。
	cdnSelfHealStallTicks = int64(5 * 10_000_000)
	// cdnSelfHealSTRMReadLimit 是读取 .strm 文件的上限，正常只有一行 URL。
	cdnSelfHealSTRMReadLimit = 8 << 10
	// cdnSelfHealTimeout 是调用 115 缓存失效接口的超时。
	cdnSelfHealTimeout = 3 * time.Second
)

var cdnSelfHealCache sync.Map

var dispatchCDNSelfHealInvalidate = func(source string, port int) {
	go requestCDNCacheInvalidate(source, port)
}

// cdnSelfHealLogf 是 nil 安全的日志出口：单测里 logger 未初始化，不能让自愈路径 panic。
func cdnSelfHealLogf(level string, format string, args ...any) {
	if logger == nil {
		return
	}
	if level == "info" {
		logger.Infof(format, args...)
		return
	}
	logger.Debugf(format, args...)
}

type cdnSelfHealEntry struct {
	expiresAt time.Time
}

// maybeSelfHealCDNCacheOnPlaybackStop 处理「播放刚起就停」的信号：
// 115 直链严格绑 UA 并有 t= 过期时间，播放器拿到 403（invalid signature /
// request expired）时只会表现为「开播失败、进度停在 0」。这类失败在 302 模式下
// Hexgate 看不到 CDN 的响应，只能靠 Emby 的 playback.stop 反推。
//
// 命中条件：playback.stop 且播放进度 < 5 秒（基本没播起来）、能定位到标准 STRM 源。
// 命中后异步要求 Caddy 侧的 redir302 插件清掉该源的直链缓存，下次请求重新取链。
func maybeSelfHealCDNCacheOnPlaybackStop(cfg *gcfg.Config, eventName string, payload map[string]any) {
	if cfg == nil || eventName != "playback.stop" || payload == nil {
		return
	}
	progress, ok := embyPlaybackProgressFromPayload(payload)
	if !ok || progress.positionTicks > cdnSelfHealStallTicks {
		return
	}
	embyPath := firstEventPath(payload)
	if embyPath == "" {
		return
	}
	hexgatePath := embyPathToHexgate(cfg, embyPath)
	if !strings.EqualFold(filepath.Ext(hexgatePath), ".strm") {
		return
	}
	source := cdnsourceFromSTRMFile(hexgatePath, cfg)
	if source == "" {
		return
	}
	if !claimCDNSelfHeal(source) {
		return
	}
	dispatchCDNSelfHealInvalidate(source, cfg.EffectivePlaybackPort())
}

// cdnsourceFromSTRMFile 读取 .strm 内容并解析出 115 源（path= 或 pickcode=）。
func cdnsourceFromSTRMFile(path string, cfg *gcfg.Config) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, cdnSelfHealSTRMReadLimit))
	if err != nil {
		return ""
	}
	content := strings.TrimSpace(string(raw))
	if content == "" || strings.ContainsAny(content, "\r\n") {
		// 只接受单行 STRM，多行内容不是标准 Hexgate 输出。
		return ""
	}
	source := extractServer115SourceFromString(content, standardSTRMHostForConfig(cfg))
	if _, _, isStorage := embyServerStorageFromCacheValue(source); isStorage {
		// WebDAV / OpenList 不走 115 CDN 直链缓存，跳过缓存失效请求。
		return ""
	}
	return source
}

// claimCDNSelfHeal 对同一源做节流，返回 true 表示本次可以执行失效。
func claimCDNSelfHeal(source string) bool {
	now := time.Now()
	if cached, ok := cdnSelfHealCache.Load(source); ok {
		entry, _ := cached.(*cdnSelfHealEntry)
		if entry != nil && now.Before(entry.expiresAt) {
			return false
		}
	}
	cdnSelfHealCache.Store(source, &cdnSelfHealEntry{expiresAt: now.Add(cdnSelfHealThrottleTTL)})
	cdnSelfHealCache.Range(func(k, v any) bool {
		entry, _ := v.(*cdnSelfHealEntry)
		if entry == nil || now.After(entry.expiresAt) {
			cdnSelfHealCache.Delete(k)
		}
		return true
	})
	return true
}

// requestCDNCacheInvalidate 调用 Caddy 侧 redir302 插件的缓存失效接口（与预热使用同一主播放端口）。
// 失败只记日志：自愈是尽力而为，不影响播放主链路。
func requestCDNCacheInvalidate(source string, port int) {
	if port <= 0 {
		port = (&gcfg.Config{}).EffectivePlaybackPort()
	}
	body := map[string]string{}
	if strings.HasPrefix(source, "pickcode:") {
		body["pickcode"] = strings.TrimPrefix(source, "pickcode:")
	} else {
		body["path"] = source
	}
	data, err := json.Marshal(body)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cdnSelfHealTimeout)
	defer cancel()
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/admin/cache/invalidate", port)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: cdnSelfHealTimeout}).Do(req)
	if err != nil {
		cdnSelfHealLogf("debug", "CDN 自愈失效请求失败: %v", err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 300 {
		cdnSelfHealLogf("debug", "CDN 自愈失效返回 HTTP %d", resp.StatusCode)
		return
	}
	cdnSelfHealLogf("info", "播放早停触发 CDN 直链缓存失效: %s", source)
}
