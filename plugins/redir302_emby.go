package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	neturl "net/url"
	"regexp"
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
	for _, key := range []string{"X-Emby-Authorization", "X-MediaBrowser-Authorization"} {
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
		r.logger.Error("fetch emby users request error", zap.Error(err))
		return
	}
	req.Header.Set("X-Emby-Token", embyAPIKey)

	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		r.logger.Error("fetch emby users failed", zap.Error(err))
		return
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxEmbyAPIResponseBytes)
	if err != nil {
		r.logger.Error("fetch emby users response too large", zap.Error(err))
		return
	}

	if resp.StatusCode != 200 {
		r.logger.Error("fetch emby users returned non-200",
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
		r.logger.Error("parse emby users response failed", zap.Error(err))
		return
	}

	for _, u := range users {
		if u.Policy.IsAdministrator {
			r.setEmbyUserID(u.ID)
			r.logger.Info("auto-fetched emby admin user id",
				zap.String("user_id", u.ID),
				zap.String("user_name", u.Name))
			return
		}
	}

	if len(users) > 0 {
		r.setEmbyUserID(users[0].ID)
		r.logger.Info("no admin user found, using first user",
			zap.String("user_id", users[0].ID),
			zap.String("user_name", users[0].Name))
	} else {
		r.logger.Error("no emby users found")
	}
}

func (r *Redir302) proxyEmbyOrNext(w http.ResponseWriter, req *http.Request, next caddyhttp.Handler) error {
	if r.ConfigFile != "" {
		if _, err := r.loadConfigFromFile(false); err != nil {
			r.logger.Error("failed to refresh config file", zap.String("file", r.ConfigFile), zap.Error(err))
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
	clientIP := r.requestClientIP(req)
	proxy := httputil.NewSingleHostReverseProxy(upstreamURL)
	originalDirector := proxy.Director
	proxy.Director = func(proxyReq *http.Request) {
		originalDirector(proxyReq)
		proxyReq.URL.Path = req.URL.Path
		proxyReq.URL.RawPath = req.URL.RawPath
		proxyReq.URL.RawQuery = req.URL.RawQuery
		proxyReq.Host = upstreamURL.Host
		proxyReq.Header.Del("Accept-Encoding")
		proxyReq.Header.Del("Forwarded")
		if clientIP != "" {
			proxyReq.Header.Set("X-Real-Ip", clientIP)
			proxyReq.Header.Set("X-Forwarded-For", clientIP)
		} else {
			proxyReq.Header.Del("X-Real-Ip")
			proxyReq.Header.Del("X-Forwarded-For")
		}
	}
	proxy.Transport = r.embyProxyHTTPTransport()
	var proxyErr error
	proxy.ErrorHandler = func(w http.ResponseWriter, req *http.Request, err error) {
		proxyErr = err
		r.logger.Error("emby proxy request failed", zap.Error(err))
		http.Error(w, "Emby proxy error", http.StatusBadGateway)
	}
	proxy.ServeHTTP(w, req)
	return proxyErr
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
		r.logger.Warn("read playback progress body failed", zap.Error(err))
		http.Error(w, "bad request", http.StatusBadRequest)
		return true
	}
	header := req.Header.Clone()
	header.Del("Forwarded")
	if clientIP := r.requestClientIP(req); clientIP != "" {
		header.Set("X-Real-Ip", clientIP)
		header.Set("X-Forwarded-For", clientIP)
	} else {
		header.Del("X-Real-Ip")
		header.Del("X-Forwarded-For")
	}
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
		r.logger.Warn("async Emby request URL parse failed", zap.String("uri", requestURI), zap.Error(err))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, upstreamURL.String(), bytes.NewReader(body))
	if err != nil {
		r.logger.Warn("async Emby request create failed", zap.Error(err))
		return
	}
	req.Header = header
	req.Header.Del("Accept-Encoding")
	req.Host = upstreamURL.Host
	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		r.logger.Warn("async Emby request failed", zap.String("uri", requestURI), zap.Error(err))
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
