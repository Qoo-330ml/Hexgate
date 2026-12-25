package upload

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"go.uber.org/zap"
)

type webdavNoRapidUploadDriver struct {
	fakeUploadDriver
}

func (d *webdavNoRapidUploadDriver) Kind() vfs.Kind            { return vfs.KindWebDAV }
func (d *webdavNoRapidUploadDriver) GetAccountName() string    { return "webdav-nas" }
func (d *webdavNoRapidUploadDriver) SupportsRapidUpload() bool { return false }

func TestUploadSkipsFullDiskHashForNonRapidNoSHA1DriverAndReusesManifest(t *testing.T) {
	localDir := t.TempDir()
	filePath := filepath.Join(localDir, "movie.mkv")
	if err := os.WriteFile(filePath, []byte("sample-video-payload"), 0o644); err != nil {
		t.Fatalf("write sample file: %v", err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("stat sample file: %v", err)
	}

	drv := &webdavNoRapidUploadDriver{}
	if shouldPaceUploadDriver(drv) {
		t.Fatal("expected WebDAV driver to skip hardcoded 115 uploadFileInterval pacing")
	}

	u := &Uploader{
		logger:   zap.NewNop().Sugar(),
		progress: make(map[int]*TaskProgress),
	}
	task := gcfg.UploadTask{
		Name:        "WebDAV Sync",
		DriverName:  "webdav-nas",
		LocalPath:   localDir,
		RemotePath:  "/Media",
		RapidUpload: false,
	}
	lf := FileEntry{
		RelPath: "movie.mkv",
		AbsPath: filePath,
		Size:    info.Size(),
		ModTime: info.ModTime(),
		Status:  StatusPending,
	}
	u.progress[0] = &TaskProgress{
		TaskName: task.Name,
		Total:    1,
		Files:    []FileEntry{lf},
	}

	manifest := &uploadManifest{Version: 1, Entries: make(map[string]uploadManifestEntry)}
	_, _, abortErr := u.processFileWithDefer(
		context.Background(),
		drv,
		nil,
		0,
		0,
		lf,
		"remote-dir",
		task,
		map[string]*vfs.File{},
		false,
		manifest,
		nil,
		false,
	)
	if abortErr != nil {
		t.Fatalf("unexpected abortErr: %v", abortErr)
	}
	if drv.uploadCalls != 1 {
		t.Fatalf("expected 1 UploadFile call, got %d", drv.uploadCalls)
	}
	if got := u.progress[0].Files[0].LocalSHA1; got != "" {
		t.Fatalf("expected on-demand hashing to skip full-disk SHA1 for non-rapid WebDAV upload, got %q", got)
	}
	// Manifest must still record the uploaded file by size+mtime so the next run skips it.
	pending := u.pendingFilesAfterUploadHistoryOffset(context.Background(), drv, nil, 0, task, []FileEntry{lf}, 0, manifest)
	if len(pending) != 0 {
		t.Fatalf("expected uploaded hashless manifest entry to be reused on next scan, got %d pending", len(pending))
	}
}
