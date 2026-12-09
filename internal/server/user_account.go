package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type embyUserResponse struct {
	EmbyUserID           string     `json:"emby_user_id"`
	EmbyUserName         string     `json:"emby_user_name"`
	DisplayName          string     `json:"display_name"`
	AvatarURL            string     `json:"avatar_url"`
	IsCurrentEmbyUser    bool       `json:"is_current_emby_user"`
	IsDisabled           bool       `json:"is_disabled"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
	NeverExpires         bool       `json:"never_expires"`
	IsExpired            bool       `json:"is_expired"`
	IPThreshold          int        `json:"ip_threshold"`
	EffectiveIPThreshold int        `json:"effective_ip_threshold"`
	Groups               []string   `json:"groups"`
	LastLoginAt          *time.Time `json:"last_login_at,omitempty"`
}

func listEmbyUsers(c *gin.Context) {
	accounts, err := store.EmbyUserAccounts.ListAll(store.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载 Emby 用户失败"})
		return
	}

	embyUsers := []emby.User{}
	cfg, err := gcfg.Load(configPath)
	if err == nil && cfg != nil && cfg.Emby.URL != "" && cfg.Emby.APIKey != "" {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
		defer cancel()
		if users, err := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey).Users(ctx); err == nil {
			embyUsers = users
		} else {
			logger.Warnf("加载 Emby 用户列表失败: %v", err)
		}
	}

	groupsByUser, err := store.EmbyUserGroups.GroupsByUser(store.DB)
	if err != nil {
		logger.Warnf("加载 Emby 用户组失败: %v", err)
	}

	defaultIPThreshold := 2
	if cfg != nil && cfg.EmbyMonitor.AlertThreshold > 0 {
		defaultIPThreshold = cfg.EmbyMonitor.AlertThreshold
	}
	c.JSON(http.StatusOK, gin.H{"data": buildEmbyUserResponses(accounts, embyUsers, groupsByUser, defaultIPThreshold)})
}

func buildEmbyUserResponses(accounts []database.EmbyUserAccount, embyUsers []emby.User, groupsByUser map[string][]string, defaultIPThreshold int) []embyUserResponse {
	usersByID := make(map[string]embyUserResponse)
	now := time.Now()
	for _, account := range accounts {
		userID := strings.TrimSpace(account.EmbyUserID)
		if userID == "" {
			continue
		}
		avatarURL := database.DefaultAvatarURL(userID)
		if database.IsCustomAvatarURL(userID, account.AvatarURL) {
			avatarURL = account.AvatarURL
		}
		usersByID[userID] = embyUserResponse{
			EmbyUserID:           userID,
			EmbyUserName:         account.EmbyUserName,
			DisplayName:          firstNonEmptyString(account.DisplayName, account.EmbyUserName),
			AvatarURL:            avatarURL,
			ExpiresAt:            account.ExpiresAt,
			NeverExpires:         account.NeverExpires,
			IsExpired:            database.EmbyUserAccountExpired(account, now),
			IPThreshold:          account.IPThreshold,
			EffectiveIPThreshold: effectiveIPThreshold(account.IPThreshold, defaultIPThreshold),
			Groups:               groupsByUser[userID],
			LastLoginAt:          account.LastLoginAt,
		}
	}

	for _, user := range embyUsers {
		userID := strings.TrimSpace(user.ID)
		if userID == "" {
			continue
		}
		existing := usersByID[userID]
		if !database.IsCustomAvatarURL(userID, existing.AvatarURL) {
			if user.PrimaryImageTag != "" {
				existing.AvatarURL = embyUserAvatarURL(userID, user.PrimaryImageTag)
			} else {
				existing.AvatarURL = database.DefaultAvatarURL(userID)
			}
		}
		if existing.AvatarURL == "" {
			existing.AvatarURL = database.DefaultAvatarURL(userID)
		}
		existing.EmbyUserID = userID
		existing.EmbyUserName = firstNonEmptyString(user.Name, existing.EmbyUserName, userID)
		existing.DisplayName = embyUserDisplayName(existing.DisplayName, existing.EmbyUserName, userID)
		existing.EffectiveIPThreshold = effectiveIPThreshold(existing.IPThreshold, defaultIPThreshold)
		existing.IsCurrentEmbyUser = true
		existing.IsDisabled = user.IsDisabled
		existing.Groups = groupsByUser[userID]
		usersByID[userID] = existing
	}

	users := make([]embyUserResponse, 0, len(usersByID))
	for _, user := range usersByID {
		users = append(users, user)
	}
	return users
}

func embyUserAvatarURL(userID, imageTag string) string {
	userID = strings.TrimSpace(userID)
	imageTag = strings.TrimSpace(imageTag)
	if userID == "" || imageTag == "" {
		return ""
	}
	query := url.Values{}
	query.Set("tag", imageTag)
	return "/api/emby/user-avatar/" + url.PathEscape(userID) + "?" + query.Encode()
}

func effectiveIPThreshold(custom, fallback int) int {
	if custom > 0 {
		return custom
	}
	if fallback > 0 {
		return fallback
	}
	return 2
}

func embyUserDisplayName(displayName, userName, userID string) string {
	displayName = strings.TrimSpace(displayName)
	userName = strings.TrimSpace(userName)
	userID = strings.TrimSpace(userID)
	if displayName == "" || displayName == userID {
		return firstNonEmptyString(userName, userID)
	}
	return displayName
}

func embyUserNameForLog(userID string) string {
	userID = strings.TrimSpace(userID)
	if userID == "" || store == nil || store.DB == nil {
		return userID
	}
	account, err := store.EmbyUserAccounts.GetByEmbyUserID(store.DB, userID)
	if err != nil {
		return userID
	}
	return embyUserDisplayName(account.DisplayName, account.EmbyUserName, account.EmbyUserID)
}

func deleteEmbyUserLocal(c *gin.Context) {
	userID := strings.TrimSpace(c.Param("user_id"))
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 Emby 用户 ID"})
		return
	}
	if err := store.EmbyUserAccounts.DeleteLocal(store.DB, userID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "删除 Hexgate 用户记录失败"})
		return
	}

	if err := removePersonalGuestCookie(userID); err != nil {
		store.LogSystem("warn", "user", fmt.Sprintf("删除 Hexgate 用户记录后清理访客绑定失败 | 用户=%s | 错误=%v", userID, err))
	}
	store.LogSystem("info", "user", fmt.Sprintf("删除 Hexgate 用户记录 | 用户=%s", userID))
	c.JSON(http.StatusOK, gin.H{"message": "Hexgate 用户记录已删除"})
}

func setEmbyUserDisabled(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if !embyConfigured(cfg) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Emby 未配置"})
		return
	}

	userID := strings.TrimSpace(c.Param("user_id"))
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 Emby 用户 ID"})
		return
	}
	var req struct {
		Disabled bool `json:"disabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	if err := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey).SetUserDisabled(ctx, userID, req.Disabled); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	action := "解封"
	if req.Disabled {
		action = "封号"
	} else {
		clearEmbyUserBanState(userID, "")
	}
	store.LogSystem("info", "ban", fmt.Sprintf("Emby 用户%s | 用户=%s", action, embyUserNameForLog(userID)))
	c.JSON(http.StatusOK, gin.H{"message": "Emby 用户状态已更新", "disabled": req.Disabled})
}

