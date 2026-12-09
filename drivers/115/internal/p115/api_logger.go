package p115

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/sdk"
	"github.com/go-resty/resty/v2"
)

type apiEventLogger struct {
	driverType  string
	accountName string
}

var cookieFailureHandler struct {
	sync.RWMutex
	fn func(accountName, reason string)
}

func SetCookieFailureHandler(fn func(accountName, reason string)) {
	cookieFailureHandler.Lock()
	defer cookieFailureHandler.Unlock()
	cookieFailureHandler.fn = fn
}

func newApiEventLogger(driverType, accountName string) *apiEventLogger {
	return &apiEventLogger{
		driverType:  driverType,
		accountName: accountName,
	}
}

func (l *apiEventLogger) restyBeforeRequest(_ *resty.Client, _ *resty.Request) error {
	// NOTE: Never mutate shared resty.Client headers here; concurrent requests share c.Header
	// without locking and would trigger fatal "concurrent map writes".
	return nil
}

func (l *apiEventLogger) restyAfterResponse(c *resty.Client, resp *resty.Response) error {
	if resp == nil || resp.Request == nil {
		return nil
	}
	statusCode := resp.StatusCode()
	if statusCode < 400 {
		return nil
	}
	body := string(resp.Body())
	if len(body) > 500 {
		body = body[:500]
	}
	if statusCode == http.StatusMethodNotAllowed || statusCode == http.StatusTooManyRequests {
		_ = RecordAccountRateLimited(l.accountName)
	}
	if shouldDisableCookieResponse(statusCode, body) {
		notifyCookieFailure(l.accountName, fmt.Sprintf("HTTP %d %s", statusCode, shortBlockReason(body)))
	}
	return nil
}

func notifyCookieFailure(accountName, reason string) {
	accountName = strings.TrimSpace(accountName)
	if accountName == "" {
		return
	}
	cookieFailureHandler.RLock()
	fn := cookieFailureHandler.fn
	cookieFailureHandler.RUnlock()
	if fn != nil {
		fn(accountName, reason)
	}
}

func shouldDisableCookieResponse(statusCode int, body string) bool {
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		return true
	}
	return statusCode == http.StatusMethodNotAllowed && strings.Contains(body, "errors.aliyun.com")
}

func shortBlockReason(body string) string {
	if strings.Contains(body, "errors.aliyun.com") {
		return "阿里云阻断页"
	}
	return "认证失败"
}

func attachRestyMiddleware(client *sdkdriver.Pan115Client, accountName string) {
	logger := newApiEventLogger("cookie", accountName)
	client.Client.OnBeforeRequest(logger.restyBeforeRequest)
	client.Client.OnAfterResponse(logger.restyAfterResponse)
}

func logDirectHTTPEvent(_, _, _, _ string, _ int, _ time.Duration, _ bool, _, _ string) {}
