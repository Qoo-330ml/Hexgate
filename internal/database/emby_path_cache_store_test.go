package database

import (
	"errors"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestEmbyPathCacheStoreGet(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&EmbyPathCache{}); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}

	store := NewEmbyPathCacheStore()
	if err := store.Set(db, "329488", "/media/movie.mkv"); err != nil {
		t.Fatalf("set cache: %v", err)
	}

	got, err := store.Get(db, "329488")
	if err != nil {
		t.Fatalf("get cached path: %v", err)
	}
	if got != "/media/movie.mkv" {
		t.Fatalf("cached path = %q, want %q", got, "/media/movie.mkv")
	}

	_, err = store.Get(db, "missing")
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing cache error = %v, want ErrRecordNotFound", err)
	}
}
