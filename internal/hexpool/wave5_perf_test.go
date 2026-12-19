package hexpool

import (
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

func TestPublishFilterLazyOrganizerHintsNotLoadedUntilLookup(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lazy_hints.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&database.OrganizerRecord{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	if err := db.Create(&database.OrganizerRecord{
		Status:     "success",
		TargetPath: "/Media/Movies/Inception (2010)/Inception.2010.mkv",
		SHA1:       "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		TMDBID:     27205,
		MediaType:  "movie",
		TMDBTitle:  "Inception",
		TMDBYear:   2010,
	}).Error; err != nil {
		t.Fatalf("seed organizer record: %v", err)
	}

	var queries atomic.Int64
	_ = db.Callback().Query().After("gorm:query").Register("wave5:lazy_hints", func(tx *gorm.DB) {
		queries.Add(1)
	})

	filter := newPublishFilter(gcfg.HexPoolConfig{}, db)
	if got := queries.Load(); got != 0 {
		t.Fatalf("NewPublishFilter must not eagerly scan organizer_records, got %d queries", got)
	}

	hint, ok := filter.LookupOrganizerHint("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "/Media/Movies/Inception (2010)/Inception.2010.mkv")
	if !ok || hint.TMDBID != 27205 || hint.TMDBTitle != "Inception" {
		t.Fatalf("expected lazy hint match, got ok=%v hint=%+v", ok, hint)
	}
	afterFirst := queries.Load()
	if afterFirst == 0 {
		t.Fatalf("expected lazy organizer_records query on first lookup")
	}

	// Second lookup must reuse cached map with 0 extra queries
	_, _ = filter.LookupOrganizerHint("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "/Media/Movies/Inception (2010)/Inception.2010.mkv")
	if got := queries.Load(); got != afterFirst {
		t.Fatalf("expected 0 extra queries on subsequent lookup, got %d vs %d", got, afterFirst)
	}
}

func TestDownloadURLCacheAndReceiveDirCacheBounded(t *testing.T) {
	urlCache := NewDownloadURLCache(5 * time.Minute)
	for i := 0; i < maxDownloadURLEntries*2+100; i++ {
		urlCache.Set("drv", fmt.Sprintf("pc-%d", i), "ua", &vfs.DownloadInfo{
			URL: fmt.Sprintf("https://cdn.example.com/%d", i),
		})
	}
	urlCache.mu.Lock()
	urlLen := len(urlCache.entries)
	urlCache.mu.Unlock()
	if urlLen > maxDownloadURLEntries {
		t.Fatalf("DownloadURLCache exceeded cap: len=%d cap=%d", urlLen, maxDownloadURLEntries)
	}

	rc := newReceiveDirCache(time.Minute)
	for i := 0; i < maxReceiveDirCacheEntries*2+50; i++ {
		key := fmt.Sprintf("drv:/dir-%d", i)
		rc.SetDir(key, &vfs.File{ID: fmt.Sprintf("id-%d", i)})
		rc.SetSHA1Map(key, map[string]string{fmt.Sprintf("%040X", i): fmt.Sprintf("fid-%d", i)})
	}
	rc.mu.Lock()
	dirLen := len(rc.dirs)
	existingLen := len(rc.existing)
	rc.mu.Unlock()
	if dirLen > maxReceiveDirCacheEntries {
		t.Fatalf("receiveDirCache.dirs exceeded cap: len=%d cap=%d", dirLen, maxReceiveDirCacheEntries)
	}
	if existingLen > maxReceiveDirCacheEntries {
		t.Fatalf("receiveDirCache.existing exceeded cap: len=%d cap=%d", existingLen, maxReceiveDirCacheEntries)
	}
}
