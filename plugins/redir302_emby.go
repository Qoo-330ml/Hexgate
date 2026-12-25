package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	neturl "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
)

var embyVideoRe = regexp.MustCompile(`(?i)^/(?:emby/)?videos/(\d+)/(original(?:\.[^/?]+)?|stream(?:\.[^/?]+)?)`)

var embyMediaSourceVideoRe = regexp.MustCompile(`(?i)^/(?:emby/)?videos/mediasource_(\d+)/(original(?:\.[^/?]+)?|stream(?:\.[^/?]+)?)`)

var embyItemDownloadRe = regexp.MustCompile(`(?i)^/(?:emby/)?Items/(\d+)/Download$`)

var embyItemRe = regexp.MustCompile(`(?i)^/(?:emby/)?Items/(\d+)/PlaybackInfo`)

var embyUserItemDetailRe = regexp.MustCompile(`(?i)^/(?:emby/)?Users/([^/]+)/Items/(\d+)$`)

var embyItemDetailRe = regexp.MustCompile(`(?i)^/(?:emby/)?Items/(\d+)$`)

func embyUserIDFromRequest(req *http.Request) string {
	for _, key := range []string{"UserId", "userId", "userid"} {
		if value := strings.TrimSpace(req.URL.Query().Get(key)); value != "" {
			return value
		}
	}
	for _, key := range []string{"X-Emby-Authorization", "X-MediaBrowser-Authorization", "Authorization"} {
		if value := embyUserIDFromAuthorization(req.Header.Get(key)); value != "" {
			return value
		}
	}
	return ""
}

