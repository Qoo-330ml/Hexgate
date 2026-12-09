package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestLoginAdminOnlyRejectsNonAdminEvenWhenEmbyConfigured(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevConfigPath := configPath
	prevStore := store
	defer func() {
		configPath = prevConfigPath
		store = prevStore
	}()
	store = nil

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &gcfg.Config{}
	cfg.Admin.User = "admin"
	cfg.Admin.Password = "secret123"
	cfg.Emby.URL = "http://127.0.0.1:8096"
	cfg.Emby.APIKey = "emby-key"
	if err := gcfg.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	configPath = cfgPath

	r := gin.New()
	r.POST("/api/login", login)

	// Non-admin user must be rejected with 401 without calling Emby.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"viewer","password":"any"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for non-admin login, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Admin credentials must succeed.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"admin","password":"secret123"}`))
	req2.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin login, got %d (%s)", rec2.Code, rec2.Body.String())
	}
}

func TestAuthMiddlewareRejectsViewerToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, sessionClaims{
		User:       "alice",
		Role:       roleUser,
		EmbyUserID: "emby-1",
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	tokenStr, err := token.SignedString(jwtSecret)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}

	r := gin.New()
	r.GET("/api/session", authMiddleware(), sessionInfo)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	req.Header.Set("Authorization", "Bearer "+tokenStr)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer token, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestAuthMiddlewareRejectsEmptyRoleAndPersistsRandomJWTSecret(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("JWT_SECRET", "")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	s1 := loadOrCreateJWTSecret(cfgPath, nil)
	s2 := loadOrCreateJWTSecret(cfgPath, nil)
	if string(s1) == "hexgate_jwt_secret_key" || len(s1) < 32 {
		t.Fatalf("expected strong random persisted JWT secret, got len=%d", len(s1))
	}
	if string(s1) != string(s2) {
		t.Fatalf("expected persisted JWT secret to stay stable across restarts")
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, sessionClaims{
		User: "admin",
		Role: "",
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	tokenStr, err := token.SignedString(jwtSecret)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	r := gin.New()
	r.GET("/api/session", authMiddleware(), sessionInfo)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	req.Header.Set("Authorization", "Bearer "+tokenStr)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for empty role token, got %d (%s)", rec.Code, rec.Body.String())
	}
}
