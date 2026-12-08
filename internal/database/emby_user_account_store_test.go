package database

import (
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestEmbyUserAccountSetExpiryCreatesAndUpsertLoginPreservesExpiry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&EmbyUserAccount{}); err != nil {
		t.Fatal(err)
	}

	store := NewEmbyUserAccountStore()
	expiresAt := time.Date(2026, 6, 24, 0, 0, 0, 0, time.Local)
	if err := store.SetExpiry(db, "user-1", &expiresAt, false); err != nil {
		t.Fatal(err)
	}

	account, err := store.GetByEmbyUserID(db, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if account.ExpiresAt == nil || !account.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("ExpiresAt = %v, want %v", account.ExpiresAt, expiresAt)
	}

	account, err = store.UpsertLogin(db, "user-1", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	if account.ExpiresAt == nil || !account.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("UpsertLogin reset ExpiresAt: got %v, want %v", account.ExpiresAt, expiresAt)
	}

	if err := store.SaveProfile(db, "user-1", "小明", "user@example.com", "/avatar.png", "dark", "8bit"); err != nil {
		t.Fatal(err)
	}
	account, err = store.UpsertLogin(db, "user-1", "Alice2")
	if err != nil {
		t.Fatal(err)
	}
	if account.DisplayName != "小明" || account.Email != "user@example.com" || account.AvatarURL != "/avatar.png" || account.Theme != "dark" || account.UITheme != "8bit" {
		t.Fatalf("UpsertLogin reset profile: %#v", account)
	}
}

func TestUpsertLoginAssignsAndPreservesDiceBearAvatar(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&EmbyUserAccount{}); err != nil {
		t.Fatal(err)
	}

	store := NewEmbyUserAccountStore()
	account, err := store.UpsertLogin(db, "user-1", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(account.AvatarURL, DiceBearAvatarStyleURL+"?seed=") {
		t.Fatalf("AvatarURL = %q, want a DiceBear big-smile URL", account.AvatarURL)
	}
	wantAvatar := DefaultAvatarURL("user-1")
	if account.AvatarURL != wantAvatar {
		t.Fatalf("AvatarURL = %q, want %q", account.AvatarURL, wantAvatar)
	}
	otherAccount, err := store.UpsertLogin(db, "user-2", "Bob")
	if err != nil {
		t.Fatal(err)
	}
	if otherAccount.AvatarURL == account.AvatarURL {
		t.Fatalf("different users received the same AvatarURL: %q", otherAccount.AvatarURL)
	}

	if err := store.SaveProfile(db, "user-1", "Alice", "", "/custom.png", "", ""); err != nil {
		t.Fatal(err)
	}
	account, err = store.UpsertLogin(db, "user-1", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	if account.AvatarURL != "/custom.png" {
		t.Fatalf("custom AvatarURL was overwritten: %q", account.AvatarURL)
	}

	if err := store.SaveProfile(db, "user-1", "Alice", "", "/avater.jpg", "", ""); err != nil {
		t.Fatal(err)
	}
	account, err = store.UpsertLogin(db, "user-1", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	if account.AvatarURL != wantAvatar {
		t.Fatalf("legacy AvatarURL = %q, want %q", account.AvatarURL, wantAvatar)
	}
	if err := db.Model(&EmbyUserAccount{}).Where("emby_user_id = ?", "user-1").Update("avatar_url", LegacyDefaultAvatarURL("user-1")).Error; err != nil {
		t.Fatal(err)
	}
	account, err = store.UpsertLogin(db, "user-1", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	if account.AvatarURL != wantAvatar {
		t.Fatalf("legacy DiceBear AvatarURL = %q, want %q", account.AvatarURL, wantAvatar)
	}
}

func TestDeleteLocalRemovesAccountAndLocalControlState(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&EmbyUserAccount{}, &EmbyUserBanState{}, &EmbyUserGroup{}, &EmbyUserGroupMember{}); err != nil {
		t.Fatal(err)
	}

	if err := db.Create(&EmbyUserAccount{EmbyUserID: "old-user", EmbyUserName: "alice"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&EmbyUserBanState{EmbyUserID: "old-user", Active: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&EmbyUserGroup{ID: "vip", Name: "VIP"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&EmbyUserGroupMember{GroupID: "vip", UserID: "old-user"}).Error; err != nil {
		t.Fatal(err)
	}

	if err := NewEmbyUserAccountStore().DeleteLocal(db, "old-user"); err != nil {
		t.Fatal(err)
	}

	var account EmbyUserAccount
	if err := db.Where("emby_user_id = ?", "old-user").First(&account).Error; err == nil {
		t.Fatal("local account still exists")
	}
	var ban EmbyUserBanState
	if err := db.Where("emby_user_id = ?", "old-user").First(&ban).Error; err == nil {
		t.Fatal("local ban state still exists")
	}
	var member EmbyUserGroupMember
	if err := db.Where("user_id = ?", "old-user").First(&member).Error; err == nil {
		t.Fatal("group membership still exists")
	}
}
