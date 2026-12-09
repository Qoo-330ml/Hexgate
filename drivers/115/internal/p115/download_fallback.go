package p115

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/sdk"
)

const (
	// androidFallbackFailureThreshold 是 Android 取链接口连续可降级失败多少次后打开熔断。
	androidFallbackFailureThreshold = 3
	// androidFallbackCooldown 是熔断打开后直接走 Chrome 接口的时长，到期后只放行一次试探。
	androidFallbackCooldown = 60 * time.Second
)

// errAndroidEmptyDownloadURL 表示 Android 接口请求成功但没有返回可用链接，属于可降级错误。
var errAndroidEmptyDownloadURL = errors.New("android api returned empty download url")

// downloadFetcher 抽象一次取链调用，便于单测注入假实现。
type downloadFetcher func(ctx context.Context, pickCode, ua string) (*sdkdriver.DownloadInfo, error)

// androidAPIHealth 记录按账号（Driver115 实例）维度的 Android 取链接口熔断状态，并发安全。
type androidAPIHealth struct {
	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

// androidAttempt 是一次 Android 取链尝试的熔断状态快照。
// 冷却到期后的半开探测会先临时延长熔断窗口（保证同一时间只有一个探测请求），
// 如果探测被「无结论」的错误打断（取消、限流、风控、账号/文件级失败），
// 需要用快照把窗口回滚，避免平白再关 60s。
type androidAttempt struct {
	// probe 表示本次是半开探测（熔断窗口刚到期）。
	probe bool
	// prevOpenUntil / prevFailures 是探测前的状态。
	prevOpenUntil time.Time
	prevFailures  int
	// probeOpenUntil 是探测时临时写入的窗口，用于回滚前确认状态未被其他请求改写。
	probeOpenUntil time.Time
}

// allowAndroid 判断本次调用是否可以尝试 Android 接口。
// 熔断打开期间返回 false；冷却到期后只放行一次试探，返回的快照用于探测无结论时回滚。
func (h *androidAPIHealth) allowAndroid(now time.Time) (androidAttempt, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.openUntil.IsZero() {
		return androidAttempt{}, true
	}
	if now.Before(h.openUntil) {
		return androidAttempt{}, false
	}
	// 冷却到期：先临时延长窗口，保证同一时间只有一个请求去试探 Android 接口。
	attempt := androidAttempt{
		probe:          true,
		prevOpenUntil:  h.openUntil,
		prevFailures:   h.failures,
		probeOpenUntil: now.Add(androidFallbackCooldown),
	}
	h.openUntil = attempt.probeOpenUntil
	return attempt, true
}

// rollbackProbe 在探测被「无结论」的错误打断时，把临时延长的熔断窗口还原到探测前的状态。
// 只有当前状态仍是我们探测时写入的窗口才会回滚，避免覆盖并发请求刚做出的结论。
func (h *androidAPIHealth) rollbackProbe(attempt androidAttempt) {
	if !attempt.probe {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.openUntil.Equal(attempt.probeOpenUntil) || h.failures != attempt.prevFailures {
		return
	}
	h.openUntil = attempt.prevOpenUntil
}

// recordSuccess 记录一次成功；如果之前处于熔断状态则返回 true 表示已恢复。
func (h *androidAPIHealth) recordSuccess() (recovered bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	recovered = !h.openUntil.IsZero()
	h.failures = 0
	h.openUntil = time.Time{}
	return recovered
}

// recordFailure 记录一次可降级失败，连续失败达到阈值时打开熔断并返回 true。
func (h *androidAPIHealth) recordFailure(now time.Time) (tripped bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failures++
	if h.failures >= androidFallbackFailureThreshold {
		h.openUntil = now.Add(androidFallbackCooldown)
		return true
	}
	return false
}

func (h *androidAPIHealth) circuitOpen(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.openUntil.IsZero() && now.Before(h.openUntil)
}

func (h *androidAPIHealth) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failures = 0
	h.openUntil = time.Time{}
}

// is115SecurityBlockMessage 识别 115 风控类错误文案（与 plugins 中 is115SecurityBlockFailure 保持一致）。
func is115SecurityBlockMessage(msg string) bool {
	return strings.Contains(msg, "访问的URL可能对网站造成安全威胁") ||
		strings.Contains(msg, "访问被阻断") ||
		strings.Contains(msg, "risk blocked")
}

// is115RateLimitMessage 识别 115 限流类错误文案。
func is115RateLimitMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "请求过于频繁") ||
		strings.Contains(msg, "频率限制") ||
		strings.Contains(msg, "限流") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests")
}

// isTimeoutError 判断网络/上下文超时类错误。
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return false
}

