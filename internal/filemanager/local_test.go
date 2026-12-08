package filemanager

import (
	"os"
	"path/filepath"
	"testing"
)

func newTestService(t *testing.T) (*LocalService, string) {
	t.Helper()
	root := t.TempDir()
	service, err := NewLocalService([]Root{{Name: "test", Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	return service, root
}

func TestLocalServiceRejectsPathsOutsideRoot(t *testing.T) {
	service, root := newTestService(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../outside", "/etc", "escape"} {
		if _, err := service.List("test", path, ""); err == nil {
			t.Fatalf("expected path %q to be rejected", path)
		}
	}
}

func TestLocalServiceOperations(t *testing.T) {
	service, root := newTestService(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := service.MakeDir("test", "", "folder"); err != nil {
		t.Fatal(err)
	}
	if err := service.Copy("test", []string{"a.txt"}, "folder"); err != nil {
		t.Fatal(err)
	}
	if err := service.Rename("test", "folder/a.txt", "b.txt"); err != nil {
		t.Fatal(err)
	}
	if err := service.Move("test", []string{"folder/b.txt"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := service.Delete("test", []string{"a.txt", "b.txt", "folder"}); err != nil {
		t.Fatal(err)
	}
	entries, err := service.List("test", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty root, got %+v", entries)
	}
}

func TestLocalServiceRejectsCopyIntoItself(t *testing.T) {
	service, root := newTestService(t)
	if err := os.MkdirAll(filepath.Join(root, "folder", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := service.Copy("test", []string{"folder"}, "folder/child"); err == nil {
		t.Fatal("expected copy into source directory to fail")
	}
}
