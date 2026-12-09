package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type Message struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Image   string `json:"image,omitempty"`
	Icon    string `json:"icon,omitempty"`
	Link    string `json:"link,omitempty"`
}

type WeChatWorkArticle struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	URL         string `json:"url"`
	PicURL      string `json:"picurl"`
}

type wecomTokenEntry struct {
	token     string
	expiresAt time.Time
}

type Sender struct {
	client       *http.Client
	wecomTokenMu sync.Mutex
	wecomTokens  map[string]wecomTokenEntry
}

func NewSender() *Sender {
	return &Sender{
		client:      &http.Client{Timeout: 15 * time.Second},
		wecomTokens: make(map[string]wecomTokenEntry),
	}
}

var (
	redact115ShareRE = regexp.MustCompile(`(?i)https?://(?:115(?:cdn)?\.com)/s/[a-z0-9]+(?:\?[^\s]*)?`)
	redactMagnetRE   = regexp.MustCompile(`(?i)(?:magnet:\?xt=urn:btih:[a-z0-9]+[^\s]*|ed2k://\|file\|[^\s]+)`)
	redactPwdRE      = regexp.MustCompile(`(?i)((?:提取码|访问码|密码|password|pwd)\s*[:：=]?\s*)([a-z0-9]{4,16})`)
)

// RedactSensitiveShareSecrets 脱敏通知正文中的 115 分享链接、提取码及磁力/ed2k（借鉴 p115-import 安全规范）。
func RedactSensitiveShareSecrets(text string) string {
	text = redact115ShareRE.ReplaceAllString(text, "[115分享链接已隐藏]")
	text = redactMagnetRE.ReplaceAllString(text, "[离线链接已隐藏]")
	text = redactPwdRE.ReplaceAllString(text, "${1}****")
	return text
}

// SafeWeChatWorkCardDescription 将多行通知转为企业微信 textcard 支持的 <div> HTML，
// 在 512 字节上限内按完整字符安全截断，绝不拆坏 HTML 实体（借鉴 notifyhub/wecom_client.py）。
func SafeWeChatWorkCardDescription(text string) string {
	const limit = 512
	var parts []string
	usedLen := 0
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		const openTag = `<div class="normal">`
		const closeTag = `</div>`
		avail := limit - usedLen - len(openTag) - len(closeTag)
		if avail <= 3 {
			break
		}
		escaped := html.EscapeString(line)
		if len(escaped) > avail {
			runes := []rune(line)
			for len(runes) > 0 && len(html.EscapeString(string(runes)))+len("…") > avail {
				runes = runes[:len(runes)-1]
			}
			escaped = html.EscapeString(string(runes)) + "…"
		}
		block := openTag + escaped + closeTag
		parts = append(parts, block)
		usedLen += len(block)
	}
	if len(parts) == 0 {
		return `<div class="normal">Hexgate 通知</div>`
	}
	return strings.Join(parts, "")
}

