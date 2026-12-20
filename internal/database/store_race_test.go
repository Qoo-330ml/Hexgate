package database

import (
	"path/filepath"
	"sync"
	"testing"

	"go.uber.org/zap"
)

func TestGlobalStoreConcurrentLifecycleAndLogApiEvent(t *testing.T) {
	t.Cleanup(func() {
		_ = Close()
	})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = GetDB()
					LogApiEvent(EventCDNRedirect, CategoryCDN, "GET", "https://example.test/video.mkv", "", "", 302, 1, true, "", "127.0.0.1", nil)
				}
			}
		}()
	}

	for i := range 3 {
		dbPath := filepath.Join(t.TempDir(), "race.db")
		store, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("InitStore #%d failed: %v", i, err)
		}
		if GetStore() != store {
			close(stop)
			wg.Wait()
			t.Fatalf("GetStore #%d did not return initialized store", i)
		}
		if err := store.Close(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("Close #%d failed: %v", i, err)
		}
		if GetStore() != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("GetStore #%d should be nil after Close", i)
		}
	}

	close(stop)
	wg.Wait()
}
