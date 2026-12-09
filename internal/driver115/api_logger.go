package driver115

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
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

func (l *apiEventLogger) restyBeforeRequest(c *resty.Client, req *resty.Request) error {
	c.SetHeader("X-Api-Log-Start", time.Now().Format(time.RFC3339Nano))
	return nil
}

func (l *apiEventLogger) restyAfterResponse(c *resty.Client, resp *resty.Response) error {
	startStr := resp.Request.Header.Get("X-Api-Log-Start")
	var duration int64
	if startStr != "" {
		if start, err := time.Parse(time.RFC3339Nano, startStr); err == nil {
			duration = time.Since(start).Milliseconds()
		}
	}

	url := resp.Request.URL
	method := resp.Request.Method
	statusCode := resp.StatusCode()
	isSuccess := statusCode >= 200 && statusCode < 400

	eventType, category := urlToEventType(url)

	var errMsg string
	if !isSuccess {
		body := string(resp.Body())
		if len(body) > 500 {
			body = body[:500]
		}
		errMsg = body
		if statusCode == http.StatusMethodNotAllowed || statusCode == http.StatusTooManyRequests {
			cooldown := RecordAccountRateLimited(l.accountName)
			if cooldown > 0 {
				if s := database.GetStore(); s != nil {
					s.LogSystem("warn", "115", fmt.Sprintf("账号 %s 触发 HTTP %d 限流，后台请求进入 %s 冷却期（不影响播放）", l.accountName, statusCode, cooldown))
				}
			}
		}
		if shouldDisableCookieResponse(statusCode, body) {
			notifyCookieFailure(l.accountName, fmt.Sprintf("HTTP %d %s", statusCode, shortBlockReason(body)))
		}
	}

	var respSize int64
	if resp.RawResponse != nil && resp.RawResponse.ContentLength > 0 {
		respSize = resp.RawResponse.ContentLength
	}

	database.LogApiEvent(
		eventType,
		category,
		method,
		truncateURL(url),
		l.driverType,
		l.accountName,
		statusCode,
		duration,
		isSuccess,
		errMsg,
		"",
		map[string]any{
			"resp_size": respSize,
		},
	)

	if s := database.GetStore(); s != nil && s.IsDebug115Mode() {
		level := "info"
		if !isSuccess {
			level = "warn"
		}
		sysMsg := apiSystemLogMessage(method, eventType, url, statusCode, duration, errMsg, l.accountName)
		s.LogSystem(level, "115", sysMsg)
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

func apiSystemLogMessage(method, eventType, rawURL string, statusCode int, duration int64, errMsg, accountName string) string {
	parts := []string{
		fmt.Sprintf("status=%d", statusCode),
		"api=" + eventType,
		"method=" + method,
		fmt.Sprintf("duration=%dms", duration),
	}
	if accountName != "" {
		parts = append(parts, "account="+accountName)
	}
	if shareCode := queryValue(rawURL, "share_code"); shareCode != "" {
		parts = append(parts, "share_code="+shareCode)
	}
	if traceID := extractAliyunTraceID(errMsg); traceID != "" {
		parts = append(parts, "traceid="+traceID)
	}
	return strings.Join(parts, " ")
}

func queryValue(rawURL, key string) string {
	marker := key + "="
	i := strings.Index(rawURL, marker)
	if i < 0 {
		return ""
	}
	value := rawURL[i+len(marker):]
	if j := strings.IndexAny(value, "&#"); j >= 0 {
		value = value[:j]
	}
	return value
}

func extractAliyunTraceID(body string) string {
	marker := `"traceid":"`
	i := strings.Index(body, marker)
	if i < 0 {
		return ""
	}
	traceID := body[i+len(marker):]
	if j := strings.IndexByte(traceID, '"'); j >= 0 {
		return traceID[:j]
	}
	return ""
}

func truncateURL(url string) string {
	if len(url) > 512 {
		return url[:512]
	}
	return url
}

func truncateLogURL(url string) string {
	if len(url) > 200 {
		return url[:200] + "..."
	}
	return url
}

func urlToEventType(rawURL string) (eventType, category string) {
	u := strings.ToLower(rawURL)

	switch {
	case strings.Contains(u, "passportapi.115.com") && strings.Contains(u, "check/sso"):
		return database.EventLoginCheck, database.CategoryAuth
	case strings.Contains(u, "my.115.com") && strings.Contains(u, "ac=status"):
		return database.EventCookieCheck, database.CategoryAuth
	case strings.Contains(u, "my.115.com") && strings.Contains(u, "ac=nav"):
		return database.EventUserInfo, database.CategoryUser
	case strings.Contains(u, "qrcodeapi.115.com") && strings.Contains(u, "token"):
		return database.EventQRCodeStart, database.CategoryAuth
	case strings.Contains(u, "qrcodeapi.115.com") && strings.Contains(u, "status"):
		return database.EventQRCodeStatus, database.CategoryAuth
	case strings.Contains(u, "passportapi.115.com") && strings.Contains(u, "login/qrcode"):
		return database.EventQRCodeLogin, database.CategoryAuth
	case strings.Contains(u, "appversion.115.com"):
		return "app_version", database.CategoryUser
	case strings.Contains(u, "webapi.115.com/files/add") || strings.Contains(u, "web.api.115.com/files/add"):
		return database.EventDirAdd, database.CategoryFile
	case strings.Contains(u, "webapi.115.com/files/getid") || strings.Contains(u, "web.api.115.com/files/getid"):
		return database.EventDirName2CID, database.CategoryFile
	case strings.Contains(u, "webapi.115.com/rb/delete") || strings.Contains(u, "web.api.115.com/rb/delete"):
		return database.EventFileDelete, database.CategoryFileOp
	case strings.Contains(u, "webapi.115.com/files/move") || strings.Contains(u, "web.api.115.com/files/move"):
		return database.EventFileMove, database.CategoryFileOp
	case strings.Contains(u, "webapi.115.com/files/copy") || strings.Contains(u, "web.api.115.com/files/copy"):
		return database.EventFileCopy, database.CategoryFileOp
	case strings.Contains(u, "webapi.115.com/files/batch_rename") || strings.Contains(u, "web.api.115.com/files/batch_rename"):
		return database.EventFileRename, database.CategoryFileOp
	case strings.Contains(u, "webapi.115.com/files/index_info") || strings.Contains(u, "web.api.115.com/files/index_info"):
		return database.EventIndexInfo, database.CategoryUser
	case strings.Contains(u, "webapi.115.com/files/search") || strings.Contains(u, "web.api.115.com/files/search") || strings.Contains(u, "aps.115.com"):
		return database.EventFileSearch, database.CategoryFile
	case strings.Contains(u, "webapi.115.com/category/get") || strings.Contains(u, "web.api.115.com/category/get"):
		return database.EventFileStat, database.CategoryFile
	case strings.Contains(u, "webapi.115.com/files/get_info") || strings.Contains(u, "web.api.115.com/files/get_info"):
		return database.EventFileInfo, database.CategoryFile
	case strings.Contains(u, "webapi.115.com/files/export_dir") || strings.Contains(u, "web.api.115.com/files/export_dir"):
		return database.EventExportDir, database.CategoryExport
	case (strings.Contains(u, "webapi.115.com/files") || strings.Contains(u, "web.api.115.com/files") || strings.Contains(u, "anxia.com")) && !strings.Contains(u, "add") && !strings.Contains(u, "getid") && !strings.Contains(u, "move") && !strings.Contains(u, "copy") && !strings.Contains(u, "rename") && !strings.Contains(u, "search") && !strings.Contains(u, "get_info") && !strings.Contains(u, "export_dir") && !strings.Contains(u, "batch"):
		return database.EventFileList, database.CategoryFile
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "downurl"):
		return database.EventDownloadURL, database.CategoryDownload
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "uploadinfo"):
		return database.EventUploadInfo, database.CategoryUpload
	case strings.Contains(u, "uplb.115.com") && strings.Contains(u, "getuploadinfo"):
		return database.EventUploadEndpoint, database.CategoryUpload
	case strings.Contains(u, "uplb.115.com") && strings.Contains(u, "initupload"):
		return database.EventUploadInit, database.CategoryUpload
	case strings.Contains(u, "uplb.115.com") && strings.Contains(u, "gettoken"):
		return database.EventUploadOSSToken, database.CategoryUpload
	case strings.Contains(u, "lixian.115.com") && strings.Contains(u, "add_task"):
		return database.EventOfflineAdd, database.CategoryOffline
	case strings.Contains(u, "lixian.115.com") && strings.Contains(u, "task_del"):
		return database.EventOfflineDel, database.CategoryOffline
	case strings.Contains(u, "lixian.115.com") && strings.Contains(u, "task_lists"):
		return database.EventOfflineList, database.CategoryOffline
	case strings.Contains(u, "lixian.115.com") && strings.Contains(u, "task_clear"):
		return database.EventOfflineClear, database.CategoryOffline
	case strings.Contains(u, "115cdn.com") && strings.Contains(u, "share/snap"):
		return database.EventShareSnap, database.CategoryShare
	case strings.Contains(u, "115cdn.com") && strings.Contains(u, "share/downurl"):
		return database.EventShareDownload, database.CategoryShare
	case strings.Contains(u, "webapi.115.com/rb/clean") || strings.Contains(u, "web.api.115.com/rb/clean"):
		return database.EventRecycleClean, database.CategoryRecycle
	case strings.Contains(u, "webapi.115.com/rb/revert") || strings.Contains(u, "web.api.115.com/rb/revert"):
		return database.EventRecycleRevert, database.CategoryRecycle
	case (strings.Contains(u, "webapi.115.com/rb") || strings.Contains(u, "web.api.115.com/rb")) && !strings.Contains(u, "delete") && !strings.Contains(u, "clean") && !strings.Contains(u, "revert"):
		return database.EventRecycleList, database.CategoryRecycle
	default:
		return "unknown", "other"
	}
}

func attachRestyMiddleware(client *sdkdriver.Pan115Client, accountName string) {
	logger := newApiEventLogger(database.DriverTypeCookie, accountName)
	client.Client.OnBeforeRequest(logger.restyBeforeRequest)
	client.Client.OnAfterResponse(logger.restyAfterResponse)
}

func logDirectHTTPEvent(eventType, category, method, url string, statusCode int, duration time.Duration, isSuccess bool, errMsg, accountName string) {
	database.LogApiEvent(
		eventType,
		category,
		method,
		truncateURL(url),
		database.DriverTypeCookie,
		accountName,
		statusCode,
		duration.Milliseconds(),
		isSuccess,
		errMsg,
		"",
		nil,
	)

	if s := database.GetStore(); s != nil && s.IsDebug115Mode() {
		level := "info"
		if !isSuccess {
			level = "warn"
		}
		sysMsg := apiSystemLogMessage(method, eventType, url, statusCode, duration.Milliseconds(), errMsg, accountName)
		s.LogSystem(level, "115", sysMsg)
	}
}
