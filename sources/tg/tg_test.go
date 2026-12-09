package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestTGPublicChannelParsingAndFeed(t *testing.T) {
	sampleHTML := `<html><body>
<div class="tgme_widget_message_wrap js-widget_message_wrap">
  <div class="tgme_widget_message" data-post="demo_4k/1024">
    <div class="tgme_widget_message_text js-message_text">
      名称：庆余年 第二季 S02E01-E05 2160p HDR10+<br/>
      TMDB: 95555 | 豆瓣: 34937650<br/>
      115网盘: <a href="https://115cdn.com/s/sw3demo888?password=ab12">https://115cdn.com/s/sw3demo888?password=ab12</a><br/>
      夸克网盘: <a href="https://pan.quark.cn/s/9876543210ab">https://pan.quark.cn/s/9876543210ab</a> 提取码: qk99
    </div>
    <time datetime="2026-11-12T08:30:00+00:00"></time>
  </div>
</div>
</body></html>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/demo_4k" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sampleHTML))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	plug := &TGSourcePlugin{}
	inst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "tg-test",
		Name:    "TG Demo",
		Type:    "tg",
		BaseURL: srv.URL,
		Extra:   map[string]any{"channels": "https://t.me/s/demo_4k"},
	})
	if err != nil {
		t.Fatalf("build instance: %v", err)
	}
	res, err := inst.(vfsplugin.SourceFeeder).FetchFeed(context.Background(), vfsplugin.SourceFeedRequest{Limit: 10})
	if err != nil {
		t.Fatalf("fetch feed: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 items (115 + quark), got %d", len(res.Items))
	}
	for _, it := range res.Items {
		if it.TMDBID != 95555 || it.DoubanID != "34937650" {
			t.Fatalf("expected TMDB/Douban extracted, got %+v", it)
		}
		if it.Provider == "115" && it.ReceiveCode != "ab12" {
			t.Fatalf("expected 115 receive_code ab12, got %q", it.ReceiveCode)
		}
	}
}
