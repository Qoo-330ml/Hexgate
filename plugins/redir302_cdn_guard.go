package plugins

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// cdnOutboundQPS / cdnOutboundBurst 是反代 CDN 时的出向整流参数。
	//
	// 实测：同一个出口 IP 在 ~100ms 内并发 6 个 Range 请求，会有 3 个被 115 CDN
	// 以 403「115 pmt」拒绝；改成 250ms 间隔连发则全部 206。反代模式下所有流量都从
	// Hexgate 的出口 IP 出去，必须先在上游整流，否则客户端一 seek 就会互相挤爆。
	cdnOutboundQPS   = 3
	cdnOutboundBurst = 3
	// cdnPerURLConcurrency 是单条 CDN 链接允许的并发上游连接数上限。
	cdnPerURLConcurrency = 3
	// cdnGuardMaxSlots 是并发槽 map 的条目上限，超过后清理空闲槽，避免长时间运行内存膨胀。
	cdnGuardMaxSlots = 4096
	// cdnFailureBodyPeek 是判定 403 原因时读取的响应体上限。
	cdnFailureBodyPeek = 4 << 10
	// cdnTransientRetryDelay 是命中「115 pmt」瞬时限流后的重试间隔。
	cdnTransientRetryDelay = 300 * time.Millisecond
)

// cdnFailureKind 是 CDN 403 的归因，决定「重试同一链接」还是「重新取链」。
type cdnFailureKind int

const (
	// cdnFailureNone 不是可自愈的失败。
	cdnFailureNone cdnFailureKind = iota
	// cdnFailureTransient 是「115 pmt」这类按源 IP 的瞬时限流：短退避后重试同一链接即可。
	cdnFailureTransient
	// cdnFailureStaleLink 是签名失效/链接过期：必须重新取链，重试同一链接没有意义。
	cdnFailureStaleLink
)

// classifyCDNFailure 按状态码与响应体判定失败类型。
// 115 CDN 的 403 body 形如：
//
//	{"message":"invalid signature","status":403,...}
//	{"message":"request expired","status":403,...}
//	{"message":"115 pmt 4-2","status":403,...}
func classifyCDNFailure(status int, body []byte) cdnFailureKind {
	if status != 403 {
		return cdnFailureNone
	}
	lower := strings.ToLower(string(body))
	switch {
	case strings.Contains(lower, "pmt"):
		return cdnFailureTransient
	case strings.Contains(lower, "invalid signature"), strings.Contains(lower, "request expired"):
		return cdnFailureStaleLink
	default:
		return cdnFailureNone
	}
}

// cdnOutboundGuard 给 CDN 反代加两道闸：全局出向速率 + 单链接并发槽。
//
// 两条限制都来自实测得到的 115 侧行为，不是自造的保守值：
// 单 IP 突发超过 3 个就近并发就会被判「115 pmt」403，而顺序/错峰请求不受影响。
type cdnOutboundGuard struct {
	limiter *rate.Limiter
	perURL  int

	mu    sync.Mutex
	slots map[string]chan struct{}
}

func newCDNOutboundGuard(qps rate.Limit, burst, perURL int) *cdnOutboundGuard {
	if perURL <= 0 {
		perURL = 1
	}
	return &cdnOutboundGuard{
		limiter: rate.NewLimiter(qps, burst),
		perURL:  perURL,
		slots:   make(map[string]chan struct{}),
	}
}

// slotFor 返回（必要时创建）某个链接的并发槽 channel。
func (g *cdnOutboundGuard) slotFor(key string) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	ch, ok := g.slots[key]
	if !ok {
		if len(g.slots) >= cdnGuardMaxSlots {
			g.evictIdleLocked()
		}
		ch = make(chan struct{}, g.perURL)
		g.slots[key] = ch
	}
	return ch
}

// evictIdleLocked 清理没有在途请求的槽，缓解 key 基数过大（按 CDN URL 计）。
func (g *cdnOutboundGuard) evictIdleLocked() {
	for key, ch := range g.slots {
		if len(ch) == 0 {
			delete(g.slots, key)
		}
	}
}

