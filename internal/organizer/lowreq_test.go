package organizer

import (
	"context"
	"fmt"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type mockPathResolverDriver struct {
	byPath         map[string]*vfs.File
	getByPathCalls int
	listCalls      int
	mkdirCalls     int
}

func (m *mockPathResolverDriver) GetFileByPath(_ context.Context, path string) (*vfs.File, error) {
	m.getByPathCalls++
	if f, ok := m.byPath[cleanRemotePath(path)]; ok {
		cp := *f
		return &cp, nil
	}
	return nil, fmt.Errorf("not found: %s", path)
}

func (m *mockPathResolverDriver) ListFiles(_ context.Context, _ string) ([]vfs.File, error) {
	m.listCalls++
	return nil, nil
}

func (m *mockPathResolverDriver) MakeDir(_ context.Context, parentID, dirName string) (*vfs.File, error) {
	m.mkdirCalls++
	return &vfs.File{ID: "new_" + dirName, CID: parentID, Name: dirName, IsDirFlag: 1}, nil
}

func TestOrganizerPathCachePreloadAndGetFileByPath(t *testing.T) {
	drv := &mockPathResolverDriver{
		byPath: map[string]*vfs.File{
			"video/国产剧/一瓯春/Season 1": {ID: "cid_s1", Name: "Season 1", IsDirFlag: 1},
		},
	}
	cache := newOrganizerPathCache(drv)

	// 1. Preload from flat tree entries -> resolveFile & cachedDirectChildren make 0 ListFiles calls
	cache.preloadTree("/incoming", []vfs.File{
		{ID: "cid_show", CID: "cid_in", Name: "Show", Path: "incoming/Show", IsDirFlag: 1},
		{ID: "f1", CID: "cid_show", Name: "Show.S01E01.mkv", Path: "incoming/Show/Show.S01E01.mkv", Size: 1024, Sha1: "AAA"},
	})
	f, err := cache.resolveFile(context.Background(), "/incoming/Show/Show.S01E01.mkv")
	if err != nil || f.ID != "f1" {
		t.Fatalf("expected preloaded file f1, got f=%+v err=%v", f, err)
	}
	children, ok := cache.cachedDirectChildren("/incoming/Show")
	if !ok || len(children) != 1 || children[0].ID != "f1" {
		t.Fatalf("expected cached direct children, got ok=%v children=%+v", ok, children)
	}
	if drv.listCalls != 0 {
		t.Fatalf("expected 0 ListFiles after preloadTree, got %d", drv.listCalls)
	}

	// 2. ensureDir on deep existing path uses 1 GetFileByPath and 0 ListFiles
	dir, err := cache.ensureDir(context.Background(), "/video/国产剧/一瓯春/Season 1")
	if err != nil || dir.ID != "cid_s1" {
		t.Fatalf("expected cid_s1, got dir=%+v err=%v", dir, err)
	}
	if drv.getByPathCalls != 1 || drv.listCalls != 0 {
		t.Fatalf("expected 1 GetFileByPath and 0 ListFiles, got getByPath=%d list=%d", drv.getByPathCalls, drv.listCalls)
	}
}