func setEmbyUserExpiry(c *gin.Context) {
	userID := strings.TrimSpace(c.Param("user_id"))
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 Emby 用户 ID"})
		return
	}
	var req struct {
		ExpiresAt    string `json:"expires_at"`
		NeverExpires bool   `json:"never_expires"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	var expiresAt *time.Time
	if !req.NeverExpires {
		rawDate := strings.TrimSpace(req.ExpiresAt)
		if rawDate != "" {
			parsed, err := time.ParseInLocation("2006-01-02", rawDate, time.Local)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "日期格式错误，应为 YYYY-MM-DD"})
				return
			}
			expiresAt = &parsed
		}
	}

	if err := store.EmbyUserAccounts.SetExpiry(store.DB, userID, expiresAt, req.NeverExpires); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存到期时间失败"})
		return
	}

	action := "清除到期时间"
	if req.NeverExpires {
		action = "设置为永不过期"
	} else if expiresAt != nil {
		action = "设置到期时间 " + expiresAt.Format("2006-01-02")
	}
	store.LogSystem("info", "user", fmt.Sprintf("Emby 用户%s | 用户=%s", action, embyUserNameForLog(userID)))
	c.JSON(http.StatusOK, gin.H{"message": "用户到期设置已更新"})
}

func setEmbyUserIPThreshold(c *gin.Context) {
	userID := strings.TrimSpace(c.Param("user_id"))
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 Emby 用户 ID"})
		return
	}
	var req struct {
		IPThreshold int `json:"ip_threshold"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if req.IPThreshold < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "IP 阈值不能小于 0"})
		return
	}
	if req.IPThreshold == 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "IP 阈值至少为 2；填 0 表示使用默认阈值"})
		return
	}

	if err := store.EmbyUserAccounts.SetIPThreshold(store.DB, userID, req.IPThreshold); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存 IP 阈值失败"})
		return
	}
	action := "使用默认 IP 阈值"
	if req.IPThreshold > 0 {
		action = fmt.Sprintf("设置 IP 阈值 %d", req.IPThreshold)
	}
	store.LogSystem("info", "user", fmt.Sprintf("Emby 用户%s | 用户=%s", action, embyUserNameForLog(userID)))
	c.JSON(http.StatusOK, gin.H{"message": "IP 阈值已更新", "ip_threshold": req.IPThreshold})
}

