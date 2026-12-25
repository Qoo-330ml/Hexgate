package server

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func serveEmbyUserAvatar(c *gin.Context) {
	userID := strings.TrimSpace(c.Param("user_id"))
	if userID == "" {
		c.Status(http.StatusNotFound)
		return
	}
	cfg, err := gcfg.LoadReadOnly(configPath)
	if err != nil || cfg == nil || strings.TrimSpace(cfg.Emby.URL) == "" || strings.TrimSpace(cfg.Emby.APIKey) == "" {
		c.Status(http.StatusNotFound)
		return
	}
	body, contentType, err := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey).UserAvatar(c.Request.Context(), userID, c.Query("tag"))
	if err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "public, max-age=300")
	c.Data(http.StatusOK, contentType, body)
}
