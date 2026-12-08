package database

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestEmbyInviteConsumeAllowsOnlyMaxUses(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&EmbyInvite{}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.Create(&EmbyInvite{Code: "once", ExpiresAt: time.Now().Add(time.Hour), MaxUses: 1, IsActive: true}).Error; err != nil {
		t.Fatal(err)
	}

	store := NewEmbyInviteStore()
	var successes atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if store.Consume(db, "once") == nil {
				successes.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := successes.Load(); got != 1 {
		t.Fatalf("successful consumes = %d, want 1", got)
	}
	if err := store.Release(db, "once"); err != nil {
		t.Fatal(err)
	}
	if err := store.Consume(db, "once"); err != nil {
		t.Fatalf("consume after release: %v", err)
	}
}
