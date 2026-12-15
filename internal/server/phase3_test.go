package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func setupPhase3ServerTest(t *testing.T) (string, *database.Store, func()) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	tmpDir := t.TempDir()
	prevCfgPath := configPath
	prevStore := store
	prevLogger := logger

	configPath = filepath.Join(tmpDir, "config.yaml")
	logger = zap.NewNop().Sugar()
	st, err := database.InitStore(database.Config{DBPath: filepath.Join(tmpDir, "hexgate.db")}, logger)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	store = st

	cfg := &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			CacheTTL: 300,
			MainCookies: []gcfg.CookieEntry{
				{Name: "main-115", Enabled: true, Cookie: "UID=10086_A1_111; CID=abc; SEID=xyz"},
			},
		},
		Strm: gcfg.StrmConfig{
			Tasks: []gcfg.StrmTask{
				{Name: "Movies", Enabled: true, Path: "/Movies", DriverName: "main-115"},
			},
			LifeEvents: gcfg.StrmLifeEventsConfig{
				Enabled:             false,
				PollIntervalSeconds: 15,
				ErrorBackoffSeconds: 30,
				InitMode:            "latest",
			},
		},
	}
	if err := gcfg.Save(configPath, cfg); err != nil {
		t.Fatalf("gcfg.Save failed: %v", err)
	}

	cleanup := func() {
		_ = st.Close()
		configPath = prevCfgPath
		store = prevStore
		logger = prevLogger
	}
	return configPath, st, cleanup
}

func TestPhase3BindingGenerationReconcileAndFence(t *testing.T) {
	_, st, cleanup := setupPhase3ServerTest(t)
	defer cleanup()

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		t.Fatalf("Load config failed: %v", err)
	}

	// 1. 首次建立基线，高水位=1
	bumped, hw := reconcile115BindingGenerations(cfg)
	if len(bumped) != 0 || hw != 1 {
		t.Fatalf("initial reconcile should not bump: bumped=%v hw=%d", bumped, hw)
	}
	if err := st.SetPathPickCode("/Movies/a.mkv", "pc_old"); err != nil {
		t.Fatalf("SetPathPickCode failed: %v", err)
	}
	_ = st.StrmLifeEvents.UpsertState(st.DB, &database.StrmLifeEventState{
		AccountKey:        "main-115",
		BindingGeneration: 1,
		Cursor:            "8888",
		InitMode:          "latest",
	})

	// 2. 同 UID 刷新 Cookie (CID/SEID 变化)，不应误判为换号
	cfg.Cookies.MainCookies[0].Cookie = "UID=10086_A1_222; CID=newcid; SEID=newseid"
	bumped, hw = reconcile115BindingGenerations(cfg)
	if len(bumped) != 0 || hw != 1 {
		t.Fatalf("same UID cookie refresh should not bump: bumped=%v hw=%d", bumped, hw)
	}

	// 3. 换绑到新 UID，应自动推进高水位至 2、清理旧 PickCode 并清空生活事件游标
	cfg.Cookies.MainCookies[0].Cookie = "UID=99999_A1_333; CID=other; SEID=other"
	bumped, hw = reconcile115BindingGenerations(cfg)
	if len(bumped) == 0 || hw < 2 {
		t.Fatalf("account rebind should bump generation: bumped=%v hw=%d", bumped, hw)
	}
	if pc, err := st.GetPickCodeByPath("/Movies/a.mkv"); err == nil || pc != "" {
		t.Fatalf("stale pickcode should be purged after rebind, got %q err=%v", pc, err)
	}
	lifeSt, err := st.StrmLifeEvents.GetState(st.DB, "main-115")
	if err != nil || lifeSt.Cursor != "" || lifeSt.BindingGeneration < 2 {
		t.Fatalf("life event cursor should be reset on rebind: state=%+v err=%v", lifeSt, err)
	}
}

