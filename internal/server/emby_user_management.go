package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func listEmbyUserGroups(c *gin.Context) {
	groups, err := store.EmbyUserGroups.List(store.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载用户组失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": groups})
}

func createEmbyUserGroup(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "用户组名称不能为空"})
		return
	}
	groupID := fmt.Sprintf("group_%d", time.Now().UnixNano())
	group, err := store.EmbyUserGroups.Create(store.DB, groupID, name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建用户组失败"})
		return
	}
	store.LogSystem("info", "user", fmt.Sprintf("创建 Emby 用户组 | 用户组=%s", name))
	c.JSON(http.StatusOK, gin.H{"data": database.EmbyUserGroupWithMembers{
		ID:        group.ID,
		Name:      group.Name,
		Members:   []string{},
		CreatedAt: group.CreatedAt,
		UpdatedAt: group.UpdatedAt,
	}})
}

func deleteEmbyUserGroup(c *gin.Context) {
	groupID := strings.TrimSpace(c.Param("group_id"))
	if groupID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少用户组 ID"})
		return
	}
	groupLabel := groupID
	if groups, listErr := store.EmbyUserGroups.List(store.DB); listErr == nil {
		for _, g := range groups {
			if g.ID == groupID && strings.TrimSpace(g.Name) != "" {
				groupLabel = g.Name
				break
			}
		}
	}
	if err := store.EmbyUserGroups.Delete(store.DB, groupID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "删除用户组失败"})
		return
	}
	store.LogSystem("info", "user", fmt.Sprintf("删除 Emby 用户组 | 用户组=%s", groupLabel))
	c.JSON(http.StatusOK, gin.H{"message": "用户组已删除"})
}

func addEmbyUserGroupMember(c *gin.Context) {
	groupID := strings.TrimSpace(c.Param("group_id"))
	var req struct {
		UserID string `json:"user_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	userID := strings.TrimSpace(req.UserID)
	if groupID == "" || userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少用户组或用户 ID"})
		return
	}
	if err := store.EmbyUserGroups.AddMember(store.DB, groupID, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "添加成员失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "成员已添加"})
}

func removeEmbyUserGroupMember(c *gin.Context) {
	groupID := strings.TrimSpace(c.Param("group_id"))
	userID := strings.TrimSpace(c.Param("user_id"))
	if groupID == "" || userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少用户组或用户 ID"})
		return
	}
	if err := store.EmbyUserGroups.RemoveMember(store.DB, groupID, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "移除成员失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "成员已移除"})
}

func setEmbyUserGroupDisabled(c *gin.Context) {
	groupID := strings.TrimSpace(c.Param("group_id"))
	var req struct {
		Disabled bool `json:"disabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	groups, err := store.EmbyUserGroups.List(store.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载用户组失败"})
		return
	}
	var members []string
	groupName := groupID
	for _, group := range groups {
		if group.ID == groupID {
			members = group.Members
			if strings.TrimSpace(group.Name) != "" {
				groupName = group.Name
			}
			break
		}
	}
	if len(members) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "用户组没有成员"})
		return
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil || !embyConfigured(cfg) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Emby 未配置"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	client := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey)
	successCount := 0
	failCount := 0
	for _, userID := range members {
		if err := client.SetUserDisabled(ctx, userID, req.Disabled); err != nil {
			failCount++
			continue
		}
		successCount++
	}
	action := "解封"
	if req.Disabled {
		action = "封号"
	}
	store.LogSystem("info", "ban", fmt.Sprintf("Emby 用户组批量%s | 用户组=%s | 成功=%d | 失败=%d", action, groupName, successCount, failCount))
	c.JSON(http.StatusOK, gin.H{"message": "用户组状态已更新", "success_count": successCount, "fail_count": failCount})
}

func normalizePublicBaseURL(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if !strings.HasPrefix(strings.ToLower(host), "http://") && !strings.HasPrefix(strings.ToLower(host), "https://") {
		host = "http://" + host
	}
	return strings.TrimRight(host, "/")
}
