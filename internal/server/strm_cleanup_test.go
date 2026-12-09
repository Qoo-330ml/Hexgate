package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestCleanupGeneratedStrmDeletesOnlyFullRunOrphans(t *testing.T) {
	root := t.TempDir()
	keep := filepath.Join(root, "movie", "keep.strm")
	keepTwo := filepath.Join(root, "movie", "keep-2.strm")
	keepThree := filepath.Join(root, "movie", "keep-3.strm")
	keepFour := filepath.Join(root, "movie", "keep-4.strm")
	orphan := filepath.Join(root, "movie", "orphan.strm")
	nested := filepath.Join(root, "other-task")
	writeStrmCleanupTestFile(t, keep)
	writeStrmCleanupTestFile(t, keepTwo)
	writeStrmCleanupTestFile(t, keepThree)
	writeStrmCleanupTestFile(t, keepFour)
	writeStrmCleanupTestFile(t, orphan)
	writeStrmCleanupTestFile(t, filepath.Join(root, "movie", "poster.jpg"))
	writeStrmCleanupTestFile(t, filepath.Join(nested, "owned.strm"))

	deleted, err := cleanupGeneratedStrm(root, []string{
		filepath.Join("movie", "keep.strm"),
		filepath.Join("movie", "keep-2.strm"),
		filepath.Join("movie", "keep-3.strm"),
		filepath.Join("movie", "keep-4.strm"),
	}, nested)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("expected STRM removed unexpectedly: %v", err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nested, "owned.strm")); err != nil {
		t.Fatalf("nested STRM removed unexpectedly: %v", err)
	}
}

func TestCleanupGeneratedStrmSkipsLowCoverage(t *testing.T) {
	root := t.TempDir()
	expected := filepath.Join(root, "movie", "keep.strm")
	writeStrmCleanupTestFile(t, expected)
	for i := 0; i < 9; i++ {
		writeStrmCleanupTestFile(t, filepath.Join(root, "movie", "orphan-"+string(rune('a'+i))+".strm"))
	}

	deleted, err := cleanupGeneratedStrm(root, []string{filepath.Join("movie", "keep.strm")})
	if !errors.Is(err, errUnsafeStrmCleanup) {
		t.Fatalf("cleanup error = %v, want unsafe cleanup error", err)
	}
	if deleted != 0 {
		t.Fatalf("deleted = %d, want 0", deleted)
	}
	for i := 0; i < 9; i++ {
		path := filepath.Join(root, "movie", "orphan-"+string(rune('a'+i))+".strm")
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("orphan %s was removed: %v", path, statErr)
		}
	}
}

func TestStrmOutputTaskCountDetectsSharedOutput(t *testing.T) {
	root := t.TempDir()
	cfg := &gcfg.Config{Strm: gcfg.StrmConfig{OutputDir: root, Tasks: []gcfg.StrmTask{
		{Enabled: true, OutputDir: root},
		{Enabled: true, OutputDir: root},
		{Enabled: false, OutputDir: root},
	}}}
	absolute, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := strmOutputTaskCount(cfg, absolute); got != 3 {
		t.Fatalf("task count = %d, want 3 (including disabled task to protect shared output dir)", got)
	}
}

func writeStrmCleanupTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("test"), 0644); err != nil {
		t.Fatal(err)
	}
}
