package plugins

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"path/filepath"
	"strings"
	"time"
)

var errBodyTooLarge = errors.New("body too large")

// normalizeUserAgent 统一 UA 口径：115 直链签名只认请求时的 UA 字节，
// 但服务端会 trim 首尾空白（实测「UA 末尾多一个空格」仍可命中同一签名）。
// 因此这里先 TrimSpace，避免 "UA" 与 "UA " 在缓存里各占一条链接、各烧一次取链。
func normalizeUserAgent(userAgent string) string {
	return strings.TrimSpace(userAgent)
}

func readLimitedBody(body io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return io.ReadAll(body)
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errBodyTooLarge
	}
	return data, nil
}

func newCDNHTTPClient(cookieStr string, proxyURL string) *http.Client {
	ck := parseCookieStr(cookieStr)
	jar := &cdnCookieJar{cookies: map[string][]*http.Cookie{
		".115.com": ck,
		"115.com":  ck,
	}}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ResponseHeaderTimeout = 30 * time.Second
	if proxyURL != "" {
		if proxyParsed, err := neturl.Parse(proxyURL); err == nil {
			transport.Proxy = http.ProxyURL(proxyParsed)
		}
	}
	return &http.Client{
		Timeout:   0,
		Jar:       jar,
		Transport: transport,
	}
}

func parseCookieStr(s string) []*http.Cookie {
	var cookies []*http.Cookie
	for _, item := range strings.Split(s, ";") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		kv := strings.SplitN(item, "=", 2)
		if len(kv) == 2 {
			cookies = append(cookies, &http.Cookie{
				Name:  strings.TrimSpace(kv[0]),
				Value: strings.TrimSpace(kv[1]),
			})
		}
	}
	return cookies
}

type cdnCookieJar struct {
	cookies map[string][]*http.Cookie
}

func (j *cdnCookieJar) SetCookies(_ *neturl.URL, cookies []*http.Cookie) {}

func (j *cdnCookieJar) Cookies(u *neturl.URL) []*http.Cookie {
	if u == nil {
		return nil
	}
	if ck, ok := j.cookies[u.Host]; ok {
		return ck
	}
	if is115CookieHost(u.Hostname()) {
		if ck, ok := j.cookies[".115.com"]; ok {
			return ck
		}
	}
	return nil
}

func cleanMediaPath(path string) string {
	unescaped, err := neturl.PathUnescape(path)
	if err != nil {
		return path
	}
	return filepath.Clean(unescaped)
}

func Build302URL(baseURL, mediaSource, mediaID string) string {
	return fmt.Sprintf("%s?source=%s&id=%s", baseURL, mediaSource, mediaID)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (r *Redir302) canQueryEmbyItemSource() bool {
	return strings.TrimSpace(r.EmbyURL) != "" && strings.TrimSpace(r.EmbyAPIKey) != ""
}

func truncateCDNURL(url string) string {
	return safeCDNURLForLog(url)
}

func safeCDNURLForLog(raw string) string {
	u, err := neturl.Parse(raw)
	if err != nil || u.Host == "" {
		return maskLogValue(raw)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func buildContentDisposition(fileName string) string {
	asciiSafe := isASCII(fileName)
	if asciiSafe {
		return fmt.Sprintf(`inline; filename="%s"`, escapeQuotes(fileName))
	}
	return fmt.Sprintf(`inline; filename="%s"; filename*=UTF-8''%s`,
		escapeQuotes(toASCIIFallback(fileName)),
		neturl.PathEscape(fileName))
}

func isASCII(s string) bool {
	for _, b := range s {
		if b > 127 {
			return false
		}
	}
	return true
}

func escapeQuotes(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

func toASCIIFallback(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r > 127 {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
