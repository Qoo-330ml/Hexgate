package notification

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestArrivalCoalescerMergesEpisodesAndFallsBackForHugeBatch(t *testing.T) {
	var mu sync.Mutex
	var sent []Message
	c := NewArrivalCoalescer(20*time.Millisecond, 60*time.Millisecond, func(msg Message) {
		mu.Lock()
		sent = append(sent, msg)
		mu.Unlock()
	})

	c.Add(ArrivalItem{Key: "tv:100", Title: "三体", Episode: "S01E01"})
	c.Add(ArrivalItem{Key: "tv:100", Title: "三体", Episode: "S01E02"})
	c.Add(ArrivalItem{Key: "tv:100", Title: "三体", Episode: "S01E03"})
	c.FlushNow()

	mu.Lock()
	if len(sent) != 1 {
		t.Fatalf("expected 1 coalesced message, got %d", len(sent))
	}
	if !strings.Contains(sent[0].Title, "三体") || !strings.Contains(sent[0].Content, "新增 3 集") {
		t.Fatalf("unexpected coalesced message: %+v", sent[0])
	}
	sent = nil
	mu.Unlock()

	var huge []ArrivalItem
	for i := 0; i < 205; i++ {
		huge = append(huge, ArrivalItem{Key: "tv:huge", Title: "Batch", Episode: "E01"})
	}
	c.Add(huge...)
	time.Sleep(30 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 || !strings.Contains(sent[0].Title, "汇总") {
		t.Fatalf("expected batch summary message, got %+v", sent)
	}
}

func TestSafeWeChatWorkCardDescriptionStaysWithin512Bytes(t *testing.T) {
	longText := strings.Repeat("这是一段带有 <&> 特殊字符的中文剧集描述信息\n", 30)
	card := SafeWeChatWorkCardDescription(longText)
	if len(card) > 512 {
		t.Fatalf("card length = %d, want <= 512", len(card))
	}
	if !strings.Contains(card, "&lt;&amp;&gt;") {
		t.Fatalf("expected HTML entities to be escaped, got %q", card)
	}
	if !strings.HasSuffix(card, "</div>") {
		t.Fatalf("card must end cleanly with </div>, got %q", card)
	}
}

func TestRedactSensitiveShareSecrets(t *testing.T) {
	raw := "转存 https://115.com/s/sw3abc123?password=9x8y 提取码：a1b2 或 magnet:?xt=urn:btih:deadbeef123456"
	clean := RedactSensitiveShareSecrets(raw)
	if strings.Contains(clean, "sw3abc123") || strings.Contains(clean, "9x8y") || strings.Contains(clean, "a1b2") || strings.Contains(clean, "deadbeef") {
		t.Fatalf("secrets were not redacted: %q", clean)
	}
}

func TestSendWeChatWorkAppCachesTokenAndSendsTextCard(t *testing.T) {
	var tokenCalls atomic.Int32
	var gotPayload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			tokenCalls.Add(1)
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"tok-cached","expires_in":7200}`))
		case "/cgi-bin/message/send":
			_ = json.NewDecoder(r.Body).Decode(&gotPayload)
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sender := NewSender()
	cfg := gcfg.NotificationConfig{
		Enabled: true,
		WeChatWorkApps: []gcfg.WeChatWorkAppNotificationConfig{{
			Enabled:  true,
			CorpID:   "c1",
			AgentID:  "1001",
			Secret:   "s1",
			ProxyURL: srv.URL,
		}},
	}
	for i := 0; i < 2; i++ {
		err := sender.Send(context.Background(), cfg, Message{
			Title:   "测试卡片",
			Content: "第一行 <ok>\n第二行",
			Link:    "https://emby.example.com/item/1",
		})
		if err != nil {
			t.Fatalf("Send() #%d error = %v", i+1, err)
		}
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls = %d, want 1 (cached)", tokenCalls.Load())
	}
	if gotPayload["msgtype"] != "textcard" {
		t.Fatalf("msgtype = %v, want textcard", gotPayload["msgtype"])
	}
}
