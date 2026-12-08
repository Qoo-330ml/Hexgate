package upload

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"go.uber.org/zap"
)

type fakeUploadDriver struct {
	listCalls         int
	makeDirCalls      int
	files             map[string][]models.File
	uploadDirID       string
	uploadCalls       int
	noPickUploadCalls int
}

func (f *fakeUploadDriver) ListFiles(ctx context.Context, dirID string) ([]models.File, error) {
	f.listCalls++
	return f.files[dirID], nil
}

func (f *fakeUploadDriver) MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error) {
	f.makeDirCalls++
	return &models.File{ID: "made-" + dirName, Name: dirName, IsDirFlag: 1}, nil
}

func (f *fakeUploadDriver) UploadFile(ctx context.Context, dirID, localPath string) (*models.UploadResult, error) {
	f.uploadCalls++
	f.uploadDirID = dirID
	return &models.UploadResult{Success: true, FileID: "uploaded-id", FileName: filepath.Base(localPath)}, nil
}

func (f *fakeUploadDriver) UploadFileWithoutPickCode(ctx context.Context, dirID, localPath string) (*models.UploadResult, error) {
	f.noPickUploadCalls++
	f.uploadDirID = dirID
	return &models.UploadResult{Success: true, FileName: filepath.Base(localPath)}, nil
}

func (f *fakeUploadDriver) TryRapidUpload(ctx context.Context, dirID, localPath string) (*models.UploadResult, bool, error) {
	return nil, false, nil
}

func (f *fakeUploadDriver) Delete(ctx context.Context, fileIDs ...string) error {
	return nil
}

func (f *fakeUploadDriver) LoginCheck() error {
	return nil
}

