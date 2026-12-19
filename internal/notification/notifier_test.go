package notification

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestSendWebhookIncludesTitleContentAndImage(t *testing.T) {
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "webhook",
		Webhooks: []gcfg.WebhookNotificationConfig{{
			Name:    "测试 Webhook",
			Enabled: true,
			URL:     srv.URL,
		}},
	}
	err := NewSender().Send(context.Background(), cfg, Message{
		Title:   "标题",
		Content: "内容",
		Image:   "https://example.com/image.jpg",
	})
	if err != nil {
		t.Fatalf("send webhook: %v", err)
	}
	if payload["title"] != "标题" || payload["content"] != "内容" || payload["image"] != "https://example.com/image.jpg" {
		t.Fatalf("unexpected payload: %#v", payload)
	}
}

func TestSendWebhookUsesCustomBodyTemplate(t *testing.T) {
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "webhook",
		Webhooks: []gcfg.WebhookNotificationConfig{{
			Name:    "自定义 Webhook",
			Enabled: true,
			URL:     srv.URL,
			Body:    `{"msgtype":"text","text":{"content":"{{title}}\n{{content}}"},"pic":"{{image}}","icon":"{{icon}}","source":"{{source}}"}`,
		}},
	}
	err := NewSender().Send(context.Background(), cfg, Message{
		Title:   `标题"一"`,
		Content: "第一行\n第二行",
		Image:   "https://example.com/image.jpg",
		Icon:    "https://example.com/icons.png",
	})
	if err != nil {
		t.Fatalf("send webhook: %v", err)
	}
	text, ok := payload["text"].(map[string]any)
	if !ok {
		t.Fatalf("text payload missing: %#v", payload)
	}
	if text["content"] != "标题\"一\"\n第一行\n第二行" || payload["pic"] != "https://example.com/image.jpg" || payload["icon"] != "https://example.com/icons.png" || payload["source"] != "hexgate" {
		t.Fatalf("unexpected payload: %#v", payload)
	}
}

func TestSendBarkUsesImageField(t *testing.T) {
	var payload map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bark" {
			t.Fatalf("path = %s, want /bark", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "bark",
		Barks: []gcfg.BarkNotificationConfig{{
			Name:    "测试 Bark",
			Enabled: true,
			URL:     srv.URL + "/bark",
		}},
	}
	err := NewSender().Send(context.Background(), cfg, Message{
		Title:   "标题",
		Content: "内容",
		Image:   "https://example.com/poster.png",
		Icon:    "https://example.com/icons.png",
	})
	if err != nil {
		t.Fatalf("send bark: %v", err)
	}
	if payload["title"] != "标题" || payload["body"] != "内容" || payload["image"] != "https://example.com/poster.png" || payload["icon"] != "https://example.com/icons.png" {
		t.Fatalf("unexpected payload: %#v", payload)
	}
}

func TestSendServerChanUsesUIDSendKeyAndMessageFields(t *testing.T) {
	var payload map[string]string
	var path string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sender := NewSender()
	sender.client.Transport = redirectTransport(t, srv.URL)
	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "serverchan",
		ServerChans: []gcfg.ServerChanNotificationConfig{{
			Name:    "测试 Server 酱",
			Enabled: true,
			UID:     "uid123",
			SendKey: "key123",
			Tags:    "Hexgate|测试",
			Short:   "短消息",
		}},
	}
	err := sender.Send(context.Background(), cfg, Message{
		Title:   "标题",
		Content: "内容",
	})
	if err != nil {
		t.Fatalf("send serverchan: %v", err)
	}
	if path != "/send/key123.send" {
		t.Fatalf("path = %s, want /send/key123.send", path)
	}
	if payload["title"] != "标题" || payload["desp"] != "内容" || payload["tags"] != "Hexgate|测试" || payload["short"] != "短消息" {
		t.Fatalf("unexpected payload: %#v", payload)
	}
}

