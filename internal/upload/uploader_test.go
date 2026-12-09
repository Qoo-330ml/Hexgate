package upload

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"go.uber.org/zap"
)

type fakeUploadDriver struct {
	listCalls         int
	listErr           error
	makeDirCalls      int
	files             map[string][]vfs.File
	uploadDirID       string
	uploadCalls       int
	noPickUploadCalls int
}

func (f *fakeUploadDriver) ListFiles(ctx context.Context, dirID string) ([]vfs.File, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.files[dirID], nil
}

func (f *fakeUploadDriver) MakeDir(ctx context.Context, parentID, dirName string) (*vfs.File, error) {
	f.makeDirCalls++
	return &vfs.File{ID: "made-" + dirName, Name: dirName, IsDirFlag: 1}, nil
}

func (f *fakeUploadDriver) UploadFile(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, error) {
	f.uploadCalls++
	f.uploadDirID = dirID
	return &vfs.UploadResult{Success: true, FileID: "uploaded-id", FileName: filepath.Base(localPath)}, nil
}

func (f *fakeUploadDriver) UploadFileWithoutPickCode(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, error) {
	f.noPickUploadCalls++
	f.uploadDirID = dirID
	return &vfs.UploadResult{Success: true, FileName: filepath.Base(localPath)}, nil
}

