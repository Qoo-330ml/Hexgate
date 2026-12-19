package upload

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestWatcherFindTaskIndicesUsesInMemoryCacheAndShiftsOnRemove(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	fileA := filepath.Join(rootA, "a.mkv")
	fileB := filepath.Join(rootB, "b.mkv")
	if err := os.WriteFile(fileA, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfgContent := fmt.Sprintf(`upload:
  tasks:
    - name: task-a
      enabled: true
      local_path: %q
      watch: true
    - name: task-b
      enabled: true
      local_path: %q
      watch: true
`, rootA, rootB)
	if err := os.WriteFile(configPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	w := NewWatcher(configPath, zap.NewNop().Sugar(), nil)
	// First call populates in-memory watchedTasks cache.
	if got := w.findTaskIndices(fileA); len(got) != 1 || got[0] != 0 {
		t.Fatalf("expected [0], got %v", got)
	}

	// Remove config file from disk to prove subsequent events never re-read YAML.
	if err := os.Remove(configPath); err != nil {
		t.Fatal(err)
	}
	if got := w.findTaskIndices(fileB); len(got) != 1 || got[0] != 1 {
		t.Fatalf("expected cached [1] without disk config, got %v", got)
	}

	// Burst of Write events should match cached task and skip repeated stat calls via recentFilePaths.
	for i := 0; i < 50; i++ {
		w.handleEvent(fsnotify.Event{Name: fileB, Op: fsnotify.Write})
	}
	w.mu.Lock()
	_, queued := w.pending[1]
	_, cachedRecent := w.recentFilePaths[fileB]
	w.mu.Unlock()
	if !queued || !cachedRecent {
		t.Fatalf("expected task 1 pending and fileB in recentFilePaths, queued=%v cachedRecent=%v", queued, cachedRecent)
	}

	// Removing task 0 shifts task 1 down to index 0 in both pending and watchedTasks.
	w.RemoveTaskIndex(0)
	if got := w.findTaskIndices(fileA); len(got) != 0 {
		t.Fatalf("expected removed taskA to return empty, got %v", got)
	}
	if got := w.findTaskIndices(fileB); len(got) != 1 || got[0] != 0 {
		t.Fatalf("expected taskB shifted to [0], got %v", got)
	}
}

func TestUploaderMaybeFlushManifestBatchesWrites(t *testing.T) {
	dir := t.TempDir()
	u := NewUploader("", zap.NewNop().Sugar())
	task := gcfg.UploadTask{Name: "batch-test", DriverName: "115-main", LocalPath: dir, RemotePath: "movies"}
	manifest := u.loadUploadManifest(dir)
	manifestPath := filepath.Join(dir, uploadManifestFileName)

	// Record 19 entries (< manifestFlushBatchSize=20): should stay buffered in memory.
	for i := 0; i < manifestFlushBatchSize-1; i++ {
		lf := FileEntry{
			RelPath: fmt.Sprintf("ep-%02d.mkv", i),
			Size:    int64(1000 + i),
			ModTime: time.Unix(1700000000+int64(i), 0),
		}
		u.rememberUploadedFile(manifest, task, lf, fmt.Sprintf("SHA1_%02d", i), "uploaded")
		u.maybeFlushUploadManifest(dir, manifest)
	}
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("expected manifest not yet flushed before batch threshold, stat err=%v", err)
	}

	// 20th entry crosses threshold and flushes to disk.
	lf20 := FileEntry{RelPath: "ep-20.mkv", Size: 2020, ModTime: time.Unix(1700000020, 0)}
	u.rememberUploadedFile(manifest, task, lf20, "SHA1_20", "uploaded")
	u.maybeFlushUploadManifest(dir, manifest)

	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("expected manifest flushed at threshold %d: %v", manifestFlushBatchSize, err)
	}
	if manifest.dirty || manifest.dirtyCount != 0 {
		t.Fatalf("expected dirty reset after flush, dirty=%v dirtyCount=%d", manifest.dirty, manifest.dirtyCount)
	}

	reloaded := u.loadUploadManifest(dir)
	if len(reloaded.Entries) != manifestFlushBatchSize {
		t.Fatalf("expected %d persisted entries, got %d", manifestFlushBatchSize, len(reloaded.Entries))
	}
}

func BenchmarkCalcFileSHA1_4MB(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "sample.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte("hexgate-sha1-bench-payload-01234"), 128*1024), 0o644); err != nil {
		b.Fatal(err)
	}
	u := NewUploader("", zap.NewNop().Sugar())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := u.calcFileSHA1(path); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCalcFileHashes_4MB(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "sample.bin")
	if err := os.WriteFile(path, bytes.Repeat([]byte("hexgate-sha1-bench-payload-01234"), 128*1024), 0o644); err != nil {
		b.Fatal(err)
	}
	u := NewUploader("", zap.NewNop().Sugar())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := u.calcFileHashes(path); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkManifestSave_PerFile_100(b *testing.B) {
	u := NewUploader("", zap.NewNop().Sugar())
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		dir := b.TempDir()
		task := gcfg.UploadTask{Name: "bench", DriverName: "115", LocalPath: dir, RemotePath: "movies"}
		m := u.loadUploadManifest(dir)
		for j := 0; j < 100; j++ {
			lf := FileEntry{RelPath: fmt.Sprintf("file-%03d.mkv", j), Size: int64(j + 1), ModTime: time.Unix(1700000000+int64(j), 0)}
			u.rememberUploadedFile(m, task, lf, fmt.Sprintf("SHA1_%03d", j), "uploaded")
			u.saveUploadManifest(dir, m)
		}
	}
}

func BenchmarkManifestSave_Batched_100(b *testing.B) {
	u := NewUploader("", zap.NewNop().Sugar())
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		dir := b.TempDir()
		task := gcfg.UploadTask{Name: "bench", DriverName: "115", LocalPath: dir, RemotePath: "movies"}
		m := u.loadUploadManifest(dir)
		for j := 0; j < 100; j++ {
			lf := FileEntry{RelPath: fmt.Sprintf("file-%03d.mkv", j), Size: int64(j + 1), ModTime: time.Unix(1700000000+int64(j), 0)}
			u.rememberUploadedFile(m, task, lf, fmt.Sprintf("SHA1_%03d", j), "uploaded")
			u.maybeFlushUploadManifest(dir, m)
		}
		u.saveUploadManifest(dir, m)
	}
}