func TestSendServerChanAppendsImageAsMarkdown(t *testing.T) {
	var payload map[string]string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sender := NewSender()
	sender.client.Transport = redirectTransport(t, srv.URL)
	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "serverchan",
		ServerChans: []gcfg.ServerChanNotificationConfig{{
			Enabled: true,
			UID:     "uid123",
			SendKey: "key123",
		}},
	}
	if err := sender.Send(context.Background(), cfg, Message{
		Title:   "标题",
		Content: "内容",
		Image:   "https://example.com/poster.jpg",
	}); err != nil {
		t.Fatalf("send serverchan: %v", err)
	}

	want := "内容\n\n![](https://example.com/poster.jpg)"
	if payload["desp"] != want {
		t.Fatalf("desp = %q, want %q", payload["desp"], want)
	}
}

func TestSendWeChatWorkAppUsesAccessTokenAndMessageFields(t *testing.T) {
	var tokenPath string
	var sendPath string
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			tokenPath = r.URL.String()
			if r.URL.Query().Get("corpid") != "corp123" || r.URL.Query().Get("corpsecret") != "secret123" {
				t.Fatalf("unexpected token query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"token123"}`))
		case "/cgi-bin/message/send":
			sendPath = r.URL.String()
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode payload: %v", err)
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "wechat_work_app",
		WeChatWorkApps: []gcfg.WeChatWorkAppNotificationConfig{{
			Name:       "企业微信应用",
			Enabled:    true,
			CorpID:     "corp123",
			AgentID:    "1000005",
			Secret:     "secret123",
			ProxyURL:   srv.URL,
			AdminUsers: "zhangsan,lisi\nwangwu",
		}},
	}
	err := NewSender().Send(context.Background(), cfg, Message{
		Title:   "标题",
		Content: "内容",
	})
	if err != nil {
		t.Fatalf("send wechat work app: %v", err)
	}
	if tokenPath == "" || sendPath != "/cgi-bin/message/send?access_token=token123" {
		t.Fatalf("unexpected paths: token=%q send=%q", tokenPath, sendPath)
	}
	if payload["touser"] != "zhangsan|lisi|wangwu" || payload["agentid"] != float64(1000005) || payload["msgtype"] != "text" {
		t.Fatalf("unexpected payload: %#v", payload)
	}
	text, ok := payload["text"].(map[string]any)
	if !ok || text["content"] != "标题\n\n内容" {
		t.Fatalf("unexpected text payload: %#v", payload)
	}
}

func TestSendWeChatWorkAppUsesNewsWhenImageIsPresent(t *testing.T) {
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"token123"}`))
		case "/cgi-bin/message/send":
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode payload: %v", err)
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "wechat_work_app",
		WeChatWorkApps: []gcfg.WeChatWorkAppNotificationConfig{{
			Name:     "企业微信应用",
			Enabled:  true,
			CorpID:   "corp123",
			AgentID:  "1000005",
			Secret:   "secret123",
			ProxyURL: srv.URL,
		}},
	}
	err := NewSender().Send(context.Background(), cfg, Message{
		Title:   "标题",
		Content: "内容",
		Image:   "https://example.com/poster.jpg",
	})
	if err != nil {
		t.Fatalf("send wechat work app: %v", err)
	}
	if payload["msgtype"] != "news" {
		t.Fatalf("msgtype = %v, want news; payload=%#v", payload["msgtype"], payload)
	}
	if _, ok := payload["text"]; ok {
		t.Fatalf("text payload should be omitted when sending news: %#v", payload)
	}
	news, ok := payload["news"].(map[string]any)
	if !ok {
		t.Fatalf("missing news payload: %#v", payload)
	}
	articles, ok := news["articles"].([]any)
	if !ok || len(articles) != 1 {
		t.Fatalf("unexpected articles: %#v", news["articles"])
	}
	article, ok := articles[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected article: %#v", articles[0])
	}
	if article["title"] != "标题" || article["description"] != "内容" || article["url"] != "https://example.com/poster.jpg" || article["picurl"] != "https://example.com/poster.jpg" {
		t.Fatalf("unexpected article payload: %#v", article)
	}
}

func TestSendWeChatWorkAppDefaultsToAllUsers(t *testing.T) {
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cgi-bin/gettoken" {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"token123"}`))
			return
		}
		if r.URL.Path == "/cgi-bin/message/send" {
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode payload: %v", err)
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
			return
		}
		t.Fatalf("unexpected path: %s", r.URL.Path)
	}))
	defer srv.Close()

	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "wechat_work_app",
		WeChatWorkApps: []gcfg.WeChatWorkAppNotificationConfig{{
			Name:     "企业微信应用",
			Enabled:  true,
			CorpID:   "corp123",
			AgentID:  "1000005",
			Secret:   "secret123",
			ProxyURL: srv.URL,
		}},
	}
	err := NewSender().Send(context.Background(), cfg, Message{Title: "标题", Content: "内容"})
	if err != nil {
		t.Fatalf("send wechat work app: %v", err)
	}
	if payload["touser"] != "@all" {
		t.Fatalf("touser = %v, want @all", payload["touser"])
	}
}

