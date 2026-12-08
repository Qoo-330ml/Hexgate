package plugins

import (
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

func TestGuestCleanupFilesOldestFirstUntilLowWatermark(t *testing.T) {
	files := []models.File{
		{ID: "new", Name: "new.mkv", Size: 15, CreateTime: 30},
		{ID: "dir", Name: "folder", IsDirFlag: 1, CreateTime: 1},
		{ID: "middle", Name: "middle.mkv", Size: 10, CreateTime: 20},
		{ID: "old", Name: "old.mkv", Size: 20, ModTime: 10},
	}

	got := guestCleanupFiles(files, 80, 55)
	if len(got) != 2 || got[0].ID != "old" || got[1].ID != "middle" {
		t.Fatalf("guestCleanupFiles() = %#v", got)
	}
}

func TestGuestCleanupCachedFilesUsesNestedRecords(t *testing.T) {
	files := []database.RemoteFileCache{
		{FileID: "new", Path: "Hexgate/tv/new.mkv", Size: 15, UpdatedAt: time.Unix(30, 0)},
		{FileID: "old", Path: "Hexgate/movie/old.mkv", Size: 20, UpdatedAt: time.Unix(10, 0)},
		{FileID: "middle", Path: "Hexgate/tv/middle.mkv", Size: 10, UpdatedAt: time.Unix(20, 0)},
	}

	got := guestCleanupCachedFiles(files, 80, 55)
	if len(got) != 2 || got[0].ID != "old" || got[1].ID != "middle" {
		t.Fatalf("guestCleanupCachedFiles() = %#v", got)
	}
}