// acquire 获取出向许可：先过全局令牌桶，再占用该链接的并发槽。
// 返回的 release 必须被调用（通常 defer）。
func (g *cdnOutboundGuard) acquire(ctx context.Context, key string) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	if g.limiter != nil {
		if err := g.limiter.Wait(ctx); err != nil {
			return nil, err
		}
	}
	ch := g.slotFor(key)
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// cdnRefreshFunc 用于「链接失效」时重新取链：返回新的 CDN 链接、下载头，以及是否成功。
type cdnRefreshFunc func(context.Context) (string, http.Header, bool)

// cdnRetryDecision 是一次失败后的处置结论。
type cdnRetryDecision struct {
	retry   bool
	refresh bool
	delay   time.Duration
}

// decideCDNRetry 决定一次 403 之后是否重试：只有首轮（attempt==0）且尚未刷新过才处理。
func decideCDNRetry(kind cdnFailureKind, attempt int, hasRefresh bool, refreshed bool) cdnRetryDecision {
	if attempt != 0 {
		return cdnRetryDecision{}
	}
	switch kind {
	case cdnFailureTransient:
		return cdnRetryDecision{retry: true, delay: cdnTransientRetryDelay}
	case cdnFailureStaleLink:
		if hasRefresh && !refreshed {
			return cdnRetryDecision{retry: true, refresh: true}
		}
	}
	return cdnRetryDecision{}
}

// sleepCtx 是可被 ctx 取消的等待。
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

const defaultReadSlotIdleTTL = 45 * time.Second

func isCredentialHeader(name string) bool {
	folded := strings.ToLower(strings.TrimSpace(name))
	switch folded {
	case "cookie", "authorization", "proxy-authorization", "x-api-key", "x-emby-token", "x-emby-authorization":
		return true
	}
	return strings.Contains(folded, "token")
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(strings.TrimSuffix(a.Hostname(), "."), strings.TrimSuffix(b.Hostname(), ".")) &&
		effectiveURLPort(a) == effectiveURLPort(b)
}

func effectiveURLPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// stripCrossOriginCredentials 阻止 HTTP 重定向把凭据头（Cookie / Token / Authorization）
// 跨源泄露给第三方域名（借鉴 MovieClaw credential_redirects.py）。
func stripCrossOriginCredentials(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return http.ErrUseLastResponse
	}
	if req == nil || len(via) == 0 {
		return nil
	}
	prev := via[len(via)-1]
	if prev != nil && sameOriginURL(prev.URL, req.URL) {
		return nil
	}
	for k := range req.Header {
		if isCredentialHeader(k) {
			req.Header.Del(k)
		}
	}
	return nil
}

// deviceReadSlotGuard 按「账号 + 播放路（设备+文件）」计数并发读取名额（45s 无请求自动释放）。
// 同一个播放器的并发 Range 请求共享一个名额，避免多线程播放器把名额瞬间占满。
type deviceReadSlotGuard struct {
	mu       sync.Mutex
	maxSlots int
	idleTTL  time.Duration
	now      func() time.Time
	slots    map[string]map[string]time.Time
}

func newDeviceReadSlotGuard(maxSlots int, idleTTL time.Duration) *deviceReadSlotGuard {
	if idleTTL <= 0 {
		idleTTL = defaultReadSlotIdleTTL
	}
	return &deviceReadSlotGuard{
		maxSlots: maxSlots,
		idleTTL:  idleTTL,
		now:      time.Now,
		slots:    make(map[string]map[string]time.Time),
	}
}

func (g *deviceReadSlotGuard) SetMaxSlots(maxSlots int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.maxSlots = maxSlots
	g.mu.Unlock()
}

func (g *deviceReadSlotGuard) Acquire(account, streamKey string) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.maxSlots <= 0 {
		return true
	}
	account = strings.TrimSpace(account)
	if account == "" {
		account = "_default"
	}
	streamKey = strings.TrimSpace(streamKey)
	if streamKey == "" {
		return true
	}
	now := g.now()
	acctSlots := g.slots[account]
	if acctSlots == nil {
		acctSlots = make(map[string]time.Time)
		g.slots[account] = acctSlots
	}
	for key, expiresAt := range acctSlots {
		if !now.Before(expiresAt) {
			delete(acctSlots, key)
		}
	}
	if _, active := acctSlots[streamKey]; active {
		acctSlots[streamKey] = now.Add(g.idleTTL)
		return true
	}
	if len(acctSlots) >= g.maxSlots {
		return false
	}
	acctSlots[streamKey] = now.Add(g.idleTTL)
	return true
}
