package upload

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func sha1OfBytes(data []byte) string {
	sum := sha1.Sum(data)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func TestWatcherIncrementalPathsAndExtFilter(t *testing.T) {
	root := t.TempDir()
	files := []string{
		filepath.Join(root, "poster.jpg"),
		filepath.Join(root, "movie.nfo"),
		filepath.Join(root, "clip.mp4"),
		filepath.Join(root, "ep01.mkv"),
	}
	for _, f := range files {
		if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := fmt.Sprintf(`upload:
  tasks:
    - name: filtered
      enabled: true
      local_path: %q
      remote_path: /video
      watch: true
      include_exts: [".mkv", "MP4"]
      exclude_exts: ["nfo", ".mp4"]
`, root)
	if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	w := NewWatcher(configPath, zap.NewNop().Sugar(), nil)

	// Excluded / non-included extensions must not queue the task at all.
	for _, f := range files[:3] {
		w.handleEvent(fsnotify.Event{Name: f, Op: fsnotify.Create})
		w.handleEvent(fsnotify.Event{Name: f, Op: fsnotify.Write})
	}
	w.mu.Lock()
	if len(w.pending) != 0 {
		w.mu.Unlock()
		t.Fatalf("filtered files should not queue task, got pending=%d", len(w.pending))
	}
	w.mu.Unlock()

	// Included .mkv file should queue only its own absolute path.
	w.handleEvent(fsnotify.Event{Name: files[3], Op: fsnotify.Create})
	w.mu.Lock()
	batch := w.pending[0]
	w.mu.Unlock()
	if batch == nil {
		t.Fatal("expected task 0 to be queued for .mkv file")
	}
	if batch.fullScan {
		t.Fatal("expected incremental batch, not fullScan")
	}
	absMKV, _ := filepath.Abs(files[3])
	if len(batch.paths) != 1 {
		t.Fatalf("expected exactly 1 pending path, got %v", batch.paths)
	}
	if _, ok := batch.paths[absMKV]; !ok {
		t.Fatalf("expected pending path %q, got %v", absMKV, batch.paths)
	}
}

func TestWatcherRequeuesIncrementalPathsWhileTaskRunning(t *testing.T) {
	root := t.TempDir()
	ep1 := filepath.Join(root, "ep01.mkv")
	ep2 := filepath.Join(root, "ep02.mkv")
	if err := os.WriteFile(ep1, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep2, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := fmt.Sprintf("upload:\n  tasks:\n    - name: t0\n      enabled: true\n      local_path: %q\n      remote_path: /video\n      watch: true\n", root)
	if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	u := NewUploader(configPath, zap.NewNop().Sugar())
	u.mu.Lock()
	u.running[0] = func() {}
	u.mu.Unlock()

	w := NewWatcher(configPath, zap.NewNop().Sugar(), u)
	w.coalesce = 0

	w.handleEvent(fsnotify.Event{Name: ep1, Op: fsnotify.Create})
	w.dispatchPending() // task 0 is running -> ep1 must be preserved in pending

	w.handleEvent(fsnotify.Event{Name: ep2, Op: fsnotify.Create})

	w.mu.Lock()
	batch := w.pending[0]
	w.mu.Unlock()
	if batch == nil || batch.fullScan {
		t.Fatalf("expected incremental batch preserved while running, got %+v", batch)
	}
	abs1, _ := filepath.Abs(ep1)
	abs2, _ := filepath.Abs(ep2)
	if _, ok := batch.paths[abs1]; !ok {
		t.Fatalf("expected %q to stay queued", abs1)
	}
	if _, ok := batch.paths[abs2]; !ok {
		t.Fatalf("expected %q to be merged into queued batch", abs2)
	}
}

func TestScanLocalPathsForTaskIgnoresUntouchedSiblingsAndAppliesExtFilter(t *testing.T) {
	root := t.TempDir()
	// Seed 200 existing untouched files.
	for i := 0; i < 200; i++ {
		dir := filepath.Join(root, fmt.Sprintf("old_%03d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "old.mkv"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	newDir := filepath.Join(root, "Show", "S01")
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	newMKV := filepath.Join(newDir, "E01.mkv")
	newNFO := filepath.Join(newDir, "E01.nfo")
	if err := os.WriteFile(newMKV, []byte("new-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newNFO, []byte("<nfo/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	u := NewUploader("", zap.NewNop().Sugar())
	task := gcfg.UploadTask{
		LocalPath:   root,
		IncludeExts: []string{".mkv", ".mp4"},
	}

	entries, err := u.scanLocalPathsForTask(task, []string{newDir})
	if err != nil {
		t.Fatalf("scanLocalPathsForTask failed: %v", err)
	}
	if len(entries) != 1 || filepath.ToSlash(entries[0].RelPath) != "Show/S01/E01.mkv" {
		t.Fatalf("expected only Show/S01/E01.mkv, got %+v", entries)
	}
}

type scriptableUploadDriver struct {
	mu             sync.Mutex
	byPath         map[string]*vfs.File
	childrenByDir  map[string][]vfs.File
	listCallsByDir map[string]int
	getByPathCalls int
	mkdirCalls     int
	uploadCalls    int
	rapidCalls     int
	uploadErr      error
	listErrByDir   map[string]error
	mkdirErr       error
	nextID         int
}

func newScriptableUploadDriver() *scriptableUploadDriver {
	return &scriptableUploadDriver{
		byPath:         make(map[string]*vfs.File),
		childrenByDir:  make(map[string][]vfs.File),
		listCallsByDir: make(map[string]int),
		listErrByDir:   make(map[string]error),
	}
}

func (d *scriptableUploadDriver) GetFileByPath(_ context.Context, path string) (*vfs.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.getByPathCalls++
	if f, ok := d.byPath[normalizeRemotePath(path)]; ok {
		cp := *f
		return &cp, nil
	}
	return nil, fmt.Errorf("not found: %s", path)
}

func (d *scriptableUploadDriver) ListFiles(_ context.Context, dirID string) ([]vfs.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.listCallsByDir[dirID]++
	if err, ok := d.listErrByDir[dirID]; ok && err != nil {
		return nil, err
	}
	files := d.childrenByDir[dirID]
	out := make([]vfs.File, len(files))
	copy(out, files)
	return out, nil
}

func (d *scriptableUploadDriver) MakeDir(_ context.Context, parentID, dirName string) (*vfs.File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mkdirCalls++
	if d.mkdirErr != nil {
		return nil, d.mkdirErr
	}
	d.nextID++
	newDir := &vfs.File{
		ID:        fmt.Sprintf("dir_%d_%s", d.nextID, dirName),
		CID:       parentID,
		Name:      dirName,
		IsDirFlag: 1,
	}
	d.childrenByDir[parentID] = append(d.childrenByDir[parentID], *newDir)
	return newDir, nil
}

func (d *scriptableUploadDriver) UploadFile(_ context.Context, _, _ string) (*vfs.UploadResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.uploadCalls++
	if d.uploadErr != nil {
		return nil, d.uploadErr
	}
	return &vfs.UploadResult{FileID: "f1", PickCode: "pc1"}, nil
}

func (d *scriptableUploadDriver) TryRapidUpload(_ context.Context, _, _ string) (*vfs.UploadResult, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rapidCalls++
	return nil, false, nil
}

func (d *scriptableUploadDriver) Delete(_ context.Context, _ ...string) error { return nil }
func (d *scriptableUploadDriver) LoginCheck() error                           { return nil }

func TestDeleteAfterUploadSafetyRules(t *testing.T) {
	root := t.TempDir()

	// 1. Newly uploaded file in nested dir -> delete file + empty dirs, keep root.
	uploadedPath := filepath.Join(root, "a", "b", "new.mkv")
	if err := os.MkdirAll(filepath.Dir(uploadedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uploadedPath, []byte("new-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Remote SHA1-matched file -> delete file + empty parent.
	samePath := filepath.Join(root, "c", "same.mkv")
	if err := os.MkdirAll(filepath.Dir(samePath), 0o755); err != nil {
		t.Fatal(err)
	}
	sameBytes := []byte("same-content")
	if err := os.WriteFile(samePath, sameBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Remote same-name conflict (different SHA1, skip mode) -> MUST NOT delete!
	conflictPath := filepath.Join(root, "d", "conflict.mkv")
	if err := os.MkdirAll(filepath.Dir(conflictPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conflictPath, []byte("local-version"), 0o644); err != nil {
		t.Fatal(err)
	}

	u := NewUploader("", zap.NewNop().Sugar())
	task := gcfg.UploadTask{
		Name:              "cleanup-test",
		LocalPath:         root,
		RemotePath:        "/video",
		ConflictMode:      "skip",
		DeleteAfterUpload: true,
	}
	drv := newScriptableUploadDriver()

	makeEntry := func(abs string) FileEntry {
		info, err := os.Stat(abs)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, abs)
		return FileEntry{RelPath: rel, AbsPath: abs, Size: info.Size(), ModTime: info.ModTime(), Status: StatusPending}
	}

	eUploaded := makeEntry(uploadedPath)
	eSame := makeEntry(samePath)
	eConflict := makeEntry(conflictPath)

	u.progress[0] = &TaskProgress{
		TaskName: task.Name,
		Total:    3,
		Files:    []FileEntry{eUploaded, eSame, eConflict},
	}

	remoteFiles := map[string]*vfs.File{
		"same.mkv":     {ID: "r1", Name: "same.mkv", Sha1: sha1OfBytes(sameBytes), PickCode: "pc_same"},
		"conflict.mkv": {ID: "r2", Name: "conflict.mkv", Sha1: "DEADBEEF00000000000000000000000000000000"},
	}

	manifest := u.loadUploadManifest(root)
	u.processFile(context.Background(), drv, 0, 0, eUploaded, "dir0", task, remoteFiles, false, manifest)
	u.processFile(context.Background(), drv, 0, 1, eSame, "dir0", task, remoteFiles, false, manifest)
	u.processFile(context.Background(), drv, 0, 2, eConflict, "dir0", task, remoteFiles, false, manifest)

	if _, err := os.Stat(uploadedPath); !os.IsNotExist(err) {
		t.Fatalf("uploaded file should have been deleted, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Fatalf("empty parent dir 'a' should have been pruned, err=%v", err)
	}
	if _, err := os.Stat(samePath); !os.IsNotExist(err) {
		t.Fatalf("SHA1-matched file should have been deleted, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "c")); !os.IsNotExist(err) {
		t.Fatalf("empty parent dir 'c' should have been pruned, err=%v", err)
	}
	if _, err := os.Stat(conflictPath); err != nil {
		t.Fatalf("conflict-skipped file MUST NOT be deleted, err=%v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("task local_path root MUST NOT be deleted, err=%v", err)
	}
}

func TestEnsureRemoteDirCachesParentAndPrimesEmptyNewDir(t *testing.T) {
	u := NewUploader("", zap.NewNop().Sugar())
	drv := newScriptableUploadDriver()
	idx := newRemotePathIndex("/video", "cid_video")

	for i := 1; i <= 5; i++ {
		dirPath := fmt.Sprintf("/video/Show%d", i)
		dirID, err := u.ensureRemoteDir(context.Background(), drv, idx, dirPath)
		if err != nil {
			t.Fatalf("ensureRemoteDir(%s) failed: %v", dirPath, err)
		}
		children, err := u.listRemoteChildren(context.Background(), drv, dirID, idx, dirPath)
		if err != nil {
			t.Fatalf("listRemoteChildren(%s) failed: %v", dirPath, err)
		}
		if len(children) != 0 {
			t.Fatalf("expected empty children for new dir %s, got %d", dirPath, len(children))
		}
	}

	if got := drv.listCallsByDir["cid_video"]; got != 1 {
		t.Fatalf("expected parent dir /video to be listed once, got %d", got)
	}
	if drv.mkdirCalls != 5 {
		t.Fatalf("expected 5 MakeDir calls, got %d", drv.mkdirCalls)
	}
	// None of the freshly created child dirs should have triggered ListFiles.
	if len(drv.listCallsByDir) != 1 {
		t.Fatalf("expected only parent dir to be listed (0 calls on new empty dirs), got %v", drv.listCallsByDir)
	}
}

func TestExecuteTaskAbortsEarlyOnRateLimitOrDailyBudget(t *testing.T) {
	root := t.TempDir()
	for i := 1; i <= 5; i++ {
		sub := filepath.Join(root, fmt.Sprintf("Show%d", i))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "ep.mkv"), []byte(fmt.Sprintf("video-%d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	u := NewUploader("", zap.NewNop().Sugar())
	task := gcfg.UploadTask{
		Name:       "budget-guard",
		LocalPath:  root,
		RemotePath: "/video",
	}
	u.progress[0] = &TaskProgress{TaskName: task.Name, Running: true}

	drv := newScriptableUploadDriver()
	drv.mkdirErr = vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 每日请求预算已耗尽")

	u.executeTask(context.Background(), 0, task, drv, "cid_video")

	if drv.mkdirCalls != 1 {
		t.Fatalf("expected circuit breaker to stop after 1st rate-limited MakeDir, got %d calls", drv.mkdirCalls)
	}
	if drv.uploadCalls != 0 {
		t.Fatalf("expected 0 upload calls after abort, got %d", drv.uploadCalls)
	}

	progress := u.GetProgress(0)
	canceled := 0
	for _, f := range progress.Files {
		if f.Status == StatusCanceled {
			canceled++
		}
	}
	if canceled != 4 {
		t.Fatalf("expected remaining 4 files marked canceled on early abort, got %d (progress=%+v)", canceled, progress)
	}
}

func TestSkippedManifestFilesDoNotCallStrmRunnerOrDirHookWhenStrmExists(t *testing.T) {
	root := t.TempDir()
	strmOut := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := fmt.Sprintf(`system:
  host: http://127.0.0.1:2083
strm:
  output_dir: %q
  strm_exts: [".mkv"]
  tasks:
    - name: main
      enabled: true
      path: /video
      output_dir: %q
      mode: skip
      strm_format: pickcode
`, strmOut, strmOut)
	if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	u := NewUploader(configPath, zap.NewNop().Sugar())
	var strmCalls int32
	var dirHookCalls int32
	u.SetPostUploadHooks(
		func(_ context.Context, _ int, _ []string) error {
			atomic.AddInt32(&strmCalls, 1)
			return nil
		},
		func(_ context.Context, _, _ string) {
			atomic.AddInt32(&dirHookCalls, 1)
		},
	)

	task := gcfg.UploadTask{
		Name:         "cached-task",
		LocalPath:    root,
		RemotePath:   "/video",
		GenerateStrm: true,
	}

	manifest := u.loadUploadManifest(root)
	var localFiles []FileEntry
	for i := 0; i < 20; i++ {
		rel := fmt.Sprintf("Show/E%02d.mkv", i)
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		data := []byte(fmt.Sprintf("cached-%d", i))
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			t.Fatal(err)
		}
		info, _ := os.Stat(abs)
		lf := FileEntry{RelPath: rel, AbsPath: abs, Size: info.Size(), ModTime: info.ModTime(), Status: StatusPending}
		localFiles = append(localFiles, lf)
		u.rememberUploadedFile(manifest, task, lf, sha1OfBytes(data), "uploaded", "", fmt.Sprintf("pc%02d", i))

		strmFile := filepath.Join(strmOut, "Show", fmt.Sprintf("E%02d.strm", i))
		if err := os.MkdirAll(filepath.Dir(strmFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:2083/strm/api/302?pickcode=pc"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	u.progress[0] = &TaskProgress{TaskName: task.Name, Total: len(localFiles), Files: localFiles}
	pending := u.pendingFilesAfterUploadHistory(context.Background(), newScriptableUploadDriver(), 0, task, localFiles, manifest)
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending files, got %d", len(pending))
	}
	if got := atomic.LoadInt32(&strmCalls); got != 0 {
		t.Fatalf("expected 0 strmRunner calls when all .strm already exist, got %d", got)
	}
	time.Sleep(20 * time.Millisecond)
	if got := atomic.LoadInt32(&dirHookCalls); got != 0 {
		t.Fatalf("expected 0 onUploadDirComplete calls for skipped files, got %d", got)
	}
}

func TestNormalUploadBatchUsesIncrementalStrmPathsNotFullScan(t *testing.T) {
	strmOut := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := fmt.Sprintf(`system:
  host: http://127.0.0.1:2083
strm:
  output_dir: %q
  strm_exts: [".mkv"]
  tasks:
    - name: main
      enabled: true
      path: /video
      output_dir: %q
      mode: skip
      strm_format: pickcode
`, strmOut, strmOut)
	if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	u := NewUploader(configPath, zap.NewNop().Sugar())
	var received [][]string
	u.SetPostUploadHooks(
		func(_ context.Context, _ int, paths []string) error {
			cp := make([]string, len(paths))
			copy(cp, paths)
			received = append(received, cp)
			return nil
		},
		nil,
	)

	task := gcfg.UploadTask{
		Name:         "batch-normal",
		RemotePath:   "/video",
		GenerateStrm: true,
	}
	candidates := []uploadStrmCandidate{
		{RelPath: "Show/E01.mkv", RemotePath: "video/Show/E01.mkv", FileName: "E01.mkv"},
		{RelPath: "Show/E02.mkv", RemotePath: "video/Show/E02.mkv", FileName: "E02.mkv"},
		{RelPath: "Show/E03.mkv", RemotePath: "video/Show/E03.mkv", FileName: "E03.mkv"},
	}

	u.generateStrmForNormalUploads(context.Background(), newScriptableUploadDriver(), task, candidates)

	if len(received) != 1 {
		t.Fatalf("expected 1 batched strmRunner call, got %d", len(received))
	}
	if len(received[0]) != 3 {
		t.Fatalf("expected incremental 3 remotePaths (NOT nil full scan!), got %v", received[0])
	}
}

func TestOnUploadDirCompleteDeduplicatesPerDir(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := `system:
  host: http://127.0.0.1:2083
strm:
  strm_exts: [".mkv"]
  tasks: []
`
	if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	u := NewUploader(configPath, zap.NewNop().Sugar())
	var calls int32
	u.SetPostUploadHooks(nil, func(_ context.Context, _, _ string) {
		atomic.AddInt32(&calls, 1)
	})

	task := gcfg.UploadTask{
		Name:         "unmatched",
		RemotePath:   "/inbox",
		GenerateStrm: true,
	}
	triggered := make(map[string]struct{})
	drv := newScriptableUploadDriver()
	for i := 0; i < 5; i++ {
		u.generateStrmIfNeededWithConfigAndHooks(context.Background(), drv, nil, task, fmt.Sprintf("ep%d.mkv", i), "dir0", fmt.Sprintf("ep%d.mkv", i), "pc", triggered)
	}
	time.Sleep(30 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected onUploadDirComplete deduplicated to 1 call, got %d", got)
	}
}

func TestExcludeDirsInScannerAndWatcher(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel string) string {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		return full
	}

	bdmvStream := mustWrite("MovieA/BDMV/STREAM/00001.m2ts")
	eaDirFile := mustWrite("ShowB/@eaDir/ep01.mkv")
	extrasFile := mustWrite("Movies/Extras/behind.mkv")
	keepNamedBDMV := mustWrite("BDMV.mkv")
	keepShow := mustWrite("ShowB/S01/ep01.mkv")

	task := gcfg.UploadTask{
		LocalPath:   root,
		IncludeExts: []string{".mkv", ".m2ts"},
		ExcludeDirs: []string{"BDMV", "@eaDir", "Movies/Extras"},
	}

	u := NewUploader("", zap.NewNop().Sugar())

	// Full scan must exclude BDMV, @eaDir, and Movies/Extras, while keeping BDMV.mkv and ShowB/S01/ep01.mkv.
	fullEntries, err := u.scanLocalFilesForTask(task)
	if err != nil {
		t.Fatalf("scanLocalFilesForTask failed: %v", err)
	}
	gotFull := make([]string, 0, len(fullEntries))
	for _, e := range fullEntries {
		gotFull = append(gotFull, filepath.ToSlash(e.RelPath))
	}
	if len(gotFull) != 2 || gotFull[0] != "BDMV.mkv" || gotFull[1] != "ShowB/S01/ep01.mkv" {
		t.Fatalf("unexpected full scan entries: %v", gotFull)
	}

	// Incremental path scan must also skip excluded directories and files under them.
	incEntries, err := u.scanLocalPathsForTask(task, []string{
		filepath.Join(root, "MovieA", "BDMV"),
		bdmvStream,
		eaDirFile,
		extrasFile,
		keepNamedBDMV,
		filepath.Join(root, "ShowB"),
	})
	if err != nil {
		t.Fatalf("scanLocalPathsForTask failed: %v", err)
	}
	gotInc := make([]string, 0, len(incEntries))
	for _, e := range incEntries {
		gotInc = append(gotInc, filepath.ToSlash(e.RelPath))
	}
	if len(gotInc) != 2 || gotInc[0] != "BDMV.mkv" || gotInc[1] != "ShowB/S01/ep01.mkv" {
		t.Fatalf("unexpected incremental scan entries: %v", gotInc)
	}

	// Watcher must not watch excluded directories and must ignore events inside excluded directories.
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgYAML := fmt.Sprintf(`upload:
  tasks:
    - name: filtered-dirs
      enabled: true
      local_path: %q
      remote_path: /video
      watch: true
      include_exts: [".mkv", ".m2ts"]
      exclude_dirs: ["BDMV", "@eaDir", "Movies/Extras"]
`, root)
	if err := os.WriteFile(configPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	w := NewWatcher(configPath, zap.NewNop().Sugar(), nil)
	if err := w.Start(); err != nil {
		t.Fatalf("watcher Start failed: %v", err)
	}
	defer w.Stop()

	for _, watched := range w.fw.WatchList() {
		rel, relErr := filepath.Rel(root, watched)
		if relErr != nil {
			continue
		}
		slashed := strings.ToLower(filepath.ToSlash(rel))
		if strings.Contains(slashed, "bdmv") || strings.Contains(slashed, "@eadir") || strings.HasPrefix(slashed, "movies/extras") {
			t.Fatalf("excluded directory should not be watched: %s", watched)
		}
	}

	// Events inside excluded dirs (or creating excluded dir) must not queue task.
	w.handleEvent(fsnotify.Event{Name: filepath.Join(root, "MovieA", "BDMV"), Op: fsnotify.Create})
	w.handleEvent(fsnotify.Event{Name: bdmvStream, Op: fsnotify.Create})
	w.handleEvent(fsnotify.Event{Name: eaDirFile, Op: fsnotify.Write})
	w.handleEvent(fsnotify.Event{Name: extrasFile, Op: fsnotify.Create})
	w.mu.Lock()
	if len(w.pending) != 0 {
		w.mu.Unlock()
		t.Fatalf("events under excluded dirs should not queue task, got pending=%v", w.pending)
	}
	w.mu.Unlock()

	// File named BDMV.mkv at root and ShowB/S01/ep01.mkv must still queue normally.
	w.handleEvent(fsnotify.Event{Name: keepNamedBDMV, Op: fsnotify.Create})
	w.handleEvent(fsnotify.Event{Name: keepShow, Op: fsnotify.Create})
	w.mu.Lock()
	batch := w.pending[0]
	w.mu.Unlock()
	if batch == nil || batch.fullScan || len(batch.paths) != 2 {
		t.Fatalf("expected 2 non-excluded paths queued, got %+v", batch)
	}
}
