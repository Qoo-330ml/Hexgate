package server

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

const (
	roleAdmin = "admin"
	roleUser  = "user"
)

type sessionClaims struct {
	User       string `json:"user"`
	Role       string `json:"role"`
	EmbyUserID string `json:"emby_user_id,omitempty"`
	jwt.RegisteredClaims
}

func authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
		tokenStr, hasBearer := strings.CutPrefix(authHeader, "Bearer ")
		tokenStr = strings.TrimSpace(tokenStr)
		if !hasBearer || tokenStr == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "未授权"})
			return
		}
		claims := &sessionClaims{}
		token, err := jwt.ParseWithClaims(tokenStr, claims, func(token *jwt.Token) (interface{}, error) {
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
			}
			return jwtSecret, nil
		})
		if err != nil || !token.Valid {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "未授权"})
			return
		}
		if claims.Role != roleAdmin {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "仅管理员可访问"})
			return
		}
		c.Set("session", claims)
		c.Next()
	}
}

func adminOnlyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := currentSession(c)
		if !ok || claims.Role != roleAdmin {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "仅管理员可访问"})
			return
		}
		c.Next()
	}
}

func currentSession(c *gin.Context) (*sessionClaims, bool) {
	value, ok := c.Get("session")
	if !ok {
		return nil, false
	}
	claims, ok := value.(*sessionClaims)
	return claims, ok
}

func parseUserBearerClaims(c *gin.Context) (*sessionClaims, bool) {
	authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
	tokenStr, hasBearer := strings.CutPrefix(authHeader, "Bearer ")
	tokenStr = strings.TrimSpace(tokenStr)
	if !hasBearer || tokenStr == "" {
		return nil, false
	}
	claims := &sessionClaims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return jwtSecret, nil
	})
	if err != nil || !token.Valid {
		return nil, false
	}
	if claims.Role != roleUser || strings.TrimSpace(claims.EmbyUserID) == "" {
		return nil, false
	}
	return claims, true
}

func userAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		claims, ok := parseUserBearerClaims(c)
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "请先使用 Emby 账号登录个人中心"})
			return
		}
		c.Set("user_session", claims)
		c.Next()
	}
}

func currentUserSession(c *gin.Context) (*sessionClaims, bool) {
	value, ok := c.Get("user_session")
	if !ok {
		return nil, false
	}
	claims, ok := value.(*sessionClaims)
	return claims, ok
}

func issueUserToken(embyUserID, embyUserName string) (string, time.Time, error) {
	expiresAt := time.Now().Add(24 * time.Hour)
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, sessionClaims{
		User:       embyUserName,
		Role:       roleUser,
		EmbyUserID: embyUserID,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expiresAt),
		},
	})
	tokenStr, err := token.SignedString(jwtSecret)
	return tokenStr, expiresAt, err
}

func login(c *gin.Context) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	user := req.Username

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}

	userMatch := subtle.ConstantTimeCompare([]byte(user), []byte(cfg.Admin.User)) == 1
	passMatch := subtle.ConstantTimeCompare([]byte(req.Password), []byte(cfg.Admin.Password)) == 1
	if !userMatch || !passMatch {
		if store != nil {
			hexlog.New("warn", "system", "auth.login_failed").
				Narrative("管理员账号「%s」登录失败（用户名或密码错误），来源 IP %s", firstNonEmpty(user, "空"), c.ClientIP()).
				Group("认证", hexlog.F("账号", firstNonEmpty(user, "空")), hexlog.Mono("客户端 IP", c.ClientIP()), hexlog.F("原因", "用户名或密码错误")).
				Emit(store)
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "用户名或密码错误"})
		return
	}
	if store != nil {
		hexlog.New("success", "system", "auth.login_ok").
			Narrative("管理员「%s」已登录管理控制台（来源 IP %s）", user, c.ClientIP()).
			Group("认证", hexlog.F("账号", user), hexlog.Mono("客户端 IP", c.ClientIP())).
			Emit(store)
	}

	expiresAt := time.Now().Add(7 * 24 * time.Hour)
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, sessionClaims{
		User: user,
		Role: roleAdmin,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expiresAt),
		},
	})
	tokenStr, err := token.SignedString(jwtSecret)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "生成令牌失败"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"token": tokenStr, "user": user, "role": roleAdmin})
}

func sessionInfo(c *gin.Context) {
	claims, ok := currentSession(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "未授权"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"user":         claims.User,
		"role":         claims.Role,
		"emby_user_id": claims.EmbyUserID,
	})
}
