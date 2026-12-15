package plugins

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	embyTokenValidCacheTTL   = 60 * time.Second
	embyTokenInvalidCacheTTL = 15 * time.Second
	strmSignatureTTL         = 6 * time.Hour
	maxStickyMapEntries      = 10000
	maxProgressBodyBytes     = 1 << 20
	maxAsyncProgressWorkers  = 64
)

type embyTokenAuthCacheEntry struct {
	valid     bool
	userID    string
	expiresAt time.Time
}

func isDirectLoopbackRequest(req *http.Request) bool {
	if req == nil {
		return false
	}
	if strings.TrimSpace(req.Header.Get("X-Forwarded-For")) != "" || strings.TrimSpace(req.Header.Get("X-Real-Ip")) != "" {
		return false
	}
	ip := parseRemoteIP(req.RemoteAddr)
	return ip != nil && ip.IsLoopback()
}

func parseRemoteIP(remoteAddr string) net.IP {
	raw := strings.TrimSpace(remoteAddr)
	if raw == "" {
		return nil
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	return net.ParseIP(raw)
}

func (r *Redir302) isDirectEmbyServerRequest(req *http.Request) bool {
	if req == nil {
		return false
	}
	if strings.TrimSpace(req.Header.Get("X-Forwarded-For")) != "" || strings.TrimSpace(req.Header.Get("X-Real-Ip")) != "" {
		return false
	}
	remoteIP := parseRemoteIP(req.RemoteAddr)
	if remoteIP == nil {
		return false
	}
	if remoteIP.IsLoopback() {
		return true
	}
	embyURL := r.getEmbyURL()
	if embyURL == "" {
		return false
	}
	u, err := neturl.Parse(embyURL)
	if err != nil || u == nil {
		return false
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return false
	}
	if hostIP := net.ParseIP(host); hostIP != nil {
		return hostIP.Equal(remoteIP)
	}
	if ips, err := net.LookupIP(host); err == nil {
		for _, ip := range ips {
			if ip.Equal(remoteIP) {
				return true
			}
		}
	}
	return false
}

func embyTokenFromRequest(req *http.Request) string {
	if req == nil {
		return ""
	}
	q := req.URL.Query()
	for _, key := range []string{"api_key", "ApiKey", "X-Emby-Token", "x-emby-token"} {
		if v := strings.TrimSpace(q.Get(key)); v != "" {
			return v
		}
	}
	for _, key := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		if v := strings.TrimSpace(req.Header.Get(key)); v != "" {
			return v
		}
	}
	for _, key := range []string{"X-Emby-Authorization", "X-MediaBrowser-Authorization", "Authorization"} {
		if v := embyAuthParamFromHeader(req.Header.Get(key), "Token"); v != "" {
			return v
		}
	}
	return ""
}

func embyAuthParamFromHeader(value, targetKey string) string {
	value = strings.ReplaceAll(value, `\"`, `"`)
	value = strings.ReplaceAll(value, `\,`, ",")
	for _, part := range strings.Split(value, ",") {
		key, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		k := strings.TrimSpace(key)
		if !strings.EqualFold(k, targetKey) {
			fields := strings.Fields(k)
			if len(fields) == 0 || !strings.EqualFold(fields[len(fields)-1], targetKey) {
				continue
			}
		}
		return strings.Trim(strings.Trim(strings.TrimSpace(val), `\`), `"`)
	}
	return ""
}

func tokenCacheKey(embyURL, token string) string {
	sum := sha256.Sum256([]byte(embyURL + "\x00" + token))
	return hex.EncodeToString(sum[:])
}

func (r *Redir302) verifyEmbyRequestAuth(ctx context.Context, req *http.Request) (bool, string) {
	embyURL := strings.TrimRight(r.getEmbyURL(), "/")
	if embyURL == "" {
		return false, ""
	}
	token := embyTokenFromRequest(req)
	if token == "" {
		return false, ""
	}
	adminKey := r.getEmbyAPIKey()
	if adminKey != "" && subtle.ConstantTimeCompare([]byte(token), []byte(adminKey)) == 1 {
		return true, embyUserIDFromRequest(req)
	}
	return r.verifyEmbyToken(ctx, embyURL, token)
}

func (r *Redir302) verifyEmbyToken(ctx context.Context, embyURL, token string) (bool, string) {
	cacheKey := tokenCacheKey(embyURL, token)
	now := time.Now()
	if cached, ok := r.embyTokenAuthCache.Load(cacheKey); ok {
		if entry, _ := cached.(*embyTokenAuthCacheEntry); entry != nil && now.Before(entry.expiresAt) {
			return entry.valid, entry.userID
		}
	}

	valid, userID, cacheable := queryEmbyTokenIdentity(ctx, embyURL, token)
	if cacheable {
		ttl := embyTokenInvalidCacheTTL
		if valid {
			ttl = embyTokenValidCacheTTL
		}
		r.embyTokenAuthCache.Store(cacheKey, &embyTokenAuthCacheEntry{
			valid:     valid,
			userID:    userID,
			expiresAt: now.Add(ttl),
		})
	}
	return valid, userID
}

func queryEmbyTokenIdentity(ctx context.Context, embyURL, token string) (valid bool, userID string, cacheable bool) {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// User session token check: returns authenticated User Id (cannot be spoofed via ?UserId=).
	meReq, err := http.NewRequestWithContext(checkCtx, http.MethodGet, embyURL+"/emby/Users/Me", nil)
	if err != nil {
		return false, "", false
	}
	meReq.Header.Set("X-Emby-Token", token)
	resp, err := embyAPIHTTPClient.Do(meReq)
	if err != nil {
		return false, "", false
	}
	body, _ := readLimitedBody(resp.Body, 256<<10)
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		var me struct {
			ID string `json:"Id"`
		}
		if json.Unmarshal(body, &me) == nil && strings.TrimSpace(me.ID) != "" {
			return true, strings.TrimSpace(me.ID), true
		}
		return false, "", false
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return false, "", true
	}
	return false, "", false
}

func (r *Redir302) strmSignKey() []byte {
	r.strmSignKeyOnce.Do(func() {
		if r.ConfigFile != "" {
			secretPath := filepath.Join(filepath.Dir(r.ConfigFile), ".strm_sign_secret")
			if raw, err := os.ReadFile(secretPath); err == nil {
				if trimmed := strings.TrimSpace(string(raw)); len(trimmed) >= 32 {
					r.strmSignSecret = []byte(trimmed)
					return
				}
			}
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				panic(fmt.Sprintf("redir302: crypto/rand failed while generating STRM signing key: %v", err))
			}
			keyHex := hex.EncodeToString(buf)
			if err := os.MkdirAll(filepath.Dir(secretPath), 0755); err == nil {
				_ = os.WriteFile(secretPath, []byte(keyHex+"\n"), 0600)
			}
			r.strmSignSecret = []byte(keyHex)
			return
		}
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			panic(fmt.Sprintf("redir302: crypto/rand failed while generating STRM signing key: %v", err))
		}
		r.strmSignSecret = []byte(hex.EncodeToString(buf))
	})
	return r.strmSignSecret
}