func TestReplaceWeChatWorkAppMenuDeletesBeforeCreate(t *testing.T) {
	var calls []string
	var menu map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"token123"}`))
		case "/cgi-bin/menu/delete":
			if r.URL.Query().Get("agentid") != "1000005" {
				t.Fatalf("agentid = %q", r.URL.Query().Get("agentid"))
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		case "/cgi-bin/menu/create":
			if err := json.NewDecoder(r.Body).Decode(&menu); err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	cfg := gcfg.WeChatWorkAppNotificationConfig{CorpID: "corp123", AgentID: "1000005", Secret: "secret123", ProxyURL: srv.URL}
	wantMenu := map[string]any{"button": []any{map[string]any{"type": "click", "name": "帮助", "key": "help"}}}
	if err := NewSender().ReplaceWeChatWorkAppMenu(context.Background(), cfg, wantMenu); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "/cgi-bin/gettoken,/cgi-bin/menu/delete,/cgi-bin/menu/create" {
		t.Fatalf("calls = %v", calls)
	}
	if _, ok := menu["button"]; !ok {
		t.Fatalf("menu = %#v", menu)
	}
}

func TestSendSupportsMultipleTargets(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/cgi-bin/gettoken" {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"token123"}`))
			return
		}
		if r.URL.Path == "/cgi-bin/message/send" {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := gcfg.NotificationConfig{
		Enabled: true,
		Type:    "all",
		Barks: []gcfg.BarkNotificationConfig{{
			Name:    "Bark 1",
			Enabled: true,
			URL:     srv.URL + "/bark",
		}},
		Webhooks: []gcfg.WebhookNotificationConfig{
			{Name: "Webhook 1", Enabled: true, URL: srv.URL},
			{Name: "Webhook 2", Enabled: false, URL: srv.URL},
		},
		ServerChans: []gcfg.ServerChanNotificationConfig{
			{Name: "ServerChan 1", Enabled: true, UID: "uid123", SendKey: "key123"},
			{Name: "ServerChan 2", Enabled: false, UID: "uid123", SendKey: "key456"},
		},
		WeChatWorkApps: []gcfg.WeChatWorkAppNotificationConfig{
			{Name: "企业微信应用", Enabled: true, CorpID: "corp123", AgentID: "1000005", Secret: "secret123", AdminUsers: "user1", ProxyURL: srv.URL},
		},
	}
	sender := NewSender()
	sender.client.Transport = redirectTransport(t, srv.URL)
	if err := sender.Send(context.Background(), cfg, Message{Title: "标题", Content: "内容"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("calls = %d, want 5", got)
	}
}

func redirectTransport(t *testing.T, rawTarget string) http.RoundTripper {
	t.Helper()
	target, err := url.Parse(rawTarget)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target.Host)
		},
	}
}
