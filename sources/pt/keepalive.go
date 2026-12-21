package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

var (
	reCheckinPoints = regexp.MustCompile(`(?i)(?:获得|奖励|签到得|got|awarded|bonus\s*[:：+])\s*[+]?\s*(\d+(?:\.\d+)?)\s*(?:个|点|魔力|积分|karma|bonus|猫粮|克|枚)?`)
	reCheckinStreak = regexp.MustCompile(`(?i)(?:连续签到|已连续签到|continuous(?:ly)?\s*signed?\s*in\s*for|streak\s*[:：]?)\s*(?:第?\s*)?(\d+)\s*(?:天|日|days?)?`)
	reCheckinTotal  = regexp.MustCompile(`(?i)(?:这是您的第|累计签到|total\s*sign)\s*(\d+)\s*(?:次|天)`)
	reHTMLTitleTag  = regexp.MustCompile(`(?is)<title[^>]*>([\s\S]*?)</title>`)
)

func (p *ptInstance) checkinRiskNote() string {
	if p.siteCfg.Checkin != nil && strings.TrimSpace(p.siteCfg.Checkin.RiskNote) != "" {
		return strings.TrimSpace(p.siteCfg.Checkin.RiskNote)
	}
	if p.siteCfg.EffectiveKeepaliveMode() == ptcatalog.KeepaliveModeManualOnly {
		return "该站点仅建议定期通过浏览器手动登录保活，不支持脚本自动保活或签到"
	}
	return "该站点不支持标准无验证码 attendance.php 签到，建议仅使用低频网页保活"
}

func isChallengeOrAntiBotPage(resp *http.Response, body string) bool {
	if hasVerificationChallenge(body) {
		return true
	}
	lower := strings.ToLower(body)
	cfMarkers := []string{
		"just a moment...",
		"cf-browser-verification",
		"checking your browser before accessing",
		"attention required! | cloudflare",
		"cdn-cgi/challenge-platform",
		"__cf_chl_",
		"ddos-guard",
		"verify you are human",
	}
	for _, m := range cfMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	if resp != nil && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable) {
		if strings.Contains(strings.ToLower(resp.Header.Get("Server")), "cloudflare") &&
			(strings.Contains(lower, "cloudflare") || strings.Contains(lower, "challenge")) {
			return true
		}
	}
	return false
}

func looksLikeLoginRedirectOrPage(resp *http.Response, body string, authHints []string) bool {
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		finalPath := strings.ToLower(resp.Request.URL.Path)
		if strings.Contains(finalPath, "login.php") || strings.Contains(finalPath, "/login") {
			return true
		}
	}
	lower := strings.ToLower(body)
	if strings.Contains(lower, "takelogin.php") {
		return true
	}
	// If page clearly displays logged-in navigation, do not false-positive on generic hints.
	if looksLoggedInNexusPage(lower) {
		return false
	}
	for _, hint := range authHints {
		h := strings.ToLower(strings.TrimSpace(hint))
		if h != "" && strings.Contains(lower, h) {
			return true
		}
	}
	return false
}

func looksLoggedInNexusPage(lowerBody string) bool {
	markers := []string{
		"logout.php",
		"usercp.php",
		"userdetails.php",
		"mybonus.php",
		"messages.php",
		"torrents.php",
		"browse.php",
		"attendance.php",
		"action=logout",
		"signout",
	}
	hits := 0
	for _, m := range markers {
		if strings.Contains(lowerBody, m) {
			hits++
			if hits >= 2 {
				return true
			}
		}
	}
	return false
}