func batchAddEmbyUserExpiry(c *gin.Context) {
	var req struct {
		UserIDs []string `json:"user_ids"`
		Days    int      `json:"days"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if len(req.UserIDs) == 0 || req.Days <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择用户并填写有效天数"})
		return
	}
	now := time.Now()
	success := 0
	for _, rawID := range req.UserIDs {
		userID := strings.TrimSpace(rawID)
		if userID == "" {
			continue
		}
		account, _ := store.EmbyUserAccounts.GetByEmbyUserID(store.DB, userID)
		expiresAt := addDaysToEmbyUserExpiry(account, req.Days, now)
		if err := store.EmbyUserAccounts.SetExpiry(store.DB, userID, &expiresAt, false); err == nil {
			success++
		}
	}
	store.LogSystem("info", "user", fmt.Sprintf("批量增加 Emby 用户到期天数 | 天数=%d | 成功=%d", req.Days, success))
	c.JSON(http.StatusOK, gin.H{"message": "批量到期时间已更新", "success_count": success})
}

func batchClearEmbyUserExpiry(c *gin.Context) {
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	success := 0
	for _, rawID := range req.UserIDs {
		userID := strings.TrimSpace(rawID)
		if userID == "" {
			continue
		}
		if err := store.EmbyUserAccounts.SetExpiry(store.DB, userID, nil, false); err == nil {
			success++
		}
	}
	store.LogSystem("info", "user", fmt.Sprintf("批量清除 Emby 用户到期时间 | 成功=%d", success))
	c.JSON(http.StatusOK, gin.H{"message": "批量到期时间已清除", "success_count": success})
}

func batchSetEmbyUserNeverExpire(c *gin.Context) {
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	success := 0
	for _, rawID := range req.UserIDs {
		userID := strings.TrimSpace(rawID)
		if userID == "" {
			continue
		}
		if err := store.EmbyUserAccounts.SetExpiry(store.DB, userID, nil, true); err == nil {
			success++
		}
	}
	store.LogSystem("info", "user", fmt.Sprintf("批量设置 Emby 用户永不过期 | 成功=%d", success))
	c.JSON(http.StatusOK, gin.H{"message": "批量永不过期已设置", "success_count": success})
}

func addDaysToEmbyUserExpiry(account *database.EmbyUserAccount, days int, now time.Time) time.Time {
	local := now.Local()
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	base := today
	if account != nil && account.ExpiresAt != nil && !database.EmbyUserAccountExpired(*account, now) {
		expiry := account.ExpiresAt.Local()
		base = time.Date(expiry.Year(), expiry.Month(), expiry.Day(), 0, 0, 0, 0, local.Location()).AddDate(0, 0, 1)
	}
	return base.AddDate(0, 0, days-1)
}

func removePersonalGuestCookie(embyUserID string) error {
	return updateUserCookieConfig(func(cfg *gcfg.Config) error {
		next := cfg.Cookies.GuestCookies[:0]
		for _, entry := range cfg.Cookies.GuestCookies {
			ownerID := strings.TrimSpace(entry.OwnerEmbyUserID)
			if ownerID == "" {
				ownerID = strings.TrimSpace(entry.EmbyUserID)
			}
			if ownerID == embyUserID {
				continue
			}
			removeBoundEmbyUser(&entry, embyUserID)
			if strings.TrimSpace(entry.Cookie) != "" || strings.TrimSpace(entry.Name) != "" {
				next = append(next, entry)
			}
		}
		cfg.Cookies.GuestCookies = next
		return nil
	})
}

func updateUserCookieConfig(update func(*gcfg.Config) error) error {
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		if err := update(cfg); err != nil {
			return err
		}
		normalizeGuestCookieBindings(cfg)
		return nil
	}); err != nil {
		return err
	}
	reloadCaddyConfig()
	return nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func normalizeGuestCookieBindings(cfg *gcfg.Config) bool {
	if cfg == nil {
		return false
	}
	changed := false
	assigned := make(map[string]bool)
	for i := range cfg.Cookies.GuestCookies {
		entry := &cfg.Cookies.GuestCookies[i]
		originalLegacyID := entry.EmbyUserID
		originalLegacyName := entry.EmbyUserName
		originalOwnerID := entry.OwnerEmbyUserID
		originalOwnerName := entry.OwnerEmbyUserName
		originalBoundLen := len(entry.BoundEmbyUsers)
		originalName := entry.Name

		if strings.TrimSpace(entry.OwnerEmbyUserID) == "" && strings.TrimSpace(entry.EmbyUserID) != "" {
			entry.OwnerEmbyUserID = strings.TrimSpace(entry.EmbyUserID)
			entry.OwnerEmbyUserName = strings.TrimSpace(entry.EmbyUserName)
		}

		candidates := make([]gcfg.BoundEmbyUser, 0, len(entry.BoundEmbyUsers)+1)
		if strings.TrimSpace(entry.EmbyUserID) != "" {
			candidates = append(candidates, gcfg.BoundEmbyUser{
				ID:   strings.TrimSpace(entry.EmbyUserID),
				Name: strings.TrimSpace(entry.EmbyUserName),
			})
		}
		candidates = append(candidates, entry.BoundEmbyUsers...)

		seenInCookie := make(map[string]bool)
		bound := make([]gcfg.BoundEmbyUser, 0, len(candidates))
		for _, user := range candidates {
			id := strings.TrimSpace(user.ID)
			if id == "" || seenInCookie[id] || assigned[id] {
				continue
			}
			seenInCookie[id] = true
			assigned[id] = true
			bound = append(bound, gcfg.BoundEmbyUser{
				ID:   id,
				Name: strings.TrimSpace(user.Name),
			})
		}

		entry.BoundEmbyUsers = bound
		if len(bound) > 0 {
			entry.EmbyUserID = bound[0].ID
			entry.EmbyUserName = bound[0].Name
			entry.Name = collapseDuplicatedPersonalGuestName(entry.Name)
		} else {
			entry.EmbyUserID = ""
			entry.EmbyUserName = ""
			entry.PersonalTransferEnabled = false
		}
		if originalLegacyID != entry.EmbyUserID || originalLegacyName != entry.EmbyUserName || originalOwnerID != entry.OwnerEmbyUserID || originalOwnerName != entry.OwnerEmbyUserName || originalBoundLen != len(entry.BoundEmbyUsers) || originalName != entry.Name {
			changed = true
			continue
		}
		for j := range entry.BoundEmbyUsers {
			if j >= len(candidates) || entry.BoundEmbyUsers[j].ID != candidates[j].ID || entry.BoundEmbyUsers[j].Name != strings.TrimSpace(candidates[j].Name) {
				changed = true
				break
			}
		}
	}
	return changed
}

func collapseDuplicatedPersonalGuestName(name string) string {
	name = strings.TrimSpace(name)
	open := strings.LastIndex(name, "（")
	if open <= 0 || !strings.HasSuffix(name, "）") {
		return name
	}
	left := strings.TrimSpace(name[:open])
	right := strings.TrimSpace(strings.TrimSuffix(name[open+len("（"):], "）"))
	if left != "" && strings.EqualFold(left, right) {
		return left
	}
	return name
}

func removeBoundEmbyUser(entry *gcfg.CookieEntry, embyUserID string) {
	embyUserID = strings.TrimSpace(embyUserID)
	if entry == nil || embyUserID == "" {
		return
	}
	next := entry.BoundEmbyUsers[:0]
	for _, user := range entry.BoundEmbyUsers {
		if strings.TrimSpace(user.ID) != embyUserID {
			next = append(next, user)
		}
	}
	entry.BoundEmbyUsers = next
	if entry.EmbyUserID == embyUserID {
		entry.EmbyUserID = ""
		entry.EmbyUserName = ""
	}
}
