package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/emby"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestBuildEmbyUserResponsesSkipsBlankUserIDs(t *testing.T) {
	users := buildEmbyUserResponses(
		[]database.EmbyUserAccount{
			{EmbyUserID: "", EmbyUserName: "blank"},
			{EmbyUserID: "  ", EmbyUserName: "spaces"},
			{EmbyUserID: "user-1", EmbyUserName: "Alice", AvatarURL: "/alice.png"},
		},
		[]emby.User{
			{ID: "", Name: "blank from emby"},
			{ID: "user-2", Name: "Bob", IsDisabled: true, PrimaryImageTag: "tag-2"},
		},
		nil,
		2,
	)

	if len(users) != 2 {
		t.Fatalf("len(users) = %d, want 2: %#v", len(users), users)
	}
	for _, user := range users {
		if user.EmbyUserID == "" {
			t.Fatalf("blank Emby user leaked into response: %#v", users)
		}
	}
	byID := map[string]embyUserResponse{}
	for _, user := range users {
		byID[user.EmbyUserID] = user
	}
	if byID["user-1"].AvatarURL != "/alice.png" {
		t.Fatalf("custom AvatarURL = %q, want %q", byID["user-1"].AvatarURL, "/alice.png")
	}
	if byID["user-2"].AvatarURL != embyUserAvatarURL("user-2", "tag-2") {
		t.Fatalf("Emby AvatarURL = %q, want %q", byID["user-2"].AvatarURL, embyUserAvatarURL("user-2", "tag-2"))
	}
}

func TestBuildEmbyUserResponsesMarksOnlyCurrentEmbyUsers(t *testing.T) {
	users := buildEmbyUserResponses(
		[]database.EmbyUserAccount{
			{EmbyUserID: "old-user", EmbyUserName: "alice"},
			{EmbyUserID: "current-user", EmbyUserName: "alice"},
		},
		[]emby.User{{ID: "current-user", Name: "alice"}, {ID: "new-user", Name: "bob"}},
		nil,
		2,
	)

	byID := map[string]embyUserResponse{}
	for _, user := range users {
		byID[user.EmbyUserID] = user
	}
	if byID["old-user"].IsCurrentEmbyUser {
		t.Fatal("old local-only account marked as current Emby user")
	}
	if !byID["current-user"].IsCurrentEmbyUser || !byID["new-user"].IsCurrentEmbyUser {
		t.Fatalf("current Emby users not marked: %#v", byID)
	}
}

func TestDeleteEmbyUserLocalRemovesHexgateRecordWithoutEmbyRequest(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.EmbyUserAccount{}, &database.EmbyUserBanState{}, &database.EmbyUserGroup{}, &database.EmbyUserGroupMember{}, &database.SystemLog{}); err != nil {
		t.Fatal(err)
	}

	oldStore, oldConfigPath, oldLogger := store, configPath, logger
	store = &database.Store{
		DB:               db,
		EmbyUserAccounts: database.NewEmbyUserAccountStore(),
		SystemLogs:       database.NewSystemLogStore(),
	}
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	logger = zap.NewNop().Sugar()
	t.Cleanup(func() {
		store, configPath, logger = oldStore, oldConfigPath, oldLogger
	})
	if err := gcfg.Save(configPath, &gcfg.Config{Cookies: gcfg.CookiesConfig{GuestCookies: []gcfg.CookieEntry{{
		Name: "Alice 115", Cookie: "UID=old", OwnerEmbyUserID: "old-user", EmbyUserID: "old-user",
	}}}}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&database.EmbyUserAccount{EmbyUserID: "old-user", EmbyUserName: "alice"}).Error; err != nil {
		t.Fatal(err)
	}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "user_id", Value: "old-user"}}
	deleteEmbyUserLocal(c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if _, err := store.EmbyUserAccounts.GetByEmbyUserID(db, "old-user"); err == nil {
		t.Fatal("Hexgate account still exists")
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Cookies.GuestCookies) != 0 {
		t.Fatalf("stale personal guest cookie remains: %#v", cfg.Cookies.GuestCookies)
	}
}

func TestBuildEmbyUserResponsesUsesEmbyNameWhenDisplayNameIsUserID(t *testing.T) {
	users := buildEmbyUserResponses(
		[]database.EmbyUserAccount{
			{EmbyUserID: "user-1", EmbyUserName: "user-1", DisplayName: "user-1"},
		},
		[]emby.User{
			{ID: "user-1", Name: "Alice"},
		},
		nil,
		2,
	)

	if len(users) != 1 {
		t.Fatalf("len(users) = %d, want 1: %#v", len(users), users)
	}
	if got, want := users[0].EmbyUserName, "Alice"; got != want {
		t.Fatalf("EmbyUserName = %q, want %q", got, want)
	}
	if got, want := users[0].DisplayName, "Alice"; got != want {
		t.Fatalf("DisplayName = %q, want %q", got, want)
	}
}

func TestBuildEmbyUserResponsesIncludesExpiryStatus(t *testing.T) {
	yesterday := time.Now().AddDate(0, 0, -1)
	tomorrow := time.Now().AddDate(0, 0, 1)

	users := buildEmbyUserResponses(
		[]database.EmbyUserAccount{
			{EmbyUserID: "expired", EmbyUserName: "Expired", ExpiresAt: &yesterday},
			{EmbyUserID: "active", EmbyUserName: "Active", ExpiresAt: &tomorrow},
			{EmbyUserID: "forever", EmbyUserName: "Forever", ExpiresAt: &yesterday, NeverExpires: true},
		},
		nil,
		nil,
		2,
	)

	byID := map[string]embyUserResponse{}
	for _, user := range users {
		byID[user.EmbyUserID] = user
	}
	if !byID["expired"].IsExpired {
		t.Fatalf("expired user IsExpired = false")
	}
	if byID["active"].IsExpired {
		t.Fatalf("active user IsExpired = true")
	}
	if byID["forever"].IsExpired {
		t.Fatalf("never-expire user IsExpired = true")
	}
	if !byID["forever"].NeverExpires {
		t.Fatalf("never-expire flag missing")
	}
}

func TestBuildEmbyUserResponsesIncludesIPThresholds(t *testing.T) {
	users := buildEmbyUserResponses(
		[]database.EmbyUserAccount{
			{EmbyUserID: "default", EmbyUserName: "Default"},
			{EmbyUserID: "custom", EmbyUserName: "Custom", IPThreshold: 4},
		},
		nil,
		nil,
		2,
	)

	byID := map[string]embyUserResponse{}
	for _, user := range users {
		byID[user.EmbyUserID] = user
	}
	if got, want := byID["default"].IPThreshold, 0; got != want {
		t.Fatalf("default IPThreshold = %d, want %d", got, want)
	}
	if got, want := byID["default"].EffectiveIPThreshold, 2; got != want {
		t.Fatalf("default EffectiveIPThreshold = %d, want %d", got, want)
	}
	if got, want := byID["custom"].IPThreshold, 4; got != want {
		t.Fatalf("custom IPThreshold = %d, want %d", got, want)
	}
	if got, want := byID["custom"].EffectiveIPThreshold, 4; got != want {
		t.Fatalf("custom EffectiveIPThreshold = %d, want %d", got, want)
	}
}