func (p *ptInstance) keepaliveAction(ctx context.Context, _ map[string]any) (*vfsplugin.ActionResponse, error) {
	now := time.Now().UTC()
	mode := p.siteCfg.EffectiveKeepaliveMode()
	inactivityDays := p.siteCfg.EffectiveInactivityDays()
	checkinSupported := p.siteCfg.SupportsCheckin()
	riskNote := p.checkinRiskNote()

	// Strict guard: never attempt script keepalive or forbidden API pings for M-Team / manual_only sites.
	if mode == ptcatalog.KeepaliveModeManualOnly || strings.EqualFold(p.siteCfg.Driver, ptcatalog.DriverMTeamAPI) {
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: fmt.Sprintf("站点 %s 为仅人工登录模式，已跳过脚本保活（建议每 %d 天内使用浏览器手动登录一次）", p.siteCfg.ID, inactivityDays),
			Data: map[string]any{
				"status":            "manual_only",
				"mode":              ptcatalog.KeepaliveModeManualOnly,
				"skipped":           true,
				"site_id":           p.siteCfg.ID,
				"inactivity_days":   inactivityDays,
				"checkin_supported": false,
				"risk_note":         riskNote,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if strings.TrimSpace(p.cookie) == "" {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 未配置 Cookie，无法执行网页保活", p.siteCfg.ID),
			Data: map[string]any{
				"status":            "no_cookie",
				"mode":              mode,
				"site_id":           p.siteCfg.ID,
				"inactivity_days":   inactivityDays,
				"checkin_supported": checkinSupported,
				"risk_note":         riskNote,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	keepPath := p.siteCfg.EffectiveKeepalivePath()
	targetURL := strings.TrimRight(p.baseURL, "/") + keepPath
	resp, raw, announcementConfirmed, err := p.fetchNexusPage(ctx, targetURL, 2*1024*1024)
	if err != nil {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 网页保活请求失败: %v", p.siteCfg.ID, err),
			Data: map[string]any{
				"status":            "error",
				"mode":              mode,
				"site_id":           p.siteCfg.ID,
				"path":              keepPath,
				"inactivity_days":   inactivityDays,
				"checkin_supported": checkinSupported,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	body := string(raw)
	if isChallengeOrAntiBotPage(resp, body) {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 触发人机验证/Cloudflare 防护，已中止自动保活，请使用浏览器手动登录", p.siteCfg.ID),
			Data: map[string]any{
				"status":            "challenge",
				"mode":              mode,
				"site_id":           p.siteCfg.ID,
				"path":              keepPath,
				"http_status":       resp.StatusCode,
				"inactivity_days":   inactivityDays,
				"checkin_supported": checkinSupported,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		looksLikeLoginRedirectOrPage(resp, body, p.siteCfg.AuthHints) {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s Cookie 已失效或未登录（HTTP %d），请重新登录浏览器并同步 Cookie", p.siteCfg.ID, resp.StatusCode),
			Data: map[string]any{
				"status":            "cookie_expired",
				"mode":              mode,
				"site_id":           p.siteCfg.ID,
				"path":              keepPath,
				"http_status":       resp.StatusCode,
				"inactivity_days":   inactivityDays,
				"checkin_supported": checkinSupported,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 返回 HTTP 429 限流，已跳过本次保活", p.siteCfg.ID),
			Data: map[string]any{
				"status":            "rate_limited",
				"mode":              mode,
				"site_id":           p.siteCfg.ID,
				"path":              keepPath,
				"http_status":       resp.StatusCode,
				"inactivity_days":   inactivityDays,
				"checkin_supported": checkinSupported,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if resp.StatusCode >= 400 {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 网页保活返回异常状态 HTTP %d", p.siteCfg.ID, resp.StatusCode),
			Data: map[string]any{
				"status":            "error",
				"mode":              mode,
				"site_id":           p.siteCfg.ID,
				"path":              keepPath,
				"http_status":       resp.StatusCode,
				"inactivity_days":   inactivityDays,
				"checkin_supported": checkinSupported,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if isMandatoryAnnouncementPage(resp, body) {
		if hasVerificationChallenge(body) {
			return &vfsplugin.ActionResponse{
				OK:      false,
				Message: fmt.Sprintf("站点 %s 存在带验证码的强制公告，请使用浏览器手动确认", p.siteCfg.ID),
				Data: map[string]any{
					"status":            "challenge",
					"mode":              mode,
					"site_id":           p.siteCfg.ID,
					"path":              keepPath,
					"http_status":       resp.StatusCode,
					"inactivity_days":   inactivityDays,
					"checkin_supported": checkinSupported,
					"checked_at":        now.Format(time.RFC3339),
				},
			}, nil
		}
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 存在未确认强制公告，请开启自动确认或在浏览器手动确认", p.siteCfg.ID),
			Data: map[string]any{
				"status":            "announcement_pending",
				"mode":              mode,
				"site_id":           p.siteCfg.ID,
				"path":              keepPath,
				"http_status":       resp.StatusCode,
				"inactivity_days":   inactivityDays,
				"checkin_supported": checkinSupported,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	lower := strings.ToLower(body)
	if !looksLoggedInNexusPage(lower) {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 返回页面未检测到登录态特征，Cookie 可能已失效或站点改版", p.siteCfg.ID),
			Data: map[string]any{
				"status":            "cookie_expired",
				"mode":              mode,
				"site_id":           p.siteCfg.ID,
				"path":              keepPath,
				"http_status":       resp.StatusCode,
				"inactivity_days":   inactivityDays,
				"checkin_supported": checkinSupported,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	msg := fmt.Sprintf("站点 %s 网页保活成功（访问 %s，登录态有效）", p.siteCfg.ID, keepPath)
	if announcementConfirmed {
		msg = fmt.Sprintf("站点 %s 网页保活成功（已自动确认强制公告并刷新活跃时间）", p.siteCfg.ID)
	}
	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: msg,
		Data: map[string]any{
			"status":                 "ok",
			"mode":                   mode,
			"site_id":                p.siteCfg.ID,
			"path":                   keepPath,
			"http_status":            resp.StatusCode,
			"announcement_confirmed": announcementConfirmed,
			"inactivity_days":        inactivityDays,
			"checkin_supported":      checkinSupported,
			"checked_at":             now.Format(time.RFC3339),
		},
	}, nil
}

func (p *ptInstance) checkinAction(ctx context.Context, _ map[string]any) (*vfsplugin.ActionResponse, error) {
	now := time.Now().UTC()
	mode := p.siteCfg.EffectiveKeepaliveMode()
	riskNote := p.checkinRiskNote()

	if mode == ptcatalog.KeepaliveModeManualOnly || !p.siteCfg.SupportsCheckin() || p.siteCfg.Checkin == nil {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 不支持自动签到：%s", p.siteCfg.ID, riskNote),
			Data: map[string]any{
				"status":            "unsupported",
				"site_id":           p.siteCfg.ID,
				"checkin_supported": false,
				"risk_note":         riskNote,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if strings.TrimSpace(p.cookie) == "" {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 未配置 Cookie，无法执行签到", p.siteCfg.ID),
			Data: map[string]any{
				"status":            "no_cookie",
				"site_id":           p.siteCfg.ID,
				"checkin_supported": true,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	ck := p.siteCfg.Checkin
	ckPath := strings.TrimSpace(ck.Path)
	if ckPath == "" {
		ckPath = "/attendance.php"
	}
	if !strings.HasPrefix(ckPath, "/") {
		ckPath = "/" + ckPath
	}
	targetURL := strings.TrimRight(p.baseURL, "/") + ckPath
	method := strings.ToUpper(strings.TrimSpace(ck.Method))
	if method == "" {
		method = http.MethodGet
	}

	var (
		resp                  *http.Response
		raw                   []byte
		announcementConfirmed bool
		err                   error
	)
	if method == http.MethodPost {
		vals := neturl.Values{}
		for k, v := range ck.Body {
			vals.Set(k, v)
		}
		resp, raw, err = p.doSingleNexusPOST(ctx, targetURL, vals, 2*1024*1024)
	} else {
		resp, raw, announcementConfirmed, err = p.fetchNexusPage(ctx, targetURL, 2*1024*1024)
	}
	if err != nil {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 签到请求失败: %v", p.siteCfg.ID, err),
			Data: map[string]any{
				"status":            "error",
				"site_id":           p.siteCfg.ID,
				"path":              ckPath,
				"checkin_supported": true,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	body := string(raw)
	if isChallengeOrAntiBotPage(resp, body) {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 签到页触发验证码/人机验证，已立即中止，请手动在浏览器签到", p.siteCfg.ID),
			Data: map[string]any{
				"status":            "challenge",
				"site_id":           p.siteCfg.ID,
				"path":              ckPath,
				"http_status":       resp.StatusCode,
				"checkin_supported": true,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		looksLikeLoginRedirectOrPage(resp, body, p.siteCfg.AuthHints) {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s Cookie 已失效或未登录（HTTP %d），签到失败", p.siteCfg.ID, resp.StatusCode),
			Data: map[string]any{
				"status":            "cookie_expired",
				"site_id":           p.siteCfg.ID,
				"path":              ckPath,
				"http_status":       resp.StatusCode,
				"checkin_supported": true,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 签到触发限流 HTTP 429，已跳过", p.siteCfg.ID),
			Data: map[string]any{
				"status":            "rate_limited",
				"site_id":           p.siteCfg.ID,
				"path":              ckPath,
				"http_status":       resp.StatusCode,
				"checkin_supported": true,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	if resp.StatusCode >= 400 {
		return &vfsplugin.ActionResponse{
			OK:      false,
			Message: fmt.Sprintf("站点 %s 签到接口返回 HTTP %d（可能该站已变更签到入口）", p.siteCfg.ID, resp.StatusCode),
			Data: map[string]any{
				"status":            "error",
				"site_id":           p.siteCfg.ID,
				"path":              ckPath,
				"http_status":       resp.StatusCode,
				"checkin_supported": true,
				"checked_at":        now.Format(time.RFC3339),
			},
		}, nil
	}

	parsed := parseCheckinResponse(body)
	// If GET attendance page displays a captcha-free confirmation form targeting attendance, submit once.
	if parsed.status == "unconfirmed" && method == http.MethodGet && !hasVerificationChallenge(body) {
		if formURL, formVals, ok := detectSimpleAttendanceForm(targetURL, body); ok && p.isTrustedOrigin(formURL) {
			if postResp, postRaw, postErr := p.doSingleNexusPOST(ctx, formURL, formVals, 2*1024*1024); postErr == nil && postResp != nil {
				postBody := string(postRaw)
				if isChallengeOrAntiBotPage(postResp, postBody) {
					return &vfsplugin.ActionResponse{
						OK:      false,
						Message: fmt.Sprintf("站点 %s 签到表单提交后触发验证码/人机验证，已中止", p.siteCfg.ID),
						Data: map[string]any{
							"status":            "challenge",
							"site_id":           p.siteCfg.ID,
							"path":              ckPath,
							"http_status":       postResp.StatusCode,
							"checkin_supported": true,
							"checked_at":        now.Format(time.RFC3339),
						},
					}, nil
				}
				if postResp.StatusCode < 400 {
					parsed = parseCheckinResponse(postBody)
				}
			}
		}
	}

	data := map[string]any{
		"status":                 parsed.status,
		"site_id":                p.siteCfg.ID,
		"path":                   ckPath,
		"http_status":            resp.StatusCode,
		"already_signed":         parsed.alreadySigned,
		"points_delta":           parsed.pointsDelta,
		"consecutive_signin":     parsed.streak,
		"announcement_confirmed": announcementConfirmed,
		"checkin_supported":      true,
		"checked_at":             now.Format(time.RFC3339),
	}

	if parsed.ok {
		return &vfsplugin.ActionResponse{
			OK:      true,
			Message: parsed.message,
			Data:    data,
		}, nil
	}

	return &vfsplugin.ActionResponse{
		OK:      false,
		Message: parsed.message,
		Data:    data,
	}, nil
}

func (p *ptInstance) doSingleNexusPOST(ctx context.Context, targetURL string, form neturl.Values, maxBytes int64) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	p.applyHeaders(req)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("Referer", targetURL)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return resp, nil, err
	}
	return resp, raw, nil
}

type parsedCheckinResult struct {
	ok            bool
	status        string // "ok" | "already_signed" | "unconfirmed"
	alreadySigned bool
	pointsDelta   int
	streak        int
	message       string
}

func parseCheckinResponse(body string) parsedCheckinResult {
	trimmed := strings.TrimSpace(body)
	// 1. JSON API check-in responses (e.g., PTerClub attendance-ajax.php: {"status":"1","message":"..."}).
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		var payload map[string]any
		if err := json.Unmarshal([]byte(trimmed), &payload); err == nil {
			msg := ""
			for _, key := range []string{"message", "msg", "data", "info"} {
				if raw, ok := payload[key]; ok && raw != nil {
					if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
						msg = cleanSpace(html.UnescapeString(reHTMLTags.ReplaceAllString(s, " ")))
						break
					}
				}
			}
			statusRaw := strings.ToLower(strings.TrimSpace(fmt.Sprint(payload["status"])))
			res := classifyCheckinText(msg)
			if res.ok {
				return res
			}
			if statusRaw == "1" || statusRaw == "ok" || statusRaw == "true" || statusRaw == "success" {
				if msg == "" {
					msg = "签到成功"
				}
				return parsedCheckinResult{
					ok:          true,
					status:      "ok",
					pointsDelta: extractIntFromRegexp(reCheckinPoints, msg),
					streak:      extractIntFromRegexp(reCheckinStreak, msg),
					message:     msg,
				}
			}
			if statusRaw == "0" && msg != "" {
				return parsedCheckinResult{
					ok:      false,
					status:  "unconfirmed",
					message: fmt.Sprintf("签到未确认：%s", msg),
				}
			}
		}
	}

	// 2. HTML check-in page text.
	plain := cleanSpace(html.UnescapeString(reHTMLTags.ReplaceAllString(body, " ")))
	if res := classifyCheckinText(plain); res.ok {
		return res
	}

	title := ""
	if m := reHTMLTitleTag.FindStringSubmatch(body); len(m) > 1 {
		title = cleanSpace(html.UnescapeString(m[1]))
	}
	if title != "" {
		return parsedCheckinResult{
			ok:      false,
			status:  "unconfirmed",
			message: fmt.Sprintf("已访问签到页（%s），但未匹配到明确签到回执，请打开网页确认", title),
		}
	}
	return parsedCheckinResult{
		ok:      false,
		status:  "unconfirmed",
		message: "已访问签到页，但未匹配到明确签到成功/已签到回执，请打开网页确认",
	}
}

func classifyCheckinText(plain string) parsedCheckinResult {
	lower := strings.ToLower(plain)
	points := extractIntFromRegexp(reCheckinPoints, plain)
	streak := extractIntFromRegexp(reCheckinStreak, plain)

	alreadyHints := []string{
		"今日已签到",
		"今天已经签到",
		"您今天已经签到",
		"您今天已签到",
		"已经签到过了",
		"请勿重复签到",
		"重复签到",
		"已经打过卡",
		"already signed",
		"already checked in",
		"signed in today",
		"already attended",
	}
	for _, h := range alreadyHints {
		if strings.Contains(lower, strings.ToLower(h)) {
			msg := "今日已签到"
			if streak > 0 {
				msg = fmt.Sprintf("今日已签到（连续 %d 天）", streak)
			}
			return parsedCheckinResult{
				ok:            true,
				status:        "already_signed",
				alreadySigned: true,
				pointsDelta:   points,
				streak:        streak,
				message:       msg,
			}
		}
	}

	successHints := []string{
		"签到成功",
		"打卡成功",
		"这是您的第",
		"本次签到获得",
		"签到获得",
		"连续签到",
		"已连续签到",
		"successfully checked in",
		"attendance success",
	}
	for _, h := range successHints {
		if strings.Contains(lower, strings.ToLower(h)) {
			parts := []string{"签到成功"}
			if points > 0 {
				parts = append(parts, fmt.Sprintf("+%d 魔力", points))
			}
			if streak > 0 {
				parts = append(parts, fmt.Sprintf("连续 %d 天", streak))
			} else if total := extractIntFromRegexp(reCheckinTotal, plain); total > 0 {
				parts = append(parts, fmt.Sprintf("累计第 %d 次", total))
			}
			return parsedCheckinResult{
				ok:            true,
				status:        "ok",
				alreadySigned: false,
				pointsDelta:   points,
				streak:        streak,
				message:       strings.Join(parts, " · "),
			}
		}
	}

	return parsedCheckinResult{
		ok:     false,
		status: "unconfirmed",
	}
}

func extractIntFromRegexp(re *regexp.Regexp, s string) int {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return 0
	}
	raw := strings.TrimSpace(m[1])
	if dot := strings.IndexByte(raw, '.'); dot >= 0 {
		raw = raw[:dot]
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func detectSimpleAttendanceForm(pageURL, body string) (string, neturl.Values, bool) {
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return "", nil, false
	}
	var matchedURL string
	var matchedVals neturl.Values
	walkHTML(doc, func(n *html.Node) {
		if matchedURL != "" || n.Type != html.ElementNode || !strings.EqualFold(n.Data, "form") {
			return
		}
		action := strings.TrimSpace(getAttr(n, "action"))
		lowerAction := strings.ToLower(action)
		if action != "" && !strings.Contains(lowerAction, "attendance") && !strings.Contains(lowerAction, "checkin") && !strings.Contains(lowerAction, "sign") {
			return
		}
		if action == "" {
			action = pageURL
		}
		vals := neturl.Values{}
		hasRiskInput := false
		hasSubmit := false
		walkHTML(n, func(child *html.Node) {
			if child.Type != html.ElementNode {
				return
			}
			tag := strings.ToLower(child.Data)
			if tag == "input" {
				itype := strings.ToLower(strings.TrimSpace(getAttr(child, "type")))
				name := strings.TrimSpace(getAttr(child, "name"))
				lowerName := strings.ToLower(name)
				if strings.Contains(lowerName, "captcha") || strings.Contains(lowerName, "image") || strings.Contains(lowerName, "answer") || strings.Contains(lowerName, "question") {
					hasRiskInput = true
					return
				}
				switch itype {
				case "text", "password", "radio", "checkbox":
					// Do not guess quiz/radio/text answers automatically.
					hasRiskInput = true
				case "hidden":
					if name != "" {
						vals.Set(name, getAttr(child, "value"))
					}
				case "submit":
					hasSubmit = true
					if name != "" {
						vals.Set(name, getAttr(child, "value"))
					}
				}
			} else if tag == "button" {
				btype := strings.ToLower(strings.TrimSpace(getAttr(child, "type")))
				if btype == "" || btype == "submit" {
					hasSubmit = true
				}
			}
		})
		if hasRiskInput || !hasSubmit {
			return
		}
		matchedURL = resolveURL(pageURL, action)
		matchedVals = vals
	})
	if matchedURL == "" {
		return "", nil, false
	}
	return matchedURL, matchedVals, true
}