// accountFatalDownloadErrors 列出“换另一个接口同样会失败”的错误：账号/cookie 凭据失效，
// 以及文件本身层面的确定失败（pick_code 不存在、目录不可下载、文件过大/已删除、文件不存在）。
// 这些错误降级到 Chrome 只会白白多一次请求，还可能加速风控，因此不降级也不计入熔断。
var accountFatalDownloadErrors = []error{
	// cookie / 凭据失效类（sdk/error.go）。注意 ErrExpiredCookie 不在这里：
	// SDK 对它的分类过宽（响应体含 cookie 或 401/403 都会命中），见 cookieUncertainDownloadErrors。
	sdkdriver.ErrBadCookie,
	sdkdriver.ErrNotLogin,
	sdkdriver.ErrCredentialInvalid,
	sdkdriver.ErrSessionExited,
	sdkdriver.ErrPasswordIncorrect,
	sdkdriver.ErrLoginTwoStepVerify,
	sdkdriver.ErrFailedToLogin,
	sdkdriver.ErrAccountNotBindMobile,
	sdkdriver.ErrRepeatLogin,
	sdkdriver.ErrDoesLoggedOut,
	// 文件层面的确定失败（两个接口共用同一份文件元数据）
	sdkdriver.ErrPickCodeNotExist,
	sdkdriver.ErrPickCodeIsEmpty,
	sdkdriver.ErrDownloadDirectory,
	sdkdriver.ErrDownloadFileNotExistOrHasDeleted,
	sdkdriver.ErrDownloadFileTooBig,
	sdkdriver.ErrNotExist,
}

// cookieUncertainDownloadErrors 是“可能是账号侧问题、但换一个接口仍可能成功”的错误：
// SDK 的 ErrExpiredCookie 判定过宽（响应体含 "cookie"，或 code 401/403/99 都会命中），
// Android 端点单独异常时 Chrome 通常仍可用，因此允许降级到 Chrome，
// 但不计入熔断失败（避免把账号侧问题误判成 Android 接口故障）。
var cookieUncertainDownloadErrors = []error{
	sdkdriver.ErrExpiredCookie,
}

// isCookieUncertainDownloadError 判断错误是否属于“cookie 可能失效、但值得再试 Chrome”的类别。
func isCookieUncertainDownloadError(err error) bool {
	if err == nil {
		return false
	}
	for _, uncertain := range cookieUncertainDownloadErrors {
		if errors.Is(err, uncertain) {
			return true
		}
	}
	return is115CookieUncertainMessage(err.Error())
}

// isAccountFatalDownloadError 判断错误是否属于“Chrome 接口同样致命”的账号/凭据/文件类错误。
func isAccountFatalDownloadError(err error) bool {
	if err == nil {
		return false
	}
	for _, fatal := range accountFatalDownloadErrors {
		if errors.Is(err, fatal) {
			return true
		}
	}
	return is115AccountFatalMessage(err.Error())
}

// is115AccountFatalMessage 识别“换接口同样失败”的账号失效类文案（SDK 未归类到 sentinel 时的兜底）。
func is115AccountFatalMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "凭据失效") ||
		strings.Contains(msg, "未登录") ||
		strings.Contains(lower, "bad cookie") ||
		strings.Contains(lower, "credential invalid") ||
		strings.Contains(lower, "session exited")
}

// is115CookieUncertainMessage 识别 cookie 失效类文案：Android 侧异常时 Chrome 仍可能成功，允许降级。
func is115CookieUncertainMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "登录已失效") ||
		strings.Contains(msg, "cookie 已失效") ||
		strings.Contains(msg, "cookie已失效") ||
		strings.Contains(lower, "not login")
}

// androidFailurePolicy 是 Android 取链接口失败后的处理策略。
type androidFailurePolicy int

const (
	// policyStop 不降级、不计熔断失败：调用方取消、限流/风控、账号或文件级确定失败。
	policyStop androidFailurePolicy = iota
	// policyStopCountFailure 不降级，但计入熔断失败：调用方 ctx 到期或网络超时说明 Android 接口
	// 当前不可用。ctx 已到期时本次调用无法继续（不降级），但必须计数，否则端点挂住时熔断永远不开。
	policyStopCountFailure
	// policyFallback 降级到 Chrome 并计入熔断失败：接口不可用 / 响应无法解析 / url 为空。
	policyFallback
	// policyFallbackNoCount 降级到 Chrome 但不计熔断失败：如 ErrExpiredCookie 这类
	// 既可能是账号问题、又可能只是 Android 端点异常的错误，值得再试 Chrome，但不能当成接口故障。
	policyFallbackNoCount
)

