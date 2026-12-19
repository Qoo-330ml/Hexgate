package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

var (
	reScriptJQueryPost = regexp.MustCompile(`(?is)(?:jQuery|\$)\.post\(\s*['"]([^'"]+)['"]\s*,\s*\{([^}]{1,400})\}`)
	reScriptJQueryAjax = regexp.MustCompile(`(?is)(?:jQuery|\$)\.ajax\(\s*\{`)
	reScriptFetchCall  = regexp.MustCompile(`(?is)\bfetch\(\s*['"]([^'"]+)['"]\s*(,)?`)
	reScriptTagBlock   = regexp.MustCompile(`(?is)<script\b[^>]*>([\s\S]*?)</script>`)
	reJSObjectKV       = regexp.MustCompile(`['"]?([a-zA-Z0-9_-]+)['"]?\s*:\s*(?:'([^']*)'|"([^"]*)"|(\d+(?:\.\d+)?|true|false))`)
	reJSPropString     = regexp.MustCompile(`(?is)\b(url|type|method)\s*:\s*['"]([^'"]+)['"]`)
	reJSDataObject     = regexp.MustCompile(`(?is)\bdata\s*:\s*\{([^}]{1,400})\}`)
	reJSDataString     = regexp.MustCompile(`(?is)\bdata\s*:\s*['"]([^'"]{1,400})['"]`)
	reJSBodyIdent      = regexp.MustCompile(`(?is)\bbody\s*:\s*([a-zA-Z_$][a-zA-Z0-9_$]*)\b`)
	reJSBodyString     = regexp.MustCompile(`(?is)\bbody\s*:\s*['"]([^'"]{1,400})['"]`)
	reJSBodyURLParams  = regexp.MustCompile(`(?is)\bbody\s*:\s*new\s+URLSearchParams\(\s*(?:\{([^}]{1,400})\}|['"]([^'"]{1,400})['"])\s*\)`)
	reJSBodyJSONObj    = regexp.MustCompile(`(?is)\bbody\s*:\s*JSON\.stringify\(\s*\{([^}]{1,400})\}\s*\)`)
	reLayerConfirmHTML = regexp.MustCompile("(?is)layer\\.confirm\\(\\s*`([^`]+)`")
)

