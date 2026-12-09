package organizer

import (
	"context"
	"fmt"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type pathBasedMockDriver struct {
	files map[string]vfs.File
}

func (m *pathBasedMockDriver) ListFiles(_ context.Context, dirID string) ([]vfs.File, error) {
	dir := vfs.CleanPath(dirID)
	var out []vfs.File
	for p, f := range m.files {
		if vfs.ParentPath(p) == dir && p != dir {
			out = append(out, f)
		}
	}
	return out, nil
}

func (m *pathBasedMockDriver) MakeDir(_ context.Context, parentID, dirName string) (*vfs.File, error) {
	p := vfs.JoinPath(vfs.CleanPath(parentID), dirName)
	f := vfs.File{ID: p, Name: dirName, Path: p, IsDirFlag: 1}
	m.files[p] = f
	return &f, nil
}

func (m *pathBasedMockDriver) GetFileInfo(_ context.Context, fileID string) (*vfs.File, error) {
	p := vfs.CleanPath(fileID)
	if f, ok := m.files[p]; ok {
		cp := f
		return &cp, nil
	}
	return nil, fmt.Errorf("not found: %s", fileID)
}

func (m *pathBasedMockDriver) GetFileByPickCode(ctx context.Context, pickCode string) (*vfs.File, error) {
	return m.GetFileInfo(ctx, pickCode)
}

func TestResolveRemoteOrganizerRecordFileFallsBackToCurrentPathForPathBasedVFS(t *testing.T) {
	drv := &pathBasedMockDriver{
		files: map[string]vfs.File{
			"/Movies":                        {ID: "/Movies", Name: "Movies", Path: "/Movies", IsDirFlag: 1},
			"/Movies/Inception (2010)":       {ID: "/Movies/Inception (2010)", Name: "Inception (2010)", Path: "/Movies/Inception (2010)", IsDirFlag: 1},
			"/Movies/Inception (2010)/m.mkv": {ID: "/Movies/Inception (2010)/m.mkv", Name: "m.mkv", Path: "/Movies/Inception (2010)/m.mkv", Size: 2048, PickCode: "/Movies/Inception (2010)/m.mkv"},
		},
	}
	// Simulate a WebDAV/OpenList record whose RemoteFileID/PickCode stored the pre-organize path,
	// while CurrentPath reflects the moved location.
	rec := &database.OrganizerRecord{
		RemoteFileID: "/Inbox/raw.mkv",
		PickCode:     "/Inbox/raw.mkv",
		OriginalPath: "/Inbox/raw.mkv",
		CurrentPath:  "/Movies/Inception (2010)/m.mkv",
		FileSize:     2048,
	}
	cache := newOrganizerPathCache(drv)
	got, err := resolveRemoteOrganizerRecordFile(context.Background(), cache, drv, rec, nil)
	if err != nil {
		t.Fatalf("expected path-based fallback to succeed, got error: %v", err)
	}
	if got == nil || got.ID != "/Movies/Inception (2010)/m.mkv" {
		t.Fatalf("unexpected resolved file: %+v", got)
	}
}
