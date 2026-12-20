package hexpool

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

var gatewayReturnedStatusRe = regexp.MustCompile(`(?i)returned\s+(\d{3})\b`)

// IsQuotaExhaustedRateLimit reports whether a HexPool failure represents an
// hourly or daily assist quota exhaustion (where retrying after a few seconds
// cannot succeed), as opposed to transient QPS or concurrency throttling.
func IsQuotaExhaustedRateLimit(errorCode, errorMsg string) bool {
	code := strings.ToUpper(strings.TrimSpace(errorCode))
	lower := strings.ToLower(strings.TrimSpace(errorMsg))
	if code != "" && code != hexpoolproto.ErrCodeRateLimited {
		return false
	}
	return strings.Contains(lower, "hourly") ||
		strings.Contains(lower, "daily") ||
		strings.Contains(errorMsg, "本小时分享额度已用完") ||
		strings.Contains(errorMsg, "今日分享额度已用完")
}

// SanitizeGatewayHTTPMessage turns noisy HTML error pages (e.g. reverse proxy 502/504 pages)
// or verbose gateway HTTP error bodies into concise, human-readable Chinese messages.
func SanitizeGatewayHTTPMessage(statusCode int, raw string) string {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)

	isHTML := strings.Contains(lower, "<!doctype html") ||
		strings.Contains(lower, "<html") ||
		strings.Contains(lower, "<body") ||
		strings.Contains(lower, "<title>") ||
		strings.Contains(lower, "<h1>")

	if isHTML || trimmed == "" {
		return formatGatewayStatusMessage(statusCode)
	}

	// Collapse whitespace/newlines and guard against excessively long raw error dumps.
	singleLine := strings.Join(strings.Fields(trimmed), " ")
	if len([]rune(singleLine)) > 160 {
		return formatGatewayStatusMessage(statusCode)
	}

	switch statusCode {
	case 401, 403, 404, 429, 500, 502, 503, 504:
		// Prefer concise Chinese for common reverse-proxy/gateway status texts.
		if isGenericHTTPStatusText(lower) {
			return formatGatewayStatusMessage(statusCode)
		}
	}
	return singleLine
}

