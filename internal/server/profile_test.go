package server

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestSaveAvatarFromDataURLRejectsOversizedImage(t *testing.T) {
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, maxAvatarBytes+1))
	if _, err := saveAvatarFromDataURL(dataURL); err == nil {
		t.Fatal("saveAvatarFromDataURL accepted an image larger than 5 MB")
	}
}

func TestAdminProfilePersistsAndNormalizesLegacyUITheme(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.SystemLog{}); err != nil {
		t.Fatal(err)
	}

	oldStore, oldConfigPath := store, configPath
	store = &database.Store{DB: db, SystemLogs: database.NewSystemLogStore()}
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	t.Cleanup(func() { store, configPath = oldStore, oldConfigPath })

	if err := gcfg.Save(configPath, &gcfg.Config{
		Admin: gcfg.AdminConfig{User: "admin", Password: "old-password"},
	}); err != nil {
		t.Fatal(err)
	}

	body := `{"data":{"display_name":"Hexgate Admin","email":"admin@example.com","avatar_url":"/uploads/avatars/custom.png","theme":"light","ui_theme":"8bit"},"admin":{"user":"admin","password":"new-secret"}}`
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPut, "/api/profile", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("session", &sessionClaims{User: "admin", Role: roleAdmin})
	putProfile(c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Admin.Password != "new-secret" {
		t.Fatalf("admin password = %q, want %q", cfg.Admin.Password, "new-secret")
	}
	if cfg.Profile.DisplayName != "Hexgate Admin" || cfg.Profile.Email != "admin@example.com" || cfg.Profile.Theme != "light" || cfg.Profile.UITheme != "default" {
		t.Fatalf("profile not normalized/persisted: %#v", cfg.Profile)
	}
}