func (s *Sender) Send(ctx context.Context, cfg gcfg.NotificationConfig, msg Message) error {
	if !cfg.Enabled {
		return nil
	}
	msg.Title = RedactSensitiveShareSecrets(strings.TrimSpace(msg.Title))
	msg.Content = RedactSensitiveShareSecrets(strings.TrimSpace(msg.Content))
	msg.Image = strings.TrimSpace(msg.Image)
	msg.Icon = strings.TrimSpace(msg.Icon)
	msg.Link = strings.TrimSpace(msg.Link)
	if msg.Title == "" {
		msg.Title = "Hexgate 通知"
	}
	if msg.Content == "" {
		msg.Content = msg.Title
	}

	targets := enabledTargets(cfg)
	if len(targets) == 0 {
		return errors.New("未配置可用的通知通道")
	}
	var errs []string
	for _, target := range targets {
		var err error
		switch target.kind {
		case "bark":
			err = s.sendBark(ctx, target.bark, msg)
		case "webhook":
			err = s.sendWebhook(ctx, target.webhook, msg)
		case "serverchan":
			err = s.sendServerChan(ctx, target.serverChan, msg)
		case "wechat_work_app":
			err = s.sendWeChatWorkApp(ctx, target.wechatWorkApp, msg)
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", target.label(), err))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

type target struct {
	kind          string
	bark          gcfg.BarkNotificationConfig
	webhook       gcfg.WebhookNotificationConfig
	serverChan    gcfg.ServerChanNotificationConfig
	wechatWorkApp gcfg.WeChatWorkAppNotificationConfig
}

func (t target) label() string {
	switch t.kind {
	case "bark":
		if strings.TrimSpace(t.bark.Name) != "" {
			return t.bark.Name
		}
	case "webhook":
		if strings.TrimSpace(t.webhook.Name) != "" {
			return t.webhook.Name
		}
	case "serverchan":
		if strings.TrimSpace(t.serverChan.Name) != "" {
			return t.serverChan.Name
		}
	case "wechat_work_app":
		if strings.TrimSpace(t.wechatWorkApp.Name) != "" {
			return t.wechatWorkApp.Name
		}
	}
	return t.kind
}

func enabledTargets(cfg gcfg.NotificationConfig) []target {
	typ := strings.ToLower(strings.TrimSpace(cfg.Type))
	if len(cfg.Barks) > 0 || len(cfg.Webhooks) > 0 || len(cfg.ServerChans) > 0 || len(cfg.WeChatWorkApps) > 0 {
		typ = "all"
	}
	var targets []target
	if typ == "" || typ == "all" || typ == "bark" {
		for _, bark := range barkTargets(cfg) {
			if bark.Enabled && hasBarkConfig(bark) {
				targets = append(targets, target{kind: "bark", bark: bark})
			}
		}
	}
	if typ == "" || typ == "all" || typ == "webhook" {
		for _, webhook := range webhookTargets(cfg) {
			if webhook.Enabled && strings.TrimSpace(webhook.URL) != "" {
				targets = append(targets, target{kind: "webhook", webhook: webhook})
			}
		}
	}
	if typ == "" || typ == "all" || typ == "serverchan" {
		for _, serverChan := range cfg.ServerChans {
			if serverChan.Enabled && strings.TrimSpace(serverChan.SendKey) != "" && strings.TrimSpace(serverChan.UID) != "" {
				targets = append(targets, target{kind: "serverchan", serverChan: serverChan})
			}
		}
	}
	if typ == "" || typ == "all" || typ == "wechat_work_app" {
		for _, wechatWorkApp := range cfg.WeChatWorkApps {
			if wechatWorkApp.Enabled && hasWeChatWorkAppConfig(wechatWorkApp) {
				targets = append(targets, target{kind: "wechat_work_app", wechatWorkApp: wechatWorkApp})
			}
		}
	}
	return targets
}

func barkTargets(cfg gcfg.NotificationConfig) []gcfg.BarkNotificationConfig {
	if len(cfg.Barks) > 0 {
		return cfg.Barks
	}
	if cfg.BarkURL == "" {
		return nil
	}
	return []gcfg.BarkNotificationConfig{{
		Name:    "Bark",
		Enabled: true,
		URL:     cfg.BarkURL,
	}}
}

func webhookTargets(cfg gcfg.NotificationConfig) []gcfg.WebhookNotificationConfig {
	if len(cfg.Webhooks) > 0 {
		return cfg.Webhooks
	}
	if cfg.Webhook == "" && cfg.WebhookBody == "" {
		return nil
	}
	return []gcfg.WebhookNotificationConfig{{
		Name:    "Webhook",
		Enabled: true,
		URL:     cfg.Webhook,
		Body:    cfg.WebhookBody,
	}}
}

func hasBarkConfig(cfg gcfg.BarkNotificationConfig) bool {
	return strings.TrimSpace(cfg.URL) != ""
}

func hasWeChatWorkAppConfig(cfg gcfg.WeChatWorkAppNotificationConfig) bool {
	return strings.TrimSpace(cfg.CorpID) != "" &&
		strings.TrimSpace(cfg.Secret) != "" &&
		strings.TrimSpace(cfg.AgentID) != ""
}

func (s *Sender) sendBark(ctx context.Context, cfg gcfg.BarkNotificationConfig, msg Message) error {
	endpoint, err := barkEndpoint(cfg)
	if err != nil {
		return err
	}
	payload := map[string]string{
		"title": msg.Title,
		"body":  msg.Content,
		"group": "Hexgate",
	}
	if msg.Image != "" {
		payload["image"] = msg.Image
	}
	if msg.Icon != "" {
		payload["icon"] = msg.Icon
	}
	return s.postJSON(ctx, endpoint, payload)
}

func barkEndpoint(cfg gcfg.BarkNotificationConfig) (string, error) {
	if raw := strings.TrimSpace(cfg.URL); raw != "" {
		return raw, nil
	}
	return "", fmt.Errorf("Bark 完整推送地址未配置")
}

func (s *Sender) sendWebhook(ctx context.Context, cfg gcfg.WebhookNotificationConfig, msg Message) error {
	endpoint := strings.TrimSpace(cfg.URL)
	if endpoint == "" {
		return fmt.Errorf("Webhook URL 未配置")
	}
	timestamp := time.Now().Format(time.RFC3339)
	if strings.TrimSpace(cfg.Body) != "" {
		body, err := renderWebhookBody(cfg.Body, msg, timestamp)
		if err != nil {
			return err
		}
		return s.postRawJSON(ctx, endpoint, body)
	}
	payload := map[string]any{
		"source":    "hexgate",
		"title":     msg.Title,
		"content":   msg.Content,
		"body":      msg.Content,
		"image":     msg.Image,
		"icon":      msg.Icon,
		"timestamp": timestamp,
	}
	return s.postJSON(ctx, endpoint, payload)
}

func (s *Sender) sendServerChan(ctx context.Context, cfg gcfg.ServerChanNotificationConfig, msg Message) error {
	uid := strings.TrimSpace(cfg.UID)
	sendKey := strings.TrimSpace(cfg.SendKey)
	if uid == "" || sendKey == "" {
		return fmt.Errorf("Server 酱³ UID 或 SendKey 未配置")
	}
	endpoint := fmt.Sprintf("https://%s.push.ft07.com/send/%s.send", url.PathEscape(uid), url.PathEscape(sendKey))
	payload := map[string]string{
		"title": msg.Title,
		"desp":  serverChanDescription(msg),
	}
	if tags := strings.TrimSpace(cfg.Tags); tags != "" {
		payload["tags"] = tags
	}
	if short := strings.TrimSpace(cfg.Short); short != "" {
		payload["short"] = short
	}
	return s.postJSON(ctx, endpoint, payload)
}

func serverChanDescription(msg Message) string {
	desp := msg.Content
	if image := strings.TrimSpace(msg.Image); image != "" {
		desp += "\n\n![](" + image + ")"
	}
	return desp
}

func (s *Sender) sendWeChatWorkApp(ctx context.Context, cfg gcfg.WeChatWorkAppNotificationConfig, msg Message) error {
	return s.sendWeChatWorkAppTo(ctx, cfg, wechatWorkToUser(cfg.AdminUsers), msg)
}

func (s *Sender) SendWeChatWorkAppTo(ctx context.Context, cfg gcfg.WeChatWorkAppNotificationConfig, toUser string, msg Message) error {
	return s.sendWeChatWorkAppTo(ctx, cfg, strings.TrimSpace(toUser), msg)
}

func (s *Sender) sendWeChatWorkAppTo(ctx context.Context, cfg gcfg.WeChatWorkAppNotificationConfig, toUser string, msg Message) error {
	corpID := strings.TrimSpace(cfg.CorpID)
	secret := strings.TrimSpace(cfg.Secret)
	agentID := strings.TrimSpace(cfg.AgentID)
	if corpID == "" || secret == "" || agentID == "" {
		return fmt.Errorf("企业微信应用企业ID、Secret 或 AgentId 未配置")
	}
	if toUser == "" {
		toUser = "@all"
	}
	agentIDNumber, err := strconv.Atoi(agentID)
	if err != nil {
		return fmt.Errorf("企业微信应用 AgentId 必须是数字")
	}
	token, err := s.wechatWorkAccessToken(ctx, cfg, corpID, secret)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/cgi-bin/message/send?access_token=%s", wechatWorkAPIBase(cfg), url.QueryEscape(token))
	payload := map[string]any{
		"touser":  toUser,
		"msgtype": "text",
		"agentid": agentIDNumber,
		"text": map[string]string{
			"content": fmt.Sprintf("%s\n\n%s", msg.Title, msg.Content),
		},
	}
	if msg.Image != "" {
		payload["msgtype"] = "news"
		link := msg.Link
		if link == "" {
			link = msg.Image
		}
		payload["news"] = map[string]any{
			"articles": []map[string]string{{
				"title":       msg.Title,
				"description": msg.Content,
				"url":         link,
				"picurl":      msg.Image,
			}},
		}
		delete(payload, "text")
	} else if msg.Link != "" {
		payload["msgtype"] = "textcard"
		payload["textcard"] = map[string]string{
			"title":       msg.Title,
			"description": SafeWeChatWorkCardDescription(msg.Content),
			"url":         msg.Link,
			"btntxt":      "查看详情",
		}
		delete(payload, "text")
	}
	return s.postWeChatWorkJSON(ctx, endpoint, payload, "发送企业微信应用消息")
}

func (s *Sender) SendWeChatWorkAppNews(ctx context.Context, cfg gcfg.WeChatWorkAppNotificationConfig, toUser string, articles []WeChatWorkArticle) error {
	if len(articles) == 0 {
		return fmt.Errorf("企业微信图文消息不能为空")
	}
	corpID := strings.TrimSpace(cfg.CorpID)
	secret := strings.TrimSpace(cfg.Secret)
	agentID, err := strconv.Atoi(strings.TrimSpace(cfg.AgentID))
	if corpID == "" || secret == "" || agentID == 0 || err != nil {
		return fmt.Errorf("企业微信应用企业ID、Secret 或 AgentId 未配置")
	}
	token, err := s.wechatWorkAccessToken(ctx, cfg, corpID, secret)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/cgi-bin/message/send?access_token=%s", wechatWorkAPIBase(cfg), url.QueryEscape(token))
	return s.postWeChatWorkJSON(ctx, endpoint, map[string]any{
		"touser":  strings.TrimSpace(toUser),
		"msgtype": "news",
		"agentid": agentID,
		"news":    map[string]any{"articles": articles},
	}, "发送企业微信图文消息")
}

func (s *Sender) ReplaceWeChatWorkAppMenu(ctx context.Context, cfg gcfg.WeChatWorkAppNotificationConfig, menu any) error {
	corpID := strings.TrimSpace(cfg.CorpID)
	secret := strings.TrimSpace(cfg.Secret)
	agentID := strings.TrimSpace(cfg.AgentID)
	if corpID == "" || secret == "" || agentID == "" {
		return fmt.Errorf("企业微信应用企业ID、Secret 或 AgentId 未配置")
	}
	token, err := s.wechatWorkAccessToken(ctx, cfg, corpID, secret)
	if err != nil {
		return err
	}
	base := wechatWorkAPIBase(cfg)
	query := "access_token=" + url.QueryEscape(token) + "&agentid=" + url.QueryEscape(agentID)
	if err := s.getWeChatWorkJSON(ctx, base+"/cgi-bin/menu/delete?"+query, "删除企业微信应用菜单"); err != nil {
		return err
	}
	return s.postWeChatWorkJSON(ctx, base+"/cgi-bin/menu/create?"+query, menu, "创建企业微信应用菜单")
}

func (s *Sender) wechatWorkAccessToken(ctx context.Context, cfg gcfg.WeChatWorkAppNotificationConfig, corpID, secret string) (string, error) {
	cacheKey := wechatWorkAPIBase(cfg) + "|" + corpID + "|" + secret
	s.wecomTokenMu.Lock()
	if s.wecomTokens == nil {
		s.wecomTokens = make(map[string]wecomTokenEntry)
	}
	if entry, ok := s.wecomTokens[cacheKey]; ok && time.Now().Before(entry.expiresAt) && entry.token != "" {
		s.wecomTokenMu.Unlock()
		return entry.token, nil
	}
	s.wecomTokenMu.Unlock()

	endpoint := fmt.Sprintf("%s/cgi-bin/gettoken?corpid=%s&corpsecret=%s", wechatWorkAPIBase(cfg), url.QueryEscape(corpID), url.QueryEscape(secret))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Hexgate")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("获取企业微信 access_token HTTP %d", resp.StatusCode)
	}
	if result.ErrCode != 0 {
		return "", fmt.Errorf("获取企业微信 access_token 失败: %s", result.ErrMsg)
	}
	if strings.TrimSpace(result.AccessToken) == "" {
		return "", fmt.Errorf("获取企业微信 access_token 失败: 返回为空")
	}
	lifetime := result.ExpiresIn
	if lifetime <= 0 {
		lifetime = 7200
	}
	skew := lifetime / 10
	if skew > 120 {
		skew = 120
	}
	if ttl := lifetime - skew; ttl > 0 {
		s.wecomTokenMu.Lock()
		if s.wecomTokens == nil {
			s.wecomTokens = make(map[string]wecomTokenEntry)
		}
		s.wecomTokens[cacheKey] = wecomTokenEntry{
			token:     result.AccessToken,
			expiresAt: time.Now().Add(time.Duration(ttl) * time.Second),
		}
		s.wecomTokenMu.Unlock()
	}
	return result.AccessToken, nil
}

func (s *Sender) postWeChatWorkJSON(ctx context.Context, endpoint string, payload any, action string) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Hexgate")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var result struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s HTTP %d", action, resp.StatusCode)
	}
	if result.ErrCode != 0 {
		return fmt.Errorf("%s失败: %s", action, result.ErrMsg)
	}
	return nil
}