func TestPhase3DirectCacheAndLifeEventsHTTP(t *testing.T) {
	_, st, cleanup := setupPhase3ServerTest(t)
	defer cleanup()

	var mu sync.Mutex
	mockItems := map[string]directCacheItemView{
		"__pickcode:pc1|ua=Infuse/8": {
			Key:             "__pickcode:pc1|ua=Infuse/8",
			FileName:        "Inception.2010.mkv",
			Source:          "pickcode:pc1",
			PickCode:        "pc1",
			UserAgent:       "Infuse/8",
			DriverName:      "main-115",
			DriverType:      "cookie",
			AccountName:     "main-115",
			CDNHost:         "cdn1.115.example",
			CreatedAt:       time.Now().Add(-10 * time.Second),
			ExpiresAt:       time.Now().Add(5 * time.Minute),
			TTLRemainingSec: 300,
		},
		"Movies/Interstellar.mkv|ua=SenPlayer/6": {
			Key:             "Movies/Interstellar.mkv|ua=SenPlayer/6",
			FileName:        "Interstellar.2014.mkv",
			Source:          "Movies/Interstellar.mkv",
			UserAgent:       "SenPlayer/6",
			DriverName:      "main-115",
			DriverType:      "open",
			AccountName:     "main-115",
			CDNHost:         "cdn2.115.example",
			CreatedAt:       time.Now(),
			ExpiresAt:       time.Now().Add(10 * time.Minute),
			TTLRemainingSec: 600,
		},
	}

	mockRedir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/admin/direct-cache" {
			http.NotFound(w, req)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch req.Method {
		case http.MethodGet:
			list := make([]directCacheItemView, 0, len(mockItems))
			for _, it := range mockItems {
				list = append(list, it)
			}
			_ = json.NewEncoder(w).Encode(redir302DirectCacheResp{
				Count:                len(list),
				Items:                list,
				CacheTTL:             300,
				PlaybackPreheat:      true,
				DetailPreheatEnabled: true,
				DetailPreheatDelayMs: 800,
			})
		case http.MethodDelete:
			k := req.URL.Query().Get("key")
			removed := 0
			if k != "" {
				if _, ok := mockItems[k]; ok {
					delete(mockItems, k)
					removed = 1
				}
			} else {
				removed = len(mockItems)
				mockItems = map[string]directCacheItemView{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "removed": removed})
		}
	}))
	defer mockRedir.Close()

	restoreEndpoints := setRedir302AdminEndpointsForTest([]string{mockRedir.URL})
	defer restoreEndpoints()

	router := gin.New()
	router.GET("/api/playback/direct-cache", getPlaybackDirectCacheHandler)
	router.DELETE("/api/playback/direct-cache", deletePlaybackDirectCacheHandler)
	router.DELETE("/api/playback/direct-cache/*key", deletePlaybackDirectCacheHandler)
	router.GET("/api/115/binding-generations", get115BindingGenerationsHandler)
	router.GET("/api/strm/life-events/status", getStrmLifeEventsStatusHandler)
	router.POST("/api/strm/life-events/reset", resetStrmLifeEventsCursorHandler)

	// 1. 查询全部活跃直链缓存
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/playback/direct-cache", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET direct-cache expected 200, got %d", w.Code)
	}
	var listResp struct {
		Available bool                  `json:"available"`
		Count     int                   `json:"count"`
		Items     []directCacheItemView `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal direct-cache failed: %v", err)
	}
	if !listResp.Available || listResp.Count != 2 {
		t.Fatalf("expected available=true count=2, got %+v", listResp)
	}

	// 2. 按关键字筛选
	wSearch := httptest.NewRecorder()
	router.ServeHTTP(wSearch, httptest.NewRequest(http.MethodGet, "/api/playback/direct-cache?q=inception", nil))
	var searchResp struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(wSearch.Body.Bytes(), &searchResp)
	if searchResp.Count != 1 {
		t.Fatalf("expected search count=1, got %d", searchResp.Count)
	}

	// 3. 删除单条（带斜杠的 path key）
	wDelOne := httptest.NewRecorder()
	router.ServeHTTP(wDelOne, httptest.NewRequest(http.MethodDelete, "/api/playback/direct-cache?key=Movies/Interstellar.mkv|ua=SenPlayer/6", nil))
	if wDelOne.Code != http.StatusOK {
		t.Fatalf("DELETE single direct-cache expected 200, got %d", wDelOne.Code)
	}

	// 4. 清空全部
	wDelAll := httptest.NewRecorder()
	router.ServeHTTP(wDelAll, httptest.NewRequest(http.MethodDelete, "/api/playback/direct-cache", nil))
	if wDelAll.Code != http.StatusOK {
		t.Fatalf("DELETE all direct-cache expected 200, got %d", wDelAll.Code)
	}
	mu.Lock()
	left := len(mockItems)
	mu.Unlock()
	if left != 0 {
		t.Fatalf("expected 0 items after clear all, got %d", left)
	}

	// 5. 检查生活事件状态与重置游标
	_ = st.StrmLifeEvents.UpsertState(st.DB, &database.StrmLifeEventState{
		AccountKey: "main-115", BindingGeneration: 1, Cursor: "12345", InitMode: "latest",
	})
	wLife := httptest.NewRecorder()
	router.ServeHTTP(wLife, httptest.NewRequest(http.MethodGet, "/api/strm/life-events/status", nil))
	if wLife.Code != http.StatusOK || !strings.Contains(wLife.Body.String(), "12345") {
		t.Fatalf("unexpected life-events status: %d %s", wLife.Code, wLife.Body.String())
	}

	wReset := httptest.NewRecorder()
	router.ServeHTTP(wReset, httptest.NewRequest(http.MethodPost, "/api/strm/life-events/reset", strings.NewReader(`{"account_key":"main-115"}`)))
	if wReset.Code != http.StatusOK {
		t.Fatalf("POST life-events reset expected 200, got %d", wReset.Code)
	}
}
