package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var userPreferenceKeyRE = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

const maxUserPreferenceValueBytes = 64 * 1024

func currentPreferenceUserKey(c *gin.Context) string {
	if claims, ok := currentSession(c); ok && strings.TrimSpace(claims.User) != "" {
		return strings.TrimSpace(claims.User)
	}
	return "admin"
}

func listUserPreferences(c *gin.Context) {
	if store == nil || store.DB == nil || store.UserPreferences == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	items, err := store.UserPreferences.ListByUser(store.DB, currentPreferenceUserKey(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result := make(map[string]json.RawMessage, len(items))
	for _, item := range items {
		raw := strings.TrimSpace(item.ValueJSON)
		if raw == "" || !json.Valid([]byte(raw)) {
			continue
		}
		result[item.PrefKey] = json.RawMessage(raw)
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func getUserPreference(c *gin.Context) {
	if store == nil || store.DB == nil || store.UserPreferences == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	key := strings.TrimSpace(c.Param("key"))
	if !userPreferenceKeyRE.MatchString(key) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "偏好键名格式无效"})
		return
	}
	item, err := store.UserPreferences.Get(store.DB, currentPreferenceUserKey(c), key)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusOK, gin.H{"key": key, "exists": false, "value": nil})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var decoded any
	if err := json.Unmarshal([]byte(item.ValueJSON), &decoded); err != nil {
		decoded = item.ValueJSON
	}
	c.JSON(http.StatusOK, gin.H{
		"key":        item.PrefKey,
		"exists":     true,
		"value":      decoded,
		"updated_at": item.UpdatedAt,
	})
}

func putUserPreference(c *gin.Context) {
	if store == nil || store.DB == nil || store.UserPreferences == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	key := strings.TrimSpace(c.Param("key"))
	if !userPreferenceKeyRE.MatchString(key) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "偏好键名格式无效"})
		return
	}
	var req struct {
		Value json.RawMessage `json:"value"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	raw := strings.TrimSpace(string(req.Value))
	if raw == "" {
		raw = "null"
	}
	if len(raw) > maxUserPreferenceValueBytes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "偏好数据超过大小上限（64KB）"})
		return
	}
	if !json.Valid([]byte(raw)) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "偏好值不是合法 JSON"})
		return
	}
	item, err := store.UserPreferences.Upsert(store.DB, currentPreferenceUserKey(c), key, raw)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	PublishServerEvent("preferences", map[string]any{"key": key})
	var decoded any
	_ = json.Unmarshal([]byte(item.ValueJSON), &decoded)
	c.JSON(http.StatusOK, gin.H{
		"key":        item.PrefKey,
		"exists":     true,
		"value":      decoded,
		"updated_at": item.UpdatedAt,
	})
}

func deleteUserPreference(c *gin.Context) {
	if store == nil || store.DB == nil || store.UserPreferences == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	key := strings.TrimSpace(c.Param("key"))
	if !userPreferenceKeyRE.MatchString(key) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "偏好键名格式无效"})
		return
	}
	if err := store.UserPreferences.Delete(store.DB, currentPreferenceUserKey(c), key); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	PublishServerEvent("preferences", map[string]any{"key": key, "deleted": true})
	c.JSON(http.StatusOK, gin.H{"message": "已删除"})
}

func getLogAnomalies(c *gin.Context) {
	if store == nil || store.DB == nil || store.LogAnomalyThrottles == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "数据库未初始化"})
		return
	}
	items, err := store.LogAnomalyThrottles.ListRecent(store.DB, 50)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}