func computeSTRMSignature(key []byte, storage, pickCode, path, uid string, exp int64) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s\x00%s\x00%s\x00%s\x00%d", storage, pickCode, path, uid, exp)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:24])
}

func (r *Redir302) signSTRMURL(rawURL, userID string) string {
	u, err := neturl.Parse(rawURL)
	if err != nil || u.Path != standardSTRMPath {
		return rawURL
	}
	q := u.Query()
	exp := time.Now().Add(strmSignatureTTL).Unix()
	uid := strings.TrimSpace(userID)
	if uid != "" {
		q.Set("uid", uid)
	}
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", computeSTRMSignature(r.strmSignKey(), q.Get("storage"), q.Get("pickcode"), q.Get("path"), uid, exp))
	u.RawQuery = q.Encode()
	return u.String()
}

func (r *Redir302) verifySTRMSignature(req *http.Request) (bool, string) {
	if req == nil || req.URL == nil {
		return false, ""
	}
	q := req.URL.Query()
	sig := strings.TrimSpace(q.Get("sig"))
	expRaw := strings.TrimSpace(q.Get("exp"))
	if sig == "" || expRaw == "" {
		return false, ""
	}
	exp, err := strconv.ParseInt(expRaw, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false, ""
	}
	uid := strings.TrimSpace(q.Get("uid"))
	expected := computeSTRMSignature(r.strmSignKey(), q.Get("storage"), q.Get("pickcode"), q.Get("path"), uid, exp)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return false, ""
	}
	return true, uid
}

func (r *Redir302) authorizeSTRMRequest(ctx context.Context, req *http.Request) (bool, string) {
	if ok, uid := r.verifySTRMSignature(req); ok {
		return true, uid
	}
	if r.isDirectEmbyServerRequest(req) {
		return true, ""
	}
	if r.getEmbyURL() != "" {
		if ok, uid := r.verifyEmbyRequestAuth(ctx, req); ok {
			return true, uid
		}
	}
	return false, ""
}

func redactURLForLog(u *neturl.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	q := cp.Query()
	changed := false
	for _, key := range []string{"api_key", "ApiKey", "X-Emby-Token", "x-emby-token", "sig"} {
		if q.Has(key) {
			q.Set(key, "[REDACTED]")
			changed = true
		}
	}
	if changed {
		cp.RawQuery = q.Encode()
	}
	return cp.String()
}

func is115CookieHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	for _, suffix := range []string{"115.com", "115cdn.com", "115cdn.net"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func closeClientIdleConnections(c *http.Client) {
	if c == nil || c.Transport == nil {
		return
	}
	if closer, ok := c.Transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (r *Redir302) getEmbyURL() string {
	r.stateMu.RLock()
	v := r.EmbyURL
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getEmbyAPIKey() string {
	r.stateMu.RLock()
	v := r.EmbyAPIKey
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getEmbyUserID() string {
	r.stateMu.RLock()
	v := r.EmbyUserID
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) setEmbyUserID(id string) {
	r.stateMu.Lock()
	r.EmbyUserID = id
	r.stateMu.Unlock()
}

func (r *Redir302) getStandardSTRMHost() string {
	r.stateMu.RLock()
	v := r.StandardSTRMHost
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getPlaybackPreheat() bool {
	r.stateMu.RLock()
	v := r.PlaybackPreheat
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getDetailPreheat() bool {
	r.stateMu.RLock()
	v := r.DetailPreheat
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getDetailPreheatDelay() time.Duration {
	r.stateMu.RLock()
	ms := r.DetailPreheatDelayMs
	r.stateMu.RUnlock()
	if ms <= 0 {
		ms = 800
	}
	if ms < 100 {
		ms = 100
	}
	if ms > 30000 {
		ms = 30000
	}
	return time.Duration(ms) * time.Millisecond
}

func (r *Redir302) acquireProgressWorker() bool {
	r.progressSemOnce.Do(func() {
		r.progressSem = make(chan struct{}, maxAsyncProgressWorkers)
	})
	select {
	case r.progressSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *Redir302) releaseProgressWorker() {
	if r.progressSem != nil {
		select {
		case <-r.progressSem:
		default:
		}
	}
}