type resolvedConfirmRequest struct {
	Method   string
	URL      string
	Body     neturl.Values
	JSONBody string
	IsAJAX   bool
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
	if strings.Contains(finalURL, "login.php") ||
		strings.Contains(finalURL, "signup.php") ||
		strings.Contains(finalURL, "recover.php") ||
		strings.Contains(lowerBody, "takelogin.php") ||
		strings.Contains(lowerBody, "takesignup.php") {
		return false
	}

	// Explicit mandatory announcement confirmation markers used by NexusPHP & derivatives.
	explicitMarkers := []string{
		"我已知悉以上公告内容",
		"请阅读完公告后点击",
		"confirm-news",
		"confirm_news",
		"confirm_announcement",
		"confirm-announcement",
		"read_announcement",
		"read_notify",
		"confirm_notify_select",
		"please read the site news",
	}
	for _, marker := range explicitMarkers {
		if strings.Contains(lowerBody, strings.ToLower(marker)) {
			return true
		}
	}

	// Frontend modal announcement prompt (e.g. HHanClub layer.confirm popup).
	if (strings.Contains(body, "我已完整阅读并同意") || strings.Contains(body, "我已阅读并同意")) &&
		(strings.Contains(body, "公告") || strings.Contains(lowerBody, "notify_confirm") || strings.Contains(lowerBody, "klappe_news")) {
		return true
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
	// Fast path: coalesce concurrent/recent requests BEFORE parsing multi-MB HTML.
	p.announcementMu.Lock()
	if !p.lastAnnouncementConfirmAt.IsZero() && time.Since(p.lastAnnouncementConfirmAt) < 8*time.Second {
		p.announcementMu.Unlock()
		return true, nil
	}
	if ch := p.announcementInFlight; ch != nil {
		p.announcementMu.Unlock()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ch:
		}
		p.announcementMu.Lock()
		confirmed := !p.lastAnnouncementConfirmAt.IsZero() && time.Since(p.lastAnnouncementConfirmAt) < 8*time.Second
		lastErr := p.announcementLastErr
		p.announcementMu.Unlock()
		return confirmed, lastErr
	}
	p.announcementMu.Unlock()

	action := p.resolveAnnouncementConfirmAction(pageResp, body)
	if action == nil {
		return false, nil
	}

	// Acquire in-flight slot (double-check in case another goroutine started while we parsed HTML).
	p.announcementMu.Lock()
	if !p.lastAnnouncementConfirmAt.IsZero() && time.Since(p.lastAnnouncementConfirmAt) < 8*time.Second {
		p.announcementMu.Unlock()
		return true, nil
	}
	if ch := p.announcementInFlight; ch != nil {
		p.announcementMu.Unlock()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-ch:
		}
		p.announcementMu.Lock()
		confirmed := !p.lastAnnouncementConfirmAt.IsZero() && time.Since(p.lastAnnouncementConfirmAt) < 8*time.Second
		lastErr := p.announcementLastErr
		p.announcementMu.Unlock()
		return confirmed, lastErr
	}
	inFlight := make(chan struct{})
	p.announcementInFlight = inFlight
	p.announcementMu.Unlock()

	var confirmErr error
	confirmed := false
	defer func() {
		p.announcementMu.Lock()
		if confirmed {
			p.lastAnnouncementConfirmAt = time.Now()
			p.announcementLastErr = nil
		} else {
			p.announcementLastErr = confirmErr
		}
		if p.announcementInFlight == inFlight {
			p.announcementInFlight = nil
		}
		close(inFlight)
		p.announcementMu.Unlock()
	}()

	if !p.isTrustedOrigin(action.URL) {
		confirmErr = fmt.Errorf("refusing untrusted announcement confirm url: %s", action.URL)
		return false, confirmErr
	}

	method := strings.ToUpper(strings.TrimSpace(action.Method))
	if method == "" {
		method = http.MethodPost
	}

	var reqBody io.Reader
	reqURL := action.URL
	contentType := ""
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
	} else if strings.TrimSpace(action.JSONBody) != "" {
		reqBody = strings.NewReader(action.JSONBody)
		contentType = "application/json; charset=UTF-8"
	} else {
		reqBody = strings.NewReader(action.Body.Encode())
		contentType = "application/x-www-form-urlencoded; charset=UTF-8"
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL, reqBody)
	if err != nil {
		confirmErr = err
		return false, confirmErr
	}
	p.applyHeaders(req)
	if pageResp != nil && pageResp.Request != nil && pageResp.Request.URL != nil {
		req.Header.Set("Referer", pageResp.Request.URL.String())
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if action.IsAJAX {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}

	resp, err := p.client.Do(req)
	if err != nil {
		confirmErr = err
		return false, confirmErr
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode >= 400 {
		confirmErr = fmt.Errorf("announcement confirm returned HTTP %d", resp.StatusCode)
		return false, confirmErr
	}

	confirmed = true
	snippet := body
	if len(snippet) > 64*1024 {
		snippet = snippet[:64*1024]
	}
	summary := extractAnnouncementSummary(snippet)
	if summary != "" {
		fmt.Fprintf(os.Stderr, "[hexgate·pt] 已自动确认站点「%s」的强制公告（%s %s，摘要：%s）\n", p.siteCfg.ID, method, reqURL, summary)
	} else {
		fmt.Fprintf(os.Stderr, "[hexgate·pt] 已自动确认站点「%s」的强制公告（%s %s）\n", p.siteCfg.ID, method, reqURL)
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

	// 2. Common jQuery $.post / jQuery.post confirm script (e.g. jQuery.post('index.php', { do: "confirm-news" })).
	if ajaxReq := detectAJAXAnnouncementConfirm(pageBase, body); ajaxReq != nil {
		return ajaxReq
	}

	// 3. jQuery $.ajax({ url, type/method, data }) confirm script.
	if jqueryAjaxReq := detectJQueryAjaxAnnouncementConfirm(pageBase, body); jqueryAjaxReq != nil {
		return jqueryAjaxReq
	}

	// 4. Fetch API confirm script (e.g. HHanClub fetch('read.php', { method: "post", body: URLSearchParams })).
	if fetchReq := detectFetchAnnouncementConfirm(pageBase, body); fetchReq != nil {
		return fetchReq
	}

	// 5. Generic non-CAPTCHA HTML <form> with announcement/confirm semantics.
	if formReq := detectFormAnnouncementConfirm(pageBase, body); formReq != nil {
		return formReq
	}

	// 6. Generic GET confirmation link (<a href="...">) with explicit announcement semantics.
	return detectLinkAnnouncementConfirm(pageBase, body)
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

func isDisallowedConfirmPath(rawPath string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawPath))
	if lower == "" || strings.HasPrefix(lower, "javascript:") || strings.HasPrefix(lower, "#") || strings.HasPrefix(lower, "mailto:") {
		return true
	}
	disallowed := []string{
		"login",
		"logout",
		"signup",
		"recover",
		"torrents.php",
		"search",
		"confirm_resend",
		"post-like",
		"post-reward",
		"sticky-promotion",
		"action=edit",
		"action=delete",
	}
	for _, token := range disallowed {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func hasAnnouncementConfirmSemantic(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	strongHints := []string{
		"confirm-news",
		"confirm_news",
		"confirm_announce",
		"confirm-announce",
		"read_notify",
		"notify_id",
		"read_announce",
		"readed",
	}
	for _, h := range strongHints {
		if strings.Contains(lower, h) {
			return true
		}
	}
	hasActionWord := strings.Contains(lower, "confirm") || strings.Contains(lower, "read") || strings.Contains(lower, "ack")
	hasTargetWord := strings.Contains(lower, "news") || strings.Contains(lower, "announce") || strings.Contains(lower, "notice") || strings.Contains(lower, "notify")
	return hasActionWord && hasTargetWord
}

func extractScriptBlocks(body string) []string {
	matches := reScriptTagBlock.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return []string{body}
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 && strings.TrimSpace(m[1]) != "" {
			out = append(out, m[1])
		}
	}
	return out
}

func parseJSObjectPairs(objBody string) neturl.Values {
	vals := neturl.Values{}
	for _, kv := range reJSObjectKV.FindAllStringSubmatch(objBody, -1) {
		if len(kv) < 5 {
			continue
		}
		key := strings.TrimSpace(kv[1])
		if key == "" {
			continue
		}
		val := kv[2]
		if val == "" {
			val = kv[3]
		}
		if val == "" {
			val = kv[4]
		}
		vals.Set(key, strings.TrimSpace(val))
	}
	return vals
}

func parseJSObjectJSON(objBody string) string {
	rawMap := make(map[string]any)
	for _, kv := range reJSObjectKV.FindAllStringSubmatch(objBody, -1) {
		if len(kv) < 5 {
			continue
		}
		key := strings.TrimSpace(kv[1])
		if key == "" {
			continue
		}
		switch {
		case kv[2] != "":
			rawMap[key] = kv[2]
		case kv[3] != "":
			rawMap[key] = kv[3]
		case kv[4] != "":
			lit := strings.TrimSpace(kv[4])
			if lit == "true" {
				rawMap[key] = true
			} else if lit == "false" {
				rawMap[key] = false
			} else if i, err := strconv.ParseInt(lit, 10, 64); err == nil {
				rawMap[key] = i
			} else if f, err := strconv.ParseFloat(lit, 64); err == nil {
				rawMap[key] = f
			} else {
				rawMap[key] = lit
			}
		default:
			rawMap[key] = ""
		}
	}
	if len(rawMap) == 0 {
		return ""
	}
	encoded, err := json.Marshal(rawMap)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func parseQueryOrKVString(raw string) neturl.Values {
	s := strings.TrimSpace(strings.TrimPrefix(raw, "?"))
	if s == "" {
		return neturl.Values{}
	}
	vals, err := neturl.ParseQuery(s)
	if err != nil {
		return neturl.Values{}
	}
	return vals
}

func detectAJAXAnnouncementConfirm(pageBase, body string) *resolvedConfirmRequest {
	for _, m := range reScriptJQueryPost.FindAllStringSubmatch(body, -1) {
		if len(m) < 3 {
			continue
		}
		rawPath := strings.TrimSpace(m[1])
		if isDisallowedConfirmPath(rawPath) {
			continue
		}
		objBody := m[2]
		lowerObj := strings.ToLower(objBody)
		if !hasAnnouncementConfirmSemantic(rawPath+" "+objBody) &&
			!strings.Contains(lowerObj, "confirm") &&
			!strings.Contains(lowerObj, "news") &&
			!strings.Contains(lowerObj, "announce") &&
			!strings.Contains(lowerObj, "read") {
			continue
		}
		vals := parseJSObjectPairs(objBody)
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

// extractBalancedBraces extracts the inner content of a balanced `{ ... }` block
// starting at openIdx (where s[openIdx] == '{'), respecting quoted JS strings.
func extractBalancedBraces(s string, openIdx int, maxLen int) (string, bool) {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '{' {
		return "", false
	}
	limit := len(s)
	if maxLen > 0 && openIdx+maxLen < limit {
		limit = openIdx + maxLen
	}
	depth := 0
	var quote byte
	escaped := false
	for i := openIdx; i < limit; i++ {
		ch := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '\'', '"', '`':
			quote = ch
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[openIdx+1 : i], true
			}
		}
	}
	return "", false
}

func detectJQueryAjaxAnnouncementConfirm(pageBase, body string) *resolvedConfirmRequest {
	for _, script := range extractScriptBlocks(body) {
		for _, loc := range reScriptJQueryAjax.FindAllStringIndex(script, -1) {
			if len(loc) < 2 {
				continue
			}
			openBrace := loc[1] - 1
			opts, ok := extractBalancedBraces(script, openBrace, 4096)
			if !ok {
				continue
			}
			var rawURL, method string
			for _, pm := range reJSPropString.FindAllStringSubmatch(opts, -1) {
				if len(pm) < 3 {
					continue
				}
				switch strings.ToLower(pm[1]) {
				case "url":
					if rawURL == "" {
						rawURL = strings.TrimSpace(pm[2])
					}
				case "type", "method":
					if method == "" {
						method = strings.ToUpper(strings.TrimSpace(pm[2]))
					}
				}
			}
			if rawURL == "" || isDisallowedConfirmPath(rawURL) {
				continue
			}

			var vals neturl.Values
			var rawData string
			if dm := reJSDataObject.FindStringSubmatch(opts); len(dm) >= 2 {
				rawData = dm[1]
				vals = parseJSObjectPairs(dm[1])
			} else if dm := reJSDataString.FindStringSubmatch(opts); len(dm) >= 2 {
				rawData = dm[1]
				vals = parseQueryOrKVString(dm[1])
			}

			if !hasAnnouncementConfirmSemantic(rawURL + " " + rawData) {
				continue
			}
			if method == "" {
				if len(vals) > 0 {
					method = http.MethodPost
				} else {
					method = http.MethodGet
				}
			}
			return &resolvedConfirmRequest{
				Method: method,
				URL:    resolveURL(pageBase, rawURL),
				Body:   vals,
				IsAJAX: true,
			}
		}
	}
	return nil
}

func detectFetchAnnouncementConfirm(pageBase, body string) *resolvedConfirmRequest {
	for _, script := range extractScriptBlocks(body) {
		locs := reScriptFetchCall.FindAllStringSubmatchIndex(script, -1)
		for _, loc := range locs {
			if len(loc) < 6 {
				continue
			}
			callStart := loc[0]
			rawURL := strings.TrimSpace(script[loc[2]:loc[3]])
			if rawURL == "" || isDisallowedConfirmPath(rawURL) {
				continue
			}
			opts := ""
			if loc[4] >= 0 && loc[5] >= 0 {
				// Skip whitespace after the comma and extract balanced `{ ... }` options object.
				pos := loc[5]
				for pos < len(script) && (script[pos] == ' ' || script[pos] == '\t' || script[pos] == '\n' || script[pos] == '\r') {
					pos++
				}
				if pos < len(script) && script[pos] == '{' {
					if extracted, ok := extractBalancedBraces(script, pos, 2048); ok {
						opts = extracted
					}
				}
			}

			method := ""
			for _, pm := range reJSPropString.FindAllStringSubmatch(opts, -1) {
				if len(pm) >= 3 && strings.EqualFold(pm[1], "method") {
					method = strings.ToUpper(strings.TrimSpace(pm[2]))
					break
				}
			}

			var vals neturl.Values
			var jsonBody string
			var rawBodyHint string

			if jm := reJSBodyJSONObj.FindStringSubmatch(opts); len(jm) >= 2 {
				rawBodyHint = jm[1]
				jsonBody = parseJSObjectJSON(jm[1])
			} else if um := reJSBodyURLParams.FindStringSubmatch(opts); len(um) >= 3 {
				if strings.TrimSpace(um[1]) != "" {
					rawBodyHint = um[1]
					vals = parseJSObjectPairs(um[1])
				} else if strings.TrimSpace(um[2]) != "" {
					rawBodyHint = um[2]
					vals = parseQueryOrKVString(um[2])
				}
			} else if sm := reJSBodyString.FindStringSubmatch(opts); len(sm) >= 2 {
				rawBodyHint = sm[1]
				vals = parseQueryOrKVString(sm[1])
			} else if im := reJSBodyIdent.FindStringSubmatch(opts); len(im) >= 2 {
				ident := strings.TrimSpace(im[1])
				vals, rawBodyHint = resolveScriptBodyVar(script[:callStart], ident)
			}

			if !hasAnnouncementConfirmSemantic(rawURL + " " + rawBodyHint + " " + vals.Encode() + " " + jsonBody) {
				continue
			}
			if method == "" {
				if len(vals) > 0 || jsonBody != "" {
					method = http.MethodPost
				} else {
					method = http.MethodGet
				}
			}
			return &resolvedConfirmRequest{
				Method:   method,
				URL:      resolveURL(pageBase, rawURL),
				Body:     vals,
				JSONBody: jsonBody,
				IsAJAX:   true,
			}
		}
	}
	return nil
}

// resolveScriptBodyVar inspects statements prior to fetch(..., { body: varName })
// to reconstruct URLSearchParams / FormData key-value pairs (including numeric values).
func resolveScriptBodyVar(prefixScript, varName string) (neturl.Values, string) {
	vals := neturl.Values{}
	if varName == "" {
		return vals, ""
	}
	escaped := regexp.QuoteMeta(varName)

	// Narrow down to text after the last declaration of varName when present.
	declRe := regexp.MustCompile(`(?is)\b(?:var|let|const)\s+` + escaped + `\s*=\s*new\s+(?:URLSearchParams|FormData)\s*\(([^)]*)\)`)
	scope := prefixScript
	if all := declRe.FindAllStringSubmatchIndex(prefixScript, -1); len(all) > 0 {
		last := all[len(all)-1]
		scope = prefixScript[last[0]:]
		if len(last) >= 4 && last[2] >= 0 && last[3] >= 0 {
			initArg := strings.TrimSpace(prefixScript[last[2]:last[3]])
			if strings.HasPrefix(initArg, "{") && strings.HasSuffix(initArg, "}") {
				for k, vs := range parseJSObjectPairs(initArg[1 : len(initArg)-1]) {
					for _, v := range vs {
						vals.Set(k, v)
					}
				}
			} else if len(initArg) >= 2 && ((initArg[0] == '\'' && initArg[len(initArg)-1] == '\'') || (initArg[0] == '"' && initArg[len(initArg)-1] == '"')) {
				for k, vs := range parseQueryOrKVString(initArg[1 : len(initArg)-1]) {
					for _, v := range vs {
						vals.Set(k, v)
					}
				}
			}
		}
	}

	appendRe := regexp.MustCompile(`(?is)\b` + escaped + `\.(?:append|set)\(\s*['"]([^'"]+)['"]\s*,\s*(?:'([^']*)'|"([^"]*)"|(\d+(?:\.\d+)?|true|false))\s*\)`)
	var rawParts []string
	for _, m := range appendRe.FindAllStringSubmatch(scope, -1) {
		if len(m) < 5 {
			continue
		}
		key := strings.TrimSpace(m[1])
		val := m[2]
		if val == "" {
			val = m[3]
		}
		if val == "" {
			val = m[4]
		}
		if key != "" {
			vals.Set(key, strings.TrimSpace(val))
			rawParts = append(rawParts, key+"="+strings.TrimSpace(val))
		}
	}
	return vals, strings.Join(rawParts, "&")
}

func detectLinkAnnouncementConfirm(pageBase, body string) *resolvedConfirmRequest {
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return nil
	}
	var matched *resolvedConfirmRequest
	walkHTML(doc, func(n *html.Node) {
		if matched != nil || n.Type != html.ElementNode || !strings.EqualFold(n.Data, "a") {
			return
		}
		href := strings.TrimSpace(getAttr(n, "href"))
		if href == "" || isDisallowedConfirmPath(href) {
			return
		}
		lowerHref := strings.ToLower(href)
		linkText := cleanSpace(nodeText(n))
		lowerText := strings.ToLower(linkText)

		hrefConfirm := hasAnnouncementConfirmSemantic(lowerHref)
		textConfirm := (strings.Contains(linkText, "我已知悉") ||
			strings.Contains(linkText, "我已阅读") ||
			strings.Contains(linkText, "我已完整阅读") ||
			strings.Contains(linkText, "确认公告") ||
			strings.Contains(linkText, "已阅读公告") ||
			strings.Contains(lowerText, "confirm announcement") ||
			strings.Contains(lowerText, "confirm news")) &&
			(strings.Contains(lowerHref, ".php") || strings.Contains(lowerHref, "?"))

		if !hrefConfirm && !textConfirm {
			return
		}
		matched = &resolvedConfirmRequest{
			Method: http.MethodGet,
			URL:    resolveURL(pageBase, href),
			IsAJAX: false,
		}
	})
	return matched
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
	// If announcement content lives inside a JS modal (e.g. HHanClub layer.confirm(`...`)), extract it first.
	if m := reLayerConfirmHTML.FindStringSubmatch(body); len(m) >= 2 {
		modalPlain := cleanSpace(html.UnescapeString(reHTMLTags.ReplaceAllString(m[1], " ")))
		if modalPlain != "" {
			runes := []rune(modalPlain)
			if len(runes) > 160 {
				return string(runes[:160]) + "..."
			}
			return modalPlain
		}
	}
	// Strip script/style blocks first, then extract concise text near the announcement prompt.
	cleaned := reScriptStyleBlocks.ReplaceAllString(body, " ")
	plain := cleanSpace(html.UnescapeString(reHTMLTags.ReplaceAllString(cleaned, " ")))
	if plain == "" {
		return ""
	}
	for _, anchor := range []string{"最近消息", "重要公告", "站点公告", "公告", "我已知悉以上公告内容", "我已完整阅读并同意"} {
		if idx := strings.Index(plain, anchor); idx >= 0 {
			start := idx
			if anchor == "我已知悉以上公告内容" || anchor == "我已完整阅读并同意" {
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
