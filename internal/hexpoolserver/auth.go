package hexpoolserver

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	adminSessionCookieName  = "hexpool_admin_session"
	adminSessionTTL         = 7 * 24 * time.Hour
	pbkdf2Iterations        = 210000
	pbkdf2KeyLen            = 32
	defaultLoginMaxFails    = 10
	defaultLoginWindow      = 5 * time.Minute
	defaultApplyMaxRequests = 5
	defaultApplyWindow      = 10 * time.Minute
)

type loginRateLimiter struct {
	mu       sync.Mutex
	maxFails int
	window   time.Duration
	attempts map[string][]time.Time
}

func newLoginRateLimiter(maxFails int, window time.Duration) *loginRateLimiter {
	if maxFails <= 0 {
		maxFails = defaultLoginMaxFails
	}
	if window <= 0 {
		window = defaultLoginWindow
	}
	return &loginRateLimiter{
		maxFails: maxFails,
		window:   window,
		attempts: make(map[string][]time.Time),
	}
}

func (l *loginRateLimiter) allow(ip string) (bool, time.Duration) {
	now := time.Now()
	cutoff := now.Add(-l.window)
	l.mu.Lock()
	defer l.mu.Unlock()
	list := l.attempts[ip]
	kept := list[:0]
	for _, ts := range list {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(l.attempts, ip)
		return true, 0
	}
	l.attempts[ip] = kept
	if len(kept) >= l.maxFails {
		retryAfter := kept[0].Add(l.window).Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return false, retryAfter
	}
	return true, 0
}

func (l *loginRateLimiter) recordFailure(ip string) {
	now := time.Now()
	cutoff := now.Add(-l.window)
	l.mu.Lock()
	defer l.mu.Unlock()
	list := l.attempts[ip]
	kept := list[:0]
	for _, ts := range list {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	l.attempts[ip] = kept
}

func (l *loginRateLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.attempts, ip)
	l.mu.Unlock()
}

func hashPasswordPBKDF2(password string) (saltHex string, hashHex string, err error) {
	saltHex = randomHexToken(16)
	saltBytes, err := hex.DecodeString(saltHex)
	if err != nil {
		return "", "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, saltBytes, pbkdf2Iterations, pbkdf2KeyLen)
	if err != nil {
		return "", "", err
	}
	return saltHex, hex.EncodeToString(dk), nil
}

func verifyPasswordPBKDF2(password, saltHex, expectedHashHex string) bool {
	saltBytes, err := hex.DecodeString(strings.TrimSpace(saltHex))
	if err != nil || len(saltBytes) == 0 {
		return false
	}
	expectedBytes, err := hex.DecodeString(strings.TrimSpace(expectedHashHex))
	if err != nil || len(expectedBytes) == 0 {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, password, saltBytes, pbkdf2Iterations, len(expectedBytes))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, expectedBytes) == 1
}

func (s *Server) ensureAdminAccount(username, password string, reset bool) (string, error) {
	user := strings.TrimSpace(username)
	if user == "" {
		user = "admin"
	}
	pass := strings.TrimSpace(password)

	var existing GatewayAdminAccount
	err := s.db.Order("id ASC").First(&existing).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", fmt.Errorf("load admin account: %w", err)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		generated := ""
		if pass == "" {
			generated = randomHexToken(12)
			pass = generated
		}
		salt, hash, herr := hashPasswordPBKDF2(pass)
		if herr != nil {
			return "", herr
		}
		acc := &GatewayAdminAccount{
			Username:     user,
			PasswordSalt: salt,
			PasswordHash: hash,
		}
		if cerr := s.db.Create(acc).Error; cerr != nil {
			return "", fmt.Errorf("create admin account: %w", cerr)
		}
		return generated, nil
	}

	if reset && pass != "" {
		salt, hash, herr := hashPasswordPBKDF2(pass)
		if herr != nil {
			return "", herr
		}
		updates := map[string]any{
			"username":      user,
			"password_salt": salt,
			"password_hash": hash,
		}
		if uerr := s.db.Model(&GatewayAdminAccount{}).Where("id = ?", existing.ID).Updates(updates).Error; uerr != nil {
			return "", fmt.Errorf("reset admin account: %w", uerr)
		}
		_ = s.db.Where("1 = 1").Delete(&GatewayAdminSession{}).Error
	}
	return "", nil
}

// GeneratedAdminPassword returns the auto-generated initial admin password when
// no admin account existed and AdminPassword was left empty.
func (s *Server) GeneratedAdminPassword() string {
	return s.generatedAdminPassword
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")))
	return proto == "https"
}

func setAdminSessionCookie(c *gin.Context, rawToken string, maxAgeSeconds int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    rawToken,
		Path:     "/",
		MaxAge:   maxAgeSeconds,
		HttpOnly: true,
		Secure:   isHTTPSRequest(c.Request),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) issueAdminSession(username string) (string, error) {
	now := time.Now()
	_ = s.db.Where("expires_at <= ?", now).Delete(&GatewayAdminSession{}).Error
	raw := "hpsess_" + randomHexToken(24)
	sess := &GatewayAdminSession{
		TokenHash: hashSecret(raw),
		Username:  username,
		ExpiresAt: now.Add(adminSessionTTL),
	}
	if err := s.db.Create(sess).Error; err != nil {
		return "", err
	}
	return raw, nil
}