func embyUserIDFromAuthorization(value string) string {
	value = strings.ReplaceAll(value, `\"`, `"`)
	value = strings.ReplaceAll(value, `\,`, ",")
	for _, part := range strings.Split(value, ",") {
		key, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "UserId") {
			if fields := strings.Fields(strings.TrimSpace(key)); len(fields) > 0 && strings.EqualFold(fields[len(fields)-1], "UserId") {
				return strings.Trim(strings.Trim(strings.TrimSpace(val), `\`), `"`)
			}
			continue
		}
		return strings.Trim(strings.Trim(strings.TrimSpace(val), `\`), `"`)
	}
	return ""
}

func (r *Redir302) fetchEmbyAdminUserID() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	embyURL := r.getEmbyURL()
	embyAPIKey := r.getEmbyAPIKey()
	queryURL := fmt.Sprintf("%s/emby/Users?api_key=%s", embyURL, embyAPIKey)
	req, err := http.NewRequestWithContext(ctx, "GET", queryURL, nil)
	if err != nil {
		r.logger.Error("构造获取 Emby 用户列表请求失败", zap.Error(err))
		return
	}
	req.Header.Set("X-Emby-Token", embyAPIKey)

	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		r.logger.Error("获取 Emby 用户列表失败", zap.Error(err))
		return
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		r.logger.Error("读取 Emby 用户列表响应超出大小上限", zap.Error(err))
		return
	}

	if resp.StatusCode != 200 {
		r.logger.Error("获取 Emby 用户列表返回异常状态码",
			zap.Int("status", resp.StatusCode),
			zap.String("body", string(body[:min(len(body), 200)])))
		return
	}

	var users []struct {
		ID     string `json:"Id"`
		Name   string `json:"Name"`
		Policy struct {
			IsAdministrator bool `json:"IsAdministrator"`
		} `json:"Policy"`
	}
	if err := json.Unmarshal(body, &users); err != nil {
		r.logger.Error("解析 Emby 用户列表响应失败", zap.Error(err))
		return
	}

	for _, u := range users {
		if u.Policy.IsAdministrator {
			r.setEmbyUserID(u.ID)
			r.logger.Info("已自动获取 Emby 管理员用户 ID",
				zap.String("user_id", u.ID),
				zap.String("user_name", u.Name))
			return
		}
	}

	if len(users) > 0 {
		r.setEmbyUserID(users[0].ID)
		r.logger.Info("未找到 Emby 管理员账号，默认使用首个用户",
			zap.String("user_id", users[0].ID),
			zap.String("user_name", users[0].Name))
	} else {
		r.logger.Error("Emby 返回的用户列表为空")
	}
}

func (r *Redir302) proxyEmbyOrNext(w http.ResponseWriter, req *http.Request, next caddyhttp.Handler) error {
	if r.ConfigFile != "" {
		if _, err := r.loadConfigFromFile(false); err != nil {
			r.logger.Error("热刷新 302 配置文件失败", zap.String("file", r.ConfigFile), zap.Error(err))
		}
	}
	if r.getEmbyURL() == "" {
		if r.ConfigFile != "" {
			msg := "redir302 missing emby.url in config_file"
			r.logger.Error(msg, zap.String("file", r.ConfigFile))
			http.Error(w, msg, http.StatusBadGateway)
			return nil
		}
		return next.ServeHTTP(w, req)
	}
	return r.proxyEmby(w, req)
}

func (r *Redir302) proxyEmby(w http.ResponseWriter, req *http.Request) error {
	upstreamURL, err := neturl.Parse(strings.TrimRight(r.getEmbyURL(), "/"))
	if err != nil {
		return err
	}
	// 使用 Rewrite 而非 Director，避免 Go 标准库 httputil.ReverseProxy 在 Director 之后
	// 自动将 req.RemoteAddr 追加到 X-Forwarded-For（否则会输出 "<公网IP>, <前置代理IP>"），
	// 使普通 HTTP 反代、Emby 播放上报与 WebSocket 握手均向下游输出单一可信真实客户端 IP。
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstreamURL)
			pr.Out.URL.Path = pr.In.URL.Path
			pr.Out.URL.RawPath = pr.In.URL.RawPath
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			// 智能决定转发给上游的 Host 头：
			// - WebSocket 握手请求以及非公网 HTTPS 上游（HTTP、IP、localhost、容器名、内网后缀）保留客户端原始 Host，
			//   避免下游校验 Host == Origin 触发 400 origin-mismatch；
			// - 公网 HTTPS 域名上游的普通 HTTP 请求使用 upstreamURL.Host，兼容 Cloudflare / 多站点 Nginx 虚拟主机；
			// - HTTPS 上游的 TLS SNI 始终由 pr.Out.URL.Host（upstreamURL.Host）决定。
			pr.Out.Host = resolveEmbyProxyHost(pr.In, upstreamURL)
			// 透传客户端的 Accept-Encoding（搭配 Transport.DisableCompression=true），
			// 让 Emby 直接返回压缩后的 JSON/静态资源，避免公网带宽 5~10 倍放大；
			// proxyEmby 的 ModifyResponse 仅处理 302/307 Location 重写，不读取响应体。
			r.applyForwardedClientHeaders(pr.Out.Header, pr.In)
		},
		ModifyResponse: func(resp *http.Response) error {
			return r.rewriteUpstreamSTRMRedirect(resp, req)
		},
		Transport: r.embyProxyHTTPTransport(),
	}
	var proxyErr error
	proxy.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
		if errors.Is(err, context.Canceled) || (req != nil && errors.Is(req.Context().Err(), context.Canceled)) {
			path := ""
			if req != nil && req.URL != nil {
				path = req.URL.Path
			}
			r.logger.Debug("客户端取消 Emby 代理请求", zap.String("path", path), zap.Error(err))
			return
		}
		proxyErr = err
		r.logger.Error("转发请求到 Emby 失败", zap.Error(err))
		http.Error(w, "Emby proxy error", http.StatusBadGateway)
	}
	proxy.ServeHTTP(w, req)
	return proxyErr
}