func isGenericHTTPStatusText(lower string) bool {
	for _, pat := range []string{
		"gateway timeout",
		"bad gateway",
		"service unavailable",
		"internal server error",
		"too many requests",
		"unauthorized",
		"forbidden",
		"not found",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

func formatGatewayStatusMessage(statusCode int) string {
	switch statusCode {
	case 401:
		return "HexPool 节点认证失败，请检查节点凭证（HTTP 401）"
	case 403:
		return "无权访问 HexPool 网关，请检查节点审批状态（HTTP 403）"
	case 404:
		return "HexPool 网关接口不存在，请检查网关地址配置（HTTP 404）"
	case 429:
		return "HexPool 网关请求过于频繁，稍后会自动重试（HTTP 429）"
	case 500:
		return "HexPool 网关服务内部异常，稍后会自动重试（HTTP 500）"
	case 502:
		return "HexPool 网关上游无响应，请检查网关或反向代理（HTTP 502）"
	case 503:
		return "HexPool 网关服务暂不可用，稍后会自动重试（HTTP 503）"
	case 504:
		return "HexPool 网关响应超时，稍后会自动重试（HTTP 504）"
	default:
		if statusCode > 0 {
			return fmt.Sprintf("HexPool 网关返回异常（HTTP %d）", statusCode)
		}
		return "HexPool 网关请求异常，稍后会自动重试"
	}
}

// FormatUserError converts protocol-level HexPool error codes and raw technical error
// strings into concise, human-friendly Chinese explanations suitable for UI display.
func FormatUserError(errorCode, errorMsg string) string {
	code := strings.ToUpper(strings.TrimSpace(errorCode))
	msg := strings.TrimSpace(errorMsg)
	lower := strings.ToLower(msg)

	switch code {
	case hexpoolproto.ErrCodeRateLimited:
		switch {
		case strings.Contains(lower, "hourly"):
			return "对方协助节点本小时分享额度已用完，稍后配额恢复会自动重试"
		case strings.Contains(lower, "daily"):
			return "对方协助节点今日分享额度已用完，需等待次日重置或其他节点补充"
		case strings.Contains(lower, "qps"):
			return "对方协助节点请求较频繁，稍后会自动重试"
		case strings.Contains(lower, "concurrency"):
			return "对方协助节点当前并发已满，稍后会自动重试"
		default:
			return "对方协助节点暂时限流，稍后会自动重试"
		}
	case hexpoolproto.ErrCodeNoOnlineHolder:
		return "当前没有在线的共享节点持有该文件，稍后会自动重试"
	case hexpoolproto.ErrCodeChallengeTimeout:
		return "对方协助节点响应超时，未能完成秒传校验"
	case hexpoolproto.ErrCodeDeadlineExceeded:
		return "秒传校验请求超时，稍后会自动重试"
	case hexpoolproto.ErrCodeAssistDisabled:
		return "对方节点未开启协助秒传功能"
	case hexpoolproto.ErrCodeNotShared:
		return "对方节点已取消共享该文件"
	case hexpoolproto.ErrCodeHolderFileMissing:
		return "对方节点网盘中该文件已被删除或失效"
	case hexpoolproto.ErrCodeInvalidRange:
		return "文件校验范围异常，无法完成秒传"
	case hexpoolproto.ErrCodeDuplicateRequest:
		return "重复的秒传校验请求，已自动忽略"
	}

	if msg == "" {
		if code != "" {
			return fmt.Sprintf("HexPool 秒传失败（%s）", code)
		}
		return "HexPool 秒传失败，稍后会自动重试"
	}

	// Detect reverse-proxy HTML or raw "gateway ... returned XXX" messages.
	if m := gatewayReturnedStatusRe.FindStringSubmatch(msg); len(m) == 2 {
		if statusCode, err := strconv.Atoi(m[1]); err == nil {
			return formatGatewayStatusMessage(statusCode)
		}
	}
	if strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<html") {
		switch {
		case strings.Contains(lower, "504"):
			return formatGatewayStatusMessage(504)
		case strings.Contains(lower, "502"):
			return formatGatewayStatusMessage(502)
		case strings.Contains(lower, "503"):
			return formatGatewayStatusMessage(503)
		case strings.Contains(lower, "500"):
			return formatGatewayStatusMessage(500)
		default:
			return "HexPool 网关返回异常页面，请检查网关或反向代理状态"
		}
	}

	// Detect common protocol/limiter English reasons even when errorCode is omitted.
	switch {
	case strings.Contains(lower, "hourly assist quota"):
		return "对方协助节点本小时分享额度已用完，稍后配额恢复会自动重试"
	case strings.Contains(lower, "daily assist quota"):
		return "对方协助节点今日分享额度已用完，需等待次日重置或其他节点补充"
	case strings.Contains(lower, "assist qps limit"):
		return "对方协助节点请求较频繁，稍后会自动重试"
	case strings.Contains(lower, "concurrency limit reached"):
		return "对方协助节点当前并发已满，稍后会自动重试"
	case strings.Contains(lower, "node assist is disabled"):
		return "对方节点未开启协助秒传功能"
	case strings.Contains(lower, "file is not in local shared allowlist"):
		return "对方节点已取消共享该文件"
	case strings.Contains(lower, "source file no longer exists"):
		return "对方节点网盘中该文件已被删除或失效"
	case strings.Contains(lower, "driver provider unavailable"):
		return "接收网盘驱动暂不可用"
	case strings.Contains(lower, "file_name and file_size are required"):
		return "文件信息不完整，无法发起秒传"
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host"):
		return "无法连接到 HexPool 网关，请检查网络或网关服务状态"
	case strings.Contains(lower, "context deadline exceeded") || strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "client.timeout"):
		return "连接 HexPool 网关超时，稍后会自动重试"
	case strings.Contains(lower, "invalid encrypted response"):
		return "115 网盘秒传接口响应异常，稍后会自动重试"
	case strings.HasPrefix(lower, "rapid upload sha1:"):
		rest := strings.TrimSpace(msg[len("rapid upload sha1:"):])
		if rest != "" {
			return "网盘秒传失败：" + rest
		}
		return "网盘秒传失败，稍后会自动重试"
	}

	return msg
}

// FormatAssistLogError formats local source-node assist failure logs from the
// perspective of the assisting node itself (while keeping protocol responses intact).
func FormatAssistLogError(errorCode, errorMsg string) string {
	code := strings.ToUpper(strings.TrimSpace(errorCode))
	msg := strings.TrimSpace(errorMsg)
	if code == "" && msg == "" {
		return ""
	}
	lower := strings.ToLower(msg)

	switch code {
	case hexpoolproto.ErrCodeRateLimited:
		switch {
		case strings.Contains(lower, "hourly"):
			return "本机本小时协助额度已用完"
		case strings.Contains(lower, "daily"):
			return "本机今日协助额度已用完"
		case strings.Contains(lower, "qps"):
			return "本机协助频率触发保护限流"
		case strings.Contains(lower, "concurrency"):
			return "本机协助并发数已达上限"
		default:
			return "本机协助触发限流保护"
		}
	case hexpoolproto.ErrCodeNotShared:
		return "该文件不在本机共享白名单中"
	case hexpoolproto.ErrCodeHolderFileMissing:
		return "本机网盘中该源文件已不存在，已自动下架"
	case hexpoolproto.ErrCodeInvalidRange:
		return "请求的校验范围无效"
	case hexpoolproto.ErrCodeAssistDisabled:
		return "本机未开启协助秒传功能"
	}
	if strings.Contains(lower, "driver provider unavailable") {
		return "本机网盘驱动暂不可用"
	}
	return FormatUserError(code, msg)
}