func (s *Server) authenticateAdminRequest(c *gin.Context) (username string, authMode string, ok bool) {
	// 1. Header/Bearer Admin Token (backward-compatible for CLI/automation)
	if s.adminToken != "" {
		provided := strings.TrimSpace(c.GetHeader("X-Admin-Token"))
		if provided == "" {
			provided = extractBearerToken(c.Request)
		}
		if provided != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(s.adminToken)) == 1 {
			return "token-admin", "token", true
		}
	}

	// 2. HttpOnly Session Cookie
	rawCookie, err := c.Cookie(adminSessionCookieName)
	if err != nil || strings.TrimSpace(rawCookie) == "" {
		return "", "", false
	}
	var sess GatewayAdminSession
	if err := s.db.Where("token_hash = ?", hashSecret(strings.TrimSpace(rawCookie))).First(&sess).Error; err != nil {
		return "", "", false
	}
	if !sess.ExpiresAt.After(time.Now()) {
		_ = s.db.Delete(&sess).Error
		return "", "", false
	}
	return sess.Username, "cookie", true
}

func (s *Server) handleAdminLogin(c *gin.Context) {
	ip := strings.TrimSpace(c.ClientIP())
	if ip == "" {
		ip = "unknown"
	}
	if allowed, retryAfter := s.loginLimiter.allow(ip); !allowed {
		c.Header("Retry-After", fmt.Sprintf("%d", int(retryAfter.Seconds())))
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error": fmt.Sprintf("登录尝试过于频繁，请 %d 秒后重试", int(retryAfter.Seconds())),
		})
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	user := strings.TrimSpace(req.Username)
	pass := req.Password
	if user == "" || pass == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请输入用户名和密码"})
		return
	}

	var acc GatewayAdminAccount
	if err := s.db.Where("username = ?", user).First(&acc).Error; err != nil {
		s.loginLimiter.recordFailure(ip)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "用户名或密码错误"})
		return
	}
	if !verifyPasswordPBKDF2(pass, acc.PasswordSalt, acc.PasswordHash) {
		s.loginLimiter.recordFailure(ip)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "用户名或密码错误"})
		return
	}

	s.loginLimiter.reset(ip)
	rawToken, err := s.issueAdminSession(acc.Username)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建登录会话失败"})
		return
	}
	setAdminSessionCookie(c, rawToken, int(adminSessionTTL.Seconds()))
	c.JSON(http.StatusOK, gin.H{
		"ok":       true,
		"username": acc.Username,
	})
}

func (s *Server) handleAdminLogout(c *gin.Context) {
	if rawCookie, err := c.Cookie(adminSessionCookieName); err == nil && strings.TrimSpace(rawCookie) != "" {
		_ = s.db.Where("token_hash = ?", hashSecret(strings.TrimSpace(rawCookie))).Delete(&GatewayAdminSession{}).Error
	}
	setAdminSessionCookie(c, "", -1)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *Server) handleAdminMe(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"authenticated": true,
		"username":      c.GetString("hexpool_admin_user"),
		"auth_mode":     c.GetString("hexpool_admin_mode"),
	})
}

func (s *Server) handleAdminChangePassword(c *gin.Context) {
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if len(strings.TrimSpace(req.NewPassword)) < 8 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "新密码长度不能少于 8 位"})
		return
	}

	var acc GatewayAdminAccount
	user := c.GetString("hexpool_admin_user")
	query := s.db
	if user != "" && c.GetString("hexpool_admin_mode") == "cookie" {
		query = query.Where("username = ?", user)
	}
	if err := query.Order("id ASC").First(&acc).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "admin account not found"})
		return
	}
	if c.GetString("hexpool_admin_mode") != "token" {
		if !verifyPasswordPBKDF2(req.OldPassword, acc.PasswordSalt, acc.PasswordHash) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "原密码不正确"})
			return
		}
	}

	salt, hash, err := hashPasswordPBKDF2(req.NewPassword)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "密码加密失败"})
		return
	}
	if err := s.db.Model(&GatewayAdminAccount{}).Where("id = ?", acc.ID).Updates(map[string]any{
		"password_salt": salt,
		"password_hash": hash,
	}).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "更新密码失败"})
		return
	}

	// Revoke all old sessions and issue a fresh cookie for current caller
	_ = s.db.Where("username = ?", acc.Username).Delete(&GatewayAdminSession{}).Error
	if c.GetString("hexpool_admin_mode") == "cookie" {
		if rawToken, err := s.issueAdminSession(acc.Username); err == nil {
			setAdminSessionCookie(c, rawToken, int(adminSessionTTL.Seconds()))
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
