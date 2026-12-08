package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"

	"github.com/gin-gonic/gin"
)

// handlerJSONResult 是并发采集子处理函数结果时使用的载体，每个 goroutine 只写自己
// 的那一份，避免共享 map 带来的数据竞争。
type handlerJSONResult struct {
	payload gin.H
	err     error
}

// overviewPanelCollector 是子处理函数的采集入口，生产固定为 collectHandlerJSON；
// 抽成变量只为了在测试里注入 panic，验证并发执行不会绕过 gin.Recovery。
var overviewPanelCollector = collectHandlerJSON

// runOverviewPanel 在独立 goroutine 中执行子处理函数。因为子处理函数不在 gin 的
// Recovery 中间件调用栈上，这里必须自己兜住 panic，把它转成错误，保持“失败 → 500
// 或可选子项默认值/null”的原有语义，而不是让整个进程退出。
func runOverviewPanel(parent *gin.Context, handler gin.HandlerFunc, rawQuery string) (result handlerJSONResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = handlerJSONResult{err: fmt.Errorf("dashboard panel panic: %v", recovered)}
		}
	}()
	payload, err := overviewPanelCollector(parent, handler, rawQuery)
	return handlerJSONResult{payload: payload, err: err}
}

func getDashboardOverview(c *gin.Context) {
	// scope=system 只返回系统资源；scope=panels 返回除系统资源外的全部面板
	// （省掉一次 CPU/磁盘采样，前端系统卡片自己用 scope=system 轮询）；
	// 默认(all)保持完整响应，兼容 API 文档里的既有调用方。
	scope := c.Query("scope")
	var systemStats gin.H
	if scope != "panels" {
		systemQuery := url.Values{}
		if diskPath := c.Query("disk_path"); diskPath != "" {
			systemQuery.Set("disk_path", diskPath)
		}
		var err error
		systemStats, err = collectHandlerJSON(c, getSystemStats, systemQuery.Encode())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "加载系统统计失败"})
			return
		}
		if scope == "system" {
			c.JSON(http.StatusOK, gin.H{"system_stats": systemStats})
			return
		}
	}

	// 除 systemStats 外的子项互不依赖，并发执行以缩短总耗时。collectHandlerJSON 内部
	// Clone 父请求的副本，各子处理函数只写自己的 recorder，因此可以安全并发。
	var (
		statusResult          handlerJSONResult
		embyStatsResult       handlerJSONResult
		embyMonitorResult     handlerJSONResult
		playbackHeatmapResult handlerJSONResult
		wg                    sync.WaitGroup
	)
	run := func(handler gin.HandlerFunc, rawQuery string, target *handlerJSONResult) {
		defer wg.Done()
		*target = runOverviewPanel(c, handler, rawQuery)
	}

	wg.Add(4)
	go run(getStatus, "", &statusResult)
	go run(getEmbyStats, "", &embyStatsResult)
	go run(getEmbyMonitorStatus, "", &embyMonitorResult)
	go run(getEmbyPlaybackHeatmap, "", &playbackHeatmapResult)
	wg.Wait()

	// 错误语义与串行版本保持一致：status 优先于 embyStats，失败时返回 500 与原错误文案。
	if statusResult.err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载系统状态失败"})
		return
	}
	if embyStatsResult.err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载 Emby 统计失败"})
		return
	}

	embyMonitor := embyMonitorResult.payload
	playbackHeatmap := playbackHeatmapResult.payload
	watchCalendar := gin.H{"calendar": gin.H{"events": []any{}}}

	response := gin.H{
		"status":           statusResult.payload,
		"system_stats":     systemStats,
		"emby_stats":       embyStatsResult.payload,
		"emby_monitor":     embyMonitor,
		"watch_calendar":   watchCalendar,
		"scheduled_tasks":  listScheduledTasks(),
		"playback_heatmap": playbackHeatmap,
	}
	if scope == "panels" {
		delete(response, "system_stats")
	}
	c.JSON(http.StatusOK, response)
}

func collectHandlerJSON(parent *gin.Context, handler gin.HandlerFunc, rawQuery string) (gin.H, error) {
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	req := parent.Request.Clone(parent.Request.Context())
	req.URL.RawQuery = rawQuery
	ctx.Request = req
	handler(ctx)
	if recorder.Code >= http.StatusBadRequest {
		return nil, http.ErrAbortHandler
	}
	var out gin.H
	if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
		return nil, err
	}
	return out, nil
}
