package server

import (
	"net/http"

	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/gin-gonic/gin"
)

func getDebug115(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"enabled": store.IsDebug115Mode(),
	})
}

func setDebug115(c *gin.Context) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的请求参数"})
		return
	}

	store.SetDebug115Mode(req.Enabled)
	if client, err := pluginhost.Default().EnsureClient(c.Request.Context(), "115"); err == nil {
		_, _ = client.ExecutePluginAction(c.Request.Context(), "debug_mode", map[string]any{"enabled": req.Enabled})
	}

	if req.Enabled {
		hexlog.New("info", "system", "debug.115_enabled").
			Narrative("已开启 115 接口调试模式，后续将详细记录全部 115 API 请求").
			Group("调试", hexlog.F("状态", "已开启")).
			Emit(store)
	} else {
		hexlog.New("info", "system", "debug.115_disabled").
			Narrative("已关闭 115 接口调试模式").
			Group("调试", hexlog.F("状态", "已关闭")).
			Emit(store)
	}

	c.JSON(http.StatusOK, gin.H{
		"enabled": store.IsDebug115Mode(),
	})
}
