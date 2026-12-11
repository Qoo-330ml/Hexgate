package server

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

const maxAvatarBytes = 5 * 1024 * 1024

func getProfile(c *gin.Context) {
	claims, ok := currentSession(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "未授权"})
		return
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	profile := sanitizeProfile(cfg.Profile)
	adminSeed := firstNonEmpty(cfg.Admin.User, claims.User)
	if !database.IsCustomAvatarURL(adminSeed, profile.AvatarURL) {
		profile.AvatarURL = database.DefaultAvatarURL(adminSeed)
	}
	c.JSON(http.StatusOK, gin.H{
		"data":               profile,
		"default_avatar_url": database.DefaultAvatarURL(adminSeed),
		"admin":              cfg.Admin,
	})
}

func putProfile(c *gin.Context) {
	var req struct {
		Data  gcfg.ProfileConfig `json:"data"`
		Admin gcfg.AdminConfig   `json:"admin"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if _, ok := currentSession(c); !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "未授权"})
		return
	}

	// 处理头像上传：将 base64 data URL 转为文件存储
	if strings.HasPrefix(req.Data.AvatarURL, "data:image/") {
		avatarPath, err := saveAvatarFromDataURL(req.Data.AvatarURL)
		if err != nil {
			hexlog.New("warn", "system", "profile.avatar_save_failed").
				Narrative("保存管理员头像文件失败").
				Error(err).
				Emit(store)
			c.JSON(http.StatusBadRequest, gin.H{"error": "头像保存失败: " + err.Error()})
			return
		}
		req.Data.AvatarURL = avatarPath
	}
	profile := sanitizeProfile(req.Data)
	if profile.Email != "" {
		if _, err := mail.ParseAddress(profile.Email); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "邮箱格式不正确"})
			return
		}
	}

	admin := sanitizeAdmin(req.Admin)
	if admin.User == "" || admin.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "用户名和密码不能为空"})
		return
	}
	if !database.IsCustomAvatarURL(admin.User, profile.AvatarURL) {
		profile.AvatarURL = database.DefaultAvatarURL(admin.User)
	}

	if err := gcfg.Update(configPath, func(current *gcfg.Config) error {
		current.Profile = profile
		current.Admin = admin
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	hexlog.New("success", "system", "profile.saved").
		Narrative("管理员个人信息已更新并保存").
		Emit(store)
	c.JSON(http.StatusOK, gin.H{
		"message":            "个人信息已保存",
		"data":               profile,
		"default_avatar_url": database.DefaultAvatarURL(admin.User),
		"admin":              admin,
	})
}

func sanitizeProfile(profile gcfg.ProfileConfig) gcfg.ProfileConfig {
	profile.DisplayName = limitString(strings.TrimSpace(profile.DisplayName), 64)
	profile.Email = limitString(strings.TrimSpace(profile.Email), 254)
	profile.AvatarURL = limitString(strings.TrimSpace(profile.AvatarURL), 2048)
	profile.Theme = strings.TrimSpace(profile.Theme)
	if profile.Theme != "light" && profile.Theme != "dark" && profile.Theme != "system" {
		profile.Theme = "dark"
	}
	profile.UITheme = "default"
	return profile
}

func sanitizeAdmin(admin gcfg.AdminConfig) gcfg.AdminConfig {
	return gcfg.AdminConfig{
		User:     limitString(strings.TrimSpace(admin.User), 64),
		Password: limitString(strings.TrimSpace(admin.Password), 128),
	}
}

func limitString(value string, max int) string {
	if len([]rune(value)) <= max {
		return value
	}
	return string([]rune(value)[:max])
}

// saveAvatarFromDataURL 将 base64 data URL 头像保存为文件，返回可访问的 URL 路径
func saveAvatarFromDataURL(dataURL string) (string, error) {
	if !strings.HasPrefix(dataURL, "data:image/") {
		return "", fmt.Errorf("不是有效的图片 data URL")
	}

	commaIdx := strings.Index(dataURL, ",")
	if commaIdx < 0 {
		return "", fmt.Errorf("无效的 data URL 格式")
	}

	mimePart := dataURL[:commaIdx]
	var ext string
	switch {
	case strings.Contains(mimePart, "png"):
		ext = ".png"
	case strings.Contains(mimePart, "jpeg") || strings.Contains(mimePart, "jpg"):
		ext = ".jpg"
	case strings.Contains(mimePart, "gif"):
		ext = ".gif"
	case strings.Contains(mimePart, "webp"):
		ext = ".webp"
	default:
		ext = ".png"
	}

	base64Data := dataURL[commaIdx+1:]
	decoded, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		decoded, err = base64.URLEncoding.DecodeString(base64Data)
		if err != nil {
			return "", fmt.Errorf("base64 解码失败: %w", err)
		}
	}
	if len(decoded) > maxAvatarBytes {
		return "", fmt.Errorf("头像文件不能超过 5 MB")
	}

	hash := md5.Sum(decoded)
	filename := hex.EncodeToString(hash[:]) + ext

	avatarDir := filepath.Join(filepath.Dir(configPath), "avatars")
	if err := os.MkdirAll(avatarDir, 0755); err != nil {
		return "", fmt.Errorf("创建头像目录失败: %w", err)
	}

	filePath := filepath.Join(avatarDir, filename)
	if err := os.WriteFile(filePath, decoded, 0644); err != nil {
		return "", fmt.Errorf("保存头像文件失败: %w", err)
	}

	return "/uploads/avatars/" + filename, nil
}