// classifyAndroidFailure 判断 Android 接口失败后的处理策略。
// 只有“接口不可用 / 响应无法解析 / url 为空”才降级；取消、限流、风控、账号失效、
// 文件级确定失败一律不降级（请求翻倍且提高风控风险）。
func classifyAndroidFailure(ctx context.Context, err error) androidFailurePolicy {
	if err == nil {
		return policyStop
	}
	// 调用方 ctx 到期（多半是 Android 端点挂住）说明接口当前不可用：本次不降级，
	// 但必须计入熔断失败，否则端点持续挂住时熔断永远打不开。
	// 只有客户端主动取消（context.Canceled）才既不降级也不计数。
	if ctx != nil {
		switch ctx.Err() {
		case context.Canceled:
			return policyStop
		case context.DeadlineExceeded:
			return policyStopCountFailure
		}
	}
	if errors.Is(err, context.Canceled) {
		return policyStop
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return policyStopCountFailure
	}
	if isAccountFatalDownloadError(err) {
		return policyStop
	}
	if errors.Is(err, sdkdriver.ErrRateLimited) || errors.Is(err, sdkdriver.ErrRiskBlocked) {
		return policyStop
	}
	msg := err.Error()
	if is115SecurityBlockMessage(msg) || is115RateLimitMessage(msg) {
		return policyStop
	}
	if isCookieUncertainDownloadError(err) {
		return policyFallbackNoCount
	}
	if isTimeoutError(err) {
		// 网络超时（非调用方取消）：本次不降级，但累计熔断失败次数，
		// 持续超时时后续请求会自动改走 Chrome，避免一分钟内每条取链都先超时一次。
		return policyStopCountFailure
	}
	return policyFallback
}

// fetchDownloadInfo 是 Android → Chrome 取链降级的唯一实现，GetDownloadURLWithUA 与
// DownloadInfoWithUA 共用，避免重复逻辑与策略漂移。
func (d *Driver115) fetchDownloadInfo(ctx context.Context, pickCode, ua string, android, chrome downloadFetcher) (*sdkdriver.DownloadInfo, error) {
	attempt, allowed := d.androidHealth.allowAndroid(time.Now())
	if android != nil && allowed {
		info, err := android(ctx, pickCode, ua)
		if err == nil && (info == nil || strings.TrimSpace(info.Url.Url) == "") {
			info = nil
			err = errAndroidEmptyDownloadURL
		}
		if err == nil {
			if d.androidHealth.recordSuccess() {
				log.Infof("115 Android 取链接口已恢复, 取消熔断")
			}
			return info, nil
		}
		switch classifyAndroidFailure(ctx, err) {
		case policyStop:
			// 取消 / 限流 / 风控 / 账号或文件级确定失败：不降级、不计熔断，直接返回。
			// 若本次是半开探测，把临时延长的熔断窗口回滚，避免平白再关一轮。
			d.androidHealth.rollbackProbe(attempt)
			return nil, fmt.Errorf("get download info by android api failed: %w", err)
		case policyStopCountFailure:
			// 调用方 ctx 到期或网络超时：本次不降级（避免过载时请求翻倍），但计入熔断失败，
			// 持续超时后由熔断转走 Chrome。
			d.recordAndroidFailure()
			return nil, fmt.Errorf("get download info by android api failed: %w", err)
		case policyFallbackNoCount:
			// cookie 类可疑错误：值得再试 Chrome，但不能当成 Android 接口故障计数。
			log.Warnf("Android download API returned cookie-level error for pick_code=%s: %v, trying Chrome API", pickCode, err)
		default:
			d.recordAndroidFailure()
			log.Warnf("Android download API failed for pick_code=%s: %v, trying Chrome API", pickCode, err)
		}
	}

	if chrome == nil {
		return nil, errors.New("chrome download api unavailable")
	}
	info, err := chrome(ctx, pickCode, ua)
	if err != nil {
		return nil, fmt.Errorf("get download info failed (both Android and Chrome API): %w", err)
	}
	if info == nil || strings.TrimSpace(info.Url.Url) == "" {
		return nil, errors.New("empty download url")
	}
	return info, nil
}

// recordAndroidFailure 累计一次 Android 取链失败，达到阈值时打印一次熔断日志。
func (d *Driver115) recordAndroidFailure() {
	if d.androidHealth.recordFailure(time.Now()) {
		log.Warnf("115 Android 取链接口连续失败 %d 次, %s 内直接使用 Chrome 接口", androidFallbackFailureThreshold, androidFallbackCooldown)
	}
}

// sdkAndroidDownloadFetcher / sdkChromeDownloadFetcher 把 SDK 调用适配成 downloadFetcher。
func sdkAndroidDownloadFetcher(client *sdkdriver.Pan115Client) downloadFetcher {
	return func(ctx context.Context, pickCode, ua string) (*sdkdriver.DownloadInfo, error) {
		return client.DownloadWithUAByAndroidAPIContext(ctx, pickCode, ua)
	}
}

func sdkChromeDownloadFetcher(client *sdkdriver.Pan115Client) downloadFetcher {
	return func(ctx context.Context, pickCode, ua string) (*sdkdriver.DownloadInfo, error) {
		return client.DownloadWithUAContext(ctx, pickCode, ua)
	}
}
