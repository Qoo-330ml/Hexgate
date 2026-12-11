package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

var (
	reScriptJQueryPost = regexp.MustCompile(`(?is)(?:jQuery|\$)\.post\(\s*['"]([^'"]+)['"]\s*,\s*\{([^}]{1,300})\}`)
	reJSObjectKV       = regexp.MustCompile(`['"]?([a-zA-Z0-9_-]+)['"]?\s*:\s*['"]([^'"]*)['"]`)
)

type resolvedConfirmRequest struct {
	Method string
	URL    string
	Body   neturl.Values
	IsAJAX bool
}

// fetchNexusPage executes a GET request against a NexusPHP page. If the site
// intercepts the request with a mandatory site-wide announcement page and
// autoConfirmAnnouncement is enabled, it acknowledges the announcement once
// (for non-CAPTCHA forms/AJAX endpoints only) and retries the original GET.
func (p *ptInstance) fetchNexusPage(ctx context.Context, targetURL string, maxBytes int64) (*http.Response, []byte, bool, error) {
	resp, raw, err := p.doSingleNexusGET(ctx, targetURL, maxBytes)
	if err != nil {
		return nil, nil, false, err
	}
	if resp.StatusCode >= 400 || !p.autoConfirmAnnouncement || strings.TrimSpace(p.cookie) == "" {
		return resp, raw, false, nil
	}

	body := string(raw)
	if !isMandatoryAnnouncementPage(resp, body) {
		return resp, raw, false, nil
	}
	if hasVerificationChallenge(body) {
		return resp, raw, false, nil
	}

	confirmed, confirmErr := p.tryConfirmMandatoryAnnouncement(ctx, resp, body)
	if confirmErr != nil || !confirmed {
		return resp, raw, false, nil
	}

	// Retry original target URL once after confirming the announcement.
	resp2, raw2, err2 := p.doSingleNexusGET(ctx, targetURL, maxBytes)
	if err2 != nil {
		return nil, nil, true, err2
	}
	return resp2, raw2, true, nil
}

func (p *ptInstance) doSingleNexusGET(ctx context.Context, targetURL string, maxBytes int64) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, nil, err
	}
	p.applyHeaders(req)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	if maxBytes <= 0 {
		maxBytes = 4 * 1024 * 1024
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return resp, nil, err
	}
	return resp, raw, nil
}

func isMandatoryAnnouncementPage(resp *http.Response, body string) bool {
	if body == "" {
		return false
	}
	finalURL := ""
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		finalURL = strings.ToLower(resp.Request.URL.String())
	}
	lowerBody := strings.ToLower(body)
	if strings.Contains(finalURL, "login.php") || strings.Contains(lowerBody, "takelogin.php") {
		return false
	}

	// Explicit mandatory announcement confirmation markers used by NexusPHP & derivatives.
	explicitMarkers := []string{
		"我已知悉以上公告内容",
		"请阅读完公告后点击",
		"confirm-news",
		"confirm_announcement",
		"read_announcement",
		"please read the site news",
	}
	for _, marker := range explicitMarkers {
		if strings.Contains(lowerBody, strings.ToLower(marker)) {
			return true
		}
	}

	// Redirected back to index.php?returnto=... with an announcement confirmation prompt.
	if strings.Contains(finalURL, "index.php") && strings.Contains(finalURL, "returnto=") {
		if strings.Contains(body, "公告") &&
			(strings.Contains(body, "已知悉") || strings.Contains(body, "我已阅读") || strings.Contains(lowerBody, "confirm")) {
			return true
		}
	}
	return false
}

