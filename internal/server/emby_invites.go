package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/payment"
)

var inviteUsernamePattern = regexp.MustCompile(`^[a-zA-Z0-9._\-\p{Han}]{2,40}$`)

type embyInviteItemView struct {
	Code                string     `json:"code"`
	TokenPrefix         string     `json:"token_prefix"`
	Status              string     `json:"status"` // active | used | expired | revoked
	ExpiresAt           time.Time  `json:"expires_at"`
	MaxUses             int        `json:"max_uses"`
	UsedCount           int        `json:"used_count"`
	RemainingUses       int        `json:"remaining_uses"`
	GroupID             string     `json:"group_id"`
	LibraryScope        string     `json:"library_scope"` // all | selected
	AllowedLibraryIDs   []string   `json:"allowed_library_ids"`
	AllowedLibraryNames []string   `json:"allowed_library_names"`
	AccountValidDays    int        `json:"account_valid_days"`
	AccountExpiryDate   *time.Time `json:"account_expiry_date,omitempty"`
	InviteeEmbyUserID   string     `json:"invitee_emby_user_id"`
	InviteeEmbyUserName string     `json:"invitee_emby_user_name"`
	Note                string     `json:"note"`
	IsActive            bool       `json:"is_active"`
	CreatedBy           string     `json:"created_by"`
	CreatedAt           time.Time  `json:"created_at"`
	UsedAt              *time.Time `json:"used_at,omitempty"`
}

func hashInviteToken(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

func generateInviteToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func generateInviteCode() string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return "inv_" + hex.EncodeToString(buf)
}

func computeInviteStatus(inv database.EmbyInvite, now time.Time) string {
	if inv.MaxUses > 0 && inv.UsedCount >= inv.MaxUses {
		return "used"
	}
	if !inv.IsActive {
		return "revoked"
	}
	if !inv.ExpiresAt.IsZero() && !inv.ExpiresAt.After(now) {
		return "expired"
	}
	return "active"
}

func parseJSONStringSlice(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []string{}
	}
	if out == nil {
		return []string{}
	}
	return out
}

func toEmbyInviteView(inv database.EmbyInvite, now time.Time) embyInviteItemView {
	scope := strings.ToLower(strings.TrimSpace(inv.LibraryScope))
	if scope != "selected" {
		scope = "all"
	}
	remaining := inv.MaxUses - inv.UsedCount
	if remaining < 0 {
		remaining = 0
	}
	return embyInviteItemView{
		Code:                inv.Code,
		TokenPrefix:         inv.TokenPrefix,
		Status:              computeInviteStatus(inv, now),
		ExpiresAt:           inv.ExpiresAt,
		MaxUses:             inv.MaxUses,
		UsedCount:           inv.UsedCount,
		RemainingUses:       remaining,
		GroupID:             inv.GroupID,
		LibraryScope:        scope,
		AllowedLibraryIDs:   parseJSONStringSlice(inv.AllowedLibraryIDsJSON),
		AllowedLibraryNames: parseJSONStringSlice(inv.AllowedLibraryNamesJSON),
		AccountValidDays:    inv.AccountValidDays,
		AccountExpiryDate:   inv.AccountExpiryDate,
		InviteeEmbyUserID:   inv.InviteeEmbyUserID,
		InviteeEmbyUserName: inv.InviteeEmbyUserName,
		Note:                inv.Note,
		IsActive:            inv.IsActive,
		CreatedBy:           inv.CreatedBy,
		CreatedAt:           inv.CreatedAt,
		UsedAt:              inv.UsedAt,
	}
}

func listEmbyLibrariesHandler(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil || !embyConfigured(cfg) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Emby 未配置"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	folders, err := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey).MediaFolders(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "获取 Emby 媒体库失败: " + err.Error()})
		return
	}
	type libraryItem struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Path string `json:"path,omitempty"`
	}
	out := make([]libraryItem, 0, len(folders))
	for _, f := range folders {
		if strings.TrimSpace(f.ID) == "" {
			continue
		}
		out = append(out, libraryItem{ID: f.ID, Name: f.Name, Path: f.Path})
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

func listEmbyInvitesHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EmbyInvites == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	rows, err := store.EmbyInvites.List(store.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载邀请链接失败"})
		return
	}
	now := time.Now()
	views := make([]embyInviteItemView, 0, len(rows))
	for _, inv := range rows {
		views = append(views, toEmbyInviteView(inv, now))
	}
	c.JSON(http.StatusOK, gin.H{"items": views})
}

func createEmbyInviteHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EmbyInvites == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	var req struct {
		ExpiresInHours      int      `json:"expires_in_hours"`
		MaxUses             int      `json:"max_uses"`
		GroupID             string   `json:"group_id"`
		LibraryScope        string   `json:"library_scope"` // all | selected
		AllowedLibraryIDs   []string `json:"allowed_library_ids"`
		AllowedLibraryNames []string `json:"allowed_library_names"`
		AccountValidDays    int      `json:"account_valid_days"`
		AccountExpiryDate   string   `json:"account_expiry_date"`
		Note                string   `json:"note"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	expiresHours := req.ExpiresInHours
	if expiresHours <= 0 {
		expiresHours = 24
	}
	if expiresHours > 720 {
		expiresHours = 720
	}
	maxUses := req.MaxUses
	if maxUses <= 0 {
		maxUses = 1
	}
	if maxUses > 50 {
		maxUses = 50
	}

	scope := strings.ToLower(strings.TrimSpace(req.LibraryScope))
	if scope == "" {
		scope = "all"
	}
	if scope != "all" && scope != "selected" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "library_scope 仅支持 all 或 selected"})
		return
	}

	cleanLibIDs := make([]string, 0, len(req.AllowedLibraryIDs))
	cleanLibNames := make([]string, 0, len(req.AllowedLibraryNames))
	seenLib := make(map[string]struct{})
	for i, id := range req.AllowedLibraryIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seenLib[id]; dup {
			continue
		}
		seenLib[id] = struct{}{}
		cleanLibIDs = append(cleanLibIDs, id)
		if i < len(req.AllowedLibraryNames) && strings.TrimSpace(req.AllowedLibraryNames[i]) != "" {
			cleanLibNames = append(cleanLibNames, strings.TrimSpace(req.AllowedLibraryNames[i]))
		}
	}
	if scope == "selected" && len(cleanLibIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "指定媒体库模式必须至少选择一个媒体库"})
		return
	}

	// 若前端只传了库 ID，未传名称且 Emby 已配置，尝试补全可读库名
	if scope == "selected" && len(cleanLibNames) < len(cleanLibIDs) {
		if cfg, err := gcfg.Load(configPath); err == nil && embyConfigured(cfg) {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
			if folders, ferr := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey).MediaFolders(ctx); ferr == nil {
				nameByID := make(map[string]string, len(folders))
				for _, f := range folders {
					nameByID[f.ID] = f.Name
				}
				resolved := make([]string, 0, len(cleanLibIDs))
				for _, id := range cleanLibIDs {
					if name := nameByID[id]; name != "" {
						resolved = append(resolved, name)
					} else {
						resolved = append(resolved, id)
					}
				}
				cleanLibNames = resolved
			}
			cancel()
		}
	}

	var accountExpiry *time.Time
	if rawDate := strings.TrimSpace(req.AccountExpiryDate); rawDate != "" {
		parsed, err := time.ParseInLocation("2006-01-02", rawDate, time.Local)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "账号到期日期格式错误，应为 YYYY-MM-DD"})
			return
		}
		accountExpiry = &parsed
	}
	validDays := req.AccountValidDays
	if validDays < 0 {
		validDays = 0
	}

	rawToken, err := generateInviteToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成随机令牌失败"})
		return
	}
	tokenHash := hashInviteToken(rawToken)
	tokenPrefix := rawToken
	if len(tokenPrefix) > 8 {
		tokenPrefix = tokenPrefix[:8]
	}

	libIDsBytes, _ := json.Marshal(cleanLibIDs)
	libNamesBytes, _ := json.Marshal(cleanLibNames)
	now := time.Now()
	createdBy, _ := c.Get("username")
	creator, _ := createdBy.(string)

	inv := &database.EmbyInvite{
		Code:                    generateInviteCode(),
		TokenHash:               tokenHash,
		TokenPrefix:             tokenPrefix,
		ExpiresAt:               now.Add(time.Duration(expiresHours) * time.Hour),
		MaxUses:                 maxUses,
		UsedCount:               0,
		GroupID:                 strings.TrimSpace(req.GroupID),
		LibraryScope:            scope,
		AllowedLibraryIDsJSON:   string(libIDsBytes),
		AllowedLibraryNamesJSON: string(libNamesBytes),
		AccountValidDays:        validDays,
		AccountExpiryDate:       accountExpiry,
		Note:                    strings.TrimSpace(req.Note),
		IsActive:                true,
		CreatedBy:               creator,
	}
	if err := store.EmbyInvites.Create(store.DB, inv); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存邀请链接失败"})
		return
	}

	invitePath := "/invite/" + rawToken
	inviteURL := invitePath
	if cfg, err := gcfg.Load(configPath); err == nil {
		if base := normalizePublicBaseURL(cfg.System.Host); base != "" {
			inviteURL = base + invitePath
		}
	}

	hexlog.New("info", "user", "user.invite_created").
		Narrative("已创建 Emby 邀请链接 %s（权限范围：%s，最多 %d 次）", inv.Code, scope, maxUses).
		Group("邀请链接", hexlog.F("编号", inv.Code), hexlog.F("媒体库范围", scope)).
		Emit(store)
	PublishServerEvent("emby", map[string]any{"event": "invite_created"})

	c.JSON(http.StatusOK, gin.H{
		"data":         toEmbyInviteView(*inv, now),
		"invite_token": rawToken,
		"invite_path":  invitePath,
		"invite_url":   inviteURL,
		"message":      "邀请链接已创建（明文令牌仅显示一次，请妥善复制）",
	})
}

func deleteEmbyInviteHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EmbyInvites == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "数据库未初始化"})
		return
	}
	code := strings.TrimSpace(c.Param("code"))
	if code == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少邀请编号"})
		return
	}
	if err := store.EmbyInvites.Delete(store.DB, code); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "删除邀请链接失败"})
		return
	}
	PublishServerEvent("emby", map[string]any{"event": "invite_deleted"})
	c.JSON(http.StatusOK, gin.H{"message": "邀请链接已删除"})
}

// --- Public Invite Inspection & Registration Handlers ---

func inspectPublicEmbyInviteHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EmbyInvites == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "服务未就绪"})
		return
	}
	rawToken := strings.TrimSpace(c.Param("token"))
	if len(rawToken) < 8 {
		c.JSON(http.StatusNotFound, gin.H{"valid": false, "status": "invalid", "error": "邀请链接无效或已失效"})
		return
	}
	inv, err := store.EmbyInvites.GetByTokenHash(store.DB, hashInviteToken(rawToken))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"valid": false, "status": "invalid", "error": "邀请链接不存在或已被撤销"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "校验邀请链接失败"})
		return
	}

	now := time.Now()
	view := toEmbyInviteView(*inv, now)
	valid := view.Status == "active"

	embyPublicURL := ""
	if cfg, err := gcfg.Load(configPath); err == nil && cfg != nil {
		embyPublicURL = strings.TrimRight(strings.TrimSpace(cfg.Emby.URL), "/")
	}

	c.JSON(http.StatusOK, gin.H{
		"valid":                 valid,
		"status":                view.Status,
		"expires_at":            view.ExpiresAt,
		"remaining_uses":        view.RemainingUses,
		"max_uses":              view.MaxUses,
		"library_scope":         view.LibraryScope,
		"allowed_library_names": view.AllowedLibraryNames,
		"account_valid_days":    view.AccountValidDays,
		"account_expiry_date":   view.AccountExpiryDate,
		"note":                  view.Note,
		"emby_url":              embyPublicURL,
	})
}

func registerPublicEmbyInviteHandler(c *gin.Context) {
	if store == nil || store.DB == nil || store.EmbyInvites == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "服务未就绪"})
		return
	}
	rawToken := strings.TrimSpace(c.Param("token"))
	if len(rawToken) < 8 {
		c.JSON(http.StatusNotFound, gin.H{"error": "邀请链接无效"})
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	username := strings.TrimSpace(req.Username)
	password := strings.TrimSpace(req.Password)
	if !inviteUsernamePattern.MatchString(username) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "用户名需为 2–40 位字母、数字、中文或 ._- 字符"})
		return
	}
	if len(password) < 6 || len(password) > 128 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "密码长度需在 6–128 位之间"})
		return
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil || !embyConfigured(cfg) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "管理员尚未配置 Emby 服务器"})
		return
	}

	inv, err := store.EmbyInvites.GetByTokenHash(store.DB, hashInviteToken(rawToken))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "邀请链接不存在或已被撤销"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "校验邀请链接失败"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	embyClient := emby.NewClient(cfg.Emby.URL, cfg.Emby.APIKey)

	var reservedNames []string
	if adminUser := strings.TrimSpace(cfg.Admin.User); adminUser != "" {
		reservedNames = append(reservedNames, adminUser)
	}
	if err := payment.CheckUsernameAvailable(ctx, embyClient, store.DB, payment.CheckUsernameOptions{
		Username:      username,
		ReservedNames: reservedNames,
	}); err != nil {
		if errors.Is(err, payment.ErrUsernameAlreadyExists) {
			c.JSON(http.StatusConflict, gin.H{"error": "该用户名已被占用，请更换其他用户名"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	// 原子消费邀请名额（并发安全防重用）
	if err := store.EmbyInvites.Consume(store.DB, inv.Code); err != nil {
		if errors.Is(err, database.ErrInviteUnavailable) {
			c.JSON(http.StatusGone, gin.H{"error": "该邀请链接已用完、过期或已失效"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "消费邀请名额失败"})
		return
	}

	allowedIDs := parseJSONStringSlice(inv.AllowedLibraryIDsJSON)
	allowedNames := parseJSONStringSlice(inv.AllowedLibraryNamesJSON)
	prov, err := payment.ProvisionEmbyUser(ctx, embyClient, store.DB, store.EmbyUserAccounts, store.EmbyUserGroups, payment.ProvisionUserOptions{
		Username:          username,
		Password:          password,
		LibraryScope:      inv.LibraryScope,
		AllowedLibraryIDs: allowedIDs,
		GroupID:           inv.GroupID,
		ValidDays:         inv.AccountValidDays,
		FixedExpiry:       inv.AccountExpiryDate,
		InviterEmbyUserID: inv.InviterEmbyUserID,
		ReservedNames:     reservedNames,
		OnUserProvisioned: savePortalPassHash,
		OnPoolReload:      notifyRedir302PoolReload,
	})
	if err != nil {
		_ = store.EmbyInvites.Release(store.DB, inv.Code)
		if errors.Is(err, payment.ErrUsernameAlreadyExists) {
			c.JSON(http.StatusConflict, gin.H{"error": "该用户名已被占用，请更换其他用户名"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	effectiveExpiry := prov.ExpiresAt
	_ = store.EmbyInvites.MarkInvitee(store.DB, inv.Code, prov.UserID, prov.Username)

	hexlog.New("success", "user", "user.invite_registered").
		Narrative("新用户「%s」已通过邀请链接 %s 完成 Emby 注册（权限：%s）", prov.Username, inv.Code, inv.LibraryScope).
		Group("注册信息",
			hexlog.F("用户名", prov.Username),
			hexlog.F("Emby ID", prov.UserID),
			hexlog.F("邀请编号", inv.Code),
			hexlog.F("媒体库范围", inv.LibraryScope),
		).
		Emit(store)
	PublishServerEvent("emby", map[string]any{"event": "invite_registered"})

	c.JSON(http.StatusOK, gin.H{
		"message":               fmt.Sprintf("账号「%s」注册成功", prov.Username),
		"user_id":               prov.UserID,
		"username":              prov.Username,
		"emby_url":              strings.TrimRight(strings.TrimSpace(cfg.Emby.URL), "/"),
		"library_scope":         inv.LibraryScope,
		"allowed_library_names": allowedNames,
		"account_expiry_date":   effectiveExpiry,
	})
}