func (s *Sender) getWeChatWorkJSON(ctx context.Context, endpoint, action string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Hexgate")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var result struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s HTTP %d", action, resp.StatusCode)
	}
	if result.ErrCode != 0 {
		return fmt.Errorf("%s失败: %s", action, result.ErrMsg)
	}
	return nil
}

func wechatWorkAPIBase(cfg gcfg.WeChatWorkAppNotificationConfig) string {
	if base := strings.TrimSpace(cfg.ProxyURL); base != "" {
		return strings.TrimRight(base, "/")
	}
	return "https://qyapi.weixin.qq.com"
}

func wechatWorkToUser(users string) string {
	fields := strings.FieldsFunc(users, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '；' || r == '\n' || r == '\r' || r == '\t' || r == ' '
	})
	var cleaned []string
	for _, field := range fields {
		if item := strings.TrimSpace(field); item != "" {
			cleaned = append(cleaned, item)
		}
	}
	return strings.Join(cleaned, "|")
}

func (s *Sender) postJSON(ctx context.Context, endpoint string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.postRawJSON(ctx, endpoint, body)
}

func (s *Sender) postRawJSON(ctx context.Context, endpoint string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Hexgate")

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func renderWebhookBody(tpl string, msg Message, timestamp string) ([]byte, error) {
	values := map[string]string{
		"source":    "hexgate",
		"title":     msg.Title,
		"content":   msg.Content,
		"body":      msg.Content,
		"image":     msg.Image,
		"icon":      msg.Icon,
		"timestamp": timestamp,
	}
	rendered := tpl
	for key, value := range values {
		rendered = strings.ReplaceAll(rendered, "{{"+key+"}}", jsonStringContent(value))
	}
	var decoded any
	if err := json.Unmarshal([]byte(rendered), &decoded); err != nil {
		return nil, fmt.Errorf("Webhook Body 模板渲染后不是有效 JSON: %w", err)
	}
	return []byte(rendered), nil
}

func jsonStringContent(value string) string {
	encoded, _ := json.Marshal(value)
	if len(encoded) < 2 {
		return ""
	}
	return string(encoded[1 : len(encoded)-1])
}
