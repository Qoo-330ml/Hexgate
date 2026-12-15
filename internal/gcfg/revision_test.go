package gcfg

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestSaveIfMatchOptimisticLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")

	cfg1 := &Config{}
	cfg1.Admin.User = "alice"
	rev1, _, err := SaveIfMatch(path, cfg1, "")
	if err != nil {
		t.Fatalf("initial SaveIfMatch failed: %v", err)
	}
	if rev1 == "" {
		t.Fatalf("expected non-empty revision")
	}

	loaded, loadedRev, err := LoadWithRevision(path)
	if err != nil {
		t.Fatalf("LoadWithRevision failed: %v", err)
	}
	if loadedRev != rev1 {
		t.Fatalf("loaded revision = %q, want %q", loadedRev, rev1)
	}
	if loaded.Admin.User != "alice" {
		t.Fatalf("loaded user = %q, want alice", loaded.Admin.User)
	}

	// Matching revision (including ETag quotes / W/ prefix) should succeed.
	loaded.Admin.User = "bob"
	rev2, _, err := SaveIfMatch(path, loaded, `W/"`+rev1+`"`)
	if err != nil {
		t.Fatalf("SaveIfMatch with matching revision failed: %v", err)
	}
	if rev2 == rev1 {
		t.Fatalf("expected revision to advance after content change")
	}

	// Stale revision should fail with ErrConfigRevisionConflict and return latest revision.
	loaded.Admin.User = "charlie"
	_, currentRev, err := SaveIfMatch(path, loaded, rev1)
	if !errors.Is(err, ErrConfigRevisionConflict) {
		t.Fatalf("expected ErrConfigRevisionConflict, got %v", err)
	}
	if currentRev != rev2 {
		t.Fatalf("conflict currentRev = %q, want %q", currentRev, rev2)
	}

	// Verify disk content was not overwritten by conflicted write.
	afterConflict, _, err := LoadWithRevision(path)
	if err != nil {
		t.Fatalf("LoadWithRevision after conflict failed: %v", err)
	}
	if afterConflict.Admin.User != "bob" {
		t.Fatalf("expected disk user to remain bob, got %q", afterConflict.Admin.User)
	}
}
