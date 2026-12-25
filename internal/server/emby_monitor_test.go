package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/embymonitor"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestRewriteEmbyMonitorPosterURLsUsesHexgateProxy(t *testing.T) {
	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{URL: "http://192.168.1.50:8096"},
	}
	sessions := []embymonitor.SessionState{{
		PosterURL: "http://192.168.1.50:8096/Items/series-1/Images/Primary?api_key=secret",
	}}

	rewriteEmbyMonitorPosterURLs(cfg, sessions)

	if got, want := sessions[0].PosterURL, "/api/emby/monitor/poster/series-1"; got != want {
		t.Fatalf("PosterURL = %q, want %q", got, want)
	}
}

func TestRewriteEmbyMonitorPosterURLsLeavesOtherHosts(t *testing.T) {
	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{URL: "http://192.168.1.50:8096"},
	}
	sessions := []embymonitor.SessionState{{
		PosterURL: "https://cdn.example.com/poster.jpg",
	}}

	rewriteEmbyMonitorPosterURLs(cfg, sessions)

	if got, want := sessions[0].PosterURL, "https://cdn.example.com/poster.jpg"; got != want {
		t.Fatalf("PosterURL = %q, want %q", got, want)
	}
}

func TestParsePlaybackLogAccountName(t *testing.T) {
	fields := parseStructuredLogFields("播放 (Emby direct) | 来源=/video/movie.mkv | 客户端=127.0.0.1 | 115账号=guest-a")

	if got, want := firstNonEmpty(fields["115账号"], fields["驱动"]), "guest-a"; got != want {
		t.Fatalf("account = %q, want %q", got, want)
	}
}

func TestPlaybackHeatmapMultiSourceDedupeAndClearLogsPersistence(t *testing.T) {
	setupHeatmapTestDB(t, 0)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/emby/monitor/heatmap", getEmbyPlaybackHeatmap)
	router.DELETE("/api/logs", clearLogs)

	fetchHeatmap := func() embyHeatmapPayload {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/emby/monitor/heatmap", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("heatmap status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var payload embyHeatmapPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal heatmap: %v", err)
		}
		return payload
	}

	// 1. 初始为空并预热缓存
	initial := fetchHeatmap()
	if initial.Total != 0 || len(initial.Points) != 84 {
		t.Fatalf("initial heatmap = total:%d points:%d, want total:0 points:84", initial.Total, len(initial.Points))
	}

	// 2. Emby Webhook 收到播放开始 -> 应立即计数 +1 并失效缓存
	now := time.Now()
	recordEmbyWebhookPlaybackStat(&gcfg.Config{}, map[string]any{
		"User":    map[string]any{"Id": "u-1"},
		"Item":    map[string]any{"Id": "item-99", "Path": "/media/Movies/Dune.mkv"},
		"Session": map[string]any{"Id": "sess-99", "RemoteEndPoint": "10.1.2.3"},
	}, now)

	afterWebhook := fetchHeatmap()
	if afterWebhook.Total != 1 || afterWebhook.MaxCount != 1 {
		t.Fatalf("after webhook heatmap = total:%d max:%d, want 1/1", afterWebhook.Total, afterWebhook.MaxCount)
	}

	// 3. 几秒后 Emby 播放监控轮询到同一会话 -> 应去重不重复计数
	recordEmbyPlaybackSession("start", embymonitor.SessionState{
		SessionID: "sess-99",
		UserID:    "u-1",
		ItemID:    "item-99",
		Media:     "Dune",
		Source:    "/115/Movies/Dune.mkv",
		IP:        "10.1.2.3",
		StartedAt: now.Add(3 * time.Second),
	})

	afterMonitor := fetchHeatmap()
	if afterMonitor.Total != 1 {
		t.Fatalf("after duplicate monitor session total = %d, want 1", afterMonitor.Total)
	}

	// 4. 播放另一部片 -> 应计为 2
	recordEmbyPlaybackSession("start", embymonitor.SessionState{
		SessionID: "sess-100",
		UserID:    "u-1",
		ItemID:    "item-100",
		Media:     "Arrival",
		Source:    "/115/Movies/Arrival.mkv",
		IP:        "10.1.2.3",
		StartedAt: now.Add(5 * time.Second),
	})

	afterSecond := fetchHeatmap()
	if afterSecond.Total != 2 || afterSecond.MaxCount != 2 {
		t.Fatalf("after second movie heatmap = total:%d max:%d, want 2/2", afterSecond.Total, afterSecond.MaxCount)
	}

	// 5. 清空系统日志不影响热力图数据
	clearRec := httptest.NewRecorder()
	router.ServeHTTP(clearRec, httptest.NewRequest(http.MethodDelete, "/api/logs", nil))
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clearLogs status = %d", clearRec.Code)
	}
	afterClear := fetchHeatmap()
	if afterClear.Total != 2 {
		t.Fatalf("after clearLogs total = %d, want 2", afterClear.Total)
	}
}