func resolveEmbyProxyHost(req *http.Request, upstreamURL *neturl.URL) string {
	if upstreamURL == nil {
		if req != nil {
			return req.Host
		}
		return ""
	}
	if req == nil || strings.TrimSpace(req.Host) == "" {
		return upstreamURL.Host
	}
	if isWebSocketUpgradeRequest(req) || !isPublicHTTPSUpstream(upstreamURL) {
		return req.Host
	}
	return upstreamURL.Host
}

func isWebSocketUpgradeRequest(req *http.Request) bool {
	if req == nil {
		return false
	}
	return headerContainsToken(req.Header, "Connection", "upgrade") &&
		headerContainsToken(req.Header, "Upgrade", "websocket")
}

func headerContainsToken(h http.Header, key, token string) bool {
	for _, raw := range h.Values(key) {
		for _, part := range strings.Split(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func isPublicHTTPSUpstream(u *neturl.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return false
	}
	if host == "localhost" || !strings.Contains(host, ".") {
		return false
	}
	for _, suffix := range []string{".localhost", ".local", ".lan", ".internal", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	return true
}

func (r *Redir302) embyProxyHTTPTransport() *http.Transport {
	r.proxyTransportMu.Lock()
	defer r.proxyTransportMu.Unlock()
	if r.proxyTransport == nil {
		r.proxyTransport = &http.Transport{
			DisableCompression:  true,
			MaxIdleConns:        128,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
		}
	}
	return r.proxyTransport
}

func isEmbyDanmuRequest(path string) bool {
	path = strings.ToLower(path)
	return strings.HasPrefix(path, "/emby/api/danmu/")
}

func (r *Redir302) respondEmptyDanmu(w http.ResponseWriter, req *http.Request) {
	if strings.HasSuffix(strings.ToLower(req.URL.Path), "/raw") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("[]"))
}

func (r *Redir302) isAsyncPlaybackProgressRequest(req *http.Request) bool {
	return req.Method == http.MethodPost && strings.HasSuffix(strings.ToLower(req.URL.Path), "/sessions/playing/progress")
}

func (r *Redir302) forwardPlaybackProgressAsync(w http.ResponseWriter, req *http.Request) bool {
	if r.getEmbyURL() == "" {
		return false
	}
	if embyTokenFromRequest(req) == "" {
		return false
	}
	if !r.acquireProgressWorker() {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	body, err := readLimitedBody(req.Body, maxProgressBodyBytes)
	if err != nil {
		r.releaseProgressWorker()
		if err == errBodyTooLarge {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return true
		}
		r.logger.Warn("读取播放进度上报请求体失败", zap.Error(err))
		http.Error(w, "bad request", http.StatusBadRequest)
		return true
	}
	header := req.Header.Clone()
	r.applyForwardedClientHeaders(header, req)
	method := req.Method
	requestURI := req.URL.RequestURI()
	go func() {
		defer r.releaseProgressWorker()
		r.forwardEmbyRequest(method, requestURI, header, body)
	}()
	w.WriteHeader(http.StatusNoContent)
	return true
}

func (r *Redir302) forwardEmbyRequest(method, requestURI string, header http.Header, body []byte) {
	upstreamURL, err := neturl.Parse(strings.TrimRight(r.getEmbyURL(), "/") + requestURI)
	if err != nil {
		r.logger.Warn("解析异步 Emby 请求地址失败", zap.String("uri", requestURI), zap.Error(err))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, upstreamURL.String(), bytes.NewReader(body))
	if err != nil {
		r.logger.Warn("构造异步 Emby 请求失败", zap.Error(err))
		return
	}
	req.Header = header
	req.Header.Del("Accept-Encoding")
	req.Host = upstreamURL.Host
	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		r.logger.Warn("发送异步 Emby 请求失败", zap.String("uri", requestURI), zap.Error(err))
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
}

var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"TE":                  true,
	"Trailers":            true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

func isEmbyPlaybackRequest(req *http.Request) bool {
	return strings.EqualFold(req.URL.Query().Get("IsPlayback"), "true")
}

func shouldRefreshUserAccountsSynchronously(req *http.Request) bool {
	if req == nil {
		return true
	}
	if isEmbyPlaybackRequest(req) {
		return false
	}
	if _, ok := matchEmbyVideoRequest(req.URL.Path); ok {
		return false
	}
	return !strings.HasPrefix(strings.ToLower(req.URL.Path), "/emby/sessions/playing")
}

func matchEmbyItemDetailRequest(path string) (string, string, bool) {
	if matches := embyUserItemDetailRe.FindStringSubmatch(path); matches != nil {
		return matches[2], matches[1], true
	}
	if matches := embyItemDetailRe.FindStringSubmatch(path); matches != nil {
		return matches[1], "", true
	}
	return "", "", false
}

func matchEmbyVideoRequest(path string) (string, bool) {
	if matches := embyVideoRe.FindStringSubmatch(path); matches != nil {
		return matches[1], true
	}
	if matches := embyMediaSourceVideoRe.FindStringSubmatch(path); matches != nil {
		return matches[1], true
	}
	if matches := embyItemDownloadRe.FindStringSubmatch(path); matches != nil {
		return matches[1], true
	}
	return "", false
}

func requestedEmbyMediaSourceID(req *http.Request) string {
	if req == nil {
		return ""
	}
	for _, key := range []string{"mediaSourceId", "MediaSourceId"} {
		if value := strings.TrimSpace(req.URL.Query().Get(key)); value != "" {
			return value
		}
	}
	return ""
}

func isHTTPRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func replaceProxyResponseWithText(resp *http.Response, statusCode int, msg string) {
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	resp.StatusCode = statusCode
	resp.Status = fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode))
	resp.Header.Del("Location")
	resp.Header.Del("Content-Encoding")
	resp.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp.Header.Set("Content-Length", strconv.Itoa(len(msg)))
	resp.ContentLength = int64(len(msg))
	resp.Body = io.NopCloser(strings.NewReader(msg))
}

func applyCDNRedirectToProxyResponse(resp *http.Response, cdnURL, fileName string) {
	if fileName != "" {
		resp.Header.Set("Content-Disposition", buildContentDisposition(fileName))
	}
	resp.Header.Set("Cache-Control", "no-store")
	resp.Header.Set("Vary", "User-Agent")
	resp.Header.Set("Location", cdnURL)
}

// rewriteUpstreamSTRMRedirect 拦截上游 Emby/Lux 鉴权通过后返回的 302/307 标准 STRM 重定向
// （例如 Lux 校验 luxpb_ 临时播放票据后在 /Videos/{id}/stream.* 返回 http://192.168.10.50:2083/strm/api/302?...），
// 避免向外网客户端泄露未签名的内网 2083 地址并消除二次编码导致的 403：
//   - 若为可 302 的直链源（115 或 redirect 模式自定义网盘），直接一步改写为最终 CDN 直链；
//   - 否则（如 proxy 模式自定义网盘或瞬时解析失败），改写为当前公网访问域名并附带 HMAC 签名。
func (r *Redir302) rewriteUpstreamSTRMRedirect(resp *http.Response, origReq *http.Request) error {
	if resp == nil || origReq == nil || !isHTTPRedirectStatus(resp.StatusCode) {
		return nil
	}
	rawLoc := strings.TrimSpace(resp.Header.Get("Location"))
	if rawLoc == "" {
		return nil
	}
	locURL, err := neturl.Parse(rawLoc)
	if err != nil || locURL == nil {
		return nil
	}
	if !locURL.IsAbs() && origReq.URL != nil {
		locURL = origReq.URL.ResolveReference(locURL)
	}
	stdHost := r.getStandardSTRMHost()
	if stdHost == "" || locURL.Path != standardSTRMPath || !strings.EqualFold(locURL.Host, stdHost) {
		return nil
	}

	q := locURL.Query()
	storageName := strings.TrimSpace(q.Get("storage"))
	pickCode := strings.TrimSpace(q.Get("pickcode"))
	filePath := strings.TrimSpace(q.Get("path"))
	if pickCode == "" && filePath == "" {
		return nil
	}

	clientIP := r.requestClientIP(origReq)
	userAgent := normalizeUserAgent(origReq.UserAgent())
	itemID, _ := matchEmbyVideoRequest(origReq.URL.Path)
	embyUserID := firstNonEmptyString(
		embyUserIDFromRequest(origReq),
		strings.TrimSpace(origReq.URL.Query().Get("luxPlaybackUserId")),
	)
	selected := r.pickDriverForEmbyUser(clientIP, embyUserID)

	if embyUserID != "" && r.isEmbyUserExpired(embyUserID) {
		if noticeURL, fileName, trace := r.resolveExpiredNoticeURL(origReq, selected); noticeURL != "" {
			r.logPlaybackEventAsync("Emby expired", locURL.RawQuery, clientIP, entryName(selected), trace, "")
			applyCDNRedirectToProxyResponse(resp, noticeURL, fileName)
			return nil
		}
		if r.logger != nil {
			r.logger.Warn("到期提示视频重定向不可用，已拦截上游 STRM 播放重定向",
				zap.String("user_id", embyUserID),
				zap.String("path", origReq.URL.Path))
		}
		replaceProxyResponseWithText(resp, http.StatusForbidden, "账号已到期，禁止播放\n")
		return nil
	}

	if storageName != "" && filePath != "" {
		directURL, fileName, _, storageType, resolvedName := r.resolveStoragePlaybackStream(
			origReq.Context(), storageName, filePath, clientIP, embyUserID, userAgent, false,
		)
		if directURL != "" {
			if resolvedName == "" {
				resolvedName = storageName
			}
			r.logPlaybackEvent("STRM", "存储="+storageName+" 路径="+filePath, clientIP, resolvedName, storageType, resolvedName)
			r.recordPlaybackStatAsync(origReq, embyUserID, itemID, filePath, clientIP)
			applyCDNRedirectToProxyResponse(resp, directURL, fileName)
			if r.logger != nil {
				r.logger.Info("已将上游 STRM 重定向直接解析为自定义网盘直链",
					zap.String("storage", storageName),
					zap.String("path", filePath))
			}
			return nil
		}
	} else if pickCode != "" {
		sourceKey := embyPickCodeCacheValue(pickCode)
		forceRefresh := !r.hasPlaybackLeaseForSource(sourceKey, clientIP, userAgent) &&
			r.shouldForceRefreshPlayback(clientIP, sourceKey, userAgent, origReq.Method, origReq.Header.Get("Range"))
		userKey := r.userKeyForRequestOrSource(origReq, sourceKey)
		if embyUserID != "" {
			userKey = r.userKeyForEmbyUser(embyUserID)
		}
		usedEntry, targetURL, _, trace, fileName, resolvedDriverType, accountName := r.redirectBy115PickCode(
			origReq.Context(), pickCode, selected, clientIP, userKey, userAgent, forceRefresh,
		)
		if targetURL != "" {
			dlEntry := usedEntry
			if dlEntry == nil {
				dlEntry = selected
			}
			leaseAccount := firstNonEmptyString(accountName, entryName(dlEntry))
			if leaseAccount != "" && !r.acquireReadSlot(leaseAccount, sourceKey, clientIP, userAgent) {
				replaceProxyResponseWithText(resp, http.StatusServiceUnavailable, "网盘账号并发播放路数已达上限，请稍后再试\n")
				return nil
			}
			if dlEntry != nil && shouldThrottlePlaybackRedirect(r, dlEntry, trace, sourceKey, clientIP, userAgent) {
				if dlEntry.downloadLimiter != nil {
					if err := dlEntry.downloadLimiter.Wait(origReq.Context()); err != nil {
						return err
					}
				}
			}
			if leaseAccount != "" {
				r.markPlaybackLease(leaseAccount, sourceKey, clientIP, userAgent)
			}
			r.logPlaybackEvent("STRM", "PickCode="+pickCode, clientIP, firstNonEmptyString(entryName(dlEntry), leaseAccount), resolvedDriverType, accountName)
			r.recordPlaybackStatAsync(origReq, embyUserID, itemID, "pickcode:"+pickCode, clientIP)
			applyCDNRedirectToProxyResponse(resp, targetURL, fileName)
			if r.logger != nil {
				r.logger.Info("已将上游 STRM 重定向直接解析为 115 直链",
					zap.String("pick_code", pickCode),
					zap.String("trace", trace))
			}
			return nil
		}
	} else if filePath != "" {
		sourceKey := playbackSourceKey(filePath)
		forceRefresh := !r.hasPlaybackLeaseForSource(sourceKey, clientIP, userAgent) &&
			r.shouldForceRefreshPlayback(clientIP, filePath, userAgent, origReq.Method, origReq.Header.Get("Range"))
		userKey := r.userKeyForRequestOrSource(origReq, filePath)
		if embyUserID != "" {
			userKey = r.userKeyForEmbyUser(embyUserID)
		}
		usedEntry, targetURL, _, trace, fileName, resolvedDriverType, accountName := r.redirectBy115Path(
			origReq.Context(), filePath, selected, clientIP, userKey, userAgent, forceRefresh,
		)
		if targetURL != "" {
			dlEntry := usedEntry
			if dlEntry == nil {
				dlEntry = selected
			}
			leaseAccount := firstNonEmptyString(accountName, entryName(dlEntry))
			if leaseAccount != "" && !r.acquireReadSlot(leaseAccount, sourceKey, clientIP, userAgent) {
				replaceProxyResponseWithText(resp, http.StatusServiceUnavailable, "网盘账号并发播放路数已达上限，请稍后再试\n")
				return nil
			}
			if dlEntry != nil && shouldThrottlePlaybackRedirect(r, dlEntry, trace, sourceKey, clientIP, userAgent) {
				if dlEntry.downloadLimiter != nil {
					if err := dlEntry.downloadLimiter.Wait(origReq.Context()); err != nil {
						return err
					}
				}
			}
			if leaseAccount != "" {
				r.markPlaybackLease(leaseAccount, sourceKey, clientIP, userAgent)
			}
			r.logPlaybackEvent("STRM", "路径="+filePath, clientIP, firstNonEmptyString(entryName(dlEntry), leaseAccount), resolvedDriverType, accountName)
			r.recordPlaybackStatAsync(origReq, embyUserID, itemID, filePath, clientIP)
			applyCDNRedirectToProxyResponse(resp, targetURL, fileName)
			if r.logger != nil {
				r.logger.Info("已将上游 STRM 重定向直接解析为 115 直链",
					zap.String("path", filePath),
					zap.String("trace", trace))
			}
			return nil
		}
	}

	// 回退（如 proxy 模式存储或瞬时解析失败）：改写为当前访问域名并附带 HMAC 签名，避免泄露未签名内网 2083 地址。
	publicLoc := *locURL
	if reqHost := strings.TrimSpace(origReq.Host); reqHost != "" {
		publicLoc.Scheme = r.requestScheme(origReq)
		publicLoc.Host = reqHost
	}
	signedURL := r.signSTRMURL(publicLoc.String(), embyUserID)
	resp.Header.Set("Location", signedURL)
	resp.Header.Set("Cache-Control", "no-store")
	resp.Header.Set("Vary", "User-Agent")
	if r.logger != nil {
		r.logger.Info("已改写并签名上游 STRM 重定向地址",
			zap.String("host", publicLoc.Host),
			zap.String("path", origReq.URL.Path))
	}
	return nil
}
