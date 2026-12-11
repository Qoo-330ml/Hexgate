package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
)

func generateShortcutToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func validShortcutToken(cfg *gcfg.Config, token string) bool {
	if cfg == nil {
		return false
	}
	expected := strings.TrimSpace(cfg.System.ShortcutToken)
	token = strings.TrimSpace(token)
	if expected == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(token)) == 1
}

func shortcutTokenFromRequest(c *gin.Context) string {
	if tok := strings.TrimSpace(c.GetHeader("X-Shortcut-Token")); tok != "" {
		return tok
	}
	if auth := strings.TrimSpace(c.GetHeader("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return strings.TrimSpace(c.Query("token"))
}

func rotateShortcutToken(c *gin.Context) {
	token, err := generateShortcutToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		cfg.System.ShortcutToken = token
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if store != nil {
		hexlog.New("info", "system", "shortcut.token_rotated").
			Narrative("已轮换 iOS 快捷指令专用令牌，旧令牌已即时失效").
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{"token": token})
}

func revokeShortcutToken(c *gin.Context) {
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		cfg.System.ShortcutToken = ""
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if store != nil {
		hexlog.New("info", "system", "shortcut.token_revoked").
			Narrative("已吊销 iOS 快捷指令专用令牌").
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{"message": "快捷指令令牌已吊销"})
}

func handleShortcutSearch(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}
	if !validShortcutToken(cfg, shortcutTokenFromRequest(c)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "快捷指令令牌无效或已吊销"})
		return
	}
	query := strings.TrimSpace(c.Query("q"))
	if query == "" {
		query = strings.TrimSpace(c.Query("query"))
	}
	if query == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少搜索关键词 q"})
		return
	}
	mediaType := strings.ToLower(strings.TrimSpace(c.DefaultQuery("type", "movie")))
	if mediaType != "tv" {
		mediaType = "movie"
	}
	year, _ := strconv.Atoi(strings.TrimSpace(c.Query("year")))

	tmdb := organizer.NewTMDBClient(cfg.Organizer.TMDBAPIKey, cfg.Organizer.Language, cfg.Organizer.Region)
	_ = tmdb.SetProxy(cfg.System.Proxy)
	results, searchErr := tmdb.SearchOptions(c.Request.Context(), mediaType, query, year)
	if (searchErr != nil || len(results) == 0) && len(query) > 0 {
		if subj, dErr := organizer.NewDoubanClient().SearchSubject(c.Request.Context(), query, mediaType); dErr == nil && subj != nil {
			c.JSON(http.StatusOK, gin.H{"results": results, "douban_hint": subj})
			return
		}
	}
	if searchErr != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": searchErr.Error()})
		return
	}
	if len(results) > 8 {
		results = results[:8]
	}
	c.JSON(http.StatusOK, gin.H{"results": results})
}

func handleShortcutTransfer(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}
	if !validShortcutToken(cfg, shortcutTokenFromRequest(c)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "快捷指令令牌无效或已吊销"})
		return
	}
	var req shareTransferRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if strings.TrimSpace(req.Origin) == "" {
		req.Origin = "shortcut"
	}
	result, err := runShareTransfer(c.Request.Context(), req, false)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "转存已受理", "data": result})
}
