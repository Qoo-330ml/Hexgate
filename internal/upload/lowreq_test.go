package upload

import (
	"context"
	"fmt"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type mockUploadPathDriver struct {
	byPath         map[string]*vfs.File
	getByPathCalls int
	listCalls      int
	mkdirCalls     int
}

func (m *mockUploadPathDriver) GetFileByPath(_ context.Context, path string) (*vfs.File, error) {
	m.getByPathCalls++
	if f, ok := m.byPath[normalizeRemotePath(path)]; ok {
		cp := *f
		return &cp, nil
	}
	return nil, fmt.Errorf("not found: %s", path)
}

func (m *mockUploadPathDriver) ListFiles(_ context.Context, _ string) ([]vfs.File, error) {
	m.listCalls++
	return nil, nil
}

func (m *mockUploadPathDriver) MakeDir(_ context.Context, parentID, dirName string) (*vfs.File, error) {
	m.mkdirCalls++
	return &vfs.File{ID: "new_" + dirName, CID: parentID, Name: dirName, IsDirFlag: 1}, nil
}

func (m *mockUploadPathDriver) UploadFile(_ context.Context, _, _ string) (*vfs.UploadResult, error) {
	return nil, nil
}

func (m *mockUploadPathDriver) TryRapidUpload(_ context.Context, _, _ string) (*vfs.UploadResult, bool, error) {
	return nil, false, nil
}

func (m *mockUploadPathDriver) Delete(_ context.Context, _ ...string) error { return nil }
func (m *mockUploadPathDriver) LoginCheck() error                           { return nil }

func TestUploaderResolveAndEnsureDirUsesGetFileByPath(t *testing.T) {
	u := &Uploader{}
	drv := &mockUploadPathDriver{
		byPath: map[string]*vfs.File{
			"video/tv/Show/Season 1": {ID: "cid_s1", Name: "Season 1", IsDirFlag: 1},
		},
	}

	id, err := u.resolveRemoteDir(context.Background(), drv, "/video/tv/Show/Season 1")
	if err != nil || id != "cid_s1" {
		t.Fatalf("resolveRemoteDir expected cid_s1, got id=%q err=%v", id, err)
	}
	if drv.getByPathCalls != 1 || drv.listCalls != 0 {
		t.Fatalf("expected 1 GetFileByPath and 0 ListFiles, got getByPath=%d list=%d", drv.getByPathCalls, drv.listCalls)
	}

	drv.getByPathCalls = 0
	id2, err := u.ensureRemoteDir(context.Background(), drv, nil, "/video/tv/Show/Season 1")
	if err != nil || id2 != "cid_s1" {
		t.Fatalf("ensureRemoteDir expected cid_s1, got id=%q err=%v", id2, err)
	}
	if drv.getByPathCalls != 1 || drv.listCalls != 0 {
		t.Fatalf("expected 1 GetFileByPath and 0 ListFiles, got getByPath=%d list=%d", drv.getByPathCalls, drv.listCalls)
	}
}
