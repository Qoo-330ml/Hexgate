package server

import (
	"net/http"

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

	if req.Enabled {
		store.LogSystem("info", "server", "115 debug 模式已开启，将记录所有 115 API 请求")
	} else {
		store.LogSystem("info", "server", "115 debug 模式已关闭")
	}

	c.JSON(http.StatusOK, gin.H{
		"enabled": store.IsDebug115Mode(),
	})
}
