package p115

import (
	"testing"
	"time"
)

func TestDirCacheSurgicalInvalidationPreservesUnrelatedDirs(t *testing.T) {
	drv := &Driver115{}
	drv.storeCachedDirCID("HexGate收件箱", "cid_inbox")
	drv.storeCachedDirCID("video", "cid_video")
	drv.storeCachedDirCID("video/tv", "cid_tv")
	drv.storeCachedDirCID("video/tv/ShowA", "cid_show_a")
	drv.storeCachedDirCID("video/movie", "cid_movie")
	drv.dirPickCodeCache.Store("cid_tv", "pc_tv")

	// 1. Single-file rename/move/delete IDs are not cached directory CIDs -> 0 evictions.
	if evicted := drv.invalidateDirCacheByIDs(false, "file_1001", "file_1002"); evicted != 0 {
		t.Fatalf("expected 0 evictions for single-file IDs, got %d", evicted)
	}
	if evicted := drv.invalidateDirCacheByIDs(true, "file_2001"); evicted != 0 {
		t.Fatalf("expected 0 evictions for deleted single-file ID, got %d", evicted)
	}
	for path, wantCID := range map[string]string{
		"HexGate收件箱":     "cid_inbox",
		"video":          "cid_video",
		"video/tv":       "cid_tv",
		"video/tv/ShowA": "cid_show_a",
		"video/movie":    "cid_movie",
	} {
		got, ok := drv.loadCachedDirCID(path)
		if !ok || got != wantCID {
			t.Fatalf("expected %s -> %s to remain cached, got (%q, %v)", path, wantCID, got, ok)
		}
	}

	// 2. Deleting/moving a cached directory evicts itself + cached descendants, preserving siblings/ancestors.
	if evicted := drv.invalidateDirCacheByIDs(true, "cid_tv"); evicted != 2 {
		t.Fatalf("expected 2 evicted entries (video/tv + descendant), got %d", evicted)
	}
	if _, ok := drv.loadCachedDirCID("video/tv"); ok {
		t.Fatalf("video/tv should have been evicted")
	}
	if _, ok := drv.loadCachedDirCID("video/tv/ShowA"); ok {
		t.Fatalf("video/tv/ShowA descendant should have been evicted")
	}
	if _, ok := drv.dirPickCodeCache.Load("cid_tv"); ok {
		t.Fatalf("dirPickCodeCache entry for deleted dir cid_tv should have been evicted")
	}
	for path, wantCID := range map[string]string{
		"HexGate收件箱":  "cid_inbox",
		"video":       "cid_video",
		"video/movie": "cid_movie",
	} {
		got, ok := drv.loadCachedDirCID(path)
		if !ok || got != wantCID {
			t.Fatalf("unrelated path %s should stay cached as %s, got (%q, %v)", path, wantCID, got, ok)
		}
	}
}

func TestDirCacheMakeDirWarmsCacheAndTTLExpires(t *testing.T) {
	drv := &Driver115{dirCacheTTL: 40 * time.Millisecond}
	drv.storeCachedDirCID("video/movie", "cid_movie")

	drv.cacheMadeDir("cid_movie", "Dune (2024)", "cid_dune")
	drv.cacheMadeDir("0", "NewInbox", "cid_new_inbox")

	if got, ok := drv.loadCachedDirCID("video/movie/Dune (2024)"); !ok || got != "cid_dune" {
		t.Fatalf("expected MakeDir child warmed as cid_dune, got (%q, %v)", got, ok)
	}
	if got, ok := drv.loadCachedDirCID("NewInbox"); !ok || got != "cid_new_inbox" {
		t.Fatalf("expected root MakeDir warmed as cid_new_inbox, got (%q, %v)", got, ok)
	}

	time.Sleep(55 * time.Millisecond)
	if _, ok := drv.loadCachedDirCID("video/movie/Dune (2024)"); ok {
		t.Fatalf("expected dirCache entry to expire after TTL")
	}
}