func newTestUploaderWithFile(t *testing.T, relPath, content string) (*Uploader, FileEntry) {
	t.Helper()
	logger := zap.NewNop().Sugar()
	u := NewUploader("", logger)
	tmpDir := t.TempDir()
	absPath := filepath.Join(tmpDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	lf := FileEntry{RelPath: relPath, AbsPath: absPath, Size: int64(len(content)), Status: StatusPending}
	u.progress[0] = &TaskProgress{TaskName: "test", Files: []FileEntry{lf}, Total: 1}
	return u, lf
}

func TestProcessFileMatchesRemoteFileByNameWithinGroupedDirectory(t *testing.T) {
	u, lf := newTestUploaderWithFile(t, "Season 1/a.nfo", "metadata")
	drv := &fakeUploadDriver{}
	remoteFiles := map[string]*models.File{
		"a.nfo": {ID: "remote-a", Name: "a.nfo", Sha1: "4C24B2612E94E2AE622E54397663F2B7BF0A2E17"},
	}

	u.processFile(context.Background(), drv, 0, 0, lf, "season-dir-id", gcfg.UploadTask{Name: "test", RemotePath: "remote"}, remoteFiles, false, nil)

	if drv.uploadCalls != 0 {
		t.Fatalf("expected existing file to be skipped, upload calls=%d", drv.uploadCalls)
	}
	if drv.listCalls != 0 {
		t.Fatalf("processFile should not list directories, list calls=%d", drv.listCalls)
	}
	if got := u.progress[0].Files[0].Status; got != StatusSkipped {
		t.Fatalf("unexpected status: %s", got)
	}
}

func TestResolveRemoteDirDoesNotCreateMissingConfiguredPath(t *testing.T) {
	u := NewUploader("", zap.NewNop().Sugar())
	drv := &fakeUploadDriver{
		files: map[string][]models.File{
			"0": {
				{ID: "video-id", Name: "video", IsDirFlag: 1},
			},
			"video-id": {},
		},
	}

	_, err := u.resolveRemoteDir(context.Background(), drv, "video/missing")
	if err == nil {
		t.Fatal("expected missing remote directory to fail")
	}
	if drv.makeDirCalls != 0 {
		t.Fatalf("resolveRemoteDir should not create directories, makeDir calls=%d", drv.makeDirCalls)
	}
	if drv.uploadCalls != 0 || drv.noPickUploadCalls != 0 {
		t.Fatalf("missing remote directory should not upload, upload calls=%d no-pick calls=%d", drv.uploadCalls, drv.noPickUploadCalls)
	}
}

func TestResolveRemoteDirReturnsExistingDirectoryID(t *testing.T) {
	u := NewUploader("", zap.NewNop().Sugar())
	drv := &fakeUploadDriver{
		files: map[string][]models.File{
			"0": {
				{ID: "video-id", Name: "video", IsDirFlag: 1},
			},
			"video-id": {
				{ID: "movies-id", Name: "movies", IsDirFlag: 1},
			},
		},
	}

	dirID, err := u.resolveRemoteDir(context.Background(), drv, "video/movies")
	if err != nil {
		t.Fatalf("expected existing remote directory: %v", err)
	}
	if dirID != "movies-id" {
		t.Fatalf("unexpected dir id: %s", dirID)
	}
	if drv.makeDirCalls != 0 {
		t.Fatalf("resolveRemoteDir should not create directories, makeDir calls=%d", drv.makeDirCalls)
	}
}

func TestProcessFileUsesGroupedDirectoryIDWithoutRelistingSubdir(t *testing.T) {
	u, lf := newTestUploaderWithFile(t, "Season 1/a.nfo", "new metadata")
	drv := &fakeUploadDriver{}

	u.processFile(context.Background(), drv, 0, 0, lf, "season-dir-id", gcfg.UploadTask{Name: "test", RemotePath: "remote"}, map[string]*models.File{}, false, nil)

	if drv.uploadCalls != 1 {
		t.Fatalf("expected one upload, calls=%d", drv.uploadCalls)
	}
	if drv.uploadDirID != "season-dir-id" {
		t.Fatalf("uploaded to wrong dir: %s", drv.uploadDirID)
	}
	if drv.listCalls != 0 {
		t.Fatalf("processFile should not list directories, list calls=%d", drv.listCalls)
	}
}

func TestProcessFileCanDeferNormalUploadPickCodeLookup(t *testing.T) {
	u, lf := newTestUploaderWithFile(t, "movie.bin", "new media")
	drv := &fakeUploadDriver{}

	candidate := u.processFile(context.Background(), drv, 0, 0, lf, "dir-id", gcfg.UploadTask{Name: "test", RemotePath: "remote"}, map[string]*models.File{}, true, nil)

	if drv.noPickUploadCalls != 1 {
		t.Fatalf("expected upload without pickcode, calls=%d", drv.noPickUploadCalls)
	}
	if drv.uploadCalls != 0 {
		t.Fatalf("expected normal upload path to be skipped, calls=%d", drv.uploadCalls)
	}
	if candidate == nil {
		t.Fatal("expected STRM candidate")
	}
	if candidate.PickCode != "" {
		t.Fatalf("expected deferred pickcode to stay empty, got %q", candidate.PickCode)
	}
}

func TestShouldDeferNormalUploadPickCodeAtThreshold(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := `
system:
  host: http://127.0.0.1:2083
strm:
  strm_exts: [".bin"]
  tasks:
    - name: movies
      enabled: true
      path: remote
      strm_format: pickcode
`
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	u := NewUploader(configPath, zap.NewNop().Sugar())
	pending := []indexedFile{
		{File: FileEntry{RelPath: "a.bin"}},
		{File: FileEntry{RelPath: "b.bin"}},
	}

	if !u.shouldDeferNormalUploadPickCode(gcfg.UploadTask{GenerateStrm: true, RemotePath: "remote"}, pending) {
		t.Fatal("expected pickcode lookup to be deferred when matched normal uploads reach threshold")
	}
	if u.shouldDeferNormalUploadPickCode(gcfg.UploadTask{GenerateStrm: true, RemotePath: "other"}, pending) {
		t.Fatal("did not expect deferral when uploads do not match any STRM task")
	}
}

func TestUploadManifestCachesUploadedSHA1(t *testing.T) {
	u, lf := newTestUploaderWithFile(t, "movie.bin", "media")
	task := gcfg.UploadTask{Name: "test", RemotePath: "remote"}
	manifest := u.loadUploadManifest(filepath.Dir(lf.AbsPath))

	sha1Value, err := u.calcFileSHA1(lf.AbsPath)
	if err != nil {
		t.Fatal(err)
	}
	u.rememberUploadedFile(manifest, task, lf, sha1Value, "uploaded")
	u.saveUploadManifest(filepath.Dir(lf.AbsPath), manifest)

	loaded := u.loadUploadManifest(filepath.Dir(lf.AbsPath))
	cached, ok := u.cachedFileSHA1(loaded, task, lf)
	if !ok {
		t.Fatal("expected cached sha1")
	}
	if cached != sha1Value {
		t.Fatalf("cached sha1 = %q, want %q", cached, sha1Value)
	}
}

func TestScanLocalFilesSkipsUploadManifest(t *testing.T) {
	u := NewUploader("", zap.NewNop().Sugar())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, uploadManifestFileName), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "movie.bin"), []byte("media"), 0644); err != nil {
		t.Fatal(err)
	}

	files, err := u.scanLocalFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].RelPath != "movie.bin" {
		t.Fatalf("unexpected scanned files: %+v", files)
	}
}