func (f *fakeUploadDriver) TryRapidUpload(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, bool, error) {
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
	remoteFiles := map[string]*vfs.File{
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
		files: map[string][]vfs.File{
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
		files: map[string][]vfs.File{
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

	u.processFile(context.Background(), drv, 0, 0, lf, "season-dir-id", gcfg.UploadTask{Name: "test", RemotePath: "remote"}, map[string]*vfs.File{}, false, nil)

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

	candidate := u.processFile(context.Background(), drv, 0, 0, lf, "dir-id", gcfg.UploadTask{Name: "test", RemotePath: "remote"}, map[string]*vfs.File{}, true, nil)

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

func TestSaveUploadManifestSkipsWriteWhenClean(t *testing.T) {
	u := NewUploader("", zap.NewNop().Sugar())
	dir := t.TempDir()

	m := u.loadUploadManifest(dir)
	u.saveUploadManifest(dir, m)

	if _, err := os.Stat(filepath.Join(dir, uploadManifestFileName)); !os.IsNotExist(err) {
		t.Fatalf("clean manifest should not create cache file, stat err=%v", err)
	}
}

func TestExecuteTaskSkipsAlreadyUploadedFilesAcrossMtimeDriftAndTaskRename(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(filePath, []byte("stable-movie-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	u := NewUploader("", zap.NewNop().Sugar())
	drv := &fakeUploadDriver{files: map[string][]vfs.File{"root-id": {}}}

	task := gcfg.UploadTask{
		Name:         "task-v1",
		Enabled:      true,
		LocalPath:    dir,
		RemotePath:   "remote",
		ConflictMode: "skip",
	}
	u.progress[0] = &TaskProgress{TaskName: task.Name, Running: true}
	u.executeTask(context.Background(), 0, task, drv, "root-id")
	if drv.uploadCalls != 1 {
		t.Fatalf("first run uploadCalls = %d, want 1", drv.uploadCalls)
	}

	// Simulate mtime change and task rename on a subsequent watch trigger.
	newTime := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(filePath, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	taskRenamed := task
	taskRenamed.Name = "task-v2"
	u.progress[0] = &TaskProgress{TaskName: taskRenamed.Name, Running: true}
	u.executeTask(context.Background(), 0, taskRenamed, drv, "root-id")

	if drv.uploadCalls != 1 {
		t.Fatalf("second run should skip already uploaded file even after mtime drift & rename, uploadCalls=%d", drv.uploadCalls)
	}
	if u.progress[0].Skipped != 1 {
		t.Fatalf("second run skipped = %d, want 1", u.progress[0].Skipped)
	}
}

func TestExecuteTaskDoesNotUploadWhenListRemoteChildrenFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "movie.mkv"), []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	u := NewUploader("", zap.NewNop().Sugar())
	drv := &fakeUploadDriver{
		listErr: errors.New("rate limited"),
	}
	task := gcfg.UploadTask{
		Name:         "test",
		Enabled:      true,
		LocalPath:    dir,
		RemotePath:   "remote",
		ConflictMode: "skip",
	}
	u.progress[0] = &TaskProgress{TaskName: task.Name, Running: true}
	u.executeTask(context.Background(), 0, task, drv, "root-id")

	if drv.uploadCalls != 0 {
		t.Fatalf("must not upload when listing remote dir fails, uploadCalls=%d", drv.uploadCalls)
	}
	if u.progress[0].Failed != 1 {
		t.Fatalf("expected failed count=1 when listing remote dir fails, got %d", u.progress[0].Failed)
	}
}

func TestUploadManifestFallsBackWhenLocalPathReadOnly(t *testing.T) {
	cfgDir := t.TempDir()
	configPath := filepath.Join(cfgDir, "config.yaml")
	localDir := t.TempDir()
	filePath := filepath.Join(localDir, "movie.mkv")
	if err := os.WriteFile(filePath, []byte("readonly-media"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(localDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(localDir, 0o755)

	u := NewUploader(configPath, zap.NewNop().Sugar())
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatal(err)
	}
	lf := FileEntry{RelPath: "movie.mkv", AbsPath: filePath, Size: info.Size(), ModTime: info.ModTime()}
	task := gcfg.UploadTask{Name: "ro-task", LocalPath: localDir, RemotePath: "remote"}

	manifest := u.loadUploadManifest(localDir)
	u.rememberUploadedFile(manifest, task, lf, "DEADBEEF", "uploaded")
	u.saveUploadManifest(localDir, manifest)

	reloaded := u.loadUploadManifest(localDir)
	gotSHA1, ok := u.cachedFileSHA1(reloaded, task, lf)
	if !ok || gotSHA1 != "DEADBEEF" {
		t.Fatalf("expected fallback manifest to persist entry for read-only dir, ok=%v sha1=%q", ok, gotSHA1)
	}
}

func TestProcessFileSkipsWhenConflictModeEmptyAndCachesConflictSkip(t *testing.T) {
	u, lf := newTestUploaderWithFile(t, "movie.mkv", "same-name-content")
	drv := &fakeUploadDriver{}
	remoteFiles := map[string]*vfs.File{
		"movie.mkv": {ID: "remote-1", Name: "movie.mkv", Sha1: ""},
	}
	task := gcfg.UploadTask{Name: "openlist", LocalPath: filepath.Dir(lf.AbsPath), RemotePath: "remote", ConflictMode: ""}
	manifest := u.loadUploadManifest(task.LocalPath)

	u.processFile(context.Background(), drv, 0, 0, lf, "dir-id", task, remoteFiles, false, manifest)

	if drv.uploadCalls != 0 {
		t.Fatalf("empty conflict_mode should default to skip, uploadCalls=%d", drv.uploadCalls)
	}
	if _, ok := u.cachedFileSHA1(manifest, task, lf); !ok {
		t.Fatal("conflict-skipped file should be cached for skip mode")
	}
	overwriteTask := task
	overwriteTask.ConflictMode = "overwrite"
	if _, ok := u.cachedFileSHA1(manifest, overwriteTask, lf); ok {
		t.Fatal("conflict-skipped cache entry must not block overwrite mode")
	}
}

func TestScanLocalFilesSkipsTempDownloadFiles(t *testing.T) {
	u := NewUploader("", zap.NewNop().Sugar())
	dir := t.TempDir()
	for _, name := range []string{
		uploadManifestFileName,
		uploadManifestFileName + ".tmp",
		".DS_Store",
		"._movie.mkv",
		"movie.mkv.!qB",
		"movie.mkv.part",
		"movie.mkv",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	files, err := u.scanLocalFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].RelPath != "movie.mkv" {
		t.Fatalf("unexpected scanned files: %+v", files)
	}
}

func TestSaveUploadManifestConcurrentTasksMergeWithoutLostUpdates(t *testing.T) {
	dir := t.TempDir()
	u := NewUploader("", zap.NewNop().Sugar())
	taskA := gcfg.UploadTask{Name: "task-a", DriverName: "drv-a", LocalPath: dir, RemotePath: "movies"}
	taskB := gcfg.UploadTask{Name: "task-b", DriverName: "drv-b", LocalPath: dir, RemotePath: "movies"}
	lf := FileEntry{RelPath: "movie.mkv", AbsPath: filepath.Join(dir, "movie.mkv"), Size: 100, ModTime: time.Now()}

	done := make(chan struct{}, 2)
	go func() {
		m := u.loadUploadManifest(dir)
		u.rememberUploadedFile(m, taskA, lf, "AAA111", "uploaded", "", "pcA")
		u.saveUploadManifest(dir, m)
		done <- struct{}{}
	}()
	go func() {
		m := u.loadUploadManifest(dir)
		u.rememberUploadedFile(m, taskB, lf, "BBB222", "uploaded", "", "pcB")
		u.saveUploadManifest(dir, m)
		done <- struct{}{}
	}()
	<-done
	<-done

	final := u.loadUploadManifest(dir)
	if _, ok := u.findManifestEntry(final, taskA, lf.RelPath); !ok {
		t.Fatalf("expected taskA entry to survive concurrent save, entries=%+v", final.Entries)
	}
	if _, ok := u.findManifestEntry(final, taskB, lf.RelPath); !ok {
		t.Fatalf("expected taskB entry to survive concurrent save, entries=%+v", final.Entries)
	}
}