func hasVerificationChallenge(body string) bool {
	lower := strings.ToLower(body)
	markers := []string{
		"g-recaptcha",
		"cf-turnstile",
		"h-captcha",
		"cf-challenge",
		"image.php?action=regimage",
		"name=\"imagestring\"",
		"name='imagestring'",
		"name=\"captcha\"",
		"name='captcha'",
	}
	for _, m := range markers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

func (p *ptInstance) tryConfirmMandatoryAnnouncement(ctx context.Context, pageResp *http.Response, body string) (bool, error) {
	action := p.resolveAnnouncementConfirmAction(pageResp, body)
	if action == nil {
		return false, nil
	}

	p.announcementMu.Lock()
	defer p.announcementMu.Unlock()

	// Coalesce concurrent requests hitting the same announcement within a short window.
	if !p.lastAnnouncementConfirmAt.IsZero() && time.Since(p.lastAnnouncementConfirmAt) < 8*time.Second {
		return true, nil
	}

	if !p.isTrustedOrigin(action.URL) {
		return false, fmt.Errorf("refusing untrusted announcement confirm url: %s", action.URL)
	}

	method := strings.ToUpper(strings.TrimSpace(action.Method))
	if method == "" {
		method = http.MethodPost
	}

	var reqBody io.Reader
	reqURL := action.URL
	if method == http.MethodGet {
		if len(action.Body) > 0 {
			if u, err := neturl.Parse(reqURL); err == nil {
				q := u.Query()
				for k, vals := range action.Body {
					for _, v := range vals {
						q.Set(k, v)
					}
				}
				u.RawQuery = q.Encode()
				reqURL = u.String()
			}
		}
	} else {
		reqBody = strings.NewReader(action.Body.Encode())
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL, reqBody)
	if err != nil {
		return false, err
	}
	p.applyHeaders(req)
	if pageResp != nil && pageResp.Request != nil && pageResp.Request.URL != nil {
		req.Header.Set("Referer", pageResp.Request.URL.String())
	}
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	}
	if action.IsAJAX {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode >= 400 {
		return false, fmt.Errorf("announcement confirm returned HTTP %d", resp.StatusCode)
	}

	p.lastAnnouncementConfirmAt = time.Now()
	summary := extractAnnouncementSummary(body)
	if summary != "" {
		fmt.Fprintf(os.Stderr, "[pt] 已自动确认站点 %s 的强制公告 | 接口=%s %s | 摘要=%s\n", p.siteCfg.ID, method, reqURL, summary)
	} else {
		fmt.Fprintf(os.Stderr, "[pt] 已自动确认站点 %s 的强制公告 | 接口=%s %s\n", p.siteCfg.ID, method, reqURL)
	}
	return true, nil
}

func (p *ptInstance) resolveAnnouncementConfirmAction(pageResp *http.Response, body string) *resolvedConfirmRequest {
	pageBase := p.baseURL
	if pageResp != nil && pageResp.Request != nil && pageResp.Request.URL != nil {
		pageBase = pageResp.Request.URL.String()
	}

	// 1. Declarative site preset / custom YAML rule (highest priority).
	if ac := p.siteCfg.AnnouncementConfirm; ac != nil && strings.TrimSpace(ac.Path) != "" {
		return p.buildPresetConfirmRequest(ac)
	}

	// 2. Common jQuery/AJAX confirm script (e.g. jQuery.post('index.php', { do: "confirm-news" })).
	if ajaxReq := detectAJAXAnnouncementConfirm(pageBase, body); ajaxReq != nil {
		return ajaxReq
	}

	// 3. Generic non-CAPTCHA HTML <form> with announcement/confirm semantics.
	return detectFormAnnouncementConfirm(pageBase, body)
}

func (p *ptInstance) buildPresetConfirmRequest(ac *ptcatalog.AnnouncementConfirm) *resolvedConfirmRequest {
	method := strings.ToUpper(strings.TrimSpace(ac.Method))
	if method == "" {
		method = http.MethodPost
	}
	target := resolveURL(p.baseURL, ac.Path)
	vals := neturl.Values{}
	for k, v := range ac.Body {
		vals.Set(k, v)
	}
	return &resolvedConfirmRequest{
		Method: method,
		URL:    target,
		Body:   vals,
		IsAJAX: true,
	}
}

func detectAJAXAnnouncementConfirm(pageBase, body string) *resolvedConfirmRequest {
	for _, m := range reScriptJQueryPost.FindAllStringSubmatch(body, -1) {
		if len(m) < 3 {
			continue
		}
		rawPath := strings.TrimSpace(m[1])
		objBody := m[2]
		lowerObj := strings.ToLower(objBody)
		if !strings.Contains(lowerObj, "confirm") &&
			!strings.Contains(lowerObj, "news") &&
			!strings.Contains(lowerObj, "announce") &&
			!strings.Contains(lowerObj, "read") {
			continue
		}
		vals := neturl.Values{}
		for _, kv := range reJSObjectKV.FindAllStringSubmatch(objBody, -1) {
			if len(kv) >= 3 {
				vals.Set(strings.TrimSpace(kv[1]), strings.TrimSpace(kv[2]))
			}
		}
		if len(vals) == 0 {
			continue
		}
		return &resolvedConfirmRequest{
			Method: http.MethodPost,
			URL:    resolveURL(pageBase, rawPath),
			Body:   vals,
			IsAJAX: true,
		}
	}
	return nil
}

func detectFormAnnouncementConfirm(pageBase, body string) *resolvedConfirmRequest {
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return nil
	}

	var matched *resolvedConfirmRequest
	walkHTML(doc, func(n *html.Node) {
		if matched != nil || n.Type != html.ElementNode || !strings.EqualFold(n.Data, "form") {
			return
		}
		action := strings.TrimSpace(getAttr(n, "action"))
		method := strings.ToUpper(strings.TrimSpace(getAttr(n, "method")))
		if method == "" {
			method = http.MethodPost
		}
		lowerAction := strings.ToLower(action)
		// Never touch login, search, or logout forms.
		if strings.Contains(lowerAction, "login") ||
			strings.Contains(lowerAction, "logout") ||
			strings.Contains(lowerAction, "torrents.php") ||
			strings.Contains(lowerAction, "search") {
			return
		}

		vals := neturl.Values{}
		hasPasswordOrCaptcha := false
		hasConfirmHint := strings.Contains(lowerAction, "confirm") ||
			strings.Contains(lowerAction, "announce") ||
			strings.Contains(lowerAction, "news")

		formText := strings.ToLower(cleanSpace(nodeText(n)))
		if strings.Contains(formText, "已知悉") ||
			strings.Contains(formText, "我已阅读") ||
			strings.Contains(formText, "确认公告") ||
			strings.Contains(formText, "confirm") {
			hasConfirmHint = true
		}

		walkHTML(n, func(child *html.Node) {
			if child.Type != html.ElementNode {
				return
			}
			tag := strings.ToLower(child.Data)
			if tag != "input" && tag != "button" {
				return
			}
			inType := strings.ToLower(strings.TrimSpace(getAttr(child, "type")))
			inName := strings.TrimSpace(getAttr(child, "name"))
			inVal := strings.TrimSpace(getAttr(child, "value"))
			lowerName := strings.ToLower(inName)
			lowerVal := strings.ToLower(inVal)

			if inType == "password" || strings.Contains(lowerName, "captcha") || strings.Contains(lowerName, "imagestring") {
				hasPasswordOrCaptcha = true
				return
			}
			if strings.Contains(lowerName, "confirm") ||
				strings.Contains(lowerName, "announce") ||
				strings.Contains(lowerName, "readed") ||
				strings.Contains(lowerVal, "confirm") ||
				strings.Contains(lowerVal, "已知悉") {
				hasConfirmHint = true
			}
			if inName == "" {
				return
			}
			switch inType {
			case "hidden", "submit":
				vals.Set(inName, inVal)
			case "checkbox":
				if inVal == "" {
					inVal = "1"
				}
				vals.Set(inName, inVal)
			}
		})

		if hasPasswordOrCaptcha || !hasConfirmHint {
			return
		}
		target := pageBase
		if action != "" {
			target = resolveURL(pageBase, action)
		}
		matched = &resolvedConfirmRequest{
			Method: method,
			URL:    target,
			Body:   vals,
			IsAJAX: false,
		}
	})
	return matched
}

func extractAnnouncementSummary(body string) string {
	// Strip script/style blocks first, then extract concise text near the announcement prompt.
	cleaned := reScriptStyleBlocks.ReplaceAllString(body, " ")
	plain := cleanSpace(html.UnescapeString(reHTMLTags.ReplaceAllString(cleaned, " ")))
	if plain == "" {
		return ""
	}
	for _, anchor := range []string{"最近消息", "站点公告", "公告", "我已知悉以上公告内容"} {
		if idx := strings.Index(plain, anchor); idx >= 0 {
			start := idx
			if anchor == "我已知悉以上公告内容" {
				start = max(0, idx-240)
			}
			snippet := strings.TrimSpace(plain[start:])
			runes := []rune(snippet)
			if len(runes) > 160 {
				return string(runes[:160]) + "..."
			}
			return snippet
		}
	}
	return ""
}

var reScriptStyleBlocks = regexp.MustCompile(`(?is)<(?:script|style)[^>]*>.*?</(?:script|style)>`)
