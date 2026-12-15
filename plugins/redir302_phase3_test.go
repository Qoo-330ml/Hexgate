package plugins

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestDetailPagePreheatDebouncesAndWarmsCache(t *testing.T) {
	var resolveCalls atomic.Int32
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaSources":[{"Id":"ms1","Path":"http://127.0.0.1:2083/strm/api/302?pickcode=pc_detail_1"}]}`))
	}))
	defer embySrv.Close()

	r := &Redir302{
		logger:               zap.NewNop(),
		CacheTTL:             300,
		PlaybackPreheat:      true,
		DetailPreheat:        true,
		DetailPreheatDelayMs: 120,
		EmbyURL:              embySrv.URL,
		EmbyAPIKey:           "secret-key",
		EmbyUserID:           "admin-1",
		StandardSTRMHost:     "127.0.0.1:2083",
		driverEntries: []*driverEntry{
			{
				name:       "main-115",
				configName: "main-115",
				resolveStreamFunc: func(_ context.Context, req vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
					resolveCalls.Add(1)
					return &vfsplugin.StreamResolution{
						URL:        "https://cdn.115.example/video.mkv?t=" + "4102444800",
						FileName:   "Demo.Movie.2026.mkv",
						Account:    "main-115",
						DriverType: "cookie",
					}, nil
				},
			},
		},
	}
	defer r.Cleanup()

	next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		return nil
	})

	// 连续快速触发 3 次详情页请求（间隔 20ms < 120ms 防抖），应合并为 1 次预热
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "http://emby.local/emby/Users/u1/Items/8899", nil)
		req.RemoteAddr = "10.0.0.5:12345"
		req.Header.Set("User-Agent", "Infuse/8.0")
		rec := httptest.NewRecorder()
		if err := r.ServeHTTP(rec, req, next); err != nil {
			t.Fatalf("ServeHTTP failed: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if resolveCalls.Load() > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if got := resolveCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 debounced preheat resolve, got %d", got)
	}

	// 验证活跃直链缓存可被 /admin/direct-cache 查询并脱敏展示
	listReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:2083/admin/direct-cache", nil)
	listReq.RemoteAddr = "127.0.0.1:54321"
	listRec := httptest.NewRecorder()
	if err := r.ServeHTTP(listRec, listReq, next); err != nil {
		t.Fatalf("GET /admin/direct-cache failed: %v", err)
	}
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", listRec.Code, listRec.Body.String())
	}
	var payload struct {
		Count                int               `json:"count"`
		Items                []DirectCacheItem `json:"items"`
		DetailPreheatEnabled bool              `json:"detail_preheat_enabled"`
		DetailPreheatDelayMs int               `json:"detail_preheat_delay_ms"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response failed: %v", err)
	}
	if payload.Count != 1 || len(payload.Items) != 1 {
		t.Fatalf("expected 1 cached item, got count=%d items=%+v", payload.Count, payload.Items)
	}
	if payload.Items[0].FileName != "Demo.Movie.2026.mkv" || payload.Items[0].PickCode != "pc_detail_1" || payload.Items[0].CDNHost != "cdn.115.example" {
		t.Fatalf("unexpected direct cache item: %+v", payload.Items[0])
	}
	if !payload.DetailPreheatEnabled || payload.DetailPreheatDelayMs != 120 {
		t.Fatalf("unexpected detail preheat metadata: enabled=%v delay=%d", payload.DetailPreheatEnabled, payload.DetailPreheatDelayMs)
	}

	// 外部 IP 访问 /admin/direct-cache 必须被 403 拦截
	extReq := httptest.NewRequest(http.MethodGet, "http://emby.local/admin/direct-cache", nil)
	extReq.RemoteAddr = "203.0.113.8:9999"
	extRec := httptest.NewRecorder()
	_ = r.ServeHTTP(extRec, extReq, next)
	if extRec.Code != http.StatusForbidden {
		t.Fatalf("external /admin/direct-cache must return 403, got %d", extRec.Code)
	}

	// 按 key 删除单条缓存
	delReq := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:2083/admin/direct-cache?key="+payload.Items[0].Key, nil)
	delReq.RemoteAddr = "127.0.0.1:54322"
	delRec := httptest.NewRecorder()
	_ = r.ServeHTTP(delRec, delReq, next)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /admin/direct-cache failed: %d", delRec.Code)
	}
	if remaining := r.listDirectCacheEntries(time.Now()); len(remaining) != 0 {
		t.Fatalf("expected 0 remaining cache items after delete, got %d", len(remaining))
	}
}