func TestWriteUploadStrmWithTaskUsesSelectedStrmTaskRules(t *testing.T) {
	outputDir := t.TempDir()
	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{OutputDir: filepath.Join(t.TempDir(), "fallback")},
	}
	task := gcfg.StrmTask{
		Path:        "video/电影",
		OutputDir:   outputDir,
		Mode:        "skip",
		StripPrefix: 1,
		StrmFormat:  "path",
	}

	err := writeUploadStrmWithTask(cfg, task, "video/电影/国产/流浪地球.mkv", "upload", "http://127.0.0.1:2083", "", zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("write STRM with task: %v", err)
	}

	strmPath := filepath.Join(outputDir, "流浪地球.strm")
	content, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatalf("expected selected task output file: %v", err)
	}
	if got := string(content); got != "http://127.0.0.1:2083/strm/api/302?path=video%2F电影%2F国产%2F流浪地球.mkv" {
		t.Fatalf("unexpected STRM content: %s", got)
	}
}

func TestWriteUploadStrmWithTaskUsesPickCodeFormat(t *testing.T) {
	outputDir := t.TempDir()
	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{OutputDir: filepath.Join(t.TempDir(), "fallback")},
	}
	task := gcfg.StrmTask{
		Path:       "video/电影",
		OutputDir:  outputDir,
		Mode:       "overwrite",
		StrmFormat: "pickcode",
	}

	err := writeUploadStrmWithTask(cfg, task, "video/电影/流浪地球.mkv", "upload", "http://127.0.0.1:2083", "pc-upload", zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("write STRM with task: %v", err)
	}

	content, err := os.ReadFile(filepath.Join(outputDir, "流浪地球.strm"))
	if err != nil {
		t.Fatalf("expected selected task output file: %v", err)
	}
	if got := string(content); got != "http://127.0.0.1:2083/strm/api/302?pickcode=pc-upload&path=video%2F电影%2F流浪地球.mkv" {
		t.Fatalf("unexpected STRM content: %s", got)
	}
}

func TestMatchingUploadStrmTasksMatchesParentRoots(t *testing.T) {
	cfg := &gcfg.Config{
		Strm: gcfg.StrmConfig{Tasks: []gcfg.StrmTask{
			{Name: "all", Enabled: true, Path: "video"},
			{Name: "movie", Enabled: true, Path: "video/电影"},
			{Name: "tv", Enabled: true, Path: "video/剧集"},
			{Name: "disabled", Enabled: false, Path: "video/电影"},
		}},
	}

	matches := matchingUploadStrmTasks(cfg, "video/电影/国产/流浪地球.mkv")
	if len(matches) != 2 {
		t.Fatalf("expected 2 matches, got %d: %#v", len(matches), matches)
	}
	if matches[0].Task.Name != "all" || matches[1].Task.Name != "movie" {
		t.Fatalf("unexpected matches: %#v", matches)
	}
}

func TestWriteUploadStrmWithTaskRejectsMismatchedRoot(t *testing.T) {
	err := writeUploadStrmWithTask(
		&gcfg.Config{},
		gcfg.StrmTask{Path: "video/剧集", OutputDir: t.TempDir()},
		"video/电影/a.mkv",
		"upload",
		"http://127.0.0.1:2083",
		"",
		zap.NewNop().Sugar(),
	)
	if err == nil {
		t.Fatal("expected mismatched STRM task root to be rejected")
	}
}
